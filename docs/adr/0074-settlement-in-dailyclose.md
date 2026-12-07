---
status: accepted
---

# Settlement in `DailyClose` (revisits ADR 0060)

## Context

Decided by Denton, 2026-12-06. ADR 0060 built `DailyClose` with steps 1 to 5 and said to revisit it when M5 adds settlement and reconciliation, because signals or child workflows might be needed. ADR 0066 left a computed batch with the day's net as the hand-off. Several earlier ADRs deferred an operator's way out to `ResumeDay` in M5:
- ADR 0064: a close for a date `network-sim` never cuts retries until an operator terminates it.
- ADR 0065: reopening an `unknown_card` record.
- ADR 0066: a blocked day stays blocked until `ResumeDay`.

There is also a gap: in M3 a blocked run completes, and under the reuse policy `AllowDuplicateFailedOnly` a completed run can never be started again for that date.

The money for the settlement transfer comes from treasury's USDC. The on-ramp that would refill it from the bank is M6.

## Considered Options

**How `pour` pays and learns the payment confirmed**
- **`pour` calls `treasury.SendSettlement` (key `settlement:<date>`) and polls `GetTransfer` in an activity that keeps retrying until the transfer confirms:** chosen. End-of-day settlement does not need to be fast, the workflow history stays small, and `treasury` needs no knowledge of `pour`.
- **`treasury` signals the `DailyClose` workflow when the transfer confirms:** rejected. `treasury` would have to know `pour`'s workflow IDs and become a Temporal client of another service's workflows.
- **A child workflow per transfer started by `pour`:** rejected. The transfer's workflow belongs to `treasury`; a child would cross the service boundary.

**What a blocked state does**
- **Every blocked state (unknown card, advice mismatch, failed transfer) waits on a `resume` signal, and the run never completes while blocked:** chosen. It closes the M3 gap, and `ResumeDay` re-runs the blocked step's checks in the same run.
- **Complete the run as blocked and start a new one on resume:** rejected. `AllowDuplicateFailedOnly` refuses a new run after a completed one.

**Liquidity before the ramp exists**
- **`EnsureLiquidity` is a balance check (net plus a buffer). On a shortfall the close waits and a `liquidity_shortfall` exception opens; the operator tops up with `drizzlectl`:** chosen. The close never pays with money treasury does not have.
- **Build the ramp now:** rejected. It needs `bank-sim`, which is M6.
- **`drizzlectl` posts the top-up itself:** rejected. The scanner also sees the mint arrive and posts it as `capital` (ADR 0072); two posters would count it twice.

**A net of zero or below**
- **Net zero skips steps 7 to 10. A negative net only sets the batch to `receivable`:** chosen. Detecting the network's inbound payment is backlog.

## Decision

- `DailyClose` gains steps 6 to 11: the advice check, `EnsureLiquidity`, `SendSettlement` with polling of `GetTransfer`, the `stl` posting, the network's confirmation, and `recon.Run`.
- Keys: `settlement:<date>`, `liq:<date>`, `stl:<date>`, `recon:<date>`. A retry after the transfer step never makes a second intent (INV-7).
- Every blocked state waits on a `resume` signal, sent by `ResumeDay` (ADR 0076). A blocked run never completes.
- `EnsureLiquidity` checks treasury's balance against net plus buffer; a shortfall waits and opens `liquidity_shortfall`.
- Batch statuses: `running`, `blocked`, `computed`, `settling`, `settled`, `receivable`.
- Net zero skips steps 7 to 10; a negative net only sets `receivable`.

## Consequences

- This completes what ADRs 0064, 0065 and 0066 deferred to `ResumeDay`. A deterministic ledger refusal during posting (ADR 0065) still retries until an operator steps in; it is not a blocked state and is not changed here.
- A blocked run stays open in Temporal until someone resumes it.
- Until M6, a day with too little USDC in treasury waits for an operator.
- A negative net is recorded but not collected; detecting the inbound payment is backlog.

---
status: accepted
---

# Recon bank leg and INV-8

## Context

Decided in the sprint-4 plan, approved by Denton on 2026-12-07. This supersedes the part of ADR 0075 that left the bank leg and INV-8 out. The rest of ADR 0075 stands, including recon's lack of any RPC URL to the chain.

With `bank-sim` in place, recon can compare the books with the bank as well as with the chain and the network. INV-8 says customer balances are backed by USDC held, bank funds or funds in transit. Without a runtime check, a shortfall would show only at day close.

## Considered Options

- **A tolerance on the bank comparison:** rejected. Both sides record cents exactly, so any difference is a real difference.
- **An exact comparison in cents (chosen).**
- **Raise an exception at once for an ACH transfer seen at the bank but not yet in the ledger:** rejected. The webhook is asynchronous, so the same transfer would raise a false exception on every race.
- **Treat that transfer as a pending item until the next run (chosen).**
- **Check INV-8 at close only:** rejected. A minute job shows a shortfall between closes.

## Decision

- Bank leg: the closing balance on the bank's statement must equal ledger `bank_cash` exactly, in cents. Otherwise recon records `bank_mismatch`, with the expected and actual amounts. The closing balance is cumulative, so recon reads the statement for its own day (UTC), not the business date.
- A bank transfer with no ledger posting yet is a pending item. If it is still pending at the next run, it becomes `pending_stale`, which is the existing rule.
- INV-8, checked at each run and by a minute job: the sum of `customer:*` credits, times 10,000, must be at most (`treasury_usdc` plus `deposit_usdc`) times 10,000, plus `dust_base`, plus (`bank_cash` plus `ramp_in_transit`) times 10,000. All values are base units taken from ledger balances. A failure records `backing_shortfall`, with liabilities as the expected amount and assets as the actual amount.
- The minute job exports `drizzle_invariant_ok{invariant="INV-8"}`, which is 1 when the invariant holds and 0 when it does not.
- A rerun of the same date gives the same result and no duplicate exceptions.

## Consequences

- Recon makes an HTTP call to bank-sim. It still has no RPC URL to the chain.
- A shortfall of one base unit is a failure. The tests cover an exact pass and a one-unit shortfall.
- Dust and funds in transit count toward backing, so they cannot hide a shortfall.
- Recon's minute job is a second runtime check of INV-8, beside the ledger's own invariant job.

---
status: accepted
---

# card-auth: the void mark gets 250 ms, and its pool is never pinged

## Context

Decided by Denton's lead, 2026-12-09, after `make load` ran red. About 700 of 30,000 taps got no reply or a 91. For each, card-auth logged that policy had spent its 20 ms budget ("authorization not completed, marking it void") and about 21 ms later that the mark failed ("could not mark the message void_pending, sending no reply: timeout"). The mark already runs on its own pool and its own context, as [ADR 0047](0047-card-auth-dedupe-void-and-reversal-flow.md) says, and the error shows the update was sent and Postgres did not answer within 20 ms: the same stall that spent policy's budget on the shared test Postgres. When the mark fails there is no reply by design, so the tap waits for the network's retry. Two things made it worse. pgxpool pings a connection that was idle for over a second before it hands it out, one more round trip inside the 20 ms for almost every mark. And a query that times out destroys its connection, which the pool refills slowly.

The network's reply timeout is 2 s (`DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT`). The 80 ms deadline bounds the decision, not the sending of a 91. A 91 only goes out after the mark is durable and replies are built from the row, so a longer mark can never turn a decline into an approval.

## Considered Options

1. Raise the mark budget (still `DRIZZLE_CARD_AUTH_MARK_BUDGET`).
2. Tune the mark pool: no ping on acquire, and idle connections kept.
3. Retry the mark once on a new connection inside the 20 ms. Rejected: more code, and a stall that outlasts 20 ms outlasts the retry too.

## Decision

Options 1 and 2 together.

- The default mark budget is 250 ms. The 91 then leaves at most 80 ms (deadline) plus 250 ms (mark) after receipt, 330 ms, against the 2 s reply timeout, and 250 ms is an order of magnitude over the 20 ms that failed. It stays configurable. This supersedes only the "fresh 20 ms context" for the mark in ADR 0047 (its sentence is marked); everything else there stands, including no reply when the mark itself fails.
- The stale-claim point of a duplicate waiter is the deadline plus the mark budget, not a fixed 20 ms: past its deadline the owner may still be marking for the whole budget, and a takeover then would run the steps again. The waiter's cap is three deadlines plus the mark budget, so it still reaches that point and still stops waiting.
- The mark pool keeps four connections, all connected at start (`MinConns`, `MaxConns` and `MinIdleConns` equal), and skips the ping on acquire. Its size stays: a burst of marks is short statements, and four connections serve them in turn well inside the budget.

## Consequences

- A tap that hit a short stall now gets its 91 instead of silence. `make load` still counts a 91 as an error (its rule is unchanged), so the run stays red until policy and the ledger no longer overrun 20 ms and 30 ms under that load; that latency is the next thing to look at.
- A takeover of a row whose owner died waits 250 ms past the deadline instead of 20 ms.
- A mark connection that Postgres closed (a restart) fails one mark with no reply, once per connection, and is replaced. The network's retry covers that tap.
- Tests: `TestAuth_MarkBudget_Default_91SurvivesAStall` (row-lock stall of 60 ms), `TestAuth_DuplicateWaiter_OwnerStillMarking_NoTakeover`, `TestAuth_DuplicateWaiter_DeadOwner_TakesOverAtDeadlinePlusMarkBudget` and `TestMarkPoolConfig_FullIdleAndNeverPinged`.

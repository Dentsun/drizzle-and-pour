---
status: accepted
---

# A refused token spend releases its transaction before the reason is read

## Context

`spendAndStore` (network-sim, acquirer path) runs the token spend and the authorization insert in one transaction, holding one pool connection. When the conditional update matches no row, it calls `whyRejected`, which reads the token through the pool, and the transaction is still open until the deferred rollback. With every pool connection held by such a transaction waiting for a second one, no read can return. The sprint-4 release CI hit this in `TestAcquirer_Authorize_TwoKeysOneToken_OneWins`, which hung until the five-minute test timeout on a runner whose pool had four connections. On a pool of two connections the same race stops with all six racers still waiting.

## Considered Options

1. Roll the transaction back before `whyRejected` runs. The reason is a diagnostic read of the token row, not part of the spend, so it does not need the transaction.
2. Run `whyRejected` on the transaction (`q` instead of `s.q`). It also breaks the cycle, but keeps a connection held for a read that decides nothing.
3. Enlarge the pool so the racers cannot exhaust it. This hides the shape rather than removing it, and any larger race can still hit it.

## Decision

Option 1. `spendAndStore` rolls back before it returns the `whyRejected` error. The message is unchanged: a token another request spent in between still reads as already used.

Audit of the same shape across `sims/network-sim`: every other transaction (`queue`, `CloseDay`, `insertAuthorization` and its helpers, `SetMerchantKeys`, `SetMerchantOrigins`, the watcher's `Poll` and `scan`) reads only through the transaction's own `Queries`. None needs a change.

## Consequences

- A refused spend holds its connection for the spend only. The reason read may run after the rollback, so it sees whatever committed by then, as it did before.
- Regression test: `TestAcquirer_Authorize_TwoKeysOneToken_OneWinsOnTwoConnections` (sims/network-sim/internal/api). It fails on the old code with "6 of 6 racers still waiting after 30s" and passes after the fix.

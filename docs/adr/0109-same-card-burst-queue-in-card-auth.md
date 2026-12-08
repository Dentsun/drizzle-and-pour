---
status: superseded in part by 0119 (the production-budget race assertion)
---

# Same-card burst: a per-card queue in card-auth

## Context

Decided by Denton, 2026-12-07. Its production-budget race assertion is superseded by [ADR 0119](0119-same-card-burst-race-split-at-production-budgets.md) (at most one approval, the rest 51 or 91, no leaked hold); the queue and the rest of this decision stand. Many taps on one card at once all reach the same policy limit row and the same ledger balance row, and the row locks serialise them. Under the production budgets (an 80 ms authorization deadline, a p99 of 100 ms) the tail of a burst misses the deadline and is declined with a 91 although the funds were there. Today's same-card race test runs with relaxed budgets for this reason. The database conditional updates (ADRs 0029 and 0045) already guarantee that approvals never exceed the funds (INV-4); the problem is waiting at the row, not correctness.

## Considered Options

1. A per-card in-memory queue in `card-auth`, ahead of the policy and ledger calls, with a bounded depth per card. A tap past the bound is answered 91 at once. The conditional updates stay the authority. The locked sections in policy `Authorize` and ledger `PlaceHold` are also shortened.
2. Shorter locked sections alone. Rejected: the queue stays at the row, so a long enough burst still misses the deadline.
3. Higher production budgets. Rejected: the 80 ms deadline and the 100 ms p99 are the contract with the network.
4. Accepting a 91 under burst. Rejected as the plan, kept as the fallback: if measurement shows the fixes cannot meet the budgets, the burst test asserts one approval and bounded declines, by a superseding ADR.

## Decision

Option 1. A queued tap holds no database transaction while it waits. The queue only orders work; it never approves on its own, and the void mark still lands for each 91. A measurement runs before the fixes and sets how far they go. If it shows the queue is not enough, the change is recorded by a superseding ADR, not silently.

## Consequences

- The queue is exact for one `card-auth` replica. With two replicas the queues are independent, and the database still refuses a second approval (INV-4 holds either way).
- Memory per card is bounded by the depth limit; an excess tap costs one decline, not a wait.
- A same-card burst test at the production budgets gates `make load`.

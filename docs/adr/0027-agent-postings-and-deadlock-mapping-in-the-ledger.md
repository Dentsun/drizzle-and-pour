---
status: accepted
---

# Agent funding postings and deadlock mapping in the ledger

Decided by Denton, 2026-12-04. Two small ledger changes land before any M2 service is built.

**Agent postings.** The posting-rule table gains `agent_allocate` and `agent_return`, and the chart gains sub-accounts coded `customer:<account>:agent:<agent>`. Both postings move money between a customer's main account and one of that customer's own agent sub-accounts, are funds-checked the way `adjustment` is, and are refused when the two accounts belong to different customers. A property test shows that agent postings never move money between customers, and the usual duplicate-request and concurrent-request tests cover them. Holds, clearing and the backing check need no change, because an agent sub-account is just a customer account to them.

**Deadlock mapping.** A Postgres deadlock (`40P01`) or serialization failure (`40001`) now surfaces as gRPC `ABORTED`, not `Internal`, so a caller knows a retry with the same key is safe. [ADR 0021](0021-capture-claim-order-and-reserved-reference-keys.md) named this as its open risk. The failing test comes first, per the regression rule.

## Considered Options

- **Defer the agent postings until Allowance's card path needs them:** nothing built without a caller. But `policy`'s agent spender would be untested against real funds, and the ledger would be reopened later. Rejected: building them now is small and the ledger's posting rules are fresh.
- **Keep a budget counter in `policy` instead of a sub-account:** no ledger change, but the ledger would no longer cap an agent itself, and the cap could drift from the money. Rejected.
- **Leave deadlocks as `Internal`:** no change, but callers cannot tell a retryable failure from a bug. Rejected.

## Consequences

One exception: a deadlock on a single hold inside `ExpireHolds` stays folded into that call's aggregate `Internal` error, because the call reports per-hold failures together. This is the first PR of M2. Allowance's later card path relies on these two postings. The ledger README and the design tables gain the new account code and posting types.

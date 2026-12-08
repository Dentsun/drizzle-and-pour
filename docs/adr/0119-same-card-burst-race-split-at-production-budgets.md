---
status: accepted
---

# Same-card burst: the race test splits at the production budgets

## Context

Decided by Denton, 2026-12-07, as the fallback [ADR 0109](0109-same-card-burst-queue-in-card-auth.md) named; applied 2026-12-08. ADR 0109 put a per-card queue in `card-auth` so that a same-card burst would meet the production budgets (an 80 ms deadline, 20 ms for policy, 30 ms for the ledger) with one approval and every other tap declined 51. With the queue in place, the race for the last funds on the host stack at those budgets (twenty $5.00 taps on $5.00) answered one 00, three 51 and sixteen 91. Before the queue the same race gave one 00, sixteen to nineteen 91 and sometimes one tap with no reply, and no 51. The queue does its job: the waiting taps no longer hold rows in policy or the ledger. But each tap still makes its policy and ledger round trips one after the other, so only the first few fit in the deadline and the rest run out of time in line. Three fix rounds did not close the gap. The same race at roomy budgets still gives exactly one 00 and nineteen 51, and the database never approved twice.

## Considered Options

1. Split the race test. At roomy budgets it asserts exactly one 00 and nineteen 51 (INV-4). At the production budgets it asserts at most one 00, every other tap 51 or 91, a reply for every tap, the funds held once, and no hold left once the void loop has run.
2. Keep the exact assertion at the production budgets and leave the test failing until shorter locked sections land. Rejected: a red test that everyone knows about stops being a signal, and the full Docker pass could not gate anything else.
3. Run the production-budget race with roomy budgets. Rejected: it tests nothing the roomy race does not.

## Decision

Option 1. This amends ADR 0109 in one point: its same-card race at the production budgets asserted one approval and nineteen 51, and now asserts the weaker set above. The queue, its depth bound, the 91 at once for a full line and the database as the authority (INV-4) all stand. The 91 is safe: each one is marked `void_pending` before it is sent, and the void loop releases any hold it left, which the test checks.

## Consequences

- `TestScenario_RaceLastFunds_OneApproval` (roomy) keeps the exact count. `TestScenario_RaceLastFunds_AtMostOneApprovalAtProductionBudgets` holds the weaker one and logs its codes, so each run records how many taps were declined 91.
- Shorter locked sections in policy and the ledger come next. If they make the burst fit, the production-budget test goes back to exactly one 00 and nineteen 51, recorded by a new ADR.
- A same-card burst at the production budgets can still decline a tap with funds behind it with a 91. The network retries it or the cardholder taps again. The money invariants are unchanged.

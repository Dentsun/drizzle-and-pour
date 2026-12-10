---
status: accepted
---

# The CLI's race scenario checks the production-budget rule

Picked by the lead on Denton's "you can pick for me", 2026-12-10, after a README test round found the gap. Applies [ADR 0119](0119-same-card-burst-race-split-at-production-budgets.md) to `drizzlectl`.

## Context

ADR 0119 split the end-to-end race for the last funds in two. At roomy card-auth budgets it asserts exactly one 00 and nineteen 51. At the production budgets (an 80 ms deadline, 20 ms for policy, 30 ms for the ledger) it asserts at most one 00 and every other tap 51 or 91, because the taps wait in card-auth's per-card line and the tail of the line runs out of deadline. `drizzlectl scenario race-last-funds` kept the exact check. The Compose stack runs card-auth at its defaults, which are the production budgets, so on that stack the command failed about half its runs while the money was right: one hold, no second approval.

## Considered Options

1. **The CLI checks the production-budget rule (chosen).** At most one 00 (INV-4), every other tap 51 or 91, and any other code or a missing reply fails. It prints one `race` line with the count of each, so a run records how many taps ran out of time.
2. **Keep the exact check and document that it needs roomy budgets.** Rejected: the command is how a reader checks the race on the stack the quick start brings up, and it would be red there.
3. **Raise the default deadline.** Rejected: it hides the production budget the latency gate and the burst report measure.

## Decision

Option 1. The roomy end-to-end test keeps the exact count; the CLI matches the production-budget test.

## Consequences

- A tap declined 91 with funds behind it passes the command. The 91 is safe: card-auth marks it `void_pending` before it replies, and the void loop releases any hold it left (ADR 0119).
- The CLI does not wait for the void loop or check the hold count. It prints the account's status, which shows the holds, and the end-to-end test checks that no hold is left.
- When shorter locked sections in policy and the ledger make the burst fit the deadline, a new ADR returns both checks to exactly one 00 and the rest 51.

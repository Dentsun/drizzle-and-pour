---
status: accepted
---

# make load keeps the same-card burst

Picked by the lead on Denton's "you can pick for me" and his approval to run `make load`, 2026-12-10. Closes the open question left when the burst task was held out of sprint 6.

## Context

The burst task adds a same-card burst to `make load`: after the main run, 50 taps at 25 a second on one card funded for one tap, judged on its own rule (exactly one approval, every other tap 51, no 91 and no missing reply) and its own p99 (at most 100 ms). It also repeats the warm-up up to three times and adds an unjudged full-rate ramp before the main run. It was held back because `make load` failed on its branch. The same failure was then found on plain `dev`: the main run (100 taps a second for five minutes) answers a few hundred to a few thousand taps 91 or not at all on this machine, while the invariants stay clean.

On 2026-12-10, `make load` on `dev` failed with 3,344 errors and p99 111.6 ms. On the burst branch merged with `dev`, from a clean stack, it failed with 531 errors (504 answered 91) and p99 76.4 ms. The burst passed: 1 approval, 49 declined 51, no errors, p99 25.8 ms. The ramp approved 300 of 300.

## Considered Options

1. **Keep the burst and merge it (chosen).** It measures a case the main run cannot (one card hit fast, at the production budgets) and it passes. The main run's errors predate it and stay a separate open problem.
2. **Drop the burst.** Rejected: it passes, and it is the only load-level check of the per-card queue.
3. **Hold it until the main run is green.** Rejected: the two are independent, and a passing check waiting on an unrelated failure only goes stale.

## Decision

Option 1. `make load` runs the warm-up, the ramp, the main run and then the burst, and fails if either judged run fails.

## Consequences

- `make load` stays red on this machine until the main run's 91s are fixed. It is not a release gate (as before). The card-auth log points at the void mark timing out at 100 taps a second.
- The burst's exact rule (no 91) is stricter than the end-to-end race at the production budgets ([ADR 0119](0119-same-card-burst-race-split-at-production-budgets.md)), because it taps at 25 a second rather than all at once.

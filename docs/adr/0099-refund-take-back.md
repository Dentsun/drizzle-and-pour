---
status: accepted
---

# Refund take-back

## Context

Decided 2026-12-07 as a planning pick under Denton's delegation, approved with the sprint 5 plan. ADR 0088 says a refund takes back the interchange on its purchase, pro rata. This ADR fixes how that share is worked out, where it is stored, and how it appears in the clearing file.

A refund returns money to the cardholder. The fee the issuer earned on that money should come back too. Otherwise the day's net position does not match the purchases, refunds and fees that happened.

## Considered Options

- **Negative interchange on the refund line:** rejected. The pour service refuses negative amounts, and the file schema says zero or more.
- **A separate trailer field for take-backs:** rejected. It adds a schema field for a number the trailer can already carry.
- **Half-up pro rata on each refund alone:** rejected. Rounding each refund on its own can leave the take-backs of a fully refunded purchase short of, or above, its interchange.
- **Recompute the share at each cut:** rejected. A rule change would then rewrite the history of earlier days.
- **Cumulative per lifecycle, rounded half up, stored at cut (chosen).**

## Decision

- At the day cut, each refund's take-back is worked out in sequence order within its lifecycle.
- Let `cum_refund` be the refunded total up to and including the refund, `cum_captured` the captured total up to and including it, and `earned` the interchange earned on those captures. The take-back is `half_up(cum_refund * earned / cum_captured)`, minus the take-backs already given for the lifecycle.
- Arithmetic is integer only. The product must not overflow: compute it in 128 bits or with a big integer.
- If the lifecycle's captured total is zero, the take-back is zero.
- Captures from earlier days use their stored interchange. A take-back is stored on the refund's record at cut and is never recalculated.
- The file's refund line carries the take-back: zero or more, and at most the refund's amount.
- The trailer's interchange is the purchases' interchange minus the refunds' take-back. So `net = purchases - refunds - interchange` keeps its form.
- Once a purchase is fully refunded, its take-backs add up to its interchange exactly, and never more.
- Each refund's ledger entries still balance, with or without a take-back (INV-1).

## Consequences

- Sprint 4 code rejects a refund line that carries interchange. That rule is replaced by this one, and the change says so.
- Net positions change on any day with refunds.
- The take-back is worked out from stored values only, so a mode change never changes it.
- The rounding rule is the same one used for purchase fees (ADR 0088), so one rule covers both.

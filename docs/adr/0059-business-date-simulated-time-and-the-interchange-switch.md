---
status: accepted
---

# Business date and simulated time, and the interchange switch

Decided by Denton, 2026-12-05, and amended on 2026-12-06 (pickforme, with Denton's approval of the run) so that hold expiry follows the same date. It lands with the first `network-sim` clearing task.

## Context

Clearing happens once a day and holds expire after days. A demo cannot wait days, so something must advance time. The date is part of several idempotency keys (the workflow ID, one clearing file per date, `pour`'s file table), so it can only move forward. The first plan had `network-sim` own the date but left `card-auth` setting a hold's expiry from the real clock. After seven simulated closes a new hold could then expire at the very next close, which is wrong.

Interchange, the fee the issuer earns on a purchase, also needs a decision. Its real business rules (rates by merchant category, caps) are deferred to the last sprint, but the plumbing (the field, the split posting, the net) is needed now.

## Options considered

- **A shared clock offset, read by every service:** one place to fast-forward, but every service reads it, and a wrong offset moves money-affecting times everywhere. Rejected.
- **`network-sim` owns the date, `card-auth` keeps the real clock:** simplest, and wrong, as described above. Rejected.
- **`network-sim` owns the date and sends it to `card-auth`:** one clock for both clearing and expiry. Chosen.
- **Interchange always on, or on from an environment variable only:** always on adds fee rules to every flow before they are defined; an environment variable alone cannot be flipped by a running test suite. Rejected for a runtime switch that starts off.

## Decision

- `network-sim` owns the business date. It starts at the real UTC date and advances by one day each time a day is closed. `pour` passes the end of the business date (UTC) as the `as_of` time when it expires holds.
- `network-sim` sends the open business date in DE15 (MMDD) on the 0100 and 0200 messages it builds. `card-auth` sets a hold's `expires_at` from that date plus the hold life for the merchant category. When DE15 is absent it uses the real clock, as before. DE15 carries no year, so the year is the candidate nearest the real clock; a date around New Year picks the right one.
- The interchange flat rate is 1.5% of the amount plus 5 cents, rounded half up to the cent and capped at the amount (the ledger refuses interchange above the amount). It sits behind a runtime switch with two values, `off` and `flat`, read and set through the control API. An environment variable sets only the starting value, and the default is `off`. Interchange is computed when the day is cut, not when a capture is queued, so one day's file is consistent.
- With the switch off, `interchange_minor` is 0 and the interchange entry is left out of the clearing posting, which the ledger already accepts.

## Consequences

- Scenarios do not depend on real time or on each other's order, but they do share one forward-only date on a given stack. A test that expects the date to be "today" is wrong after any close. One scenario deliberately repeats a split shipment after a seven-day advance to prove order independence.
- Holds placed through the simulator expire by simulated time, and holds placed by a real ISO 8583 client without DE15 expire by the real clock.
- The ISO profile gains DE15 as a fixed four-digit numeric field.
- Interchange stays at zero in every report until someone turns the switch on, so the net equals purchases less refunds by default.

## Revisit when

Interchange business rules are defined (a rate table by merchant category, caps, an agent-card rate), at which point the flat rate and this switch are replaced. Also revisit if a second network or a real network connection supplies its own dates.

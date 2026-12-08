---
status: accepted
---

# Reservation tombstone for a release that arrives before its authorize

## Context

Decided by Denton, 2026-12-07. A release event can reach `policy` before the authorize it releases (events and the authorize path are separate). The release then finds no reservation row and does nothing; the late authorize reserves the daily limit and nothing frees it. Only the stuck-reservation gauge shows it.

## Considered Options

1. A release that finds no row writes a released tombstone for (lifecycle, DE11) in `reservations`. A late authorize on a tombstone reserves nothing and is answered 05 with no hold, and the reply is stored under the idempotency key (INV-5). This has the shape of the per-increment marker of [ADR 0037](0037-one-void-per-increment.md).
2. A separate tombstone table. Rejected: a second row to keep in step with `reservations`.
3. The stuck gauge alone. Rejected: the status quo leaks the limit until expiry.

## Decision

Option 1. The answer is 05, not an approval: a reversed approval must not be honoured.

## Consequences

- No limit leaks and no hold is created for an authorize that was already released.
- A replay of the same authorize returns the stored 05.
- The policy README and its rule-order table gain the tombstone case.

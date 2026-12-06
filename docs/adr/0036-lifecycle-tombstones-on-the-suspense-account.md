---
status: accepted
---

# Lifecycle tombstones stay on the suspense account

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

A reversal can arrive before the authorization it cancels. The ledger then writes a tombstone: a `holds` row with status `reversed` and zero amounts, so a late `PlaceHold` for that lifecycle fails (ADR 0018). `holds.account_id` is NOT NULL, and `ReleaseHoldRequest` names no account, so the tombstone is attached to the seeded `suspense` account. It is never active, so it counts in no balance.

The tombstone stays on `suspense`.

## Considered Options

- **Keep it on `suspense` (chosen).** Works today and is tested. Balances cannot see it.
- **An optional `account_id` on `ReleaseHoldRequest`.** `card-auth` often knows the account, but a reversal can arrive before `policy` has resolved the card, so the field would sometimes be empty anyway. Rejected.
- **A nullable `holds.account_id` for tombstones.** Honest about "no account", but it weakens a NOT NULL that every other hold relies on, and it needs a migration. Rejected.

## Consequences

- `ListHolds` on `suspense` shows tombstones.
- `CaptureHold` on a tombstoned lifecycle must post to the request's `account_id`, never to `hold.account_id`.
- `card-auth` must check a replayed `PlaceHold`'s status before approving, because a replay can return a `reversed` hold with no error. A void loop treats `HOLD_NOT_ACTIVE` as final.
- Switching later means a migration plus a proto field, if the borrowed account ever causes trouble.

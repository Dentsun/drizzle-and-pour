---
status: accepted
---

# The ledger voids each increment once

Enforcing this in the ledger was picked on Denton's delegation ("pickforme") and confirmed by him on 2026-12-04. The schema shape (a `voids_key` column and a partial unique index) was picked by Claude during the sprint run on 2026-12-05 and awaits Denton's confirmation at review.

Voiding an increment releases that increment's amount (ADR 0018). The ledger did not remember that it had done so. Voiding the same increment twice under two different release keys released its money twice, which freed base-authorization money the network still treats as approved: place 2000, increment 300 (`inc:L1:1`), `ReleaseHold` naming `inc:L1:1` under key A, then again under key B, and held ended at 1700 instead of 2000. The caller (`card-auth`) derives the release key from the increment key, so today it never sends two keys, but that is a convention in one caller. M2 adds retry paths and the ledger should not depend on it.

An increment is now voided once per hold, whatever release key the void arrives with.

## Decision

- `hold_events` gets a nullable column `voids_key`, allowed only on `reverse` rows. The first void of increment key K that the ledger records on a hold writes its `reverse` row with `voids_key = K`. A partial unique index on `(hold_id, voids_key) where voids_key is not null` backs it.
- The first void decides, even when it released 0 (the increment never landed, and a tombstone was written under K).
- A later void of K under another release key stores a `reverse` row with amount 0 and no `voids_key`, then returns the hold as it is: no hold update, no balance update, no `hold.released` event. This holds on an ended hold too. The release key is still claimed, so reusing it later replays the void (INV-5). The reply is the hold as it is now, like any `ReleaseHold` replay, not a snapshot of the first void's result.
- The hold row lock that `ReleaseHold` already takes before it looks at the increment queues concurrent voids of one increment, and at READ COMMITTED each one sees the previous one's committed marker. The unique index is the backstop: it cannot fire under the lock, so a violation is an error and not a replay (the claim names its arbiter, `on conflict (idempotency_key)`, instead of a bare `do nothing`).
- The release key's row, the marker, the hold update, the balance update and the outbox event commit in the one transaction the call already uses.

## Considered Options

- **A marker column and a partial unique index on `hold_events` (chosen).** One table, one lock, no new lock or isolation level, and the database refuses a second marker even if the code is wrong.
- **Rely on the caller deriving the void key.** Rejected: a convention in one caller, not a guarantee, and it gives no protection against a retry path that picks a new key.
- **A separate `increment_voids` table.** Rejected: a second place to check and a second row to keep in step, as ADR 0018 already rejected for tombstones.
- **A marker row under a reserved key prefix.** Rejected: callers choose their keys freely, so a caller key can collide with the prefix.
- **Update the increment's own event row.** Rejected: it needs `UPDATE` on `hold_events`, which is insert-only (INV-3).

## Consequences

- It amends the increment-void paragraph of ADR 0018, which stays as written.
- Void rows written before this migration carry no marker, so a second void of an increment that was voided before it is not recognised. No deployed database exists, so there is no backfill.
- A void with no hold at all still leaves no trace (ADR 0018's open case stays).
- Migration `00002_one_void_per_increment.sql`; `ledger_app` keeps its `select, insert` grant on `hold_events`, so no grant changes.
- Tests: `TestReleaseHold_IncrementVoidedTwiceDifferentKeys_ReleasesOnce` (the regression test, replacing the test that asserted held 1700), `TestReleaseHold_IncrementVoidedTwiceOnAnEndedHold`, `TestReleaseHold_IncrementVoid_Concurrent`, the case "second void of an increment already voided under another key" of `TestReleaseHold_DuplicateReturnsStoredHold` (its duplicate and concurrent rule), `TestProperty_VoidsReleaseOnlyTheIncrementsTheyName` and `TestDB_SecondVoidOfAnIncrementRejected`.

---
status: accepted
---

# Hold voids, tombstones and expiry

- **Whole-authorization void:** `ReleaseHold` for a lifecycle ID with no hold inserts a `holds` row with status `reversed` and zero amounts. A later `PlaceHold` fails with `LIFECYCLE_REVERSED`.
- **Increment void:** a timed-out incremental is voided on its own. `ReleaseHold` takes the increment's key and amount. If the increment was applied, the ledger releases exactly its amount. If not, the ledger inserts a `tombstone` row in `hold_events` under the increment's own key, so a late `IncrementHold` hits the unique key and fails. The void's key is derived from the increment's key, so retrying it is safe. With no hold at all the void does nothing, since an increment cannot apply without a hold.
- **Expiry:** `ExpireHolds(as_of)` takes the cut-off from the caller (through `platform/clock`), never from `now()`. Each hold expires in its own transaction, keyed `expire:<as_of date>:<hold id>`.

## Considered Options

- **Void by lifecycle ID, releasing the whole hold:** a failed top-up would free the original authorization the network still treats as approved. Rejected.
- **A separate tombstones table:** same behaviour, two places to check. Rejected.
- **`now()` inside the ledger, or one big expiry transaction:** expiry could not be tested with a fake clock, and many balances would lock at once, breaking the lock order. Rejected.

## Consequences

A void that overtakes both a base authorization and its increment is not covered; one network connection does not produce that sequence. The code marks it with a `shortcut:` comment.

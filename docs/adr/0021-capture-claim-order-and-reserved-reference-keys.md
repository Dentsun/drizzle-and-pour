---
status: accepted
---

# Capture claim order and reserved reference keys

Accepted. Taken without asking during the M1 run; ratified by Denton, 2026-12-04.

## Context

`CaptureHold` posts a clearing transaction and returns `overdrawn`: whether the customer's available funds (`posted - held`) are below zero afterwards. A repeat of the call must return the same answer, but the balance has moved on by then, so the flag has to be stored. `transactions` is insert-only for the service role (INV-3), so the flag must be known when the row is inserted, which means reading the customer's balance before the insert. Every other write claims its idempotency key first and locks balances afterwards.

Two facts rule out claiming first. The flag needs the balance before the insert. And the customer row sorts after `network_payable` and `interchange_revenue` (seeded IDs are lowest), while a `refund` posting locks `network_payable` first and the customer last; locking the customer early in a capture would invert that order and deadlock.

## Considered Options

- **Claim first, as everywhere else, and drop the stored flag:** a repeat would recompute `overdrawn` from today's balance, which can differ from the first answer. Rejected.
- **An advisory lock on the key, then claim first:** serializes duplicates before any row lock, but adds a second locking mechanism beside the row locks for no gain over the hold row lock and the first balance row lock. Rejected.
- **Lock, then insert (chosen):** lock the hold row, lock every balance row the clearing touches in one ascending-ID statement, read the customer, compute the flag, insert the transaction, then write the hold event, entries, balances and hold.
- For the stored facts: **columns on `transactions`** (a migration for two ledger-private values) or **a side table** (a second row to write and join). Both rejected for a reserved prefix in the existing `reference` jsonb.

## Decision

- `CaptureHold` locks the hold, then the balance rows ascending, then inserts. Duplicates queue on the hold row, or on the first balance row for a force post, and then meet the unique index, which stays the arbiter: a repeat reads the stored transaction and returns its stored `match_kind` and `overdrawn`.
- The ledger stores `match_kind` and `overdrawn` in the clearing's `reference` under `ledger_match_kind` and `ledger_overdrawn`, beside `lifecycle_id`. `PostTransaction` refuses any caller reference key starting with `ledger_`, so a stored value is always the ledger's own; `CaptureHold` takes no reference, it builds its own.

## Consequences

- A `PostTransaction`, or a hold call on another hold of the same customer, that reuses a capture's key string can deadlock with it (the capture waits on the key while holding the customer's balance row). Postgres aborts one, which surfaces as `Internal`. Caller key namespaces (`clr:`, `hold:`, `inc:`, `expire:`) keep this away in practice; mapping `40P01` to `ABORTED` is the upgrade. Not tested.
- `PostTransaction` rejects a key prefix it used to accept.
- Reading the stored facts means decoding `reference`; a future column is a small migration if they are ever queried.

# ledger

Core service, both paths. Milestone M1.

## Job

Double-entry postings, holds and balances. The source of truth for money. It knows no business rules: it doesn't know what a card is.

## Interfaces

- **Serves:** gRPC: `CreateAccount`, `PostTransaction`, `PlaceHold`, `IncrementHold`, `ReleaseHold`, `CaptureHold`, `ExpireHolds`, `GetBalance`, `ListTransactions`, `ListHolds`, `TrialBalance`.
- **Calls:** Nothing.
- **Events:** Consumes `deposit.confirmed`, `sweep.confirmed`. Publishes `hold.placed`, `hold.changed`, `hold.released`, `transaction.posted`, `account.overdrawn`.

## Data

`accounts`, `balances`, `transactions`, `entries` (append-only), `holds`, `hold_events`, `outbox`, `inbox`.

## Failure modes

- Unbalanced transaction: rejected at commit by a deferred trigger (INV-1).
- Update or delete of an entry: impossible, the role has no such grant (INV-3).
- Overspend by authorization: the funds check and the hold are one conditional statement (INV-4).
- Deadlocks: balance rows are locked in account-ID order.
- Repeated call: the same idempotency key returns the stored result (INV-5).
- Release before hold: a tombstone (`reversed`, zero amounts) makes a late `PlaceHold` fail with `LIFECYCLE_REVERSED`.

## Layout

- `cmd/ledger/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

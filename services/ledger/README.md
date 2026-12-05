# ledger

Core service, both paths. Milestone M1.

## Job

Double-entry postings, holds and balances. The source of truth for money. It knows no business rules: it doesn't know what a card is.

## Interfaces

- **Serves:** gRPC (`proto/drizzle/ledger/v1/ledger.proto`): `CreateAccount`, `PostTransaction`, `PlaceHold`, `IncrementHold`, `ReleaseHold`, `CaptureHold`, `ExpireHolds`, `GetBalance`, `ListTransactions`, `ListHolds`, `TrialBalance`. Each RPC has its own `XxxResponse` message and the enum values carry a prefix, because `buf lint` (STANDARD) requires both. A refusal is a gRPC status whose details hold one `LedgerError` with a typed `Reason` (for example `REASON_UNBALANCED`; this README and the design doc use the bare names as shorthand).
- **Calls:** Nothing.
- **Events:** Consumes nothing (`treasury` posts deposits and sweeps by `PostTransaction`, ADR 0019). Publishes `hold.placed`, `hold.changed`, `hold.released`, `transaction.posted`, `account.overdrawn` (not built yet).

## Data

`accounts`, `balances`, `transactions`, `entries` (append-only), `holds`, `hold_events`, `outbox`. There is no `inbox`: the ledger consumes no events. Design and reasoning: `docs/ledger-design.md`.

## Run it

The service connects as the `ledger_app` role, never as the table owner. Compose creates the role on the first start of a data volume (`deploy/compose/postgres/init/02-ledger-role.sh`); the migration refuses to run without it, and `make migrate` runs as the owner.

```sh
make up && make migrate                  # Postgres with the ledger database, role and schema
go run ./services/ledger/cmd/ledger      # gRPC on :9101
```

The server has no reflection, so with [grpcurl](https://github.com/fullstorydev/grpcurl) installed, pass the proto file:

```sh
grpcurl -plaintext -import-path proto -proto drizzle/ledger/v1/ledger.proto \
  -d '{"idempotency_key": "cap-1", "type": "capital", "business_date": "2026-12-04", "entries": [{"account_code": "treasury_usdc", "direction": "DIRECTION_DEBIT", "amount_minor": 100}, {"account_code": "equity_capital", "direction": "DIRECTION_CREDIT", "amount_minor": 100}]}' \
  localhost:9101 drizzle.ledger.v1.LedgerService/PostTransaction
```

A data volume created before this role existed needs it once: `docker compose -f deploy/compose/compose.postgres.yml exec postgres psql -U drizzle -d postgres -c "create role ledger_app login password 'ledger_app'"`, or `make down && make up`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `DRIZZLE_LEDGER_ADDR` | `:9101` | gRPC listen address |
| `DRIZZLE_LEDGER_PG_USER`, `_PASSWORD`, `_DATABASE` | `ledger_app`, `ledger_app`, `ledger` | Database login. Never falls back to `DRIZZLE_PG_USER`, which is the table owner |
| `DRIZZLE_PG_HOST`, `_PORT` | `localhost`, `5432` | Shared with every service |

The health service reports `drizzle.ledger.v1.LedgerService` as `SERVING` only while Postgres answers.

## Proof recipes

Connect as the service role (use the password from `env.example`):

```sh
docker compose -f deploy/compose/compose.postgres.yml exec -e PGPASSWORD=ledger_app postgres psql -h 127.0.0.1 -U ledger_app -d ledger
```

1. **Unbalanced is refused** (INV-1). Debit 100, credit 99, then commit:

   ```sql
   begin;
   with t as (
     insert into transactions (idempotency_key, type, business_date, reference)
     values ('demo-unbalanced', 'capital', current_date, '{}') returning id)
   insert into entries (transaction_id, account_id, direction, amount_minor)
   select t.id, a.id, v.dir, v.amt from t,
     (values ('treasury_usdc', 'D', 100), ('equity_capital', 'C', 99)) as v(code, dir, amt)
     join accounts a on a.code = v.code;
   commit;   -- ERROR:  transaction ... is unbalanced
   ```

2. **History can't be edited** (INV-3). Both fail with `permission denied for table entries`:

   ```sql
   UPDATE entries SET amount_minor = 1;
   DELETE FROM entries;
   ```

## Idempotency

`PostTransaction` is keyed by `idempotency_key` and `CreateAccount` by `code`. A repeat returns the same result as the first call, field for field (same transaction ID, entries, `created_at`), and has no second effect.

- **The key's unique index is the lock.** `PostTransaction` inserts the `transactions` row first, with `on conflict (idempotency_key) do nothing`, before any entry or balance work. A concurrent duplicate waits on that index until the first request commits or rolls back. The conflict has no target, so a duplicate that reaches the `reverses` index first is absorbed too; when the key is still free after such a conflict, another key already reversed that transaction and the answer is `INVALID_POSTING`. If the first committed, the insert returns no row and the duplicate reads the stored transaction and entries. If the first rolled back (for example `INSUFFICIENT_FUNDS`), the duplicate's insert succeeds and it proceeds as the original, so a failed request does not burn its key. `CreateAccount` does the same on `accounts.code`.
- **A repeat with a different body gets the first result back unchanged**, with no error and no posting. A request fingerprint that would refuse it is deliberately deferred (design doc section 9); until it exists, callers must not reuse a key for a different request.
- A `reverses` that names an unknown transaction, or one a different key already corrected, is a different cause and stays `INVALID_POSTING`.

The duplicate and concurrent tests for `CreateAccount` and `PostTransaction` use the shared helper `platform/idempotencytest` (`Duplicate`: two sequential calls; `Concurrent`: 20 callers released together; both require the same result string from every call) and then count the effect themselves:

```sh
go test -tags integration -count=1 ./services/ledger/internal/service/ -run 'Duplicate|Concurrent|FailedFirst|RepeatKey|Replay'
```

## Failure modes

- Unbalanced transaction: refused with `UNBALANCED` before any write; if it ever got that far, rejected at commit by a deferred trigger (INV-1).
- Update or delete of an entry: impossible, the role has no such grant (INV-3).
- A posting that does not fit its type, or an unknown type: `INVALID_POSTING`. `CreateAccount` with anything but `customer:<id>` also returns `INVALID_POSTING`, the closest Reason, so a typo cannot create a system account.
- Unknown account code: `ACCOUNT_NOT_FOUND`.
- Customer overdraft: only `clearing` and `ach_return` can debit a customer without a funds check. An `adjustment` may debit a customer only within `posted - held`, in the same `UPDATE` that applies it; otherwise `INSUFFICIENT_FUNDS` and nothing is written.
- Deadlocks: balance rows are updated in ascending account-ID order, one shared function for every posting.
- More than 100 entries in one transaction, or a balance that would leave the int64 range: `INVALID_POSTING`.
- Known gap (design doc section 9, ADR 0017): a balanced pair of entries added later to an already committed transaction passes the trigger, because the `entry_count` seal is deferred on purpose. An unbalancing late entry is refused.
- Known gap: `-0.0` in `reference` replays as `0.0`: `jsonb` numbers have no negative zero. The values are equal, the bytes differ.
- Repeated call (INV-5): see Idempotency above. A repeat of a valid request returns the stored result; a repeat whose body fails validation gets that validation error, because the request is checked before the key is looked up.
- Overspend by authorization (INV-4), holds (INV-6): not built yet (step 1.3).

## Built so far (M1 steps 1.1 and 1.2)

- Schema, the commit-time balance trigger, the `ledger_app` grants and the seeded chart of accounts (`db/migrations/00001_ledger.sql`).
- `CreateAccount`, `PostTransaction` (all twelve types, rule table in `internal/posting`) and `GetBalance` (posted only; `held` is 0 and `as_of` returns `Unimplemented`).
- Idempotent `CreateAccount` and `PostTransaction`: a repeat returns the stored result.
- Every other RPC returns `Unimplemented`.

## Layout

- `cmd/ledger/`: the binary's entry point.
- `internal/posting/`: the rule table and entry validation, pure Go.
- `internal/service/`: the gRPC service; `internal/db/` is generated by sqlc (`make gen`) from `db/queries/`.
- `internal/ledgertest/`: test harness (one Postgres container per test binary, a migrated database per test, pools as owner and as `ledger_app`).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

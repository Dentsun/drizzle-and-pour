# pour

Core service, Pour path. Milestones M3 (clearing) and M5 (settlement).

## Job

Clearing and settlement. Runs the `DailyClose` Temporal workflow; the worker is in the same binary as the gRPC server (ADR 0060).

## What runs now

The day close does its first three steps (ADRs 0064 and 0065):

1. **`FetchFile`** downloads the date's clearing file from network-sim (`GET /v1/clearing-files/{date}`). It hashes the body as served (`sha256`, the file's identity) and the lines before the trailer (`body_sha256`, what the trailer must hold), then stores a copy in which each record's `pan` is replaced by `pan_hmac`, the HMAC under `DRIZZLE_PAN_HMAC_KEY`. The raw body is never stored. The same body fetched twice is one row; a corrected body for the same date is a new row. A body that cannot be parsed (a line that is not JSON, a record without a card number, no trailer, over 64 MiB) is stored without bytes and rejected by step 2.
2. **`ValidateFile`** checks the header (version 1, the requested date), the checksum, the record count, each record (kind, currency USD, amounts, refunds carry no interchange, unique `seq`) and the totals, with every sum checked for overflow.
   - A good file is marked `validated`, its records are stored as `pending`, and the batch points to it. At most one accepted file exists per date.
   - A bad file is marked `rejected`, publishes one `clearing.exception` (`type` `bad_file`, `detail` the failed check), sets the batch `blocked`, and fails the run with the non-retryable `bad_file` error. A close with a corrected file can then start a new run.
3. **`PostRecords`** walks the accepted file's `pending` records in `seq` order. Each one resolves its card through policy's `ResolveCard`, then goes to the ledger under the key `clr:<file_id>:<seq>`:
   - A **purchase** goes to `CaptureHold` on the card's ledger account (an agent card's sub-account, never the main account), with the file's business date. The ledger decides the match: `MATCHED` raises nothing (a tip included), `FORCE_POST` raises `force_post`, `LATE` on a captured hold raises `over_capture`, and any other `LATE` raises `late_clearing`.
   - A **refund** goes to `PostTransaction` (type `refund`): debit `network_payable`, credit the customer's code, which `pour` reads with `GetBalance` by the ledger account ID. Refunds carry no interchange.
   - The record, its `clearing.record.posted` and any `clearing.exception` commit in one transaction, behind an update that only changes a `pending` record.
   - An **unknown card** is not posted: the record becomes `unknown_card`, a `clearing.exception` (`unknown_card`) is published and the batch is `blocked`. The run goes on and completes.

After posting the batch stays `running` (or `blocked`): expiry and the net come next (see Not yet).

**Record states:** `pending` until posting handles it, then `posted` (`match_kind` `matched`, `late` or `force_post` for a purchase, NULL for a refund, and the ledger transaction ID) or `unknown_card` (no match kind, no transaction).

**Batch states:** `running`, `blocked`, `computed` (the last one arrives with the net). `GetBatch` is how a caller sees the outcome, because `CloseDay` does not wait for the run.

## Interfaces

- **Serves:** gRPC `drizzle.pour.v1.PourService` on `DRIZZLE_POUR_ADDR` (default `127.0.0.1:9121`). Ops gRPC, never public.
  - `CloseDay(business_date)` starts workflow `daily-close-<date>` with reuse policy `AllowDuplicateFailedOnly` and returns the batch at once. The date is the idempotency key: a running or completed run comes back as it is, and only a run after a failed one resets the batch to `running`. InvalidArgument for a malformed date, Unavailable when Temporal does not answer.
  - `GetBatch(business_date)`: NotFound when the date was never closed.
  - `ListClearingRecords(business_date)`: the accepted file's records in `seq` order, without the card.
- **Calls:** network-sim over REST, with its own structs; policy `ResolveCard`; ledger `CaptureHold`, `PostTransaction` and `GetBalance`, all through the `gen/` gRPC clients.
- **Events:** publishes `clearing.record.posted` and `clearing.exception` (`bad_file`, `unknown_card`, `force_post`, `late_clearing`, `over_capture`) on `drizzle.clearing.v1`, keyed by the business date, through the outbox and the `outbox-pour` Debezium connector. No event carries a card number or its hash.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `DRIZZLE_POUR_ADDR` | `127.0.0.1:9121` | gRPC listen address |
| `DRIZZLE_POUR_PG_USER`, `_PASSWORD`, `_DATABASE` | `pour_app`, `pour_app`, `pour` | Host and port come from `DRIZZLE_PG_HOST` and `_PORT` |
| `DRIZZLE_PAN_HMAC_KEY` | none, required | 32 bytes or more, used as they are |
| `DRIZZLE_TEMPORAL_TARGET` | `localhost:7233` | Namespace `default`, task queue `pour-daily-close` |
| `DRIZZLE_NETWORK_SIM_URL` | `http://127.0.0.1:8091` | |
| `DRIZZLE_LEDGER_TARGET` | `localhost:9101` | Ledger gRPC, for posting |
| `DRIZZLE_POLICY_TARGET` | `localhost:9111` | Policy gRPC, for resolving cards |

## Data

- `clearing_files`: one row per distinct body per date (`unique (business_date, sha256)`), status `received`, `validated`, `rejected` or `processed`; a partial unique index allows one accepted file per date.
- `clearing_records`: the accepted file's records, unique on `(file_id, seq)`, with `pan_hmac` instead of the card number. `status` is `pending`, `posted` or `unknown_card`; `match_kind` is `matched`, `late`, `force_post` or NULL; `ledger_tx_id` is set once posted.
- `settlement_batches`: one row per date, with the Temporal run that last wrote it (`run_id`). The money columns stay 0 until the net is computed.
- `outbox`: events for Debezium.

## Failure modes

- Bad checksum, record count, totals or header: the file is rejected before anything is stored from it; a corrected file for the same date can run afterwards.
- network-sim answers 404 (the date is not cut yet) or anything but 200: `FetchFile` retries with backoff (1 s doubling to 1 min) without limit. Shortcut: a close for a date network-sim never cuts retries until an operator terminates the run; `ResumeDay` in M5 revisits it.
- A worker crash after a step committed: the retry finds the file in its final state and returns the same result, with no second exception and no second set of records.
- A second accepted file for a date would break the partial unique index: that is a bug, so it retries and nothing posts.
- Temporal down: `CloseDay` writes nothing and returns Unavailable.
- A crash mid-file, or a ledger reply lost after the ledger committed: the record is still `pending` with no event, so the retry calls the ledger again under the same key, gets the stored transaction back and commits the record once. Posted records are skipped.
- Two attempts at once (a timed-out attempt and its retry): both may call the ledger for one record, which the key makes one transaction; only the attempt whose update changes the `pending` row publishes.
- Unknown card: the record is `unknown_card`, one exception, the batch `blocked`; the run completes. A rerun never retries it.
- Policy or the ledger unreachable: posting retries; `pour` does not wait for them at start-up. Shortcut: a ledger refusal (a reused key, an unknown account, an invalid posting) also retries until an operator steps in; `ResumeDay` in M5 revisits it.
- Card numbers: never in the stored file, the tables, the outbox, the logs, errors, spans or activity inputs and outputs. Errors name a check, never a line of the file.

## Not yet

- Expiring holds, the day's net, the `computed` state and `clearing.file.processed`.
- `ResumeDay`, the settlement advice, treasury and `recon` (M5).

## Tests

- `go test ./services/pour/...`: workflow tests on Temporal's test suite, config, the file parser and the posting rules. No Docker.
- `go test -tags integration -count=1 ./services/pour/...`: activities on testcontainers Postgres with fake policy and ledger clients, and `PourService` against the Compose Temporal (`make up STACKS="postgres temporal"`). Without Temporal those tests skip; with `CI` set they fail.

## Layout

- `cmd/pour/`: the binary's entry point: the gRPC server and the Temporal worker.
- `internal/dayclose/`: the `DailyClose` workflow and its activities.
- `internal/service/`: the gRPC server.
- `internal/config/`, `internal/db/` (sqlc), `internal/pourtest/` (test harness, integration tests only).
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

# pour

Core service, Pour path. Milestones M3 (clearing) and M5 (settlement).

## Job

Clearing and settlement. Runs the `DailyClose` Temporal workflow; the worker is in the same binary as the gRPC server (ADR 0060).

## What runs now

The day close does its first five steps (ADRs 0064, 0065 and 0066):

1. **`FetchFile`** downloads the date's clearing file from network-sim (`GET /v1/clearing-files/{date}`). It hashes the body as served (`sha256`, the file's identity) and the lines before the trailer (`body_sha256`, what the trailer must hold), then stores a copy in which each record's `pan` is replaced by `pan_hmac`, the HMAC under `DRIZZLE_PAN_HMAC_KEY`. The raw body is never stored. The same body fetched twice is one row; a corrected body for the same date is a new row. A body that cannot be parsed (a line that is not JSON, a record without a card number, no trailer, over 64 MiB) is stored without bytes and rejected by step 2.
2. **`ValidateFile`** checks the header (version 1, the requested date), the checksum, the record count, each record (kind, currency USD, amounts, refunds carry no interchange, unique `seq`) and the totals, with every sum checked for overflow.
   - A good file is marked `validated`, its records are stored as `pending`, and the batch points to it. At most one accepted file exists per date.
   - A bad file is marked `rejected`, publishes one `clearing.exception` (`type` `bad_file`, `detail` the failed check), sets the batch `blocked`, and fails the run with the non-retryable `bad_file` error. A close with a corrected file can then start a new run.
3. **`PostRecords`** walks the accepted file's `pending` records in `seq` order. Each one resolves its card through policy's `ResolveCard`, then goes to the ledger under the key `clr:<file_id>:<seq>`:
   - A **purchase** goes to `CaptureHold` on the card's ledger account (for a sub-account's card, the sub-account, never the main account), with the file's business date. The ledger decides the match: `MATCHED` raises nothing (a tip included), `FORCE_POST` raises `force_post`, `LATE` on a captured hold raises `over_capture`, and any other `LATE` raises `late_clearing`.
   - A **refund** goes to `PostTransaction` (type `refund`): debit `network_payable`, credit the customer's code, which `pour` reads with `GetBalance` by the ledger account ID. Refunds carry no interchange.
   - The record, its `clearing.record.posted` and any `clearing.exception` commit in one transaction, behind an update that only changes a `pending` record.
   - An **unknown card** is not posted: the record becomes `unknown_card`, a `clearing.exception` (`unknown_card`) is published and the batch is `blocked`. The run goes on and completes.

4. **`ExpireHolds`** asks the ledger to expire every hold whose `expires_at` is at or before the end of the business date (`platform/clock.EndOfDate`, the last microsecond of the UTC date), the same instant card-auth counts a hold's life from. A hold placed on date D with a 7-day life survives the closes of D to D+6 and expires at the close of D+7. It runs after posting, so a hold ending on the closing date can still be captured by that day's file, and a capture after expiry comes back `late` (a `late_clearing` exception, posted and linked to its ledger transaction). The ledger keys each expiry by `as_of` date and hold ID, so a retry expires nothing twice.
5. **`ComputeNet`** sums the accepted file's `posted` records: `net = purchases - refunds - interchange`. In one transaction it moves the batch to `computed` with the three totals and the net, marks the file `processed` and publishes `clearing.file.processed`.
   - A record still `pending` is an error and the step retries, so a partial net is never written.
   - A file with an `unknown_card` record blocks the batch again from the records (a new run resets the row to `running`), and writes no net and no event. The batch stays `blocked`, the file `validated`.
   - A retry or an overlapping attempt changes nothing and publishes nothing.

After the net the batch is `computed` and M5 continues from there.

**Record states:** `pending` until posting handles it, then `posted` (`match_kind` `matched`, `late` or `force_post` for a purchase, NULL for a refund, and the ledger transaction ID) or `unknown_card` (no match kind, no transaction).

**Batch states:** `running`, `blocked`, `computed` (the day's net is known; `net_minor` is set). `GetBatch` is how a caller sees the outcome, because `CloseDay` does not wait for the run.

**Settlement contract (built in M5):** the `Batch` message also carries `advice_net_minor`, `block_reason`, `transfer_intent_key` and `tx_hash`, and its status can be `settling`, `settled` or `receivable` after `computed`. A blocked batch's `block_reason` is `bad_file`, `unknown_card`, `advice_mismatch`, `liquidity_shortfall` or `transfer_failed`. Settlement events (`settlement.confirmed`, `settlement.blocked`, `settlement.exception`) go on `drizzle.settlement.v1`, keyed by the business date.

## Closing a day by hand

`drizzlectl close-day [--days N]` is the operator's way in ([ADR 0067](../../docs/adr/0067-clearing-scenarios-end-to-end.md)): it asks network-sim to cut the open business date (`POST /v1/days/close`), calls `CloseDay` for the date that came back, and polls `GetBatch` until the batch is `computed` or `blocked`. `drizzlectl capture` queues a clearing record first, so a coffee tapped at $4.50 and captured at $5.40 is posted, tip included, by the next close. `DRIZZLE_POUR_TARGET` (default `127.0.0.1:9121`) points the command at `pour`.

## Interfaces

- **Serves:** gRPC `drizzle.pour.v1.PourService` on `DRIZZLE_POUR_ADDR` (default `127.0.0.1:9121`). Ops gRPC, never public.
  - `CloseDay(business_date)` starts workflow `daily-close-<date>` with reuse policy `AllowDuplicateFailedOnly` and returns the batch at once. The date is the idempotency key: a running or completed run comes back as it is, and only a run after a failed one resets the batch to `running`. InvalidArgument for a malformed date, Unavailable when Temporal does not answer.
  - `GetBatch(business_date)`: NotFound when the date was never closed.
  - `ResumeDay(business_date)` (contract only, built in M5): signals a blocked run to re-check and go on, and returns the batch without waiting. FailedPrecondition when the batch is not blocked or is blocked by `bad_file` (that run failed and nothing waits: a new `CloseDay` with a corrected file is the way out).
  - `ListClearingRecords(business_date)`: the accepted file's records in `seq` order, without the card.
- **Calls:** network-sim over REST, with its own structs; policy `ResolveCard`; ledger `CaptureHold`, `PostTransaction`, `GetBalance` and `ExpireHolds`, all through the `gen/` gRPC clients.
- **Events:** publishes `clearing.record.posted`, `clearing.file.processed` (the totals and the net, once per computed day) and `clearing.exception` (`bad_file`, `unknown_card`, `force_post`, `late_clearing`, `over_capture`) on `drizzle.clearing.v1`, keyed by the business date, through the outbox and the `outbox-pour` Debezium connector. No event carries a card number or its hash.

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
- `settlement_batches`: one row per date, with the Temporal run that last wrote it (`run_id`). The money columns (`purchases_minor`, `refunds_minor`, `interchange_minor`, `net_minor`) stay 0 until the net is computed.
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
- The ledger cannot expire some hold: it expires the others and fails the call, so `ExpireHolds` retries and the net waits; nothing is lost.
- Unknown card on the day: the holds still expire and the net is not computed (see `ComputeNet`).
- Policy or the ledger unreachable: posting retries; `pour` does not wait for them at start-up. Shortcut: a ledger refusal (a reused key, an unknown account, an invalid posting) also retries until an operator steps in; `ResumeDay` in M5 revisits it.
- Card numbers: never in the stored file, the tables, the outbox, the logs, errors, spans or activity inputs and outputs. Errors name a check, never a line of the file.

## Not yet

- `ResumeDay`, the settlement advice, treasury and `recon` (M5).

## Tests

- `go test ./services/pour/...`: workflow tests on Temporal's test suite, config, the file parser and the posting rules. No Docker.
- `go test -tags integration -count=1 ./services/pour/...`: activities on testcontainers Postgres with fake policy and ledger clients, and `PourService` against the Compose Temporal (`make up STACKS="postgres temporal"`). Without Temporal those tests skip; with `CI` set they fail.
- `make test-e2e` plays the clearing scenarios on the real services (`test/e2e/clearing_test.go`), each through network-sim's control API and a close through `pour`: `TestScenario_Tip` (authorized 4.50, cleared 5.40: posted 5.40, hold gone), `_Incremental` (one hold of 150.00, 142.00 posted), `_SplitShipment` (35.00 held after the first close, none after the second) and again after a week of closes, `_ForcePost` (12.00 posted and a `force_post` event), `_HoldExpiry` (held through seven closes, expired at the eighth), `_Refund` (the balance up and the day's net down by the refund), `_BadControlTotal` (rejected, nothing posted, then the corrected file for the same date closes), `_InterchangeOn` (the net equals the network's advice). They need Temporal in the stack, which `make test-e2e` starts.

## Layout

- `cmd/pour/`: the binary's entry point: the gRPC server and the Temporal worker.
- `internal/dayclose/`: the `DailyClose` workflow and its activities.
- `internal/service/`: the gRPC server.
- `internal/config/`, `internal/db/` (sqlc), `internal/pourtest/` (test harness, integration tests only).
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

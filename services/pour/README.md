# pour

Core service, Pour path. Milestones M3 (clearing) and M5 (settlement).

## Job

Clearing and settlement. Runs the `DailyClose` Temporal workflow; the worker is in the same binary as the gRPC server (ADR 0060).

## What runs now

The day close clears the day in five steps (ADRs 0064, 0065 and 0066), then settles it in six more (ADR 0074):

1. **`FetchFile`** downloads the date's clearing file from network-sim (`GET /v1/clearing-files/{date}`). It hashes the body as served (`sha256`, the file's identity) and the lines before the trailer (`body_sha256`, what the trailer must hold), then stores a copy in which each record's `pan` is replaced by `pan_hmac`, the HMAC under `DRIZZLE_PAN_HMAC_KEY`. The raw body is never stored. The same body fetched twice is one row; a corrected body for the same date is a new row. A body that cannot be parsed (a line that is not JSON, a record without a card number, no trailer, over 64 MiB) is stored without bytes and rejected by step 2.
2. **`ValidateFile`** checks the header (version 1, the requested date), the checksum, the record count, each record (kind, currency USD, amounts, an interchange from 0 to the amount, unique `seq`) and the totals, with every sum checked for overflow. A refund's interchange is its take-back, the part of its purchase's interchange it gives back (ADR 0099), so the trailer's interchange is the purchases' interchange less the refunds' take-backs and may be negative (a day of refunds to earlier days' purchases).
   - A good file is marked `validated`, its records are stored as `pending`, and the batch points to it. At most one accepted file exists per date.
   - A bad file is marked `rejected`, publishes one `clearing.exception` (`type` `bad_file`, `detail` the failed check), sets the batch `blocked`, and fails the run with the non-retryable `bad_file` error. A close with a corrected file can then start a new run.
3. **`PostRecords`** walks the accepted file's `pending` records in `seq` order. Each one resolves its card through policy's `ResolveCard`, then goes to the ledger under the key `clr:<file_id>:<seq>`:
   - A **purchase** goes to `CaptureHold` on the card's ledger account (for a sub-account's card, the sub-account, never the main account), with the file's business date. The ledger decides the match: `MATCHED` raises nothing (a tip included), `FORCE_POST` raises `force_post`, `LATE` on a captured hold raises `over_capture`, and any other `LATE` raises `late_clearing`.
   - A **refund** goes to `PostTransaction` (type `refund`): debit `network_payable` the amount less the take-back, debit `interchange_revenue` the take-back, each only when it is not zero, and credit the customer's code the amount, which `pour` reads with `GetBalance` by the ledger account ID.
   - The record, its `clearing.record.posted` and any `clearing.exception` commit in one transaction, behind an update that only changes a `pending` record.
   - An **unknown card** is not posted: the record becomes `unknown_card`, a `clearing.exception` (`unknown_card`) is published and the batch is `blocked` (`block_reason` `unknown_card`, with one `settlement.blocked`). The other records still post; the run then waits at the net (see "Blocked days").

4. **`ExpireHolds`** asks the ledger to expire every hold whose `expires_at` is at or before the end of the business date (`platform/clock.EndOfDate`, the last microsecond of the UTC date), the same instant card-auth counts a hold's life from. A hold placed on date D with a 7-day life survives the closes of D to D+6 and expires at the close of D+7. It runs after posting, so a hold ending on the closing date can still be captured by that day's file, and a capture after expiry comes back `late` (a `late_clearing` exception, posted and linked to its ledger transaction). The ledger keys each expiry by `as_of` date and hold ID, so a retry expires nothing twice.
5. **`ComputeNet`** sums the accepted file's `posted` records: `net = purchases - refunds - interchange`, where the interchange is net of refunds' take-backs and may be negative. In one transaction it moves the batch to `computed` with the three totals and the net, marks the file `processed` and publishes `clearing.file.processed`.
   - A record still `pending` is an error and the step retries, so a partial net is never written.
   - A file with an `unknown_card` record blocks the batch again from the records (a new run resets the row to `running`), and writes no net and no clearing event. The batch stays `blocked`, the file `validated`, and the run waits for `ResumeDay`.
   - A retry or an overlapping attempt changes nothing, publishes nothing and returns the stored net. Only a `running` batch or one blocked by `unknown_card` is computed, so a late attempt never moves a later state back.
6. **`CheckAdvice`** fetches network-sim's settlement advice (`GET /v1/settlement-advice/{date}`; 404 until the cut retries) and stores its net as `advice_net_minor`. A net that differs from the day's blocks the batch (`advice_mismatch`) with one `settlement.blocked` and one `settlement.exception` (`advice_mismatch`, expected the day's net, actual the advice's). A **zero net** then settles the batch with no transfer, posting or event; a **negative net** makes it `receivable` (recorded, not collected). Both go straight to step 11.
7. **`EnsureLiquidity`** (`liq:<date>`) asks treasury whether it holds the net plus its buffer, and branches on treasury's `ramp_status` while it does not:
   - `pending` (treasury's Ramp order is buying the shortfall): the step retries (backoff up to 30 s) and blocks nothing, so a clean ramp day leaves no exception.
   - `none` (or empty), or `completed` while still short: the batch is blocked (`liquidity_shortfall`), one `settlement.blocked` and one `settlement.exception` (`liquidity_shortfall`) go out, and the step retries until a top-up covers it.
   - `failed` (three provider failures): the batch is blocked (`liquidity_shortfall`) and, only when that call blocked it, one `settlement.exception` (`ramp_failed`, expected the shortfall treasury reported, actual 0) goes out with the `settlement.blocked`. The step stops without retrying (`ramp_failed`) and the run waits for `ResumeDay`. Each resume asks again with `rearm` one higher, and treasury re-arms the same order once per new value: same key, same provider nonce, no second bank debit. Only a resume sent after the failure counts: one sent while a re-armed order is still working (the batch stays blocked then) is dropped, so it never re-arms the order's next failure. The batch stays blocked across the re-arm, so `ramp_failed` is published once per block. The count lives in the run: a new close run for the date starts at 0 again (a known limit).
8. **`SendSettlement`** asks treasury for the day's transfer, `settlement:<date>` (or `settlement:<date>:<n>` after an operator's retry), of the net to the advice's settlement address, and marks the batch `settling` with the intent key. A repeat returns the same transfer (INV-7); a `FailedPrecondition` (the key already names another amount or recipient, or another intent of the day can still confirm) is a bug and fails the step without retrying. **`WaitTransfer`** then polls `GetTransfer` by failing retryably (up to every 30 s), so the run's history stays small, and copies the transfer's hash to the batch as soon as there is one. A `failed` (reverted) transfer blocks the batch with `transfer_failed`, a `cancelled` one (refused, or cancelled by an operator) with `transfer_cancelled`, and an `unverified` one (treasury cannot check its result) with `transfer_unverified`. None is ever sent again under its own key; only an operator's `RetrySettlement` pays the day again, under the next key. An operator's `cancelling` is not final, so the wait goes on through it.
9. **`PostSettlement`** posts `stl:<date>` once the transfer is confirmed: debit `network_payable`, credit `treasury_usdc`, the current intent key and hash in the reference. The key is per day, not per intent, so a retried day is posted once. In one transaction the batch becomes `settled` and `settlement.confirmed` goes out, once.
10. **`ConfirmSettled`** polls network-sim's `GET /v1/settlements/{date}` until it says `settled`, for up to `DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT` from the start of the step. Past that it publishes `settlement.exception` (`network_unconfirmed`) and goes on; the batch stays `settled`. A reply lost after that commit can publish the exception twice; recon keeps one per date, type and ref.
11. **`RunRecon`** calls recon's `Run` under `recon:<date>`, retrying any error.

**Blocked days.** Every block but `bad_file` waits in the same run for the `resume` signal, which `ResumeDay` sends; a blocked run never completes, because a completed run can never start again. On a resume the run re-runs the blocked step's checks: unknown cards go back to `pending` and post again (`ReopenUnknownCards`, `PostRecords`, `ComputeNet`), the advice is fetched again, a failed or unverified transfer is read again with `GetTransfer`. If the check still fails the batch stays blocked and the run waits again; nothing is ever forced through. The batch stays `blocked` while a re-check runs and leaves it only through the next state the check reaches. Before each check the run drops resumes sent earlier, so a resume sent during a liquidity wait never approves a later block, and several resumes make one re-check. A `liquidity_shortfall` block clears on its own once treasury holds enough; a resume then changes nothing. A failed, cancelled or unverified transfer stays blocked until treasury reports it otherwise; a resume while it is still unverified publishes nothing new. The `resume` signal carries the batch's `transfer_intent_key`; when it names a later intent of the date (`RetrySettlement` sends it), the run sends that intent, with the same net to the same address, and waits for it instead.

**Operator recovery.** A failed day can be paid again only once, and an unverifiable transfer is settled by spending its nonce, not by guessing:
- After `transfer_failed` or `transfer_cancelled`: `RetrySettlement` moves the batch to the next intent, `settlement:<date>:<n>` (the first retry is n = 2), and the run pays it. Treasury refuses a new intent while another of the day can still confirm, so at most one settlement per day confirms (INV-7).
- After `transfer_unverified`: `ResolveUnverified` has treasury re-check the transfer (`CancelUnverified`). A confirmed hash makes it `confirmed` and the day goes on; otherwise treasury spends its nonce with a zero-value cancel, the transfer ends `cancelled`, the day blocks with `transfer_cancelled`, and the operator then runs `RetrySettlement`. `RetrySettlement` is always refused while the transfer is unverified.

**Scheduled close.** With `DRIZZLE_POUR_CLOSE_SCHEDULE` set (a cron spec), `pour` creates the Temporal schedule `daily-close` at start-up, or updates its spec if it exists. Each action runs `ScheduledClose`: it cuts the open day at network-sim (`POST /v1/days/close`, keyed `close-day:<nominal time>`, so a retry cuts once), then starts `DailyClose` for the returned date as a child under `daily-close-<date>` and returns once it has started; the close outlives it. A close an operator already started counts as done. Unsetting the variable later does not delete an existing schedule: delete it with the Temporal CLI.

**Record states:** `pending` until posting handles it, then `posted` (`match_kind` `matched`, `late` or `force_post` for a purchase, NULL for a refund, and the ledger transaction ID) or `unknown_card` (no match kind, no transaction).

**Batch states:** `running`, `blocked` (with `block_reason` `bad_file`, `unknown_card`, `advice_mismatch`, `liquidity_shortfall`, `transfer_failed`, `transfer_cancelled` or `transfer_unverified`), `computed` (the day's net is known), `settling` (the transfer is requested), `settled` (posted; or a zero net, with nothing paid) and `receivable` (a negative net). `GetBatch` is how a caller sees the outcome, because `CloseDay` does not wait for the run. The `Batch` message also carries `advice_net_minor`, `block_reason`, `transfer_intent_key` and `tx_hash`. Settlement events (`settlement.confirmed`, `settlement.blocked`, `settlement.exception`) go on `drizzle.settlement.v1`, keyed by the business date; `settlement.blocked` goes out only when the batch enters a block, never for `bad_file`.

## Closing a day by hand

`drizzlectl close-day [--days N]` is the operator's way in ([ADR 0067](../../docs/adr/0067-clearing-scenarios-end-to-end.md)): it asks network-sim to cut the open business date (`POST /v1/days/close`), calls `CloseDay` for the date that came back, and polls `GetBatch` through `computed` and `settling` until the batch is `settled`, `receivable` or `blocked` (printing the block reason). `drizzlectl capture` queues a clearing record first, so a coffee tapped at $4.50 and captured at $5.40 is posted, tip included, by the next close. `DRIZZLE_POUR_TARGET` (default `127.0.0.1:9121`) points the command at `pour`.

## Interfaces

- **Serves:** gRPC `drizzle.pour.v1.PourService` on `DRIZZLE_POUR_ADDR` (default `127.0.0.1:9121`). Ops gRPC, never public. Every batch carries `updated_at`, the time its row last changed; the dashboard's ops view derives each click's key from it.
  - `CloseDay(business_date)` starts workflow `daily-close-<date>` with reuse policy `AllowDuplicateFailedOnly` and returns the batch at once. The date is the idempotency key: a running or completed run comes back as it is, and only a run after a failed one resets the batch to `running`. InvalidArgument for a malformed date, Unavailable when Temporal does not answer.
  - `GetBatch(business_date)`: NotFound when the date was never closed.
  - `ResumeDay(business_date)`: signals the date's blocked run to re-check and go on, and returns the batch without waiting. A repeat while still blocked signals again. NotFound when the date was never closed; FailedPrecondition when the batch is not blocked, is blocked by `bad_file` (that run failed and nothing waits: a new `CloseDay` with a corrected file is the way out), or no run waits for the date (a run that completed blocked before runs waited); Unavailable when Temporal does not answer.
  - `RetrySettlement(business_date, note, idempotency_key)`: after a failed or cancelled transfer, moves the batch to its next intent and signals the run, in one transaction under the batch's row lock; the signal is sent before the commit, and a failed signal rolls the retry back. The key is `retry:<date>:<n>`, n one above the current intent's number (1 for `settlement:<date>`); the same key again is a repeat that signals again and changes nothing. The note is required and logged with the key. InvalidArgument for a bad date, note or key; NotFound when the date was never closed; FailedPrecondition for any other state (unverified, settling, settled, another block, a stale or skipped n) or when no run waits; Unavailable when Temporal does not answer.
  - `ResolveUnverified(business_date, note, idempotency_key)`: calls treasury's `CancelUnverified` for the batch's current intent, then signals the run. The key must be `resolve-unverified:<date>:<hex sha256 of note>`; pour stores nothing, because treasury sends at most one cancel per transfer, and logs the key and note. Returns the batch, treasury's transfer status and the cancel's key. Treasury's refusals come back as FailedPrecondition with their reason first (`still_pending`, `nonce_used`, `bad_receipt`, `cancel_unverified`, `not_unverified`); Unavailable when treasury or Temporal does not answer.
  - `ListClearingRecords(business_date)`: the accepted file's records in `seq` order, without the card.
  - `ListBatches(from, to)`: the batches whose business date is in [from, to], newest first; it only reads. InvalidArgument for a malformed date, from after to, or a range over 366 days. The dashboard's ops view lists days with it.
- **Calls:** network-sim over REST, with its own structs (clearing files, the settlement advice, the settled check, the day cut); policy `ResolveCard`; ledger `CaptureHold`, `PostTransaction`, `GetBalance` and `ExpireHolds`; treasury `EnsureLiquidity`, `SendSettlement` and `GetTransfer`; recon `Run`; all through the `gen/` gRPC clients.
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
| `DRIZZLE_POUR_TREASURY_TARGET` | `localhost:9131` | Treasury gRPC, for the liquidity check and the settlement transfer |
| `DRIZZLE_POUR_RECON_TARGET` | `localhost:9151` | Recon gRPC, for the day's reconciliation |
| `DRIZZLE_POUR_NETWORK_CONFIRM_TIMEOUT` | `10m` | A Go duration: how long the close waits for network-sim to confirm the payment |
| `DRIZZLE_POUR_CLOSE_SCHEDULE` | empty (off) | Cron spec of the `daily-close` Temporal schedule |
| `DRIZZLE_POUR_PRUNE_OUTBOX_AFTER` | `168h` | How long outbox rows are kept before the daily prune deletes them |
| `DRIZZLE_POUR_CRASH_POINT`, `_MARKER`, `_AFTER` | empty (off) | Chaos tests only: see Failure modes |
| `DRIZZLE_OPS_USER`, `DRIZZLE_OPS_PASSWORD` | empty (off) | Basic auth on pour's gRPC (`platform/opsauth`, ADR 0104), also sent on the calls to recon. Both or neither; the password is 32 bytes or more. Without them every RPC, health included, answers `Unauthenticated` |
| `DRIZZLE_OPS_AUTH_REQUIRED` | empty | `1`: pour refuses to start while the ops credentials are unset |

## Data

- `clearing_files`: one row per distinct body per date (`unique (business_date, sha256)`), status `received`, `validated`, `rejected` or `processed`; a partial unique index allows one accepted file per date.
- `clearing_records`: the accepted file's records, unique on `(file_id, seq)`, with `pan_hmac` instead of the card number. `status` is `pending`, `posted` or `unknown_card`; `match_kind` is `matched`, `late`, `force_post` or NULL; `ledger_tx_id` is set once posted.
- `settlement_batches`: one row per date, with the Temporal run that last wrote it (`run_id`). The money columns (`purchases_minor`, `refunds_minor`, `interchange_minor`, `net_minor`) stay 0 until the net is computed. `advice_net_minor` is the advice's net, `block_reason` is set only while blocked, and `transfer_intent_key` and `tx_hash`, once set, are never cleared, not even by a new run (INV-7). The one exception is an operator's retry: the key moves to the next intent and the old intent's hash is cleared, since treasury keeps it under the old key.
- `outbox`: events for Debezium; a daily in-process prune (`platform/prune`, ADR 0114) deletes outbox rows older than `DRIZZLE_POUR_PRUNE_OUTBOX_AFTER` (a Go duration, default 168h: Kafka keeps a topic that long, so a row outlives its publication), 1,000 per statement.

## Failure modes

- Bad checksum, record count, totals or header: the file is rejected before anything is stored from it; a corrected file for the same date can run afterwards.
- network-sim answers 404 (the date is not cut yet) or anything but 200: `FetchFile` retries with backoff (1 s doubling to 1 min) without limit. Shortcut: a close for a date network-sim never cuts retries until an operator terminates the run; it is not a blocked state, so `ResumeDay` does not apply.
- A worker crash after a step committed: the retry finds the file in its final state and returns the same result, with no second exception and no second set of records.
- A second accepted file for a date would break the partial unique index: that is a bug, so it retries and nothing posts.
- Temporal down: `CloseDay` writes nothing and returns Unavailable.
- A crash mid-file, or a ledger reply lost after the ledger committed: the record is still `pending` with no event, so the retry calls the ledger again under the same key, gets the stored transaction back and commits the record once. Posted records are skipped.
- The chaos test forces the crash mid-file: with `DRIZZLE_POUR_CRASH_POINT=mid_clearing_file` and `DRIZZLE_POUR_CRASH_MARKER=<file>`, `PostRecords` writes the record's key (`clr:<file_id>:<seq>`) to the marker and exits with code 3 right after the ledger commits the `DRIZZLE_POUR_CRASH_AFTER`-th pending record (empty is half of them) and before pour marks it `posted`. A restart with the marker in place runs on (`platform/crashpoint`). Empty is off; an unknown point, a missing marker or a count that is not a non-negative number stops start-up. Temporal retries the activity once its one-minute timeout passes, and each record posts once (`test/chaos/pour_kill_test.go`, `make test-chaos`). The hook never fires for a rejected file: the file is checked whole before any record is stored.
- Two attempts at once (a timed-out attempt and its retry): both may call the ledger for one record, which the key makes one transaction; only the attempt whose update changes the `pending` row publishes.
- Unknown card: the record is `unknown_card`, one exception, the batch `blocked`; the run waits. After the card is added, `ResumeDay` posts it and the day goes on. A resume while the card is still unknown publishes that record's `clearing.exception` again (recon keeps one per date, type and ref) but no second `settlement.blocked`.
- Advice mismatch or failed transfer: the batch is `blocked` and the run waits for `ResumeDay`, which only checks again. Nothing is paid before the advice matches, and a failed transfer is never sent a second time (INV-7); `RetrySettlement` pays the day under a new key.
- `RetrySettlement` racing a re-check: if a retry commits while a resumed run is between reading the old failed transfer and blocking on it, the block lands on the new key; the run's buffered signal still carries the new key, so it sends at once. In that window a second retry could pass pour's check and skip an n; treasury never saw the skipped intent and still refuses a second open one, so nothing is paid twice.
- The run is gone (terminated by hand): `RetrySettlement` rolls back and answers FailedPrecondition. A `ResolveUnverified` cancel with no waiting run still ends the transfer; the day is then closed by hand.
- Unverified transfer (a bad receipt, a foreign nonce, no confirmation in time, or the attempt cap): the batch is `blocked` (`transfer_unverified`) with one `settlement.blocked`. A resume only checks `GetTransfer` again and blocks again while the transfer is unverified; nothing is sent again. `ResolveUnverified` is the way out.
- Treasury short: with a Ramp order in progress the step only retries; without one the batch is `blocked` (`liquidity_shortfall`) and the step retries until a top-up covers the net and the buffer.
- Treasury's Ramp order failed: the batch is `blocked` (`liquidity_shortfall`) with `settlement.exception{ramp_failed}` once, and the run waits; each `ResumeDay` re-arms the order once. A re-armed order whose provider transfer reverted or ended unverified fails again: the operator tops treasury up (`drizzlectl treasury topup`) and resumes.
- Treasury or recon unreachable: the step retries. Until treasury runs in the stack, a day with a positive net waits at `computed`.
- network-sim never confirms the payment: after the timeout one `network_unconfirmed` exception, and the close goes on to recon.
- The ledger cannot expire some hold: it expires the others and fails the call, so `ExpireHolds` retries and the net waits; nothing is lost.
- Unknown card on the day: the holds still expire and the net is not computed (see `ComputeNet`).
- Policy or the ledger unreachable: posting retries; `pour` does not wait for them at start-up. Shortcut: a ledger refusal (a reused key, an unknown account, an invalid posting) also retries until an operator terminates the run; it is not a blocked state, so `ResumeDay` does not apply.
- Card numbers: never in the stored file, the tables, the outbox, the logs, errors, spans or activity inputs and outputs. Errors name a check, never a line of the file.

## Not yet

- Collecting a negative net, and consuming `transfer.failed` (a failed transfer is read through `GetTransfer`).
- Any automatic retry or cancel: both recovery calls are an operator's.

## Tests

- `go test ./services/pour/...`: workflow tests on Temporal's test suite (every settlement path, blocks and resumes included, and the schedule), config, the file parser and the posting rules. No Docker.
- `go test -tags integration -count=1 ./services/pour/...`: activities on testcontainers Postgres with fake policy, ledger, treasury and recon clients, and `PourService` against the Compose Temporal (`make up STACKS="postgres temporal"`). Without Temporal those tests skip; with `CI` set they fail.
- `make test-e2e` plays the clearing scenarios on the real services (`test/e2e/clearing_test.go`), each through network-sim's control API and a close through `pour`: `TestScenario_Tip` (authorized 4.50, cleared 5.40: posted 5.40, hold gone), `_Incremental` (one hold of 150.00, 142.00 posted), `_SplitShipment` (35.00 held after the first close, none after the second) and again after a week of closes, `_ForcePost` (12.00 posted and a `force_post` event), `_HoldExpiry` (held through seven closes, expired at the eighth), `_Refund` (the balance up and the day's net down by the refund), `_BadControlTotal` (rejected, nothing posted, then the corrected file for the same date closes), `_InterchangeOn` (the net equals the network's advice). They need Temporal in the stack, which `make test-e2e` starts. Every positive close now pays on chain, so the run tops treasury up first. `test/e2e/settlement_test.go` plays the settlement itself: `TestScenario_DayCloseSettlesOnChain` (one transfer of the net, network-sim confirms it, `network_payable` back where it was, recon clean), `_ReconCleanDay`, `_ShortfallThenTopUp` (blocked until the top-up, then paid by itself) and `_ReconFaults` (a rejected file; an advice 100 cents off, blocked until `drizzlectl resume-day`; an off-ledger outflow). In the services stack pour reaches treasury as `treasury:9131` and recon as `recon:9151`. `make test-chaos` kills treasury between sending the settlement and recording it, and the day still pays once.

## Metrics

`internal/metrics` exports `drizzle_settlement_net_minor{business_date}` (the last 14 batches, in cents) and `drizzle_settlement_pending_seconds` (seconds since the oldest batch that is not `settled` or `receivable` was created, 0 when none is open; a failed read reports nothing). Grafana's settlement late alert reads the second (`deploy/compose/obs/README.md`).

## Layout

- `cmd/pour/`: the binary's entry point: the gRPC server and the Temporal worker.
- `internal/dayclose/`: the `DailyClose` workflow and its activities.
- `internal/service/`: the gRPC server.
- `internal/config/`, `internal/db/` (sqlc), `internal/pourtest/` (test harness, integration tests only).
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

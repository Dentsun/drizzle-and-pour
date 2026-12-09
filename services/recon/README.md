# recon

Core service, Pour path. Milestone M5.

## Job

The daily match of the ledger against the chain, the network's advice and the bank (ADRs 0075, 0092), the backing check INV-8 at each run and every minute, and the exception queue.

## Interfaces

- **Serves:** gRPC `drizzle.recon.v1.ReconService` on `DRIZZLE_RECON_ADDR` (default `127.0.0.1:9151`): `Run`, `GetRun`, `ListExceptions`, `ResolveException`. Ops only, never public.
- **Calls**, read only, never writing to them:
  - `treasury.GetOnChainBalances` and `GetTransfer`: recon's only view of the chain; it has no RPC URL.
  - `ledger.TrialBalance` and `ListTransactions`.
  - `pour.GetBatch` and `ListClearingRecords`.
  - network-sim's `GET /v1/settlement-advice/{date}`, the network's own statement of the net and where to pay it.
  - bank-sim's `GET /v1/statements/{date}`, when `DRIZZLE_RECON_BANK_SIM_TARGET` is set.
- **Consumes** `drizzle.clearing.v1`, `drizzle.settlement.v1` and `drizzle.transfer.v1` (group `recon`) through the inbox: `clearing.exception`, `settlement.exception` and `transfer.failed` each open an exception; every other event is skipped.
- **Publishes** `recon.completed` (once per new run) and `recon.exception.opened` (once per exception) on `drizzle.recon.v1`, keyed by the business date, through the outbox and the `outbox-recon` Debezium connector. The shapes are frozen in `proto/drizzle/recon/v1` and `proto/drizzle/events/v1/recon.proto`.

## A run

`Run{business_date, idempotency_key}` (the key is `recon:<date>`) reads, in this order:

1. The chain at block B, the newest with 10 confirmations (`GetOnChainBalances(0)`): treasury's and the deposit addresses' USDC, the dust and the items in flight.
2. The ledger's stored balances in one trial balance, read after B, so INV-8 sees customer and asset balances at one instant. No `as_of`: the ledger refuses one ahead of its database clock, and recon's clock may be.
3. The ledger's `bank_cash` transactions, then the bank's statement for today (recon's clock, UTC). The closing balance is cumulative, like `bank_cash`, so it is read for the run's own day, not the business date. The bank records an entry before the ledger posts it, so with the ledger read first every posted entry is on the statement, and anything recorded between the two is in flight on the bank's side.
4. The batch, its clearing records, the `network_payable` transactions, the advice and the batch's settlement transfer, read by the batch's `transfer_intent_key` (`settlement:<date>`, or `settlement:<date>:<n>` after an operator's retry); a batch with no key has no transfer to read.

Then it checks (`internal/match`, pure functions):

| Check | Exception type, ref |
| --- | --- |
| Every posted clearing record has its ledger transaction, whose `network_payable` leg is the amount less interchange (credit) for a purchase, the amount less its take-back (debit) for a refund | `unmatched_clearing`, `<file_id>:<seq>` |
| Once the net is computed, it equals the advice's net | `advice_mismatch`, empty |
| A settled day with a positive net has one confirmed transfer, under the batch's intent key, of `net * 10_000` base units to the advice's address | `batch_transfer_mismatch`, the batch's intent key (`settlement:<date>` when it has none) |
| Assets in base units (INV-9): `chain - ledger` equals what is in flight, where `ledger = (treasury_usdc + deposit_usdc) * 10_000 + dust_base` and `chain = treasury_base + deposit_addresses_base` | `asset_break`, empty |
| Bank in cents: the closing balance less the ledger's `bank_cash` equals the statement's entries the ledger has not posted yet | `bank_mismatch`, empty |
| INV-8 in base units: `customer * 10_000 <= (treasury_usdc + deposit_usdc + bank_cash + ramp_in_transit) * 10_000 + dust_base` | `backing_shortfall`, empty |
| An item pending now that the previous run, of any date, also listed as pending | `pending_stale`, the item's ref |

Treasury lists an item as pending only when its on-chain effect is at or before B and the ledger has not posted it yet. By kind: a `deposit` (seen, not credited) is on chain only and counts plus; a `settlement` (sent, not posted) has left the chain only and counts minus; a `sweep` moves money between the two addresses summed, so it counts nothing. A net of zero is settled with no transfer; a `receivable` or `settling` day has no transfer to check yet. The comparison is exact: one base unit either way is a break.

The bank leg finds a statement entry's posting by its ledger key: `ach:<id>` for a transfer and `achr:<id>` for a return (accounts-api's webhook), `<ref>:out` for a debit (the Ramp workflow's `ramp_out`, keyed by the debit's `Idempotency-Key`). An entry not posted yet is a pending item of kind `bank_transfer`, `bank_return` or `bank_debit`, ref the entry ID, in base units. Its `bank_cash` side is summed from the same transactions that say what is posted, so a posting landing mid-run counts on both sides or on neither.

INV-8 sums the credit balances of every `customer:` account, sub-accounts included. An overdrawn account (after an ACH return) owes Drizzle, so it adds nothing and never offsets what is owed to the others. Dust and dollars in transit to treasury count as backing. A shortfall of one base unit fails.

## The INV-8 job

`internal/invariant` checks INV-8 every minute from `ledger.TrialBalance` and treasury's `dust_base`, and exports the OTel gauge `drizzle_invariant_ok{invariant="INV-8"}`: 1 when it holds, 0 when it is broken, absent until the first check. A failed read leaves the gauge as it was. The job logs a shortfall and opens nothing; a run opens `backing_shortfall`.

## Metrics

`internal/metrics` exports `drizzle_recon_exceptions_open{type}` and `drizzle_recon_exception_max_age_seconds` from one read of the open exceptions (age 0 when none is open; a failed read reports nothing). Grafana's recon exception alert reads the age (`deploy/compose/obs/README.md`).

It also exports `drizzle_replication_slot_lag_bytes{slot}` (WAL each Debezium slot keeps from removal) and `drizzle_replication_slot_active{slot}` (1 while a connector reads the slot), the signals a stuck connector gives (ADR 0110). They are read from `pg_replication_slots`, which is cluster-wide, through a second pool as `drizzle_metrics`: a login with `pg_monitor` and no table grant, created by `deploy/compose/postgres/init/12-metrics-role.sh`. It connects to the ledger's database but reads no table there. With no slot the lag is 0. The pool is not health-checked at start: on a data volume created before that script, recon runs and the two gauges report nothing (a warning per read) until the role exists.

## Data

- `recon_runs`: one row per run, unique on the idempotency key and on (date, run_no), with the block it used and how many exceptions it opened.
- `pending_items`: the in-flight items each run listed.
- `exceptions`: unique on (business_date, type, ref), `open` or `resolved` with the operator's note and the resolving key. The detail carries the amounts, for `bank_mismatch` and `backing_shortfall` both sides. Types from recon's checks are in the table above; from events: the `clearing.exception` types (ref `<file_id>:<seq>` for a record, the file ID for `bad_file`), `advice_mismatch`, `liquidity_shortfall`, `network_unconfirmed` (ref empty) and `transfer_failed` (ref the intent key).
- `inbox`, `outbox`: a daily in-process prune (`platform/prune`, ADR 0114) deletes outbox rows older than `DRIZZLE_RECON_PRUNE_OUTBOX_AFTER` (a Go duration, default 168h: Kafka keeps a topic that long, so a row outlives its publication), 1,000 per statement, and inbox rows older than `DRIZZLE_RECON_PRUNE_INBOX_AFTER` (default 336h, past any Kafka redelivery, so a redelivered event still finds its row and applies once).

## Failure modes

- **Repeats.** Runs are serialized by an advisory lock. A stored key returns its run, built from the stored rows, without reading anything; a repeat or a concurrent call opens nothing twice. The same key for another date is FailedPrecondition. A new key makes `run_no + 1` with the same findings, and an exception already there, open or resolved, is not opened again (`exceptions_opened` counts only new ones).
- **`GetRun(business_date)`:** the date's latest run (highest `run_no`), built from its stored rows like a repeat of `Run`; NotFound when the date has no run, InvalidArgument for a malformed date. It only reads. A run is stored in one transaction, so a stored run is a finished one. The dashboard's ops timeline reads a payment's reconciled stage from it (ADR 0111).
- **`ListExceptions(business_date, status, lifecycle_id)`:** each filter is optional. A `lifecycle_id` keeps the exceptions whose detail names it: `unmatched_clearing` details start `lifecycle <id>: `, and the event-fed record exceptions say `lifecycle <id>`. Exceptions opened before this change lack it in `unmatched_clearing`. The match is a substring scan of the rows the date and status leave, so pass the date (the timeline does); a `lifecycle` column is the upgrade if it must run without one.
- **A service it reads is down:** `Unavailable` and nothing is stored, so the caller retries. A date pour never closed is FailedPrecondition.
- **`ResolveException`:** a blank note, an empty key or a malformed ID is InvalidArgument; an unknown ID NotFound. A repeat with the same key returns the exception unchanged; another key on a resolved one is FailedPrecondition. A resolved exception never reopens, even when the next run finds the same difference.
- **A redelivered event** opens nothing (inbox); a different event about the same (date, type, ref) opens nothing either. An undecodable event is permanent and goes to the dead-letter topic.

## Configuration

| Variable | Default | Use |
| --- | --- | --- |
| `DRIZZLE_RECON_ADDR` | `127.0.0.1:9151` | gRPC listen address |
| `DRIZZLE_RECON_PG_USER`, `_PASSWORD`, `_DATABASE` | `recon_app`, `recon_app`, `recon` | Postgres login (host and port from `DRIZZLE_PG_HOST`, `_PORT`) |
| `DRIZZLE_RECON_METRICS_PG_USER`, `_PASSWORD`, `_DATABASE` | `drizzle_metrics`, `drizzle_metrics`, `ledger` | The read-only login for the slot gauges (same host and port); Compose's Postgres creates it with the same password variable |
| `DRIZZLE_KAFKA_BROKERS` | `localhost:19092` | Kafka, for the consumer |
| `DRIZZLE_LEDGER_TARGET` | `localhost:9101` | Ledger gRPC |
| `DRIZZLE_POUR_TARGET` | `localhost:9121` | Pour gRPC |
| `DRIZZLE_TREASURY_TARGET` | `localhost:9131` | Treasury gRPC |
| `DRIZZLE_NETWORK_SIM_URL` | `http://127.0.0.1:8091` | The settlement advice |
| `DRIZZLE_RECON_BANK_SIM_TARGET` | empty | bank-sim's URL for the bank leg; empty runs without it (INV-8 still runs) |
| `DRIZZLE_RECON_PRUNE_OUTBOX_AFTER`, `DRIZZLE_RECON_PRUNE_INBOX_AFTER` | `168h`, `336h` | How long outbox and inbox rows are kept before the daily prune deletes them |
| `DRIZZLE_OPS_USER`, `DRIZZLE_OPS_PASSWORD` | empty (off) | Basic auth on recon's gRPC (`platform/opsauth`, ADR 0104), also sent on the calls to pour. Both or neither; the password is 32 bytes or more. Without them every RPC, health included, answers `Unauthenticated` |
| `DRIZZLE_OPS_AUTH_REQUIRED` | empty | `1`: recon refuses to start while the ops credentials are unset |

## Not yet

- The Compose services stack does not set `DRIZZLE_RECON_BANK_SIM_TARGET` yet, and the end-to-end harness's host processes run no bank-sim, so both run without the bank leg. Operator funding (`drizzlectl fund`, ADR 0056) debits `bank_cash` with no bank entry, so a funded stack opens `bank_mismatch` once the leg is on.
- Shortcuts: chain amounts use a local `10_000` base units per cent; the `network_payable` and `bank_cash` matches page the accounts' whole history on each run; only today's statement entries can be in flight, so one unposted since yesterday is a `bank_mismatch`.

## In the stack

- Compose runs it in the services stack on `127.0.0.1:9151`; pour reaches it as `recon:9151` and calls `Run(recon:<date>)` as the day close's last step. The end-to-end harness runs it as a host process.
- Operators read and close exceptions with `drizzlectl exceptions [--date D] [--open]` and `drizzlectl resolve --id --note`.
- `test/e2e/settlement_test.go` plays a clean day, the faults (a bad control total, an advice offset, an off-ledger outflow that shows as `asset_break`) and a liquidity shortfall. A test runs recon under a key of its own, never `recon:<date>`, which is pour's.

## Tests

- `go test ./services/recon/...`: the checks (`internal/match`), the INV-8 gauge (`internal/invariant`), the exception and slot gauges (`internal/metrics`) and config. No Docker.
- `go test -tags integration -count=1 ./services/recon/...`: `ReconService` and the consumer on testcontainers Postgres with fake ledger, pour and treasury clients, a fake network-sim and a fake bank-sim (`internal/recontest`). `TestSlotLag_ReadsWithMetricsRoleOnly` runs the Compose init script on its own Postgres and shows the role reads a slot's lag and is refused every table read and write and slot control.

## Layout

- `cmd/recon/`: the binary's entry point: the gRPC server and the Kafka consumer.
- `internal/match/`: the checks. `internal/queue/`: opening an exception and its event. `internal/service/`: the gRPC server. `internal/consumer/`: the events. `internal/invariant/`: the INV-8 job. `internal/metrics/`: the exception and replication slot gauges.
- `internal/config/`, `internal/db/` (sqlc), `internal/recontest/` (test harness: its Postgres for integration tests only, its fakes for any test).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

# recon

Core service, Pour path. Milestone M5.

## Job

The daily three-way match (ledger, chain, the network's advice) and the exception queue (ADR 0075). The bank leg and INV-8 come with `bank-sim` in M6.

## Interfaces

- **Serves:** gRPC `drizzle.recon.v1.ReconService` on `DRIZZLE_RECON_ADDR` (default `127.0.0.1:9151`): `Run`, `ListExceptions`, `ResolveException`. Ops only, never public.
- **Calls**, read only, never writing to them:
  - `treasury.GetOnChainBalances` and `GetTransfer`: recon's only view of the chain; it has no RPC URL.
  - `ledger.GetBalance` and `ListTransactions`.
  - `pour.GetBatch` and `ListClearingRecords`.
  - network-sim's `GET /v1/settlement-advice/{date}`, the network's own statement of the net and where to pay it.
- **Consumes** `drizzle.clearing.v1`, `drizzle.settlement.v1` and `drizzle.transfer.v1` (group `recon`) through the inbox: `clearing.exception`, `settlement.exception` and `transfer.failed` each open an exception; every other event is skipped.
- **Publishes** `recon.completed` (once per new run) and `recon.exception.opened` (once per exception) on `drizzle.recon.v1`, keyed by the business date, through the outbox and the `outbox-recon` Debezium connector. The shapes are frozen in `proto/drizzle/recon/v1` and `proto/drizzle/events/v1/recon.proto`.

## A run

`Run{business_date, idempotency_key}` (the key is `recon:<date>`) reads, in this order:

1. The chain at block B, the newest with 10 confirmations (`GetOnChainBalances(0)`): treasury's and the deposit addresses' USDC, the dust and the items in flight.
2. The ledger's stored `treasury_usdc` and `deposit_usdc` balances, read after B. No `as_of`: the ledger refuses one ahead of its database clock, and recon's clock may be.
3. The batch, its clearing records, the `network_payable` transactions, the advice and the batch's settlement transfer, read by the batch's `transfer_intent_key` (`settlement:<date>`, or `settlement:<date>:<n>` after an operator's retry); a batch with no key has no transfer to read.

Then it checks (`internal/match`, pure functions):

| Check | Exception type, ref |
| --- | --- |
| Every posted clearing record has its ledger transaction, whose `network_payable` leg is the amount less interchange (credit) for a purchase, the amount (debit) for a refund | `unmatched_clearing`, `<file_id>:<seq>` |
| Once the net is computed, it equals the advice's net | `advice_mismatch`, empty |
| A settled day with a positive net has one confirmed transfer, under the batch's intent key, of `net * 10_000` base units to the advice's address | `batch_transfer_mismatch`, the batch's intent key (`settlement:<date>` when it has none) |
| Assets in base units (INV-9): `chain - ledger` equals what is in flight, where `ledger = (treasury_usdc + deposit_usdc) * 10_000 + dust_base` and `chain = treasury_base + deposit_addresses_base` | `asset_break`, empty |
| An item pending now that the previous run, of any date, also listed as pending | `pending_stale`, the item's ref |

Treasury lists an item as pending only when its on-chain effect is at or before B and the ledger has not posted it yet. By kind: a `deposit` (seen, not credited) is on chain only and counts plus; a `settlement` (sent, not posted) has left the chain only and counts minus; a `sweep` moves money between the two addresses summed, so it counts nothing. A net of zero is settled with no transfer; a `receivable` or `settling` day has no transfer to check yet. The comparison is exact: one base unit either way is a break.

## Data

- `recon_runs`: one row per run, unique on the idempotency key and on (date, run_no), with the block it used and how many exceptions it opened.
- `pending_items`: the in-flight items each run listed.
- `exceptions`: unique on (business_date, type, ref), `open` or `resolved` with the operator's note and the resolving key. Types from recon's checks are in the table above; from events: the `clearing.exception` types (ref `<file_id>:<seq>` for a record, the file ID for `bad_file`), `advice_mismatch`, `liquidity_shortfall`, `network_unconfirmed` (ref empty) and `transfer_failed` (ref the intent key).
- `inbox`, `outbox`.

## Failure modes

- **Repeats.** Runs are serialized by an advisory lock. A stored key returns its run, built from the stored rows, without reading anything; a repeat or a concurrent call opens nothing twice. The same key for another date is FailedPrecondition. A new key makes `run_no + 1` with the same findings, and an exception already there, open or resolved, is not opened again (`exceptions_opened` counts only new ones).
- **A service it reads is down:** `Unavailable` and nothing is stored, so the caller retries. A date pour never closed is FailedPrecondition.
- **`ResolveException`:** a blank note, an empty key or a malformed ID is InvalidArgument; an unknown ID NotFound. A repeat with the same key returns the exception unchanged; another key on a resolved one is FailedPrecondition. A resolved exception never reopens, even when the next run finds the same difference.
- **A redelivered event** opens nothing (inbox); a different event about the same (date, type, ref) opens nothing either. An undecodable event is permanent and goes to the dead-letter topic.

## Configuration

| Variable | Default | Use |
| --- | --- | --- |
| `DRIZZLE_RECON_ADDR` | `127.0.0.1:9151` | gRPC listen address |
| `DRIZZLE_RECON_PG_USER`, `_PASSWORD`, `_DATABASE` | `recon_app`, `recon_app`, `recon` | Postgres login (host and port from `DRIZZLE_PG_HOST`, `_PORT`) |
| `DRIZZLE_KAFKA_BROKERS` | `localhost:19092` | Kafka, for the consumer |
| `DRIZZLE_LEDGER_TARGET` | `localhost:9101` | Ledger gRPC |
| `DRIZZLE_POUR_TARGET` | `localhost:9121` | Pour gRPC |
| `DRIZZLE_TREASURY_TARGET` | `localhost:9131` | Treasury gRPC |
| `DRIZZLE_NETWORK_SIM_URL` | `http://127.0.0.1:8091` | The settlement advice |

## Not yet

- The bank leg and INV-8 (M6).
- Shortcuts: chain amounts use a local `10_000` base units per cent until `platform/usdc` is on this branch; the `network_payable` match pages the account's whole history on each run.

## In the stack

- Compose runs it in the services stack on `127.0.0.1:9151`; pour reaches it as `recon:9151` and calls `Run(recon:<date>)` as the day close's last step. The end-to-end harness runs it as a host process.
- Operators read and close exceptions with `drizzlectl exceptions [--date D] [--open]` and `drizzlectl resolve --id --note`.
- `test/e2e/settlement_test.go` plays a clean day, the faults (a bad control total, an advice offset, an off-ledger outflow that shows as `asset_break`) and a liquidity shortfall. A test runs recon under a key of its own, never `recon:<date>`, which is pour's.

## Tests

- `go test ./services/recon/...`: the checks (`internal/match`) and config. No Docker.
- `go test -tags integration -count=1 ./services/recon/...`: `ReconService` and the consumer on testcontainers Postgres with fake ledger, pour and treasury clients and a fake network-sim (`internal/recontest`).

## Layout

- `cmd/recon/`: the binary's entry point: the gRPC server and the Kafka consumer.
- `internal/match/`: the checks. `internal/queue/`: opening an exception and its event. `internal/service/`: the gRPC server. `internal/consumer/`: the events.
- `internal/config/`, `internal/db/` (sqlc), `internal/recontest/` (test harness, integration tests only).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

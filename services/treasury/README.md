# treasury

Core service, Pour path. Milestones M4 and M6.

## Job

The only service that touches the chain. Watches deposits, sweeps them, checks liquidity, runs the ramp, sends settlement.

Built so far: settlement transfers (`SendSettlement`, `GetTransfer`, the `Transfer` workflow) and the liquidity check (`EnsureLiquidity`). Deposits, the block scanner, sweeps, `GetDepositAddress` and `GetOnChainBalances` come next (they answer `Unimplemented` until then); the ramp and `bank-sim` come in M6.

## Interfaces

- **Serves:** gRPC on `127.0.0.1:9131`: `GetDepositAddress`, `EnsureLiquidity`, `SendSettlement`, `GetTransfer`, `GetOnChainBalances`.
- **Calls:** `signer` (the treasury key's label is `treasury`; `cmd/treasury` creates it at startup, idempotent by label, and sends from its address), the chain RPC (behind `chain.Adapter`, the "ChainAdapter"), Temporal (the `Transfer` worker on task queue `treasury-transfer`), and later the ramp provider (behind `RampProvider`), `bank-sim` and `ledger`.
- **Events:** Publishes `deposit.detected`, `deposit.confirmed`, `sweep.confirmed` (topic `drizzle.deposit.v1`, keyed by `<tx_hash>:<log_index>`), `transfer.confirmed`, `transfer.failed` (topic `drizzle.transfer.v1`, keyed by the intent key) and `ramp.completed`. Each event is written to the outbox in the same transaction as the status change it reports, and Debezium's `outbox-treasury` connector publishes it. The shapes of the calls and events are frozen in `proto/drizzle/treasury/v1` and `proto/drizzle/events/v1/treasury.proto`.

## Data

Now: `transfers` (one row per intent, with the nonce and the call to sign), `transfer_attempts` (every attempt: fees fixed before signing, then raw transaction and hash, first send time), `nonces` (the next nonce per sending address) and `outbox`. Later: `deposit_addresses`, `deposits` and `chain_cursor` with deposits, `ramp_orders` in M6.

The service connects as `treasury_app`, which may update only status, hash, signature and confirmation columns, and never deletes a transfer or an attempt.

## Transfer flow

Write the intent, then look before you act: a crash anywhere replays the same nonce and the same bytes, so the chain sees one transfer (INV-7).

1. **Plan** (inside `SendSettlement`): under a row lock on `nonces`, in one transaction, store the transfer as `intent` with the next nonce. A repeat of the key returns the row; the same key with another amount or recipient is `FailedPrecondition`. Then start the workflow with the intent key as its ID (`REJECT_DUPLICATE`).
2. **Sign** attempt n with request key `<intent_key>:<n>`: its fees are stored first, so a retried signing asks the signer the same thing, and the raw transaction is stored before sending. A signed attempt is never signed again. The signer's `KEY_REUSED`, or a signed transaction that differs from the request in any field (nonce, to, data, value, gas, fees, chain), is a mismatch: nothing is stored, and the workflow handles it like a refusal (step 5).
3. **Submit** the stored bytes; the transfer becomes `submitted`. "Already known" and "nonce too low" count as sent.
4. **Await**: look up a receipt for every stored hash. At 10 confirmations it is `confirmed` (the token `Transfer` log is checked) or, if it reverted, `failed`.
   - No receipt (a reorg, a dropped transaction): clear the recorded confirmations and send the latest stored raw transaction again.
   - No receipt after `DRIZZLE_TREASURY_STUCK_AFTER`: sign a new attempt on the same nonce with fees set to the larger of ×1.25 rounded up, previous + 1, and the node's suggestion.
5. **Signer refusal or mismatch** of the first attempt: the intent becomes `cancelled`, and a zero-value self-transfer `cancel:<intent_key>` from the intent's sender on the same nonce goes through steps 2-4, so later nonces are not blocked. A refusal or mismatch of a later attempt, or of a cancel, fails the workflow and leaves the row as it is.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `DRIZZLE_TREASURY_ADDR` | `127.0.0.1:9131` | gRPC listen address |
| `DRIZZLE_TREASURY_PG_USER`, `_PASSWORD`, `_DATABASE` | `treasury_app`, `treasury_app`, `treasury` | Postgres role and database (host and port from `DRIZZLE_PG_HOST`, `_PORT`) |
| `DRIZZLE_TEMPORAL_TARGET` | `localhost:7233` | Temporal frontend |
| `DRIZZLE_SIGNER_TARGET` | `localhost:9141` | signer gRPC |
| `DRIZZLE_CHAIN_ID` | `31337` | chain transactions are signed for |
| `DRIZZLE_CHAIN_RPC_URL` | `http://127.0.0.1:8545` | chain JSON-RPC; kept out of logs and errors, since a provider URL can carry a key |
| `DRIZZLE_USDC_ADDRESS` | `0x5FbDB2315678afecb367f032d93F642f64180aa3` | the token |
| `DRIZZLE_TREASURY_CONFIRMATIONS` | `10` | blocks that make a transfer final (at least 1) |
| `DRIZZLE_TREASURY_STUCK_AFTER` | `2m` | time without a receipt before a new attempt |
| `DRIZZLE_TREASURY_BUFFER_MINOR` | `5000` | cents `EnsureLiquidity` wants on top of the net |

A malformed value stops the service at startup.

## Failure modes

- Crash after submit: on restart it reads the stored hash and the on-chain nonce; intent before effect means one transfer (INV-7).
- Stuck transaction: re-signed on the same nonce with higher fees; only one can be mined.
- Reorg before 10 confirmations: the stored raw transaction is resubmitted; orphaned deposits are never credited.
- Ramp provider failure: retried with the same key; the bank debit is never repeated.
- Transfer refused by `signer`: the allocated nonce is burned by a zero-value self-transfer, so later transfers aren't blocked.
- Someone else uses the treasury key's nonce: the workflow fails as `foreign` and the row stays as it was, for an operator.

## Tests

- `go test ./services/treasury/...`: the workflow's branches against Temporal's test suite, the fee, classification and config rules, and the RPCs' validation. No Docker.
- `go test -tags integration -run '<Name>' ./services/treasury/...`: the activities and RPCs against Postgres (pgtest) and a private Anvil per test with mining off, driven by a fake signer (`internal/treasurytest`).

## Layout

- `cmd/treasury/`: the binary: gRPC server and Temporal worker.
- `internal/chain/`: the chain adapter over `ethclient`.
- `internal/transfer/`: `Plan`, the `Transfer` workflow and its activities.
- `internal/service/`: the gRPC handlers.
- `internal/treasurytest/`: test harness and fake signer.
- `internal/config/`, `internal/db/` (sqlc output).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

# treasury

Core service, Pour path. Milestones M4 and M6.

## Job

The only service that touches the chain. Watches deposits, sweeps them, checks liquidity, runs the ramp, sends settlement.

Built so far: settlement transfers (`SendSettlement`, `GetTransfer`, the `Transfer` workflow), the liquidity check (`EnsureLiquidity`), deposits (`GetDepositAddress`, the block scanner, the `Sweep` workflow) and the balances recon reads (`GetOnChainBalances`). All five RPCs are served. The ramp and `bank-sim` come in M6. Their shapes are already frozen and nothing serves them yet: `EnsureLiquidityResponse` has `ramp_status` and `ramp_order_key` (both empty today), and `RampCompleted` (`ramp.completed`) is defined but not published.

One address per customer tells us whose money it is; the sweep is signed by the deposit key but paid for by treasury, so a deposit key never needs gas.

## Interfaces

- **Serves:** gRPC on `127.0.0.1:9131`: `GetDepositAddress`, `EnsureLiquidity`, `SendSettlement`, `GetTransfer`, `GetOnChainBalances`, `CancelUnverified` (pour's `ResolveUnverified` calls it).
- **Calls:** `signer` over mutual TLS, the one internal link that is not plaintext (ADR 0083: treasury presents its `treasury` certificate and trusts only the dev CA, so a signer certificate from another CA is refused; the treasury key's label is `treasury`; `cmd/treasury` creates it at startup, idempotent by label, and sends from its address; each customer's deposit key is `dep:<account_id>`, purpose DEPOSIT), `ledger` (`PostTransaction` for deposits, capital, suspense and sweeps, by account code), the chain RPC (behind `chain.Adapter`, the "ChainAdapter"), Temporal (the `Transfer`, `Resolve` and `Sweep` worker on task queue `treasury-transfer`), and later the ramp provider (behind `RampProvider`) and `bank-sim`.
- **Events:** Publishes `deposit.detected`, `deposit.confirmed`, `sweep.confirmed` (topic `drizzle.deposit.v1`, keyed by `<tx_hash>:<log_index>`), `transfer.confirmed`, `transfer.failed` (reason `reverted`, `refused`, `unverified` or `cancelled_by_operator`; topic `drizzle.transfer.v1`, keyed by the intent key) and `ramp.completed`. Each event is written to the outbox in the same transaction as the status change it reports, and Debezium's `outbox-treasury` connector publishes it. The shapes of the calls and events are frozen in `proto/drizzle/treasury/v1` and `proto/drizzle/events/v1/treasury.proto`. Deposit events are written only for customer deposits (they carry `account_id`), not for capital or suspense inflows. Sweeps are counted from `sweep.confirmed`; `transfer.confirmed` with kind `sweep` is the sending side.

## Data

- `transfers` (one row per intent, with the nonce and the call to sign), `transfer_attempts` (every attempt: fees fixed before signing, then raw transaction and hash, first send time), `nonces` (the next nonce per sending address) and `outbox`.
- `deposit_addresses`: one per customer account, with its signer key label and the ledger account code (`customer:<account_id>`) deposits are credited to.
- `deposits`: one row per token `Transfer` log to a deposit address or to treasury, keyed by `(tx_hash, log_index)`. `kind` is `deposit`, `capital`, `suspense_in` or `sweep` (the sweep's own leg, recorded only). `credited_minor` is the whole cents posted and `dust_base` the sub-cent remainder. `block_time` is the block's timestamp, set at confirmation; its UTC date is every posting's business date. Status: `detected`, then `confirmed`, `credited`, `swept`; or `orphaned` (its block left the chain); or `dust` (under one cent: never posted, never swept).
- `chain_cursor`: the scanner's last block and its hash, per chain.
- Later: `ramp_orders` in M6.

The service connects as `treasury_app`, which may update only status, hash, signature, confirmation and block columns, and never deletes a transfer, an attempt or a deposit.

## Transfer flow

Write the intent, then look before you act: a crash anywhere replays the same nonce and the same bytes, so the chain sees one transfer (INV-7).

1. **Plan** (inside `SendSettlement`): under a row lock on `nonces`, in one transaction, store the transfer as `intent` with the next nonce. A repeat of the key returns the row; the same key with another amount or recipient is `FailedPrecondition`. A day's first settlement is `settlement:<date>`; an operator's retry (pour's `RetrySettlement`) is `settlement:<date>:<n>`, n from 2, parsed by `platform/settlementkey`. A new settlement intent while another of its date is in any status but `failed` or `cancelled` is `FailedPrecondition`: the check runs under the same nonce lock, so at most one settlement per business day can confirm (INV-7). Then start the workflow with the intent key as its ID (`REJECT_DUPLICATE`).
2. **Sign** attempt n with request key `<intent_key>:<n>`: its fees are stored first, so a retried signing asks the signer the same thing, and the raw transaction is stored before sending. A signed attempt is never signed again. The signer's `KEY_REUSED`, or a signed transaction that differs from the request in any field (nonce, to, data, value, gas, fees, chain), is a mismatch: nothing is stored, and the workflow handles it like a refusal (step 5).
3. **Submit** the stored bytes; the transfer becomes `submitted`. "Already known" and "nonce too low" count as sent.
4. **Await**: look up a receipt for every stored hash. At 10 confirmations it is `confirmed` (the token `Transfer` log is checked) or, if it reverted, `failed`.
   - No receipt (a reorg, a dropped transaction): clear the recorded confirmations and send the latest stored raw transaction again.
   - No receipt after `DRIZZLE_TREASURY_STUCK_AFTER`: sign a new attempt on the same nonce with fees set to the larger of ×1.25 rounded up, previous + 1, and the node's suggestion.
   - Treasury cannot check the result: the transfer ends `unverified` with `transfer.failed{unverified}`, written in one transaction, and is never signed or sent again. That happens when a final receipt's `Transfer` log does not match the intent, when another transaction used the nonce, when nothing is final `DRIZZLE_TREASURY_CONFIRM_TIMEOUT` after attempt 1 was first sent (a mined transfer still short of 10 confirmations included), or when attempt `DRIZZLE_TREASURY_MAX_ATTEMPTS` is stuck. A final confirmation or revert always wins over the timeout. There is no automatic way out of `unverified`: an operator decides, with `CancelUnverified` (step 6).
5. **Signer refusal or mismatch** of the first attempt: the intent becomes `cancelled`, and a zero-value self-transfer `cancel:<intent_key>` from the intent's sender on the same nonce goes through steps 2-4, so later nonces are not blocked. A refusal or mismatch of a later attempt ends the transfer `unverified` without a cancel, since an earlier attempt may still be mined on the nonce. A refusal of a cancel ends the `cancel:` row `unverified`; the original intent stays `cancelled`.
6. **Operator recovery** (`CancelUnverified`, settlement keys only): an unverified transfer is settled by spending its nonce, not by guessing. Treasury reads, and only reads, a receipt for every signed attempt of the transfer and of its `cancel:` row, and the treasury address's nonce at the head and at the confirmed height. The first rule that applies wins:
   - a hash mined with fewer than 10 confirmations: refused, `still_pending`;
   - the transfer's hash final and succeeded with the right `Transfer` log: `confirmed`, with that hash, block and confirmations, and `transfer.confirmed`; with another log: refused, `bad_receipt`; reverted: `failed` with `transfer.failed{reverted}`;
   - the cancel's hash final (succeeded or reverted: it used the nonce): `cancelled` with `transfer.failed{cancelled_by_operator}`;
   - the nonce used at the confirmed height by another transaction: refused, `nonce_used`, nothing sent; used at the head only: `still_pending`;
   - the nonce free and a cancel already ended `unverified`: refused, `cancel_unverified` (a hand job);
   - the nonce free: the transfer becomes `cancelling` and the zero-value self-transfer `cancel:<intent_key>` is stored on the same nonce, in one transaction, and the `Resolve` workflow (ID `cancel:<intent_key>`, `REJECT_DUPLICATE`) runs it through steps 2-4. Its attempt 1 bids above the transfer's last signed attempt (`nextFees`), so the node takes it in place of one still in its pool. `FinishResolve` then ends the transfer: `cancelled` with `transfer.failed{cancelled_by_operator}` when the cancel confirmed or reverted; when the cancel ended `unverified`, the chain is read again, so a transfer that mined first stands (`confirmed`, or `failed` if it reverted), and anything else goes back to `unverified` with no new event.

   A transfer already `cancelling` or final is returned as it stands, so a repeat sends nothing; one still `intent` or `submitted` is refused, `not_unverified`. The reason is the first word of the `FailedPrecondition` message. `cancelling` is not final: pour keeps waiting through it.

## Deposit and sweep flow

Every deposit is keyed by its log, `<tx_hash>:<log_index>`, so a rescan, a duplicate log or a crash credits it once (INV-5).

1. **Address** (`GetDepositAddress`): the signer creates the key `dep:<account_id>` (idempotent by label); the address is stored with the code `customer:<account_id>`. A stored address is returned without asking the signer.
2. **Scan** (every second): read the token's `Transfer` logs to treasury and every deposit address from the cursor, at most 500 blocks per tick. A cursor hash that is no longer canonical steps back by the confirmation count. Each log is stored once as `detected`; a new customer deposit also writes `deposit.detected`. Classification is by recipient, then sender: to a deposit address is `deposit`; to treasury from a deposit address is `sweep`, from a capital source `capital`, from anyone else `suspense_in`. The first tick seeds the cursor at the head and scans nothing, so tokens sent to treasury before its first start are never posted.
3. **Confirm**: a row whose block hash changed is `orphaned`; at 10 confirmations it becomes `confirmed` (or `dust` under one cent) with `deposit.confirmed`, in one transaction.
4. **Post**: `deposit_usdc` (`dep:`), `capital` (`cap:`) or `suspense_in` (`sus:`) for `credited_minor`, then `credited`. A refused posting (say, a customer without a ledger account yet) is retried next tick; the other rows go on.
5. **Sweep** (workflow `sweep:<ref>`, `REJECT_DUPLICATE`, started only for a `credited` deposit, so after its posting):
   - `PrepareSweep` checks the authorization's nonce (`keccak256("sweep:<ref>")`) on chain. It has the deposit key sign a fixed EIP-3009 authorization of the full amount, dust included, to treasury (request key `sweep:<ref>:1`), checks that it recovers to the deposit address, and plans a treasury transaction calling `transferWithAuthorization`.
   - `Transfer` runs inline under the same key; its log check expects the deposit address as the sender.
   - `FinishSweep` posts `sweep` (`treasury_usdc` D, `deposit_usdc` C) once the authorization is used at the confirmed height, whoever submitted it, then marks the row `swept` and writes `sweep.confirmed`.

`GetOnChainBalances` reads treasury and every deposit address at one block (default: the newest with 10 confirmations). It also returns the dust (the sub-cent parts of credited deposits, plus whole deposits under a cent) and the pending items (deposits not yet credited, and settlements and sweeps mined but not yet confirmed). With these, recon's comparison of `(treasury_usdc + deposit_usdc)*10_000 + dust` with the chain is exact (INV-9). The sweep's own leg is left out: it moves funds already counted.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `DRIZZLE_TREASURY_ADDR` | `127.0.0.1:9131` | gRPC listen address |
| `DRIZZLE_TREASURY_PG_USER`, `_PASSWORD`, `_DATABASE` | `treasury_app`, `treasury_app`, `treasury` | Postgres role and database (host and port from `DRIZZLE_PG_HOST`, `_PORT`) |
| `DRIZZLE_TEMPORAL_TARGET` | `localhost:7233` | Temporal frontend |
| `DRIZZLE_SIGNER_TARGET` | `localhost:9141` | signer gRPC |
| `DRIZZLE_TREASURY_TLS_CERT`, `_KEY` | required | treasury's client certificate and key for the signer link (`make certs` writes the dev pair to `deploy/certs/dev`) |
| `DRIZZLE_TREASURY_TLS_CA` | required | the CA the signer's certificate must chain to |
| `DRIZZLE_CHAIN_ID` | `31337` | chain transactions are signed for |
| `DRIZZLE_CHAIN_RPC_URL` | `http://127.0.0.1:8545` | chain JSON-RPC; kept out of logs and errors, since a provider URL can carry a key |
| `DRIZZLE_USDC_ADDRESS` | `0x5FbDB2315678afecb367f032d93F642f64180aa3` | the token |
| `DRIZZLE_TREASURY_CONFIRMATIONS` | `10` | blocks that make a transfer final (at least 1) |
| `DRIZZLE_TREASURY_STUCK_AFTER` | `2m` | time without a receipt before a new attempt |
| `DRIZZLE_TREASURY_CONFIRM_TIMEOUT` | `30m` | time after attempt 1's first send within which a transfer must be final, else it ends `unverified` (positive) |
| `DRIZZLE_TREASURY_MAX_ATTEMPTS` | `5` | signed attempts a transfer may make; a stuck last attempt ends it `unverified` (at least 1) |
| `DRIZZLE_TREASURY_BUFFER_MINOR` | `5000` | cents `EnsureLiquidity` wants on top of the net |
| `DRIZZLE_LEDGER_TARGET` | `localhost:9101` | ledger gRPC, for deposit, capital, suspense and sweep postings |
| `DRIZZLE_TREASURY_CAPITAL_SOURCES` | `0x0000000000000000000000000000000000000000` | comma-separated senders whose transfers to treasury are capital; setting it replaces the default, so a testnet run can leave out the zero address |
| `DRIZZLE_TREASURY_EIP712_NAME`, `_VERSION` | `USDC`, `2` | the token's EIP-712 domain; treasury refuses to start when the token reports another |
| `DRIZZLE_TREASURY_CRASH_POINT`, `_CRASH_MARKER` | empty | test hook, unset everywhere but `make test-chaos`: `after_submit` exits the process once, after a settlement's transaction reaches the node and before it is recorded as sent; the marker file, required with it, is created first so a restart runs on |

A malformed value stops the service at startup.

In the services stack (`compose.services.yml`) treasury is a container on `127.0.0.1:9131` that reaches the signer as `signer:9141`, Temporal, the ledger and, by default, the Compose Anvil at `http://anvil:8545`. Every variable above passes through as `${VAR:-}`, an empty one meaning the default, so a testnet environment reaches the container; `DRIZZLE_CHAIN_RPC_URL` is the one with a Compose default. It does not depend on the chain stack (a testnet run needs no Anvil), so `make` brings `chain` up first: boot checks the token's EIP-712 domain, creates the `treasury` key at the signer, and exits when either fails, and the container is not restarted. Compose mounts `deploy/certs/dev` read-only at `/certs` for the signer link. The end-to-end harness runs it as a host process instead in `make test-e2e`, with `DRIZZLE_CHAIN_RPC_URL` set to the local Anvil whatever the environment holds and the TLS variables pointing at the same files in `deploy/certs/dev`. The scenarios are in `test/e2e/treasury_test.go`.

## Failure modes

- Crash after submit: on restart it reads the stored hash and the on-chain nonce; intent before effect means one transfer (INV-7). `make test-chaos` kills the real process at that point and checks the day still pays once (`test/chaos`).
- Stuck transaction: re-signed on the same nonce with higher fees; only one can be mined.
- Reorg before 10 confirmations: the stored raw transaction is resubmitted. An orphaned deposit is never credited; a deposit mined again in a new block goes back to `detected` and is credited once. A reorg deeper than the confirmation count is out of scope (finality assumption).
- Crash after a deposit's posting and before `credited`: the next tick posts again and the ledger replays the key.
- Ledger account missing for a customer: the posting is retried every tick, never a crash.
- Signer refuses a sweep's authorization: the sweep ends, the row stays `credited` (still in `deposit_usdc`, which is consistent for recon), and no nonce is used. A refusal of the treasury transaction cancels its nonce as for any transfer, and the sweep ends without posting. Re-sweeping is an operator task.
- Someone else submits our authorization first: our transaction reverts (`transfer.failed{reverted, kind sweep}`), but the authorization is used, so `FinishSweep` still posts the sweep once.
- A deposit under one cent stays on its deposit address for good; `dust_base` counts it, so recon balances.
- Ramp provider failure: retried with the same key; the bank debit is never repeated.
- Transfer refused by `signer`: the allocated nonce is burned by a zero-value self-transfer, so later transfers aren't blocked.
- Someone else uses the treasury key's nonce: the transfer ends `unverified` with `transfer.failed{unverified}`, for an operator.
- A mined transfer whose `Transfer` log does not match the intent (bad receipt): `unverified`, with the event, never `confirmed`.
- No confirmation within `DRIZZLE_TREASURY_CONFIRM_TIMEOUT`, or attempt `DRIZZLE_TREASURY_MAX_ATTEMPTS` stuck: `unverified`, with the event. No further attempt is signed, so no second transaction ever goes out on another nonce (INV-7).
- An unverified sweep is never started again by the scanner (an attempt may still mine on its nonce); its deposit stays `credited`.
- An unverified settlement has an operator's way out: `CancelUnverified` (pour's `ResolveUnverified`) confirms it if one of its hashes is final, otherwise spends its nonce with a cancel; after `cancelled` (or a final revert) pour's `RetrySettlement` pays the day under the next key. Nothing watches unverified transfers in the background. An unverified sweep has no such path yet.
- `CancelUnverified` refused with `cancel_unverified`: the operator's cancel itself ended `unverified` (the signer refused it, or it never confirmed). Neither its key nor its workflow ID can be used again, so the transfer needs a hand check of the chain.
- Nonce gap (a known limit): if a first-attempt refusal's cancel ends `unverified`, its nonce may stay unused, and every later treasury transaction, a retry's included, waits behind it. The open-settlement check does not see it.
- An unverified or cancelling settlement that mined drops out of the pending items of `GetOnChainBalances` (it lists `submitted` transfers only), so recon may show a gap for that day; the `transfer_failed` exception explains it.

## Tests

- `go test ./services/treasury/...`: the Transfer and Sweep workflows' branches against Temporal's test suite, the fee, classification and config rules, and the RPCs' validation. No Docker.
- `go test -tags integration -run '<Name>' ./services/treasury/...`: the activities, the scanner and the RPCs against Postgres (pgtest) and a private Anvil per test with mining off, driven by a fake signer and a fake ledger (`internal/treasurytest`).

## Layout

- `cmd/treasury/`: the binary: gRPC server and Temporal worker.
- `internal/chain/`: the chain adapter over `ethclient`, and the token domain check.
- `internal/transfer/`: `Plan`, the `Transfer` and `Resolve` workflows and their activities, and `CancelUnverified`.
- `internal/scanner/`: the block scanner and the classification of inflows.
- `internal/sweep/`: the `Sweep` workflow and its activities.
- `internal/service/`: the gRPC handlers.
- `internal/treasurytest/`: test harness, fake signer, fake ledger and fake workflow starter.
- `internal/config/`, `internal/db/` (sqlc output).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

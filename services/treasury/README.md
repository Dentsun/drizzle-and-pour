# treasury

Core service, Pour path. Milestones M4 and M6.

## Job

The only service that touches the chain. Watches deposits, sweeps them, checks liquidity, runs the ramp, sends settlement.

## Interfaces

- **Serves:** gRPC: `GetDepositAddress`, `EnsureLiquidity`, `SendSettlement`, `GetTransfer`, `GetOnChainBalances`.
- **Calls:** `signer`, the chain RPC (behind `ChainAdapter`), the ramp provider (behind `RampProvider`), `bank-sim`, `ledger`.
- **Events:** Publishes `deposit.detected`, `deposit.confirmed`, `sweep.confirmed`, `transfer.confirmed`, `ramp.completed`.

## Data

`deposit_addresses`, `deposits`, `chain_cursor`, `transfers`, `nonces`, `ramp_orders`.

## Failure modes

- Crash after submit: on restart it reads the stored hash and the on-chain nonce; intent before effect means one transfer (INV-7).
- Stuck transaction: re-signed on the same nonce with higher fees; only one can be mined.
- Reorg before 10 confirmations: the stored raw transaction is resubmitted; orphaned deposits are never credited.
- Ramp provider failure: retried with the same key; the bank debit is never repeated.
- Transfer refused by `signer`: the allocated nonce is burned by a zero-value self-transfer, so later transfers aren't blocked.

## Layout

- `cmd/treasury/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

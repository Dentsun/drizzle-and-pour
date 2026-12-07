# recon

Core service, Pour path. Milestone M5.

## Job

The daily three-way match (ledger, clearing, chain, plus bank) and the exception queue.

## Interfaces

- **Serves:** gRPC: `Run`, `ListExceptions`, `ResolveException`.
- **Calls:** `ledger`, `pour`, `treasury`, `bank-sim`: read only, it never writes to them.
- **Events:** Publishes `recon.completed`, `recon.exception.opened` on `drizzle.recon.v1`, keyed by the business date. The shapes are frozen in `proto/drizzle/recon/v1` and `proto/drizzle/events/v1/recon.proto`.

## Data

`recon_runs`, `exceptions` (typed, open or resolved with a note).

## Failure modes

- Any mismatch becomes a typed exception rather than a silent fix (INV-9).
- Rerun for a day gives the same result.
- In-flight items: comparisons use one block height and one ledger snapshot; a deposit, sweep or transfer in flight is `pending`, and becomes an exception only if still pending at the next run.

## Layout

- `cmd/recon/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

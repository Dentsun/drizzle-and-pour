# pour

Core service, Pour path. Milestones M3 (clearing) and M5 (settlement).

## Job

Clearing and settlement. Runs the `DailyClose` Temporal workflow.

## Interfaces

- **Serves:** gRPC: `CloseDay`, `ResumeDay` (operator signal after an advice mismatch), `GetBatch`, `ListClearingRecords`. Ops gRPC, never public.
- **Calls:** `network-sim` (clearing file, settlement advice), `ledger` (`CaptureHold`, `PostTransaction`, `ExpireHolds`), `treasury` (`EnsureLiquidity`, `SendSettlement`), `policy.ResolveCard` (force posts and unknown cards), `recon.Run`.
- **Events:** Publishes `clearing.file.processed`, `clearing.record.posted`, `clearing.exception`, `settlement.confirmed`, `settlement.blocked`.

## Data

`clearing_files`, `clearing_records`, `settlement_batches`.

## Failure modes

- Bad checksum or control totals: the whole file is rejected before anything posts.
- Crash mid-file: Temporal resumes and posted records are skipped by key `clr:<file_id>:<seq>`.
- Day close run twice: the workflow ID `daily-close-<date>` with `AllowDuplicateFailedOnly` refuses a second run unless the first failed, e.g. on a rejected file.
- Unknown card: not posted, `unknown_card` exception, the day's settlement is blocked.
- Card numbers in the clearing file: hashed on receipt; the stored copy holds only HMACs.
- Advice mismatch: nothing is paid, an exception opens and the workflow waits for an operator.

## Layout

- `cmd/pour/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

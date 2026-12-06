---
status: accepted
---

# `pour` and `DailyClose` on Temporal from M3

Decided by Denton, 2026-12-05 (sprint 2 planning). It uses Temporal, already approved by ADR 0007 and ADR 0016.

## Context

Day close is a long, ordered, resumable job: fetch a file, check it, post each record, expire holds, compute the net, and in M5 go on to settlement and reconciliation. It must survive a crash halfway through a file, run once per business date, and be safely retried. Temporal is in the stack for exactly this, and building the workflow shape in M3 means M5 extends it instead of rewriting it.

## Options considered

- **A plain job in `pour` with state in its own tables:** fewer moving parts now, but retries, timers and resuming after a crash get rebuilt by hand, and M5 would migrate it onto Temporal anyway. Rejected.
- **Wait for M5 to introduce Temporal:** M3 would ship a throwaway runner. Rejected.
- **`DailyClose` as a Temporal workflow from the start, with steps 1 to 5 now and 6 to 11 in M5:** chosen.

## Decision

- A new service, `pour`, runs the `DailyClose` workflow and its activities in the same binary as its gRPC server. It posts through the ledger's existing `CaptureHold` and `PostTransaction`, and resolves cards through `policy`.
- Steps now: fetch the file, validate it (checksum, count, totals), post each record, expire holds, compute the net. Steps 6 to 11 arrive in M5; `ResumeDay` waits for M5 too.
- The workflow ID is `daily-close-<date>` with the reuse policy `AllowDuplicateFailedOnly`. A second run for a date that succeeded or is running returns the existing batch (INV-5). A date whose file was rejected can run again with a corrected file.
- Every ledger call carries a key derived from the record or the date (`clr:<file_id>:<seq>`, `expire:<as_of date>:<hold id>`), never a random one, so a crash or a second delivery posts each record once (INV-6).
- The stored copy of the clearing file holds card HMACs only. The raw card number is replaced before the copy is written, and never appears in a log line or an event.
- A bad file is rejected before any posting, with a `clearing.exception` event and a `blocked` batch.

## Consequences

- `pour` needs Temporal running, so `temporal` is in the `services` Compose stack from the start (ADR 0057).
- Workflow code must stay deterministic; all I/O lives in activities, and the Temporal test suite covers rejection, a repeat run and a rerun after a rejected file.
- A new database role, `pour_app`, follows the ledger's pattern.
- The batch status `computed` is the hand-off point to M5.

## Revisit when

M5 adds settlement and reconciliation (the workflow grows, and signals or child workflows may be needed), or scheduled day close replaces the on-demand close.

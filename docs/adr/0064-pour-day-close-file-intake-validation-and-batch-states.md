---
status: accepted
---

# pour day close: file intake, validation and batch states

## Context

ADR 0060 put `pour` and `DailyClose` on Temporal, with workflow ID `daily-close-<date>`, reuse policy `AllowDuplicateFailedOnly`, a stored file that holds card HMACs only, and a bad file rejected before anything posts. ADR 0063 fixed the file: JSON Lines, a trailer whose `sha256` covers every line before it, and faults that rewrite only the trailer of the copy network-sim serves. The first `pour` task has to settle what is hashed and stored, how a corrected file for a rejected day can run, how the batch row follows the runs, and how `CloseDay` stays idempotent while a run is still going.

## Considered Options

**What identifies a file**
- **The hash of the whole body as served:** chosen. A fault rewrites only the trailer, and the header's network file ID is the same in the bad copy and the corrected one.
- **The trailer's hash, or the network's file ID:** rejected. The corrected file would collide with the rejected row, so a corrected day could never run.

**Where the checksum is checked**
- **Hash the raw lines before the trailer in `FetchFile` and store that hash:** chosen. `pour` stores only the HMAC copy, so step 2 cannot recompute a hash over the raw bytes.
- **Store the raw body:** rejected. It holds card numbers.

**How the batch row knows a run is new**
- **Record the Temporal run ID that last wrote the row and reset only for a different one:** chosen.
- **Decide from file statuses:** rejected. It races with a rejecting run that is still open, and can leave `running` with nothing running.

## Decision

1. **Two hashes, both computed in `FetchFile` on the raw body before any replacement.** `sha256` is the lowercase hex hash of the whole body as served; it is the file's identity, and `clearing_files` is unique on `(business_date, sha256)`. `body_sha256` is the lowercase hex hash of every line before the last, each with its newline (the trailer's rule), so `ValidateFile` compares it with the trailer from stored data alone. The raw body is never stored.
2. **The stored copy** (`clearing_files.bytes`) is the header line as received, each record re-encoded with `pan` removed and `pan_hmac` added (standard base64 of the 32 raw HMAC bytes, as `encoding/json` writes a `[]byte`; other fields are kept), and the trailer as received.
3. **A body that cannot be parsed is stored without bytes:** a line that is not a JSON object, a record without a non-empty string `pan`, no trailer line, or a body over 64 MiB. `bytes` and `body_sha256` are NULL and the status is `received`; `ValidateFile` rejects it like any bad file, so there is one rejection path. Errors and the exception's `detail` say `malformed` and never quote a line.
4. **`file_id` is `pour`'s own `clearing_files.id`** (a database uuidv7), the ID posting keys use. A partial unique index allows at most one accepted file (`validated` or `processed`) per date, so no date posts twice (INV-6). There is no network file ID column. A second accepted file is treated as a bug: the activity retries and nothing posts.
5. **Batch states are `running`, `blocked` and `computed`.** The row records the Temporal run ID that last wrote it (`run_id`). Every batch write by an activity sets it from the activity's run; `ValidateFile` upserts the batch, so it also works for a run started without `CloseDay`. `CloseDay` writes after starting the workflow: an insert as `running` with the returned run ID that, on conflict, resets the row only where the stored run ID differs. A running or completed run comes back with the same ID, so nothing changes (including a completed run whose batch a later step blocked, and an old run that committed its rejection but is not yet marked failed). Only a new run, allowed after a failure, has a new ID and resets `blocked` to `running`; if that run already wrote its outcome, the IDs match and nothing is overwritten. `DailyClose` never continues as new, because the run ID returned at start is the first run of a chain. Until the net is computed the money columns are 0.
6. **`CloseDay` start rule.** `ExecuteWorkflow` with ID `daily-close-<date>`, the task queue, `WORKFLOW_ID_REUSE_POLICY_ALLOW_DUPLICATE_FAILED_ONLY` and `WorkflowExecutionErrorWhenAlreadyStarted` left false. With that flag false, Go SDK v1.48.0 returns the current or last run instead of an error, both while one runs and after one succeeded, so there is no already-started error to catch. Then the batch write above, then a read of the row. `CloseDay` does not wait for the run; a Temporal error is Unavailable and writes nothing.
7. **A 404 from network-sim, or any answer but 200, is a retryable activity error**, so the run waits until the date is cut. Activities have a 1-minute start-to-close timeout and retry from 1 s, doubling, up to 1 min, without limit. Shortcut: a close for a date network-sim never cuts retries until an operator terminates it; `ResumeDay` in M5 revisits it.
8. **A rejection is a non-retryable application error of type `bad_file`.** Without it the unlimited retries would never fail the run, and a rerun would never be allowed. The file is marked `rejected`, one `clearing.exception` (type `bad_file`, a short `detail`) goes through the outbox, and the batch is `blocked`, in one transaction. A retry after that commit finds the file `rejected`, blocks the batch again, publishes nothing and returns the same error.
9. **The package is `internal/dayclose`,** not `internal/workflow`, which would shadow the SDK's `workflow` package.
10. **gRPC port 9121** (`DRIZZLE_POUR_ADDR`). Temporal at `DRIZZLE_TEMPORAL_TARGET`, namespace `default`, task queue `pour-daily-close`. The PAN key is read by `platform/pan.KeyFromEnv`, so the 32-byte rule is not copied a third time.

## Consequences

A corrected file for a rejected day runs as a new row and a new run, and the date keeps exactly one exception per bad file. A date can never hold two accepted files. `CloseDay` is idempotent on the date without its own key table: Temporal's workflow ID is the claim. The tests of the reuse policy (`TestCloseDay_*`, `TestDailyClose_*Run*` in `internal/service`) need a real Temporal server, the Compose one (`make up STACKS="postgres temporal"`); they skip without it locally and fail under `CI`. The Go SDK's dev server is not used because it downloads the Temporal CLI. The stored copy changes byte layout for records (keys sorted by `encoding/json`), so it is not the network's file; `body_sha256` keeps the trailer check possible anyway.

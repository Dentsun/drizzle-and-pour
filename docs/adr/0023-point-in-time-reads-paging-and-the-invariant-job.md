---
status: accepted
---

# Point-in-time reads, keyset paging and the minute invariant job

Accepted. Taken without asking during the M1 run; ratified by Denton, 2026-12-04.

## Context

Step 1.5 of M1 builds what ADR 0020 and the design doc already promise (`TrialBalance`, `as_of` on `GetBalance`, keyset-paged lists) and the live check the design doc calls the minute job. The decisions left open were how an `as_of` read is bounded, what the read transaction looks like, how the job reports, which metrics library it uses, and how the properties are run.

## Decision

- **`as_of` is `transactions.created_at`.** The ledger stores no commit time, and `created_at` is the transaction's start time on the database clock (`now()`). An `as_of` read sums the entries of transactions with `created_at <= as_of`. A transaction that started before `as_of` and commits after it is counted by a later read and not by an earlier one; the README says to ask for an `as_of` a little in the past while calls are in flight. An account is listed in a point-in-time `TrialBalance` if it existed by `as_of` or if entries up to `as_of` name it, because a posting can start before the transaction that created its account and still commit after it (found by `TestTrialBalance_AsOfListsAnAccountPostedToBeforeItsCreatedAt`). An `as_of` later than the database clock is refused with `INVALID_ARGUMENT`; the clock is the database's, because the ledger reads none of its own.
- **`TrialBalance` without `as_of` reads the stored balances** (one row per account, with `held_minor`); with `as_of` it rebuilds from entries (`held_minor` is 0). `GetBalance` with `as_of` rebuilds one account the same way. Totals are summed in big integers, and a total outside `int64` is an error, not a wrapped number.
- **Reads run in `REPEATABLE READ, READ ONLY`** (`readTx`), as the design doc says: the statements of one read share a snapshot, and a read cannot write. The replay check uses the same.
- **Keyset paging stays as ADR 0020 decided:** ascending by ID, `limit` (default 50, maximum 200, clamped; negative refused), `page_token` is the last ID served, one extra row is fetched to know whether `next_page_token` is empty. The proto field names are the ones already in `ledger.proto`. Rows committed before paging started are served exactly once; a row whose ID falls before the cursor but commits after that page was served is not revisited.
- **The check is `internal/replay.Check`** (INV-1 per transaction, INV-2, posted from entries, held from active holds, each hold against its `hold_events`) and **the job is a goroutine in the ledger process**, started by `cmd/ledger` with its own context: one check at start, then every `DRIZZLE_LEDGER_INVARIANT_INTERVAL` (default 1 minute). A failure is logged and counted, never a panic. A check that cannot read the database counts an error and leaves the gauge alone.
- **Metrics are written by hand** in the Prometheus text format and served at `/metrics` on `DRIZZLE_LEDGER_METRICS_ADDR` (default `:9102`): `ledger_invariant_ok` (absent before the first check), `ledger_invariant_failures_total`, `ledger_invariant_check_errors_total`.
- **Properties** use `pgregory.net/rapid` (ADR 0007): 100 sequences per property per push, `RAPID_SEQUENCES=1000` nightly.

## Considered Options

- **Always-on trigger instead of a periodic replay:** a trigger could assert, at every commit, that `balances` equals the entries it covers. It would catch drift at once and never miss a tick, but it adds a read per write to the hottest path (every capture locks the same two revenue rows), and it cannot see the hold side or a balance row edited by someone who disabled triggers. A job outside the write path costs nothing per call and checks from the facts. Rejected; the interval is the price, and the balance trigger already guards INV-1 at commit.
- **Offset paging, or a `(created_at, id)` cursor:** ADR 0020 rejected both. `created_at` is the transaction's start time, so it does not follow commit order either, and the ID alone already is a total order with an index.
- **A separate RPC for point-in-time reads, instead of `as_of` on the existing ones:** one more method per read and two answers to "what is the balance". An optional field keeps one method, and the response says plainly (`held_minor` 0) what a past answer does not contain.
- **Keeping `held_minor` in an `as_of` answer by replaying `hold_events` to that time:** possible, but `hold_events` do not record what each capture released, and `expires_at` moves holds out of `active` with no event time of their own that a reconciliation needs. Rejected; reconciliation compares posted balances.
- **A Prometheus client library, or the OpenTelemetry metrics SDK and the Collector:** the idiomatic route, and the Collector already exposes metrics to Prometheus (ADR 0016). Neither `client_golang` nor the OpenTelemetry metrics SDK is in `go.mod` or in ADR 0007's list, and three series do not need one. Rejected for now; moving to OpenTelemetry when the other services export metrics is a small change behind `/metrics`.
- **A separate process for the job:** isolates it from the ledger's pool and memory, at the cost of another binary and image. Rejected for M1: a goroutine with its own context is enough, and it reads through the same `ledger_app` pool. Revisit if a check ever slows calls (it scans every entry; see the shortcut in `replay.Check`).
- **Reading `TrialBalance` always from entries:** the strongest answer, linear in the ledger. Rejected for the live call; the job does that comparison every minute.

## Consequences

- A `GetBalance` or `TrialBalance` with `as_of` costs a scan of the entries up to that time (the `transactions (created_at)` index and `entries (account_id, id)` keep it usable for reconciliation, not for the hot path).
- The job shares the pool with the service. A check holds one `REPEATABLE READ` snapshot for its whole run, so on a very large ledger it also holds back vacuum for that long.
- Prometheus does not scrape `:9102` yet: the Compose stack scrapes containers and the ledger runs on the host. A scrape target and an alert on `ledger_invariant_ok == 0` and `absent(ledger_invariant_ok)` come with the ledger's container.
- `hold_held_minor` is exact only for an active hold with no capture; with partial captures the events give a ceiling (the capture event stores the amount, not the part released).
- Known gaps, unchanged (see the design doc): a balanced pair added to an old transaction passes the trigger; no request fingerprint on idempotency keys; a second void of one increment under another key; `-0.0` in `reference` replays as `0.0`. The properties do not try to break these.

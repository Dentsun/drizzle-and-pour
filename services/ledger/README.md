# ledger

Core service, both paths. Milestone M1.

## Job

Double-entry postings, holds and balances. The source of truth for money. It knows no business rules: it doesn't know what a card is.

## Interfaces

- **Serves:** gRPC (`proto/drizzle/ledger/v1/ledger.proto`): `CreateAccount`, `PostTransaction`, `PlaceHold`, `IncrementHold`, `ReleaseHold`, `CaptureHold`, `ExpireHolds`, `GetBalance`, `ListTransactions`, `ListHolds`, `TrialBalance`, `SummarizeCustomer`. Each RPC has its own `XxxResponse` message and the enum values carry a prefix, because `buf lint` (STANDARD) requires both. A refusal is a gRPC status whose details hold one `LedgerError` with a typed `Reason` (for example `REASON_UNBALANCED`; this README and the design doc use the bare names as shorthand). `Reason` and `Money` are shared types from `proto/drizzle/common/v1/common.proto` (package `drizzle.common.v1`, ADR 0028), so other services use them without importing the ledger's package.
- **Calls:** Nothing.
- **Events:** Consumes nothing (`treasury` posts deposits and sweeps by `PostTransaction`, ADR 0019). Publishes `hold.placed`, `hold.changed`, `hold.released`, `transaction.posted`, `account.overdrawn` through the outbox (see Events below).

## Data

`accounts`, `balances`, `transactions`, `entries` (append-only), `holds`, `hold_events`, `outbox`. There is no `inbox`: the ledger consumes no events. A daily in-process prune (`platform/prune`, ADR 0114) deletes outbox rows older than `DRIZZLE_LEDGER_PRUNE_OUTBOX_AFTER` (a Go duration, default 168h: Kafka keeps a topic that long, so a row outlives its publication), 1,000 per statement; `ledger_app` may delete from no other table, and entries are never pruned (INV-3). Design and reasoning: `docs/ledger-design.md`.

## Run it

The service connects as the `ledger_app` role, never as the table owner. Compose creates the role on the first start of a data volume (`deploy/compose/postgres/init/02-ledger-role.sh`); the migration refuses to run without it, and `make migrate` runs as the owner.

```sh
make up && make migrate                  # Postgres with the ledger database, role and schema
go run ./services/ledger/cmd/ledger      # gRPC on :9101
```

The server has no reflection, so with [grpcurl](https://github.com/fullstorydev/grpcurl) installed, pass the proto file:

```sh
grpcurl -plaintext -import-path proto -proto drizzle/ledger/v1/ledger.proto \
  -d '{"idempotency_key": "cap-1", "type": "capital", "business_date": "2026-12-04", "entries": [{"account_code": "treasury_usdc", "direction": "DIRECTION_DEBIT", "amount_minor": 100}, {"account_code": "equity_capital", "direction": "DIRECTION_CREDIT", "amount_minor": 100}]}' \
  localhost:9101 drizzle.ledger.v1.LedgerService/PostTransaction
```

A data volume created before this role existed needs it once: `docker compose -f deploy/compose/compose.postgres.yml exec postgres psql -U drizzle -d postgres -c "create role ledger_app login password 'ledger_app'"`, or `make down && make up`.

| Variable | Default | Meaning |
| --- | --- | --- |
| `DRIZZLE_LEDGER_ADDR` | `:9101` | gRPC listen address |
| `DRIZZLE_LEDGER_PG_USER`, `_PASSWORD`, `_DATABASE` | `ledger_app`, `ledger_app`, `ledger` | Database login. Never falls back to `DRIZZLE_PG_USER`, which is the table owner |
| `DRIZZLE_LEDGER_INVARIANT_INTERVAL` | `1m` | How often the invariant job checks the ledger (a Go duration such as `30s`) |
| `DRIZZLE_LEDGER_METRICS_ADDR` | `:9102` | Where the invariant job's Prometheus metrics are served, at `/metrics` |
| `DRIZZLE_LEDGER_PRUNE_OUTBOX_AFTER` | `168h` | How long outbox rows are kept before the daily prune deletes them |
| `DRIZZLE_PG_HOST`, `_PORT` | `localhost`, `5432` | Shared with every service |

The health service reports `drizzle.ledger.v1.LedgerService` as `SERVING` only while Postgres answers.

## Proof recipes

Connect as the service role (use the password from `env.example`):

```sh
docker compose -f deploy/compose/compose.postgres.yml exec -e PGPASSWORD=ledger_app postgres psql -h 127.0.0.1 -U ledger_app -d ledger
```

1. **Unbalanced is refused** (INV-1). Debit 100, credit 99, then commit:

   ```sql
   begin;
   with t as (
     insert into transactions (idempotency_key, type, business_date, reference)
     values ('demo-unbalanced', 'capital', current_date, '{}') returning id)
   insert into entries (transaction_id, account_id, direction, amount_minor)
   select t.id, a.id, v.dir, v.amt from t,
     (values ('treasury_usdc', 'D', 100), ('equity_capital', 'C', 99)) as v(code, dir, amt)
     join accounts a on a.code = v.code;
   commit;   -- ERROR:  transaction ... is unbalanced
   ```

2. **History can't be edited** (INV-3). Both fail with `permission denied for table entries`:

   ```sql
   UPDATE entries SET amount_minor = 1;
   DELETE FROM entries;
   ```

## Idempotency

`PostTransaction` is keyed by `idempotency_key` and `CreateAccount` by `code`. A repeat returns the same result as the first call, field for field (same transaction ID, entries, `created_at`), and has no second effect.

- **The key's unique index is the lock.** `PostTransaction` inserts the `transactions` row first, with `on conflict (idempotency_key) do nothing`, before any entry or balance work. A concurrent duplicate waits on that index until the first request commits or rolls back. The conflict has no target, so a duplicate that reaches the `reverses` index first is absorbed too; when the key is still free after such a conflict, another key already reversed that transaction and the answer is `INVALID_POSTING`. If the first committed, the insert returns no row and the duplicate reads the stored transaction and entries. If the first rolled back (for example `INSUFFICIENT_FUNDS`), the duplicate's insert succeeds and it proceeds as the original, so a failed request does not burn its key. `CreateAccount` does the same on `accounts.code`.
- **A repeat with a different body gets the first result back unchanged**, with no error and no posting. A request fingerprint that would refuse it is deliberately deferred (design doc section 9); until it exists, callers must not reuse a key for a different request.
- A `reverses` that names an unknown transaction, or one a different key already corrected, is a different cause and stays `INVALID_POSTING`.

The duplicate and concurrent tests for `CreateAccount` and `PostTransaction` use the shared helper `platform/idempotencytest` (`Duplicate`: two sequential calls; `Concurrent`: 20 callers released together; both require the same result string from every call) and then count the effect themselves:

```sh
go test -tags integration -count=1 ./services/ledger/internal/service/ -run 'Duplicate|Concurrent|FailedFirst|RepeatKey|Replay'
```

## Events

Every state change writes its events to the `outbox` table through `platform/outbox` in the same database transaction as the change (`Ledger.inTx` inserts them after the change succeeds and before the commit). A rollback leaves no event; a repeated key writes none, because a replay creates nothing. Debezium turns each row into one Kafka record: topic `drizzle.<aggregate_type>.v1`, key = the row's `aggregate_id`, headers `id` (the event ID, a fresh UUIDv7) and `type`, value = the protobuf `Envelope` (`proto/drizzle/events/v1/envelope.proto`) whose `payload` is one of the messages in `proto/drizzle/events/v1/ledger.proto` (ADR 0022). `occurred_at` is database time; `traceparent` is empty for now. Delivery is at least once, so consumers dedupe on the `id` header. The ledger publishes only: it has no inbox.

| Event | Topic | Key | Written when | Payload | Consumed by |
| --- | --- | --- | --- | --- | --- |
| `hold.placed` | `drizzle.hold.v1` | customer account ID | `PlaceHold` created the hold | `hold_id`, `lifecycle_id`, `account_id`, `amount_minor`, `expires_at` | `dashboard` (planned) |
| `hold.changed` | `drizzle.hold.v1` | customer account ID | `IncrementHold` landed | `lifecycle_id`, `account_id`, `increment_minor`, `new_amount_minor` (the hold's held total), `increment_key` | `dashboard` (planned) |
| `hold.released` | `drizzle.hold.v1` | customer account ID | held money went back to available without a posting of its own: `ReleaseHold` (full, partial or increment void; reason `REVERSED`), `ExpireHolds` (`EXPIRED`), the held part a `CaptureHold` releases (`CAPTURED`) | `lifecycle_id`, `account_id`, `released_minor`, `remaining_held_minor`, `reason`, `increment_key` (only when the release voided one increment) | `policy` lowers its daily-limit counter for `REVERSED` and `EXPIRED` and commits the reservation for `CAPTURED` (ADR 0044); `dashboard` (planned) |
| `transaction.posted` | `drizzle.ledger.v1` | first customer account among the entries, else the first entry's account | a transaction was created: `PostTransaction`, or the clearing a `CaptureHold` posts (matched, late or force post) | `transaction_id`, `type`, `entries` (`account_id`, `direction`, `amount_minor`), `posted_at`; the `reference` is not copied | `dashboard` (planned) |
| `account.overdrawn` | `drizzle.ledger.v1` | customer account ID | a posting that debits a customer account (`clearing`, `ach_return`, a capture) left `posted - held` below zero | `account_id`, `transaction_id`, `posted_minor`, `held_minor`, `available_minor` | `dashboard` (planned) |

What does not write an event: a repeated key (including a repeated capture or expiry); a refused call (funds, validation, wrong state); a tombstone (a hold born reversed, zero amounts); a void of an increment that never landed, or with no hold; a release of nothing (a hold with no money held); a late or force-posted capture's hold side (it changes no hold, so only `transaction.posted` and possibly `account.overdrawn`); a credit that leaves an account negative (only a debit announces an overdraft); an `ExpireHolds` that expires nothing.

One call can write several events: a capture of an active hold writes `transaction.posted`, `hold.released` (`CAPTURED`) and, when the customer ends overdrawn, `account.overdrawn`. Replaying a hold's `hold.placed` and `hold.changed` amounts less its `hold.released` amounts gives its `held_minor`; the integration tests check this after every concurrent test.

`snapshot.mode` is `no_data` (ADR 0014): rows written before the connector exists are never published, so run `make connector` before the first event matters. To watch a topic in the Compose stack (the container is named after the repository directory; `docker ps` shows it): `docker exec -e KAFKA_HEAP_OPTS=-Xmx128m drizzle-and-pour-kafka-1 /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic drizzle.ledger.v1 --from-beginning --property print.key=true --property print.headers=true`. The value is binary protobuf; the key and the `type` and `id` headers read as text.

## Reads: trial balance, point-in-time balances, paging

All three are read-only and run in `REPEATABLE READ, READ ONLY` transactions (ADR 0023), so a multi-statement read sees one snapshot.

- **`TrialBalance(as_of?)`** returns every account's balance, the sum of debit-normal (asset, expense) and credit-normal accounts, and `balanced` (INV-2). Without `as_of` it reads the stored balances, with `held_minor` and `available_minor`. With `as_of` it rebuilds each account's posted balance from the entries of transactions created at or before that instant; `held_minor` is 0 and available equals posted, because holds keep no history. An account is listed if it existed by `as_of` or if entries up to `as_of` name it; the second case exists because `created_at` is a start time, so a posting can start before the transaction that created its account.
- **`GetBalance(as_of?)`** answers the same way for one account: with `as_of`, the posted side is rebuilt from entries and `held_minor` is 0; without it, the stored row is unchanged.
- **`as_of` is the transaction's `created_at`** (its start time on the database clock), not its commit time: the ledger stores no commit time. A transaction that started before `as_of` and committed after it is counted by a later read and was not by an earlier one, so ask for an `as_of` that is a little in the past when calls are in flight. An `as_of` later than the database clock is refused with `INVALID_ARGUMENT`; a caller whose clock runs ahead of the database's will see that for "now".
- **`ListTransactions` and `ListHolds`** page by keyset (ADR 0020): ascending by ID (`uuidv7`, so time-ordered), `limit` (default 50, maximum 200, larger values are clamped, negative is refused) and `page_token`, which is the last ID served; `next_page_token` is empty on the last page. A transaction is listed with its entries. `ListHolds` includes tombstones (status `reversed`, on `suspense`). Every row committed before paging started is served exactly once however many arrive meanwhile. A row that gets its ID before the cursor but commits after the page that would have held it is not revisited, and nothing is ever served twice. Test: `TestListTransactions_KeysetPagingStable`, `TestListHolds_KeysetPagingStable`.
- **Filters and order (ADR 0041).** Both requests take `account_id` (only transactions with an entry on that account, or holds on it) and `newest_first` (descending ID; `page_token` is then the lowest ID served, so pages continue downwards). `ListHolds` also takes `status`. All three are optional, so existing callers see no change.
- **Date range (ADR 0112).** `ListTransactions` also takes `from` and `to`, business dates as `YYYY-MM-DD`, both ends included; either may be empty (no bound on that side). A date that is not `YYYY-MM-DD`, or a `from` after `to`, is `InvalidArgument`. The range filters by `business_date`, which the caller of `PostTransaction` sets, so it does not follow ID order; paging still follows ID and the page token is still the last ID served. The account-filtered queries check the range inside the page of IDs, so a page is full whenever the account has more rows in range; an account with a long history and a range holding few rows walks that account's entries (marked `shortcut:` in `reads.sql`). Test: `TestListTransactions_DateRangeIsInclusiveByBusinessDate`.
- **One payment's hold (ADR 0128).** `ListHolds` also takes `lifecycle_id`: the payment's hold alone, or an empty list when it has none, with no next page. It is refused (`InvalidArgument`) together with `account_id`, `status` or `page_token`, which would mean nothing next to it. The dashboard's ops payment page uses it to tell a payment that has no hold (404) from one it cannot read.
- **Tests of the filters above:** `TestListTransactions_ByAccount_OnlyThatAccountsTransactions`, `TestListTransactions_NewestFirst_PagesDescendingWithoutGaps`, `TestListHolds_ByAccountAndStatus`, `TestListHolds_ByLifecycle_OneHoldOrNoneAndRefusesOtherFilters`.

Tests: `TestTrialBalance_AsOfIgnoresLaterPostings`, `TestTrialBalance_FutureAsOfIsRefused`, `TestGetBalance_AsOfRebuildsPostedFromEntries`.

- **`SummarizeCustomer(account_code)`** (ADR 0124) takes a main account code, `customer:<id>`, and returns that account's stored balance plus the sums of `posted_minor` and `held_minor` over it and every sub-account (`customer:<id>:agent:<sub-account>`, closed ones included), and how many sub-accounts that is. One statement, so one snapshot; a sum beyond `int64` fails rather than wraps, and accounts in more than one currency are refused. Sub-accounts are found as a byte range of codes on the `code collate "C"` index (migration 00005), never by `LIKE`, so `_` or `%` in a code cannot pull in another customer. A sub-account code or a system code is `InvalidArgument`; an unknown main code is `NotFound`. Tests: `TestSummarizeCustomer_MainAndThreeSubaccountsWithHolds`, `TestSummarizeCustomer_NoSubaccounts`, `TestSummarizeCustomer_OnlyThatCustomersAccounts`, `TestSummarizeCustomer_RefusesUnknownAndNonMainCodes`, `TestProperty_SummaryEqualsSumOfBalances`.

## Invariant checking

`internal/replay.Check` rebuilds what the ledger keeps in summary form and reports every disagreement, in one `REPEATABLE READ, READ ONLY` transaction:

| Check | What it compares | Invariant |
| --- | --- | --- |
| `unbalanced_transaction` | per committed transaction: at least two entries and debits equal credits | INV-1 |
| `trial_balance` | stored debit-normal total against credit-normal total | INV-2 |
| `posted_minor`, `missing_balance` | `balances.posted_minor` against the sum of the account's entries signed by its normal side; an account with no balance row | INV-2 |
| `account_held_minor` | `balances.held_minor` against the sum of the account's active holds | INV-4 |
| `hold_held_minor` | a hold that left `active` holds nothing; an active hold's `held_minor` against its `hold_events` (place and increments less releases; exact with no capture, a ceiling with partial captures, which do not record how much they released) | INV-6 |
| `hold_captured_minor` | `holds.captured_minor` against the sum of the hold's capture events | INV-6 |

The ledger process runs `internal/invariantjob` in a goroutine: one check at start and then every `DRIZZLE_LEDGER_INVARIANT_INTERVAL`. A broken invariant is logged (`ledger invariant broken`, with the check, subject, stored and rebuilt values; at most 20 per tick) and counted, never a panic, and the ledger keeps serving. `/metrics` on `DRIZZLE_LEDGER_METRICS_ADDR` exports, in the Prometheus text format written by hand (no client library, ADR 0023):

| Series | Meaning |
| --- | --- |
| `ledger_invariant_ok` | gauge, 1 when the last check found everything intact, 0 when it found a broken invariant; absent until the first check has run |
| `ledger_invariant_failures_total` | counter of checks that found a broken invariant |
| `ledger_invariant_check_errors_total` | counter of checks that could not read the database (the gauge keeps its last value) |
| `drizzle_ledger_holds_active` | gauge, holds in the `active` state (served by the partial index on active holds) |
| `drizzle_ledger_overdrawn_accounts` | gauge, `customer:` accounts (main and agent sub-accounts) whose `posted` is below `held`; system accounts are never counted |

The two `drizzle_ledger_*` gauges are counted once per tick, never per request. A count that cannot be read drops both series until the next tick reads: unlike `ledger_invariant_ok`, they never keep a stale value, and never show 0 for a failure. The overdrawn count scans `balances` once per tick, which is cheap at this size; upgrade: a partial index on `posted_minor < held_minor`.

Alert on `ledger_invariant_ok == 0` and on `absent(ledger_invariant_ok)`. Prometheus scrapes it as the `ledger` job at `host.docker.internal:9102` (the ledger runs on the host in the end-to-end and load runs, so the target is down otherwise); whether a container reaches a loopback-bound listener that way on Docker Desktop for Windows is unverified (ADR 0049), and on Linux it would not. The ledger also exports OTLP traces when `OTEL_EXPORTER_OTLP_ENDPOINT` is set. Shortcut: a check scans every entry and hold event, so it costs time linear in the ledger; upgrade: check from a checkpointed balance.

Tests: `TestInvariantJob_DetectsCorruptedBalance` (corrupts a balance as the table owner, sees `ledger_invariant_ok` 0, restores it and sees 1), `TestCheck_ReportsEachKindOfCorruption`, `TestCheck_ReportsAnUnbalancedTransaction`, `TestSampler_ReportsActiveHolds` and `TestSampler_CountsOverdrawnCustomerAccountsOnly` (the two gauges after real postings and holds).

### Property tests

`TestProperty_*` in `internal/service` use `pgregory.net/rapid`: each draws up to six waves of up to eight calls (valid, refused and invalid), runs a wave's calls concurrently and the waves one after another, against one database shared by the property's sequences (each under its own account and key prefix). 100 sequences per property on every push; the nightly contract is `make properties-nightly` (`RAPID_SEQUENCES=1000`, about 8 minutes, needs Docker, not run in CI by default), and rapid's own `-rapid.checks`, `-rapid.seed` and `-rapid.v` flags work as usual. A tally fails a property whose generator stops reaching a call kind.

| Property | Asserts | INV |
| --- | --- | --- |
| `TestProperty_BooksBalance` | `TrialBalance` balanced, `replay.Check` clean, and no call ends `Internal` or `Aborted` (a deadlock) | 1, 2 |
| `TestProperty_NoOverspend` | a customer that no `clearing`, `ach_return` or capture touches is never read with negative available funds, during the run (an observer polls) or after | 4 |
| `TestProperty_IdempotentReplay` | the calls that succeeded, sent again concurrently with the same keys, succeed again with the same result and change no table, balance `version` or hold `updated_at`; a second `ExpireHolds` with the same `as_of` expires nothing | 5 |
| `TestProperty_HoldStateMachine` | an observer paging `ListHolds` never sees a hold leave a final state or a final hold holding funds; captured amounts equal the capture events; `held` matches the active holds | 6 |
| `TestProperty_AgentPostingsNeverMoveMoneyBetweenCustomers` | with `agent_allocate` and `agent_return` mixed with cross-customer attempts, every customer's main account plus agent sub-accounts keeps its total, every cross-customer call is refused, nobody goes below zero, the books balance and `replay.Check` is clean | 1, 2, 4 |
| `TestProperty_VoidsReleaseOnlyTheIncrementsTheyName` | increments landed and voided under several release keys, concurrently and in waves: the hold and the account keep the base plus the increments not voided, the `reverse` events add up to the increments voided, `replay.Check` is clean | 4, 6 |
| `TestProperty_ReplayMatchesStored` | `replay.Check` clean, and `TrialBalance(as_of = the newest transaction)` equals the stored balances | 2 |

## Failure modes

- Outbox insert fails (or the commit does): the whole call, change and events, rolls back and returns `Internal`; nothing was published and the key is not burned, so the caller retries.
- Unbalanced transaction: refused with `UNBALANCED` before any write; if it ever got that far, rejected at commit by a deferred trigger (INV-1).
- Update or delete of an entry: impossible, the role has no such grant (INV-3).
- A posting that does not fit its type, or an unknown type: `INVALID_POSTING`. `CreateAccount` with anything but `customer:<id>` or `customer:<id>:agent:<agent>` (each part non-empty, with no `:` or whitespace) also returns `INVALID_POSTING`, the closest Reason, so a typo cannot create a system account and no customer id can pose as another customer's agent. An `agent_allocate` or `agent_return` that names two customers' accounts, or the wrong side (main to main, sub-account to sub-account), is `INVALID_POSTING` too.
- Unknown account code: `ACCOUNT_NOT_FOUND`.
- Customer overdraft: only `clearing` and `ach_return` can debit a customer without a funds check. An `adjustment`, `agent_allocate` or `agent_return` may debit a customer-side account only within `posted - held`, in the same `UPDATE` that applies it; otherwise `INSUFFICIENT_FUNDS` and nothing is written.
- Deadlocks: balance rows are updated in ascending account-ID order, one shared function for every posting. If Postgres still detects a deadlock (`40P01`) or a serialization failure (`40001`), the call returns gRPC `ABORTED` with no Reason: the transaction rolled back, nothing was written and the key is not burned, so the caller retries with the same key. `TestDeadlock_MapsToAborted` forces one from outside the service, by holding the higher-ID balance row, so the service blocks on it, and then asking for the lower one; `TestFailed_DeadlockAndSerializationFailureAreAborted` covers the mapping alone. A per-hold deadlock inside `ExpireHolds` is the one exception (see ExpireHolds).
- More than 100 entries in one transaction, or a balance that would leave the int64 range: `INVALID_POSTING`.
- Known gap (design doc section 9, ADR 0017): a balanced pair of entries added later to an already committed transaction passes the trigger, because the `entry_count` seal is deferred on purpose. An unbalancing late entry is refused.
- Known gap: `-0.0` in `reference` replays as `0.0`: `jsonb` numbers have no negative zero. The values are equal, the bytes differ.
- Repeated call (INV-5): see Idempotency above. A repeat of a valid request returns the stored result; a repeat whose body fails validation gets that validation error, because the request is checked before the key is looked up.
- Overspend by authorization (INV-4): `PlaceHold` and `IncrementHold` refuse with `INSUFFICIENT_FUNDS` and write nothing; see Holds below.
- Hold in the wrong state (INV-6): `HOLD_NOT_ACTIVE`; reversed lifecycle or increment: `LIFECYCLE_REVERSED`; no hold: `HOLD_NOT_FOUND`. A capture never fails on hold state: it posts and says `late` (see Capture and expiry below).
- A reply lost after the hold committed (a crash, a dropped connection): the retry under the same key returns the stored hold and places no second one. The chaos test forces it: with `DRIZZLE_LEDGER_CRASH_POINT=after_commit_before_reply` and `DRIZZLE_LEDGER_CRASH_MARKER=<file>`, the first `PlaceHold` that commits writes its lifecycle ID to the marker and exits with code 3 before it replies; a restart with the marker in place runs on (`platform/crashpoint`). Empty is off, an unknown point or a missing marker stops start-up. `card-auth` answers that tap 91 and its void loop releases the hold once the ledger is back (`test/chaos/ledger_kill_test.go`, `make test-chaos`).
- Deadlocks between holds: every hold operation locks the hold row first and the balance row last, and touches one hold per call. Place, increment, release and expiry wait only on a unique index or a hold row, and nothing that waits holds a balance row. `CaptureHold` is the exception: it holds the customer's and the system accounts' balance rows (locked in ascending ID, the order every posting uses) while it inserts into the `transactions` and `hold_events` key indexes, so a key shared with another call that touches the same customer can deadlock (below).

## Holds

A hold reserves part of a customer account's balance for one card transaction (`lifecycle_id`, unique). It never posts an entry: it changes `balances.held_minor` only, and `available = posted - held`, which `GetBalance` reports unclamped (a clearing can take it below zero). Only `customer:*` accounts can be held. Every call that changes a hold commits with one `hold_events` row whose unique `idempotency_key` is the call's key (INV-5), except the voids described below (a void that finds no increment also writes a `tombstone` row under the increment's key, on a `pending` row when there is no hold yet); `expires_at` comes from the caller, `created_at` and `updated_at` are database time.

A hold is `active` or has ended in one of three final states: `reversed` (a full release, or a tombstone left by a release that arrived first), `captured` (a final capture) or `expired` (`ExpireHolds`). A hold starts active, or reversed when it is a tombstone; only an active hold changes, and every transition says `where status = 'active'` under the hold's row lock (INV-6), except the two that end a `pending` row (below). Active goes to a final state exactly once; a final hold never changes again, whatever calls follow.

A `pending` row is not a hold yet: an increment void that arrived before any hold leaves one (zero amounts, the borrowed `suspense` account) to carry the increment's `tombstone`. The late `PlaceHold` takes it over (`where status = 'pending'`: real account, amount, expiry, status `active`), keeping the tombstone, so the late increment fails; a base release turns it into an ordinary `reversed` tombstone. Every other call treats it as no hold: `IncrementHold` answers `HOLD_NOT_FOUND`, `CaptureHold` force-posts, `ReleaseHold` names no hold in its reply, and `ListHolds` leaves it out.

A partial release and a void of one increment lower `authorized_minor` and `held_minor` together. A full release leaves `authorized_minor` as it was and sets `held_minor` to 0.

| Call | Key | Effect |
| --- | --- | --- |
| `PlaceHold` | `hold:<lifecycle_id>` | Inserts the hold (or takes over a `pending` row), then reserves in one conditional `UPDATE balances ... where posted_minor - held_minor >= amount`. Zero rows means `INSUFFICIENT_FUNDS` and the whole call rolls back, hold row included (INV-4). |
| `IncrementHold` | `inc:<lifecycle_id>:<DE11>` | Same conditional update, then `authorized` and `held` rise by the amount. A `tombstone` event under the key means `LIFECYCLE_REVERSED`; on a hold that is not active (including a whole-lifecycle tombstone) the answer is `HOLD_NOT_ACTIVE`. |
| `ReleaseHold`, no `increment_key` | any | Amount 0 or at least the remaining held: full release, status `reversed`. Otherwise partial: `authorized` and `held` fall, the hold stays active. An over-large amount is clamped. |
| `ReleaseHold`, `increment_key` set | any | Releases only that increment's stored amount (the request's `amount_minor` is ignored), clamped to what remains held; the hold stays active. An increment is voided once per hold (ADR 0037): the first void's `reverse` row carries `voids_key` = the increment key, and a later void of it under another release key releases nothing, changes nothing and returns the hold as it is, also when the hold has ended. If the increment never landed, nothing is released, a `tombstone` event under the increment's key makes a late `IncrementHold` fail, and this holds even when the hold has ended. The void's own key is always recorded as a `reverse` event (amount 0 when nothing is released), so reusing it for a plain release replays the void. |
| `ReleaseHold`, no hold | any | No `increment_key`: a tombstone `holds` row (status `reversed`, zero amounts) makes a later `PlaceHold` fail with `LIFECYCLE_REVERSED`. With an `increment_key`: a `pending` row (zero amounts) with the void's `reverse` row (`voids_key` set) and the increment's `tombstone`; the call succeeds with no `hold` in the response, and a repeat answers the same. A base authorization still on its way is not blocked (ADR 0018): it takes the row over, and the late increment then fails `LIFECYCLE_REVERSED`. The `holds.lifecycle_id` unique index orders this void against a racing `PlaceHold` or base release, as it does the base tombstone. |

How the calls stay correct:

- **The funds check and the reservation are one statement**, so two taps cannot both pass; `TestPlaceHold_ConcurrentCannotOverspend` fires 200 calls at ten accounts that each have exactly one hold's worth of money, and `TestPlaceHold_ConcurrentSameAccount_NeverOverdraws` races twenty uneven holds on one account.
- **That statement is the last before the commit.** Taps on one card queue on its balance row, so `PlaceHold` writes the hold row, its key and its `hold.placed` outbox row first and takes the balance row only for the commit (`TestPlaceHold_FundsCheckIsTheLastStatementBeforeCommit`). A refusal rolls all of them back.
- **Lock order: the hold row first, then the balance row.** `IncrementHold` and `ReleaseHold` lock the hold (`for no key update`) before they claim their key; `PlaceHold` inserts its own new hold row first. Duplicates therefore queue on the hold or on the key's unique index, then read the stored result. A failing first request rolls back and frees its key.
- **A repeat returns the hold as it is now**, not as the first call left it; the repeat of a `PlaceHold` after a full release returns the reversed hold, not an error. A `PlaceHold` for a reversed lifecycle under a different key fails `LIFECYCLE_REVERSED`; for a live hold under a different key, `ALREADY_EXISTS` with `INVALID_POSTING` (there is no closer Reason). A key already stored for another hold or another operation gets the same refusal. As with `PostTransaction`, a repeat with a different body gets the first result.
- **Void of an increment that was applied, on a hold that has since ended,** is `HOLD_NOT_ACTIVE`, like any other release. A void of an increment that never landed succeeds on any hold, active or not.
- **Text limits:** `idempotency_key`, `lifecycle_id`, `increment_key` and account codes are at most 256 bytes and may not contain a NUL byte; otherwise `INVALID_ARGUMENT` with `INVALID_POSTING`. This applies to `PostTransaction`, `CreateAccount` and `GetBalance` too.

## Capture and expiry

`CaptureHold` and `ExpireHolds` are the other two ways a hold ends (INV-6). Both run in one `READ COMMITTED` database transaction per call (`ExpireHolds`: per hold), take the hold row first and the balance rows second, and write the hold's `hold_events` row with the transaction.

### CaptureHold

The caller sends the clearing record's ID as the key (`clr:<file_id>:<seq>`), the lifecycle, the **customer account**, the amount, the interchange (0 to the amount) and `final`. The ledger builds and posts the purchase `clearing` transaction itself, under the request key: debit the customer `amount`; credit `network_payable` `amount - interchange`; credit `interchange_revenue` `interchange` (an entry that would be 0 is left out). The customer debit is not funds-checked: a clearing records money already owed, so a tip above the hold, or a clearing after the hold was released, is posted.

| Hold for the lifecycle | `final` | Posted | Hold afterwards | Released from the hold and `held_minor` | `match_kind` |
| --- | --- | --- | --- | --- | --- |
| active | yes | yes | `captured`, `captured_minor += amount` | all that is still held | `matched` |
| active | no | yes | stays active, `captured_minor += amount` | `min(amount, held)`, never below zero | `matched` |
| `expired` or `reversed` (a tombstone too) | any | yes | unchanged | nothing | `late` |
| `captured` | any | yes | unchanged (an over-capture is posted, not recorded on the hold) | nothing | `late` |
| none | any | yes, to the request's account | no row is created | nothing | `force_post` |

- **The money goes to the request's `account_id`**, never to `hold.account_id`: a tombstone's account is the borrowed `suspense` account. When a real hold exists, the request's account must be the hold's, else `INVALID_ARGUMENT` with `INVALID_POSTING` (the closest Reason) and nothing is written. The account must be a customer account, else `INVALID_POSTING`.
- **Overdrawn.** `overdrawn` in the response is true when the customer's `posted - held` is below zero after this capture (a true answer also publishes `account.overdrawn`, see Events). It counts holds still active on the account, so it can be true while `posted` is positive.
- **A `capture` event** (key = the request key, amount = the amount posted) is written whenever the hold was active, because then the hold changes. Late and force-posted clearings change no hold and write no event. This is the `hold_events` row, not an outbox event; the outbox events of a capture are listed under Events.
- **Exactly once.** The clearing transaction and the hold change commit together, and the transaction's unique `idempotency_key` is the arbiter. A repeat returns the stored transaction, the stored `match_kind` and `overdrawn`, and the hold as it is now (a hold that was captured can only look the same; an active one may have been expired since).
- **Reserved reference keys.** The ledger stores what it decided in the clearing's `reference`: `lifecycle_id`, `ledger_match_kind` (`matched`, `late`, `force_post`) and `ledger_overdrawn` (bool). A replay reads them back instead of recomputing, which would turn a repeat of a final capture into `late`. `PostTransaction` refuses any reference key starting with `ledger_`, so a stored value is always the ledger's own. A repeated key whose stored row is not this lifecycle's capture (another type, no `ledger_match_kind`, another lifecycle) is refused with `ALREADY_EXISTS` and `INVALID_POSTING`, as is a key already used by another hold event.
- **Claim order.** `PostTransaction` claims its key before touching a balance. A capture cannot: `overdrawn` depends on the customer's balance, `transactions` rows are insert-only, and the customer row sorts after `network_payable` and `interchange_revenue`. So a capture locks the hold, then the balance rows it will touch in ascending ID (`select ... for no key update`), reads the customer's balance, and only then inserts the transaction. Two captures of one key meet on the hold row, or on the first balance row, so neither holds a lock the other's key insert waits behind. A failing first request has claimed nothing, so its key stays free.
- **Overflow.** `captured_minor` or a balance leaving the int64 range is `INVALID_POSTING`, and nothing is written.

Retryable case: two requests can deadlock here when a `CaptureHold` shares a key string with another call that touches the same customer: a `PostTransaction` posting the same accounts, or a place, increment or release on another hold of that customer (the capture waits on the key while holding the customer's balance row, the other call waits on that balance row); Postgres aborts one, which returns `ABORTED` (the deadlock itself is reasoned, not tested; `TestHolds_ConcurrentMixedOpsWithCaptureAndExpireNoDeadlock` does test that a capture and a refund on one customer cannot deadlock, which fails if the capture locks balances in descending ID order). Callers use the `clr:` namespace for both purchases and refunds but each record is only ever one of them. A deadlock on one hold inside `ExpireHolds` is still folded into that call's aggregate `Internal` error, the one exception to the `ABORTED` mapping.

### ExpireHolds

`as_of` is required (`INVALID_POSTING` when missing or the zero timestamp). It is the caller's clock reading: the ledger never reads the wall clock for expiry. Candidates are active holds with `expires_at <= as_of`, read 500 at a time by ID (the partial index on `expires_at`); the call loops page after page until none are left. Each hold is expired in its own transaction: lock the hold with the check `status = 'active' and expires_at <= as_of` in the same statement, claim `hold_events` key `expire:<as_of UTC date>:<hold id>` with an `expire` event, set `expired`, release the held amount from the hold and from `balances`. A hold that was captured, released or expired meanwhile is skipped. The response lists the holds this call expired, so a repeat with the same `as_of` returns none; the list is not capped. A hold that fails is skipped, the rest are still expired, and after the last page the call returns `Internal` naming the first failure and how many holds failed; the caller retries. Shortcut: a very large backlog makes a large response, and gRPC's default 4 MB limit fails the call on the client somewhere past about 25,000 expired holds, after they are committed (a repeat returns an empty list), so the day close must not depend on the returned list; upgrade: return a count.

### Racing a capture against an expiry

Both lock the hold row first; the second one waits and then sees the first one's result. If the capture wins, the hold is `captured` and the expiry skips it. If the expiry wins, the hold is `expired` and the capture posts as `late` and leaves the hold alone. Either way the clearing posts once and `held_minor` equals the sum of the active holds (`TestCaptureHold_RacingExpire`).

Shortcuts (holds):

- `ReleaseHoldRequest` carries no account, but `holds.account_id` is `NOT NULL`, so a tombstone or `pending` row borrows the seeded `suspense` account. Neither is active, so it counts in no balance. Its `expires_at` is database time and means nothing until a `PlaceHold` takes a `pending` row over.

The tests: `go test -tags integration -count=1 ./services/ledger/internal/service/ -run 'Hold|Increment|Release|GetBalance|Capture|Expire'`. `ledgertest.DB.AssertHeldMatchesActiveHolds` checks, for every account, that `held_minor` equals the sum of its active holds; the hold properties reuse it.

## Agent sub-accounts

An agent's budget is a ledger account, so the ledger caps it. A customer's main account is `customer:<account>`; each of its agents has a sub-account `customer:<account>:agent:<agent>`, created with `CreateAccount` like any customer account (a liability, credit-normal). To holds, clearing and the backing check a sub-account is just a customer account.

| Type | Debit | Credit |
| --- | --- | --- |
| `agent_allocate` | the customer's main account | one of that customer's agent sub-accounts |
| `agent_return` | one of that customer's agent sub-accounts | the customer's main account |

Both are funds-checked like an `adjustment` (the debited account's `posted - held` must cover the amount, in the same `UPDATE`) and refused with `INVALID_POSTING` when the entries name accounts of more than one customer; the owner is the part of the code before `:agent:`. The debit lowers one liability and the credit raises another, so INV-1 and INV-2 hold and INV-4 holds because of the funds check. Tests: `TestPosting_AgentAllocate_FundsChecked`, `TestPosting_AgentPostings_RefuseCrossCustomer`, `TestAgentAllocateReturn_Duplicate` and `_Concurrent`, and the property in the table above.

`accounts-api` shows these types as `subaccount_allocate` and `subaccount_return` (ADR 0077); the stored names stay.

## Built so far (M1 steps 1.1 to 1.5, M2 task 2.1b)

- Schema, the commit-time balance trigger, the `ledger_app` grants and the seeded chart of accounts (`db/migrations/00001_ledger.sql`).
- `CreateAccount`, `PostTransaction` (all fourteen types, rule table in `internal/posting`) and `GetBalance`, idempotent: a repeat returns the stored result.
- `PlaceHold`, `IncrementHold`, `ReleaseHold` with tombstones and increment voids; `GetBalance` reports `held` and `available`.
- `CaptureHold` (the match table, force posts, late clearings) and `ExpireHolds(as_of)`.
- One void per increment: migration `db/migrations/00002_one_void_per_increment.sql` adds `hold_events.voids_key` and a unique index on `(hold_id, voids_key)`, so voiding an increment twice under two release keys releases its money once (ADR 0037).
- A void that overtakes both the base hold and its increment: migration `db/migrations/00004_pending_hold.sql` adds the `pending` hold status, so the late increment holds nothing and the late base hold still lands (`TestReleaseHold_IncrementVoidBeforeHold_LateIncrementHoldsNothing`, `_RepeatIsIdempotent`, `TestReleaseHold_IncrementVoidRacesIncrement_OneOutcome`).
- Five events through the outbox, written in the same transaction as the change.
- `TrialBalance`, `GetBalance(as_of)` and keyset-paged `ListTransactions` and `ListHolds`.
- `replay.Check`, the minute invariant job with `ledger_invariant_ok`, and the seven property tests.

## Layout

- `cmd/ledger/`: the binary's entry point.
- `internal/posting/`: the rule table and entry validation, pure Go.
- `internal/replay/`: rebuilds balances and holds from entries and events and reports mismatches (INV-1, INV-2, INV-4, INV-6).
- `internal/invariantjob/`: runs `replay.Check` on a timer and serves `ledger_invariant_ok` at `/metrics`.
- `internal/service/`: the gRPC service; `internal/db/` is generated by sqlc (`make gen`) from `db/queries/`.
- `internal/ledgertest/`: test harness (one Postgres container per test binary, a migrated database per test, pools as owner and as `ledger_app`).
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

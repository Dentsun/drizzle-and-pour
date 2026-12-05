# M1 Ledger: proposed task breakdown

State: **proposed, not approved**. Not in `docs/plan.md` (that file holds the unfinished M0 run). When M0 steps 0.1 to 0.3 have merged, copy these into `docs/plan.md` and run the task loop. Design: `docs/ledger-design.md`; decisions: ADRs 0017 to 0019.

Each task ends with a hands-on check and a one-line explanation for an interview. One task is one pull request.

## Blocked by M0

| M1 step | Needs | Because |
| --- | --- | --- |
| 1.1 | 0.1, 0.2, 0.3 | `platform/money` and `platform/clock`, `platform/pg` and goose, `platform/grpcx` and the proto toolchain |
| 1.4 | 0.5 | `platform/outbox` and the Debezium path |
| 1.5 | nothing new | `rapid` is already approved; it enters `go.mod` here |

The Postgres image decision (step 0.2) must pin **version 18 or later** for `uuidv7()`.

## Tasks

- [ ] **1.1 Schema, accounts, `PostTransaction`** (INV-1, INV-3)
  - Create: migration (tables, the balance trigger, grants, seeded chart); `ledger_app` role in the Compose init script (password from `env.example`); `proto/drizzle/ledger/v1/ledger.proto` (whole service; unbuilt RPCs return `Unimplemented`); sqlc queries; `internal/posting` (rule table, pure Go); `CreateAccount`, `PostTransaction`, `GetBalance`; `cmd/ledger/main.go` with health checks; integration harness connecting as `ledger_app`.
  - Tests: posting-rule table tests (including "only `clearing` and `ach_return` debit a customer"); `TestDB_UnbalancedInsertRejectedAtCommit`; `TestDB_ZeroEntryTransactionRejected`; `TestAppendOnly_UpdateDeleteRefused` as `ledger_app`; `TestCreateAccount_OnlyCustomerPrefix`; `TestMigrations_UpDownUp` (apply from an empty database, assert the seeded chart, roll back, apply again); `TestAdjustment_RequiresReasonAndAuthorizer`; `TestAdjustment_CustomerDebitWithinAvailableOnly`.
  - Check: `grpcurl` a balanced transaction (posts) and an unbalanced one (`UNBALANCED`); proof recipes 1 and 2.
  - Explain: "the database, not my code, refuses an unbalanced transaction or an edit to history".
- [ ] **1.2 Idempotency** (INV-5)
  - Create: a repeat key returns the stored result; a shared `idempotencytest` helper every later RPC reuses.
  - Tests: a duplicate-request and a concurrent-request test (many goroutines, one barrier, one effect) for `CreateAccount` and `PostTransaction`.
  - Check: send the same request twice and read one transaction ID twice.
  - Explain: "the key's unique index is the lock".
- [ ] **1.3 Holds** (INV-4, INV-6)
  - Create: `PlaceHold`, `IncrementHold`, `ReleaseHold` (with the increment key and amount), `CaptureHold`, `ExpireHolds(as_of)`, tombstones; `GetBalance` gains available. May be split into two pull requests (place, increment, release; then capture, expire) if one is too large to review.
  - Tests: `TestPlaceHold_InsufficientFunds`; `TestPlaceHold_ConcurrentCannotOverspend`; `TestReleaseHold_BeforePlaceLeavesTombstone`; `TestIncrementVoid_ReleasesOnlyThatIncrement` (regression test for the whole-hold-release flaw); `TestIncrementVoid_BlocksLateIncrement`; `TestHold_FinalStateIsFinal`; `TestCaptureHold_PostsExactlyOnce`; `TestCaptureHold_TipExceedsHold`; `TestCaptureHold_LateClearingAfterExpiry`; `TestCaptureHold_ForcePostWhenNoHold`; `TestExpireHolds_UsesAsOfNotNow`; a duplicate and a concurrent test for every RPC (including a capture racing an expiry on one hold: one final state).
  - Check: hold more than the balance (refused, no row); capture a hold and read `captured`; move the fake clock forward and expire another.
  - Explain: "the funds check and the reservation are one statement; a hold can't end twice".
- [ ] **1.4 Events through the outbox**
  - Create: protobuf payloads for `hold.placed`, `hold.changed`, `hold.released`, `transaction.posted`, `account.overdrawn`, each written to the outbox in the same transaction as the change.
  - Tests: `TestOutbox_WrittenInSameTransaction`; `TestOutbox_RollbackLeavesNoEvent`; an integration test that a posting's event reaches Kafka.
  - Check: post a transaction and watch the event arrive.
  - Explain: "a change and its event commit together".
- [ ] **1.5 Property tests, `TrialBalance`, live check** (INV-1 to INV-6)
  - Create: `rapid` into `go.mod` with its `docs/deps.md` row; `TrialBalance` (with `as_of`) and keyset-paged `ListTransactions` and `ListHolds`; the minute job (INV-1, INV-2, replay) exporting `ledger_invariant_ok`.
  - Tests: the five properties (books balance, no overspend, idempotent, hold state machine, replay) at 100 sequences per push and 1,000 nightly; `TestInvariantJob_DetectsCorruptedBalance`; `TestTrialBalance_AsOfIgnoresLaterPostings`; `TestListTransactions_KeysetPagingStable` (no row skipped or repeated while new rows arrive).
  - Check: run the properties at 1,000; corrupt a balance by hand and watch the check go red.
  - Explain: "random sequences and concurrent callers all agree with a rebuild from entries".

## Definition of done for M1

All five properties pass; every mutating RPC has a duplicate and a concurrent test; each of INV-1 to INV-6 has a named test and a property; `services/ledger/README.md` is current (no inbox, no consumed events); the ledger schema diagram is current; Postgres is version 18 or later.

## Risks to watch

- If the pinned Postgres image is older than 18, fall back to a Go UUID library (needs an ADR amendment).
- The balance trigger runs a small query per entry row; check it in the load test.

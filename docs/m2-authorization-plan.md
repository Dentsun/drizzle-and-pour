# M2 Authorization (Drizzle): implementation plan

> **For agentic workers:** the project's task loop in `CLAUDE.md` runs this plan: an implementer (sonnet) per task using test-driven development, then `make lint`, `make test` and `make test-int`, then a spec review and a quality review (opus), at most three review-fix cycles. One task is one pull request.

State: **approved 2026-12-04**; 2.0 and 2.1 merged. Amended 2026-12-04 (pickforme, confirmed): task 2.1b adds the one-void-per-increment guard (ADR 0037), task 2.2a lands the acquirer contract first (ADR 0035), 2.5 gains `usage_date`. Decisions: ADRs 0021 to 0037 (the M2 ones are 0027 to 0037). Overview: `DECISIONS_AND_ARCHITECTURE.md`.

**Goal:** a simulated tap reaches `card-auth` as ISO 8583, is checked by `policy`, holds funds in the ledger and is answered within the latency target; one trace spans the services; the agent hooks for Allowance and shop3 exist.

**Architecture:** `accounts-api` creates customers, accounts, cards and agents and publishes events; `policy` consumes them into a read model and answers `Authorize`; `card-auth` runs the ISO 8583 path (policy, then the ledger hold); `network-sim` drives it and plays the outside merchant. Each service owns its database ([ADR 0001](adr/0001-service-centric-monorepo-layout.md), [ADR 0013](adr/0013-postgres-image.md)).

**Tech stack:** Go, gRPC and Buf, Postgres (pgx, sqlc, goose), Kafka through the outbox, `moov-io/iso8583` and `iso8583-connection`, Chi and `oapi-codegen` for REST, `golang-jwt/jwt/v5` and argon2id ([ADR 0034](adr/0034-public-api-auth-libraries.md)), OpenTelemetry.

## Global constraints

- Each service imports only `platform/`, `gen/` and its own `internal/` (`make lint` checks it). Sims and apps use public interfaces only.
- Money is `int64` cents with a currency code; no floats.
- Every mutating RPC or endpoint takes an idempotency key and ships a duplicate-request and a concurrent-request test (`platform/idempotencytest`).
- A bug gets a failing test first. Never weaken, skip or delete an invariant test (INV-1 to INV-9).
- A dependency enters `go.mod` in the PR that first imports it, with a `docs/deps.md` row (reported to the owner, not edited by agents). `golang-jwt/jwt/v5` and `golang.org/x/crypto` are approved (Denton delegated dependency choices, 2026-12-04); Chi, `oapi-codegen` and `iso8583-connection` are already approved by ADR 0007.
- Committed files never cite spec section numbers or the spec's decision, requirement or scenario IDs ([ADR 0003](adr/0003-design-spec-stays-private.md)); `INV-` IDs are fine.
- Code comments sparse. No placeholder binaries ([ADR 0006](adr/0006-no-placeholder-binaries.md)): a service's `cmd/` appears with the task that builds it.
- New databases and roles follow the ledger's pattern: `deploy/compose/postgres/init/01-databases.sql` plus a role script like `02-ledger-role.sh`. The databases `policy`, `card_auth` and `accounts` exist; `network_sim` is new ([ADR 0033](adr/0033-network-sim-owns-a-database-and-holds-synthetic-card-numbers.md)).
- Hands-on checks use `go test -v`, `psql` in the Compose container, `curl` for REST and the README recipes. `grpcurl` is not installed and needs approval ([ADR 0010](adr/0010-pinned-tool-binaries.md)).
- Latency target: `card-auth` p99 at or under 100 ms and p50 at or under 25 ms, at 100 authorizations a second for 5 minutes on a laptop, zero errors, zero invariant violations.

## Review focus

- A tap whose `policy` reservation succeeded and whose hold the ledger refuses (code 51): the reservation must be released, and a retry must not double-release.
- Two release routes (the void loop's direct call and the `hold.released` event) firing for the same reservation: one effect.
- A `0100` retried after the `91` deadline reply: the stored `91` again, never a second hold.
- A late `PlaceHold` after a reversal: code `05`, no hold.
- Twenty concurrent taps for the last funds: exactly one approval, nineteen `51` declines.
- A `card.created` event delivered twice, or before its account's event: one spender, no error.

## Task stack

One pull request per task. Merge order is the stack order; each PR's base is the branch before it.

```text
dev <- docs/m2-decisions <- feat/m2-1-ledger-agent            (both merged)
dev <- feat/m2-1b-one-void-per-increment <- feat/m2-2-common-proto <- feat/m2-3-accounts-core
    <- feat/m2-4-accounts-cards-agents <- feat/m2-5-inbox-policy-model <- feat/m2-6-policy-authorize
    <- feat/m2-7-iso8583 <- feat/m2-8-card-auth <- feat/m2-9-network-sim <- feat/m2-10-trace-load
    <- feat/m2-11-acquirer-contracts
dev <- docs/m2-2a-acquirer-contract    (independent, contract only)
```

### 2.0 Decisions batch (already written; needs the owner's commit approval)

- Contents: ADRs 0027 to 0034, ADRs 0021 to 0023 accepted, `DECISIONS_AND_ARCHITECTURE.md`, this plan.
- Check: `git diff --stat` shows only docs.

### 2.1 Ledger: agent postings and `ABORTED` mapping ([ADR 0027](adr/0027-agent-postings-and-deadlock-mapping-in-the-ledger.md))

- Modify: the posting-rule table (`services/ledger/internal/posting`), the seeded chart rules for `customer:<account>:agent:<agent>`, error mapping in `internal/service` (Postgres `40P01` and `40001` to gRPC `ABORTED`), README and the ER diagram.
- Produces: posting types `agent_allocate` and `agent_return`.
- Tests: `TestPosting_AgentAllocate_FundsChecked`; `TestPosting_AgentPostings_RefuseCrossCustomer`; `TestAgentAllocateReturn_Duplicate` and `_Concurrent` through `idempotencytest`; a `rapid` property that agent postings never change another customer's balance; `TestDeadlock_MapsToAborted` (failing first: an outside transaction holds a balance row so the service deadlocks against it; the service's own lock order means two ledger calls cannot be made to deadlock each other on demand).
- Check: allocate $20 to an agent sub-account and read both balances; a cross-customer allocation is refused.
- Explain: "an agent's budget is just a ledger account, so the ledger caps it".

### 2.1b Ledger: one void per increment (ADR 0037, written in this task)

- Problem: releasing the same increment twice under two different release keys frees money from the base authorization (place 2000, increment 300, void under key A then key B: held ends 1700).
- Modify: the ledger's `ReleaseHold` increment path and a migration so that a void of an increment is unique per (hold, increment key), whatever release key it arrives with; the second void returns the first void's result and changes nothing.
- Tests (failing first): `TestReleaseHold_IncrementVoidedTwiceDifferentKeys_ReleasesOnce`; `TestReleaseHold_IncrementVoid_Concurrent` (twenty voids of one increment under twenty keys: held drops by the increment once); a `rapid` property that voids never release more than the increments they name. INV-4 and INV-6 tests untouched.
- Check: place, increment, void twice under two keys, `GetBalance` shows the base amount still held.
- Explain: "the ledger, not the caller, guarantees an increment is voided once".

### 2.2a Acquirer API contract ([ADR 0035](adr/0035-acquirer-api-contract-first.md))

- Create: `sims/network-sim/api/acquirer.openapi.yaml`, the contract test `test/contracts/acquirer_contract_test.go` (kin-openapi), a `check-contracts` step in `make lint`, and [ADR 0038](adr/0038-acquirer-api-conventions-and-contract-checks.md); no handlers, no `cmd/`. The contract: `POST /v1/acquirer/payment_tokens`, `/authorizations`, `/reversals`, `/captures`, `/refunds`; merchant API key auth on the merchant calls; `Idempotency-Key` on every POST; money as `amount_minor` (`int64`) plus an uppercase ISO 4217 currency; response codes as two-digit strings; each operation's description names the milestone that serves it (authorization: tokens, authorizations, reversals; clearing: captures, refunds). Token bounds: merchant, checkout session, `max_amount_minor`, currency, expiry (five minutes).
- Tests: the file is valid OpenAPI 3 and keeps its conventions (`test/contracts`, kin-openapi, ADR 0038), and it generates with the approved `oapi-codegen` into a discarded output (`make check-contracts`, part of `make lint`; nothing generated is committed).
- Check: read the contract; Shop3's S1.4 copies it.
- Explain: "the merchant-facing contract exists before the code, so two repos can build against it".

### 2.2 `drizzle.common.v1` ([ADR 0028](adr/0028-shared-proto-package-drizzle-common-v1.md))

- Create: `proto/drizzle/common/v1/common.proto` with `Reason` and `Money`; add `REASON_MERCHANT_NOT_ALLOWED` and `REASON_SPENDER_EXPIRED`. Modify: ledger proto and code to import it; `make gen`.
- Tests: the ledger's existing tests pass unchanged; `TestReason_NumbersUnchanged` (wire numbers 1 to 13 keep their values).
- Check: `make gen` leaves `git diff` clean; `buf breaking` reports the move once.
- Explain: "shared contracts live in a neutral package so services never import each other".

### 2.3 `accounts-api` core: customers, sessions, accounts ([ADR 0034](adr/0034-public-api-auth-libraries.md))

- Create: `services/accounts-api` (`cmd`, migrations, sqlc, `api/openapi.yaml`, handlers, JWT and password code); `proto` not needed. Endpoints: `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/transactions` (reads from the ledger). Creating a customer calls the ledger's `CreateAccount` with `customer:<id>`.
- Needs approval: `golang-jwt/jwt/v5`, `golang.org/x/crypto` (reported with deps rows).
- Tests: `TestJWT_RejectsNonHS256`; `TestJWT_Expires15Minutes` (fake clock); `TestCreateCustomer_Duplicate` and `_Concurrent` (idempotency key); `TestSessions_WrongPasswordRefused`; `TestAccountRead_OtherCustomerForbidden`; an integration test creating a customer and reading the ledger balance.
- Check: `curl` sign-up, log in, read the account.
- Explain: "the public API never trusts a customer ID in the URL: the token decides".

### 2.4 `accounts-api` cards, agents and events ([ADR 0031](adr/0031-card-events-and-trace-propagation.md), [ADR 0032](adr/0032-agent-hooks-and-test-funding-in-m2.md))

- Create: `drizzle.accounts.v1` event protos (`account.created`, `card.created`, `card.updated`, `agent.created`, `agent.updated`) in `proto/drizzle/events/v1`; card issue, get and patch; the agent path (create, freeze, close an agent: a ledger sub-account, a spender record and a card); the card number stored only as an HMAC (`DRIZZLE_PAN_HMAC_KEY`) plus last four; outbox rows with `traceparent`.
- Tests: `TestCardCreated_CarriesAccountAndLedgerAccountIDs`; `TestCardNumber_NeverStoredInClear`; `TestAgentCard_PublishesOnlyAgentEvents`; `TestEvent_WrittenInSameTransaction` and `TestEvent_RollbackLeavesNoEvent`; duplicate and concurrent tests for every mutating endpoint; an integration test that the event reaches Kafka.
- Check: issue a card and read the event on the topic.
- Explain: "a card event carries everything `policy` needs, so it never waits for another topic".

### 2.5 `platform/inbox` and the `policy` read model ([ADR 0029](adr/0029-authorization-limit-and-funds-checks.md), [ADR 0044](adr/0044-policy-read-model-inbox-and-hold-released.md))

- Create: `platform/inbox` (`New(consumer).Handle(ctx, tx, eventID, fn)` records the event ID and runs `fn` once; the table lives in each consumer's database); `platform/kafka.Run` (a span per record, five attempts, then `<topic>.dlq` and an alert counter, offsets committed after the batch); `services/policy` with migrations (`spenders`, `limit_usage`, `reservations` with `usage_date` (ADR 0032), `decisions`, `inbox`), a consumer of `card.created`, `card.updated`, `agent.*` and `hold.released` (no gRPC yet), a role script and its env vars. The limits ($500 per transaction, $2,000 per day by default) come in `card.created`, set by `accounts-api` (ADR 0042): `policy` applies no defaults.
- Modify: `HoldReleased` gains `increment_key`, set by the ledger when a release voids one increment, so the event names the reservation it frees (ADR 0044).
- Tests: `TestInbox_RedeliveryRunsOnce` and `_ConcurrentRedeliveryRunsOnce`; `TestPolicy_CardCreated_CreatesSpenderWithTheEventsLimits`; `TestPolicy_CardCreatedTwice_OneSpender`; `TestPolicy_AgentUpdated_IgnoresAnOlderOrEqualVersion`; `TestPolicy_HoldReleased_Reversed_ReleasesReservation`; `TestPolicy_HoldReleased_Captured_CommitsReservation`; both release routes in both orders (`TestPolicy_IncrementVoid_EventAndDirectRelease_OneEffectInEitherOrder`, `TestPolicy_FullVoid_EventAndDirectRelease_OneEffectInEitherOrder`); `TestRun_DeadLettersAfterFiveFailuresAndKeepsGoing`; an integration test that records on the real topics reach the read model and a poison record reaches the dead-letter topic.
- Check: publish a `card.created` twice and `psql` one spender row.
- Explain: "an inbox row plus the effect in one transaction makes at-least-once delivery safe".

### 2.6 `policy.Authorize`, `Release`, `GetDecision`, `ResolveCard`

- Create: `proto/drizzle/policy/v1/policy.proto`; the rule order (card unknown 14, card and spender active 62, card expired 54, spender expired 54, currency 12, category 57, merchant list 57, per-transaction 61, daily 61, first failure wins; ADR 0045); the daily limit as one conditional update; the reservation state machine (`reserved` to `released` or `committed`, always `where status = 'reserved'`); the stuck-reservation gauge; the agent spender kind with allowed merchants and expiry.
- Produces: `Authorize(pan_hmac, amount, mcc, expiry, lifecycle_id, stan, merchant_id, merchant_name) -> {approved, reason, account_id, ledger_account_id, decision_id}` (an incremental is another stan under the same lifecycle ID); `Release(lifecycle_id, stan) -> {released_minor}`; `GetDecision(decision_id)`; `ResolveCard(pan_hmac) -> {account_id, ledger_account_id}`.
- Tests: one table test per decline code and its order (`TestAuthorize_DeclineOrder`); `TestAuthorize_Duplicate` and `TestAuthorize_Concurrent` (same lifecycle ID and stan: one reservation); `TestAuthorize_DailyLimit_ConcurrentCannotExceed`; `TestRelease_Twice_NoOp`; `TestRelease_IncrementOnly_ReleasesThatIncrement`; `TestAuthorize_AgentExpired`; `TestAuthorize_AgentMerchantNotAllowed`; `TestResolveCard_ByHMAC`.
- Check: authorize $5 twice, `psql` shows one reservation and the day's counter at $5; release twice, the counter returns to zero once.
- Explain: "the limit is one conditional update, so concurrent taps cannot both pass".

### 2.7 ISO 8583 helpers ([ADR 0030](adr/0030-iso-8583-profile-conventions.md), [ADR 0046](adr/0046-iso-8583-connection-library-and-the-shared-profile-package.md))

- Modify: `platform/iso8583` (specs for `0100`, `0110`, `0400`, `0410`, `0800`, `0810`; pack helpers; two-byte length-header framing; DE62 lifecycle ID; DE95 new total). Wrap `moov-io/iso8583-connection` for one long-lived connection with many in-flight messages.
- Tests: `TestPackUnpack_RoundTrip` for each message type with the spec's field values; `TestFraming_SplitAcrossReads`; `TestDE62_LifecycleIDRoundTrip`; `TestMerchantID_TrimmedCompare`.
- Check: the test prints the fields of each message.
- Explain: "one profile, owned by Drizzle, shared by the sim and the service".

### 2.8 `card-auth` ([ADR 0047](adr/0047-card-auth-dedupe-void-and-reversal-flow.md), [ADR 0029](adr/0029-authorization-limit-and-funds-checks.md), [ADR 0030](adr/0030-iso-8583-profile-conventions.md))

- Create: `services/card-auth` (`cmd`, migrations: `auth_messages` with the request amount and `new_total_minor`, and `outbox`); the TCP 8583 server on `platform/iso8583`; the `0100` flow (dedupe row claimed first, `policy.Authorize` with a 20 ms budget, `ledger.PlaceHold` with 30 ms, approval code, answer plus outbox event in one transaction, `0110`); the 80 ms deadline (mark `void_pending`, then `91`; a void loop in every replica calls `ReleaseHold` then `policy.Release` until both succeed, then marks the row `voided`); a live duplicate waits for the first attempt and a dead one is taken over; incrementals (DE48 `INC`) through `IncrementHold`; `0400` through `ReleaseHold` with the release computed from the stored amounts under a per-lifecycle lock (no reply when it cannot finish); `0800` sign-on and echo; events `card.authorized`, `card.declined`, `card.reversed` with `traceparent` (`proto/drizzle/events/v1/auth.proto`); its Postgres role, Debezium connector and `drizzle_auth_*` metrics.
- Tests: `TestAuth_Approved`; `TestAuth_DeclineCodes` (each code, no hold after a decline); `TestAuth_DuplicateRequest_SameReply` (three sends, one hold); `TestAuth_LiveDuplicate_WaitsNeverAnswers91`; `TestAuth_Concurrent_LastFunds` (twenty taps, one approval, nineteen `51`); `TestAuth_LedgerRefuses_ReleasesReservation`; `TestAuth_Deadline_Replies91_ThenVoids`; `TestAuth_RetryAfter91_ReplaysStored91`; `TestAuth_LatePlaceHold_AfterReversal_Code05`; `TestAuth_Increment_UsesIncrementKey`; `TestAuth_IncrementTimeout_VoidsOnlyThatIncrement`; `TestAuth_StaleInFlight_TakenOver`; `TestAuth_CompletionLosesRace_AnswersStored91`; `TestAuth_SecondBaseAuth_NewStan_Code05_NoFundsMove`; `TestAuth_SecondBaseAuth_DoesNotVoidFirstHold`; `TestAuth_ReturnedHoldOfAnotherAccount_Code05`; `TestAuth_RetryAfterDecline_NewStan_Allowed`; `TestAuth_Increment_OtherCardOrNoBase_Code05`; `TestAuth_StanReuse_ByAnotherTransaction_Code30`; `TestAuth_MissingField_Code30_NoRow`; `TestVoid_PolicyDown_RetriesUntilBothSucceed`; `TestVoid_TwoReplicas_OneEffect`; `TestVoid_PanicInRelease_RowStaysPendingAndLoopSurvives`; `TestReversal_Full_ReleasesAll`; `TestReversal_Partial_ReleasesDifference`; `TestReversal_Twice_ReleasesOnce`; `TestReversal_ConcurrentPartials_EndAtLowestTotal`; `TestReversal_Unknown_Replies00`; `TestReversal_LedgerDown_NoReplyThenRetryWorks`; `TestReversal_Unparseable_Code30`; `TestSignOnAndEcho_Reply00`; `TestNetworkMessage_UnknownDE70_Code30`; `TestHandle_UnsupportedMTI_NoReply`; `TestServer_HandlerPanic_ConnectionSurvives`; `TestShutdown_DrainsInFlightBeforeClose`; `TestAuth_NeverExposesPAN`; `TestAuth_Latency_Report` (300 taps, p50 and p99 logged). Unit: `TestHoldLife_ByMCC`, `TestAuthType_FromDE48`, `TestDeclineCode_PerReason`, `TestApprovalCode_Shape`, `TestReleaseAmount_PartialFullAndNoop` and the config tests (defaults, non-positive durations).
- Check: the test sends a `0100` over TCP and prints the `0110`, the `auth_messages` and `outbox` rows, and the `card.authorized` event with its `traceparent`; the latency test prints p50 and p99.
- Explain: "dedupe, limit, hold and answer, each step idempotent, so a crash at any point is safe to retry".

### 2.9 `network-sim` core and test funding ([ADR 0033](adr/0033-network-sim-owns-a-database-and-holds-synthetic-card-numbers.md), [ADR 0032](adr/0032-agent-hooks-and-test-funding-in-m2.md))

- Create: `sims/network-sim` (`cmd`, migrations: lifecycle and STAN sequences, authorizations, reversals, idempotency replies, merchants; the business date arrives with day close in M3 and the payment tokens with task 2.11, which are their first users), its Compose database and role; the ISO 8583 client; the control API on port 8091, ADR 0048 (`/v1/authorizations`, `/v1/reversals`, `/v1/scenarios/{name}`, `/v1/faults`); the named scenarios only: approved tap, decline matrix, duplicate request, race for the last funds, reversal with a forced timeout; `test/` helper that funds accounts through the ledger's `adjustment` posting.
- Tests: `TestNetworkSim_AssignsUniqueLifecycleIDs`; `TestNetworkSim_RestartKeepsSequence` (the crash-safety test); each scenario as an end-to-end test over the real stack: approved tap shows posted $100.00, held $4.50, available $95.50; decline matrix returns the right codes in order; three identical requests give one hold; twenty $5 taps give one approval; a reversal released once, repeated once more, then a timeout reversal leaves no hold.
- Check: `make test-e2e` (Compose Postgres, Kafka and Connect, then the five services as host processes) prints each scenario's replies. The simulator tests (`go test -tags integration ./sims/...`) cover the sequences, restarts, retransmissions, DE90, timeouts and the 20-way race against a fake issuer.
- Explain: "the simulator plays the network; the system under test never knows it is a simulation".

### 2.10 One trace and the load test

- Create ([ADR 0049](adr/0049-one-trace-test-load-generator-and-latency-gate.md)): a trace test in `test/e2e`, next to the scenarios and the harness that starts the services (one tap, then assert one trace contains spans from `card-auth`, `policy` and the ledger, and that a test consumer reading `card.authorized` finds a `traceparent` header in the same trace); the ledger's own `otel.Setup`, which it lacked; the `network-sim` load generator (`POST /v1/load`, run by `make load` with JSON results); the latency targets as a failing threshold; a Prometheus scrape job for the ledger's `:9102`.
- Tests: `TestTrace_OneTapSpansCardAuthPolicyLedger`; `TestTrace_EventHeaderCarriesTraceparent`; the load run at 100 per second for 5 minutes with zero errors and zero invariant violations (`TestLoad_AuthorizationLatencyHoldsAtTarget`, its pass rule unit-tested as `TestJudge_*`).
- Check: `make test-e2e` prints each tap's trace ID; open it in Grafana (Explore, Tempo). `make load` writes `test/load/results/latest.json`; read it for p50, p99 and error count.
- Explain: "a trace is the receipt for one tap across services".

### 2.11 Acquirer API and OpenAPI contracts ([ADR 0032](adr/0032-agent-hooks-and-test-funding-in-m2.md), [ADR 0035](adr/0035-acquirer-api-contract-first.md))

- Implements the handlers against the contract from 2.2a; a needed contract change is made here and copied to Shop3.

- Modify: `sims/network-sim/api/acquirer.openapi.yaml` (it exists from 2.2a). Create: handlers for `POST /v1/acquirer/payment_tokens`, `/authorizations` and `/reversals` (captures and refunds arrive with M3); token checks before any `0100` (unused, unexpired, same merchant and session, amount within the maximum; a failed check is HTTP 422 with no card message); merchants authenticate with an API key; every POST takes an `Idempotency-Key`. Create the agent and API-client section of `services/accounts-api/api/openapi.yaml`, and the rest of the accounts-api surface: agent allocation and return (owner top-up), card replacement, agent lists and agent transactions, API clients and tokens (with `agents.created_by_client_id`).
- Tests: `TestToken_ReuseRefused_NoCardMessage`; `TestToken_WrongMerchantRefused`; `TestToken_OverMaximumRefused`; `TestAcquirer_Authorize_Duplicate` and `_Concurrent`; `TestAgentRules_Scenario` (merchant not on its list 57, over its limit 61, frozen 62, after its expiry 54, in that order, no hold after any).
- Check: `curl` a payment token, authorize it, authorize the same token again (refused), read the contract.
- Explain: "the shop can be a real outside merchant: it gets a one-time token, never a card number".

## Definition of done for M2

The authorization scenarios (approved tap, decline matrix, duplicate request, last-funds race, reversal and timeout reversal) pass end to end; the agent-rules scenario and the acquirer authorization pass; the latency target holds at 100 authorizations a second with zero errors; one trace spans the services; every mutating RPC and endpoint has a duplicate and a concurrent test; INV-1 to INV-6 tests are untouched and green; each service README is current and the README diagrams and `docs/architecture.md` show the new boundaries; `DECISIONS_AND_ARCHITECTURE.md` and `docs/deps.md` are updated.

## Risks to watch

- The latency target may be missed on a laptop if `card-auth` makes serial calls with cold connections: keep gRPC connections warm and measure early (2.8), not only in 2.10.
- `moov-io/iso8583-connection` may need a thin wrapper to support many in-flight messages; if it does not, fall back to a small framing loop in `platform/iso8583` (needs an ADR).
- 2.3 and 2.4 introduce the first REST and JWT code; `oapi-codegen` output must be checked in or generated by `make gen` consistently with the existing generated-code check.
- Prometheus scrapes the ledger's `:9102` as `host.docker.internal:9102` (task 2.10); that a container can reach a host process bound to `127.0.0.1` that way has not been run on Docker Desktop for Windows. The load run reads the ledger's metrics directly, so its gate does not depend on it.
- The working tree can hold unrelated uncommitted edits (the CI trigger change and its ADR); each task starts from a worktree off its base branch, as in M1.

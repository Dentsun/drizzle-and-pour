# Drizzle and Pour: decisions and architecture

> **KEEP THIS FILE IN SYNC.** Update it in the same change as the thing it describes:
> - a new or changed ADR: add or edit its row in the decision log (section 4);
> - code that changes a service boundary, flow or schema: edit section 3 (and the matching diagram in `README.md` or `docs/architecture.md`, per ADR 0005);
> - a decision settled, or a new open question: move it between sections 4, 5 and 6;
> - every edit: add a line to the changelog (section 10).
>
> If a decision here and an ADR disagree, the ADR wins and this file is wrong: fix it. Never change a recorded decision silently: supersede it with a new ADR and mark the old row "Superseded".
> Agents: do not end a task that touches a decision, a boundary or a flow without updating this file. It is how the owner keeps understanding what the agents built.
>
> Per ADR 0003 this file cites no spec section numbers and none of the spec's decision, requirement or scenario IDs. `INV-` IDs are fine (listed in `AGENTS.md`).

Last updated: 2026-12-04. State of the repo when written: M0 (foundations) and M1 (ledger) are merged into `dev`; M2 (authorization) has been through its design interview, its decisions are confirmed and recorded as ADRs 0027 to 0034 (branch `docs/m2-decisions`, in a pull request), and the M2 plan is awaiting approval; no M2 code exists yet.

## 1. The ecosystem

Three portfolio systems are meant to work together as one app ecosystem:

| System | Role | Repo |
| --- | --- | --- |
| **Drizzle and Pour** (this repo) | Issuer processor: real-time card authorization (Drizzle), clearing, USDC settlement and treasury (Pour) | `drizzle-and-pour` |
| **Allowance** | Spending gateway for AI agents: gives each agent a wallet and rules, pays sellers on the agent's behalf | `allowance` |
| **shop3** | A storefront for AI agents, exposed as an MCP; sells goods by card and NFTs in USDC | `shop3` |

```text
 agent / owner client
        | MCP (alw_ key)
        v
 +-------------+  x402 (USDC) / checkout session   +---------------+
 |  Allowance  | --------------------------------> |     shop3     |
 |  gateway    |                                   |  (MCP + REST) |
 +-------------+                                   +---------------+
        | issuer API (sub-accounts, API client token)      | acquirer API (cards)
        v                                                  v
 +------------------------------------------------------------------+
 |  Drizzle and Pour: card authorization, ledger, clearing, USDC    |
 |  treasury and settlement (network-sim plays network and acquirer)|
 +------------------------------------------------------------------+
```

Who calls whom: Allowance calls shop3 and Drizzle. shop3 calls Drizzle's acquirer API only. Drizzle never calls Allowance or shop3.

What Drizzle must give the other two (these gate their card paths): a sub-account API (create a sub-account, allocate and return funds, issue a card), API clients with scopes and a 15-minute token, an acquirer API on `network-sim` with one-time payment tokens, merchant fields in authorization, and a `subaccount` event topic.

The bar for the whole ecosystem: not a production app (testnet, no clients), so security is not hardened and small edge cases can wait; it must show solid system design, scalable-systems thinking, and work with the stated properties (the invariants, idempotency, atomic checks). AI agents write most of the code, so choose by outcome, not effort.

## 2. Terms used below

- **ISO 8583:** the binary message format card networks use. A `0100` asks "can this card pay?", the `0110` answers, a `0400` reverses.
- **Hold:** money reserved on an account but not yet spent. Available balance is posted balance minus holds.
- **Idempotency key:** a label on a request so sending it twice has the effect of once.
- **Outbox:** an event written to the database in the same transaction as the change, then shipped to Kafka by Debezium. A change and its announcement can never disagree.
- **Inbox:** the consumer-side twin: a table recording which events were already handled, so redelivery does nothing.
- **Tombstone:** a marker saying "this was cancelled", so a request that arrives late cannot undo the cancellation.
- **Lifecycle ID:** one ID carried by every message of one card transaction (authorization, increments, reversal, clearing record) so they can be matched.
- **Clearing and settlement:** clearing is the file of what was actually spent; settlement is the net money moved between issuer and network at day end (here, one USDC transfer).
- **Sweep:** moving a customer's deposited USDC from their deposit address to the treasury.
- **Invariant (INV-n):** a property that must always hold, tested continuously (see section 3).

## 3. Architecture in one page

**Idea.** A card issuer processor whose money moves as stablecoin. Drizzle answers "approve or decline" in real time (target p99 of 100 ms at 100 authorizations a second). Pour does the slow work at day end: clearing, settlement, treasury and reconciliation.

**Services** (one Go module, one gRPC and protobuf contract set, Postgres per service):

| Service | Does |
| --- | --- |
| `network-sim` | Plays merchant, acquirer and card network: sends ISO 8583 to `card-auth`, owns the business date, writes clearing files. Also the acquirer API for outside merchants, whose payment-token route the payer's browser calls directly (ADR 0087). |
| `card-auth` | Takes `0100`, `0400` and `0800` messages, dedupes, asks `policy`, places the hold in `ledger`, replies within 80 ms (late replies get code 91 and the hold is voided). |
| `policy` | Card controls: card active and not expired, category and merchant rules, per-transaction and daily limits; owns the limit counters; returns the ledger account. |
| `accounts-api` | Public REST (Chi, OpenAPI): customers, accounts, cards, sub-accounts, JWT. Publishes `account`, `card` and `subaccount` events. |
| `ledger` | Double-entry source of truth: accounts, balances, holds, postings, `TrialBalance`. Enforces INV-1, INV-3, INV-4 in the database. Eleven RPCs, outbox events, a minute-by-minute invariant check. |
| `pour` | The `DailyClose` Temporal workflow: fetch the clearing file, match, post, settle. |
| `treasury` | Deposit scanning, sweeps, liquidity, the settlement transfer, via `signer`. |
| `signer` | Holds keys in SoftHSM2 behind PKCS#11; signs only for `treasury`, only to allow-listed addresses. |
| `recon` | Three-way match of ledger, clearing and chain, with an exception queue. |
| `bank-sim` | Plays the bank for the USD account mode (ACH). |

Other pieces: a dashboard and the `drizzlectl` CLI, a mock USDC contract (Foundry), and the shared `platform/` packages (`money`, `clock`, `pg`, `grpcx`, `otel`, `outbox`, `kafka`, `iso8583`, `idempotencytest`; `inbox` arrives with the first consumer).

**Flow 1, a tap (Drizzle).**

```text
 network-sim --ISO 8583 0100--> card-auth
                                  |  1. dedupe row (idempotent)
                                  |  2. policy.Authorize -> rules, reserve daily limit
                                  |  3. ledger.PlaceHold (funds checked inside the same statement)
                                  |  4. answer + outbox event, in one transaction
                                  v
                          0110 reply (00, or 14/12/54/62/57/61/51/05/91 ...)
 outbox -> Debezium -> Kafka -> policy / dashboard (at-least-once, consumers dedupe)
```

**Flow 2, day close (Pour).** `network-sim` closes the business day and writes a clearing file with control totals; `pour` pulls it, matches each record to a hold by lifecycle ID, calls `CaptureHold` (posts the spend, releases the hold), books interchange revenue, computes the net, and asks `treasury` for one settlement transfer signed by `signer`; `recon` matches ledger, file and chain.

**Flow 3, deposits.** A deposit address per customer; `treasury` scans the chain, posts `deposit_usdc` and later `sweep` postings into the ledger by gRPC with keys built from the transaction hash and log index.

**Flow 4, a browser card payment (outside merchant, ADR 0087).** The payer's browser on the merchant's page sends a CORS preflight (`OPTIONS /v1/acquirer/payment_tokens`), then posts the card with its `Origin` straight to `network-sim`, which checks the origin against the body's merchant (`merchants.allowed_origins`, set at start-up from `DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS`), rate-limits per client address and merchant, and returns a one-time token to the page. The page hands only the token to the merchant's server, which calls `POST /v1/acquirer/authorizations` with its API key. The card number never reaches the merchant.

**Invariants** (tested, never weakened):

| ID | Meaning |
| --- | --- |
| INV-1 | Every ledger transaction balances. |
| INV-2 | The trial balance across all accounts is zero. |
| INV-3 | Entries are append-only; a mistake is fixed by a new reversing transaction. |
| INV-4 | The authorization path never takes available funds below zero; only clearing and ACH returns can. |
| INV-5 | The same idempotency key gives the same result and at most one effect, in every service. |
| INV-6 | A hold ends in exactly one final state (captured, reversed or expired); captured amounts post exactly once. |
| INV-7 | At most one on-chain transfer per transfer intent, and one settlement transfer per business day. |
| INV-8 | Customer liabilities are at or below USDC plus bank funds plus funds in transit. |
| INV-9 | Ledger asset balances equal chain and bank after each reconciliation, or an exception explains the gap. |

**Stack.** Go, PostgreSQL 18, gRPC with Buf, Kafka with a Debezium outbox, Temporal, `moov-io/iso8583`, `go-ethereum` with Anvil, SoftHSM2, OpenTelemetry with Tempo, Prometheus and Grafana. Money is `int64` cents; USDC is held 1:1. Full list in ADR 0007 and `docs/deps.md`.

**State.**
- M0 done: Compose stacks (Postgres, Kafka and Connect, Anvil, Temporal, observability), the platform packages, CI, the three spikes (an ISO 8583 round trip, the outbox through Debezium to Kafka, an HSM-signed transaction accepted by Anvil), memory measured against the 12 GB budget.
- M1 done: the ledger service with all RPCs, idempotency, holds (place, increment, release, capture, expire), events through the outbox, property tests, `TrialBalance`, the invariant job. Merged as PRs #59 to #64 and #68.
- Everything else (`pour`, `recon`, `treasury`, both sims, both apps) is a README and a `.gitkeep`. The signer has only its HSM code.
- `accounts-api` (M2 task 2.3): four REST routes (sign-up, login, account balance, account activity) plus `/healthz` and `/readyz`, its own `accounts` database with the `accounts_app` role, and the ledger's list filters by account (ADR 0041).
- `accounts-api` (M2 task 2.4): cards (issue, read, freeze, limits, blocked categories), sub-accounts (create, change rules, freeze, close with a closing job) and the events `account.created`, `card.created`, `card.updated`, `subaccount.created`, `subaccount.updated` through its outbox and its own Debezium connector (ADRs 0042 and 0043). Allocation, return, card replacement, sub-account lists and client tokens come in a later task. ADR 0077 renamed agents to sub-accounts.
- `policy` (M2 task 2.5): its own `policy` database and `policy_app` role, the `inbox`, `spenders`, `limit_usage`, `reservations` and `decisions` tables, and a consumer of the card, sub-account and hold topics that builds the spender read model and frees reservations (ADR 0044). Task 2.6 adds its gRPC server on port 9111 (`Authorize`, `Release`, `GetDecision`, `ResolveCard`) and the stuck-reservation gauge (ADR 0045).
- `card-auth` (M2 task 2.8): the ISO 8583 server on port 8583 (0100 with incrementals, 0400, 0800), its own `card_auth` database and `card_auth_app` role, the `auth_messages` dedupe table, the void loop, the events `card.authorized`, `card.declined` and `card.reversed` through its outbox and its own Debezium connector, and the `drizzle_auth_*` metrics (ADR 0047).
- `network-sim` (M2 task 2.9): the HTTP control API on port 8091 (authorizations, reversals, five named scenarios, fault switches), its own `network_sim` database and `network_sim_app` role, lifecycle IDs and STANs from Postgres sequences, the funding helper (first in `test/fund`, moved to `apps/drizzlectl/fund` by ADR 0056), and `make test-e2e`, which plays the scenarios against the real services started as host processes (ADR 0048). The acquirer API handlers (payment tokens, authorizations, reversals; captures and refunds answer 404 until M3) came with task 2.11 (ADR 0050).
- One trace and the load test (M2 task 2.10): the ledger now exports traces; the trace tests in `test/e2e` find a tap's trace in Tempo by the lifecycle ID on `card-auth`'s root span and check that the `card.authorized` event's `traceparent` is in the same trace; `network-sim` serves `POST /v1/load`, an open-loop load generator that times each 0100 to 0110 round trip; and `make load` runs 100 taps a second for 5 minutes against the real services, failing on p99 over 100 ms, p50 over 25 ms, any error or decline, or a broken ledger invariant (ADR 0049).
- `drizzlectl` v0 (sprint 2 task C2): `signup`, `login`, `card issue`, `sub-account create`, `fund`, `tap`, `status` and `scenario <name>` over `accounts-api`, `network-sim` and the ledger's gRPC. `fund` is an operator action (ADR 0056): an `adjustment` posting from `bank_cash` to the customer, keyed `fund:<key>`, in `apps/drizzlectl/fund`; it refuses a key already used for a different amount or account. `scenario` checks every step's expected code, one approval in `race-last-funds` and identical replies in `duplicate-request`. This adds an apps-to-ledger edge (the only one) that the end-to-end harness shares; no service imports `fund`. `tap` has no `--mcc`: `network-sim`'s authorization request carries no category, the merchant sets it.
- `dashboard` v0 (sprint 2 task C5): server-rendered pages on port 8092 in `apps/dashboard` (`templ` and htmx 2.0.11, one generated `*_templ.go` per page committed), themed from the shared design handoff's tokens and fonts (ADR 0079): sign up and log in; the account (available, with posted minus on hold under it, a shelf of up to six sub-accounts with the set-aside total, and recent activity by range and order); the sub-accounts with counts, filter chips, search, sort and Show more; and the transactions, holds and postings, filtered by pills. Each page redraws itself every 2 seconds, and its controls are htmx links with query parameters. It reads only `accounts-api` over REST, keeps no state (the session is the 15-minute JWT in an HTTP-only cookie), and has no Kafka consumer, timeline, simulator buttons or ops view yet (ADR 0058). `make gen` runs `templ generate` and `make check-gen` compares its output.
- `network-sim` clearing (sprint 2 task 3.1): the business date, `POST /v1/captures`, `/v1/refunds`, `/v1/force-posts` and `/v1/days/close`, `GET /v1/clearing-files/{date}` and `/v1/settlement-advice/{date}`, the interchange switch, the two clearing faults, and the acquirer captures and refunds; DE15 carries the date on the 0100 and `card-auth` sets hold expiry from it (ADR 0063).
- Build order: M2 authorization, M3 clearing, M4 treasury (can run beside M2 and M3), M5 settlement and recon (the interview-ready point), M6 USD account mode, M7 demo and deploy.

## 4. Decision log

Status: **Accepted** (an ADR exists), **Decided** (settled by the owner, ADR still to write), **Proposed** (not yet confirmed: needs a yes or a change), **Superseded**.

### 4a. Recorded decisions (ADRs)

| ADR | Decision | Status | Option not picked | Why |
| --- | --- | --- | --- | --- |
| 0001 | Service-centric monorepo layout (`services/`, `sims/`, `apps/`; `proto/`, `gen/`, `platform/` at the root), one Go module | Accepted | A Go workspace with a module per service | The whole system is visible in one place; one CI run |
| 0002 | Apache-2.0 | Accepted | MIT | Patent grant |
| 0003 | The design spec stays private; committed files stand alone | Accepted | Commit the spec | Keeps the repo readable without a private file |
| 0004 | Git hooks stay local | Accepted | Commit `lefthook.yml` | Personal tooling is not the product |
| 0005 | Diagram homes: README (overview, tap, day close) and `docs/architecture.md` (the rest) | Accepted | README only | One place per diagram, updated with the change |
| 0006 | No placeholder binaries: `cmd/<name>/` holds only `.gitkeep` until its milestone | Accepted | Empty `main()` stubs | No code that does nothing |
| 0007 | Fixed library list (pgx and sqlc, goose, grpc-go and Buf, franz-go, Temporal, moov iso8583, go-ethereum, miekg/pkcs11, OpenTelemetry, rapid, testcontainers); anything else needs an ADR | Accepted | GORM, Sarama, crypto11 | Typed SQL without an ORM; pure-Go Kafka client |
| 0008 | Grafana Tempo as trace store | Accepted | Jaeger | Fits the Grafana stack |
| 0009 | `golangci-lint` v2 with a conservative set plus `go vet` | Accepted | `go vet` only; every linter | Useful signal without noise |
| 0010 | Tools pinned in `./bin` by `make tools` | Accepted | `go tool` directives; global installs | Same versions for every agent and CI |
| 0011 | Import boundaries by depguard, one rule per component, plus a check that no component lacks a rule | Accepted | A Go test over `go list` | Fails at lint time, with a clear message |
| 0012 | `signer` image on debian-slim, cgo behind a `softhsm` build tag | Accepted | Distroless with copied libraries; alpine | SoftHSM needs OpenSSL; the default build stays pure Go |
| 0013 | Postgres 18.7 on Debian, one server, eight databases, logical WAL | Accepted | Postgres 19, alpine, floating tags | `uuidv7()` needs 18; pinned for reproducibility |
| 0014 | Outbox through Debezium to Kafka (Kafka 4.3.2, Debezium 3.7.1) | Accepted | A polling relay | Real change-data-capture, the pattern interviewers ask about |
| 0015 | Anvil v1.10.1 and a Debian SoftHSM test image | Accepted | Local Foundry install; floating tags | Reproducible chain and HSM tests |
| 0016 | Temporal (SQL visibility on the shared Postgres), OTel Collector, Prometheus, Tempo, Grafana | Accepted | Elasticsearch; a separate Postgres | Fits the 12 GB budget |
| 0017 | Ledger design: immutable entries plus one stored balance per account, invariants enforced in the database | Accepted | Balance triggers; `SERIALIZABLE` writes | Correct under concurrency without retries everywhere |
| 0018 | A void with no hold leaves a tombstone; an increment's void releases only its own amount; expiry takes `as_of` from the caller | Accepted | Voiding by lifecycle ID (frees the whole hold) | Closes the race where a void overtakes a slow hold |
| 0019 | `treasury` posts deposits and sweeps by gRPC; the ledger consumes no events | Accepted | The ledger consuming Kafka through an inbox | One pattern for every treasury posting; a dumber ledger |
| 0020 | An `adjustment` posting type, `as_of` balance reads, keyset paging | Accepted | A `reversal` type; offset paging | Smaller API; stable paging |
| 0021 | `CaptureHold` locks the hold, then balances (ascending ID), then inserts; `ledger_*` reference keys are reserved | Accepted (ratified by the owner 2026-12-04) | Claiming the idempotency key first | No deadlock between duplicate captures |
| 0022 | Ledger events are an `Envelope` wrapping an `Any`, five types on two topics, written in the same transaction as the change | Accepted (ratified by the owner 2026-12-04) | A bare payload; triggers or Debezium on the tables | Versionable events; atomic with the change |
| 0023 | `as_of` means the transaction's creation time; reads are `REPEATABLE READ`, keyset-paged; the invariant job is a goroutine with its own metrics text | Accepted (ratified by the owner 2026-12-04) | An always-on trigger; adding a Prometheus client | No new dependency; simple |
| 0024 | `otel` built in M0; `inbox` built with the first M2 consumer; `ids` and `config` dropped | Accepted | Build all four now; a hand-written interceptor | Build nothing without a user |
| 0025 | CI pipeline (four jobs plus a `fix`-label check; actions pinned by commit) | Superseded by 0026 for triggers only | Run steps by hand | Repeatable checks |
| 0026 | CI runs only on release pull requests into `main` | Accepted | CI on every pull request | Solo project; local checks already run per task |
| 0027 | Agent funding postings (`agent_allocate`, `agent_return`) and agent sub-accounts in the ledger; Postgres deadlock and serialization failures map to `ABORTED` | Accepted | Defer agent postings; a budget counter in `policy`; leave deadlocks as `Internal` | `policy` can model agents against real postings; callers can tell a retryable failure |
| 0028 | `Reason` and `Money` move to `drizzle.common.v1`; two new reasons | Accepted | Leave in the ledger package; duplicate per service | `buf breaking` makes a later move worse |
| 0029 | Authorization: `policy` reserves the limit, the ledger checks funds inside the hold; reservation state machine; bounded orphan leak accepted; default limits $500 and $2,000; stored `91` replayed; `card-auth` computes partial-reversal releases | Accepted | Read balance then hold; event-only or call-only release; a sweeper now; tight defaults; re-run after `91`; a "set total" ledger option | Atomic checks where the data lives (INV-4); idempotent releases |
| 0030 | ISO 8583 conventions: lifecycle ID in DE62; sign-on answered but not required; unparseable `0400` gets `30`; merchant IDs compared trimmed | Accepted | Match on card, amount and approval code; require sign-on; always `00`; compare with padding | Unambiguous matching; no state with no demo value |
| 0031 | Self-contained `card.created`; agent cards publish only agent events; a trace starts in `card-auth` and the event leg is proven by a test consumer | Accepted | Park and retry in the inbox; a private ISO field for the trace | No cross-topic waiting; no invented network field |
| 0032 | All agent hooks inside M2 with a minimal real agent path in `accounts-api`; tests fund accounts through a test-only helper | Accepted | Core first; a fixture instead of a real path; an admin funding endpoint | Real path proven; no production money endpoint |
| 0033 | `network-sim` owns a `network_sim` database and holds synthetic card numbers in the clear (recorded exception) | Accepted | Memory or a file; hashed numbers | Crash safety; the sim must build real messages |
| 0034 | `golang-jwt/jwt/v5` (HS256 only) and argon2id for `accounts-api`; adding the modules needs separate approval | Accepted | Standard library only; bcrypt; `lestrrat-go/jwx` | A library beats hand-rolled signing |
| 0035 | The acquirer API contract (`network-sim`'s merchant-facing OpenAPI file, all five operations) lands first as a contract-only pull request; Shop3 keeps a copy; the same contract test runs on both sides | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | Shop3 drafts it; Shop3 builds its mock without it | Drizzle owns what it serves; Shop3's mock starts from the real file |
| 0036 | Whole-lifecycle tombstones stay on the seeded `suspense` account | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | `account_id` on `ReleaseHoldRequest`; nullable `holds.account_id` | Works, tested, invisible to balances; the account is not always known at reversal time |
| 0037 | One void per increment, enforced in the ledger (written in M2 task 2.1b) | Accepted (picked on Denton's delegation, confirmed 2026-12-04) | Rely on `card-auth` deriving the void key | A guarantee in the ledger, not a convention in its one caller; M2 adds real retry paths |
| 0038 | Acquirer API conventions: OpenAPI 3.0.3, one error shape, declines as HTTP 200, timeout reply `91`, `YYMM` expiry; the contract is checked by a `kin-openapi` test and by `oapi-codegen` in `make lint` | Accepted (picked on Denton's delegation, 2026-12-05) | `oapi-codegen` alone; `libopenapi`; HTTP 402 for declines; a server URL in the file | A misspelt field or a stale example fails the build; no port is fixed early |
| 0039 | `accounts-api` REST: contract first, `oapi-codegen` models and chi routes only (runtime v1.8.0, no strict-server), deny-by-default auth guard, one `{"reason","message"}` error shape, the token decides the customer, argon2id and 15-minute HS256 tokens | Accepted | strict-server on Go 1.26; auth in the generated middleware; 403 for a foreign account | The module stays on Go 1.25.4; auth runs before parameter binding |
| 0040 | REST idempotency keys are claimed and stored in the request transaction; sign-up derives the account ID from the key so a retry reuses the ledger account | Accepted | A random ID with ledger call first; a pending row committed first | One transaction, no orphan ledger accounts, no recovery state |
| 0041 | The ledger's list RPCs gain `account_id`, `newest_first` and (holds) `status`; `accounts-api` shows active holds plus posted transactions newest first | Accepted | One merged stream with a compound cursor; filtering in `accounts-api` | Additive proto change; one cursor; no ledger reads outside the ledger |
| 0042 | Card numbers are 16 digits (prefix 999942, Luhn), stored only as `HMAC-SHA256` over the digits under `DRIZZLE_PAN_HMAC_KEY` (the variable's raw bytes, 32 raw bytes stored and published) plus the last four; a replayed issue never has the number; idempotency keys get a scope; account, card and agent events with the card's whole state | Accepted | An encrypted number so a replay can return it; hex for the HMAC; a customer prefix on the key; defaults in `policy` | `card-auth` and `pour` compute the same bytes; no number is ever stored; `policy` builds its spender from one event |
| 0043 | Agent create keyed by account and `external_ref` (a committed pending row, then one locked transaction for the ledger account, card, allocation and activation); no-change patches write no event; closing is a job, built in M2 (amends 0032, which put it after M2) | Accepted | One transaction with no pending row; a commit per step; an `Idempotency-Key` header; closing in the request; the closing job after M2; a key on `PATCH` and `DELETE` | A crash is finished by the next request; one event however many racers |
| 0044 | `platform/inbox` and a consumer loop with a dead-letter topic; `policy` builds spenders from card and agent events alone and frees reservations from `hold.released`, which gains an `increment_key` so a voided increment names its own reservation (amends 0029) | Accepted (picked on Denton's delegation, confirmation pending) | Matching the event to a row by amount; reconciling to `remaining_held_minor`; card-auth calling `policy.Release` only when no hold was released; defaults in `policy`; no dead letter | Two release routes, one effect; the key format `inc:<lifecycle_id>:<DE11>` is a contract with task 2.8 |
| 0045 | `policy.Authorize`: the rule order of the spec (card status 62 before expiry 54), one transaction with an advisory lock on (lifecycle ID, stan) as the idempotency claim, the daily limit as one conditional upsert, the lock order against `Release` and the event route, `Release` keyed by (lifecycle ID, stan), card expiry through the end of the month in UTC, and a known leak when a `Release` overtakes its `Authorize` | Accepted (picked on Denton's delegation, confirmation pending) | Insert the decision first as the claim; a serializable retry loop; locking the spender row; the plan's rule order | A concurrent duplicate returns the stored decision; no deadlock with `Release` or `hold.released`; a stuck-reservation gauge reports the leak |
| 0046 | ISO 8583 transport on `moov-io/iso8583-connection` v0.9.0 (v0.9.1 and later need Go 1.26), wrapped in `platform/iso8583` so services never import it: strict reader and writer, a reply matched by class, DE32, DE11 and DE7, an unparseable request answered with `30` (extends 0030: the code-30 reply applies to every request type), helpers for DE62, DE90, DE95 and DE42 | Accepted (picked on Denton's delegation, confirmation pending) | A hand-written framing loop; v0.9.2; the library's default reader and request ID; each service importing the library | One connection carries many messages in flight; identical requests must not overlap; a bad frame never closes the connection |
| 0047 | `card-auth`: one `auth_messages` row per message as claim, state and stored reply (`in_flight`, `done`, `void_pending`, `voided`); a live duplicate waits and is never answered 91; any failure that is not a typed ledger refusal marks `void_pending` before 91 goes out and a void loop releases hold then reservation; a reversal runs under a per-lifecycle lock, releases total minus DE95's new total, and sends no reply when it cannot finish | Accepted (picked on Denton's delegation, confirmation pending) | A lifecycle table for the running total; answering 91 to a live duplicate; sweeping stale `in_flight` rows; holding the claim row locked across the calls | The running total is exact under the lock; the network never holds a 91 for an approved hold; a crash at any step is resolved by a retry or the loop |
| 0048 | `network-sim` control API on plain `net/http` (port 8091), five named scenarios on caller-prepared cards (the simulator never calls Drizzle), lifecycle IDs and STANs from Postgres sequences, an idempotency claim committed on its own so no transaction spans the send, a forced timeout that sends the 0100 and a reversal together, test funding by an `adjustment` in `test/fund`, and `make test-e2e` running the five services as host processes against Postgres, Kafka and Connect (no images) | Accepted (picked on Denton's delegation) | Images and Compose entries; in-process services; a held transaction for the claim; a tiny send deadline; the simulator creating cards; a Kafka canary for the policy wait | Real services, no new containers, a race that does not depend on timing; the policy wait is an unfunded probe tap, which cannot leave a hold |
| 0049 | The ledger calls `otel.Setup` so a trace holds its spans; the trace tests live in `test/e2e` and find the trace by the `lifecycle_id` span attribute, independent of the event's `traceparent` they then compare it with; the load generator is `POST /v1/load` on `network-sim` (open loop, timing only the 0100 to 0110 wait); `make load` gates on p99 at or under 100 ms, p50 at or under 25 ms, zero errors and declines, a generator that kept its schedule, and the ledger's own invariant metrics, with traces sampled at 1% | Accepted (picked on Denton's delegation) | The trace tests in `test/stack`; finding the trace from the event header alone; timing the whole HTTP call; a closed-loop generator; gating on `card-auth`'s histogram through Prometheus; few cards; full tracing under load; a separate load binary | Upper-bound latency, so a pass here is a pass at `card-auth`; the claim window for `/v1/load` is the ordinary five minutes plus the longest run; Prometheus reaching the host ledger is unverified |
| 0050 | `network-sim` serves the acquirer API on the control API's listener: checks run 401, then 400, then 403 before any claim; the scope is (merchant, operation); a decline is a 200 and an issuer timeout a stored 200 with code 91; a token is spent by one conditional update in the transaction that stores the 0100, so a refused token sends no card message; a reversal with no 0410 is a 503 and not stored; merchant keys are SHA-256 hashes set at start-up from `DRIZZLE_NETWORK_SIM_MERCHANT_KEYS`; the shared claim logic now makes a different body wait for an in-flight claim and answers 409 only against a stored reply | Accepted (picked on Denton's delegation) | A second listener; a stored 503; spending the token after the send; bcrypt for the keys; clamping a token's expiry; a 409 against an in-flight claim | A crash between the token's spend and its stored reply, or a delivery error after the spend, leaves the token spent; no 429 and no `traceparent` on the card leg; a text-only contract change (the traceparent wording, no schema, path, status or error-code change), so Shop3 re-copies the YAML |
| 0051 | `accounts-api` API clients (client ID plus a random secret kept as a SHA-256), a client-credentials token with `client_id` and `scope` claims, a guard allow-list of client routes (403 elsewhere), client-scoped idempotency, `agents.created_by_client_id`, allocation and return posted inside the request's transaction under a ledger key naming the sender and a SHA-256 digest of the request key, card replacement through a version-bumped `agent.updated`, agent lists and agent transactions | Accepted (picked on Denton's delegation) | Fine-grained scopes; a slow hash for client secrets; a refresh token; ledger keys from the bare request key; a new card event for a replaced card | A replaced card's old number no longer resolves in `policy`, so a late clearing for it needs M3's answer; a retry whose ledger posting differs from its request is a 409 idempotency_conflict; the client list is unpaged; no secret rotation route |
| 0056 | `drizzlectl fund` posts a ledger `adjustment` (debit `bank_cash`, credit the customer) keyed `fund:<key>`, with a reason and an author in the reference, over the ledger's gRPC; the helper moves from `test/fund` to `apps/drizzlectl/fund`; amends 0032 | Accepted (Denton, sprint 2 planning) | Keep funding test-only; an admin funding endpoint on `accounts-api` | A person can fund a demo account; no public money endpoint; anyone who can reach the ledger port can fund, fine on `127.0.0.1` only |
| 0058 | `apps/dashboard` serves bare-bones pages with `templ` and htmx 2.0.11 (vendored, embedded), polling every 2 seconds and reading only `accounts-api`; `templ` v0.3.1020 in `go.mod` and `make tools` | Accepted (Denton, sprint 2 planning) | No dashboard; a single-page app; `html/template` with a meta refresh; a Kafka consumer and live timeline now | Something to watch during a demo for little code; polling is wasteful beyond a demo; nothing `accounts-api` does not expose can be shown; one pinned `templ` shared with Allowance and Shop3 |
| 0063 | `network-sim` clearing: a one-row business date seeded from its clock and moved only by a close; captures, refunds and force-posts queue records keyed by their request, so a rerun returns the record it made; `POST /v1/days/close` (optional `business_date`, so a retry cannot close the next day) cuts one JSON Lines file per date, whose trailer `sha256` covers every earlier line with its newline; faults corrupt the copy served, not the stored file; refunds carry no interchange; DE15 on the 0100 only, and `card-auth` expires a hold at the end of the DE15 date plus its life, so a hold placed on D expires at the close of D+7 | Accepted (Denton, sprint 2 planning; details by the implementer) | Number records at the cut; a file built per request; faults applied at the cut; interchange on refunds; counting the placing day as day one of the hold | One date row serialises every queued record, fine for a simulator; tests that expect expiry after seven closes must close eight; the DE15 year is right only within half a year of the real clock |
| 0077 | Sub-accounts, not agents, in Drizzle's public contract: routes `/v1/accounts/{id}/sub-accounts` and `/v1/sub-accounts/{id}`, scope `sub-accounts`, `external_ref` becomes `reference`, events `subaccount.created` and `subaccount.updated` on `drizzle.subaccount.v1`, the dashboard's Sub-accounts tab and `drizzlectl sub-account create`; the ledger's posting types and account codes keep their stored names and `accounts-api` translates the types; `accounts-api` renames its tables by migration; no aliases | Accepted (Denton, sprint 3) | Relabel the docs and the dashboard only; drop `name` and `external_ref`; rename the ledger's posting types | The agent is Allowance's, and the contract now says so; a breaking change Allowance follows in the same sprint; the ledger's stored names still say agent |

### 4b. Product and design decisions from the spec

These come from the private spec and have no ADR yet unless noted. Each needs one before the task that depends on it. Statuses are as the spec records them.

| Decision | Status | Option not picked | Why |
| --- | --- | --- | --- |
| Outside side effects: write the intent first, key it from the cause, look before acting, use a single-use effect, reconciliation as the safety net | Decided | Temporal retries plus reconciliation only | A database rollback cannot undo a chain transfer |
| Names: Drizzle is the authorization path, Pour is clearing and settlement | Decided | Other names | Many small drops in real time, one pour at day end |
| Scope: Drizzle and Pour only; Allowance and shop3 have their own repos | Decided | One document for everything | Keeps v1 finishable |
| Demo surface: a web dashboard and the `drizzlectl` CLI | Decided | CLI only; web only | The CLI scripts scenarios; the dashboard makes the video readable |
| Card lifecycle depth: tips, incrementals, partial and multiple clearings, force posts, expiry, reversals, refunds | Decided | Core only; adding chargebacks | The cases interviewers probe |
| Event format: protobuf managed by Buf, no schema registry | Decided | A registry; JSON events | `buf breaking` does the registry's job |
| Public API auth: a self-issued JWT with a 15-minute life | Decided | API keys; Keycloak | Enough for a demo |
| Testing bar: six test layers plus "every bug gets a failing test before its fix" | Decided | Unit and end-to-end only | Proves the ledger |
| Agent funds: a ledger sub-account per agent, funded by `agent_allocate` and `agent_return` postings | Decided (ADR to write) | A budget counter in `policy` | The ledger itself caps an agent |
| Integrator access: API clients (client ID and secret, scopes, exchanged for a 15-minute JWT) | Decided (ADR to write) | An OAuth connect flow now; long-lived keys | A gateway never holds the customer's password |
| Outside merchants: an acquirer API on `network-sim` with one-time payment tokens | Decided (ADR to write) | A separate acquirer simulator | shop3 can be a real outside merchant |
| Deposit model: one deposit address per customer, gasless sweep to the treasury (EIP-3009) | Proposed | One treasury address matched to a sender wallet | How custodial platforms attribute deposits |
| Money units: USD cents as `int64`, USDC at 1:1, USD only | Proposed | A multi-currency ledger | Simplest correct ledger |
| Business day: `network-sim` owns it; close on demand and on a schedule | Proposed | Wall-clock midnight UTC | On-demand close keeps demos short |
| Clearing delivery: `pour` pulls a JSON Lines file with control totals over HTTP | Proposed | A file drop; fixed-width format | A pull is a retriable activity |
| Match key: the lifecycle ID in DE62 inside Drizzle's own ISO 8583 profile | Decided (ADR 0030) | Match on card, amount and approval code | Ambiguous for repeat purchases and incrementals |
| Interchange: a flat rate set by `network-sim` | Proposed | Ignore interchange | Shows how an issuer earns |
| Dashboard: Go, `templ`, htmx and server-sent events | Proposed | React with Vite | One language |
| Chain per environment: Anvil and a mock token for dev and CI; Base Sepolia and testnet USDC for demos | Proposed | Base Sepolia everywhere | Deterministic tests |
| Limit and funds checks: `policy` reserves the limit; the ledger checks funds inside the hold statement | Decided (ADR 0029) | `policy` reads the balance, then holds | Closes the gap between check and hold |
| Unusable nonces: a refused transfer is cancelled by a zero-value self-transfer on the same nonce | Proposed | Allocate the nonce at submit time | A skipped nonce blocks the address |
| Day-close reruns: reuse policy that allows a rerun only after a failure | Proposed | A versioned workflow ID | Temporal otherwise blocks a corrected rerun |
| Card numbers in clearing files: stored as HMACs; the file's hash is taken first on the raw bytes | Proposed | Store synthetic numbers and carve out the rule | Keeps "no card numbers stored" true |
| Force-post card resolution: `policy.ResolveCard` maps a card HMAC to accounts | Proposed | A card read model inside `pour` | `policy` already holds the card read model |
| Operator actions: `drizzlectl` and the dashboard call ops gRPC on `pour` and `recon`; funding is the exception until `treasury` and `bank-sim` exist: `drizzlectl fund` posts to the ledger directly (ADR 0056) | Proposed | Ops endpoints on `accounts-api` | The public API stays a cardholder API |
| Agent identity: an agent is a sub-account, a spender and a card, with no credential of its own | Proposed | One key per agent | One secret per owner |
| On-chain agent payments: not in Drizzle v1 | Proposed | An `x402` service paying from the treasury | Drizzle never signs for an agent |
| Shared proto types: `Reason` and `Money` move to `drizzle.common.v1` first; two new reasons added | Decided (ADR 0028) | Keep them in `ledger.proto` | `buf breaking` makes a later move worse |

## 5. M2 (authorization) decisions, 2026-12-04

Made in the M2 design interview. Nothing is built yet. "Owner" rows were chosen by the owner; "Picked for the owner" rows were chosen on the owner's behalf under the `pickforme` rule and confirmed by the owner the same day. ADRs: rows 1 and 11 are 0027 (and 0021 to 0023 accepted); row 2 is 0028; rows 3, 6, 7, 8, 13 and 14 are 0029; rows 5, 15 and 20 are 0030; rows 10 and 16 are 0031; rows 4, 9 and 17 are 0032; row 18 is 0033; row 19 is 0034. Row 12 (build order) and the "named scenarios only" part of row 20 live in the M2 plan.

| # | Decision | Who / status | Options not picked | Why | Cost to change |
| --- | --- | --- | --- | --- | --- |
| 1 | Build the agent funding postings (`agent_allocate`, `agent_return`) in the ledger now | Owner, decided | Defer until Allowance needs them | `policy` can model agents against real postings | Low |
| 2 | Move `Reason` and `Money` to `drizzle.common.v1` as the first M2 PR | Owner, decided | Leave in the ledger package | `buf breaking` makes a later move a breaking change | Medium later |
| 3 | `policy` reserves the daily limit; the ledger checks funds in the hold statement | Owner, decided | `policy` reads the balance, then holds (two taps can both pass) | Each check is atomic where its data lives (INV-4) | High |
| 4 | All agent hooks inside M2 (spender kind, allowed merchants, expiry, usage date, merchant fields, acquirer API, agent OpenAPI) | Owner, decided | Core first, agent last; split | Fewer later migrations | Medium |
| 5 | The lifecycle ID rides in DE62 | Owner, decided | Match on card, amount and approval code | Unambiguous matching in M3 | High |
| 6 | Each limit reservation moves `reserved` to `released` once, from either path; release keyed by lifecycle ID and DE11 | Owner, decided | Event path only; direct call only | Releasing twice is harmless | Medium |
| 7 | A reservation orphaned by a crash is accepted as a known, bounded leak, with a stuck-reservation gauge | Owner, decided (record it) | A sweeper job in `policy` | The damage is one card for one UTC day; revisit in the M7 chaos suite | Low |
| 8 | Default limits at card issue: $500 per transaction, $2,000 per day | Owner, decided | Tight defaults | Test funds; lets the concurrency scenario pass | Low |
| 9 | A test-only helper funds accounts through the ledger's `adjustment` posting | Owner, decided (my reading of "agreed") | An admin funding endpoint | No production money endpoint to remove later | Low |
| 10 | The one-trace scenario starts in `card-auth` (three services) plus the event leg proven by a test consumer reading the `traceparent` header | Owner, decided | A private ISO field so the trace starts at `network-sim` | No invented network field | Low |
| 11 | ADRs 0021 to 0023 accepted; map Postgres deadlock `40P01` to `ABORTED` in the ledger, failing test first | Owner, decided | Amend the ADRs first | Costs nothing to revisit with a superseding ADR | Low |
| 12 | Build order: ledger fixes (agent postings, `40P01`); shared proto move and ADR flips; `accounts-api`; `platform/inbox` and `policy`; ISO 8583 helpers and `card-auth`; `network-sim` with scenarios and the trace; load test; acquirer API and agent contract. Agent fields in each first build | Picked for the owner; confirmed 2026-12-04 | A thin end-to-end slice with stand-ins | Every PR real and testable; ADR 0006 bans placeholders | Medium |
| 13 | A retry after a `91` timeout gets the stored `91` | Picked for the owner; confirmed 2026-12-04 | Run it again | Same request, same answer; no race with the void loop | Low |
| 14 | `card-auth` records each message's amount and computes the release for a partial reversal | Picked for the owner; confirmed 2026-12-04 | A "set total" option in the ledger | The merged ledger API stays unchanged | Medium |
| 15 | Sign-on and echo messages get `00`; sign-on is not required (marked as a deliberate shortcut) | Picked for the owner; confirmed 2026-12-04 | Require sign-on | No demo value for the added state | Low |
| 16 | `card.created` carries the account IDs itself; agent cards publish only agent events | Picked for the owner; confirmed 2026-12-04 | Park and retry in `policy`'s inbox | No waiting across topics; events can only be added to | Low |
| 17 | `accounts-api` gets a minimal real create, freeze and close agent path in M2 | Picked for the owner; confirmed 2026-12-04 | A test fixture publishing `agent.created` | The agent-rules scenario proves the real path | Low |
| 18 | `network-sim` gets its own `network_sim` database; synthetic card numbers stay in the clear there under a recorded exception | Picked for the owner; confirmed 2026-12-04 | Memory or a file; hashed numbers | Crash-safe; the sim must build real messages | Medium |
| 19 | `golang-jwt/jwt/v5` (HS256) and argon2id; one ADR; adding the dependencies needs the owner's approval first | Picked for the owner; confirmed 2026-12-04 | Standard library only; bcrypt | A library beats hand-rolled signing | Low |
| 20 | An unparseable `0400` gets code `30`, a parseable one `00`; merchant IDs (DE42) compared trimmed; only the named scenarios in `network-sim` | Picked for the owner; confirmed 2026-12-04 | Always `00`; exact match; extra scenarios | The spec contradicts itself; padding is noise | Low |

## 6. Open questions and pending decisions

- M2 plan approved and amended (2.1b, 2.2a); the three repos are developed in parallel from 2026-12-04, Drizzle's heavy Compose checks one at a time.
- The spec's remaining Proposed decisions (section 4b) each need a yes and an ADR before the task that uses them.
- Hosted demo: open sign-up or one shared account that resets nightly? Demo domain? Start date and hours per week.
- Whether the architecture notes should move from the old service name `settlement` to `pour`.
- A deposit that is not a whole number of cents needs a rounding rule in `treasury` (the spec is silent).
- Prometheus does not yet scrape the ledger's invariant job on `:9102` and there is no alert.
- Outbox rows from the ledger leave `traceparent` empty; M2 services must set it for the trace to cross Kafka.

## 7. Known stale documents (fix when touched)

Found during the 2026-12-04 review; none is a code bug.
- `README.md` still says "repository skeleton, no service code yet" and says `policy` and the ledger consume outbox events (the ledger consumes none, ADR 0019).
- `platform/README.md` lists `outbox` and `kafka` as planned; both exist.
- ADRs 0006 and 0009 say the module has no Go packages and `go vet` fails; no longer true.
- ADR 0014 says no database has an `outbox` table until M1; the ledger now does.
- `docs/ledger-design.md` calls the design "agreed" while the M1 plan says "proposed"; `docs/m1-ledger-plan.md` and `ROADMAP.md` still show M1 steps unticked.
- `docs/deps.md` lacks the `rapid` row.
- The spec file is now `docs/drizzle-and-pour_spec.md` (the `.gitignore` edit that renames it is in the CI pull request); `CLAUDE.md` still says `docs/spec.md`.

## 8. Risks

- Eleven binaries is a lot; the end of M5 is the interview-ready point, and the scope-cut list in the spec says what to drop first.
- Debezium with raw protobuf bytes, SoftHSM on ARM, and the 12 GB memory budget were the early technical risks; the M0 spikes retired them.
- Faucet limits keep the testnet treasury float small; Base Sepolia outages stall settlement (RPC URL is configuration; the local chain is a full fallback).
- AI-written code the author cannot explain: every pull request is read before merge, and each task ends with a walkthrough.
- Three repos compete for time with this one.

## 9. How a decision is recorded

1. Interview or decide; for a choice with more than one reasonable option, list the options with pros and cons first (or run `pickforme`, which reports options, the pick and why, and waits for confirmation).
2. After confirmation, write the ADR (`docs/adr/NNNN-title.md`: context, options considered, decision, consequences) and add or update its row in section 4 or 5.
3. If it changes a boundary or flow, update section 3 and the diagram in `README.md` or `docs/architecture.md`.
4. Add a changelog line.

## 10. Changelog

| Date | Change |
| --- | --- |
| 2026-12-04 | File created from the ADRs (0001 to 0026), the private spec, the M0 and M1 results and the M2 design interview. |
| 2026-12-04 | M2 decisions confirmed; ADRs 0027 to 0034 written; ADRs 0021 to 0023 accepted; section 4b statuses updated. |
| 2026-12-04 | Sprint decisions (pickforme, confirmed): ADRs 0035 and 0036; 0037 planned for task 2.1b; M2 plan amended. |
| 2026-12-05 | Task 2.1b: ADR 0037 accepted; hold_events.voids_key and a partial unique index make the ledger void each increment once. |
| 2026-12-05 | Task 2.2: `Reason` and `Money` moved to `drizzle.common.v1` (ADR 0028); `REASON_MERCHANT_NOT_ALLOWED` (14) and `REASON_SPENDER_EXPIRED` (15) added. |
| 2026-12-05 | Task 2.3: ADRs 0039 to 0041; `accounts-api` serves sign-up, login, account and activity over REST; the ledger list RPCs gain account, order and status filters. |
| 2026-12-05 | Task 2.4: ADRs 0042 and 0043; `accounts-api` issues cards, creates, changes and closes agents, and publishes account, card and agent events through its own connector; `platform/pan` and `outbox.Enveloped` added. |
| 2026-12-05 | Task 2.5: ADR 0044; `platform/inbox`, a consumer loop with a dead-letter topic, and `policy` as a consumer-only service with its read model and reservation ledger; `hold.released` gains `increment_key`. |
| 2026-12-06 | Sprint 2 task C2: ADR 0056 row added, `test/fund` moved to `apps/drizzlectl/fund`, `drizzlectl` v0 described; rows for ADRs 0057 to 0059 (other sprint-2 tasks) are still missing. |
| 2026-12-06 | Sprint 2 task C5: `dashboard` v0 described and ADR 0058 row added. |
| 2026-12-06 | Sprint 2 task 3.1: `network-sim` clearing described and ADR 0063 row added; `platform/clock.EndOfDate` is the one end-of-date instant for hold expiry and the day's cut-off. |
| 2026-12-06 | Sprint 3 task R.1: ADR 0077 row added; sections 1 and 3 say sub-account where they meant Drizzle's sub-wallet (routes, scope, events, dashboard, `drizzlectl`). |
| 2026-12-07 | Sprint 4 task T.1: section 3 gains the browser tokenizer (flow 4, the payer's browser as a `network-sim` caller, `merchants.allowed_origins`). |

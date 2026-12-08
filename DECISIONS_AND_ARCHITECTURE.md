# Drizzle and Pour: decisions and architecture

> **KEEP THIS FILE IN SYNC.** Update it in the same change as the thing it describes:
> - a new or changed ADR: add or edit its row in the decision log (section 4a);
> - code that changes a service boundary, flow or schema: edit section 3 and the matching diagram in `README.md` or `docs/architecture.md` (ADR 0005);
> - a decision settled, or a new open question: move it between sections 4 and 5;
> - every edit: add a line to the changelog (section 8).
>
> If a decision here and an ADR disagree, the ADR wins and this file is wrong: fix it. Never change a recorded decision silently: supersede it with a new ADR and mark the old row as superseded.
>
> Per ADR 0003 this file cites no spec section numbers and none of the spec's decision, requirement or scenario IDs. `INV-` IDs are fine (listed in `AGENTS.md`).

Last updated: 2026-12-07. The state below is the state of the code on `dev` at that date.

## 1. The ecosystem

Three portfolio projects work together as one set of services:

| Project | Role | Repo |
| --- | --- | --- |
| **Drizzle and Pour** (this repo) | Card issuer processor: real-time authorization (Drizzle), clearing, USDC settlement and treasury (Pour) | `drizzle-and-pour` |
| **Allowance** | Spending gateway for AI agents: each agent gets its own USDC wallet for x402 sellers, and connecting a card issuer adds a card (Drizzle is the first issuer) | `allowance` |
| **Shop3** | A storefront for AI agents: sells goods in USD by card through ACP-shaped checkout sessions, and NFTs in USDC over x402 | `shop3` |

The diagram of the three projects and their calls is in [docs/architecture.md](docs/architecture.md#ecosystem).

Who calls whom: Allowance calls Drizzle's sub-account API on `accounts-api` (client credentials, ADR 0051) and pays sellers at Shop3. Shop3 charges cards through Drizzle's acquirer API on `network-sim` (ADR 0050). A payer's browser posts the card straight to `network-sim` for a one-time payment token, so the card number never reaches the merchant (ADR 0087). Drizzle never calls Allowance or Shop3.

Scope: testnet only, with no real clients. Security is held to the standard of the money paths (the ledger's checks, idempotency, mutual TLS to the signer); small edge cases are left open where they do not change the money.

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
- **Invariant (INV-n):** a property that must always hold, tested continuously (section 3).

## 3. Architecture

**Idea.** A card issuer processor whose money moves as stablecoin. Drizzle answers "approve or decline" in real time (target under 100 ms at p99; `make load` gates on it). Pour does the slow work at day end: clearing, settlement, treasury and reconciliation.

**Components** (one Go module, one gRPC and protobuf contract set, one Postgres database and role per service; the layout is in ADR 0001 and the README):

| Component | Does |
| --- | --- |
| `network-sim` | Plays the merchant, the acquirer and the card network: sends ISO 8583 to `card-auth`, owns the business date and writes the clearing files, and serves the acquirer API for outside merchants (ADR 0048, 0050, 0059, 0063). |
| `card-auth` | Takes `0100`, `0400` and `0800` messages on TCP 8583, dedupes them, asks `policy`, places the hold in `ledger`, and answers within 80 ms. A late decision gets code 91 and the hold is voided (ADR 0047). |
| `policy` | Card and sub-account controls: status, expiry, category and merchant rules, per-transaction and daily limits. Owns the limit counters and the reservations, and returns the ledger account (ADR 0029, 0044, 0045). |
| `accounts-api` | Public REST (chi, OpenAPI): customers, accounts, cards, sub-accounts, API clients and JWTs, and the bank webhook. Publishes account, card, subaccount and bank events (ADR 0039, 0051, 0077, 0089). |
| `ledger` | Double-entry source of truth: accounts, balances, holds, postings, trial balance and the invariant check. Enforces INV-1, INV-3 and INV-4 in the database (ADR 0017 to 0023). |
| `pour` | The `DailyClose` Temporal workflow: fetch the clearing file, post each record, expire holds, compute the net, settle, and reconcile (ADR 0060, 0064 to 0066, 0074). |
| `treasury` | Deposit addresses and the chain scan, sweeps, liquidity, the settlement and ramp transfers, and the nonces. Asks `signer` to sign (ADR 0019, 0072, 0073, 0091). |
| `signer` | Holds keys in SoftHSM2 behind PKCS#11. Signs only for `treasury`, over mutual TLS, and only to allow-listed addresses (ADR 0073, 0083). |
| `recon` | Matches the ledger, the clearing file, the settlement advice, the chain and the bank, with an exception queue (ADR 0075, 0092). |
| `bank-sim` | Plays the bank for the USD account mode: ACH transfers, returns and debits, with signed webhooks to `accounts-api` (ADR 0089). |

Other pieces: the dashboard (`apps/dashboard`, the customer pages and the ops view) and the `drizzlectl` CLI (`apps/drizzlectl`), a mock USDC contract (Foundry, ADR 0070), and the shared `platform/` packages (no business rules, ADR 0024).

**Events.** Services write events to their own outbox tables, Debezium streams them to Kafka, and consumers keep an inbox. Three services consume events today: `policy`, `accounts-api` and `recon`. The topics and the connectors are in [docs/architecture.md](docs/architecture.md#events).

**Flows.** The tap and the day close are in the README, as sequence diagrams. In prose:
- *Tap:* `network-sim` sends `0100` to `card-auth`, which dedupes the message, asks `policy` to authorize (rules and daily limit), places the hold in `ledger` (the funds check runs in the same statement), stores the reply and its event in one transaction, and answers `0110`.
- *Day close:* the business day is cut at `network-sim`, `pour` posts each clearing record once against its hold (key from the file and sequence), expires the holds still open, computes the net, and pays one USDC transfer through `treasury` and `signer` when the net is positive. `recon` then checks the day. A blocked day waits for an operator (ADR 0080 to 0082).
- *Deposits:* each customer has a deposit address. `treasury` scans the chain and posts deposits and sweeps into `ledger` by gRPC, with keys built from the transaction hash and log index (ADR 0072).
- *Browser payment:* the payer's browser runs a CORS preflight, posts the card to `network-sim`, which checks the origin against the merchant's allowed origins, and returns a one-time token. The merchant's server sends only the token to the acquirer API (ADR 0087).

**Invariants** (tested, never weakened):

| ID | Meaning |
| --- | --- |
| INV-1 | Every ledger transaction balances. |
| INV-2 | The trial balance across all accounts is zero. |
| INV-3 | Entries are append-only; a mistake is fixed by a new reversing transaction. |
| INV-4 | The authorization path never takes available funds below zero; only clearing and ACH returns can. |
| INV-5 | The same idempotency key gives the same result and at most one effect, in every service. |
| INV-6 | A hold ends in exactly one final state (captured, reversed or expired); captured amounts post exactly once. |
| INV-7 | At most one on-chain transfer per transfer intent, and at most one confirmed settlement transfer per business day. |
| INV-8 | Customer liabilities are at or below USDC plus bank funds plus funds in transit. |
| INV-9 | Ledger asset balances equal chain and bank after each reconciliation, or an exception explains the gap. |

**Stack.** Go, PostgreSQL 18, gRPC with Buf, Kafka with a Debezium outbox, Temporal, `moov-io/iso8583`, `go-ethereum` with Anvil, SoftHSM2, OpenTelemetry with Tempo, Prometheus and Grafana, `templ` and htmx for the dashboard, and Playwright for the browser tests. Money is `int64` minor units with an ISO 4217 code and no floats. USDC is held 1:1 with USD cents: a cent is 10,000 USDC base units, which have 6 decimals. The full list of libraries is in `go.mod` and ADR 0007.

**Current state (2026-12-07).**
- Built and run end to end on a local chain (Anvil) and the simulated network and bank: the ledger; authorization; clearing and the day close; treasury, deposits, sweeps and settlement; reconciliation with the bank leg; the USD account mode with ACH and the ramp; interchange (rule table, with refund take-backs); sub-accounts with their own card range; the browser payment route; the ops view; the dashboard; `drizzlectl`.
- Tests: unit and integration tests per package, end-to-end scenarios, chaos tests that kill treasury, the ledger and pour, Playwright UI tests, a latency gate under load, and the Kubernetes manifest checks.
- Hosting: a k3s overlay for one node and a Compose fallback behind Caddy (ADR 0084, 0103, 0105). Not yet run: the k3d check, the VM install, Let's Encrypt and a Base Sepolia settlement.
- Not built: on-chain agent payments (no `x402` service in this repo); Kafka consumers beyond the three above; live dashboard updates (the dashboard polls every 2 seconds, ADR 0058).

## 4. Decision log

Status: **Accepted** (an ADR exists), **Superseded** (an ADR replaced it), **Proposed** (no ADR yet; needs a yes or a change).

### 4a. Recorded decisions (ADRs)

Every ADR in `docs/adr/` has a row. The index that groups them by topic is [docs/adr/README.md](docs/adr/README.md). Cite an ADR from outside this repo as "drizzle ADR NNNN", since the other repos have their own numbers.

| ADR | Decision | Status | Option not picked | Why |
| --- | --- | --- | --- | --- |
| 0001 | Service-centric monorepo layout (`services/`, `sims/`, `apps/`; `proto/`, `gen/`, `platform/` at the root), one Go module | Accepted | A Go workspace with a module per service | The whole system is visible in one place; one CI run |
| 0002 | Apache-2.0 | Accepted | MIT | Patent grant |
| 0003 | The design spec stays private; committed files stand alone | Accepted | Commit the spec | Keeps the repo readable without a private file |
| 0004 | Git hooks stay local | Accepted | Commit `lefthook.yml` | Personal tooling is not the product |
| 0005 | Diagram homes: README (overview and the two flows) and `docs/architecture.md` (the rest) | Accepted | README only | One place per diagram, updated with the change |
| 0006 | No placeholder binaries: `cmd/<name>/` holds only `.gitkeep` until its milestone | Accepted | Empty `main()` stubs | No code that does nothing |
| 0007 | Fixed library list (pgx and sqlc, goose, grpc-go and Buf, franz-go, Temporal, moov iso8583, go-ethereum, miekg/pkcs11, OpenTelemetry, rapid, testcontainers); anything else needs an ADR | Accepted | GORM, Sarama, crypto11 | Typed SQL without an ORM; pure-Go Kafka client |
| 0008 | Grafana Tempo as trace store | Accepted | Jaeger | Fits the Grafana stack |
| 0009 | `golangci-lint` v2 with a conservative set plus `go vet` | Accepted | `go vet` only; every linter | Useful signal without noise |
| 0010 | Tools pinned in `./bin` by `make tools` | Accepted | `go tool` directives; global installs | Same versions for every agent and CI |
| 0011 | Import boundaries by depguard, one rule per component, plus a check that no component lacks a rule | Accepted | A Go test over `go list` | Fails at lint time, with a clear message |
| 0012 | `signer` image on debian-slim, cgo behind a `softhsm` build tag | Accepted | Distroless with copied libraries; alpine | SoftHSM needs OpenSSL; the default build stays pure Go |
| 0013 | Postgres 18.7 on Debian, one server, eight databases, logical WAL | Accepted | Postgres 19, alpine, floating tags | `uuidv7()` needs 18; pinned for reproducibility |
| 0014 | Outbox through Debezium to Kafka (Kafka 4.3.2, Debezium 3.7.1) | Accepted | A polling relay | Real change-data-capture |
| 0015 | Anvil v1.10.1 and a Debian SoftHSM test image | Accepted | Local Foundry install; floating tags | Reproducible chain and HSM tests |
| 0016 | Temporal (SQL visibility on the shared Postgres), OTel Collector, Prometheus, Tempo, Grafana | Accepted | Elasticsearch; a separate Postgres | Fits the 12 GB budget |
| 0017 | Ledger design: immutable entries plus one stored balance per account, invariants enforced in the database | Accepted | Balance triggers; `SERIALIZABLE` writes | Correct under concurrency without retries everywhere |
| 0018 | A void with no hold leaves a tombstone; an increment's void releases only its own amount; expiry takes `as_of` from the caller | Accepted | Voiding by lifecycle ID (frees the whole hold) | Closes the race where a void overtakes a slow hold |
| 0019 | `treasury` posts deposits and sweeps by gRPC; the ledger consumes no events | Accepted | The ledger consuming Kafka through an inbox | One pattern for every treasury posting; a simpler ledger |
| 0020 | An `adjustment` posting type, `as_of` balance reads, keyset paging | Accepted | A `reversal` type; offset paging | Smaller API; stable paging |
| 0021 | `CaptureHold` locks the hold, then balances (ascending ID), then inserts; `ledger_*` reference keys are reserved | Accepted | Claiming the idempotency key first | No deadlock between duplicate captures |
| 0022 | Ledger events are an `Envelope` wrapping an `Any`, written in the same transaction as the change | Accepted | A bare payload; triggers or Debezium on the tables | Versionable events; atomic with the change |
| 0023 | `as_of` means the transaction's creation time; reads are `REPEATABLE READ`, keyset-paged; the invariant job is a goroutine with its own metrics | Accepted | An always-on trigger; adding a Prometheus client | No new dependency; simple |
| 0024 | Platform package scope: `otel` built early; `inbox` built with its first consumer; `ids` and `config` dropped | Accepted | Build all four now; a hand-written interceptor | Build nothing without a user |
| 0025 | CI pipeline (four jobs plus a `fix`-label check; actions pinned by commit) | Superseded by 0026 (triggers only) | Run steps by hand | Repeatable checks |
| 0026 | CI runs only on release pull requests into `main` | Accepted | CI on every pull request | Solo project; local checks already run per task |
| 0027 | Agent funding postings (`agent_allocate`, `agent_return`) and agent sub-accounts in the ledger; Postgres deadlock and serialization failures map to `ABORTED` | Accepted | Defer agent postings; a budget counter in `policy`; leave deadlocks as `Internal` | `policy` can model agents against real postings; callers can tell a retryable failure |
| 0028 | `Reason` and `Money` move to `drizzle.common.v1`; two new reasons | Accepted | Leave in the ledger package; duplicate per service | `buf breaking` makes a later move worse |
| 0029 | Authorization: `policy` reserves the limit, the ledger checks funds inside the hold; reservation state machine; bounded orphan leak accepted; default limits $500 and $2,000; stored `91` replayed; `card-auth` computes partial-reversal releases | Accepted | Read balance then hold; event-only or call-only release; a sweeper now; tight defaults; re-run after `91`; a "set total" ledger option | Atomic checks where the data lives (INV-4); idempotent releases |
| 0030 | ISO 8583 conventions: lifecycle ID in DE62; sign-on answered but not required; unparseable `0400` gets `30`; merchant IDs compared trimmed | Accepted | Match on card, amount and approval code; require sign-on; always `00`; compare with padding | Unambiguous matching; no state with no demo value |
| 0031 | Self-contained `card.created`; agent cards publish only agent events; a trace starts in `card-auth` and the event leg is proven by a test consumer | Accepted | Park and retry in the inbox; a private ISO field for the trace | No cross-topic waiting; no invented network field |
| 0032 | All agent hooks inside M2 with a minimal real agent path in `accounts-api`; tests fund accounts through a test-only helper | Accepted | Core first; a fixture instead of a real path; an admin funding endpoint | Real path proven; no production money endpoint |
| 0033 | `network-sim` owns a `network_sim` database and holds synthetic card numbers in the clear (recorded exception) | Accepted | Memory or a file; hashed numbers | Crash safety; the sim must build real messages |
| 0034 | `golang-jwt/jwt/v5` (HS256 only) and argon2id for `accounts-api`; adding the modules needs separate approval | Accepted | Standard library only; bcrypt; `lestrrat-go/jwx` | A library beats hand-rolled signing |
| 0035 | The acquirer API contract (`network-sim`'s merchant-facing OpenAPI file, all five operations) lands first as a contract-only pull request; Shop3 keeps a copy; the same contract test runs on both sides | Accepted | Shop3 drafts it; Shop3 builds its mock without it | Drizzle owns what it serves; Shop3's mock starts from the real file |
| 0036 | Whole-lifecycle tombstones stay on the seeded `suspense` account | Accepted | `account_id` on `ReleaseHoldRequest`; nullable `holds.account_id` | Works, tested, invisible to balances; the account is not always known at reversal time |
| 0037 | One void per increment, enforced in the ledger | Accepted | Rely on `card-auth` deriving the void key | A guarantee in the ledger, not a convention in its one caller |
| 0038 | Acquirer API conventions: OpenAPI 3.0.3, one error shape, declines as HTTP 200, timeout reply `91`, `YYMM` expiry; the contract is checked by a `kin-openapi` test and by `oapi-codegen` in `make lint` | Accepted | `oapi-codegen` alone; `libopenapi`; HTTP 402 for declines; a server URL in the file | A misspelt field or a stale example fails the build; no port is fixed early |
| 0039 | `accounts-api` REST: contract first, `oapi-codegen` models and chi routes only, deny-by-default auth guard, one `{"reason","message"}` error shape, the token decides the customer, argon2id and 15-minute HS256 tokens | Accepted | strict-server on Go 1.26; auth in the generated middleware; 403 for a foreign account | The module stays on Go 1.25; auth runs before parameter binding |
| 0040 | REST idempotency keys are claimed and stored in the request transaction; sign-up derives the account ID from the key so a retry reuses the ledger account | Accepted | A random ID with ledger call first; a pending row committed first | One transaction, no orphan ledger accounts, no recovery state |
| 0041 | The ledger's list RPCs gain `account_id`, `newest_first` and (holds) `status`; `accounts-api` shows active holds plus posted transactions newest first | Accepted | One merged stream with a compound cursor; filtering in `accounts-api` | Additive proto change; one cursor; no ledger reads outside the ledger |
| 0042 | Card numbers are 16 digits (prefix 999942, Luhn), stored only as `HMAC-SHA256` over the digits plus the last four; a replayed issue never has the number; idempotency keys get a scope; account, card and sub-account events with the card's whole state | Accepted (the single card prefix superseded in part by 0101) | An encrypted number so a replay can return it; hex for the HMAC; a customer prefix on the key; defaults in `policy` | `card-auth` and `pour` compute the same bytes; no number is ever stored |
| 0043 | Sub-account create keyed by account and `external_ref` (a committed pending row, then one locked transaction for the ledger account, card, allocation and activation); no-change patches write no event; closing is a job | Accepted | One transaction with no pending row; a commit per step; an `Idempotency-Key` header; closing in the request | A crash is finished by the next request; one event however many racers |
| 0044 | `platform/inbox` and a consumer loop with a dead-letter topic; `policy` builds spenders from card and sub-account events alone and frees reservations from `hold.released`, which gains an `increment_key` (amends 0029) | Accepted | Matching the event to a row by amount; reconciling to `remaining_held_minor`; defaults in `policy`; no dead letter | Two release routes, one effect |
| 0045 | `policy.Authorize`: the rule order (card status 62 before expiry 54), one transaction with an advisory lock on (lifecycle ID, stan) as the idempotency claim, the daily limit as one conditional upsert, the lock order against `Release` and the event route, `Release` keyed by (lifecycle ID, stan), card expiry through the end of the month in UTC, and a known leak when a `Release` overtakes its `Authorize` | Accepted | Insert the decision first as the claim; a serializable retry loop; locking the spender row | A concurrent duplicate returns the stored decision; no deadlock with `Release` or `hold.released` |
| 0046 | ISO 8583 transport on `moov-io/iso8583-connection` v0.9.0, wrapped in `platform/iso8583` so services never import it: strict reader and writer, a reply matched by class, DE32, DE11 and DE7, an unparseable request answered with `30`, helpers for DE62, DE90, DE95 and DE42 | Accepted | A hand-written framing loop; v0.9.2; the library's default reader; each service importing the library | One connection carries many messages in flight; a bad frame never closes the connection |
| 0047 | `card-auth`: one `auth_messages` row per message as claim, state and stored reply (`in_flight`, `done`, `void_pending`, `voided`); a live duplicate waits and is never answered 91; any failure that is not a typed ledger refusal marks `void_pending` before 91 goes out and a void loop releases hold then reservation; a reversal runs under a per-lifecycle lock | Accepted | A lifecycle table for the running total; answering 91 to a live duplicate; sweeping stale `in_flight` rows | The running total is exact under the lock; a crash at any step is resolved by a retry or the loop |
| 0048 | `network-sim` control API on plain `net/http` (port 8091), five named scenarios on caller-prepared cards (the simulator never calls Drizzle), lifecycle IDs and STANs from Postgres sequences, an idempotency claim committed on its own so no transaction spans the send, and `make test-e2e` running the services as host processes | Accepted | Images and Compose entries; in-process services; a held transaction for the claim; the simulator creating cards | Real services, no new containers, a race that does not depend on timing |
| 0049 | The ledger calls `otel.Setup` so a trace holds its spans; the trace tests live in `test/e2e`; the load generator is `POST /v1/load` on `network-sim` (open loop); `make load` gates on p99 at or under 100 ms, p50 at or under 25 ms, zero errors and declines, and the ledger's own invariant metrics | Accepted | The trace tests in `test/stack`; a closed-loop generator; gating on `card-auth`'s histogram through Prometheus; a separate load binary | Upper-bound latency, so a pass here is a pass at `card-auth` |
| 0050 | `network-sim` serves the acquirer API on the control API's listener: checks run 401, then 400, then 403 before any claim; the scope is (merchant, operation); a decline is a 200 and an issuer timeout a stored 200 with code 91; a token is spent by one conditional update in the transaction that stores the 0100; merchant keys are SHA-256 hashes set at start-up | Accepted | A second listener; a stored 503; spending the token after the send; bcrypt for the keys | A crash between the token's spend and its stored reply leaves the token spent |
| 0051 | `accounts-api` API clients (client ID plus a random secret kept as a SHA-256), a client-credentials token with `client_id` and `scope` claims, a guard allow-list of client routes (403 elsewhere), client-scoped idempotency, `agents.created_by_client_id`, allocation and return posted inside the request's transaction, card replacement, sub-account lists and transactions | Accepted | Fine-grained scopes; a slow hash for client secrets; a refresh token; ledger keys from the bare request key | A retry whose ledger posting differs from its request is a 409 `idempotency_conflict`; no secret rotation route yet |
| 0052 | One Postgres test harness lives in `platform/pgtest`; services keep thin wrappers and no copied helpers | Accepted | Harness only, with wrappers deleted | Five copies would grow to nine; a fix becomes one edit |
| 0053 | Coders and reviewers work from their own brief and the code they touch, not the shared stream file | Accepted (partly superseded by 0068) | Trim the shared stream file to its repo map | Shared reads were about a quarter of all tool output |
| 0054 | `AGENTS.md` holds the shared rules; each agent's local configuration imports it | Accepted | Keep both files with a sync note | Copies drifted |
| 0055 | Agents may commit, push and open pull requests into `dev` when asked; `main` always needs the owner's go-ahead | Accepted | Ask before every commit | Approved work stays fast, and `main` stays gated |
| 0056 | `drizzlectl fund` posts a ledger `adjustment` (debit `bank_cash`, credit the customer) keyed `fund:<key>` over the ledger's gRPC; the helper lives in `apps/drizzlectl/fund`; amends 0032 | Accepted | Keep funding test-only; an admin funding endpoint on `accounts-api` | A person can fund a demo account; no public money endpoint |
| 0057 | One multi-stage Dockerfile with a `SERVICE` build argument builds every service image; Compose runs them opt-in | Accepted | One Dockerfile per service | One file to maintain |
| 0058 | `apps/dashboard` serves pages with `templ` and htmx 2.0.11 (vendored, embedded), polling every 2 seconds (extended by 0079; the ops pages read `pour`, `recon` and `ledger` over gRPC, ADR 0095) | Accepted (extended by 0079; names superseded by 0077) | No dashboard; a single-page app; `html/template` with a meta refresh; a Kafka consumer now | Something to watch during a demo for little code |
| 0059 | `network-sim` owns the business date, advancing one day per close; interchange sits behind a switch (`off`, `flat` or `rules`) | Accepted (amended by 0088) | A shared clock offset every service reads | One clock for clearing and expiry |
| 0060 | `pour` runs `DailyClose` as a Temporal workflow from M3 | Accepted (revisited by 0074) | A plain job with its own state tables | Retries, timers and resume come from Temporal |
| 0061 | Clearing exceptions are a record's `match_kind` plus a `clearing.exception` event, with no exceptions table yet | Accepted (extended by 0075) | An exceptions table in `pour` now | A table designed before its consumer would be guesswork |
| 0062 | `network-sim` redials `card-auth` on demand and never resends a message that may already have placed a hold | Accepted | Redial and resend a failed 0100 in one call | A failed 0100 may already have placed a hold; resending duplicates it |
| 0063 | `network-sim` clearing: a one-row business date moved only by a close; captures, refunds and force-posts queue records keyed by their request; `POST /v1/days/close` cuts one JSON Lines file per date with a trailer hash; DE15 carries the date and a hold expires at the end of the seventh day after (refund take-back amended by 0099) | Accepted (refund interchange amended by 0099) | Number records at the cut; a file built per request; faults applied at the cut | One date row serialises every queued record, fine for a simulator |
| 0064 | A clearing file's identity is the hash of its whole body; storage keeps only card HMACs; batches run, block or compute | Accepted | The trailer's hash or the network's file ID | A corrected file would collide with the rejected row and never run |
| 0065 | `pour` posts each clearing record once under a key from its file and sequence; an unknown card blocks the batch | Accepted | Add ledger account code to the policy reply | The ledger replays a repeated key, so retries and lost replies post once |
| 0066 | `pour` expires holds after posting and computes the day's net from posted records only | Accepted | Expire holds before posting | A hold ending on the closing date can still be captured that day |
| 0067 | Clearing scenarios run end to end on the real stack, with one shared close-day helper for the CLI and the harness | Accepted | The harness writes its own close-day HTTP call | One helper, not a copy |
| 0068 | Docker runs once per stream, only Blocker and Major findings start fix cycles, and task briefs become opt-in (amended by 0078) | Accepted (amended by 0078) | Keep every task brief and all Minor-driven fix cycles | Docker used about a quarter of agent time |
| 0069 | Development and CI run on Anvil with a mock USDC; Base Sepolia with real USDC is used only by hand | Accepted | Base Sepolia everywhere | Faucet limits and two-second blocks make suites slow |
| 0070 | `MockUSDC.sol` is copied unchanged into a Foundry `contracts/` project, with a hand-written ABI in `platform/usdc` | Accepted | Generated `abigen` bindings | Five token calls do not justify a code generator |
| 0071 | Each chain test starts a private Anvil through testcontainers and controls mining, reorgs and base fee over RPC | Accepted | The shared Compose Anvil | Timed blocks make reorg and stuck-transaction tests racy |
| 0072 | Each customer gets one deposit address and HSM key, swept to treasury by a gasless EIP-3009 transfer; sub-cent dust stays on the row | Accepted | One treasury address matched to the sender's wallet | Deposits attribute exactly without a linked wallet |
| 0073 | `treasury` records each intent before signing and locks its nonce; a refused nonce is cancelled with a zero-value transfer (extended by 0080 and 0082; closes the backlog item in 0083) | Accepted (extended by 0080, 0082) | Allocate the nonce at submit time | A skipped nonce blocks every later transfer from that address |
| 0074 | `DailyClose` gains liquidity, settlement, the network advice check and reconciliation; blocked days wait on a resume signal (amended by 0081 and 0091) | Accepted (amended by 0081, 0091) | `treasury` signals the workflow when a transfer confirms | Keeps `treasury` unaware of `pour`'s workflows |
| 0075 | `recon` matches the ledger, clearing, settlement advice and chain balances; the bank leg came later (partly superseded by 0092) | Accepted (partly superseded by 0092) | Build recon whole in M6 | M5 gets a real reconciliation point rather than none |
| 0076 | `ResumeDay` and `ResolveException` sit on the `pour` and `recon` ops gRPC; a scheduled close (off unless configured) can close days | Accepted | Ops endpoints on `accounts-api` | The public API stays a cardholder API |
| 0077 | Sub-accounts, not agents, in Drizzle's public contract: routes `/v1/accounts/{id}/sub-accounts` and `/v1/sub-accounts/{id}`, scope `sub-accounts`, `external_ref` becomes `reference`, events `subaccount.created` and `subaccount.updated`; the ledger's posting types and account codes keep their stored names | Accepted | Relabel the docs and the dashboard only; drop `name` and `external_ref`; rename the ledger's posting types | The agent is Allowance's, and the contract now says so |
| 0078 | A task never holds the Docker lock; only a short Compose check for heavy tasks and the end-of-stream suites take it (amends 0068) | Accepted | Take a lane only after the lock | Heavy builds and reviews use no Compose stack |
| 0079 | The dashboard adopts the design handoff: copied tokens, vendored fonts, and htmx fragments with query parameters, no client JavaScript (extends 0058) | Accepted | Client-side JavaScript or a framework | A second rendering path and state the server cannot see |
| 0080 | A transfer whose outcome cannot be checked ends `unverified`, publishes an event, and blocks the day until an operator resolves it | Accepted | Leave it `submitted` and alert on its age | The day stays classified; an alert cannot say whether the transfer can still mine |
| 0081 | A failed or cancelled settlement may be retried under a numbered intent key; INV-7 counts only confirmed transfers (amends 0074) | Accepted | Pay a failed day by hand | A reverted transfer paid nothing; paying outside the ledger breaks its checks |
| 0082 | An operator resolves an unverified transfer with `ResolveUnverified`, which confirms it or cancels its nonce after checking every stored hash | Accepted | Mark the transfer failed by hand in the database | A late original could still mine; only the nonce stops a replacement paying twice |
| 0083 | Only the treasury-to-signer link uses mutual TLS, with standard-library code and a dev CA from `make certs` | Accepted | A shared caller token over TLS | Signing moves money; a certificate proves the caller |
| 0084 | The hosted demo runs on k3s on a small ARM VM, with Compose behind Caddy as the fallback | Accepted | A serverless host | Serverless functions cannot run Postgres, Kafka, Temporal or the signer |
| 0085 | A local k3d cluster checks Kubernetes manifests; the guard hook allows `kubectl` only on `k3d-` contexts | Accepted | `kubectl kustomize` rendering alone | Rendering proves the YAML builds, not that pods start |
| 0086 | Playwright, pinned to an exact version, tests the dashboard's pages in `test/ui` through public URLs only | Accepted | One browser suite for all three apps | Each repository tests its own pages |
| 0087 | A payer's browser posts the card to `network-sim`'s payment-token route; the merchant gets only a token, with per-merchant CORS origins | Accepted | Post the card through the merchant's server | The merchant would receive card numbers and could log them |
| 0088 | Interchange follows a rule table by agent card, ticket size, category and presence, the default from sprint 5, replacing the flat rate | Accepted (amends 0059) | Keep the flat rate | A flat rate cannot show differences by ticket size, category or presence |
| 0089 | `bank-sim` keeps its statement in Postgres; `accounts-api` applies each HMAC-signed ACH webhook once, keyed by bank transfer ID | Accepted | In-memory statement with a snapshot file | A restart between a debit and its snapshot would repeat the debit |
| 0090 | Customers choose `usd` or `usdc_visible`; in `usd` mode no route or field reveals an address, hash or USDC wording | Accepted | API clients set the mode | The mode is the customer's choice about how they see their money |
| 0091 | A ramp converts bank dollars to USDC exactly once through a provider; the scanner classifies its transfers as `ramp` (amends 0074) | Accepted (amends 0074) | Mint USDC from the zero address | Minting books capital with no bank debit and breaks INV-9 |
| 0092 | Recon compares the bank's closing balance with ledger `bank_cash` exactly in cents, and checks INV-8 each run and by a minute job | Accepted (supersedes the bank-leg part of 0075) | A tolerance on the bank comparison | Both sides record cents exactly, so any difference is real |
| 0093 | `make demo` runs `scripts/demo.sh`, a re-runnable POSIX shell script that calls only `drizzlectl` commands | Accepted (builds on 0056) | A Go subcommand that runs the story | The story would move into the CLI, which should stay a thin client |
| 0094 | One Kustomize base with `local` and `hosted` overlays; `make k8s-secrets` builds Secrets from the environment, never from manifests | Accepted | Helm charts | Kustomize patches stay plain YAML |
| 0095 | Ops pages sit behind basic auth when the dashboard's ops auth is set, and each money action needs an in-page confirm step (amended by 0098) | Accepted (amended by 0098) | Basic auth at the ingress only | Compose has no ingress, so local and hosted would behave differently |
| 0096 | `accounts-api` stores customer display names and card summaries; a card-event consumer fills sub-account activity and merchant labels | Accepted | Dashboard calls policy and the ledger on each page | Services read only their own databases; events carry the data across |
| 0097 | The arm64 signer image builds natively under buildx emulation and runs the SoftHSM sign tests; no multi-arch manifest is pushed (extends 0012) | Accepted | Test on real ARM hardware | No ARM machine was available for checks |
| 0098 | The ops timeline lists the newest 50 ledger holds; exception resolve posts directly with a note; a successful click is remembered 30 seconds | Accepted | A Kafka consumer and timeline table in the dashboard | Adds a consumer, a migration and a failure mode to a read-only page |
| 0099 | A refund takes back its share of interchange, computed cumulatively per lifecycle with half-up rounding and stored at the day cut | Accepted (builds on 0088) | Half-up pro rata on each refund alone | Per-refund rounding can leave take-backs short of, or above, the purchase's interchange |
| 0100 | Interchange presence comes from the entry mode stored on the authorization; the agent flag comes from the card number's range | Accepted (builds on 0088) | Presence from the API route alone | The network reads the entry mode in the message |
| 0101 | Sub-account cards are issued from prefix `999943`; main cards keep `999942`, so the agent range is read from the number (supersedes the single-prefix part of 0042) | Accepted | A flag the policy service sets on each clearing record | A card-number range needs no call and no state at the day cut |
| 0102 | The chaos suite and the full end-to-end suite run on `dev` before a release pull request is opened | Accepted | Run both on `main` only | Failures show on `dev` before any release pull request exists |
| 0103 | The hosted stack runs on one k3s node, with images built on the VM from the three checkouts and no container registry | Accepted (builds on 0084, 0094) | A container registry | A registry needs a token, and agents must not handle tokens |
| 0104 | Edge basic auth covers `/v1/` except the acquirer API; ops gRPC checks its own password; sign-up and log-in are rate limited in the services | Accepted (builds on 0076, 0095) | Basic auth in front of gRPC | In-app checks behave the same on the VM and on a laptop |
| 0105 | Caddy runs as a pinned container in front of the Compose stack, giving automatic HTTPS and `basic_auth` on the protected paths | Accepted (builds on 0084) | Standalone Traefik | Caddy's auth and TLS configuration is shorter for one host |
| 0106 | A refused token spend releases its transaction before the reason is read | Accepted | Run the reason read on the same transaction | The held connection let racing requests exhaust the pool and deadlock |
| 0107 | Pool close waits at most 10 seconds, and each build tags its token image uniquely so parallel test binaries do not untag each other | Accepted | Keep the shared `latest` tag with `KeepImage` on | Parallel binaries shared one tag |
| 0108 | Public docs: `docs/architecture.md` is tracked; the two milestone plans are untracked | Accepted | Hide all process docs; keep everything as it is | ADR numbers are cited across the code; a dangling link and stale plans are not acceptable in public |

### 4b. Product and design decisions

These are the decisions that shaped the design, from the design phase before the ADRs. The status column says where each one is now.

| Decision | Status | Option not picked | Why |
| --- | --- | --- | --- |
| Outside side effects: write the intent first, key it from the cause, look before acting, use a single-use effect, reconciliation as the safety net | Decided | Temporal retries plus reconciliation only | A database rollback cannot undo a chain transfer |
| Names: Drizzle is the authorization path, Pour is clearing and settlement | Decided | Other names | Many small drops in real time, one pour at day end |
| Scope: Drizzle and Pour only; Allowance and Shop3 have their own repos | Decided | One repository for everything | Keeps v1 finishable |
| Demo surface: a web dashboard and the `drizzlectl` CLI | Decided | CLI only; web only | The CLI scripts scenarios; the dashboard makes the demo readable |
| Card lifecycle depth: tips, incrementals, partial and multiple clearings, force posts, expiry, reversals, refunds | Decided | Core only; adding chargebacks | The cases that matter in clearing |
| Event format: protobuf managed by Buf, no schema registry | Decided | A registry; JSON events | `buf breaking` does the registry's job |
| Public API auth: a self-issued JWT with a 15-minute life | Decided (ADR 0034, 0039) | API keys; Keycloak | Enough for a demo |
| Testing bar: every bug gets a failing test before its fix, and invariant tests are never weakened | Decided (AGENTS.md) | Unit and end-to-end only | Proves the ledger |
| Agent funds: a ledger sub-account per agent, funded by `agent_allocate` and `agent_return` postings | Accepted (ADR 0027) | A budget counter in `policy` | The ledger itself caps an agent |
| Integrator access: API clients (client ID and secret, scopes, exchanged for a 15-minute JWT) | Accepted (ADR 0051) | An OAuth connect flow now; long-lived keys | A gateway never holds the customer's password |
| Outside merchants: an acquirer API on `network-sim` with one-time payment tokens | Accepted (ADR 0050, 0087) | A separate acquirer simulator | Shop3 can be a real outside merchant |
| Deposit model: one deposit address per customer, gasless sweep to the treasury (EIP-3009) | Accepted (ADR 0072) | One treasury address matched to a sender wallet | How custodial platforms attribute deposits |
| Money units: `int64` minor units with an ISO 4217 code; USDC held 1:1 with USD cents; USD only in the ledger | Accepted (ADR 0028, 0072) | A multi-currency ledger | Simplest correct ledger; `platform/money` accepts any code, and the ledger refuses all but USD |
| Business day: `network-sim` owns it; close by hand or on a schedule | Accepted (ADR 0059, 0076) | Wall-clock midnight UTC | On-demand close keeps demos short |
| Clearing delivery: `pour` pulls a JSON Lines file over HTTP | Accepted (ADR 0063, 0064) | A file drop; fixed-width format | A pull is a retriable activity |
| Match key: the lifecycle ID in DE62 inside Drizzle's own ISO 8583 profile | Accepted (ADR 0030) | Match on card, amount and approval code | Ambiguous for repeat purchases and incrementals |
| Interchange: a rule table set by `network-sim`, not a flat rate | Accepted (ADR 0088; the flat rate is still a switch mode) | A flat rate | Shows how an issuer earns |
| Dashboard: Go, `templ` and htmx | Accepted (ADR 0058, 0079); polling, not server-sent events | React with Vite; server-sent events | One language; server-sent events are not built |
| Chain per environment: Anvil and a mock token for dev and CI; Base Sepolia with testnet USDC by hand | Accepted (ADR 0069, 0070) | Base Sepolia everywhere | Deterministic tests |
| Limit and funds checks: `policy` reserves the limit; the ledger checks funds inside the hold statement | Accepted (ADR 0029) | `policy` reads the balance, then holds | Closes the gap between check and hold |
| Unusable nonces: a refused transfer is cancelled by a zero-value self-transfer | Accepted (ADR 0073, extended by 0080, 0082) | Allocate the nonce at submit time | A skipped nonce blocks the address |
| Day-close reruns: a rerun is allowed only after a failure | Accepted (ADR 0064, 0074, 0081) | A versioned workflow ID | Temporal otherwise blocks a corrected rerun |
| Card numbers in clearing files: stored as HMACs; the file's hash is taken first on the raw bytes | Accepted (ADR 0042, 0064) | Store synthetic numbers and carve out the rule | Keeps "no card numbers stored" true |
| Force-post card resolution: `policy.ResolveCard` maps a card HMAC to accounts | Accepted (ADR 0065) | A card read model inside `pour` | `policy` already holds the card read model |
| Operator actions: `drizzlectl` and the dashboard call ops gRPC on `pour` and `recon`; funding is the exception and posts to the ledger directly | Accepted (ADR 0056, 0076, 0095, 0098) | Ops endpoints on `accounts-api` | The public API stays a cardholder API |
| Agent identity: an agent is a sub-account, a spender and a card; credentials exist only on API clients | Accepted (ADR 0043, 0051, 0077) | One key per agent | One secret per owner |
| On-chain agent payments: not in Drizzle v1 | Proposed (no code, no ADR) | An `x402` service paying from the treasury | Drizzle never signs for an agent |
| Shared proto types: `Reason` and `Money` move to `drizzle.common.v1` | Accepted (ADR 0028) | Keep them in `ledger.proto` | `buf breaking` makes a later move worse |

## 5. Open items

- Not yet run: the k3d check, the VM install, Let's Encrypt and a Base Sepolia settlement (see [docs/hosting.md](docs/hosting.md)).
- On-chain agent payments (section 4b) have no design yet.
- Proposed rows in section 4b need a yes and an ADR before code that depends on them.

## 6. Risks and limits

- Twelve binaries (eight services, two simulators, two apps) and about a dozen infrastructure containers make the local stack heavy. The 12 GB memory budget was measured in M0, and the Compose checks are run one at a time.
- Base Sepolia faucet limits keep the testnet treasury float small. Chain outages stall settlement; the RPC URL is configuration, and the local chain is the fallback.
- AI-written code that the author cannot explain is a risk. Every pull request is read before merge, and each task ends with a walkthrough.

## 7. How a decision is recorded

1. Interview or decide. For a choice with more than one reasonable option, list the options with pros and cons first, then wait for the choice.
2. After the choice, write the ADR (`docs/adr/NNNN-title.md`: context, considered options, decision, consequences) and add its row to section 4a and its line to `docs/adr/README.md`.
3. If it changes a boundary or flow, update section 3 and the diagram in `README.md` or `docs/architecture.md`.
4. Add a changelog line.

## 8. Changelog

| Date | Change |
| --- | --- |
| 2026-12-04 | File created from the ADRs (0001 to 0026), the design phase and the M0 and M1 results. |
| 2026-12-04 | The M2 design interview's decisions are recorded in ADRs 0021 to 0023 and 0027 to 0034. |
| 2026-12-05 | Task 2.1b: ADR 0037 accepted; the ledger voids each increment once. |
| 2026-12-05 | Task 2.2: `Reason` and `Money` moved to `drizzle.common.v1` (ADR 0028). |
| 2026-12-05 | Task 2.3: ADRs 0039 to 0041; `accounts-api` serves sign-up, login, account and activity over REST. |
| 2026-12-05 | Task 2.4: ADRs 0042 and 0043; cards and sub-accounts, and their events. |
| 2026-12-05 | Task 2.5: ADR 0044; `platform/inbox` and `policy` as a consumer with its read model and reservations. |
| 2026-12-06 | Sprint 2: `drizzlectl` v0 (ADR 0056), the dashboard v0 (ADR 0058), and `network-sim` clearing (ADR 0063). |
| 2026-12-06 | Sprint 3: sub-accounts in the public contract (ADR 0077). |
| 2026-12-07 | Sprint 4 task T.1: the browser tokenizer (payment token route, merchant origins) described in section 3 (ADR 0087). |
| 2026-12-07 | Section 4a now has a row for every ADR (0001 to 0108); rows for ADRs 0052 to 0107 were missing. |
| 2026-12-07 | Docs refresh: `docs/architecture.md` tracked and brought in line with the code; the M1 and M2 plans untracked (ADR 0108); the README rewritten; section 4b statuses updated; the stale-documents list removed. |

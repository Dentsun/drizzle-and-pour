# Architecture decisions

Read this index first, then open only the ADRs your task depends on. Every ADR here is accepted except 0025 and 0026, which are superseded for their triggers (0025 by 0026, 0026 by 0113), 0109, whose production-budget race assertion is superseded by 0119, 0047, whose mark budget is superseded by 0123, and 0079, whose glass, header-band and copied-tokens rules are superseded by 0129. Numbers are local to this repo: allowance and shop3 have their own ADRs with the same numbers and different meanings, so cite as "drizzle ADR 0010" outside this repo.

Some ADRs name working files that are not in this repository: the design spec, `docs/plan.md`, `docs/deps.md`, `docs/environment.md`, `docs/decisions-pending.md` and `CLAUDE.md`. They are local files (ADRs 0003, 0004 and 0108), and each ADR stands without them.

## Repo and project rules

- 0001 Service-centric monorepo layout
- 0002 Apache-2.0 licence
- 0003 The design spec stays private
- 0004 Git hooks stay local
- 0005 Where the diagrams live
- 0006 No placeholder binaries
- 0053 Agents load only their task brief
- 0054 AGENTS.md is the shared rules file; CLAUDE.md imports it
- 0055 Pull requests into dev are allowed when Denton asks; main stays gated
- 0068 Agent loop speed: Docker once per stream, no minor-only fix cycles, no per-task briefs

## Libraries and tools

- 0007 Go libraries
- 0009 golangci-lint
- 0010 Pinned tool binaries in `./bin`
- 0011 Import boundaries checked with depguard
- 0016 Temporal and the observability stack
- 0034 Public API auth libraries (`golang-jwt/jwt/v5`, argon2id)

## Images and infrastructure

- 0008 Tempo as the trace store
- 0012 Signer on debian-slim, cgo behind a build tag
- 0013 Postgres 18.7 image
- 0014 Outbox, Debezium and Kafka images
- 0015 Anvil and HSM test images

## Ledger

- 0017 Ledger design
- 0018 Hold voids, tombstones and expiry
- 0019 Treasury posts deposits and sweeps
- 0020 Adjustments, point-in-time balances and paging
- 0021 Capture claim order and reserved reference keys
- 0022 Ledger events through the outbox
- 0023 Point-in-time reads, paging and the invariant job
- 0024 Platform package scope
- 0027 Agent postings and deadlock mapping
- 0036 Lifecycle tombstones on the suspense account
- 0037 The ledger voids each increment once

## CI and shared contracts

- 0025 CI pipeline (superseded for its triggers by 0026)
- 0026 CI runs only on release pull requests (trigger rule superseded by 0113)
- 0028 Shared proto package `drizzle.common.v1`
- 0035 The acquirer API contract is written first

## Milestone 2: card authorization

- 0029 Authorization limit reservation, atomic funds hold and decline handling
- 0030 ISO 8583 profile conventions
- 0031 Self-contained card events and where a trace starts
- 0032 Agent hooks and test-only funding
- 0033 `network-sim` owns a database and holds synthetic card numbers

## Milestone 2: continued

- 0038 Acquirer API conventions and how the contract is checked
- 0039 accounts-api REST conventions and libraries
- 0040 REST idempotency keys and the sign-up flow
- 0041 Ledger lists filter by account, newest first
- 0042 Card numbers, the PAN HMAC and the accounts events
- 0043 Agent create, update and close
- 0044 The policy read model, the inbox, and how `hold.released` frees reservations
- 0045 `policy.Authorize`: rule order, replay, the daily-limit statement and the lock order
- 0046 ISO 8583 transport on `moov-io/iso8583-connection` v0.9.0, behind one profile package
- 0047 card-auth: the dedupe row, the 91 path, the void loop and the reversal flow (mark budget superseded by 0123)
- 0048 network-sim: the control API, the named scenarios, and how the end-to-end tests run the services
- 0049 One trace per tap, the load generator, and the latency gate
- 0050 network-sim serves the acquirer API: merchant keys, token spend, and which failures are stored
- 0051 accounts-api: API clients, client tokens and the rest of the agent surface
- 0052 One Postgres test harness in `platform/pgtest`, and no copied helpers

## Sprint 2 decisions

- 0056 Operator funding through `drizzlectl` (amends 0032)
- 0057 Service images and the `services` Compose stack
- 0058 Bare-bones dashboard with `templ` and htmx
- 0059 Business date, simulated time and the interchange switch
- 0060 `pour` and `DailyClose` on Temporal from M3
- 0061 Clearing exceptions are a record field and an event
- 0062 `network-sim` redials card-auth and never resends what it cannot prove was lost
- 0063 `network-sim` clearing: records, the daily file, the close request and hold expiry from the business date
- 0064 `pour` day close: file intake, validation and batch states
- 0065 `pour` posts each clearing record once
- 0066 `pour` expires holds and computes the day's net
- 0067 Clearing scenarios end to end

## Sprint 3 decisions

- 0069 Chain per environment: Anvil and a mock token locally, Base Sepolia by hand
- 0070 The mock token: a Foundry project, and a hand-written ABI in Go
- 0071 Chain tests run on a private Anvil per test
- 0072 Deposits: one address per customer, a gasless sweep, and the dust they leave
- 0073 Transfers, nonces and the signer's allow-list
- 0074 Settlement in `DailyClose` (revisits 0060)
- 0075 Recon without the bank leg (extends 0061)
- 0076 Operator actions and the scheduled close
- 0077 Sub-accounts, not agents, in Drizzle's public contract (supersedes the names in 0031, 0032, 0042, 0043, 0044, 0051, 0058)
- 0078 Agent loop: Docker only at checks, not for a task's whole life (amends 0068)
- 0079 The design system and the new dashboard front end (extends 0058)

## Sprint 4 decisions

- 0080 Unverified transfer end state (extends 0073)
- 0081 Retry of a failed settlement, and the INV-7 wording (amends 0074)
- 0082 Operator recovery of an unverified transfer (extends 0073 and 0076)
- 0083 Treasury-to-signer mutual TLS (closes the backlog item in 0073)
- 0084 Hosting target
- 0085 k3d for local manifest checks (extends 0004)
- 0086 Playwright UI tests
- 0087 Browser card tokenizer and merchant-origin CORS
- 0088 Interchange rules (decided now, built in sprint 5) (amends 0059)
- 0089 bank-sim and the ACH webhook
- 0090 Account mode (builds on 0072)
- 0091 Ramp (amends 0074)
- 0092 Recon bank leg and INV-8 (supersedes the bank-leg part of 0075)
- 0093 `make demo` is a script over `drizzlectl` (builds on 0056)
- 0094 Kustomize layout and Secrets
- 0095 Ops view and dashboard basic auth (builds on 0076)
- 0096 Read-side follow-ups from card events (builds on 0044 and 0077)
- 0097 arm64 signer image under emulation (extends 0012)
- 0098 Ops timeline from ledger holds (amends 0095)

## Sprint 5 decisions

- 0099 Refund take-back (builds on 0088)
- 0100 Interchange inputs: presence and the agent flag (builds on 0088)
- 0101 Sub-account card range (supersedes the single-prefix part of 0042)
- 0102 Chaos and the full run on dev before the release
- 0103 Hosted deployment on one k3s node (builds on 0084 and 0094)
- 0104 Edge controls: basic auth and rate limits (builds on 0076 and 0095)
- 0105 Caddy as the Compose fallback's front (builds on 0084)

## Sprint 6 decisions

- 0109 Same-card burst: a per-card queue in card-auth (builds on 0029 and 0045; production-budget race assertion superseded by 0119)
- 0110 Metrics source and the read-only replication slot grant
- 0111 Ops timeline reads: lifecycle filters on pour and recon (builds on 0104)
- 0112 Dashboard paging contract: keyset cursors on the list routes (builds on 0041)
- 0113 CI shape: a fast job on dev, Docker suites on main (supersedes the trigger rule of 0026)
- 0114 Prune retention for outbox and inbox rows
- 0115 Fault switches: slow replies, duplicate messages and the mock ramp (builds on 0048)
- 0116 Reservation tombstone for a release that arrives before its authorize (builds on 0037; closes the ADR 0045 known gap)
- 0117 Dev key files are owner-only
- 0118 Acquirer token retry resends the stored 0100 (builds on 0050 and 0106)
- 0119 Same-card burst: the race test splits at the production budgets (supersedes 0109's production-budget race assertion)
- 0120 Dashboard sub-account page, and a pending notice that follows the bank (builds on 0112)
- 0121 API clients get a dashboard page (closes the Connect gap, issue 112; builds on 0058)
- 0122 Dashboard times are shown in the viewer's time zone (a `tz` cookie set by a static script; builds on 0058)
- 0123 card-auth: the void mark gets 250 ms, and its pool is never pinged (supersedes the mark budget of 0047)
- 0124 Balance summary: Available, Total and Pending from one ledger read over a customer's accounts
- 0125 The dashboard creates sub-accounts: one sub-account, one card and one move per form (the create already issues the card; builds on 0043 and 0120)

## Sprint 8 decisions

- 0126 Close the day now, and the hosted demo's daily close (builds on 0076)
- 0127 Acquirer payout: network-sim pays each merchant after the day settles (store-signed-before-send, one transfer per merchant and day)
- 0128 Ops payment page: hops from the services that own them; the payout read is a network-sim control-API read by lifecycle ID, the hold a `lifecycle_id` filter on the ledger's `ListHolds`
- 0129 Dashboard design refresh: refreshed Drizzle tokens, white cards and underline nav, two radii, a CSS droplet mark and a 14-day balance sparkline (supersedes the glass, header-band and copied-tokens rules of 0079)
- 0130 The README is a product page: the reference material (services, layout, checks, hosting, milestones) moves to docs/reference.md and docs/development.md
- 0131 The ops days page lists the newest 30 business dates, future-dated closes included
- 0132 `drizzlectl scenario race-last-funds` checks the production-budget rule of 0119: at most one approval, the rest 51 or 91
- 0133 make load keeps the same-card burst: its own rule and p99 after the main run; the main run's 91s stay a separate open problem

## Release CI fixes

- 0106 A refused token spend releases its transaction before the reason is read
- 0107 Parallel test binaries: bounded pool close and a token image per build

## Public docs

- 0108 Public docs: the architecture note is tracked, the milestone plans are untracked

## Adding one

Take the next free number, copy the shape of the nearest existing ADR (context, options considered, decision, consequences), and add a line to the matching group above in the same change.

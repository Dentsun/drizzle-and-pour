# Architecture decisions

Read this index first, then open only the ADRs your task depends on. Every ADR here is accepted. Numbers are local to this repo: allowance and shop3 have their own ADRs 0001–0011 with different meanings, so cite as "drizzle ADR 0010" outside this repo.

0026 is unassigned.

## Repo and project rules

- 0001 Service-centric monorepo layout
- 0002 Apache-2.0 licence
- 0003 The design spec stays private
- 0004 Git hooks stay local
- 0005 Where the diagrams live
- 0006 No placeholder binaries
- 0053 Agents load only their task brief
- 0054 `AGENTS.md` is the shared rules file
- 0055 Pull requests into dev are allowed when asked; main stays gated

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

## CI and shared contracts

- 0025 CI pipeline
- 0028 Shared proto package `drizzle.common.v1`
- 0035 The acquirer API contract is written first
- 0052 One Postgres test harness in `platform/pgtest`

## Milestone 2: card authorization

- 0029 Authorization limit reservation, atomic funds hold and decline handling
- 0030 ISO 8583 profile conventions
- 0031 Self-contained card events and where a trace starts
- 0032 Agent hooks and test-only funding
- 0033 `network-sim` owns a database and holds synthetic card numbers

## Sprint 2: close-out and clearing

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

## Adding one

Take the next free number, copy the shape of the nearest existing ADR (context, options considered, decision, consequences), and add a line to the matching group above in the same change.

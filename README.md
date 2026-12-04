# Drizzle and Pour

A stablecoin-settled card issuer processor. It approves card taps in real time against its own double-entry ledger (Drizzle) and pays the card network in USDC at day end (Pour). The customer sees a USD account and a normal card; USDC only moves underneath.

> Status: repository skeleton. The design is written; no service code yet. Testnet only, no real cards or money.

## Two paths: Drizzle and Pour

| Name | What it does | When | Services |
| --- | --- | --- | --- |
| **Drizzle** | Authorization: one decision per tap | Real time, under 100 ms | `card-auth`, `policy`, `ledger` (holds), `accounts-api` |
| **Pour** | Clearing, settlement, treasury, reconciliation | Next day and end of day | `pour`, `treasury`, `signer`, `recon`, `ledger` (postings) |

## System overview

Solid arrows are synchronous calls (gRPC, REST, ISO 8583 over TCP). Dotted arrows are events: each service writes them to its own outbox table, and Debezium publishes them to Kafka.

```mermaid
flowchart LR
  subgraph outside["Outside world (simulated)"]
    net["network-sim<br/>merchant, acquirer, network"]
    bank["bank-sim<br/>Drizzle's bank"]
    chain[("Base Sepolia / Anvil<br/>USDC")]
  end

  subgraph people["People"]
    holder(["Cardholder"])
    op(["Operator"])
  end

  subgraph apps["Apps"]
    dash["dashboard"]
    ctl["drizzlectl"]
  end

  subgraph drizzle["Drizzle: authorization, real time"]
    ca["card-auth"]
    pol["policy"]
    api["accounts-api"]
  end

  led[("ledger<br/>source of truth for money")]

  subgraph pour["Pour: clearing and settlement, day end"]
    pr["pour"]
    tre["treasury"]
    sig["signer<br/>SoftHSM keys"]
    rec["recon"]
  end

  kafka{{"Kafka<br/>events via Debezium outbox"}}

  holder --> dash
  op --> ctl
  dash -->|REST| api
  dash -->|read-only gRPC| led
  dash -->|"read-only gRPC, ops actions"| pr
  dash -->|"read-only gRPC, ops actions"| rec
  ctl -->|REST| api
  ctl -->|control API| net
  ctl -->|control API| bank
  ctl -->|"ops gRPC: CloseDay, ResumeDay"| pr
  ctl -->|"ops gRPC: ResolveException"| rec

  net -->|"ISO 8583 0100/0400"| ca
  ca -->|Authorize| pol
  ca -->|"PlaceHold / ReleaseHold"| led
  api -->|"accounts, balances"| led
  api -->|deposit address| tre
  bank -->|ACH webhook| api

  pr -->|"clearing file, advice"| net
  pr -->|"CaptureHold, postings"| led
  pr -->|"EnsureLiquidity, SendSettlement"| tre
  pr -->|Run| rec
  pr -->|"ResolveCard (force posts)"| pol
  tre -->|sign| sig
  tre -->|"transfers, deposit scan"| chain
  tre -->|ramp debit| bank
  net -->|watches settlement wallet| chain
  rec -->|read only| led
  rec -->|read only| tre
  rec -->|read only| pr
  rec -->|statement| bank

  ca -.-> kafka
  led -.-> kafka
  api -.-> kafka
  tre -.-> kafka
  pr -.-> kafka
  rec -.-> kafka
  kafka -.->|"card, account, hold.released events"| pol
  kafka -.->|"deposit and sweep events"| led
  kafka -.->|live updates| dash
```

### Drizzle: one tap

```mermaid
sequenceDiagram
  participant N as network-sim
  participant C as card-auth
  participant P as policy
  participant L as ledger
  N->>C: 0100 authorization request
  C->>C: dedupe on acquirer + trace + time
  C->>P: Authorize (card, limits, category)
  P-->>C: approved, ledger account
  C->>L: PlaceHold (atomic funds check + hold)
  L-->>C: hold placed
  C->>C: store reply + outbox event
  C-->>N: 0110 approved (DE39 = 00)
  Note over C,L: Under 100 ms end to end. No reply within 80 ms means code 91 and the hold is voided.
```

### Pour: one day close

```mermaid
sequenceDiagram
  participant PR as pour (DailyClose)
  participant N as network-sim
  participant L as ledger
  participant T as treasury
  participant S as signer
  participant CH as chain
  participant R as recon
  PR->>N: fetch clearing file
  PR->>L: CaptureHold per record (tips, partials, force posts, refunds)
  PR->>L: ExpireHolds
  PR->>N: fetch settlement advice and compare net
  PR->>T: EnsureLiquidity (ramp from bank if short)
  PR->>T: SendSettlement (intent key settlement:date)
  T->>S: sign EIP-1559 transfer
  T->>CH: submit, wait 10 confirmations
  PR->>L: post settlement
  PR->>R: Run three-way match
```

## Repository layout

One Go module, laid out so each component reads like its own repository ([ADR 0001](docs/adr/0001-service-centric-monorepo-layout.md)). Every component folder has a one-page README covering its job, interfaces, data and failure modes.

```text
services/        the eight Drizzle and Pour services
  <svc>/
    cmd/<svc>/     entry point
    internal/      private code: no other component can import it
    db/            this service's own migrations and queries
    README.md
sims/            network-sim, bank-sim: the simulated outside world
apps/            dashboard, drizzlectl
platform/        shared Go packages, no business rules
proto/, gen/     gRPC and event contracts, generated code
contracts/       Foundry project for the mock USDC token
deploy/          Docker Compose and k3s manifests
test/            end-to-end, chaos and load suites
docs/adr/        architecture decision records
```

Boundary rules are in [AGENTS.md](AGENTS.md).

## What v1 covers

- ISO 8583 authorizations (0100/0110, 0400/0410) over TCP, with holds, duplicate handling and concurrency safety
- Full card lifecycle: tips, incrementals, partial and multiple clearings, force posts, hold expiry, reversals, refunds
- Daily net settlement paid in USDC on Base Sepolia, with confirmation tracking
- USD account mode: fund by mock ACH or by sending testnet USDC, with just-in-time ramp behind the scenes
- Daily three-way reconciliation (ledger, clearing, chain) with an exception queue
- Idempotency and crash safety: no double hold, posting or on-chain transfer
- Demo surface: web dashboard and the `drizzlectl` CLI

## Planned stack

Go monorepo, PostgreSQL, gRPC, Kafka with a transactional outbox, Temporal workflows, `moov-io/iso8583`, `go-ethereum` with Anvil, SoftHSM2 for keys, and OpenTelemetry with Grafana.

## Roadmap

| Milestone | Focus |
| --- | --- |
| M0 | Foundations and spikes |
| M1 | Ledger |
| M2 | Authorization (Drizzle) |
| M3 | Clearing (Pour, part 1) |
| M4 | Treasury |
| M5 | Settlement and reconciliation (Pour, part 2) |
| M6 | USD account mode |
| M7 | Demo and deploy |

## Out of scope for v1

Agent payments (Allowance), self-custody funding, real money or mainnet, KYC/AML, EMV/PIN/3-D Secure, disputes and chargebacks, multi-currency, high availability.

## Licence

[Apache-2.0](LICENSE)

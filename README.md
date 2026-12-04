# Drizzle and Pour

A stablecoin-settled card issuer processor. Drizzle (the authorization path) approves card taps in real time against its own double-entry ledger and pays the card network in USDC at day end. The customer sees a USD account and a normal card; USDC only moves underneath.

> Status: planning. The PRD and v1 spec are written; no code yet. Testnet only, no real cards or money.

## Two paths: Drizzle and Pour

| Name | What it does | When | Services |
| --- | --- | --- | --- |
| **Drizzle** | Authorization: one decision per tap | Real time, under 100 ms | `card-auth`, `policy`, `ledger` (holds), `accounts-api` |
| **Pour** | Clearing, settlement, treasury, reconciliation | Next day and end of day | `pour`, `treasury`, `signer`, `recon`, `ledger` (postings) |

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

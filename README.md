# Drizzle and Pour

A card issuer processor that settles in USDC. It approves each card tap in real time against a double-entry ledger, then pays the day's net to the card network on chain.

> ⚠️ **Testnet and local only.** Not for mainnet or real money. Built as a personal experiment: everything runs locally on Anvil and simulated networks today; live testnet deployment is the next phase.

## What it is

Drizzle and Pour is a stablecoin-settled card issuer processor. **Drizzle** approves or declines each card tap in real time against its own double-entry ledger. **Pour** clears the day's spending, settles it with the card network in USDC and reconciles the ledger against the clearing file, the chain and the bank. The cardholder sees a USD account and a normal card. The stablecoin only moves underneath. The card network, the bank and the merchants are simulators that speak the real protocols, so the whole loop runs on one machine.

## Capabilities

What works today:

- **Real-time authorization.** ISO 8583 over TCP: authorizations, incrementals, partial and full reversals, and duplicate handling. One decision per tap, with a 100 ms p99 target checked by the load test.
- **Holds that cannot overdraw.** The ledger checks available funds in the same statement that places the hold, so two taps cannot spend the same dollar (INV-4).
- **The card lifecycle.** Tips, partial and multiple clearings, force posts, hold expiry, refunds and interchange.
- **Daily settlement in USDC.** Pour fetches the clearing file, posts it and checks the net against the network's advice. Treasury pays it on a local Anvil chain, signed by a service that keeps its keys in SoftHSM2. A failed transfer has a retry path.
- **Close the day now.** A button on the dashboard's ops view, and `drizzlectl close-day`, close the business day on demand. Locally that is the only way a day closes; the hosted setup also closes it on a daily schedule.
- **Merchants get paid.** After a day settles, `network-sim` pays each merchant its share in USDC, one transfer per merchant and day.
- **A dashboard.** Sign up, add funds by a simulated bank transfer and watch the balance move. The balance summary shows Available, Total and Pending, with a 14-day sparkline of the main balance.
- **Sub-accounts from the dashboard.** Create a sub-account with its own card and spending limits, and move money to it and back. The same API serves Allowance.
- **Follow the money.** The ops view lists the days, the trial balance, reconciliation exceptions and recent payments. One page per payment shows each hop in order: authorized, captured, cleared, settled, paid out to the merchant and reconciled.
- **USD accounts.** Fund by a simulated ACH transfer or by sending testnet USDC, with a just-in-time ramp behind the scenes.
- **Daily reconciliation.** The ledger, the clearing file, the chain and the bank are matched each day, with an exception queue.
- **Safe to repeat and to crash.** A repeated tap, posting or transfer has the effect of one. Chaos tests kill treasury, the ledger and pour at chosen points and check that the money still moves once. The nine money invariants (INV-1 to INV-9, listed in [AGENTS.md](AGENTS.md)) each have a test.
- **Operations.** Grafana dashboards and alerts, traces in Tempo, and the `drizzlectl` command line.

Every service, interface and setting is listed in [docs/reference.md](docs/reference.md).

## How it works

Two paths share one ledger.

| Path | What it does | When | Services |
| --- | --- | --- | --- |
| **Drizzle** | Authorization: one decision per tap | Real time, target under 100 ms at p99 | `card-auth`, `policy`, `accounts-api`, and holds in `ledger` |
| **Pour** | Clearing, settlement, treasury, reconciliation | Next day and day close | `pour`, `treasury`, `signer`, `recon`, and postings in `ledger` |

### System overview

Each box is a component in this repository. The simulated outside world is grouped on its own. Arrows point from caller to callee. Only the main calls are drawn; [docs/reference.md](docs/reference.md#what-the-overview-leaves-out) lists the rest.

```mermaid
flowchart LR
  subgraph outside ["Outside world (simulated)"]
    net["network-sim<br/>card network and acquirer"]
    bank["bank-sim<br/>bank"]
    chain[("Anvil or Base Sepolia<br/>USDC")]
  end

  subgraph drizzle ["Drizzle: authorization"]
    ca["card-auth"]
    pol["policy"]
    api["accounts-api<br/>public REST"]
  end

  subgraph pour ["Pour: clearing and settlement"]
    pr["pour"]
    tre["treasury"]
    sig["signer<br/>keys in SoftHSM2"]
    rec["recon"]
  end

  led[("ledger<br/>double-entry")]
  apps["dashboard and drizzlectl"]
  shop["Shop3"]
  allow["Allowance"]

  net -->|"ISO 8583"| ca
  ca --> pol
  ca -->|"holds"| led
  api --> led
  bank --> api
  allow --> api
  shop -->|"acquirer API"| net
  apps --> api
  apps -->|"payout of a payment"| net
  pr -->|"clearing file, advice"| net
  pr -->|"postings"| led
  pr --> tre
  pr --> rec
  tre -->|"sign"| sig
  tre -->|"USDC"| chain
  net -->|"watches settlement wallet"| chain
  rec -->|"statement"| bank
```

### One tap

```mermaid
sequenceDiagram
  participant N as network-sim
  participant C as card-auth
  participant P as policy
  participant L as ledger
  N->>C: 0100 authorization request
  C->>C: claim the dedupe row (DE32, DE11, DE7)
  C->>C: wait in the card's line until its earlier taps are done
  C->>P: Authorize (card, limits, category)
  P-->>C: approved, ledger account
  C->>L: PlaceHold (funds checked in the same statement)
  L-->>C: hold placed
  C->>C: store the reply and the outbox event
  C-->>N: 0110 approved (DE39 = 00)
  Note over C,L: No decision within 80 ms answers 91. The row is marked void_pending first, then a loop releases the hold and the reservation.
```

### One day close

```mermaid
sequenceDiagram
  participant O as drizzlectl, Close the day now or the daily schedule
  participant PR as pour
  participant N as network-sim
  participant L as ledger
  participant T as treasury
  participant S as signer
  participant R as recon
  participant M as merchant wallet
  O->>N: close the business day (cut the clearing file)
  O->>PR: CloseDay (business date)
  Note over O,PR: Close the day now (CloseNow) and the daily schedule run inside pour, which cuts the day and then starts the close.
  PR->>N: fetch the clearing file
  PR->>L: capture each purchase, post each refund
  PR->>L: expire the holds still open at the end of the day
  PR->>N: fetch the settlement advice and compare the net
  PR->>T: ensure liquidity for the net
  PR->>T: send the settlement transfer
  T->>S: sign the USDC transfer
  T->>T: submit, wait for 10 confirmations
  PR->>L: post the settlement
  PR->>R: run reconciliation for the day
  N->>N: see the net 10 blocks deep, mark the day settled
  N->>M: pay each merchant its share in USDC, one transfer per merchant and day
  Note over PR,R: A blocked day waits for an operator: drizzlectl resume-day, retry-settlement or resolve-unverified.
```

The net is purchases less refunds less interchange. A net of zero settles with nothing paid, and a negative net is a receivable. Once the net arrives, network-sim pays each merchant its captures less refunds less interchange less the acquirer fee (0.50% of captures, rounded down to the cent). The state lists are in [docs/architecture.md](docs/architecture.md).

## Quick start

You need Docker, Make, Go and a POSIX shell (Git Bash on Windows). Everything runs locally.

```sh
git clone https://github.com/Dentsun/drizzle-and-pour.git
cd drizzle-and-pour
make demo
```

`make demo` starts Postgres, Kafka, Temporal, the observability stack, an Anvil chain with a mock USDC token and every service in Docker Compose. It builds `drizzlectl` into `bin/` and plays one customer's story:

1. Ada signs up and gets a card.
2. Her bank sends $100.00 by ACH.
3. She taps $4.50 for a coffee. The issuer holds it.
4. Three taps are declined: more than she has, a blocked category, over her daily limit.
5. The same coffee sent three more times is still one purchase.
6. The merchant clears it at $5.40 with a tip, the day closes and treasury pays the net in USDC.

It ends by printing her balance and four links: the dashboard at `http://127.0.0.1:8092`, the ops view at `/ops/days`, Grafana and the Temporal UI. Sign in to the dashboard as `ada@example.test`. The script names the file that holds the generated password.

Running `make demo` again is safe and changes nothing. To stop everything and start the story over:

```sh
make down STACKS="postgres kafka temporal obs chain services"
```

To check the code, run `make lint` and `make test`. The other checks are in [docs/development.md](docs/development.md).

## Part of a three-project ecosystem

| Project | What it is | How it connects |
| --- | --- | --- |
| **Drizzle and Pour** (this repository) | Card issuer processor | Issues the cards and runs the acquirer API |
| [Allowance](https://github.com/Dentsun/allowance) | A spending gateway for AI agents. Each agent gets its own USDC wallet for x402 sellers, and a connected card issuer adds a card to it | Calls this project's sub-account API. Drizzle is the first issuer |
| [Shop3](https://github.com/Dentsun/shop3) | A storefront for AI agents. It sells goods in USD by card through ACP-shaped checkout sessions, and NFTs in USDC over x402 | Charges cards through the acquirer API on `network-sim` |

The ecosystem diagram is in [docs/architecture.md](docs/architecture.md).

## Documentation

- [docs/reference.md](docs/reference.md): the services, apps and simulators, the public APIs, and what v1 covers and leaves out.
- [docs/development.md](docs/development.md): repository layout, tests and checks, hosting, contributing rules and milestones.
- [docs/architecture.md](docs/architecture.md): events, state machines and the tables each service owns.
- [docs/demo-script.md](docs/demo-script.md) and [docs/scenarios.md](docs/scenarios.md): the demo steps and every acceptance scenario, each with its test.
- [docs/hosting.md](docs/hosting.md): hosting the stack on one small VM.
- [docs/ledger-design.md](docs/ledger-design.md): how the ledger works.
- [docs/adr/README.md](docs/adr/README.md): the architecture decision records.
- [AGENTS.md](AGENTS.md), [DECISIONS_AND_ARCHITECTURE.md](DECISIONS_AND_ARCHITECTURE.md) and [GLOSSARY.md](GLOSSARY.md): the rules, the design record and the terms.

## Stack

Go monorepo, PostgreSQL 18, gRPC with Buf, Kafka with a transactional outbox and Debezium, Temporal workflows, `moov-io/iso8583`, `go-ethereum` with Anvil and a mock USDC contract (Foundry), SoftHSM2 for keys, OpenTelemetry with Tempo, Prometheus and Grafana, `templ` and htmx for the dashboard.

## Licence

[Apache-2.0](LICENSE)

# Drizzle and Pour

A card issuer processor that settles in USDC. **Drizzle** approves or declines each card tap in real time against its own double-entry ledger. **Pour** clears the day's spending, settles it with the card network in USDC and reconciles the ledger against the clearing file and the chain. The cardholder sees a USD account and a normal card; the stablecoin only moves underneath.

It is a portfolio project. It runs end to end on a local chain and a simulated card network and bank, and it is testnet only: no real cards, no real money.

## Why it is interesting

- **Money stays correct when things repeat or crash.** A repeated tap, a repeated posting or a repeated on-chain transfer has the effect of one. Chaos tests kill treasury, the ledger and pour at chosen points and check that the money still moves once.
- **Checks happen where the data is.** The ledger refuses a hold that would take available funds below zero inside the same statement, so two taps cannot both pass a check that only one of them can afford (INV-4).
- **The invariants are tested, not just stated.** Every ledger transaction balances, the trial balance is zero, entries are append-only, and reconciliation matches ledger, clearing file and chain each day (INV-1 to INV-9, listed in [AGENTS.md](AGENTS.md)).
- **Real protocols.** ISO 8583 over TCP for the card network, gRPC with Buf-managed protobuf contracts, a transactional outbox streamed to Kafka by Debezium, Temporal workflows for the day close, and a signer that keeps keys in an HSM behind PKCS#11, reached by treasury over mutual TLS.

## What you can run

`make demo` starts the stack in Docker Compose and plays one customer's story through the `drizzlectl` CLI: she signs up, a bank transfer funds her account, a coffee is held and then cleared with a tip, three taps are declined, a repeated send is recognised, and the day closes with the net paid in USDC on a local chain. The script prints links to the dashboard, the ops view, Grafana and the Temporal UI. Steps are in [docs/demo-script.md](docs/demo-script.md).

The same stack runs hosted on one small VM: [docs/hosting.md](docs/hosting.md).

## Where it fits

Two sibling projects call this one:

- **Allowance** is a spending gateway for AI agents. Each agent gets its own USDC wallet for x402 sellers, and connecting a card issuer adds a card to it. Drizzle is the first issuer; the card comes through Drizzle's sub-account API.
- **Shop3** is a storefront for AI agents. It sells goods in USD by card through ACP-shaped checkout sessions, and NFTs in USDC over x402. It charges cards through Drizzle's acquirer API on `network-sim`.

The ecosystem diagram is in [docs/architecture.md](docs/architecture.md).

## Two paths: Drizzle and Pour

| Name | What it does | When | Services |
| --- | --- | --- | --- |
| **Drizzle** | Authorization: one decision per tap | Real time, target under 100 ms at p99 | `card-auth`, `policy`, `accounts-api`, and holds in `ledger` |
| **Pour** | Clearing, settlement, treasury, reconciliation | Next day and day close | `pour`, `treasury`, `signer`, `recon`, and postings in `ledger` |

## System overview

Each box is a component in this repository. The simulated outside world is grouped on its own. Arrows point from caller to callee.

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

Only the main calls are drawn. Left out to keep the picture readable: `accounts-api` asks `treasury` for deposit addresses, `treasury` posts to the ledger and uses `bank-sim` for the ramp, `pour` calls `policy`, `recon` reads from `treasury`, and the apps also call `pour` and fund accounts in the ledger as an operator.

Events are not drawn either. Each service that changes money or cards writes an event to its own outbox table; Debezium streams them to Kafka, and `policy`, `accounts-api` and `recon` consume them. Other read-only and ops calls are not drawn: for example `recon` reads the settlement advice from `network-sim` and the replication slots' lag through a `pg_monitor`-only login, the dashboard sends its Add funds transfers to `bank-sim`, reads their status back, and reads the ledger, pour and recon over ops gRPC (the dashboard's payment page also reads a payment's merchant payout from `network-sim`'s control API, drawn above), and `drizzlectl` drives most of the components. The event topics are in [docs/architecture.md](docs/architecture.md).

## Drizzle: one tap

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

## Pour: one day close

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

The net is purchases less refunds less interchange. A net of zero settles with nothing paid, and a negative net is a receivable. Once the net arrives, network-sim pays each merchant its captures less refunds less interchange less the acquirer fee (0.50% of captures, rounded down to the cent). Full state lists are in [docs/architecture.md](docs/architecture.md).

## Repository layout

One Go module, laid out so each component reads like its own repository ([ADR 0001](docs/adr/0001-service-centric-monorepo-layout.md)). Every component folder has a README covering its job, interfaces, data and failure modes.

```text
services/        the eight Drizzle and Pour services
  <svc>/
    cmd/<svc>/   entry point
    internal/    private code: no other component can import it
    db/          the service's own migrations and queries
    README.md
sims/            network-sim and bank-sim: the simulated outside world
apps/            dashboard and drizzlectl
platform/        shared Go packages, no business rules
proto/, gen/     gRPC and event contracts, generated code
contracts/       Foundry project for the mock USDC token
deploy/          Docker Compose, Kustomize manifests (k8s) and the hosted overlay
test/            end-to-end, chaos, contracts, k8s, load, observability, stack, docs and browser (ui) suites
docs/            the demo script, the scenarios by test name, hosting, and the architecture notes
docs/adr/        architecture decision records
```

Boundary rules are in [AGENTS.md](AGENTS.md). The design record is [DECISIONS_AND_ARCHITECTURE.md](DECISIONS_AND_ARCHITECTURE.md), and the terms are in [GLOSSARY.md](GLOSSARY.md).

## What v1 covers

- ISO 8583 authorizations (0100 and 0110, 0400 and 0410, 0800) over TCP, with holds, increments, partial and full reversals, duplicate handling and concurrency safety.
- The card lifecycle: tips, incrementals, partial and multiple clearings, force posts, hold expiry, reversals and refunds.
- Interchange, earned the way an issuer earns it: `network-sim` prices each purchase at the day's cut from a rule table (agent card, ticket size, merchant category, card presence), and a refund takes back its share. The rates are modelled, not real (ADR 0088, 0099, 0100).
- Daily net settlement paid in USDC on the local chain or Base Sepolia, with confirmation tracking and a retry path for a failed transfer (ADR 0074, 0081).
- USD account mode: fund by a mock ACH transfer or by sending testnet USDC, with a just-in-time ramp behind the scenes (ADR 0089 to 0091).
- Daily reconciliation of ledger, clearing file, chain and bank, with an exception queue and invariant INV-8 (ADR 0075, 0092).
- Sub-accounts with their own card range, spending rules and an acquirer API that an outside merchant calls from its server. The payer's browser sends the card straight to `network-sim` for a one-time token (ADR 0077, 0087, 0101).
- Idempotency and crash safety, shown by the chaos tests (`make test-chaos`).
- Operations: an ops view on the dashboard, Grafana dashboards and alerts, traces in Tempo, and the `drizzlectl` CLI.
- Hosting: one k3s node or one VM with Compose behind Caddy, with mutual TLS between treasury and signer, basic auth at the edge and nightly resets of the demo data (ADR 0083, 0103 to 0105).

## Run the demo

For the video, [docs/demo-script.md](docs/demo-script.md) has the steps, what to say, and the test behind each; [docs/scenarios.md](docs/scenarios.md) lists every acceptance scenario by test name.

`make demo` starts the whole local stack in Compose (Postgres, Kafka, Temporal, the observability stack, Anvil with the mock token and every service), builds `drizzlectl` into `bin/` and runs [`scripts/demo.sh`](scripts/demo.sh). It needs Docker, Make and a POSIX shell (Git Bash on Windows). The script calls `drizzlectl` and nothing else, and tells one story ([ADR 0093](docs/adr/0093-make-demo-is-a-script-over-drizzlectl.md)):

1. Ada signs up and gets a card.
2. Her bank sends $100.00 by ACH, and the script waits until it is posted.
3. She taps $4.50 for a coffee, and the issuer holds it.
4. Three taps are declined: more than she has, a blocked category, over her daily limit.
5. The same coffee sent three more times is still one purchase.
6. The merchant clears it at $5.40 with a tip, the day is closed, and treasury pays the net in USDC on the local chain.
7. The script prints her balance and the links: the dashboard (sign in as `ada@example.test`; the generated password is in the state file the script names), the ops view, Grafana and the Temporal UI.

Running it again is safe. Sign-up replays by email, the bank transfer, the coffee tap and the clearing record carry keys derived from Ada's account and card, and the closed day is remembered, so the second run repeats the checks and changes nothing. The API shows a card number once, so the script keeps the card, the password and the closed day in an owner-only file under `~/.config/drizzlectl-demo/` (set `DRIZZLE_DEMO_STATE` to move it). After `make down STACKS="postgres kafka temporal obs chain services"` the file no longer matches the new database, and the story starts over. `make demo-check` checks the script's syntax and line endings and runs as part of `make test`.

## Host the demo

`docs/hosting.md` is the convention; `deploy/hosted` is the overlay (see its [README](deploy/hosted/README.md)). One command takes a bare Ubuntu arm64 VM to Drizzle, Allowance and Shop3 on one k3s node: `deploy/hosted/install/deploy.sh` ([install README](deploy/hosted/install/README.md)), after `make hosted-secrets` writes the Secrets and prints the basic-auth password once. A host where k3s does not fit runs the same stack on Compose behind Caddy (`deploy/hosted/compose/install.sh`).

Public: the dashboard, `accounts-api`, the acquirer API on `network-sim` and read-only Grafana. Behind one basic-auth password: the Temporal UI, the rest of `network-sim` and the dashboard's `/ops`. The table in `docs/hosting.md` is the only list of exposed paths, and `test/k8s` fails when the manifests and that table differ.

What is not yet run: the k3d check, the VM install, Let's Encrypt and the Base Sepolia settlement. `docs/hosting.md` lists what else is still to do.

## Stack

Go monorepo, PostgreSQL 18, gRPC with Buf, Kafka with a transactional outbox and Debezium, Temporal workflows, `moov-io/iso8583`, `go-ethereum` with Anvil and a mock USDC contract (Foundry), SoftHSM2 for keys, Caddy for the Compose fallback's edge, OpenTelemetry with Tempo, Prometheus and Grafana, `templ` and htmx for the dashboard, and Playwright for the browser tests. The module's libraries are in `go.mod`, and the decisions behind them are in [docs/adr/README.md](docs/adr/README.md).

## Checks

CI ([ADR 0025](docs/adr/0025-ci-pipeline.md)) gives a pull request into `dev` the fast jobs: generated code, lint and unit tests. A release pull request into `main`, and a manual run (`workflow_dispatch`), adds the Docker integration suite. `buf breaking` runs against `main` only and never blocks ([ADR 0113](docs/adr/0113-ci-fast-job-on-dev-docker-suites-on-main.md), which amends [ADR 0026](docs/adr/0026-ci-runs-only-on-release-pull-requests.md)). Run all of them locally before every pull request into `dev`:

- `make tools` once, then `make check-gen` (generated code is current), `make lint` and `make test`.
- `make up STACKS="postgres temporal obs"` starts only the named Compose parts before `make test-int`.
- `make up STACKS="postgres kafka temporal obs services"` starts the Drizzle services as containers (opt-in; see [deploy/compose](deploy/compose/README.md)). Then `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` runs the end-to-end scenarios against them. `make test-e2e` alone starts the services itself.
- `make test-burst-report` runs the three same-card burst report tests (twenty taps on one card, each with its trace) at card-auth's production budgets. They skip under `make test-e2e` and `DRIZZLE_E2E_EXTERNAL=1`, which set other budgets, so this is how they run. Needs the host stack and no `DRIZZLE_CARD_AUTH_*` budget variables in the shell.
- `make test-chaos` runs the crash tests on a fresh stack. It kills treasury, the ledger and pour at their crash points (`DRIZZLE_*_CRASH_POINT`, one exit each, a marker file stops a second run) and checks that the money still moves once.
- `make load` runs 100 taps a second for five minutes against the real services and fails if p99 is over 100 ms, p50 is over 25 ms, any tap errors or declines, or the ledger's invariant check breaks (ADR 0049).
- `go test ./test/docs/...` checks that the Markdown cites no private spec, names only `make` targets and `DRIZZLE_` variables that exist, and that the scenario list and the demo script name only tests that exist.

`drizzlectl close-day` closes a business day by hand: it cuts the clearing file at `network-sim` and has `pour` post it.

## Milestones

| Milestone | Scope | Status |
| --- | --- | --- |
| M0 | Foundations: Compose stacks, platform packages, CI, spikes | Built |
| M1 | Ledger | Built |
| M2 | Authorization (Drizzle) | Built |
| M3 | Clearing (Pour, part 1) | Built |
| M4 | Treasury | Built |
| M5 | Settlement and reconciliation (Pour, part 2) | Built |
| M6 | USD account mode, ACH and ramp | Built |
| M7 | Demo, hosting and operations | Built; the k3d check, the VM install and testnet runs are still to do |

## Out of scope for v1

Agent payments (Allowance), self-custody funding, real money or mainnet, KYC and AML, EMV, PIN and 3-D Secure, disputes and chargebacks, multi-currency, high availability.

## Licence

[Apache-2.0](LICENSE)

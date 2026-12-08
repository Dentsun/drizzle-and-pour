# Drizzle and Pour

A stablecoin-settled card issuer processor. It approves card taps in real time against its own double-entry ledger (Drizzle) and pays the card network in USDC at day end (Pour). The customer sees a USD account and a normal card; USDC only moves underneath.

> Status: the ledger, authorization (M1, M2), clearing (M3), treasury (M4), on-chain settlement with reconciliation (M5), USD account mode with a simulated bank, ACH and the just-in-time ramp (M6) are built and run end to end on a local chain (Anvil with a mock USDC) and a simulated bank (bank-sim). The M7 work (agent sub-accounts, interchange rules, crash tests, the hosted setup) is built; the hosted setup's k3d check and the VM install are still to run (see `docs/hosting.md`). Testnet only, no real cards or money.

## Two paths: Drizzle and Pour

| Name | What it does | When | Services |
| --- | --- | --- | --- |
| **Drizzle** | Authorization: one decision per tap | Real time, under 100 ms | `card-auth`, `policy`, `ledger` (holds), `accounts-api` |
| **Pour** | Clearing, settlement, treasury, reconciliation | Next day and end of day | `pour`, `treasury`, `signer`, `recon`, `ledger` (postings) |

## System overview

Blue is Drizzle, orange is Pour, green is the ledger, grey is the simulated outside world, violet is the apps that call in (Shop3 and Allowance are separate projects). Arrows are the main synchronous calls (gRPC, REST, ISO 8583 over TCP), pointing from caller to callee.

```mermaid
flowchart TB
  classDef sim fill:#f1f5f9,stroke:#64748b,color:#0f172a
  classDef app fill:#ede9fe,stroke:#7c3aed,color:#0f172a
  classDef dz fill:#dbeafe,stroke:#2563eb,color:#0f172a
  classDef pr fill:#ffedd5,stroke:#ea580c,color:#0f172a
  classDef led fill:#dcfce7,stroke:#16a34a,stroke-width:3px,color:#0f172a

  subgraph world["OUTSIDE WORLD, simulated"]
    net["network-sim<br/>card network"]:::sim
    bank["bank-sim"]:::sim
    chain[("Anvil, or Base Sepolia<br/>USDC")]:::sim
  end

  subgraph drizzle["DRIZZLE"]
    ca["card-auth"]:::dz
    pol["policy"]:::dz
    api["accounts-api"]:::dz
  end

  subgraph pour["POUR"]
    pr["pour"]:::pr
    tre["treasury"]:::pr
    rec["recon"]:::pr
    sig["signer<br/>SoftHSM keys"]:::pr
  end

  led[("ledger<br/>double-entry source of truth")]:::led
  apps["dashboard and drizzlectl<br/>web UI and CLI"]:::app
  shop["Shop3<br/>outside merchant"]:::app
  allow["Allowance<br/>agent platform"]:::app

  net -->|"ISO 8583"| ca
  bank -->|ACH| api
  shop -->|"acquirer API, REST<br/>(payment tokens from the payer's browser)"| net
  net -->|"watches its settlement wallet"| chain
  allow -->|"sub-account API, client token"| api
  ca --> pol
  ca -->|holds| led
  api --> led

  pr -->|"clearing file"| net
  pr -->|"capture, post"| led
  pr -->|"liquidity, settlement transfer"| tre
  pr -->|"run recon"| rec
  rec -->|"on-chain balances"| tre
  rec -->|statement| bank
  tre -->|"sign, mTLS"| sig
  tre -->|USDC| chain
  tre -->|"deposits, sweeps"| led
  tre -->|ramp| bank

  apps --> api
  apps --> pr
  apps -->|"operator funding"| led

  style world fill:#f8fafc,stroke:#94a3b8,stroke-dasharray:5 5
  style drizzle fill:#eff6ff,stroke:#2563eb,stroke-width:2px
  style pour fill:#fff7ed,stroke:#ea580c,stroke-width:2px
```

Not drawn, to keep the picture readable:

- **Events:** `card-auth`, `ledger`, `accounts-api`, `treasury`, `pour` and `recon` each write events to their own outbox table, and Debezium publishes them to Kafka. `policy`, `ledger`, `recon` and `accounts-api` consume them (accounts-api reads card events for activity and merchant names, ADR 0096), and the dashboard will use them for live updates (from M7; v0 polls `accounts-api`, ADR 0058).
- **Read-only and ops calls:** `recon` reads `ledger`, `treasury`, `pour` and `bank-sim`. The dashboard reads `accounts-api` (v0, ADR 0058) and sends its Add funds transfers to `bank-sim`; its ops view reads `ledger`, `pour` and `recon` and moves a blocked day through `pour` (ADR 0095). `drizzlectl` also drives `recon`, `network-sim` and `bank-sim`, and funds accounts by posting to `ledger` over gRPC (operator funding, ADR 0056) or by an ACH transfer from `bank-sim` (`fund --via ach`).
- **Internal links:** treasury to signer is the one mutual-TLS link (ADR 0083): the signer, which holds the keys, answers only a client with treasury's certificate. Every other internal link is plaintext inside the private network.
- **Smaller calls:** `accounts-api` asks `treasury` for deposit addresses, `pour` asks `policy` to resolve force posts, `pour` runs `recon`, and `recon` reads the bank statement.

### Drizzle: one tap

```mermaid
sequenceDiagram
  participant N as network-sim
  participant C as card-auth
  participant P as policy
  participant L as ledger
  N->>C: 0100 authorization request
  C->>C: claim the dedupe row (DE32 + DE11 + DE7)
  C->>P: Authorize (card, limits, category)
  P-->>C: approved, ledger account
  C->>L: PlaceHold (atomic funds check + hold)
  L-->>C: hold placed
  C->>C: store reply + outbox event
  C-->>N: 0110 approved (DE39 = 00)
  Note over C,L: Under 100 ms end to end. No decision within 80 ms means code 91: the row is marked void_pending first, then a loop releases the hold and the reservation.
```

### Pour: one day close

```mermaid
sequenceDiagram
  participant O as drizzlectl
  participant PR as pour (DailyClose)
  participant N as network-sim
  participant P as policy
  participant L as ledger
  participant T as treasury
  participant S as signer
  participant CH as chain
  participant R as recon
  O->>N: close the business day (cut the clearing file and the advice)
  O->>PR: CloseDay(business date)
  PR->>N: fetch clearing file
  PR->>P: ResolveCard per record
  PR->>L: CaptureHold per purchase (tips, partials, force posts), PostTransaction per refund (its interchange take-back posts on the same transaction)
  PR->>L: ExpireHolds (as of the end of the business date)
  PR->>PR: compute the day's net (purchases - refunds - interchange, where the interchange is net of refunds' take-backs)
  PR->>N: fetch the settlement advice, compare its net
  Note over PR: net zero: settled, nothing paid. Negative: receivable. Either way straight to recon
  PR->>T: EnsureLiquidity (liq:date): net plus buffer on chain?
  Note over PR,T: short: treasury's Ramp order (ramp:liq:date) debits the bank once and the mock provider sends the shortfall; the close waits for it. A failed order blocks the day (liquidity_shortfall, ramp_failed) until an operator tops treasury up and resumes
  PR->>T: SendSettlement (settlement:date), batch settling
  T->>S: sign the USDC transfer
  T->>CH: submit, wait 10 confirmations
  PR->>T: GetTransfer until confirmed
  PR->>L: post settlement (stl:date), batch settled
  O->>PR: GetBatch until settled, receivable or blocked
  CH-->>N: payment seen at 10 confirmations
  PR->>N: GET /v1/settlements/date until settled (bounded wait)
  PR->>R: Run (recon:date): records, transfer, advice, assets, bank, INV-8
  Note over O,R: an unknown card, an advice mismatch, a failed, cancelled or unverified transfer blocks the batch until drizzlectl resume-day (ResumeDay) re-runs the step's checks. After transfer_failed or transfer_cancelled, drizzlectl retry-settlement (RetrySettlement) pays the day once more under settlement:date:n. After transfer_unverified, drizzlectl resolve-unverified (ResolveUnverified) has treasury confirm the transfer or spend its nonce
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
deploy/          Docker Compose, the Kustomize manifests (k8s) and the hosted overlay (hosted)
test/            end-to-end, chaos, load, manifest, documentation and browser (ui) suites
docs/adr/        architecture decision records
docs/            the demo script, the acceptance scenarios by test name, and the hosting convention
```

Boundary rules are in [AGENTS.md](AGENTS.md).

## What v1 covers

- ISO 8583 authorizations (0100/0110, 0400/0410) over TCP, with holds, duplicate handling and concurrency safety
- Full card lifecycle: tips, incrementals, partial and multiple clearings, force posts, hold expiry, reversals, refunds
- Interchange the way an issuer earns it: `network-sim` prices each purchase at the day's cut from a rule table (agent card, small ticket, merchant category, card presence), and a refund takes back its share of its purchase's interchange, to the cent. The rates are modelled, not real. Sub-account cards come from their own number range (`999943`), which is how the network recognises an agent card
- Daily net settlement paid in USDC on Base Sepolia, with confirmation tracking; the net is purchases less refunds less interchange, and it matches the network's advice to the cent
- USD account mode: fund by mock ACH or by sending testnet USDC, with just-in-time ramp behind the scenes
- Daily three-way reconciliation (ledger, clearing, chain) with an exception queue
- Idempotency and crash safety: no double hold, posting or on-chain transfer, shown by chaos tests that kill treasury, the ledger and pour at a chosen point
- Agent sub-accounts, with their own card range, rules and an acquirer API that an outside merchant uses
- Demo surface: web dashboard and the `drizzlectl` CLI, and a hosted setup on one VM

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

What is reachable from outside:

| Path | Access |
| --- | --- |
| The dashboard, `accounts-api`, and the acquirer API on `network-sim` (`/v1/acquirer/`) | Public. The acquirer API wants a merchant's API key; sign-up and log-in are rate limited |
| Grafana | Public and read-only: visitors are anonymous Viewers, with no log-in. The dashboards are at `https://grafana.drizzle.<domain>` |
| The Temporal UI, the rest of `network-sim` (its control API), and the dashboard's `/ops` | Basic auth, one password |
| `pour` and `recon` (ops gRPC), `ledger`, `policy`, `card-auth`, `signer`, `treasury`, `bank-sim`, Postgres, Kafka | No route. The ops gRPC checks basic auth inside the service |

The table in `docs/hosting.md` is the only list of exposed paths, and `test/k8s` fails when the manifests and that table differ. A nightly job resets the demo databases and seeds Ada's story, and a second one sends load. The k3d check, the VM install, Let's Encrypt and the Base Sepolia settlement have not been run, and `docs/hosting.md` lists what else.

## Stack

Go monorepo, PostgreSQL, gRPC, Kafka with a transactional outbox, Temporal workflows, `moov-io/iso8583`, `go-ethereum` with Anvil, SoftHSM2 for keys, and OpenTelemetry with Grafana.

## Checks

CI ([ADR 0025](docs/adr/0025-ci-pipeline.md)) runs generated-code, lint, unit and integration checks on release pull requests into `main` only ([ADR 0026](docs/adr/0026-ci-runs-only-on-release-pull-requests.md)); run them locally before every pull request into `dev`. Locally: `make tools` once, then `make check-gen` (generated code is current), `make lint`, `make test`. `make up STACKS="postgres temporal obs"` starts only the named Compose parts before `make test-int`. The Drizzle services run as containers with `make up STACKS="postgres kafka temporal obs services"` (opt-in; see [deploy/compose](deploy/compose/README.md)), and `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` runs the end-to-end scenarios (cards, sub-accounts and clearing) against them. `make test-e2e` alone starts the services itself, with Postgres, Kafka, Temporal and the observability stack in Compose. `make test-chaos` runs the crash tests on a fresh stack: it kills treasury, the ledger and pour at their crash points (`DRIZZLE_*_CRASH_POINT`, one exit each, a marker file stops a second) and checks that the money still moves once. `go test ./test/docs/...` checks that the Markdown cites no private spec, names only `make` targets and `DRIZZLE_` variables that exist, and names only tests that exist. `drizzlectl close-day` closes a business day by hand: it cuts the clearing file at network-sim and has `pour` post it.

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
| M7 | Demo and deploy (built; the k3d check, the VM install and testnet runs are still to do) |

## Out of scope for v1

Agent payments (Allowance), self-custody funding, real money or mainnet, KYC/AML, EMV/PIN/3-D Secure, disputes and chargebacks, multi-currency, high availability.

## Licence

[Apache-2.0](LICENSE)

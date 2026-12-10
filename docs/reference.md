# Reference

What each part of Drizzle and Pour is, what it exposes and how it is configured. The [README](../README.md) is the short version. Each component folder has its own README with its job, interfaces, data and failure modes, and that README is the full account.

## Services

Eight services. Drizzle is the real-time authorization path and Pour is clearing, settlement, treasury and reconciliation (see the table in the [README](../README.md#how-it-works)).

| Service | Job |
| --- | --- |
| [`accounts-api`](../services/accounts-api/README.md) | The public REST API and the bank webhook. Owns customers, accounts, cards and sub-accounts, issues JWTs and publishes the account, card and sub-account events `policy` builds its read model from. |
| [`card-auth`](../services/card-auth/README.md) | The ISO 8583 endpoint. Turns 0100 (authorizations and incrementals), 0400 and 0800 messages into decisions and replies, inside 80 ms. |
| [`policy`](../services/policy/README.md) | Every authorization rule except the funds check, plus the daily-limit counter. |
| [`ledger`](../services/ledger/README.md) | Double-entry postings, holds and balances. The source of truth for money. It knows no business rules. |
| [`pour`](../services/pour/README.md) | Clearing and settlement. Runs the `DailyClose` Temporal workflow. |
| [`treasury`](../services/treasury/README.md) | The only service that touches the chain. Watches deposits, sweeps them, checks liquidity, runs the ramp and sends settlement. |
| [`signer`](../services/signer/README.md) | Holds keys in SoftHSM2 and signs for `treasury` only. Keys never leave the HSM. |
| [`recon`](../services/recon/README.md) | The daily match of the ledger against the chain, the network's advice and the bank, the backing check INV-8, and the exception queue. |

## Simulators

The outside world. They use only the public interfaces, and no service imports their code.

| Simulator | Job |
| --- | --- |
| [`network-sim`](../sims/network-sim/README.md) | Plays merchant, acquirer and card network. It talks to Drizzle as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet. After a day settles it pays each merchant its captures less refunds less interchange less the acquirer fee (0.50% of captures, rounded down to the cent), one transfer per merchant and day. |
| [`bank-sim`](../sims/bank-sim/README.md) | Plays Drizzle's bank. Holds one account for Drizzle and remembers everything it did, so a restart cannot send money twice. |

## Apps

| App | Job |
| --- | --- |
| [`dashboard`](../apps/dashboard/README.md) | Server-rendered pages: sign up, log in, add funds, the balance summary, sub-accounts, transactions and API clients, and the operator's ops view under `/ops` (days, money, exceptions, the payment timeline and one page per payment). It is a thin client of the public REST API and holds no state. |
| [`drizzlectl`](../apps/drizzlectl/README.md) | The operator command line. It drives most of the components, and `scripts/demo.sh` (`make demo`) plays a whole story through it. `drizzlectl close-day` closes a business day by hand: it cuts the clearing file at `network-sim` and has `pour` post it. |

## Interfaces

- **Public REST:** `accounts-api`, including the sub-account API that Allowance calls with an API client token.
- **Acquirer API:** on `network-sim`. An outside merchant, such as Shop3, calls it from its server. The payer's browser sends the card straight to `network-sim` for a one-time token, so the card number never reaches the merchant.
- **Card network:** ISO 8583 over TCP into `card-auth`.
- **Internal:** gRPC with Buf-managed protobuf contracts in `proto/` (generated code in `gen/`), and events through a transactional outbox streamed to Kafka by Debezium. The event topics, the state machines and the tables each service owns are in [architecture.md](architecture.md).

## Configuration

Every setting is an environment variable named `DRIZZLE_<SERVICE>_<SETTING>`. [`env.example`](../env.example) lists them with their defaults, which already work with `make up`. Copy values into your shell or a local `.env`, and never commit one. Local default addresses:

| Component | Setting | Default |
| --- | --- | --- |
| `ledger` (gRPC) | `DRIZZLE_LEDGER_ADDR` | `:9101` |
| `accounts-api` (REST) | `DRIZZLE_ACCOUNTS_ADDR` | `127.0.0.1:8090` |
| `network-sim` | `DRIZZLE_NETWORK_SIM_ADDR` | `127.0.0.1:8091` |
| `dashboard` | `DRIZZLE_DASHBOARD_ADDR` | `127.0.0.1:8092` |
| `card-auth` (ISO 8583) | `DRIZZLE_CARD_AUTH_ADDR` | `127.0.0.1:8583` |
| `policy` | `DRIZZLE_POLICY_ADDR` | `127.0.0.1:9111` |
| `pour` | `DRIZZLE_POUR_ADDR` | `127.0.0.1:9121` |
| `treasury` | `DRIZZLE_TREASURY_ADDR` | `127.0.0.1:9131` |
| `signer` | `DRIZZLE_SIGNER_ADDR` | `127.0.0.1:9141` |
| `recon` | `DRIZZLE_RECON_ADDR` | `127.0.0.1:9151` |
| `bank-sim` | `DRIZZLE_BANK_SIM_ADDR` | `127.0.0.1:9161` |

`DRIZZLE_DEMO_STATE` moves the file where `make demo` keeps Ada's card, her password and the closed day (by default an owner-only file under `~/.config/drizzlectl-demo/`). The `DRIZZLE_*_CRASH_POINT` variables are for the chaos tests only: each makes one service exit once at a chosen point, and a marker file stops a second run.

## What the overview leaves out

The system overview in the [README](../README.md#system-overview) draws only the main calls. Left out to keep the picture readable: `accounts-api` asks `treasury` for deposit addresses, `treasury` posts to the ledger and uses `bank-sim` for the ramp, `pour` calls `policy`, `recon` reads from `treasury`, and the apps also call `pour` and fund accounts in the ledger as an operator.

Events are not drawn either. Each service that changes money or cards writes an event to its own outbox table; Debezium streams them to Kafka, and `policy`, `accounts-api` and `recon` consume them. Other read-only and ops calls are not drawn: for example `recon` reads the settlement advice from `network-sim` and the replication slots' lag through a `pg_monitor`-only login, the dashboard sends its Add funds transfers to `bank-sim`, reads their status back, and reads the ledger, pour and recon over ops gRPC (the dashboard's payment page also reads a payment's merchant payout from `network-sim`'s control API, drawn in the overview), and `drizzlectl` drives most of the components. The event topics are in [architecture.md](architecture.md).

## What v1 covers

- ISO 8583 authorizations (0100 and 0110, 0400 and 0410, 0800) over TCP, with holds, increments, partial and full reversals, duplicate handling and concurrency safety.
- The card lifecycle: tips, incrementals, partial and multiple clearings, force posts, hold expiry, reversals and refunds.
- Interchange, earned the way an issuer earns it: `network-sim` prices each purchase at the day's cut from a rule table (agent card, ticket size, merchant category, card presence), and a refund takes back its share. The rates are modelled, not real (ADR 0088, 0099, 0100).
- Daily net settlement paid in USDC on the local chain or Base Sepolia, with confirmation tracking and a retry path for a failed transfer (ADR 0074, 0081). The net is purchases less refunds less interchange. A net of zero settles with nothing paid, and a negative net is a receivable.
- USD account mode: fund by a mock ACH transfer or by sending testnet USDC, with a just-in-time ramp behind the scenes (ADR 0089 to 0091).
- Daily reconciliation of ledger, clearing file, chain and bank, with an exception queue and invariant INV-8 (ADR 0075, 0092).
- Sub-accounts with their own card range, spending rules and an acquirer API that an outside merchant calls from its server. The payer's browser sends the card straight to `network-sim` for a one-time token (ADR 0077, 0087, 0101).
- Idempotency and crash safety, shown by the chaos tests (`make test-chaos`).
- Operations: an ops view on the dashboard, Grafana dashboards and alerts, traces in Tempo, and the `drizzlectl` CLI.
- Hosting: one k3s node or one VM with Compose behind Caddy, with mutual TLS between treasury and signer, basic auth at the edge and nightly resets of the demo data (ADR 0083, 0103 to 0105).

## Out of scope for v1

Agent payments (Allowance), self-custody funding, real money or mainnet, KYC and AML, EMV, PIN and 3-D Secure, disputes and chargebacks, multi-currency, high availability.

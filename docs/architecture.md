# Architecture: events, state machines and schemas

The system overview and the two main flows (one tap, one day close) are in the [README](../README.md) (ADR 0005). This page holds the rest: how events leave the services, the state machines of holds, authorization messages, settlement batches and transfers, and the tables each service owns. Diagrams are Mermaid. Update the matching diagram in the same change as any change to a service boundary or schema.

The schemas are read from each service's migrations, applied in order. Each service has its own database and role. Amounts are `bigint` minor units (cents for USD, base units for USDC), never floats (ADR 0017).

## Ecosystem

Three portfolio projects work together. This repository is the issuer processor. Allowance is a spending gateway for AI agents, and Shop3 is a storefront for AI agents. The calls that cross into this repository are:

- Allowance calls the sub-account API on `accounts-api` with an API client token (ADR 0051, 0077).
- A payer's browser on a merchant's page posts the card straight to `network-sim` for a one-time payment token, so the card number never reaches the merchant (ADR 0087).
- Shop3's server calls `network-sim`'s acquirer API with the token and its API key (ADR 0050).

```mermaid
flowchart LR
  agent["AI agent (MCP client)"] --> allow["Allowance<br/>spending gateway"]
  allow -->|"checkout sessions, x402"| shop["Shop3<br/>storefront"]
  allow -->|"sub-account API, card tokens"| drizzle["Drizzle and Pour<br/>card issuer processor"]
  shop -->|"acquirer API"| drizzle
  payer["payer's browser"] -->|"payment token"| drizzle
```

## Events

Services that change money or cards write an event to their own `outbox` table in the same transaction as the change (ADR 0022 for the ledger, ADR 0014 for the pattern). Debezium streams each outbox table to Kafka through its own connector (`deploy/compose/debezium/`). A consumer records the event IDs it has handled in its `inbox` table, so a redelivered event does nothing (ADR 0044).

```mermaid
flowchart LR
  ca["card-auth"] -->|"drizzle.auth.v1<br/>card.authorized"| api["accounts-api"]
  api -->|"drizzle.card.v1, drizzle.subaccount.v1"| pol["policy"]
  led["ledger"] -->|"drizzle.hold.v1<br/>hold.released"| pol
  pour["pour"] -->|"drizzle.clearing.v1, drizzle.settlement.v1"| rec["recon"]
  tre["treasury"] -->|"drizzle.transfer.v1"| rec
```

The diagram shows the consumers that exist in code. Publishers without a consumer today: `accounts-api` also writes `drizzle.account.v1` and `drizzle.bank.v1`, `ledger` also writes `drizzle.ledger.v1` (transaction posted and account overdrawn), and `recon` writes `drizzle.recon.v1`. `policy` ignores `hold.placed` and `hold.changed`, and `accounts-api` acts only on `card.authorized`.

Each outbox table has its own Debezium connector (`outbox-accounts`, `outbox-card-auth`, `outbox-ledger`, `outbox-pour`, `outbox-recon`, `outbox-treasury`). The envelope and the trace header travel with the row (ADR 0022, 0031).

## Hold states (ledger)

A hold reserves funds on an account until it is captured, released or expired. One state is active and three are final, so a hold ends in exactly one final state (INV-6); `pending` (below) is a row before any hold. Increments, partial releases and non-final captures change the amounts but keep the hold active. A tombstone is a release that arrives before any hold: it is stored as a `reversed` hold with zero amount, so a late hold cannot be placed afterwards (ADR 0018, 0036). An increment void that arrives before any hold leaves a `pending` row instead: it holds nothing and carries the increment's tombstone, so the late base hold still lands on it and the late increment fails.

```mermaid
stateDiagram-v2
  [*] --> active: PlaceHold
  [*] --> reversed: ReleaseHold before any hold (tombstone)
  [*] --> pending: increment void before any hold
  pending --> active: PlaceHold (late base hold)
  pending --> reversed: ReleaseHold (base, tombstone)
  active --> active: IncrementHold, partial ReleaseHold, CaptureHold (not final)
  active --> captured: CaptureHold (final)
  active --> reversed: ReleaseHold (full)
  active --> expired: ExpireHolds at day close
  captured --> [*]
  reversed --> [*]
  expired --> [*]
```

## Authorization messages (card-auth)

`card-auth` keeps one row per ISO 8583 message, keyed by DE32, DE11 and DE7. The row is the claim that makes a duplicate return the stored reply (INV-5, ADR 0047). A decline is a `done` row with a non-zero response code, not a separate state.

```mermaid
stateDiagram-v2
  [*] --> in_flight: claim the dedupe row
  in_flight --> done: reply stored (approved or declined)
  in_flight --> void_pending: no decision within 80 ms, or a failure (91 sent, then void)
  void_pending --> void_pending: release failed, retry
  void_pending --> voided: hold and reservation released
  done --> [*]
  voided --> [*]
```

## Settlement batch states (pour)

One `settlement_batches` row per business date. `blocked` stops the day until an operator resumes it, retries the transfer or resolves an unverified one (ADR 0064, 0080 to 0082).

```mermaid
stateDiagram-v2
  [*] --> running
  running --> computed: net computed
  running --> blocked: bad file, unknown card
  computed --> blocked: advice mismatch, liquidity short
  blocked --> computed: resumed, checks pass
  computed --> settling: transfer intent sent to treasury
  computed --> settled: net is zero, nothing to pay
  computed --> receivable: net is negative
  settling --> settled: transfer confirmed
  settling --> blocked: transfer failed, cancelled or unverified
  blocked --> settling: operator retries the transfer
  blocked --> settled: transfer confirmed on resume
  settled --> [*]
  receivable --> [*]
```

## Transfer states (treasury)

Each on-chain transfer has one intent key, and a retry reuses it, so a day's settlement is paid once (INV-7, ADR 0073, 0081). `confirmed`, `failed` and `cancelled` are final.

```mermaid
stateDiagram-v2
  [*] --> intent
  intent --> submitted: signed attempt sent
  intent --> cancelled: refused before sending
  submitted --> confirmed: mined, 10 confirmations
  submitted --> failed: reverted
  submitted --> unverified: cannot tell whether it was sent
  unverified --> confirmed: operator finds the original mined
  unverified --> failed: operator finds the original reverted
  unverified --> cancelled: operator finds the cancel mined
  unverified --> cancelling: operator sends a cancel on the same nonce
  cancelling --> confirmed
  cancelling --> failed
  cancelling --> cancelled
  cancelling --> unverified: no result yet
  confirmed --> [*]
  failed --> [*]
  cancelled --> [*]
```

## Ledger schema

Facts (`transactions`, `entries`, `hold_events`, `outbox`) are insert-only (INV-3). `balances` and `holds` are state. Every transaction balances (INV-1), checked when it commits. The ledger's own accounts (for example `treasury_usdc`, `deposit_usdc`, `bank_cash`, `suspense`) are seeded with fixed IDs (ADR 0017, 0020).

```mermaid
erDiagram
  accounts ||--|| balances : "one balance row"
  accounts ||--o{ entries : "posted to"
  transactions ||--|{ entries : "at least two legs"
  transactions o|--o| transactions : "reverses"
  accounts ||--o{ holds : "reserved on"
  holds ||--o{ hold_events : "every change"
```

## Accounts schema

`accounts-api` owns identity, cards, sub-accounts and API clients. The money stays in the ledger; these rows point at it through `ledger_account_id`. `idempotency_keys` is keyed by (scope, key). `subaccount_activity` and `transaction_labels` back the dashboard's read side (ADR 0096).

```mermaid
erDiagram
  customers ||--o{ accounts : "owns"
  customers ||--o{ api_clients : "issues"
  accounts ||--o{ cards : "issued on"
  accounts ||--o{ subaccounts : "holds"
  subaccounts ||--o| cards : "one open card"
  api_clients ||--o{ subaccounts : "created_by_client_id"
  accounts ||--o{ bank_transfers : "moved by"
  subaccounts ||--o{ subaccount_activity : "per day"
```

## Network-sim schema

`network-sim` plays the merchant, the acquirer and the card network. It owns the business date, the clearing files and the acquirer's payment tokens (ADR 0048, 0050, 0063). Synthetic card numbers are held in the clear here, a recorded exception (ADR 0033).

```mermaid
erDiagram
  merchants ||--o{ authorizations : "sent for"
  authorizations ||--o{ reversals : "one per STAN"
  merchants ||--o{ payment_tokens : "redeemable at"
  payment_tokens |o--o| authorizations : "spent by (token_hash)"
  clearing_files ||--o{ clearing_records : "one file per business date"
  clearing_files ||--o{ settlements : "settled by"
  merchants ||--o{ payouts : "paid"
  clearing_files ||--o{ payouts : "one per merchant per day"
```

## Pour schema

`pour` owns clearing intake and the day close. `clearing_records` are matched to holds by lifecycle ID and posted once (ADR 0065), and `settlement_batches` holds the day's net and its state (ADR 0064, 0066).

```mermaid
erDiagram
  clearing_files ||--o{ clearing_records : "one row per record"
  clearing_files ||--o| settlement_batches : "the day's file"
```

## Treasury schema

`treasury` owns the chain side: deposit addresses and the chain scan, the settlement, sweep, cancel and ramp transfers, and the nonces. It never holds a private key; it asks `signer` to sign (ADR 0072, 0073, 0091).

```mermaid
erDiagram
  transfers ||--o{ transfer_attempts : "one row per send"
  deposit_addresses ||--o{ deposits : "matched by address"
```

## Other services

- `policy` owns `spenders`, `limit_usage` (one row per spender and UTC day), `reservations` (`reserved`, `committed` or `released`), `decisions` (unique per lifecycle ID and STAN) and its `inbox` (ADR 0044, 0045).
- `recon` owns `recon_runs`, `pending_items` and `exceptions` (open or resolved) (ADR 0075, 0092). It also reads `pg_replication_slots`, a cluster-wide view, as `drizzle_metrics`, a login with `pg_monitor` and no table grant, for the slot gauges (ADR 0110).
- `signer` owns `keys` (labels and addresses; the private keys stay in SoftHSM2), `allow_list` and an append-only `sign_log` (ADR 0073).
- `bank-sim` owns `transfers`, `returns`, `debits`, the `statement_entries` view and `webhook_deliveries` (ADR 0089).

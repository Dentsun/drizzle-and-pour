---
status: accepted
---

# bank-sim and the ACH webhook

## Context

Planner's call, kept by the lead under Denton's approval of 2026-12-07. The webhook signature has no timestamp.

`bank-sim` stands in for a bank. It sends ACH deposit messages to accounts-api and repeats each one until it is acknowledged. It also records debits for ramp orders. If its statement lived only in memory, a restart would lose the debits and could repeat one. Accounts-api must apply each bank message once, although the bank may send it more than once.

## Considered Options

- **An in-memory store with a snapshot file:** rejected. A restart between a debit and its snapshot repeats the debit.
- **Postgres, in its own database and role (chosen).** The statement survives a restart, and each debit is recorded under its idempotency key.
- **A shared bearer token for the webhook:** rejected. The token does not bind to the body, so a captured request can be replayed with a different body.
- **HMAC-SHA256 over the raw body, with no timestamp (chosen).** A replay of a signed message does nothing, because the bank transfer ID is the dedupe key.
- **HMAC with a timestamp and a tolerance window:** rejected for now. It adds a clock check against replays that the transfer ID already makes harmless.

## Decision

- `bank-sim` keeps its statement in Postgres, in database `bank_sim`, under role `bank_sim_app`.
- The webhook is `POST /v1/webhooks/bank` on accounts-api. The body is signed with HMAC-SHA256 in hex over the raw body, sent in the header `X-Drizzle-Signature: sha256=<hex>`. The secret comes from configuration.
- The bank transfer ID is the dedupe key. Accounts-api writes one `bank_transfers` row before it posts to the ledger, so the intent is recorded before the effect. A repeat finds the row and posts nothing.
- `bank-sim` redelivers each message until it gets a 2xx. Every delivery carries the same bank transfer ID.
- A bad signature is refused before anything reaches the ledger.

## Consequences

- A replayed webhook has no effect, so no timestamp needs managing. If replay windows are wanted later, the signature format changes, and that needs a new ADR.
- The local Postgres init gains a database and a role. After pulling that change, `make down` is needed, because init scripts run once per volume.
- `bank-sim` is a simulator. It never imports service code and talks only over HTTP.
- The webhook contract adds refusals the first draft did not name, so 6.2 does not decide them silently: 422 `unknown_account` (a deposit for an account that does not exist), 422 `amount_mismatch` (a return's amount differs from its deposit's, because the bank always returns the whole transfer) and 422 `already_returned` (the deposit already has an applied return under another `return_id`, matching bank-sim's 409). 6.2 enforces the last with a unique `return_of` on return rows.
- Delivery retries only on 5xx, network errors and 422 `unknown_transfer`; any other 4xx ends it. A return can take the bank's closing balance below zero (only debits are refused for balance).

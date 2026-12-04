# accounts-api

Edge service. Milestones M2 (customers, cards) and M6 (bank webhook).

## Job

The public REST API and the bank webhook. Owns customers, accounts and cards; issues JWTs.

## Interfaces

- **Serves:** REST (OpenAPI 3 in `api/`): customers, sessions, accounts, transactions, deposit address, cards, account mode (`PATCH /v1/accounts/{id}`), `POST /v1/webhooks/bank`.
- **Calls:** `ledger` (create account, balances, lists), `treasury.GetDepositAddress`.
- **Events:** Publishes `account.created`, `card.created`, `card.updated`.

## Data

`customers`, `accounts` (`funding_source`, `mode`), `cards` (PAN HMAC + last four only), `bank_transfers`.

## Failure modes

- Card number leak: the full number appears only in the issue reply and is stored as a keyed hash; the HMAC key is shared with `card-auth` and `pour`.
- Repeated or forged bank webhook: HMAC-verified and deduplicated on `bank_transfer_id`.
- Cross-customer access: every request is scoped to the JWT's customer.

## Layout

- `cmd/accounts-api/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
- `api/`: the OpenAPI 3 contract, written before the handlers.

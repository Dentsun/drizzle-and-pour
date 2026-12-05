# accounts-api

Edge service. Milestones M2 (customers, cards) and M6 (bank webhook).

## Job

The public REST API and the bank webhook. Owns customers, accounts and cards; issues JWTs.

## Interfaces

- **Serves:** REST (OpenAPI 3.0.3 in `api/openapi.yaml`, generated into `internal/api/` by `make gen`). Built so far: `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/transactions`, plus `/healthz` and `/readyz`. Still to come: deposit address, cards, account mode (`PATCH /v1/accounts/{id}`), `POST /v1/webhooks/bank`.
- **Calls:** `ledger` (create account, balances, lists), `treasury.GetDepositAddress`.
- **Events:** Publishes `account.created`, `card.created`, `card.updated` (from task 2.4; none yet).

## Run

Needs Postgres with the `accounts` database and the `accounts_app` role (`make up`, then `make migrate`) and a running ledger. Settings (`env.example`): `DRIZZLE_ACCOUNTS_ADDR` (default `127.0.0.1:8090`), `DRIZZLE_ACCOUNTS_PG_USER`, `_PASSWORD`, `_DATABASE` (default `accounts_app`, `accounts_app`, `accounts`), `DRIZZLE_ACCOUNTS_JWT_KEY` (required, 32 bytes or more), `DRIZZLE_LEDGER_TARGET` (default `localhost:9101`).

```sh
curl -s -X POST localhost:8090/v1/customers -H 'Idempotency-Key: <random>' -d '{"email":"a@example.com","password":"a long password"}'
curl -s -X POST localhost:8090/v1/sessions -d '{"email":"a@example.com","password":"a long password"}'
curl -s localhost:8090/v1/accounts/<account_id> -H 'Authorization: Bearer <access_token>'
```

## Behaviour

- **The token decides the customer.** Every `/v1` route except sign-up and login needs a 15-minute HS256 token, checked before any parameter is read. The account lookup is scoped to the token's customer, so another customer's account answers the same 404 as an unknown one (ADR 0039). Tests: `TestJWT_RejectsNonHS256`, `TestJWT_Expires15Minutes`, `TestGuard_DeniesEveryV1RouteExceptSignUpAndLogin`, `TestAccountRead_OtherCustomerForbidden`.
- **Sign-up is idempotent** (ADR 0040): the key, customer, ledger account, account row and stored reply share one transaction, and the account ID comes from the key so a retry reuses the ledger account. Tests: `TestCreateCustomer_Duplicate`, `TestCreateCustomer_Concurrent` (two-connection pool), `TestCreateCustomer_LedgerFailsAfterCreating_RetryUsesTheSameLedgerAccount`.
- **Login** gives an unknown email and a wrong password the same 401 and the same hashing time. Test: `TestSessions_WrongPasswordRefused`.
- **Activity** is the account's active holds (first page only) and its posted transactions, newest first, with one cursor (ADR 0041). Test: `TestAccountTransactions_NewestFirstWithActiveHoldsOnFirstPage`.
- Passwords are argon2id PHC strings, never stored or logged in the clear; the sign-up fingerprint is an HMAC.

## Data

`customers`, `accounts` (`funding_source`, `mode`), `idempotency_keys`; later `cards` (PAN HMAC + last four only), `bank_transfers`. The service connects as `accounts_app`, which has select and insert on `customers` and `accounts` and select, insert and update on `idempotency_keys`.

## Failure modes

- Card number leak: the full number appears only in the issue reply and is stored as a keyed hash; the HMAC key is shared with `card-auth` and `pour`.
- Repeated or forged bank webhook: HMAC-verified and deduplicated on `bank_transfer_id`.
- Cross-customer access: every request is scoped to the JWT's customer.
- Ledger down: sign-up and account reads answer 503 `ledger_unavailable`; a failed sign-up leaves no local rows.

## Layout

- `cmd/accounts-api/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it. `api/` is generated, `server/` has the handlers, the guard and the idempotency code, `auth/` the tokens and password hashing, `accountstest/` the test Postgres and a fake ledger.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
- `api/`: the OpenAPI 3 contract, written before the handlers, and its generator config.

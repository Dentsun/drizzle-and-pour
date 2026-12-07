# accounts-api

Edge service. Milestones M2 (customers, cards, sub-accounts) and M6 (bank webhook).

## Job

The public REST API and the bank webhook. Owns customers, accounts, cards and sub-accounts; issues JWTs; publishes the account, card and sub-account events `policy` builds its read model from.

## Interfaces

- **Serves:** REST (OpenAPI 3.0.3 in `api/openapi.yaml`, generated into `internal/api/` by `make gen`). Built so far: `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/transactions`, `POST /v1/accounts/{id}/cards`, `GET` and `PATCH /v1/cards/{id}`, `POST /v1/accounts/{id}/sub-accounts`, `GET`, `PATCH` and `DELETE /v1/sub-accounts/{id}`, plus `/healthz` and `/readyz`. Also `GET /v1/accounts/{id}/sub-accounts`, `GET /v1/sub-accounts/{id}/transactions`, `POST /v1/sub-accounts/{id}/allocations`, `/returns` and `/card`, `GET /v1/me`, `POST` and `GET /v1/api-clients`, `DELETE /v1/api-clients/{id}` and `POST /v1/oauth/token`. The bank webhook `POST /v1/webhooks/bank` is served too, routed by hand in `server.go`: its body is a `oneOf`, and the union code oapi-codegen v2.9.0 writes needs a newer runtime (Go 1.26), so `api/oapi-codegen.yaml` still excludes it and `internal/bank` reads the body. Still to come: deposit address and account mode (`PATCH /v1/accounts/{id}`).
- **Contract only so far (M6):** `PATCH /v1/accounts/{id}` (account mode) and `GET /v1/accounts/{id}/deposit-address` (`usdc_visible` only) are in `api/openapi.yaml` but not generated or served yet: `api/oapi-codegen.yaml` excludes them until the task that builds each one.
- **Calls:** `ledger` (create account, balances, lists, sub-account allocations and returns, ACH `deposit_ach` and `ach_return`), `treasury.GetDepositAddress` (later).
- **Publishes** (outbox, one Debezium connector, `deploy/compose/debezium/outbox-accounts.json`):

  | Event | Topic | Key |
  | --- | --- | --- |
  | `account.created` | `drizzle.account.v1` | account ID |
  | `card.created`, `card.updated` (customer cards only) | `drizzle.card.v1` | card ID |
  | `subaccount.created`, `subaccount.updated` | `drizzle.subaccount.v1` | account ID |
  | `bank_transfer.applied` | `drizzle.bank.v1` | the bank's ID (`bank_transfer_id` of a deposit, `return_id` of a return) |

  Payloads are in `proto/drizzle/events/v1/accounts.proto` and `bank.proto`. A card event carries the account ID, the ledger account ID, the HMAC, last four, expiry, status, limits and blocked categories. A sub-account event carries the sub-account ID, status, rules, version, ledger account ID, card HMAC and expiry. A sub-account's card never publishes a card event. `traceparent` is the request's trace (a `traceparent` header on the request is joined).

## Run

Needs Postgres with the `accounts` database and the `accounts_app` role (`make up`, then `make migrate`), a running ledger, and for events Kafka Connect with the connector registered after the migrations (`make connector CONNECTOR_NAME=outbox-accounts CONNECTOR_FILE=deploy/compose/debezium/outbox-accounts.json`, or `make connectors`). Settings (`env.example`): `DRIZZLE_ACCOUNTS_ADDR` (default `127.0.0.1:8090`), `DRIZZLE_ACCOUNTS_PG_USER`, `_PASSWORD`, `_DATABASE` (default `accounts_app`, `accounts_app`, `accounts`), `DRIZZLE_ACCOUNTS_JWT_KEY` (required, 32 bytes or more), `DRIZZLE_PAN_HMAC_KEY` (required, 32 bytes or more), `DRIZZLE_LEDGER_TARGET` (default `localhost:9101`), `DRIZZLE_ACCOUNTS_BANK_WEBHOOK_SECRET` (required, 16 bytes or more, the same value as bank-sim's `DRIZZLE_BANK_SIM_WEBHOOK_SECRET`; Compose passes that one variable to both).

**`DRIZZLE_PAN_HMAC_KEY` is read as the variable's own bytes, not decoded from hex or base64.** A card number is stored and published as `HMAC-SHA256(key, the 16 digits as ASCII)`, 32 raw bytes (`platform/pan.Hash`). `card-auth` and `pour` must use the same key, bytes and function, or every tap declines as an unknown card.

```sh
curl -s -X POST localhost:8090/v1/customers -H 'Idempotency-Key: <random>' -d '{"email":"a@example.com","password":"a long password"}'
curl -s -X POST localhost:8090/v1/sessions -d '{"email":"a@example.com","password":"a long password"}'
curl -s localhost:8090/v1/accounts/<account_id> -H 'Authorization: Bearer <access_token>'
curl -s -X POST localhost:8090/v1/accounts/<account_id>/cards -H 'Authorization: Bearer <access_token>' -H 'Idempotency-Key: <random>'
curl -s -X POST localhost:8090/v1/accounts/<account_id>/sub-accounts -H 'Authorization: Bearer <access_token>' -d '{"name":"Shopper","reference":"shopper-1","opening_allocation_minor":4000}'
```

To read the events on the topics after issuing a card (`make connectors` first; the container is named after the repository directory, `docker ps` shows it), use `drizzle.card.v1`, `drizzle.subaccount.v1` or `drizzle.account.v1`. The value is binary protobuf; the key and the `type` header read as text:

```sh
docker exec -e KAFKA_HEAP_OPTS=-Xmx128m drizzle-and-pour-kafka-1 /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic drizzle.card.v1 --from-beginning --property print.key=true --property print.headers=true
```

## Behaviour

- **The token decides the customer.** Every `/v1` route except sign-up, login, the token exchange and the signed bank webhook needs a 15-minute HS256 token, checked before any parameter is read. Every lookup is scoped to the token's customer, so another customer's account, card or sub-account answers the same 404 as an unknown one (ADR 0039). Tests: `TestJWT_RejectsNonHS256`, `TestJWT_Expires15Minutes`, `TestGuard_DeniesEveryV1RouteExceptSignUpAndLogin`, `TestAccountRead_OtherCustomerForbidden`, `TestSubaccount_OtherCustomersSubaccountIsNotFound`.
- **Sign-up is idempotent** (ADR 0040): the key, customer, ledger account, account row, `account.created` and stored reply share one transaction, and the account ID comes from the key so a retry reuses the ledger account. Tests: `TestCreateCustomer_Duplicate`, `TestCreateCustomer_Concurrent` (two-connection pool), `TestCreateCustomer_LedgerFailsAfterCreating_RetryUsesTheSameLedgerAccount`, `TestSignUp_PublishesAccountCreatedOnce`.
- **Login** gives an unknown email and a wrong password the same 401 and the same hashing time. Test: `TestSessions_WrongPasswordRefused`.
- **Activity** is the account's active holds (first page only) and its posted transactions, newest first, with one cursor (ADR 0041). Test: `TestAccountTransactions_NewestFirstWithActiveHoldsOnFirstPage`.
- **A card number is shown once** (ADR 0042). Issue (`POST /v1/accounts/{id}/cards`, `Idempotency-Key` required, scoped to the customer and account) generates 16 digits (prefix 999942, Luhn), returns them in that reply only, and stores the HMAC and last four. A replay returns the same card without the number. Tests: `TestCardNumber_NeverStoredInClear` (scans every table, the outbox payloads and the stored replies), `TestIssueCard_ReplayReturnsTheCardWithoutTheNumber`, `TestIssueCard_Duplicate`, `TestIssueCard_Concurrent`.
- **Card events are self-contained.** `card.created` carries the account ID and the ledger account ID, so `policy` never waits on another topic. Tests: `TestCardCreated_CarriesAccountAndLedgerAccountIDs`, `TestUpdateCard_FreezeLimitsAndBlockedCategories_PublishCardUpdated`, `TestEvent_WrittenInSameTransaction`, `TestEvent_RollbackLeavesNoEvent`, `TestEvent_CarriesTheRequestsTrace`, and, against Kafka through Debezium, `TestEvents_ReachKafkaThroughDebezium`.
- **Patches are idempotent without a key.** `PATCH` locks the row; one that changes nothing writes no event and bumps no version, so a repeated or racing patch gives one event. Tests: `TestUpdateCard_Duplicate`, `TestUpdateCard_Concurrent`, `TestUpdateSubaccount_Duplicate`, `TestUpdateSubaccount_Concurrent`.
- **A sub-account is created in one flow** keyed by the account and `reference` (ADR 0043): a committed pending row, then one locked transaction for the ledger account, the card, the opening allocation and the activation with `subaccount.created`. A refused opening allocation is not an error (the sub-account has a zero balance and `allocation.status` is `refused`). A request that fails part way is finished by the next one. A sub-account's card publishes only sub-account events and is not served by the card routes. Tests: `TestCreateSubaccount_CreatesSubAccountCardAndPublishesSubaccountCreated`, `TestSubaccountCard_PublishesOnlySubaccountEvents`, `TestCreateSubaccount_OpeningAllocationRefused_IsNotAnError`, `TestCreateSubaccount_Duplicate`, `TestCreateSubaccount_Concurrent`, `TestCreateSubaccount_LedgerUnavailable_RetryFinishesTheSubaccount`.
- **Closing is a job.** `DELETE /v1/sub-accounts/{id}` marks the sub-account `closing` and publishes `subaccount.updated`. A job each minute returns the sub-account's balance with `agent_return` once it has no active hold, closes the card, marks the sub-account `closed` and publishes. A sub-account that owes stays `closing`. A pending sub-account (a create that failed part way) cannot be closed (409): repeat the create first, so a posted opening allocation is not stranded. Tests: `TestCloseSubaccount_Duplicate`, `TestCloseSubaccount_Concurrent`, `TestCloseSubaccounts_WaitsForHoldsThenReturnsTheBalance`, `TestCloseSubaccounts_Concurrent_ReturnsOnceAndPublishesOnce`, `TestCloseSubaccounts_NegativeBalance_StaysClosing`, `TestCloseSubaccount_Pending_IsRefusedUntilTheCreateIsFinished`.
- **A program can act for a customer without the password** (ADR 0051). A customer creates an API client (`Idempotency-Key` required); the secret is shown once and stored as a SHA-256. `POST /v1/oauth/token` (HTTP Basic, `grant_type=client_credentials`) gives a 15-minute token that names the client and the `sub-accounts` scope. The guard lets a client token reach only the account read and the sub-account routes (403 elsewhere), and the customer scoping above still applies. Tests: `TestAPIClient_Create_ShowsTheSecretOnceAndStoresOnlyAHash`, `TestAPIClient_Create_Duplicate`, `TestAPIClient_Create_Concurrent`, `TestOAuthToken_ClientTokenReachesSubaccountRoutesAndNamesTheClient`, `TestOAuthToken_ClientTokenIsRefusedWhereTheRouteIsNotForClients`, `TestOAuthToken_RefusesWhatIsNotAValidExchange`, `TestAPIClient_Revoke`, `TestApiClient_OldScopeRefused` (the old `agents` scope is 400), and `TestOldAgentRoutes_NotFound` (the old `/agents` routes are 404).
- **A bank message is applied once** (ADR 0089). `POST /v1/webhooks/bank` carries no token: `X-Drizzle-Signature` is `sha256=` and the hex HMAC-SHA256 of the raw body, compared in constant time before the body is parsed or anything is written (401 `invalid_signature`). A deposit for an unknown account is 422 `unknown_account`. A return must name an applied deposit (422 `unknown_transfer`, which bank-sim retries, since the deposit may be on its way), reverse all of it (422 `amount_mismatch`) and be its only return (422 `already_returned`, enforced by a unique `return_of`). The `bank_transfers` row is committed as `planned` before the ledger posting; a second transaction locks it, posts `deposit_ach` (`bank_cash` to the customer, key `ach:<bank_transfer_id>`) or `ach_return` (the customer to `bank_cash`, key `achr:<return_id>`), marks it `applied` and writes `bank_transfer.applied`. A repeat, concurrent or later, finds the row applied and answers 200 `duplicate` without calling the ledger; a delivery that failed after the planned row (ledger down, 503) is finished by the next one. The same ID with a different message is 400. A return may take available below zero: it is applied and flagged (`overdrawn` on the event). Tests: `TestWebhookBank_Duplicate_OneCredit`, `TestWebhookBank_Concurrent_OneCredit`, `TestWebhookBank_BadSignature_Refused`, `TestWebhookBank_UnknownReturn_Refused`, `TestWebhookBank_LedgerDown_RedeliveryApplies`, `TestWebhookBank_ReturnExceedsDeposit_Refused`, `TestWebhookBank_SecondReturnOfOneDeposit_Refused`, `TestWebhookBank_UnknownAccount_Refused`, `TestWebhookBank_Malformed_Refused`, `TestACHDeposit_SentTwice_CreditsOnce`, `TestACHDeposit_PostsBankCashAndCustomer`, `TestACHReturn_Duplicate_OneReversal`, `TestACHReturn_Concurrent_OneReversal`, `TestACHReturn_LeavesNegative_FlaggedOverdrawn`, `TestOutbox_BankTransferApplied_OnePerTransfer`. `scripts/ach-smoke.sh` checks the same against the running Compose stack, through bank-sim.
- **`overdrawn` on the account read** is `available_minor < 0`, computed at read time and never stored; it is the only field the read gained. Tests: `TestAccountRead_OverdrawnDerivedFromAvailable`, `TestAccountRead_ShapeUnchangedExceptOverdrawn`.
- **Allocation and return move money inside the request's transaction.** `POST /v1/sub-accounts/{id}/allocations` and `/returns` post `agent_allocate` and `agent_return` through the ledger (the stored names; the transaction lists show them as `subaccount_allocate` and `subaccount_return`, ADR 0077) under a key made from the request key and the sender, so two clients with the same key string post twice and a repeat posts once. Too little available is 422 `insufficient_funds`, not stored. A sub-account that is not `active` or `frozen` is 409. `POST /v1/sub-accounts/{id}/card` closes the open card, issues a new one (number shown once) and publishes `subaccount.updated` with a higher version. Tests: see `subaccount_surface_integration_test.go` (`Duplicate` and `Concurrent` for each route, the client and owner scopes, the replaced card's event).
- Passwords are argon2id PHC strings, never stored or logged in the clear; the sign-up fingerprint is an HMAC.

## Data

`customers`, `accounts` (`funding_source`, `mode`), `cards` (HMAC and last four only; `subaccount_id` is null for a customer's own cards), `subaccounts` (`reference`, rules, version, create fingerprint, opening allocation, `created_by_client_id`), `api_clients` (SHA-256 of the secret, scopes, status), `idempotency_keys` (unique on `(scope, key)`), `outbox`, `bank_transfers` (one row per bank message keyed by the bank's ID: `kind`, `account_id`, `amount_minor`, `return_of` unique, `status` `planned` or `applied`). The service connects as `accounts_app`, which has select and insert on every table, update only on the columns it changes, and `select, insert, delete` on `outbox`.

## Failure modes

- Card number leak: the full number appears only in the issue reply and is stored as a keyed hash; the HMAC key is shared with `card-auth` and `pour`.
- A lost reply after a commit: the card number (or a sub-account's) cannot be read again; issue another card, or replace the sub-account's card (`POST /v1/sub-accounts/{id}/card`).
- Repeated or forged bank webhook: HMAC-verified before anything is read, and deduplicated on the bank's ID, recorded before the ledger posting.
- Cross-customer access: every request is scoped to the JWT's customer.
- Ledger down: sign-up, account reads and sub-account creation answer 503 `ledger_unavailable`; a failed sign-up leaves no local rows and a failed sub-account create leaves only its pending row.
- Connector down: events wait in the outbox; the connector's slot retains WAL while it is down.

## Layout

- `cmd/accounts-api/`: the binary's entry point (also starts the closing job).
- `internal/`: code private to this component. Nothing outside this folder can import it. `api/` is generated, `server/` has the handlers (the bank webhook in `bank.go`), the guard, the idempotency code, the events and the closing job, `auth/` the tokens and password hashing, `bank/` the webhook's signature check and body, `accountstest/` the test Postgres and a fake ledger.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
- `api/`: the OpenAPI 3 contract, written before the handlers, and its generator config.

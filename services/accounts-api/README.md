# accounts-api

Edge service. Milestones M2 (customers, cards, agents) and M6 (bank webhook).

## Job

The public REST API and the bank webhook. Owns customers, accounts, cards and agents; issues JWTs; publishes the account, card and agent events `policy` builds its read model from.

## Interfaces

- **Serves:** REST (OpenAPI 3.0.3 in `api/openapi.yaml`, generated into `internal/api/` by `make gen`). Built so far: `POST /v1/customers`, `POST /v1/sessions`, `GET /v1/accounts/{id}`, `GET /v1/accounts/{id}/transactions`, `POST /v1/accounts/{id}/cards`, `GET` and `PATCH /v1/cards/{id}`, `POST /v1/accounts/{id}/agents`, `GET`, `PATCH` and `DELETE /v1/agents/{id}`, plus `/healthz` and `/readyz`. Also `GET /v1/accounts/{id}/agents`, `GET /v1/agents/{id}/transactions`, `POST /v1/agents/{id}/allocations`, `/returns` and `/card`, `GET /v1/me`, `POST` and `GET /v1/api-clients`, `GET` and `DELETE /v1/api-clients/{id}` and `POST /v1/oauth/token`. Still to come: deposit address, account mode (`PATCH /v1/accounts/{id}`) and `POST /v1/webhooks/bank`.
- **Calls:** `ledger` (create account, balances, lists, agent allocations and returns), `treasury.GetDepositAddress` (later).
- **Publishes** (outbox, one Debezium connector, `deploy/compose/debezium/outbox-accounts.json`):

  | Event | Topic | Key |
  | --- | --- | --- |
  | `account.created` | `drizzle.account.v1` | account ID |
  | `card.created`, `card.updated` (customer cards only) | `drizzle.card.v1` | card ID |
  | `agent.created`, `agent.updated` | `drizzle.agent.v1` | account ID |

  Payloads are in `proto/drizzle/events/v1/accounts.proto`. A card event carries the account ID, the ledger account ID, the HMAC, last four, expiry, status, limits and blocked categories. An agent event carries the agent ID, status, rules, version, sub-account ledger ID, card HMAC and expiry. An agent's card never publishes a card event. `traceparent` is the request's trace (a `traceparent` header on the request is joined).

## Run

Needs Postgres with the `accounts` database and the `accounts_app` role (`make up`, then `make migrate`), a running ledger, and for events Kafka Connect with the connector registered after the migrations (`make connector CONNECTOR_NAME=outbox-accounts CONNECTOR_FILE=deploy/compose/debezium/outbox-accounts.json`, or `make connectors`). Settings (`env.example`): `DRIZZLE_ACCOUNTS_ADDR` (default `127.0.0.1:8090`), `DRIZZLE_ACCOUNTS_PG_USER`, `_PASSWORD`, `_DATABASE` (default `accounts_app`, `accounts_app`, `accounts`), `DRIZZLE_ACCOUNTS_JWT_KEY` (required, 32 bytes or more), `DRIZZLE_PAN_HMAC_KEY` (required, 32 bytes or more), `DRIZZLE_LEDGER_TARGET` (default `localhost:9101`).

**`DRIZZLE_PAN_HMAC_KEY` is read as the variable's own bytes, not decoded from hex or base64.** A card number is stored and published as `HMAC-SHA256(key, the 16 digits as ASCII)`, 32 raw bytes (`platform/pan.Hash`). `card-auth` and `pour` must use the same key, bytes and function, or every tap declines as an unknown card.

```sh
curl -s -X POST localhost:8090/v1/customers -H 'Idempotency-Key: <random>' -d '{"email":"a@example.com","password":"a long password"}'
curl -s -X POST localhost:8090/v1/sessions -d '{"email":"a@example.com","password":"a long password"}'
curl -s localhost:8090/v1/accounts/<account_id> -H 'Authorization: Bearer <access_token>'
curl -s -X POST localhost:8090/v1/accounts/<account_id>/cards -H 'Authorization: Bearer <access_token>' -H 'Idempotency-Key: <random>'
curl -s -X POST localhost:8090/v1/accounts/<account_id>/agents -H 'Authorization: Bearer <access_token>' -d '{"name":"Shopper","external_ref":"shopper-1","opening_allocation_minor":4000}'
```

To read the events on the topics after issuing a card (`make connectors` first; the container is named after the repository directory, `docker ps` shows it), use `drizzle.card.v1`, `drizzle.agent.v1` or `drizzle.account.v1`. The value is binary protobuf; the key and the `type` header read as text:

```sh
docker exec -e KAFKA_HEAP_OPTS=-Xmx128m drizzle-and-pour-kafka-1 /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic drizzle.card.v1 --from-beginning --property print.key=true --property print.headers=true
```

## Behaviour

- **The token decides the customer.** Every `/v1` route except sign-up and login needs a 15-minute HS256 token, checked before any parameter is read. Every lookup is scoped to the token's customer, so another customer's account, card or agent answers the same 404 as an unknown one (ADR 0039). Tests: `TestJWT_RejectsNonHS256`, `TestJWT_Expires15Minutes`, `TestGuard_DeniesEveryV1RouteExceptSignUpAndLogin`, `TestAccountRead_OtherCustomerForbidden`, `TestAgent_OtherCustomersAgentIsNotFound`.
- **Sign-up is idempotent** (ADR 0040): the key, customer, ledger account, account row, `account.created` and stored reply share one transaction, and the account ID comes from the key so a retry reuses the ledger account. Tests: `TestCreateCustomer_Duplicate`, `TestCreateCustomer_Concurrent` (two-connection pool), `TestCreateCustomer_LedgerFailsAfterCreating_RetryUsesTheSameLedgerAccount`, `TestSignUp_PublishesAccountCreatedOnce`.
- **Login** gives an unknown email and a wrong password the same 401 and the same hashing time. Test: `TestSessions_WrongPasswordRefused`.
- **Activity** is the account's active holds (first page only) and its posted transactions, newest first, with one cursor (ADR 0041). Test: `TestAccountTransactions_NewestFirstWithActiveHoldsOnFirstPage`.
- **A card number is shown once** (ADR 0042). Issue (`POST /v1/accounts/{id}/cards`, `Idempotency-Key` required, scoped to the customer and account) generates 16 digits (prefix 999942, Luhn), returns them in that reply only, and stores the HMAC and last four. A replay returns the same card without the number. Tests: `TestCardNumber_NeverStoredInClear` (scans every table, the outbox payloads and the stored replies), `TestIssueCard_ReplayReturnsTheCardWithoutTheNumber`, `TestIssueCard_Duplicate`, `TestIssueCard_Concurrent`.
- **Card events are self-contained.** `card.created` carries the account ID and the ledger account ID, so `policy` never waits on another topic. Tests: `TestCardCreated_CarriesAccountAndLedgerAccountIDs`, `TestUpdateCard_FreezeLimitsAndBlockedCategories_PublishCardUpdated`, `TestEvent_WrittenInSameTransaction`, `TestEvent_RollbackLeavesNoEvent`, `TestEvent_CarriesTheRequestsTrace`, and, against Kafka through Debezium, `TestEvents_ReachKafkaThroughDebezium`.
- **Patches are idempotent without a key.** `PATCH` locks the row; one that changes nothing writes no event and bumps no version, so a repeated or racing patch gives one event. Tests: `TestUpdateCard_Duplicate`, `TestUpdateCard_Concurrent`, `TestUpdateAgent_Duplicate`, `TestUpdateAgent_Concurrent`.
- **An agent is created in one flow** keyed by the account and `external_ref` (ADR 0043): a committed pending row, then one locked transaction for the ledger sub-account, the card, the opening allocation and the activation with `agent.created`. A refused opening allocation is not an error (the agent has a zero balance and `allocation.status` is `refused`). A request that fails part way is finished by the next one. An agent's card publishes only agent events and is not served by the card routes. Tests: `TestCreateAgent_CreatesSubAccountCardAndPublishesAgentCreated`, `TestAgentCard_PublishesOnlyAgentEvents`, `TestCreateAgent_OpeningAllocationRefused_IsNotAnError`, `TestCreateAgent_Duplicate`, `TestCreateAgent_Concurrent`, `TestCreateAgent_LedgerUnavailable_RetryFinishesTheAgent`.
- **Closing is a job.** `DELETE /v1/agents/{id}` marks the agent `closing` and publishes `agent.updated`. A job each minute returns the sub-account's balance with `agent_return` once it has no active hold, closes the card, marks the agent `closed` and publishes. An agent that owes stays `closing`. A pending agent (a create that failed part way) cannot be closed (409): repeat the create first, so a posted opening allocation is not stranded. Tests: `TestCloseAgent_Duplicate`, `TestCloseAgent_Concurrent`, `TestCloseAgents_WaitsForHoldsThenReturnsTheBalance`, `TestCloseAgents_Concurrent_ReturnsOnceAndPublishesOnce`, `TestCloseAgents_NegativeBalance_StaysClosing`, `TestCloseAgent_Pending_IsRefusedUntilTheCreateIsFinished`.
- **A program can act for a customer without the password** (ADR 0051). A customer creates an API client (`Idempotency-Key` required); the secret is shown once and stored as a SHA-256. `POST /v1/oauth/token` (HTTP Basic, `grant_type=client_credentials`) gives a 15-minute token that names the client and the `agents` scope. The guard lets a client token reach only the account read and the agent routes (403 elsewhere), and the customer scoping above still applies. Tests: `TestAPIClient_Create_ShowsTheSecretOnceAndStoresOnlyAHash`, `TestAPIClient_Create_Duplicate`, `TestAPIClient_Create_Concurrent`, `TestOAuthToken_ClientTokenReachesAgentRoutesAndNamesTheClient`, `TestOAuthToken_ClientTokenIsRefusedWhereTheRouteIsNotForClients`, `TestOAuthToken_RefusesWhatIsNotAValidExchange`, `TestAPIClient_Revoke`.
- **Allocation and return move money inside the request's transaction.** `POST /v1/agents/{id}/allocations` and `/returns` post `agent_allocate` and `agent_return` through the ledger under a key made from the request key and the sender, so two clients with the same key string post twice and a repeat posts once. Too little available is 422 `insufficient_funds`, not stored. An agent that is not `active` or `frozen` is 409. `POST /v1/agents/{id}/card` closes the open card, issues a new one (number shown once) and publishes `agent.updated` with a higher version. Tests: see `agent_surface_integration_test.go` (`Duplicate` and `Concurrent` for each route, the client and owner scopes, the replaced card's event).
- Passwords are argon2id PHC strings, never stored or logged in the clear; the sign-up fingerprint is an HMAC.

## Data

`customers`, `accounts` (`funding_source`, `mode`), `cards` (HMAC and last four only; `agent_id` is null for a customer's own cards), `agents` (rules, version, create fingerprint, opening allocation, `created_by_client_id`), `api_clients` (SHA-256 of the secret, scopes, status), `idempotency_keys` (unique on `(scope, key)`), `outbox`; later `bank_transfers`. The service connects as `accounts_app`, which has select and insert on every table, update only on the columns it changes, and `select, insert, delete` on `outbox`.

## Failure modes

- Card number leak: the full number appears only in the issue reply and is stored as a keyed hash; the HMAC key is shared with `card-auth` and `pour`.
- A lost reply after a commit: the card number (or an agent's) cannot be read again; issue another card, or replace the agent's card (`POST /v1/agents/{id}/card`).
- Repeated or forged bank webhook: HMAC-verified and deduplicated on `bank_transfer_id` (later).
- Cross-customer access: every request is scoped to the JWT's customer.
- Ledger down: sign-up, account reads and agent creation answer 503 `ledger_unavailable`; a failed sign-up leaves no local rows and a failed agent create leaves only its pending row.
- Connector down: events wait in the outbox; the connector's slot retains WAL while it is down.

## Layout

- `cmd/accounts-api/`: the binary's entry point (also starts the closing job).
- `internal/`: code private to this component. Nothing outside this folder can import it. `api/` is generated, `server/` has the handlers, the guard, the idempotency code, the events and the closing job, `auth/` the tokens and password hashing, `accountstest/` the test Postgres and a fake ledger.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.
- `api/`: the OpenAPI 3 contract, written before the handlers, and its generator config.

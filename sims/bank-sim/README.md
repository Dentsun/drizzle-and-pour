# bank-sim

Simulator, outside Drizzle. Milestone M6.

## Job

Plays Drizzle's bank. Holds one account for Drizzle.

## Interfaces

- **Serves:** HTTP: inbound transfer (sends the ACH webhook with retries), return, debit for a ramp order, daily statement, fault switches.
- **Calls:** `accounts-api` webhook.
- **Events:** None.

## Contract

`api/bank-sim.openapi.yaml` freezes the HTTP API: `POST /v1/transfers` and `POST /v1/debits` (both need `Idempotency-Key`), `POST /v1/returns`, `GET /v1/statements/{date}` and `PUT /v1/faults` (`slow_ms`, `duplicate_webhook`, `debit_failures`). The webhook it sends is defined in `services/accounts-api/api/openapi.yaml` (`POST /v1/webhooks/bank`). The service itself is not built yet; `test/contracts` loads the spec and checks its examples.

## Data

Its own ledger of Drizzle's bank account.

## Failure modes

- Webhook retries are expected; Drizzle dedupes them.
- Debits are idempotent on the `Idempotency-Key` header.

## Layout

- `api/`: the OpenAPI contract.
- `cmd/bank-sim/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.

# bank-sim

Simulator, outside Drizzle. Milestone M6.

## Job

Plays Drizzle's bank. Holds one account for Drizzle and remembers everything it did, so a restart cannot send money twice.

## Interfaces

- **Serves:** HTTP on `DRIZZLE_BANK_SIM_ADDR` (default `127.0.0.1:9161`, loopback only): inbound transfer (sends the ACH webhook with retries), return, debit for a ramp order, daily statement, fault switches.
- **Calls:** the `accounts-api` webhook, `POST /v1/webhooks/bank`.
- **Events:** None. There is no outbox and no Debezium connector.

## Contract

`api/bank-sim.openapi.yaml` freezes the HTTP API: `POST /v1/transfers` and `POST /v1/debits` (both need `Idempotency-Key`), `GET /v1/transfers/{id}` (a pure read of a transfer's account, amount and status), `POST /v1/returns`, `GET /v1/statements/{date}` and `PUT /v1/faults` (`slow_ms`, `duplicate_webhook`, `debit_failures`). The webhook it sends is defined in `services/accounts-api/api/openapi.yaml`. `test/contracts` loads the spec and checks its examples.

## How it behaves

- **One entry, one delivery.** A transfer or a return is written together with its webhook delivery in one transaction. The delivery stores the exact signed body, so every attempt carries the same bank transfer ID and the same bytes. The sender runs inside the service, looks for due deliveries every 250 ms and posts each one with `X-Drizzle-Signature: sha256=<hex>` (HMAC-SHA256 over the raw body, key `DRIZZLE_BANK_SIM_WEBHOOK_SECRET`).
- **Retry until 2xx.** A 5xx, a network error and a `422` whose body says `reason: unknown_transfer` (a return that overtook its deposit) are retried with a back-off of 1 s doubling to 30 s. Any other 4xx ends the delivery for good and marks the transfer `failed`. A transfer is `delivered` once any attempt got a 2xx. `GET /v1/transfers/{id}` and a repeat of the `POST` report the same status; the `GET` writes nothing, so a poll of it can never make a transfer.
- **Repeats.** A transfer is keyed by `Idempotency-Key` and a debit by the key treasury sends (the Ramp order key): the first call answers 201, a repeat 200 with the stored row and no second effect, concurrent repeats included. The same key with another body is `409 idempotency_conflict`. A return is keyed by its own `return_id`; a transfer is returned once.
- **No overdraft at the bank.** Debits queue on one lock, so two debits cannot both pass the balance check. A debit above the balance is `422 insufficient_funds` and records nothing. A return is never refused for balance and can take the balance below zero.
- **Statement.** The closing balance for a date is every transfer, minus every return, minus every debit, recorded on or before that UTC date. It starts at zero. recon compares it with the ledger's `bank_cash`.
- **Faults.** `PUT /v1/faults` replaces the whole set and is kept in the database. `slow_ms` delays every other route, `duplicate_webhook` posts each delivery twice, and `debit_failures` makes the next N debits answer 503, record nothing and count down.

## Data

Its own database `bank_sim`, role `bank_sim_app`: `transfers`, `returns`, `debits` (unique `idempotency_key`), `webhook_deliveries`, `faults`, and the view `statement_entries`. Nothing is shared with Drizzle's databases, and it never imports service code.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `DRIZZLE_BANK_SIM_ADDR` | `127.0.0.1:9161` | HTTP listen address |
| `DRIZZLE_BANK_SIM_PG_USER`, `_PG_PASSWORD`, `_PG_DATABASE` | `bank_sim_app`, `bank_sim_app`, `bank_sim` | its own role and database; host and port come from `DRIZZLE_PG_HOST` and `_PORT` |
| `DRIZZLE_BANK_SIM_WEBHOOK_URL` | `http://127.0.0.1:8090/v1/webhooks/bank` | where webhooks go |
| `DRIZZLE_BANK_SIM_WEBHOOK_SECRET` | none, required, at least 16 characters | signs every webhook body; `accounts-api` verifies with the same value |

## Failure modes

- Webhook retries are expected; Drizzle dedupes them by bank transfer ID.
- A restart loses nothing: the statement, the faults and every pending delivery are in Postgres, and the sender resumes them.
- If accounts-api never answers, the delivery stays pending and is retried every 30 s at most.

## Tests

`make test` runs the config, fault and signature tests. The service tests use a Postgres container: `go test -tags integration -timeout 5m -run 'TestBankSim_' ./sims/bank-sim/...`.

## Layout

- `api/`: the OpenAPI contract.
- `cmd/bank-sim/`: the binary's entry point.
- `db/`: goose migrations and the sqlc queries (`make gen` writes `internal/db`).
- `internal/`: code private to this component: `api` (routes), `store` (Postgres), `webhook` (sender), `faults`, `config`, `banksimtest` (test harness).

# network-sim

Simulator, outside Drizzle. Milestones M2, M3, M5.

## Job

Plays merchant, acquirer and card network. Talks to Drizzle only as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet. It never calls another Drizzle service, so the cards it taps are prepared by the caller ([ADR 0048](../../docs/adr/0048-network-sim-control-api-scenarios-and-how-e2e-runs-the-services.md)).

## Interfaces

- **Serves (control API, built):** HTTP on `DRIZZLE_NETWORK_SIM_ADDR` (default `127.0.0.1:8091`). Day close, clearing files, settlement advice and status come in later tasks.
  - `POST /v1/authorizations`: `{pan, expiry (YYMM), amount_minor, currency (USD, EUR, GBP or 3 digits; default USD), merchant_id, auth_type (FIN or EST)}` sends a 0100 on a fresh lifecycle and answers `{lifecycle_id, stan, response_code, approval_code}`. When no reply comes the answer has `timed_out` and `timeout_reversal_code`, because the network then sends a timeout reversal.
  - `POST /v1/reversals`: `{lifecycle_id, new_total_minor?}` sends a 0400 under a new STAN, full or partial.
  - `POST /v1/scenarios/{name}`: `approved-tap`, `decline-matrix`, `duplicate-request`, `race-last-funds`, `reversal`. The body names the cards to tap (`{"card":{"pan","expiry"}}`; the decline matrix takes `plain`, `frozen`, `blocked_category` and `daily_limit` cards plus `available_minor` and `daily_limit_minor`). The answer lists the steps with the code each should get.
  - `POST /v1/load`: `{cards:[{pan, expiry}], rate_per_second (1 to 1000), duration_seconds (1 to 600), amount_minor (default 100), merchant_id (default SIMCOFFEE000001)}` sends one authorization every 1/rate seconds, rotating through the cards, each in its own goroutine so a slow reply never holds back the next ([ADR 0049](../../docs/adr/0049-one-trace-test-load-generator-and-latency-gate.md)). It answers when the run ends with `{rate_per_second, duration_seconds, planned, sent, approved, declined, errors, response_codes, latency_ms:{p50,p95,p99,max}, elapsed_ms, max_lag_ms}`. Latency is only the wait between sending the 0100 and reading the 0110; an error is a tap with no reply or answered 91, a decline any other code but 00; `max_lag_ms` is how far behind schedule the generator ever fell. `make load` drives it.
  - `GET` and `PUT /v1/faults`: `{"lose_replies": true}` makes every 0100 behave as if its reply never came.
  - Each POST needs an `Idempotency-Key`; a repeat replays the stored reply, the same key with another body is 409, and only 2xx replies are stored. Errors are `{"error","message"}`.
  - Merchants: `SIMCOFFEE000001` (5814), `SIMGROCER000001` (5411), `SIMCASINO000001` (7995), `SIMHOTEL0000001` (7011).
- **Serves (acquirer API, task 2.11):** payment tokens, authorizations, reversals, captures and refunds for outside merchants such as Shop3. The contract is `api/acquirer.openapi.yaml` ([ADR 0035](../../docs/adr/0035-acquirer-api-contract-first.md), [ADR 0038](../../docs/adr/0038-acquirer-api-conventions-and-contract-checks.md)). Tokens, authorizations and reversals are served from M2; captures and refunds from M3. Each operation's `x-served-from` says which.
- **Calls:** `card-auth` over ISO 8583 (`DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR`, default `127.0.0.1:8583`, acquirer ID `DRIZZLE_NETWORK_SIM_ACQUIRER_ID`); the chain (watches its settlement wallet, later).
- **Events:** None. It is not part of Drizzle's event bus.

## Data

Its own `network_sim` database, role `network_sim_app`: the lifecycle ID and STAN sequences (a restart carries on), every 0100 and 0400 it sent (the card number is kept in the clear, ADR 0033), the scripted merchants and the control API's stored replies. The business date comes with day close.

## Failure modes

- A 0100 with no reply in `DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT` (default 2 s): a timeout reversal under a new STAN, up to three sends of the same 0400.
- A repeat after a 91 must reuse the first message (same STAN and DE7); the simulator resends only stored messages.
- The connection to card-auth is not redialled: restart network-sim after card-auth.
- A claim left by a crash is taken over by a retry after five minutes, or after fifteen for `/v1/load`, whose live run can hold its claim that long.
- Fault switches still to come: slow replies, bad clearing totals, advice mismatch.

## Run it

Needs Postgres with the `network_sim` database and role (`make up`, then `make migrate`) and card-auth listening. If the volume pre-dates this service, run `make down` first: the init scripts run once per volume. `make test-e2e` plays the scenarios against all the services and checks one tap's trace. `make load` runs the latency gate (100 a second for 5 minutes).

## Layout

- `api/`: the acquirer API contract. Checked by `test/contracts` and `make check-contracts`.
- `cmd/network-sim/`: the binary's entry point.
- `internal/sim/`: messages, sending, timeouts, the scenarios and the load run.
- `internal/load/`: the open-loop pacing and the latency summary.
- `internal/api/`: the HTTP control API and its idempotency.
- `internal/config/`: environment settings.
- `internal/networksimtest/`: the Postgres harness and a fake issuer, for tests.
- `db/migrations/`, `db/queries/`: this component's own database. Nothing else reads it.
- `internal/`: code private to this component. Nothing outside this folder can import it.

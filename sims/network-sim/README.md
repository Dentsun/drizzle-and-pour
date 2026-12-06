# network-sim

Simulator, outside Drizzle. Milestones M2, M3, M5.

## Job

Plays merchant, acquirer and card network. Talks to Drizzle only as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet. It never calls another Drizzle service, so the cards it taps are prepared by the caller ([ADR 0048](../../docs/adr/0048-network-sim-control-api-scenarios-and-how-e2e-runs-the-services.md)).

## Interfaces

- **Serves (control API, built):** HTTP on `DRIZZLE_NETWORK_SIM_ADDR` (default `127.0.0.1:8091`). Day close, clearing files, settlement advice and status come in later tasks.
  - `POST /v1/authorizations`: `{pan, expiry (YYMM), amount_minor, currency (USD, EUR, GBP or 3 digits; default USD), merchant_id, auth_type (FIN or EST)}` sends a 0100 on a fresh lifecycle and answers `{lifecycle_id, stan, response_code, approval_code}`. When no reply comes the answer has `timed_out` and `timeout_reversal_code`, because the network then sends a timeout reversal.
  - `POST /v1/reversals`: `{lifecycle_id, new_total_minor?}` sends a 0400 under a new STAN, full or partial. No 0410 (a closed connection included) is a stored `timed_out` reply, so repeat under a new key.
  - `POST /v1/scenarios/{name}`: `approved-tap`, `decline-matrix`, `duplicate-request`, `race-last-funds`, `reversal`. The body names the cards to tap (`{"card":{"pan","expiry"}}`; the decline matrix takes `plain`, `frozen`, `blocked_category` and `daily_limit` cards plus `available_minor` and `daily_limit_minor`). The answer lists the steps with the code each should get.
  - `POST /v1/load`: `{cards:[{pan, expiry}], rate_per_second (1 to 1000), duration_seconds (1 to 600), amount_minor (default 100), merchant_id (default SIMCOFFEE000001)}` sends one authorization every 1/rate seconds, rotating through the cards, each in its own goroutine so a slow reply never holds back the next ([ADR 0049](../../docs/adr/0049-one-trace-test-load-generator-and-latency-gate.md)). It answers when the run ends with `{rate_per_second, duration_seconds, planned, sent, approved, declined, errors, response_codes, latency_ms:{p50,p95,p99,max}, elapsed_ms, max_lag_ms}`. Latency is only the wait between sending the 0100 and reading the 0110; an error is a tap with no reply or answered 91, a decline any other code but 00; `max_lag_ms` is how far behind schedule the generator ever fell. `make load` drives it.
  - `GET` and `PUT /v1/faults`: `{"lose_replies": true}` makes every 0100 behave as if its reply never came.
  - Each POST needs an `Idempotency-Key`; a repeat replays the stored reply, the same key with another body is 409, and only 2xx replies are stored. Errors are `{"error","message"}`.
  - Merchants: `SIMCOFFEE000001` (5814), `SIMGROCER000001` (5411), `SIMCASINO000001` (7995), `SIMHOTEL0000001` (7011), and `SHOP30000000001` (5651, Shop3).
- **Serves (acquirer API, built):** payment tokens, authorizations and reversals for outside merchants such as Shop3, on the same listener. The contract is `api/acquirer.openapi.yaml` ([ADR 0035](../../docs/adr/0035-acquirer-api-contract-first.md), [ADR 0038](../../docs/adr/0038-acquirer-api-conventions-and-contract-checks.md)); the handlers' choices are in [ADR 0050](../../docs/adr/0050-network-sim-serves-the-acquirer-api.md). Captures and refunds are served from M3: until then they, and every unknown route, answer `404 {"error":"not_found"}`.
  - `POST /v1/acquirer/payment_tokens` (no API key, test cards only): the card and its bounds in, a random one-time token out (`pt_` plus 43 characters); only its hash is stored. Refused with 400 (bad body, expiry not in the next five minutes), 422 `unknown_merchant` or 422 `invalid_card` (fails the Luhn check). The 429 is not sent: this simulator is not hosted.
  - `POST /v1/acquirer/authorizations` (`Authorization: Bearer <merchant key>`): the token is checked first (unused, unexpired, this merchant, this session, this currency, amount at or under its maximum) and spent in the same transaction that stores the `0100`; a failed check is 422 `token_rejected` and sends no card message. A decline is 200 `approved: false`; no `0110` is 200 `approved: false`, code `91`, stored.
  - `POST /v1/acquirer/reversals`: sends a `0400` for a lifecycle of the key's merchant and answers `{response_code}`; no `0410` is 503 `acquirer_unavailable`, not stored.
  - Every POST needs an `Idempotency-Key`; its scope is the merchant and the operation. Only 2xx replies are stored; the stored reply of a token request holds the token and is deleted when the token expires. `traceparent` is accepted and ignored (ISO 8583 has no field for it).
  - Merchant keys: `DRIZZLE_NETWORK_SIM_MERCHANT_KEYS` (`ID=key,ID=key`, default Shop3's public development key for `SHOP30000000001`). Start-up makes exactly these the valid keys.
- **Calls:** `card-auth` over ISO 8583 (`DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR`, default `127.0.0.1:8583`, acquirer ID `DRIZZLE_NETWORK_SIM_ACQUIRER_ID`); the chain (watches its settlement wallet, later).
- **Events:** None. It is not part of Drizzle's event bus.

## Data

Its own `network_sim` database, role `network_sim_app`: the lifecycle ID and STAN sequences (a restart carries on), every 0100 and 0400 it sent (the card number is kept in the clear, ADR 0033), the merchants (with the hashes of their API keys), the payment tokens (hashed, with the card number) and the stored replies of the control API and the acquirer API. The business date comes with day close.

## Failure modes

- A 0100 with no reply in `DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT` (default 2 s): a timeout reversal under a new STAN, up to three sends of the same 0400.
- A repeat after a 91 must reuse the first message (same STAN and DE7); the simulator resends only stored messages.
- A dropped connection to card-auth is redialled on the next send, and start-up needs no card-auth: the two start in any order and card-auth can restart under a running simulator. A message in flight at the drop is never resent under a new STAN or lifecycle: the call ends in a stored `timed_out` reply, and its timeout reversal is sent again (the same 0400, up to three sends, one second apart after a closed connection) once the connection is back. A tap that races the drop can time out even though the next one succeeds.
- A crash between spending a payment token and storing the authorization reply leaves the token spent: a retry under the same key is `token_rejected`. The payer asks for a new token.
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

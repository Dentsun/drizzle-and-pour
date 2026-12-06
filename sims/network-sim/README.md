# network-sim

Simulator, outside Drizzle. Milestones M2, M3, M5.

## Job

Plays merchant, acquirer and card network. Talks to Drizzle only as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet. It never calls another Drizzle service, so the cards it taps are prepared by the caller ([ADR 0048](../../docs/adr/0048-network-sim-control-api-scenarios-and-how-e2e-runs-the-services.md)).

## Interfaces

- **Serves (control API, built):** HTTP on `DRIZZLE_NETWORK_SIM_ADDR` (default `127.0.0.1:8091`). The clearing routes are the last group below; settlement status comes later.
  - `POST /v1/authorizations`: `{pan, expiry (YYMM), amount_minor, currency (USD, EUR, GBP or 3 digits; default USD), merchant_id, auth_type (FIN or EST)}` sends a 0100 on a fresh lifecycle and answers `{lifecycle_id, stan, response_code, approval_code}`. When no reply comes the answer has `timed_out` and `timeout_reversal_code`, because the network then sends a timeout reversal.
  - `POST /v1/reversals`: `{lifecycle_id, new_total_minor?}` sends a 0400 under a new STAN, full or partial. No 0410 (a closed connection included) is a stored `timed_out` reply, so repeat under a new key.
  - `POST /v1/scenarios/{name}`: `approved-tap`, `decline-matrix`, `duplicate-request`, `race-last-funds`, `reversal`. The body names the cards to tap (`{"card":{"pan","expiry"}}`; the decline matrix takes `plain`, `frozen`, `blocked_category` and `daily_limit` cards plus `available_minor` and `daily_limit_minor`). The answer lists the steps with the code each should get.
  - `POST /v1/load`: `{cards:[{pan, expiry}], rate_per_second (1 to 1000), duration_seconds (1 to 600), amount_minor (default 100), merchant_id (default SIMCOFFEE000001)}` sends one authorization every 1/rate seconds, rotating through the cards, each in its own goroutine so a slow reply never holds back the next ([ADR 0049](../../docs/adr/0049-one-trace-test-load-generator-and-latency-gate.md)). It answers when the run ends with `{rate_per_second, duration_seconds, planned, sent, approved, declined, errors, response_codes, latency_ms:{p50,p95,p99,max}, elapsed_ms, max_lag_ms}`. Latency is only the wait between sending the 0100 and reading the 0110; an error is a tap with no reply or answered 91, a decline any other code but 00; `max_lag_ms` is how far behind schedule the generator ever fell. `make load` drives it.
  - `GET` and `PUT /v1/faults`: `{"lose_replies", "bad_control_total", "bad_checksum"}`, each a boolean, replaced as a set (a switch left out is off). `lose_replies` makes every 0100 behave as if its reply never came. The other two corrupt the clearing file as it is served: `bad_control_total` changes the trailer's `purchases_minor` and `net_minor` and leaves its hash valid, `bad_checksum` changes the hash. The stored file is never touched, so it is correct again once the switch is off.
  - **Clearing** ([ADR 0063](../../docs/adr/0063-network-sim-clearing-files-captures-and-the-business-date.md)). The network owns the calendar: the open business date starts at the real UTC date and moves one day per close, nothing else moves it. Every 0100 carries the open date in DE15 (MMDD).
    - `POST /v1/captures`: `{lifecycle_id, amount_minor, final}` queues a purchase record on the open date and answers 201 `{capture_id, business_date}`. It is not capped at the authorized amount, so a scripted merchant can clear a tip. `POST /v1/refunds`: `{lifecycle_id, amount_minor}` queues a refund, 201 `{refund_id, business_date}`; refunds may not add up to more than was captured. `POST /v1/force-posts`: `{pan, expiry, amount_minor, mcc, merchant}` queues a purchase for a card with no authorization on a lifecycle ID of its own, 201 `{force_post_id, lifecycle_id, business_date}`.
    - On both capture and refund, an authorization that was declined, timed out or reversed, a capture after a final one, or a refund before any capture is 409 `invalid_state`; an unknown lifecycle is 404.
    - `POST /v1/days/close`: body `{}` or `{"business_date":"YYYY-MM-DD"}`. It cuts the open date's file and settlement advice, computes interchange, opens the next date and answers `{business_date, record_count, net_minor}`. With a date: the open date is cut, an already closed date answers with its stored file's totals and changes nothing (so a retry after a lost reply cannot close the next day), a later date is 409 `date_not_open`. A day with no records is a file with a header and a trailer. A capture racing the close lands in one file or the other, never both.
    - `GET /v1/clearing-files/{date}`: the file as JSON Lines (`application/x-ndjson`): a header `{type, file_id, business_date, version}`, one `record` line per capture, refund or force-post (`seq`, `lifecycle_id`, `kind` purchase or refund, `pan`, `amount_minor`, `currency`, `interchange_minor`, `final`, `mcc`, `merchant`, `approval_code` unless a force post), then a trailer `{record_count, purchases_minor, refunds_minor, interchange_minor, net_minor, sha256}`. `net_minor` is purchases minus refunds minus interchange. `sha256` is the lowercase hex SHA-256 of the bytes of every line before the trailer, each line including its `\n`. 404 until the date is cut.
    - `GET /v1/settlement-advice/{date}`: `{business_date, net_minor, currency "USD", asset "USDC", chain_id, settlement_address}`; the net is the file's. 404 until the date is cut.
    - `GET` and `PUT /v1/interchange`: `{"mode":"off"|"flat"}`. Off (the default, or `DRIZZLE_NETWORK_SIM_INTERCHANGE`) is zero on every record. Flat is 1.5% of a purchase plus 5 cents, rounded half up and capped at the amount (540 gives 13, 100 gives 7, 1 gives 1); refunds carry none. It is applied when the day is cut.
    - Callers: `drizzlectl close-day` (cut, then `pour`'s `CloseDay`) and `drizzlectl capture`, and the clearing scenarios of `make test-e2e` ([ADR 0067](../../docs/adr/0067-clearing-scenarios-end-to-end.md)). The control API sends no incremental authorization (`auth_type` is `FIN` or `EST`, one row per lifecycle); the scenario that needs one sends the 0100 `INC` to card-auth itself.
  - Each POST needs an `Idempotency-Key`; a repeat replays the stored reply, the same key with another body is 409, and only 2xx replies are stored. Errors are `{"error","message"}`.
  - Merchants: `SIMCOFFEE000001` (5814), `SIMGROCER000001` (5411), `SIMCASINO000001` (7995), `SIMHOTEL0000001` (7011), and `SHOP30000000001` (5651, Shop3).
- **Serves (acquirer API, built):** payment tokens, authorizations and reversals for outside merchants such as Shop3, on the same listener. The contract is `api/acquirer.openapi.yaml` ([ADR 0035](../../docs/adr/0035-acquirer-api-contract-first.md), [ADR 0038](../../docs/adr/0038-acquirer-api-conventions-and-contract-checks.md)); the handlers' choices are in [ADR 0050](../../docs/adr/0050-network-sim-serves-the-acquirer-api.md). Every unknown route answers `404 {"error":"not_found"}`.
  - `POST /v1/acquirer/payment_tokens` (no API key, test cards only): the card and its bounds in, a random one-time token out (`pt_` plus 43 characters); only its hash is stored. Refused with 400 (bad body, expiry not in the next five minutes), 422 `unknown_merchant` or 422 `invalid_card` (fails the Luhn check). The 429 is not sent: this simulator is not hosted.
  - `POST /v1/acquirer/authorizations` (`Authorization: Bearer <merchant key>`): the token is checked first (unused, unexpired, this merchant, this session, this currency, amount at or under its maximum) and spent in the same transaction that stores the `0100`; a failed check is 422 `token_rejected` and sends no card message. A decline is 200 `approved: false`; no `0110` is 200 `approved: false`, code `91`, stored.
  - `POST /v1/acquirer/reversals`: sends a `0400` for a lifecycle of the key's merchant and answers `{response_code}`; no `0410` is 503 `acquirer_unavailable`, not stored. A lifecycle that has a capture is 409 `invalid_state`: refund it instead.
  - Every POST needs an `Idempotency-Key`; its scope is the merchant and the operation. Only 2xx replies are stored; the stored reply of a token request holds the token and is deleted when the token expires. `traceparent` is accepted and ignored (ISO 8583 has no field for it).
  - `POST /v1/acquirer/captures` (`{lifecycle_id, amount_minor, final}`) and `POST /v1/acquirer/refunds` (`{lifecycle_id, amount_minor}`), keyed by the merchant: 201 `{capture_id | refund_id, business_date}` for the open date. Another merchant's lifecycle is 404. 409 `invalid_state` as above; 422 `amount_exceeds_limit` when captures would pass the authorized amount (lowered by a partial reversal) or refunds the amount captured. They are the control routes' twins except that the capture limit is enforced.
  - Merchant keys: `DRIZZLE_NETWORK_SIM_MERCHANT_KEYS` (`ID=key,ID=key`, default Shop3's public development key for `SHOP30000000001`). Start-up makes exactly these the valid keys.
- **Calls:** `card-auth` over ISO 8583 (`DRIZZLE_NETWORK_SIM_CARD_AUTH_ADDR`, default `127.0.0.1:8583`, acquirer ID `DRIZZLE_NETWORK_SIM_ACQUIRER_ID`); the chain (watches its settlement wallet, later).
- **Events:** None. It is not part of Drizzle's event bus.

## Data

Its own `network_sim` database, role `network_sim_app`: the lifecycle ID and STAN sequences (a restart carries on), every 0100 and 0400 it sent (the card number is kept in the clear, ADR 0033), the merchants (with the hashes of their API keys), the payment tokens (hashed, with the card number) and the stored replies of the control API and the acquirer API. The open business date (one row), the clearing records queued for it (each keyed by the request that made it, so a retry returns its record) and the clearing file cut for each closed date (its bytes as cut, with the totals and the close request's key).

## Failure modes

- A 0100 with no reply in `DRIZZLE_NETWORK_SIM_REPLY_TIMEOUT` (default 2 s): a timeout reversal under a new STAN, up to three sends of the same 0400.
- A repeat after a 91 must reuse the first message (same STAN and DE7); the simulator resends only stored messages.
- A dropped connection to card-auth is redialled on the next send, and start-up needs no card-auth: the two start in any order and card-auth can restart under a running simulator. A message in flight at the drop is never resent under a new STAN or lifecycle: the call ends in a stored `timed_out` reply, and its timeout reversal is sent again (the same 0400, up to three sends, one second apart after a closed connection) once the connection is back. A tap that races the drop can time out even though the next one succeeds.
- A crash between spending a payment token and storing the authorization reply leaves the token spent: a retry under the same key is `token_rejected`. The payer asks for a new token.
- A claim left by a crash is taken over by a retry after five minutes, or after fifteen for `/v1/load`, whose live run can hold its claim that long.
- A capture, refund, force-post or close whose reply was lost is repeated under the same key: the record or file the first one made is returned, so a retry after a crash neither queues a second record nor cuts the next date. A close retried under a new key should name its date.
- The open date moves only on a close, so a card-auth hold placed on date D expires at the close of D+7 (ADR 0063). DE15 carries no year: the year is the nearest to the real clock, which holds while the simulated date stays within half a year of it.
- Fault switches still to come: slow replies, advice mismatch.

## Run it

Needs Postgres with the `network_sim` database and role (`make up`, then `make migrate`) and card-auth listening. If the volume pre-dates this service, run `make down` first: the init scripts run once per volume. `make test-e2e` plays the card and clearing scenarios against all the services (`pour` and Temporal included) and checks one tap's trace. `make load` runs the latency gate (100 a second for 5 minutes).

## Layout

- `api/`: the acquirer API contract. Checked by `test/contracts` and `make check-contracts`.
- `cmd/network-sim/`: the binary's entry point.
- `internal/sim/`: messages, sending, timeouts, the scenarios, the load run, and clearing (queued records, the cut, the file).
- `internal/load/`: the open-loop pacing and the latency summary.
- `internal/api/`: the HTTP control API and its idempotency.
- `internal/config/`: environment settings.
- `internal/networksimtest/`: the Postgres harness and a fake issuer, for tests.
- `db/migrations/`, `db/queries/`: this component's own database. Nothing else reads it.
- `internal/`: code private to this component. Nothing outside this folder can import it.

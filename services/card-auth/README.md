# card-auth

Edge service, Drizzle path. Milestone M2.

## Job

The ISO 8583 endpoint. Turns 0100 (authorizations and incrementals), 0400 and 0800 messages into decisions and replies, inside 80 ms ([ADR 0047](../../docs/adr/0047-card-auth-dedupe-void-and-reversal-flow.md)).

## Interfaces

- **Serves:** TCP `DRIZZLE_CARD_AUTH_ADDR` (default `127.0.0.1:8583`): 2-byte length header, one long-lived connection carrying many in-flight messages, built on `platform/iso8583`.
- **Hold expiry:** a base 0100 may carry DE15, the network's business date (MMDD; the year is the candidate nearest the real clock). The hold then expires at the last microsecond of that UTC date plus its life (7 days, 30 for lodging and car rental), the instant `pour` closes the day at, so a hold placed on date D expires at the close of D+7. Without DE15 it expires its life after the clock's now, as before. A DE15 that is not a date is a format error (30). [ADR 0063](../../docs/adr/0063-network-sim-clearing-files-captures-and-the-business-date.md).
- **Calls:** `policy.Authorize`, then `ledger.PlaceHold` (key `hold:<lifecycle>`) or `IncrementHold` (key `inc:<lifecycle>:<DE11>`); `policy.Release` when the ledger refuses; `ledger.ReleaseHold` for reversals and for the void loop. Both clients are opened and waited on until READY before the first message is served.
- **Events:** `card.authorized`, `card.declined`, `card.reversed` through the outbox, topic `drizzle.auth.v1`, keyed by account ID (by lifecycle ID for a decline made before the card was resolved). Each carries the message's `traceparent`. Debezium connector: `deploy/compose/debezium/outbox-card-auth.json`.
- **Metrics and traces:** OTel instruments pushed by `otel.Setup`, so there is no metrics port: `drizzle_auth_requests_total{mti,response_code}`, `drizzle_auth_duration_seconds{outcome}`, `drizzle_auth_stage_duration_seconds{stage}` (`parse`, `queue`, `policy`, `ledger`, `persist`), `drizzle_auth_void_pending`. One root span per message with `mti`, `stan`, `lifecycle_id`, `response_code`.

## Data

`auth_messages` in the `card_auth` database, role `card_auth_app`: one row per message, keyed `auth|DE32|DE11|DE7` or `rev|DE32|DE11|DE7`, holding the claim, the status (`in_flight`, `done`, `void_pending`, `voided`) and what the reply needs (code, DE38, hold, accounts, amount). A repeat is answered from the row. Plus the `outbox` table: a daily in-process prune (`platform/prune`, ADR 0114) deletes outbox rows older than `DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER` (a Go duration, default 168h: Kafka keeps a topic that long, so a row outlives its publication), 1,000 per statement. Replicas share the database, so any number can run.

## Responses

- Format error (a missing required field, an unknown DE48, an unparseable frame): 30. No row, no event.
- Policy declines: 14 unknown card, 62 inactive, 54 expired, 12 currency, 57 category or merchant, 61 limit, 05 when the void of a timed-out tap reached policy before that tap's authorize (`LIFECYCLE_REVERSED`). Declined before policy: DE3 other than `000000` is 12, a zero amount is 13. A request policy calls invalid, or a reason with no code, is 96.
- Ledger refusals: 51 no funds; 05 for a reversed lifecycle, a missing hold or an ended hold; 96 for anything else. The reservation is given back first.
- 05 without a row, event or call to policy or the ledger: a second base 0100 on a lifecycle that already has a base authorization. A declined first attempt does not block a retry with a new STAN; a first attempt that is in flight, `void_pending`, `voided` or approved does, so a retry after a 91 must reuse its STAN.
- 05 for an incremental from another card than the lifecycle's, or on a lifecycle with no approved base. The reservation is given back and `IncrementHold` is not called.
- 30 for a reused DE32, DE11 and DE7 key that belongs to a different lifecycle, kind or amount: the stored reply is not replayed.
- 91: no decision in time, or the card's line is full. The row is `void_pending` before the reply goes out.
- 0800 with DE70 `001` or `301`: 0810 `00`, no database. Any other DE70: 30.

## Per-card queue

A burst of taps on one card would otherwise wait at the card's rows in policy and the ledger, where the wait counts against each call's budget ([ADR 0109](../../docs/adr/0109-same-card-burst-queue-in-card-auth.md)). After its row is claimed, a 0100 waits in an in-memory line keyed by the card number's HMAC (never the number) until the card's earlier taps are done; only then does it call policy and the ledger. A waiting tap holds no connection and no transaction, and its wait ends a policy budget before its deadline: a tap whose turn has not come by then could not finish its calls, so it is answered 91 like any other timeout and calls nothing. The line is at most `DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH` taps (default 32), the one calling included; one more is answered 91 at once, through the same `void_pending` mark. Reversals, repeats of a stored reply, second base authorizations and the 12 and 13 refusals, which need no call, do not queue.

The queue only orders work: it never approves or declines. Policy's limit upsert and the ledger's conditional update still decide (INV-4). With one replica the line is exact; with several, each has its own line, so two taps of one card can reach the ledger together and the ledger refuses the second approval.

At the production budgets the line does not yet fit a 20-tap burst inside the deadline: the tail answers 91, and the race test there asserts at most one approval rather than exactly one ([ADR 0119](../../docs/adr/0119-same-card-burst-race-split-at-production-budgets.md)).

## Failure modes

- Duplicate request: the stored reply is returned and no second hold is placed.
- Live duplicate while the original is in flight: it waits for the row to settle and resends that reply, never a 91. If the original died, the first waiter past deadline plus the mark budget takes the row over and runs it again with a fresh deadline; every downstream call is keyed, so that is safe. The wait is capped (three deadlines plus the mark budget), and past the cap there is no reply.
- No decision within 80 ms (policy 20 ms, ledger 30 ms, capped by the time left), or any failure that is not a typed refusal: mark `void_pending` (the write is bounded by `DRIZZLE_CARD_AUTH_MARK_BUDGET`, default 250 ms, ADR 0123), answer from the row (91). If the mark fails, no reply. The mark runs on its own pool of four connections, opened at start and never pinged on acquire, so a burst that takes every connection of the main pool cannot stop a 91 from being recorded. The void loop stays on the main pool, because it holds a transaction across its ledger and policy calls.
- Void loop (every replica, every `DRIZZLE_CARD_AUTH_VOID_INTERVAL`): `ReleaseHold` then `policy.Release` until both succeed, then `voided`. A row that keeps failing goes to the back of the queue. `drizzle_auth_void_pending` counts the queue.
- Reversal (0400): the release is the running total of the lifecycle minus DE95's new total (no DE95 or 0 releases all), computed under a per-lifecycle lock. It never answers 91: if it cannot finish, there is no reply, the row stays `in_flight`, and the retry takes it over. DE90 is checked for shape and not otherwise used in v1.
- Reversal before its authorization: the ledger leaves a tombstone, a later `PlaceHold` fails with `LIFECYCLE_REVERSED`, mapped to 05.
- Crash after the hold but before the reply: a network retry or a reversal (through the stale takeover) resolves it, because both paths are keyed by lifecycle ID and STAN; the void loop handles only rows already marked `void_pending`.
- Panic in a handler: logged (type and stack only), no reply, the connection survives.
- Shutdown: new messages are dropped, handlers in flight get up to 5 s, then the server closes and the void loop stops. Handler goroutines are unbounded and connections have no read idle timeout (both inherited from `platform/iso8583`, ADR 0046).
- Known leak: a stale `in_flight` row with no retry is not swept. (A `policy.Release` that overtakes its `Authorize` no longer leaves a reservation counted: closed by ADR 0116.)
- Nothing logs, returns in an error or puts on a span the card number, its hash or a raw message.

## Run it

Needs Postgres with the `card_auth` database and the `card_auth_app` role (`make up`, then `make migrate`), a running policy and ledger, and for events Kafka Connect with the connector registered after the migrations (`make connectors`). Settings (`env.example`): `DRIZZLE_CARD_AUTH_ADDR`, `DRIZZLE_CARD_AUTH_PG_USER`, `_PASSWORD`, `_DATABASE` (default `card_auth_app`, `card_auth_app`, `card_auth`), `DRIZZLE_PAN_HMAC_KEY` (required, 32 bytes or more, used as the variable's own bytes, the same value accounts-api uses), `DRIZZLE_POLICY_TARGET` (default `localhost:9111`), `DRIZZLE_LEDGER_TARGET` (default `localhost:9101`), `DRIZZLE_CARD_AUTH_DEADLINE` (80ms), `DRIZZLE_CARD_AUTH_POLICY_BUDGET` (20ms), `DRIZZLE_CARD_AUTH_LEDGER_BUDGET` (30ms), `DRIZZLE_CARD_AUTH_VOID_INTERVAL` (250ms), `DRIZZLE_CARD_AUTH_MARK_BUDGET` (250ms), `DRIZZLE_CARD_AUTH_CARD_QUEUE_DEPTH` (32, a positive integer), `DRIZZLE_CARD_AUTH_PRUNE_OUTBOX_AFTER` (168h). Durations must be positive.

## Layout

- `cmd/card-auth/`: the binary's entry point.
- `internal/service/`: the handler (claim, per-card queue, authorization, reversal, void loop, events, metrics).
- `internal/config/`: environment settings.
- `internal/cardauthtest/`: the Postgres harness and in-process fakes of the ledger and policy, for tests.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

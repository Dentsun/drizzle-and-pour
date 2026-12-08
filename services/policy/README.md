# policy

Core service, Drizzle path. Milestone M2.

## Job

Every authorization rule except the funds check, plus the daily-limit counter.

## Interfaces

- **Serves:** gRPC `drizzle.policy.v1.PolicyService` on `DRIZZLE_POLICY_ADDR` (default `127.0.0.1:9111`): `Authorize(pan_hmac, amount, mcc, expiry, lifecycle_id, stan, merchant_id)`, `Release(lifecycle_id, stan)`, `GetDecision(decision_id)` and `ResolveCard(pan_hmac)` (card HMAC to accounts, used by `pour` for force posts). A decline is a normal reply with `approved = false`; a refused call is a gRPC status with a `PolicyError` reason (`InvalidArgument` for a bad request, `NotFound` for an unknown decision or card, `Aborted` when the database rolled back a deadlock and the same request may be sent again).
- **Calls:** Nothing.
- **Events:** Consumes `card.created`, `card.updated`, `subaccount.created` and `subaccount.updated` (to build the `spenders` read model) and `hold.released` (to free a reservation), as consumer group `policy`. It skips `hold.placed` and `hold.changed` and does not read `account.*`: a card or sub-account event carries the account and ledger account it needs (ADR 0044).

## Data

`spenders`, `limit_usage`, `reservations`, `decisions` (one per authorization message, with the result of every rule evaluated) and `inbox`, in the `policy` database as the `policy_app` role (insert and a few column updates; its only delete is the inbox prune).

- `spenders`: one row per card or sub-account (`kind` is `card` or `subaccount`, `source_id`). The limits and lists come in the event; `policy` applies no defaults. A card event is applied in order (one partition per card); a sub-account event older than the stored `version` is ignored. A closed sub-account keeps its card hash so a late clearing still resolves.
- `reservations`: one row per lifecycle ID and DE11, with `amount_minor` (reserved) and `open_minor` (still reserved) and `usage_date` (the UTC day it was counted in). A release lowers `open_minor` and that day's `limit_usage`; a commit lowers `open_minor` only. A tombstone is a `released` row with no spender and amount 0, left by a `Release` that found no reservation (ADR 0116).
- `inbox`: `(consumer, event_id)`, written in the same transaction as the event's effect, so a redelivery changes nothing. A daily in-process prune (`platform/prune`, ADR 0114) deletes inbox rows older than `DRIZZLE_POLICY_PRUNE_INBOX_AFTER` (default 336h, past any Kafka redelivery, so a redelivered event still finds its row and applies once), 1,000 per statement.

## Failure modes

- Rule order, first failure wins: not released (05: a tombstone under the key, checked under the claim; the reply carries this one rule), card known (14), spender active (62; frozen, closing, closed and pending all decline), card not expired (54), spender not expired (54), USD (12), category allowed (57), merchant allowed (57, only for a spender with a list), per-transaction limit (61), daily limit (61). A card is valid through the end of its expiry month in UTC, and the request's expiry must equal the card's. A spender is expired at its `expires_at` instant. The merchant id is compared trimmed and case-sensitive.
- Concurrent taps: the daily limit is reserved in one conditional upsert on `limit_usage`, so two requests can't both pass. Each authorization and incremental reserves its own amount (lifecycle ID + DE11).
- Short lock on the contended row: taps on one card queue on its `limit_usage` row, so `Authorize` reads the spender and checks the other rules before its transaction, and the upsert, the reservation and the decision are one statement, the last before the commit. The row is held for the commit alone, on an approval and on a limit decline (`TestAuthorize_LimitUpsertIsTheLastStatementBeforeCommit`, `TestAuthorize_SameSpenderBurst_NeverOverReservesDailyLimit`).
- Repeats: `Authorize` takes an advisory lock on (lifecycle ID, stan) and then reads the stored decision, so a duplicate or a concurrent copy returns the same decision and reserves nothing; the rules it checked before the lock are thrown away, even if the card was frozen or the reservation released since. A repeat with another amount or card gets the stored decision too: v1 does not compare payloads. `Release` takes the same lock before the same conditional transition the `hold.released` event uses, so a repeat changes nothing.
- Release before its Authorize: a `Release` that finds no reservation for (lifecycle ID, stan) writes a released tombstone under the same lock, so the late `Authorize` stores a `LIFECYCLE_REVERSED` decline (05) and reserves nothing, and its repeats get that stored reply. A `Release` that arrives while the `Authorize` transaction is open waits for it and releases the reservation (`TestRelease_BeforeAuthorize_LateAuthorizeHoldsNothing`, `TestRelease_AuthorizeRace_OneOutcome`). A tombstone is never open, so `drizzle_policy_stuck_reservations` (reservations still open after `DRIZZLE_POLICY_STUCK_AFTER`, default 744h: past the longest hold life of 30 days) counts only real orphans, such as a crash between the reservation and the hold.
- Stale read model: card changes arrive by event and must apply within 1 second. A record that fails five times goes to `<topic>.dlq` and raises `drizzle_consumer_dead_letters_total`, so one bad record cannot stall the cards behind it.
- Two routes free a reservation: the direct `Release` call and `hold.released`. Both are one conditional transition on `status = 'reserved'`, so a reservation ends once. An increment void is matched by the event's `increment_key` (`inc:<lifecycle_id>:<DE11>`); any other release is taken from the lifecycle's open reservations oldest first, and a release that leaves nothing held closes them all. `CAPTURED` commits instead of releasing (ADR 0044).

## Local setup

`deploy/compose/postgres/init/04-policy-role.sh` creates the `policy_app` role only when the Postgres volume is first created. A volume from before this service existed lacks the role and the migration's grants fail: run `make down` with volume removal, or create the role by hand.

## Layout

- `cmd/policy/`: the binary's entry point: serves gRPC and consumes events in one process (the first to stop stops the other); reads `DRIZZLE_POLICY_PG_USER`, `_PASSWORD` and `_DATABASE` (default role `policy_app`, database `policy`) and `DRIZZLE_KAFKA_BROKERS` (default `localhost:19092`), `DRIZZLE_POLICY_ADDR`, `DRIZZLE_POLICY_STUCK_AFTER` and `DRIZZLE_POLICY_PRUNE_INBOX_AFTER`.
- `internal/`: code private to this component. Nothing outside this folder can import it. `consumer` applies events, `reservations` ends reservations, `service` is the gRPC server (`rules.go` holds the pure rule order), `policytest` is the test database harness.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

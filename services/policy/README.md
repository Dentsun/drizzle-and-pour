# policy

Core service, Drizzle path. Milestone M2.

## Job

Every authorization rule except the funds check, plus the daily-limit counter.

## Interfaces

- **Serves:** gRPC: `Authorize`, `Release`, `GetDecision`, `ResolveCard` (card HMAC to accounts, used by `pour` for force posts). Planned for the next task: today the binary only consumes events and has no port.
- **Calls:** Nothing.
- **Events:** Consumes `card.created`, `card.updated`, `agent.created` and `agent.updated` (to build the `spenders` read model) and `hold.released` (to free a reservation), as consumer group `policy`. It skips `hold.placed` and `hold.changed` and does not read `account.*`: a card or agent event carries the account and ledger account it needs (ADR 0044).

## Data

`spenders`, `limit_usage`, `reservations`, `decisions` (rule results per decision) and `inbox`, in the `policy` database as the `policy_app` role (insert and a few column updates, no deletes).

- `spenders`: one row per card or agent (`kind`, `source_id`). The limits and lists come in the event; `policy` applies no defaults. A card event is applied in order (one partition per card); an agent event older than the stored `version` is ignored. A closed agent keeps its card hash so a late clearing still resolves.
- `reservations`: one row per lifecycle ID and DE11, with `amount_minor` (reserved) and `open_minor` (still reserved) and `usage_date` (the UTC day it was counted in). A release lowers `open_minor` and that day's `limit_usage`; a commit lowers `open_minor` only.
- `inbox`: `(consumer, event_id)`, written in the same transaction as the event's effect, so a redelivery changes nothing.

## Failure modes

- Rule order, first failure wins: card known (14), active (62), not expired (54), USD (12), category allowed (57), per-transaction limit (61), daily limit (61).
- Concurrent taps: the daily limit is reserved in one conditional update, so two requests can't both pass. Each authorization and incremental reserves its own amount (lifecycle ID + DE11).
- Stale read model: card changes arrive by event and must apply within 1 second. A record that fails five times goes to `<topic>.dlq` and raises `drizzle_consumer_dead_letters_total`, so one bad record cannot stall the cards behind it.
- Two routes free a reservation: the direct `Release` call and `hold.released`. Both are one conditional transition on `status = 'reserved'`, so a reservation ends once. An increment void is matched by the event's `increment_key` (`inc:<lifecycle_id>:<DE11>`); any other release is taken from the lifecycle's open reservations oldest first, and a release that leaves nothing held closes them all. `CAPTURED` commits instead of releasing (ADR 0044).

## Local setup

`deploy/compose/postgres/init/04-policy-role.sh` creates the `policy_app` role only when the Postgres volume is first created. A volume from before this service existed lacks the role and the migration's grants fail: run `make down` with volume removal, or create the role by hand.

## Layout

- `cmd/policy/`: the binary's entry point: reads `DRIZZLE_POLICY_PG_USER`, `_PASSWORD` and `_DATABASE` (default role `policy_app`, database `policy`) and `DRIZZLE_KAFKA_BROKERS` (default `localhost:19092`).
- `internal/`: code private to this component. Nothing outside this folder can import it. `consumer` applies events, `reservations` ends reservations, `policytest` is the test database harness.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

# policy

Core service, Drizzle path. Milestone M2.

## Job

Every authorization rule except the funds check, plus the daily-limit counter.

## Interfaces

- **Serves:** gRPC: `Authorize`, `Release`, `GetDecision`, `ResolveCard` (card HMAC to accounts, used by `pour` for force posts).
- **Calls:** Nothing.
- **Events:** Consumes `card.*` and `account.*` (to build the `spenders` read model) and `hold.released` (to free a reservation).

## Data

`spenders`, `limit_usage`, `reservations`, `decisions` (rule results per decision).

## Failure modes

- Rule order, first failure wins: card known (14), active (62), not expired (54), USD (12), category allowed (57), per-transaction limit (61), daily limit (61).
- Concurrent taps: the daily limit is reserved in one conditional update, so two requests can't both pass. Each authorization and incremental reserves its own amount (lifecycle ID + DE11).
- Stale read model: card changes arrive by event and must apply within 1 second.

## Layout

- `cmd/policy/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

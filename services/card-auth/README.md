# card-auth

Edge service, Drizzle path. Milestone M2.

## Job

The ISO 8583 endpoint. Turns 0100, 0400 and 0800 messages into decisions and replies.

## Interfaces

- **Serves:** TCP port 8583: 2-byte length header, one long-lived connection carrying many in-flight messages.
- **Calls:** `policy.Authorize`, then `ledger.PlaceHold` / `IncrementHold` / `ReleaseHold`; `policy.Release` when the hold fails.
- **Events:** Publishes `card.authorized`, `card.declined`, `card.reversed`.

## Data

`auth_messages`: the stored reply for each dedupe key (`auth|DE32|DE11|DE7`). Stateless otherwise, so any number of replicas can run.

## Failure modes

- Duplicate request: the stored reply is returned and no second hold is placed.
- No decision within 80 ms: mark the row `void_pending`, reply 91; a background loop releases hold and reservation until both succeed.
- Crash after the hold but before the reply: a network retry or reversal resolves it, because both paths are keyed by lifecycle ID.
- Live duplicate while the original is in flight: wait for it and resend its reply, never a 91.
- Reversal before its authorization: `ledger` leaves a tombstone, a later `PlaceHold` fails with `LIFECYCLE_REVERSED`, mapped to code 05.

## Layout

- `cmd/card-auth/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.
- `db/migrations/`, `db/queries/`: this service's own database. No other service reads it.

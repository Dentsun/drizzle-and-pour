---
status: accepted
---

# Ledger events through the outbox

Accepted. Taken without asking during the M1 run; ratified by Denton, 2026-12-04.

## Context

Step 1.4 of M1 makes the ledger publish what it changes: five events, written to the `outbox` table in the same database transaction as the change, so a rollback leaves no event and a replay writes no second one (ADR 0014 covers the Debezium and Kafka path). The decisions left open were the payload shape, the topics and keys, exactly when each event is written, and how to compute `account.overdrawn`.

## Decision

- **Payload shape.** `outbox.payload` holds a marshalled `Envelope` (`proto/drizzle/events/v1/envelope.proto`) whose `payload` is an `Any` of a message from the new `proto/drizzle/events/v1/ledger.proto`. `envelope.proto` says it wraps every event that leaves a service, and the M0 integration test of `platform/outbox` stores exactly that. `platform/outbox`'s own comment says only "raw protobuf bytes", so the two readings were possible; the Envelope is the one the M0 test and the proto comment agree on. `Envelope.event_id` equals `outbox.id`, a fresh UUIDv7 per event (`google/uuid`, already a direct dependency). `occurred_at` is database time (the row's `created_at` or `updated_at`), because the ledger has no clock of its own and reads none. `traceparent` is empty until tracing reaches the ledger.
- **Messages.** `HoldPlaced`, `HoldChanged`, `HoldReleased` (with a `Reason` of `REVERSED`, `EXPIRED` or `CAPTURED`), `TransactionPosted` (entries as account ID, direction and amount; the `reference` is not copied), `AccountOverdrawn`. Money is `int64` minor units, IDs are strings.
- **Topics and keys.** Aggregate type `hold` (topic `drizzle.hold.v1`) for the three hold events, `ledger` (`drizzle.ledger.v1`) for `transaction.posted` and `account.overdrawn`. The key is the customer account ID. A `transaction.posted` with no customer account (a treasury posting such as a sweep) is keyed by its first entry's account; with several customer accounts (only an `adjustment` can) by the first one, so ordering is per first customer only.
- **When an event is written.** Only where the effect is created in this call, never for a replay, a no-op or a refused call. `hold.released` is written for a full, partial or increment-void `ReleaseHold`, for `ExpireHolds`, and for the held part a `CaptureHold` releases, always with the amount released; a tombstone and a release of zero write nothing. `transaction.posted` is written for every newly created transaction, including a capture's clearing. `account.overdrawn` is written when a posting that debits a customer account leaves `posted - held` below zero once the posting, and for a capture the hold release, are applied; a credit that leaves an account negative does not repeat it.
- **Where it is written.** Calls collect their events in a slice that `inTx` inserts with `outbox.Insert` on the transaction, after the change succeeds and before the commit. The collecting happens at the line that creates the effect, so a branch that creates nothing cannot emit. `account.overdrawn` reads the customer's balance after the posting (inside the transaction, under the row locks it already holds) instead of changing `ApplyPostedDelta`; `CaptureHold` reuses the `overdrawn` flag it already computes as the gate, and a `PostTransaction` of `clearing` or `ach_return` reads the balance, since no other type can overdraw.
- **Test stack.** The Postgres, Kafka and Connect stack of the M0 test moved into `platform/outbox/outboxtest`, a non-test package, so the ledger's Kafka test shares it (`platform` may import `platform`; it already depends on testcontainers).

## Considered Options

- **A bare message as the payload, no Envelope:** one less layer, but the event ID and type would then live only in the row and the headers, and the Envelope the proto package already defines would go unused. Rejected.
- **A database trigger that writes the events, or Debezium on `transactions` and `holds` directly:** nothing could be forgotten, but the payloads would be built in SQL, `hold.released` needs the caller's intent (reversed, expired or captured) which a trigger cannot see, and ADR 0014 chose the outbox. Rejected.
- **One event per call, listing every effect:** simpler to key, but a capture would then carry a posting, a release and a possible overdraft under one type, which the consumers (`policy` wants releases only) would have to take apart. Rejected.
- **`RETURNING` the balances from `ApplyPostedDelta` for the overdrawn check:** no second query, but a capture's release happens after its posting, so the returned held amount is stale for the most common case (a final capture of a hold that is overdrawn before it is released). Rejected for the read after the change, which costs one query only on `clearing`, `ach_return` and an overdrawn capture.
- **An injected clock for `occurred_at`:** deterministic in tests, but a new constructor argument for a value the database already stamps on the rows. Rejected; revisit if events ever need a time the database did not produce.

## Consequences

- Delivery is at least once (ADR 0014), so a consumer dedupes on the `id` header. Records on different topics have no common order; records for one account on one topic keep the order of their commits.
- `policy` must lower its daily-limit counter by `released_minor` only for `REVERSED` and `EXPIRED`: a `CAPTURED` release is the clearing replacing the hold, not money the cardholder got back.
- A `transaction.posted` for a system-only posting is keyed by an account that no consumer filters on; a consumer that wants only customer activity reads `entries`.
- An event type or field is added, never renamed; a breaking change means a new topic (`.v2`).
- With `snapshot.mode` `no_data`, events written before the connector exists are never published.
- The overdrawn read adds a query to every `clearing` and `ach_return` post.

---
status: accepted
---

# The policy read model, the inbox, and how hold.released frees reservations

Decided for M2 task 2.5, by the task's implementer on Denton's delegation. It builds the inbox and `policy`'s consumers, and settles the open question in ADR 0029: `hold.released` carries a lifecycle ID and an amount, while a reservation is one row per lifecycle ID and DE11.

**The inbox.** `platform/inbox` is a value that holds the consumer's name. `Handle(ctx, tx, eventID, fn)` inserts `(consumer, event_id)` into the service's own `inbox` table in the caller's transaction and runs `fn` only if the insert added a row. A redelivery that races the first delivery waits on the primary key, then finds the row (after a commit) or runs the event itself (after a rollback). Each consuming database creates the table in its own migration.

**The consumer loop.** `platform/kafka.Run` hands each record to a handler under a span started from its `traceparent` header, retries a failing handler (five attempts, a pause growing from 100 ms to 2 s), then writes the record to `<topic>.dlq` with the error in a `dlq-error` header, logs an error and raises the `drizzle_consumer_dead_letters_total` counter, and moves on. The Kafka offsets are committed only after every record of a poll has been handled or dead-lettered, and never when the loop stops in the middle of a batch. If the dead-letter write itself fails the loop stops without committing. The client now allows topic auto-creation, because franz-go refuses it by default and the dead-letter topic does not exist until its first record.

**The read model.** `policy` reads `drizzle.card.v1`, `drizzle.agent.v1` and `drizzle.hold.v1`. It does not read `drizzle.account.v1`: card and agent events carry the account and the ledger account, so a spender never waits for another topic. A spender row is keyed by (kind, card or agent ID). `card.created` inserts and ignores a repeat, so a late copy cannot undo a newer `card.updated`; `card.updated` upserts, which also repairs a lost `card.created`; a card has no version, and one card's events share a Kafka partition, so they arrive in order. `agent.created` and `agent.updated` upsert only when their `version` is above the stored one. Limits come in the event; `policy` applies no defaults (ADR 0042). A closed agent's event has no card, so the stored card hash and expiry are kept: `ResolveCard` must still find the card of a late clearing.

**Reservations.** A reservation keeps `amount_minor` (what was reserved, never changed) and `open_minor` (what is still reserved), plus the status `reserved`, `committed` or `released`; a row is `reserved` exactly while `open_minor` is above zero. A release lowers `open_minor` and the day's `limit_usage` together. A commit lowers `open_minor` only: the money stays counted. Every change is a conditional update on `status = 'reserved'` under a row lock, so whichever route ends a reservation first wins and the other finds nothing open.

**How `hold.released` maps onto rows.** `HoldReleased` gains an additive `increment_key` (field 6), which the ledger sets when a release voids one increment and leaves empty otherwise. card-auth places an increment under the key `inc:<lifecycle_id>:<DE11>`, and DE11 is the reservation's `stan`, so the key names the row. The mapping is:

- A keyed void releases that increment's reservation, whatever is open on it, and no other. The direct `Release(lifecycle, stan)` is the same transition, so the two routes together release it once, in either order.
- An unkeyed release is applied to the lifecycle's open reservations oldest first, for `released_minor` in all, partly covering a row when it must. Oldest first because a reservation whose hold is still being placed is the newest, and a release only ever covers money the ledger held.
- An unkeyed release that leaves nothing held (`remaining_held_minor` 0) closes every open reservation of the lifecycle, including one whose hold was never placed: the hold has ended, so that increment can never land.
- `REVERSED` and `EXPIRED` release. `CAPTURED` commits. A key of any other shape falls back to the unkeyed rule.

Both the keyed and the unkeyed paths ignore a lifecycle with nothing open, so an event for an unknown lifecycle, a repeat, or a release the direct route already made changes nothing.

## Considered Options

- **Match the event to a row by amount or by age only:** needs no ledger change, but a base with two increments cannot tell which one was voided, so the direct release and the event can each release a different row and the counter drops twice. Rejected.
- **Reconcile the counter to `remaining_held_minor` on every event:** exact for the held part, but it also drops a reservation whose hold is still being placed, and the counter ends too low when that increment lands. Rejected.
- **card-auth calls `policy.Release` only when no hold was released:** one route, but it moves the rule into card-auth and a lost call leaks the reservation. Rejected.
- **Defaults in `policy` for the limits:** the event carries them since ADR 0042. Rejected.
- **A version on cards:** one more column in every card event for an ordering the partition already gives. Rejected.
- **Consume `drizzle.account.v1`:** nothing in it that `policy` needs. Rejected.
- **Leave dead-lettering to a later task:** one undecodable `card.*` record would stall its partition and every card behind it would go stale, breaking the one-second freshness the service promises. Rejected.

## Consequences

The ledger event gains a field, which is additive (`buf breaking` is clean). The key format `inc:<lifecycle_id>:<DE11>` becomes a contract between card-auth, the ledger events and `policy`; task 2.8 must use it, and a test in `policy` names it. A partial release (DE95) that the ledger applies to the base reservation's hold while `policy` takes it from the oldest open row can leave the counter a partial amount away from the exact figure after an event is lost; this is limit precision, not a funds risk, because the ledger checks funds, and it ends when the UTC day rolls over, like the orphaned reservation in ADR 0029. A dead-lettered `hold.released` leaves its reservation open until then and raises the alert. A capture commits the authorized amount: if a clearing is smaller than the authorization the day's counter keeps the difference, which clearing in M3 can refine. The daily job that prunes `inbox` rows older than the topics' seven days is not built: no job prunes the outbox tables yet either, so both go to the task that adds it (`inbox` rows are small and the table has a comment). Redelivery after a crash between the database commit and the offset commit is the case the inbox exists for, and `TestPolicy_HoldReleased_RedeliveredPartialReleaseLowersTheCounterOnce` covers it.

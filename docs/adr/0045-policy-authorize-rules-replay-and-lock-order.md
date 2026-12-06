---
status: accepted
---

# policy.Authorize: rule order, replay, the daily-limit statement and the lock order

Decided for M2 task 2.6, by the task's implementer on Denton's delegation. It builds `PolicyService` (`Authorize`, `Release`, `GetDecision`, `ResolveCard`) beside the consumer from ADR 0044 and settles how a repeat, a concurrent copy and a release meet without a deadlock.

**Rule order.** The first failure wins, in this order: card known (14, `CARD_NOT_FOUND`), spender active (62, `CARD_INACTIVE`; only `active` passes, so frozen, closing, closed and pending all decline), card not expired (54, `CARD_EXPIRED`), spender not expired (54, `SPENDER_EXPIRED`), currency USD (12), category allowed (57, `MCC_BLOCKED`), merchant allowed (57, `MERCHANT_NOT_ALLOWED`, only when the spender has a list), per-transaction limit (61), daily limit (61, `LIMIT_EXCEEDED`). This is the order of the service specification. The M2 plan listed expired (54) before card status (62) and a `spender_id` and `is_increment`; the plan text is corrected in this change. The tap sequences of the decline-matrix scenarios are not the rule order: each tap there fails one rule.

**Fields.** `Authorize` takes `pan_hmac`, `amount` (`Money`), `mcc`, `expiry` (YYMM), `lifecycle_id`, `stan`, `merchant_id` and `merchant_name`, and answers `approved`, `reason`, `account_id`, `ledger_account_id` and `decision_id`. `stan` is added to the specification's field list because the reservation key is (lifecycle ID, DE11). There is no `is_increment`: an incremental is another stan under the same lifecycle ID with its own amount, and the same rules apply to that amount. There is no `spender_id`: the reply names the accounts. `merchant_name` is accepted and unused in v1. A decline for a known card still names its accounts; the reply of an unknown card has none. `Release` takes `(lifecycle_id, stan)`, not only a lifecycle ID, because a lifecycle has one reservation per stan (ADR 0029, ADR 0044); it answers the amount it gave back, which is informational (0 for a repeat or an unknown reservation). `GetDecision` is by the `decision_id` that `Authorize` returned. `ResolveCard` answers for any spender status, so a closed agent's late clearing still resolves.

**Meaning of the checks.** A card is valid through the end of its expiry month in UTC: the request's `expiry` must equal the spender's `expiry`, and the time must be before the first instant of the next month. A spender with no expiry declines 54. An agent spender is expired when `!now.Before(expires_at)`, so it declines at the instant. The merchant id is compared trimmed and case-sensitive with the stored entries; an empty id against a non-empty list declines. Time comes from `platform/clock`, and `usage_date` is the UTC date of `clock.Now()`.

**Validation.** A request that is malformed gets `InvalidArgument` and writes nothing: `pan_hmac` not 32 bytes, `amount_minor` outside 1 to 999999999999, `stan` not six digits, `mcc` not four digits, `expiry` not four digits with a month of 01 to 12, `lifecycle_id` empty or over 64 bytes. A currency other than `USD`, including an empty one, is a decline 12, not an error. Other refusals: `NotFound` for an unknown decision and for a `ResolveCard` miss (with `PolicyError{reason: CARD_NOT_FOUND}`), `Aborted` for SQLSTATE 40P01 and 40001 (the caller may retry the same request), `Internal` for anything else, counter drift included. Callers branch on the status code and, where the status carries a `PolicyError` detail (`InvalidArgument` and the `ResolveCard` miss), on its `reason`, never on message text; `Aborted`, `Internal` and an unknown decision carry none.

**Replay.** `Authorize` runs in one READ COMMITTED transaction and every query uses that transaction. The first statement is `pg_advisory_xact_lock(hashtextextended(lifecycle_id || ':' || stan, 0))`: this is the idempotency claim. A concurrent duplicate waits there, and after the first commit it reads the stored decision (after a rollback it runs the request itself). A stored decision is returned as it is, with the same `approved`, `reason` and `decision_id`, and nothing is reserved or evaluated again, even if the card has been frozen or the reservation released since. A repeat with another amount or card also gets the stored decision: v1 does not compare payloads. A hash collision of the advisory key only makes two unrelated messages wait for each other briefly.

**The daily-limit statement.** Rule 9 is the only rule that writes, and it is one statement:

```sql
insert into limit_usage (spender_id, usage_date, used_minor)
select $spender, $day, $amount where $amount <= $daily_limit
on conflict (spender_id, usage_date) do update set used_minor = limit_usage.used_minor + $amount
 where limit_usage.used_minor + $amount <= $daily_limit
returning used_minor
```

No row back means the day's limit would be exceeded and nothing changed, whether this was the first tap of the day (the `select` inserted nothing) or the row existed (the `where` skipped the update). Row back: the reservation row is inserted, then the decision. The row lock the update takes is held to the end of the transaction, so two taps cannot both pass.

**Lock order.** `Release` takes the same advisory lock as `Authorize` first, so a `Release` that arrives while that `Authorize` is open waits for the commit and then releases it. Then it and the `hold.released` route (which takes no advisory lock) lock a reservation row first and then `limit_usage`. So `Authorize` takes `limit_usage` first and must never lock an existing reservation row after it: it only inserts a new one, and the advisory lock guarantees that insert can never wait on another transaction (nothing else inserts the same key). No wait cycle forms: the advisory lock is taken first while nothing else is held, and only one transaction at a time holds a given key. It also never locks the spender row: the spender is a plain read, because the read model is eventually consistent by design. A test mixes `Authorize`, `Release` and events on one spender and checks the counter equals the open reservations afterwards.

**The stuck-reservation gauge.** `drizzle_policy_stuck_reservations` is an `Int64ObservableGauge`. Its callback counts reservations with `status = 'reserved'` created before `clock.Now() - DRIZZLE_POLICY_STUCK_AFTER` under a two-second timeout, and logs and reports nothing when the count fails. A reservation stays `reserved` for the whole life of its hold, which ends with a `hold.released` after up to 7 days (30 for lodging and car rental), so the default is 744 hours (31 days): past the longest hold life, a row still open is an orphan. A shorter value would count every outstanding authorization. A partial index on `created_at where status = 'reserved'` (migration 00002) backs it. The service listens on `DRIZZLE_POLICY_ADDR` (default `127.0.0.1:9111`), and the binary runs the gRPC server and the consumer together: the first to stop stops the other.

**Known gap, not built.** A `Release` that arrives before the `Authorize` transaction has taken the lock finds nothing to release, and the late `Authorize` then reserves. This is the same bounded leak as a crash between reserve and hold (ADR 0029): its effect on the limit ends when the UTC day rolls over, but the row stays open and the gauge counts it until it is released, since nothing sweeps it. A reservation tombstone would need a schema change and belongs to a later hardening task.

## Considered Options

- **Claim by inserting the decision first:** `decisions` is insert-only for `policy_app` and its columns are not null, so a placeholder row could not be completed by an update. Rejected.
- **A serializable retry loop:** slower, and it needs retries inside the 20 ms budget of the tap path. Rejected.
- **Locking the spender row `for update`:** serializes every tap of one card for no gain, because the conditional upsert on `limit_usage` already does it. Rejected.
- **The plan's rule order (expired before status):** contradicts the service specification and the component README. Rejected.
- **`Release` by lifecycle ID alone:** a lifecycle can have several open reservations, so one call would have to guess which to end. Rejected (ADR 0029, ADR 0044).
- **A reservation tombstone now:** closes the overtaking gap but needs a schema change for a leak that is bounded to one card for one day and already visible on the gauge. Deferred.

## Consequences

Callers pass the stan with every `Authorize` and `Release`, and card-auth (task 2.8) uses the same stan it uses in the increment key. A duplicate `Authorize` is cheap and safe to send at any time, which the void loop and card-auth's retries rely on. Both `Authorize` and `Release` can answer `Aborted`; card-auth retries them with the same request. The specification was updated in this change: its `Authorize` comment gains `stan`, its `Release` line becomes `(lifecycle_id, stan)`, `GetDecision` is by `decision_id`, and the check semantics, `ResolveCard` miss and `Aborted` mapping are written down. Until the tombstone is built, a late `Authorize` after its `Release` leaves one reservation counting against the card's limit until midnight UTC.

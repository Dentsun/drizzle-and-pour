---
status: accepted
---

# Authorization: limit reservation, atomic funds hold and decline handling

Decided by Denton, 2026-12-04. The authorization path checks two things in two places, each atomically where its data lives, and the cases around them are fixed as follows.

**Order of checks.** `card-auth` calls `policy.Authorize` first. `policy` applies its rules (card, category, merchant, per-transaction limit) and reserves the daily limit with one conditional update. Then `card-auth` calls `ledger.PlaceHold`, which checks funds and places the hold in a single statement, so two simultaneous taps cannot both pass (INV-4). If the ledger refuses for funds (code 51), `card-auth` releases the limit reservation.

**Reservation lifecycle.** A reservation is one row per authorization message, keyed by lifecycle ID and DE11. It moves `reserved` to `released` or `committed` once, with `where status = 'reserved'` on every transition. Both release routes use that same transition: the direct `policy.Release` call from the void loop, and the `hold.released` event (reasons `REVERSED` and `EXPIRED` release; `CAPTURED` commits). Releasing twice is a no-op. `policy.Release` is keyed by lifecycle ID and DE11, so it can release a single incremental. Amended by ADR 0044: `hold.released` gains `increment_key`, and how a release maps onto reservation rows is settled there.

**Orphaned reservations.** A crash after `policy` reserved and before the ledger placed the hold strands the reservation. This is accepted as a known, bounded leak: it lowers one card's headroom until the UTC day rolls over. `policy` exports a gauge of reservations still `reserved` past a threshold. The chaos suite in M7 revisits a sweeper.

**Default limits.** On consuming `card.created`, `policy` sets $500 per transaction and $2,000 per day. These are test funds, and the defaults let the concurrency scenario (many taps for the last dollars) fail on funds, not on limits.

**A retry after a timeout.** After `card-auth` replies `91` at its deadline and starts voiding, a retry of the same `0100` (same dedupe key) replays the stored `91`. A late `PlaceHold` answered with `LIFECYCLE_REVERSED`, or a replay that returns a `reversed` hold, maps to code `05`.

**Partial reversals.** DE95 carries the new total, but the ledger releases an amount. `card-auth` records each message's amount and the running total per lifecycle, and releases `held − new total`. The ledger API does not change.

## Considered Options

- **`policy` reads the balance, then asks the ledger to hold:** simpler, but two concurrent taps can both pass the check and overspend, breaking INV-4. Rejected.
- **Release by event only:** one path, but a decline waits on Kafka lag and a crash before the event leaks the amount. **Release by direct call only:** immediate, but capture and expiry releases originate in the ledger and need a second route anyway. Rejected for the state machine, which makes both safe.
- **A sweeper for orphaned reservations:** correct, but a new job and a new race for a leak bounded to one card for one day. Deferred, not rejected.
- **Tight default limits:** more realistic, but the funds-race scenario then needs per-test overrides. Rejected for test funds.
- **Re-run a retried `0100` after a `91`:** the retry might succeed, but it races the void loop and the ledger's tombstone refuses it anyway. Rejected.
- **A "set total" option on `ReleaseHold`:** `card-auth` stays simple, but a merged RPC changes and gains a new race. Rejected.

## Consequences

`policy` and `card-auth` each ship duplicate-request and concurrent-request tests for every mutating RPC, plus a test for a decline in the middle (limit reserved, funds refused, reservation released) and for both release routes firing together. `auth_messages` gains an amount column.

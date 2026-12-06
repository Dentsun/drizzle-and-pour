---
status: accepted
---

# pour expires holds and computes the day's net

## Context

ADR 0065 leaves a day's records posted. Two steps of `DailyClose` remain before M5 takes over: expire the holds that ended, and work out the day's net. ADR 0063 already fixed the hold-expiry arithmetic: card-auth sets a hold's expiry to `clock.EndOfDate(date) + life`, and `pour` must use the same function for its `as_of`. The sprint plan words the result as "survives six closes, expires at the seventh", which is one close short of that arithmetic (below); the arithmetic is what the code and the tests follow.

ADR 0065 also says the net step has to keep a day with an unknown card blocked, and derive that from the records, because a new run resets the batch row to `running` and posting skips records it already settled.

## Considered Options

**When holds expire in the close**
- **After posting, before the net:** chosen. A hold that ends on the closing date can still be captured by that same day's file, and a capture that finds it already expired would be `late` for no reason.
- **Before posting:** rejected, for the reason above.

**The `as_of` and the day count**
- **`clock.EndOfDate(business date)`, the last microsecond of the UTC date:** chosen, as ADR 0063 requires. A hold placed on date D has `expires_at = EndOfDate(D) + 7 days = EndOfDate(D+7)`, and the ledger expires holds with `expires_at <= as_of`. It survives the closes of D to D+6 (seven closes) and expires at the close of D+7, the eighth. The plan's "six closes, then the seventh" is off by one; the tests and scenarios follow the ledger's rule.
- **Start of the next date:** rejected. It is a different instant from card-auth's, and the ledger's key `expire:<as_of date>:<hold id>` would name the next date.

**What `ExpireHolds` returns**
- **Nothing:** chosen. The ledger's reply lists only the holds this call expired, and a retry after a partial failure lists fewer, so it cannot say what the close expired. The ledger publishes its own hold events.
- **The list or its count in the workflow history:** rejected. It is incomplete on a retry, and history should hold IDs only.

**Where the net comes from**
- **A sum over the accepted file's records that reached the ledger (`posted`):** chosen. `purchases` and `interchange` count posted purchases, `refunds` counts posted refunds, and `net = purchases - refunds - interchange`, in `int64`. `ValidateFile` already proved the file's trailer equals the same sums over all its records, so a day with every record posted has the trailer's net.
- **The trailer's totals:** rejected. `pour` does not keep the trailer, and the net should be what was posted, not what the file claimed.
- **The settlement advice:** rejected here. Comparing against it is step 6 of the close, in M5.

**A blocked day**
- **No net, no event, the batch stays `blocked`, the file stays `validated`:** chosen. A day with an `unknown_card` record did not post everything, so a net would understate it. `ComputeNet` counts `unknown_card` records itself and blocks the batch again, so a reset batch cannot slip through as computed.
- **Compute a partial net and mark the batch blocked:** rejected. A number that looks like the day's net but is not would be the first thing M5 reads.

**What `ComputeNet` is given**
- **The `FileRef`, like `PostRecords`:** chosen. It carries the file ID the sums are over and the date. It stays IDs and a hash.
- **The date alone:** rejected. The file would have to be found through the batch row, and a reset row has no file.

## Decision

1. `DailyClose` runs `FetchFile`, `ValidateFile`, `PostRecords`, then `ExpireHolds(date)`, then `ComputeNet(FileRef)`, all with the same retry options (1 minute start-to-close, unlimited retries).
2. `ExpireHolds` calls the ledger's `ExpireHolds` with `as_of = clock.EndOfDate(date)` and returns an error or nothing. A retry is safe because the ledger keys each expiry by `as_of` date and hold ID.
3. `ComputeNet`, in one transaction:
   - sums the file's records; a record still `pending` is an error, so the step retries and never reports a partial net;
   - any `unknown_card` record blocks the batch (an upsert with this run's ID) and stops there: no totals, no event;
   - otherwise one upsert moves the batch to `computed` with the file, the record count, the three totals and the net, only while it is not `computed` already. It also writes the file and the count, which makes a batch reset by a new run whole, since the file was accepted by the earlier run;
   - only when that upsert changed a row, the file moves from `validated` to `processed`, and only when that update changed a row too is `clearing.file.processed` inserted. No run resets the file's status, so the event goes out once even if a new run refills a reset batch. A retry or an overlapping attempt changes nothing and publishes nothing.
4. Migration `00003_net.sql` grants `pour_app` update on the four money columns of `settlement_batches`.
5. `FakeLedger` gains `AddHold` and an `ExpireHolds` that applies the ledger's rule, and a capture of an expired hold is `LATE` with the hold `expired`. The tests state the expiry as card-auth sets it, so a change to either side of the shared instant fails them.

## Consequences

- A computed batch is where M5 picks up: `GetBatch` shows `computed` and the net.
- A late clearing after expiry posts, links to its ledger transaction and raises `late_clearing`, and counts in its own day's net.
- A blocked day stays blocked until `ResumeDay` in M5; its holds still expire, because expiry does not depend on the records.
- A ledger that cannot expire a hold (the ledger reports the failure after expiring the others) delays the net, and loses nothing.
- Scenarios that advance the business date seven days see a hold expire at the eighth close of its life; ADR 0063 and this one are the references for the count.

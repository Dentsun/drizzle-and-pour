---
status: accepted
---

# network-sim clearing: records, the daily file, the close request and hold expiry from the business date

## Context

ADR 0059 made `network-sim` the owner of the business date and fixed the interchange rate and its switch. The first clearing task has to turn that into behaviour, and several details were left open: what exactly a captured record is, how the daily file is cut and corrupted for the fault cases, how a repeated close avoids closing the next day, which captures are allowed to pass the authorized amount, and how many closes a hold survives once its expiry follows the business date. 0059 also says DE15 rides on "the 0100 and 0200 messages"; the profile has no 0200 (a purchase and its increments are all 0100), so DE15 is only on the 0100.

## Considered Options

- **Number records when they are queued, or when the day is cut.** Numbering at the cut needs a second write per record and a window where two records share no number. Numbering when queued needs one counter. Chosen: a counter on the single business-date row; every queued record and the cut update that row, so they run one at a time.
- **Cut the file once and serve it, or build it per request.** A file built per request could differ between two fetches if a record arrived in between. Chosen: cut once, store the bytes, serve those.
- **Where a fault corrupts the file: when it is cut, or when it is served.** A file corrupted at the cut can never be corrected for that date. Chosen: corrupt the copy that is served, so a corrected file for the same date can run once the switch is off.
- **A close without a date, or with an optional expected date.** Without a date, a retry under a new key after a lost reply closes the next day. Chosen: an optional `business_date` in the body.
- **Refund records carry interchange or not.** The trailer has one interchange total and the net is purchases minus refunds minus interchange. Interchange on refunds would need a sign convention in every consumer. Chosen: refunds carry none.
- **The hold's expiry count.** The hold's expiry is the end of the DE15 date plus its life (7 days, 30 for lodging and car rental), and `pour` expires holds whose expiry is at or before the end of the closing date. A hold placed on date D therefore expires at the close of D+7. Counting the day it was placed as day one would give D+6; that was rejected to keep one formula (`end of date + life`) and one end-of-date instant shared by both services.

## Decision

- **Business date.** One row, seeded from the service's clock on first use, never by a migration. `network-sim` stores the date a 0100 was sent on and builds DE15 from the row, so a retransmission is the same message. DE15 carries MMDD; `card-auth` takes the year that puts the date nearest the real clock (skipping dates that do not exist, such as 29 February of a common year). A DE15 that is not a date is a format error (30); absent DE15 means the real clock, as before. The year rule is right while the simulated date stays within half a year of the real one.
- **Expiry.** `card-auth` sets a base authorization's hold expiry to `clock.EndOfDate(date) + life`, where `EndOfDate` is the last microsecond of the UTC date. `pour` must use the same function for its `as_of`. So a hold placed on D survives the closes of D to D+6 and expires at the eighth, the close of D+7.
- **Records.** A capture, refund or force-post inserts one `clearing_records` row in one transaction. Its `source` (the request's scope and key) is unique: a retry that re-runs the work, as a stale-claim takeover does, returns the row it made instead of queueing a second one. Interchange is not stored on the row; it is computed when the day is cut.
- **Capture and refund rules.** Both are refused with 409 `invalid_state` when the authorization was not approved (declined, timed out, still in flight) or was fully reversed. A capture after a final capture is 409; a refund with nothing captured is 409. The acquirer routes also enforce the contract's limits with 422 `amount_exceeds_limit` (captures within the authorized amount, lowered by a partial reversal; refunds within what was captured) and treat another merchant's lifecycle as not found. The control route `POST /v1/captures` does not cap captures at the authorized amount, so a scripted merchant can clear a tip (authorize 450, clear 540); refunds are capped on both. An acquirer reversal of a lifecycle that has a capture is 409 `invalid_state` (ADR 0050 and the acquirer contract): refund it instead. A force-post takes a lifecycle ID from the same sequence authorizations use.
- **The cut.** `POST /v1/days/close` locks the date row, writes the file and its totals and advances the date in one transaction. The file's source is the close request's scope and key, so a re-run of a close that already committed returns that file instead of cutting the next date. Interchange is computed per purchase from the switch as it is at the cut. A day with no records is a file with a header and a trailer.
- **The close body** is a JSON object. With `business_date`: the open date is cut; an earlier, already cut date returns its stored file's totals and changes nothing; a later date is 409 `date_not_open`.
- **The file** is JSON Lines: a header, one line per record, a trailer. The trailer's `sha256` is the lowercase hex SHA-256 of the bytes of every line before it, each including its newline. `net_minor` is purchases minus refunds minus interchange.
- **Faults** (`bad_control_total`, `bad_checksum`, in `PUT /v1/faults` with `lose_replies`, replaced as a set) change the trailer as the file is served: a bad control total adds one to `purchases_minor` and `net_minor` and leaves the hash alone, which covers only the earlier lines; a bad checksum changes the hash. The stored bytes never change.
- **Settlement advice** is derived from the stored file's net, with the chain ID and wallet from `DRIZZLE_NETWORK_SIM_CHAIN_ID` (default 84532) and `DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS` (default Anvil's account 4, a development wallet; the chain work sets the real one) and the asset USDC.
- **Interchange switch.** `GET` and `PUT /v1/interchange` (`{"mode":"off"|"flat"}`), process state like the faults. `DRIZZLE_NETWORK_SIM_INTERCHANGE` sets only the starting value. The formula is `(amount * 15 + 500) / 1000 + 5` in integers, capped at the amount.

## Consequences

- A test that fast-forwards the calendar closes one date at a time, and any hold placed before it counts from the date the 0100 carried. Tests that expect a hold to expire after "seven closes" must close eight times, or place the hold one day earlier.
- Queued records serialise on one row. That is fine for a simulator that queues a handful of records a day and would be the first thing to change if a load run queued thousands.
- Captures are never checked against the issuer: the simulator only knows its own authorizations, so over-capture, late clearing and force-posts all reach `pour`, which decides what they mean.
- `pour` needs the exact hash rule above to verify a file, and the exact end-of-date instant above to expire holds; both are written down here for that reason.

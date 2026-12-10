---
status: accepted
---

# The days page lists future-dated closes

Picked by the lead on Denton's "you can pick for me", 2026-12-10, after a README test round found the gap.

## Context

network-sim owns the business calendar: its open date starts at the real UTC date and moves one day per close ([ADR 0063](0063-network-sim-clearing-files-captures-and-the-business-date.md)). The hosted demo closes once a day ([ADR 0126](0126-close-the-day-now-and-the-hosted-daily-close.md)), so its dates track the calendar. On a local stack an operator can press Close the day now several times in one day, and every close after the first is dated tomorrow, then the day after. The ops days page asked pour for the 30 dates up to today, so those closes never appeared and the page looked as if the button had done nothing.

## Considered Options

1. **Ask pour for the widest range it allows and keep the newest 30 rows (chosen).** The range starts 29 days back and runs 366 days on, the limit of `ListBatches`. One dashboard change, no contract change.
2. **Give `ListBatches` a "newest N" form.** Rejected for now: a proto, service and query change for the same rows. Worth doing if a stack ever closes more than a year ahead.
3. **Refuse a second close dated after today.** Rejected: repeated closes are how a local demo and the end-to-end tests walk through several days.

## Decision

Option 1. The page lists the newest 30 business dates from 29 days back on, future-dated ones included, newest first. Its band says so.

## Consequences

- A local close is on the page as soon as pour has its batch, whatever date it got.
- A stack with 30 closes dated after today shows none of the past days. That takes 30 extra clicks and is a local-only state.
- `TestOps_Days_ListTheNewestDatesIncludingFutureDatedCloses` covers it, and the test's fake pour now refuses a range wider than pour does.

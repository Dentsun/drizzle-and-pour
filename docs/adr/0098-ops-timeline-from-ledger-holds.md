---
status: accepted
---

# Ops timeline from ledger holds

## Context

Amends ADR 0095, found while building the ops view in sprint 4 and raised in `docs/decisions-pending.md` for Denton.

ADR 0095 says the timeline reads the dashboard's own table. That table does not exist: the dashboard has no Kafka consumer and keeps no payment timeline. ADR 0095 also says every action has an in-page confirm step, and that a click's key comes from the batch's `updated_at`. Two things in the build differ:

- Resolve on the exceptions page posts directly, without a confirm step.
- Pour writes a re-blocked batch only when its status or reason changes. So a resumed day that blocks again for the same reason keeps its `updated_at`, and the next Resume carries the same key. If the dashboard remembered a successful click forever, that Resume would never reach pour.

## Considered Options

Timeline source:

- **Add a Kafka consumer and a timeline table to the dashboard now:** rejected for this task. It adds a consumer, a migration and a new failure mode to a page that reads only.
- **Read ledger `ListHolds`, newest first (chosen).** Each card payment shows as its hold: authorized, then captured, reversed or expired.

Exception resolve:

- **Add the same confirm step as the day actions:** not taken. Resolve already needs a note saying what was done, so a stray click cannot resolve anything.
- **Keep the direct post, with the required note standing in for the confirm step (chosen).**

How long a successful click is remembered:

- **Forever, until a restart or until 1,024 newer keys push it out:** rejected. The unchanged-`updated_at` case above would block Resume from the UI while the page claims it was sent.
- **Only while the call runs:** this would work, because pour's `ResumeDay` is safe to repeat. But a double click that arrives just after the first one ends would reach pour twice.
- **For 30 seconds after success (chosen).** That absorbs a double click and lets a deliberate later click through.

## Decision

- `/ops/timeline` lists the newest 50 holds from the ledger, with their stage. Clearing and settlement stages show per day on `/ops/days`, not per payment.
- Resolve on `/ops/exceptions` posts directly. It requires a note of at most 500 characters, and the server checks the same limit as the form.
- The dashboard remembers a successful operator click for 30 seconds. A failed click is forgotten at once.

## Consequences

- The timeline does not show the clearing or settlement stage of a single payment. A timeline fed by events stays a follow-up, and it needs its own ADR when it is built.
- A second Resume on an unchanged day reaches pour once 30 seconds have passed. Pour and its daily-close workflow handle a repeated Resume as one re-check.

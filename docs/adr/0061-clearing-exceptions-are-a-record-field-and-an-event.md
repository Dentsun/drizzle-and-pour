---
status: accepted
---

# Clearing exceptions are a record's `match_kind` plus an event

Decided by Denton, 2026-12-05 (sprint 2 planning).

## Context

Clearing meets records that do not fit: a force-post with no authorization, a capture after the hold expired, an amount above the authorization, a card number nobody knows, a file that fails its totals. Someone must be told. The component that is meant to collect and work these cases, `recon`, arrives in M5, and an exceptions table designed before it exists would be guesswork.

## Options considered

- **An exceptions table in `pour` now:** a schema decided before its consumer exists, likely to be redone in M5. Rejected.
- **Only log the problem:** nothing durable, nothing to reconcile against. Rejected.
- **Mark the record and publish an event:** the record's `match_kind` and status say what happened, the event tells anyone listening, and `recon` builds its own table from the events in M5. Chosen.

## Decision

`pour` records the outcome on the clearing record (`match_kind`: for example matched, late, force post, none) and publishes `clearing.exception` through the outbox, with a type such as `bad_file`, `unknown_card`, `late_clearing`, `over_capture` or `force_post`. There is no exceptions table in M3. An unknown card posts nothing and marks the batch blocked; the other cases post, because the ledger decides and records them. The event carries no card number.

## Consequences

- Until M5 an exception is visible only on the record and on the event stream; there is no list to work through.
- The record's `match_kind` and the event must agree. Both are written in the same transaction as the posting, so they cannot drift.
- INV-9 (the ledger equals the outside world, or an exception explains the gap) is only fully checkable once `recon` consumes these events.

## Revisit when

M5 starts. `recon` may want fields the event does not carry, or a replay of past exceptions, and that is decided there.

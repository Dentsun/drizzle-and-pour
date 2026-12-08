---
status: accepted
---

# Prune retention for outbox and inbox rows

## Context

Decided by Denton, 2026-12-07. Every service's `outbox` and `inbox` tables only grow. The outbox row is read by Debezium once, from the write-ahead log, and is not needed after it has been published. The inbox row is what makes a redelivered event apply once (INV-5), so it must outlive any redelivery.

## Considered Options

1. Outbox rows are kept 7 days, since the Kafka topic retention is 168 hours and a row therefore outlives any publication. Inbox rows are kept 14 days, longer than Kafka's redelivery window, so a redelivered event still finds its row. A batched, daily, in-process delete; each service has delete only on its own two tables.
2. Inbox retention equal to Kafka's. Rejected: a redelivery at the edge of the window would apply twice.
3. No prune. Rejected: the status quo grows without bound.

## Decision

Option 1. Deletes run in small batches so no long lock or large transaction is held. Retention periods are configuration with these defaults. INV-3 concerns ledger entries, not the outbox or inbox, and is untouched.

## Consequences

- A service's database role needs `DELETE` on its own `outbox` and `inbox` only; nothing else gains it.
- An event replayed after more than 14 days would apply again; that is outside the supported window.
- Each service README states its retention.

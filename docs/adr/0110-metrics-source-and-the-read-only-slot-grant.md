---
status: accepted
---

# Metrics source and the read-only replication slot grant

## Context

Decided by Denton, 2026-12-07. The Grafana dashboards and alert rules (sprint 4) read business metrics that no service exports yet, so the panels are empty. One signal needs a privileged read: how far the Debezium replication slot lags, which is what a stuck connector causes. The `outbox` table cannot show it: rows are never marked published (the table has no such column), so the age of the oldest row only says how old the table is.

## Considered Options

1. Per-service OpenTelemetry gauges through `platform/otel`, sampled on an interval, and no new container. The slot lag is read by `recon`, which already runs the minute invariant job, through a login role `drizzle_metrics` granted `pg_monitor` and nothing else.
2. A `postgres_exporter` container. Rejected: a new container, and the slot query needs a privileged role anyway.
3. Grant `pg_monitor` to `ledger_app`. Rejected: it widens an application role that moves money.
4. An outbox-lag gauge. Rejected: with no published marker it cannot tell a stuck connector from a quiet one, and a gauge that cannot fail is worse than none.

## Decision

Option 1, without an outbox-lag gauge. The role is created by a Compose init script; its password comes from the environment and, on the hosted node, from the Secret that the hosted-secrets target writes. Gauges sample on an interval, never per request, and carry no PAN, customer ID or lifecycle ID as a label.

## Consequences

- No new container and no new Go module dependency.
- `recon` gains one read-only connection to the ledger's database for the slot query. It reads `pg_replication_slots` only; the role has no table grants.
- The spec's observability section changes: metric names, the slot-lag reader, and no outbox-lag gauge.

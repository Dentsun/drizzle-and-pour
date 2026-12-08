# Observability stack (`compose.obs.yml`)

OpenTelemetry Collector, Prometheus, Tempo and Grafana. Services push metrics and traces to the Collector; Prometheus
scrapes the Collector's exporter (`otel-services`) and the ledger's own metrics port. Everything binds to 127.0.0.1.

Start it with `make up STACKS="obs"` (or with the services). Grafana is at `http://localhost:3000`. Anonymous visitors are
read-only viewers, which is the local demo; `admin` / `admin` (`DRIZZLE_GRAFANA_ADMIN_PASSWORD`) can edit nothing that is
provisioned, because the dashboards and alert rules come from files in this folder and are read-only in the UI.

## Dashboards

Committed JSON in `grafana/dashboards/`, loaded by `grafana/provisioning/dashboards/dashboards.yml` into the folder
`Drizzle`. Change a dashboard by editing the JSON and waiting 30 seconds. Every panel query is plain PromQL with fixed
windows, no Grafana variables, so the same expression runs in Prometheus.

| Dashboard | What it answers |
| --- | --- |
| Authorization | Approval rate, p50 and p99 latency, declines by response code, time per stage, voids pending |
| Ledger | Ledger and INV-8 invariants, stuck reservations, dead letters, active holds and overdrawn accounts, replication slot lag |
| Pour | Settlement pending, net by business date, open recon exceptions and the age of the oldest, transfers unverified, treasury USDC and ETH |
| Treasury | USDC and ETH in base units next to the alert thresholds, transfers unverified, INV-8 |

## Alert rules

`grafana/provisioning/alerting/rules.yml`: ten Grafana-managed rules in one group, evaluated every minute. Each is a query,
a reduce to the last value, and a threshold. No data counts as healthy, because several series are absent by design (the
ledger runs on the host in end-to-end runs, INV-8 has no point before its first check). There are no contact points: a
firing rule shows in Grafana under Alerting. Hosted notifications are for the hosted sprint.

| Rule | Fires when | For |
| --- | --- | --- |
| Ledger invariant broken | `ledger_invariant_ok` is 0 | 1m |
| Authorization latency high | p99 of `drizzle_auth_duration_seconds` above 0.1 s | 5m |
| Outbox stuck | a Debezium slot has no reader: `drizzle_replication_slot_active` is 0 | 5m |
| Replication slot lag | `drizzle_replication_slot_lag_bytes` above 1 GiB | 10m |
| Settlement late | `drizzle_settlement_pending_seconds` above 1800 | now |
| Low liquidity | treasury USDC below 50,000,000 base units ($50.00, the default buffer); ETH is covered by Low gas alone | 1m |
| Low gas | treasury ETH below 5,000,000,000,000,000 wei (0.005 ETH) | 1m |
| Recon exception open over 1 hour | `drizzle_recon_exception_max_age_seconds` above 3600 | now |
| Invariant INV-8 broken | `drizzle_invariant_ok{invariant="INV-8"}` is 0 | 1m |
| Transfer unverified | `increase(drizzle_transfers_unverified_total[10m])` above 0 | now |

Thresholds on the treasury balances are in base units, the unit the metric is exported in (USDC has 6 decimals, ETH is in
wei). The low liquidity threshold is the default buffer, `DRIZZLE_TREASURY_BUFFER_MINOR` of 5000 cents times 10,000; if you
change the buffer, change the number in the rule.

## Metrics the dashboards and alerts read

Exported names, as Prometheus sees them (OTel metrics keep their name; a counter keeps its `_total`):

| Metric | From |
| --- | --- |
| `drizzle_auth_requests_total{mti,response_code}`, `drizzle_auth_duration_seconds`, `drizzle_auth_stage_duration_seconds{stage}`, `drizzle_auth_void_pending` | card-auth |
| `ledger_invariant_ok`, `ledger_invariant_failures_total`, `ledger_invariant_check_errors_total`, `drizzle_ledger_holds_active`, `drizzle_ledger_overdrawn_accounts` | ledger, scraped on its metrics port |
| `drizzle_policy_stuck_reservations` | policy |
| `drizzle_consumer_dead_letters_total{topic}` | every consumer |
| `drizzle_invariant_ok{invariant="INV-8"}` | recon |
| `drizzle_treasury_balance_base{asset="usdc"\|"eth"}` (USDC base units, ETH wei), `drizzle_transfers_unverified_total` | treasury |
| `drizzle_settlement_net_minor{business_date}` (last 14 dates), `drizzle_settlement_pending_seconds` (0 when every day is settled), `drizzle_clearing_records{match_kind}` (current business date; `matched`, `late`, `force_post`, `none`) | pour |
| `drizzle_recon_exceptions_open{type}`, `drizzle_recon_exception_max_age_seconds` | recon |
| `drizzle_replication_slot_lag_bytes{slot}` (0 with no slot), `drizzle_replication_slot_active{slot}` | recon, from `pg_replication_slots` as the `pg_monitor`-only login `drizzle_metrics` |

There is no outbox-lag series (ADR 0110): outbox rows are never marked published, so the age of the oldest row cannot
tell a stuck connector from a quiet one. A stuck connector shows on its replication slot instead, which goes inactive and
keeps WAL, so both outbox alerts read the slot gauges. Debezium sends no heartbeat here, so a quiet database's slot keeps
the WAL other databases write: under a long load run its lag can pass 1 GiB without a fault. No rule reads holds,
overdrawn accounts or clearing by match kind; clearing reads 0 after midnight until the day's file arrives. `test/obs`
fails when a dashboard or rule reads a name the code does not export.

## Checks

- `go test ./test/obs`: the four dashboards parse, the ten rules have the agreed thresholds, every metric name is exported
  (no Docker; part of `make test`).
- `go test -tags integration -count=1 -run TestSlotLag_ReadsWithMetricsRoleOnly ./services/recon/internal/metrics`: the
  init script's `drizzle_metrics` reads a slot and is refused every table and slot control (testcontainers).
- With the obs stack up, `go test -tags integration -run 'TestGrafana_' ./test/stack`: Grafana lists the four dashboards
  and ten rules, every rule evaluates without an error, and Prometheus's own parser accepts every expression.

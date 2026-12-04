---
status: accepted
---

# Temporal and the observability stack

Temporal runs on the shared Postgres in two extra databases, `temporal` and `temporal_visibility` (created by `deploy/compose/postgres/init/02-temporal-databases.sql`). Visibility uses SQL, not Elasticsearch, so the stack has no search engine to feed. A one-shot `temporal-schema` service applies the versioned schema with `temporal-sql-tool` (safe to re-run), and a one-shot `temporal-namespace` service creates the `default` namespace. The Temporal UI waits on that job; that dependency also keeps `docker compose up --wait` from failing on a job that exited cleanly.

The observability stack is one OpenTelemetry Collector, Prometheus, Tempo and Grafana. Services send OTLP to the Collector (ports 4317 gRPC, 4318 HTTP). Traces go on to Tempo, metrics are exposed on the Collector for Prometheus to scrape, and Prometheus also scrapes Temporal, Tempo and the Collector itself. Grafana provisions both datasources from files. Prometheus keeps 7 days (`--storage.tsdb.retention.time=7d`) and Tempo keeps 168 hours (`block_retention`).

Image tags are pinned, each the newest stable release on 2026-12-04 (GitHub releases API; the tag was then checked on Docker Hub):

| Image | Tag | Note |
| --- | --- | --- |
| `temporalio/server`, `temporalio/admin-tools` | 1.32.2 | `temporalio/temporal` releases |
| `temporalio/ui` | 2.59.0 | `temporalio/ui` releases |
| `otel/opentelemetry-collector-contrib` | 0.166.0 | contrib, for the Prometheus exporter |
| `prom/prometheus` | v3.16.0 | v3.17.0-rc.0 is a pre-release |
| `grafana/tempo` | 2.10.10 | newest 2.x; see below |
| `grafana/grafana` | 13.3.2 | |

Go dependencies for the stack test: `go.temporal.io/sdk` v1.48.0 and the OpenTelemetry SDK with the OTLP HTTP trace exporter v1.46.0. Newer releases need Go 1.26, so these are the newest that build on Go 1.25. The Temporal SDK raises the module's `go` line from 1.25.0 to 1.25.4.

## Considered Options

- **Tempo 3.x (3.1.1 is current):** Tempo 3 needs a Kafka-compatible queue in its architecture. That is a second broker, or a dependency of tracing on the event bus, for a trace store that holds seven days of demo data. Rejected for now; Tempo 2.10.10 is the last 2.x line and runs as one container with local storage. Move to 3.x when its single-binary mode no longer needs a queue, or when the hosted node has room for one.
- **A separate Postgres container for Temporal:** isolates Temporal's load from the ledger's, at the cost of another 512 MB or more. Rejected: the databases are separate already, and the memory table budgets one Postgres.
- **Elasticsearch or OpenSearch for visibility:** advanced search over workflows we do not need. Rejected.
- **The core Collector distribution:** smaller, but has no Prometheus exporter. Rejected.
- **`temporalio/auto-setup`:** its newest tag is 1.29.7, behind the 1.32 server. Rejected for the explicit schema job.

## Consequences

- The Compose files are valid only when joined with `compose.postgres.yml` (the Makefile does that): Temporal's services depend on `postgres`.
- The init script runs only when the Postgres volume is created. An existing volume needs `make down` (which removes it) before Temporal can start.
- Memory limits: Temporal 1 GB and UI 256 MB, Collector 256 MB, Grafana 288 MB, Prometheus 128 MB, Tempo 96 MB (512 MB for the three, as budgeted). Grafana 13 is the heaviest of the three and idles near 250 MB. `deploy/compose/README.md` holds the measured numbers.
- `test/stack` (build tag `integration`) runs a trivial workflow on Temporal, sends a span through the Collector and finds it in Tempo, checks that Prometheus scrapes every target, and checks both Grafana datasources. It needs `make up` and skips when Temporal is unreachable, so a CI job must bring the stack up first. Temporal's OpenTelemetry interceptor is added with the first real workflow.
- Host ports come from `DRIZZLE_*_PORT` variables (see `env.example`); parallel stacks set their own. Ports bind to 127.0.0.1.

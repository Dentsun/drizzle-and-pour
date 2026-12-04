# Compose stacks

One file per part, `compose.<part>.yml`; the Makefile joins every file it finds, so `make up` starts them together and `make down` removes them with their volumes. A part's file may refer to services of another (Temporal needs `postgres`), so run them through `make`, not alone.

| File | Services | Host ports (env var, default) |
| --- | --- | --- |
| `compose.postgres.yml` | `postgres` | `DRIZZLE_PG_PORT` 5432 |
| `compose.temporal.yml` | `temporal`, `temporal-ui`, one-shot `temporal-schema` and `temporal-namespace` | `DRIZZLE_TEMPORAL_PORT` 7233, `DRIZZLE_TEMPORAL_UI_PORT` 8080 |
| `compose.obs.yml` | `otel-collector`, `prometheus`, `tempo`, `grafana` | `DRIZZLE_OTLP_GRPC_PORT` 4317, `DRIZZLE_OTLP_HTTP_PORT` 4318, `DRIZZLE_PROMETHEUS_PORT` 9090, `DRIZZLE_TEMPO_PORT` 3200, `DRIZZLE_GRAFANA_PORT` 3000 |

Ports bind to 127.0.0.1. Grafana is at `http://localhost:3000` (anonymous viewer, or `admin` / `admin`) with Prometheus and Tempo already connected; the Temporal UI is at `http://localhost:8080`. To run two stacks side by side, set a different `COMPOSE_PROJECT_NAME` and the port variables.

Check the Temporal and observability stacks with `make up` then `go test -tags integration -v ./test/stack/`.

## Memory, measured

`docker stats --no-stream` on Docker Desktop (7.7 GiB VM), Postgres plus the Temporal and observability stacks, 2026-12-04. "Idle" is right after `make up`; "after use" is after the stack test, a few Grafana and UI requests and 90 seconds.

| Container | Limit | Idle | After use |
| --- | --- | --- | --- |
| postgres | 1.5 GB | 125 MiB | 129 MiB |
| temporal | 1 GB | 68 MiB | 102 MiB |
| temporal-ui | 256 MB | 6 MiB | 7 MiB |
| otel-collector | 256 MB | 42 MiB | 45 MiB |
| prometheus | 128 MB | 40 MiB | 80 MiB |
| tempo | 96 MB | 23 MiB | 39 MiB |
| grafana | 288 MB | 247 MiB | 262 MiB |
| **Total** | 3.5 GB | 553 MiB | 664 MiB |

What fits: this subset uses about 0.7 GiB of its 3.5 GB of limits, so the limits, not the usage, are what the 12 GB budget has to cover. Grafana 13 is the one container close to its limit (91 percent) and has no headroom to lose; Prometheus and Tempo grow with retention and traffic, so these numbers are a floor for a demo load, not for the 100 TPS run. The full-stack measurement (Kafka, Connect, Anvil, the Go services) waits until those parts have merged.

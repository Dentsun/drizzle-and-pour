# Compose stacks

One file per part, `compose.<part>.yml`; the Makefile joins every file it finds, so `make up` starts them together and `make down` removes them with their volumes. A part's file may refer to services of another (Temporal needs `postgres`), so run them through `make`, not alone. To start only some parts, name them: `make up STACKS="postgres temporal obs"` (and the same for `make down`). Unset, `STACKS` means every file, which is what CI runs.

| File | Services | Host ports (env var, default) |
| --- | --- | --- |
| `compose.postgres.yml` | `postgres` | `DRIZZLE_PG_PORT` 5432 |
| `compose.temporal.yml` | `temporal`, `temporal-ui`, one-shot `temporal-schema` and `temporal-namespace` | `DRIZZLE_TEMPORAL_PORT` 7233, `DRIZZLE_TEMPORAL_UI_PORT` 8080 |
| `compose.obs.yml` | `otel-collector`, `prometheus`, `tempo`, `grafana` | `DRIZZLE_OTLP_GRPC_PORT` 4317, `DRIZZLE_OTLP_HTTP_PORT` 4318, `DRIZZLE_PROMETHEUS_PORT` 9090, `DRIZZLE_TEMPO_PORT` 3200, `DRIZZLE_GRAFANA_PORT` 3000 |
| `compose.kafka.yml` | `kafka` (KRaft), `connect` (Debezium) | `DRIZZLE_KAFKA_PORT` 19092, `DRIZZLE_CONNECT_PORT` 19083 |
| `compose.chain.yml` | `anvil` | `DRIZZLE_ANVIL_PORT` 8545 |

Ports bind to 127.0.0.1. Grafana is at `http://localhost:3000` (anonymous viewer, or `admin` / `admin`) with Prometheus and Tempo already connected; the Temporal UI is at `http://localhost:8080`. Neither the Temporal UI nor Grafana's anonymous viewer needs a login: both are for local use only, which is why every port is bound to 127.0.0.1. To run two stacks side by side, set a different `COMPOSE_PROJECT_NAME` and the port variables.

Check the Temporal and observability stacks with `make up` then `go test -tags integration -v ./test/stack/`.

## Memory, measured

The hosted demo has to fit a 12 GB VM, so the full stack (every file above) was measured with `docker stats --no-stream` on Docker Desktop, 2026-12-04. "Idle" is right after `make up` in a 12 GB VM; "after use" is after five runs of the stack test (which exercises Temporal and observability only); "after 4 h" is a stack that had been up for four hours while the ledger's integration tests ran beside it (7.7 GiB VM).

| Container | Limit | Idle | After use | After 4 h |
| --- | --- | --- | --- | --- |
| postgres | 1.5 GiB | 147 MiB | 148 MiB | 162 MiB |
| kafka | 1.5 GiB | 422 MiB | 459 MiB | 577 MiB |
| connect | 1 GiB | 494 MiB | 495 MiB | 767 MiB |
| temporal | 1 GiB | 79 MiB | 90 MiB | 174 MiB |
| temporal-ui | 256 MiB | 7 MiB | 7 MiB | 21 MiB |
| otel-collector | 256 MiB | 43 MiB | 45 MiB | 106 MiB |
| prometheus | 134 MiB | 45 MiB | 88 MiB | 100 MiB |
| tempo | 108 MiB | 24 MiB | 52 MiB | 71 MiB |
| grafana | 270 MiB | 224 MiB | 222 MiB | 216 MiB |
| anvil | 256 MiB | 32 MiB | 35 MiB | 51 MiB |
| **Total** | 6.25 GiB | 1.5 GiB | 1.6 GiB | 2.2 GiB |

What fits: the infrastructure uses about 2.2 GiB at most of its 6.25 GiB of limits. The eleven Go services, simulators and dashboard add 11 × 128 MiB of limits (1.4 GiB), so the limits total about 7.6 GiB against the 12 GB budget (the first estimate, about 8.5 GB, rounded each part up). The limits, not the usage, are what the budget has to cover. Closest to their own limits: Grafana at 83 percent idle, Connect at 75 percent and Prometheus at 74 percent after four hours; Kafka and Connect are JVMs whose heap grows towards its cap over hours, which is why they are the largest then. Prometheus, Tempo and Grafana share 512 MiB. The first split (Prometheus 128, Tempo 96, Grafana 288) left Prometheus at 101 MiB of 128 and Grafana at its limit.

Grafana started one process for each of its 14 bundled datasources, about 25 MiB each, so it is run with only the Prometheus and Tempo datasources enabled (`GF_PLUGINS_DISABLE_PLUGINS`); that took it from about 270 MiB to about 195–225 MiB. Prometheus, Tempo and Grafana have a `GOMEMLIMIT` at about 70 percent of their limit. Prometheus and Tempo grow with retention and traffic, so these numbers are a floor for a demo load, not for the 100 TPS run; the Go services are measured when they exist, and the load test measures again.

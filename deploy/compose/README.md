# Compose stacks

One file per part, `compose.<part>.yml`; the Makefile joins every file it finds, so `make up` starts them together and `make down` removes them with their volumes. A part's file may refer to services of another (Temporal needs `postgres`), so run them through `make`, not alone. To start only some parts, name them: `make up STACKS="postgres temporal obs"` (and the same for `make down`). Unset, `STACKS` means every file, which is what CI runs.

| File | Services | Host ports (env var, default) |
| --- | --- | --- |
| `compose.postgres.yml` | `postgres` | `DRIZZLE_PG_PORT` 5432 |
| `compose.temporal.yml` | `temporal`, `temporal-ui`, one-shot `temporal-schema` and `temporal-namespace` | `DRIZZLE_TEMPORAL_PORT` 7233, `DRIZZLE_TEMPORAL_UI_PORT` 8080 |
| `compose.obs.yml` | `otel-collector`, `prometheus`, `tempo`, `grafana` | `DRIZZLE_OTLP_GRPC_PORT` 4317, `DRIZZLE_OTLP_HTTP_PORT` 4318, `DRIZZLE_PROMETHEUS_PORT` 9090, `DRIZZLE_TEMPO_PORT` 3200, `DRIZZLE_GRAFANA_PORT` 3000 |

Ports bind to 127.0.0.1. Grafana is at `http://localhost:3000` (anonymous viewer, or `admin` / `admin`) with Prometheus and Tempo already connected; the Temporal UI is at `http://localhost:8080`. Neither the Temporal UI nor Grafana's anonymous viewer needs a login: both are for local use only, which is why every port is bound to 127.0.0.1. To run two stacks side by side, set a different `COMPOSE_PROJECT_NAME` and the port variables.

Check the Temporal and observability stacks with `make up` then `go test -tags integration -v ./test/stack/`.

## Memory, measured

`docker stats --no-stream` on Docker Desktop (7.7 GiB VM), Postgres plus the Temporal and observability stacks, 2026-12-04. "Idle" is right after `make up`; "after use" is after five minutes of the stack test every 8 seconds plus Grafana and Prometheus requests.

| Container | Limit | Idle | After use |
| --- | --- | --- | --- |
| postgres | 1.5 GB | 155 MiB | 161 MiB |
| temporal | 1 GB | 73 MiB | 181 MiB |
| temporal-ui | 256 MB | 8 MiB | 8 MiB |
| otel-collector | 256 MB | 45 MiB | 50 MiB |
| prometheus | 134 MB | 45 MiB | 82 MiB |
| tempo | 108 MB | 24 MiB | 59 MiB |
| grafana | 270 MB | 195 MiB | 186 MiB |
| **Total** | 3.5 GB | 545 MiB | 727 MiB |

What fits: this subset uses about 0.7 GiB of its 3.5 GB of limits, so the limits, not the usage, are what the 12 GB budget has to cover. Prometheus, Tempo and Grafana share 512 MB and none runs above 75 percent of its limit (Grafana peaks at 72 percent right after start). The first split (Prometheus 128, Tempo 96, Grafana 288) left Prometheus at 101 MiB of 128 and Grafana at its limit.

Grafana started one process for each of its 14 bundled datasources, about 25 MiB each, so it is run with only the Prometheus and Tempo datasources enabled (`GF_PLUGINS_DISABLE_PLUGINS`); that took it from about 270 MiB to about 195 MiB. The three Go services have a `GOMEMLIMIT` at about 70 percent of their limit. Prometheus and Tempo grow with retention and traffic, so these numbers are a floor for a demo load, not for the 100 TPS run. The full-stack measurement (Kafka, Connect, Anvil, the Go services) waits until those parts have merged.

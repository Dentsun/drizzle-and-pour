# Compose stacks

One file per part, `compose.<part>.yml`; the Makefile joins every file it finds except the opt-in `compose.services.yml`, so `make up` starts them together and `make down` removes them with their volumes. A part's file may refer to services of another (Temporal needs `postgres`), so run them through `make`, not alone. To start only some parts, name them: `make up STACKS="postgres temporal obs"` (and the same for `make down`). Unset `STACKS` is what CI runs: the services stack is opt-in, so CI builds no images and the service ports stay free for the host-process end-to-end tests.

| File | Services | Host ports (env var, default) |
| --- | --- | --- |
| `compose.postgres.yml` | `postgres` | `DRIZZLE_PG_PORT` 5432 |
| `compose.temporal.yml` | `temporal`, `temporal-ui`, one-shot `temporal-schema` and `temporal-namespace` | `DRIZZLE_TEMPORAL_PORT` 7233, `DRIZZLE_TEMPORAL_UI_PORT` 8080 |
| `compose.obs.yml` | `otel-collector`, `prometheus`, `tempo`, `grafana` | `DRIZZLE_OTLP_GRPC_PORT` 4317, `DRIZZLE_OTLP_HTTP_PORT` 4318, `DRIZZLE_PROMETHEUS_PORT` 9090, `DRIZZLE_TEMPO_PORT` 3200, `DRIZZLE_GRAFANA_PORT` 3000 |
| `compose.kafka.yml` | `kafka` (KRaft), `connect` (Debezium) | `DRIZZLE_KAFKA_PORT` 19092, `DRIZZLE_CONNECT_PORT` 19083 |
| `compose.chain.yml` | `anvil` (a block every second), `token-deploy` (deploys `MockUSDC` from Anvil account 0 at `0x5FbDB2315678afecb367f032d93F642f64180aa3`, then idles healthy at about 1 MiB, limit 128 MiB; see `contracts/README.md`) | `DRIZZLE_ANVIL_PORT` 8545 |
| `compose.services.yml` (opt-in) | `ledger`, `policy`, `accounts-api`, `card-auth`, `network-sim`, `bank-sim`, `pour`, `signer`, `treasury`, `recon`, `dashboard`, one-shot `migrate` and `connectors` | `DRIZZLE_LEDGER_PORT` 9101, `DRIZZLE_LEDGER_METRICS_PORT` 9102, `DRIZZLE_POLICY_PORT` 9111, `DRIZZLE_ACCOUNTS_PORT` 8090, `DRIZZLE_NETWORK_SIM_PORT` 8091, `DRIZZLE_BANK_SIM_PORT` 9161, `DRIZZLE_DASHBOARD_PORT` 8092, `DRIZZLE_POUR_PORT` 9121, `DRIZZLE_SIGNER_PORT` 9141, `DRIZZLE_TREASURY_PORT` 9131, `DRIZZLE_RECON_PORT` 9151, `DRIZZLE_CARD_AUTH_PORT` 8583; `DRIZZLE_SERVICES_OTLP_ENDPOINT` (traces, default `http://otel-collector:4318`) |

Ports bind to 127.0.0.1. Grafana is at `http://localhost:3000` (anonymous viewer, or `admin` / `admin`) with Prometheus and Tempo already connected and four dashboards and ten alert rules provisioned (see [obs/README.md](obs/README.md)); the Temporal UI is at `http://localhost:8080`. Neither the Temporal UI nor Grafana's anonymous viewer needs a login: both are for local use only, which is why every port is bound to 127.0.0.1. To run two stacks side by side, set a different `COMPOSE_PROJECT_NAME` and the port variables.

Check the Temporal and observability stacks with `make up` then `go test -tags integration -v ./test/stack/`.

`kustomization.yaml` turns the config files these stacks mount into ConfigMaps for the Kubernetes manifests ([../k8s/README.md](../k8s/README.md)), so a change here reaches both. Compose ignores it.

## Services stack

`make up STACKS="postgres kafka temporal obs services"` builds and starts the Drizzle services (ADR 0057). One Dockerfile, `deploy/docker/go-service.Dockerfile`, builds every service from a build argument; the images are distroless with no shell, so each carries `/probe`, a small binary Compose uses as its health check (a port that accepts a connection, `/readyz` for accounts-api, or for the signer a gRPC health check over mTLS with treasury's certificate). Two one-shot jobs run first and the services wait for both: `migrate` (goose over every service's migrations, the same `scripts/migrate.sh` as `make migrate`) and `connectors` (registers the Debezium connectors from `debezium/register.sh`, which `make connectors` runs too). Join `obs` for traces (the services send them to `otel-collector`); without it `otel-collector` does not exist, the services still start and reach healthy, and their traces are dropped; `temporal` is required: `pour` runs its DailyClose worker against it and waits for `temporal` and `temporal-namespace`.

- **Keys:** `DRIZZLE_PAN_HMAC_KEY` and `DRIZZLE_ACCOUNTS_JWT_KEY` have no default. The first `make up` that names `services` writes random ones to `deploy/compose/.env.services` (Git ignores it). Delete it to rotate them, after `make down`: cards issued under the old PAN key stop resolving.
- **Ports:** every service publishes to `127.0.0.1` on its default port, so `drizzlectl` and other repositories' tests run from the host. Inside the network they bind `0.0.0.0` and reach each other as `ledger:9101`, `policy:9111`, `card-auth:8583`.
- **Rebuild:** `make up` always passes `--build`, because Compose alone builds an image only when it is missing; otherwise a code or migration change would run against the old image. It builds only what the chosen files define: the services and the chain stack's `token-deploy`. BuildKit caching keeps an unchanged rebuild fast.
- **Down:** `make down STACKS="postgres kafka temporal obs services"`, naming everything that was started, removes the containers and volumes. It uses placeholder keys, so it writes no key file.
- **End-to-end:** `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` starts that stack with a random shop key and the roomy card-auth budgets, then runs the scenarios against the containers; the test binary starts no service. Host-process mode (`make test-e2e`, and `make load`) runs `make host-stack` first: Postgres, Kafka, Temporal, observability and the chain stack, the migrations and connectors, and the one `signer` container, started alone with `--no-deps` (it needs cgo, so it is never a host process; the harness starts treasury and the other services). It needs the service ports, treasury's 9131, recon's 9151 and bank-sim's 9161 included, free, so run `make down` with `services` first. Every day close with a positive net now pays on chain, so the scenarios top treasury up first. Both modes run the same money paths: bank-sim, treasury's mock ramp provider and recon's bank leg are on, and the harness funds customers by ACH through bank-sim, so the ledger's `bank_cash` and bank-sim's balance stay equal. Run them on a fresh stack (`make down` with every stack named): `bank_cash` posted by `drizzlectl fund`, or left by an earlier run, has no bank entry and is a `bank_mismatch` in every recon run. The ramp scenario reads recon's INV-8 gauge from Prometheus (`DRIZZLE_PROMETHEUS_PORT`), so it waits up to about four minutes for a check made after its close.
- **Signer and treasury:** `signer` is built from its own Dockerfile (`deploy/docker/signer.Dockerfile`: Debian with SoftHSM2, because it needs cgo) and keeps its token on the named volume `signer-tokens`; the PINs are the placeholders `signer-dev-pin` and `signer-dev-so-pin` unless `DRIZZLE_HSM_PIN` and `DRIZZLE_HSM_SO_PIN` are set. The signer serves only mutual TLS and answers only treasury (ADR 0083): both containers mount `deploy/certs/dev` read-only at `/certs`, which `make certs` writes and `make up` (with `services`) and `make host-stack` run first; the files are Git-ignored and kept out of images by `.dockerignore`. To rotate them, delete the directory and run `make certs`. `treasury` waits for the signer, the ledger and Temporal, and for nothing from the chain stack, so a testnet run needs no Anvil; its boot exits when no token is deployed at `DRIZZLE_USDC_ADDRESS` (`restart` is `no`). So bring `chain` up first: `make up STACKS=chain`, then the full list. `make test-e2e` does this itself. Every chain, USDC, signer, treasury and network-sim variable passes to the containers as `${VAR:-}` (an empty one is the service's own default), and `DRIZZLE_CHAIN_RPC_URL` defaults to `http://anvil:8545`: a host `.env` that sets it to `127.0.0.1` would leak into the containers, so `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` sets it for its own `up`. Anvil's 1-second blocks need no traffic, and the signer's and treasury's limits are 128 MiB each; watch them for an out-of-memory kill (`docker compose ps`, exit code 137).
- **Down:** with the signer in the stack, name every file when removing it, after either end-to-end mode: `make down STACKS="postgres kafka temporal obs chain services"`. A plain `make down` leaves out the services file, so the signer container and its token volume stay behind; the token is then adopted by label on the next start, which is harmless, but a lost token whose `keys` row survived breaks signing. Anvil has no volume, while treasury's nonces and cursor live in Postgres: reset the two together (`down` both, not one).
- **No shell in the images:** debug with `docker compose logs <service>` and the published ports.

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

Grafana started one process for each of its 14 bundled datasources, about 25 MiB each, so it is run with only the Prometheus and Tempo datasources enabled (`GF_PLUGINS_DISABLE_PLUGINS`); that took it from about 270 MiB to about 195–225 MiB. Prometheus, Tempo and Grafana have a `GOMEMLIMIT` at about 70 percent of their limit. Prometheus and Tempo grow with retention and traffic, so these numbers are a floor for a demo load, not for the 100 TPS run; the load test measures again.

Five of the six Go services were measured the same way on 2026-12-06, in the stack above (`obs` joined) with each limited to 128 MiB; pour, also limited to 128 MiB, is not measured yet. "Idle" is 40 seconds after a restart; "after use" is right after the 14 end-to-end scenarios (`DRIZZLE_E2E_EXTERNAL=1 make test-e2e`). None was killed for memory. `docker stats` reads the container's own memory, so the numbers are what each service holds, not the page cache. They are not in the table's total: no 4-hour run exists for them yet.

| Container | Limit | Idle | After use |
| --- | --- | --- | --- |
| ledger | 128 MiB | 5 MiB | 8 MiB |
| policy | 128 MiB | 5 MiB | 10 MiB |
| accounts-api | 128 MiB | 23 MiB | 63 MiB |
| card-auth | 128 MiB | 4 MiB | 11 MiB |
| network-sim | 128 MiB | 3 MiB | 9 MiB |

accounts-api is the one to watch: each password hash takes 19 MiB for a moment, and the service caps hashes in flight (`MaxConcurrentHashes`), so a burst of sign-ups stays under the limit. The services stay far under 128 MiB each, so the 11 × 128 MiB of limits above is an upper bound, not a forecast; the load test (`make load`) measures again.

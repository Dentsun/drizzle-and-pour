# Hosted overlay

The hosted demo on one k3s node (ADRs 0084, 0103 and 0104): the Kustomize base from `deploy/k8s` plus the edge, which covers Traefik with TLS, the routes, basic auth on the control paths, read-only Grafana and the services' edge settings. `docs/hosting.md` is the convention the Allowance and Shop3 overlays follow. Its public-surface table lists every route.

## Layout

| Path | Holds |
| --- | --- |
| `kustomization.yaml` | The VM overlay: `../k8s/overlays/hosted` (no Anvil), the `edge` and `jobs` components, and `chain.yaml`. It has no top-level `namespace`, because that would move Traefik's `HelmChartConfig` out of `kube-system`. |
| `chain.yaml` | treasury's and network-sim's chain settings, from Secret `drizzle-chain`. No testnet value is committed. |
| `edge/` | A Kustomize component that the VM and k3d share. |
| `edge/traefik.yaml` | k3s's `HelmChartConfig` for Traefik: the HTTP to HTTPS redirect, the ACME resolvers `le` and `le-staging` (TLS challenge, stored on the chart's volume, no email), and `externalTrafficPolicy: Local`. |
| `edge/ingress.yaml` | The `control-auth` basic-auth middleware and one `IngressRoute` per public-surface row, with explicit priorities. |
| `edge/grafana.yaml` | Grafana with no log-in form, no basic auth and no sign-up. Visitors are anonymous Viewers, as in the base. |
| `edge/services.yaml` | Ops credentials, required on pour and recon and sent by them and the dashboard. Also the dashboard's ops-page auth (not optional), accounts-api's trusted proxies, and network-sim's merchant key (from the Secret) and Shop3's origin. |
| `jobs/` | A Kustomize component that the VM and k3d share: the nightly reset and load CronJobs, their scripts, and the `demo-reset` ConfigMap. See [Nightly jobs](#nightly-jobs). |
| `k3d/` | The edge on a local k3d cluster: `../../k8s/overlays/local` (Anvil) plus `edge` and `jobs`, with no certificate resolver, so Traefik serves its default certificate and never calls Let's Encrypt. The reset's seed tops treasury up on Anvil. Only `make hosted-check` and the k3d tests use it. |
| `install/` | The VM install: `deploy.sh` (from your machine), `install-k3s.sh` (on the VM) and `apply.sh`, which `make hosted-check` runs too. See [install/README.md](install/README.md). |
| `staging/` | A component that switches every route to `le-staging`. Add it to `kustomization.yaml` for a first run on a new host. |
| `compose/` | The Compose fallback behind Caddy, for a host where k3s does not fit. See [Compose fallback](#compose-fallback). |
| `secrets.example.env` | Every key of every Secret, grouped by Secret, with names only. |

Host names end in the placeholder suffix `localhost`, and the install replaces it with the hosted domain.

## Make targets, in order

```sh
make hosted-secrets   # writes deploy/hosted/.secrets/ (Git ignores it); prints the basic-auth password once
make hosted-render    # kubectl kustomize deploy/hosted, offline
make hosted-check    # k3d cluster drizzle-hosted: build and import, then install/apply.sh (Secrets, server dry run, apply, every pod ready)
make hosted-down      # deletes that cluster
make hosted-images    # the images the VM install builds (k3d-up's, less token-deploy)
```

The Compose fallback has two more: `make hosted-compose-check` (brings it up locally, runs the reset once and the edge tests through Caddy, takes it down) and `make hosted-compose-down`.

## The `.secrets` files

`make hosted-secrets` writes these files once, with mode 0600. Each value comes from the environment if it is set there, and is random otherwise. A re-run keeps the files and prints nothing. If only one of `app.env` and `edge.env` exists, it refuses to run.

| File | Becomes Secret | Feeds |
| --- | --- | --- |
| `pg.env` | `drizzle-pg` | Postgres and every service's database role |
| `app.env` | `drizzle-app` | The app keys from `deploy/k8s`, plus the ops gRPC credentials (`ops`, 64 hex characters, never printed), the dashboard's `DRIZZLE_DASHBOARD_OPS_AUTH=ops:<password>`, and Shop3's merchant key |
| `edge.env` | `drizzle-edge-auth` | `users=ops:<apr1 hash>` for Traefik's `control-auth`. It is made with `openssl passwd -apr1 -stdin`, so the password never appears in argv |
| `chain.env` | `drizzle-chain` | VM only. It is written only when `DRIZZLE_CHAIN_RPC_URL`, `DRIZZLE_CHAIN_ID`, `DRIZZLE_USDC_ADDRESS` and `DRIZZLE_NETWORK_SIM_SETTLEMENT_ADDRESS` are all set |

The basic-auth password is the same for the control paths, the Temporal UI and the dashboard's `/ops`, so the operator has one password. It is printed only in the run that generates it. After that it exists in plaintext only in `.secrets/app.env`, because the dashboard's Secret is built from that file. Traefik gets only its hash.

## Routes

`make hosted-render | grep -A12 'kind: IngressRoute'` shows the route table. `docs/hosting.md` lists the same routes, and `test/k8s` fails if they differ. The ops gRPC of pour and recon has no route.

## k3d check

- `hosted-check` creates cluster `drizzle-hosted` (context `k3d-drizzle-hosted`). It maps Traefik to `127.0.0.1:18080` (HTTP) and `127.0.0.1:18443` (HTTPS). Override them with `HOSTED_HTTP_PORT` and `HOSTED_HTTPS_PORT`.
- A second cluster on the same ports fails at create time.
- Run one k3d cluster at a time. Stop the local `drizzle` cluster (`make k3d-down`) and any Compose stack first, because they share the memory.
- Then run `go test -tags k3d -count=1 -timeout 60m -run TestK3d ./test/k8s/`. The edge tests call each route from outside the cluster with the route's host name. The nightly-job tests run the reset twice, which takes most of that hour at worst.

## Nightly jobs

`jobs/` holds two CronJobs in namespace `drizzle`. `docs/hosting.md` lists their times next to Allowance's reset.

**`demo-reset`, 02:00 UTC.** It puts the demo back to the state `make demo` leaves. One pod runs these steps in order, and a failed step is retried in place:

1. `stop`: each `outbox-*` connector is stopped, its offsets are deleted, and it is removed. Its slot can then be dropped, and the connector starts over on the new database.
2. `scale-down`: the ten services with a database are scaled to zero, and the step waits until their pods are gone.
3. `databases`: the demo databases' replication slots are dropped, then each database is dropped and created again. The demo databases are the ones in the Postgres init script, `01-databases.sql`. Temporal's databases and `postgres` are never touched.
4. `temporal`: every workflow is deleted. The new day's close and settlement then start new runs under the same workflow IDs, instead of getting back the old day's result.
5. `migrate` and `connectors`: the setup Job's two steps.
6. `start`: waits until the connectors run, then scales the services back to one replica each and waits until they are ready.
7. `seed`: `scripts/demo.sh`, Ada's story, told with drizzlectl. Its state file is on the `demo-state` volume and holds Ada's password, card and closed day. A new database means a new customer, so the script drops the old card and tells the story again. It runs as Connect's user, so the load can read the state file.

Steps 1 to 4 and 6 are `jobs/reset.sh`. Each step refuses, before it calls any tool, unless `DRIZZLE_DEMO_RESET_CONFIRM` equals `DRIZZLE_DEMO_RESET_EXPECT`. That guard protects a run by hand or from Compose. In the cluster it always passes, because the `jobs` component ships both values: the `demo-reset` ConfigMap and the CronJob's confirm value. What keeps a cluster safe is where the component is included, which is only the VM overlay and `k3d/`. `DRIZZLE_DEMO_PSQL` is the psql command; Compose passes `docker compose exec -T postgres psql -U drizzle -d postgres`.

Every step runs in an image the base already runs:

| Image | Runs |
| --- | --- |
| Connect | steps 1, 2 and 6, with curl |
| Postgres | step 3, with psql (the image has no curl) |
| `temporalio/admin-tools` | step 4, with the temporal CLI |
| migrate | step 5's migrations, and the seed. `deploy/docker/go-service.Dockerfile` adds drizzlectl and `demo.sh` to it |

The `demo-reset` ServiceAccount may only get and scale those ten Deployments and list pods. Its token is mounted only in the three steps that call the Kubernetes API: `stop`, `scale-down` and `start`.

**If a reset fails for good** (6 retries, or an hour), the ten services may stay at zero replicas, and the demo is down until a reset succeeds. `kubectl -n drizzle get jobs` shows the failed Job, and its pod's logs name the step. Fix the cause, then start a new reset with `kubectl -n drizzle create job demo-reset-manual --from=cronjob/demo-reset`.

**`demo-load`, 04:00 UTC.** `jobs/load.sh` reads Ada's card from `demo-state` and posts `POST /v1/load` to network-sim: 5 taps a second for 60 seconds, $0.01 each. The Job's name is the Idempotency-Key, so a retried pod replays the run instead of tapping again. Inside the cluster no edge asks for basic auth, so the CronJob sends none. Behind an edge that asks for basic auth, the script sends `DRIZZLE_LOAD_AUTH` when it is set. The Compose fallback does not need it: its cron runs the script on the host against network-sim's loopback port.

**The daily close, 05:00 UTC.** Not a CronJob: pour runs its `daily-close` Temporal schedule, set by `DRIZZLE_POUR_CLOSE_SCHEDULE` in `deploy/k8s/overlays/hosted/close-schedule.yaml` and in the Compose fallback's `pour` block. It cuts the open day at network-sim and closes it, after the reset and the load, so the load's day is settled and stays on show until the next reset. The hosted check on k3d builds on the local cluster and runs no schedule ([ADR 0126](../../docs/adr/0126-close-the-day-now-and-the-hosted-daily-close.md)).

**On k3d**, after `make hosted-check`, start either job now with `kubectl --context k3d-drizzle-hosted -n drizzle create job <name> --from=cronjob/<demo-reset or demo-load>`. The k3d tests do the same:

- `TestK3d_ResetTwiceReturnsToSeed`: after a second reset, a visitor's sign-up and tap are gone and the counts equal the seed's.
- `TestK3d_NightlyLoadWritesTaps`: the load writes approved taps.

A reset takes several minutes.

## Compose fallback

If k3s does not fit on the VM, the same Compose stack runs behind Caddy (ADRs 0084 and 0105). It enforces the same rules as the cluster, in the same code: the rate limits and the ops gRPC auth are in the services, and the control paths are behind basic auth at the edge. `compose/` holds:

| File | Holds |
| --- | --- |
| `compose.hosted.yml` | The overlay on `deploy/compose/compose.*.yml`. It adds Caddy (pinned, `caddy:2.11.9`) and sets what `edge/services.yaml` and `edge/grafana.yaml` set: ops credentials required on pour and recon and sent by them and the dashboard, the dashboard's `/ops` auth, the merchant key and origin, forwarded-for trusted from the pinned network only, and read-only Grafana. It also holds the `seed` service (profile `seed`, never started by `up`) that runs `scripts/demo.sh` in the migrate image. Only Caddy publishes on a public interface (80 and 443); the services keep their 127.0.0.1 ports. |
| `Caddyfile` | One site per host, one `handle` block per route: the acquirer prefix public, the rest of `network.` and the Temporal UI behind `basic_auth`, which drops the `Authorization` header before it forwards. `TestCaddyfile_ProtectsControlPaths` fails unless these routes equal the k3d ingress and the public-surface table. |
| `env.sh` | Sourced by the scripts: the one `docker compose` command (project directory `deploy/compose`, the Secrets as `--env-file`s, all six stacks and the overlay). |
| `install.sh` | The one command. |
| `nightly.sh` | `seed`, `reset` and `load`, the jobs cron runs. |
| `check.sh` | `make hosted-compose-check`. |

### Install

```sh
DRIZZLE_DOMAIN=<domain> sh deploy/hosted/compose/install.sh --dry-run   # every step, no value printed
DRIZZLE_DOMAIN=<domain> sh deploy/hosted/compose/install.sh
```

Run it from a checkout, as the user who should own the cron lines. It needs docker with compose, make, Go (for `make certs`), openssl, curl, flock and crontab. The steps, in order:

1. Check the host tools.
2. `make hosted-secrets`, when `.secrets/pg.env` and `app.env` are missing; it prints the basic-auth password once. The same files feed Compose as `--env-file`s, so no development default (`admin`, `ledger_app`) survives.
3. `make certs`: the dev mTLS certificates for the signer link.
4. Caddy cannot read the apr1 hash Traefik uses, so `caddy hash-password` hashes the password from `app.env` in the pinned image, and the hash goes to `.secrets/caddy-users` (mode 0600). Caddy holds only the hash.
5. The chain stack, then the whole stack with the seed image built, then `nightly.sh seed`: Ada's story, with her state in `.secrets/demo-state/ada.env`.
6. A cron block between `# BEGIN drizzle-demo` and `# END drizzle-demo`, replaced on every run. It sets `CRON_TZ=UTC` and runs `nightly.sh reset` at 02:00 (with `DRIZZLE_DEMO_RESET_CONFIRM=drizzle-demo`) and `nightly.sh load` at 04:00, each under `flock -n` so the two never overlap. No password is in the crontab.

`--no-cron` leaves the crontab alone. `install.sh --down` (or `make hosted-compose-down`) removes the block, the containers and their volumes.

Point A records for `drizzle.`, `accounts.drizzle.`, `network.drizzle.`, `temporal.drizzle.` and `grafana.drizzle.` plus the domain at the host. Caddy gets the certificates on first use.

### The nightly reset on Compose

`nightly.sh reset` runs the cluster's reset steps through `jobs/reset.sh`, with Compose in place of the Kubernetes API (`DRIZZLE_DEMO_COMPOSE` and `DRIZZLE_DEMO_TEMPORAL` select the Compose forms). In order:

1. `reset.sh stop`: the outbox connectors, through Connect's loopback port.
2. `reset.sh scale-down`: `docker compose stop` on the ten services with a database.
3. `reset.sh databases`: the demo databases only, through `docker compose exec -T postgres psql -U drizzle -d postgres`.
4. `reset.sh temporal`: every workflow, with the temporal CLI of the admin-tools image through `docker compose run`.
5. `docker compose run --rm migrate`, then `connectors`. They are run, because `up` leaves a one-shot that already exited alone.
6. `reset.sh start`: the connectors running, then `docker compose up -d --wait` on the ten services, in their `depends_on` order.
7. `nightly.sh seed`.

Every `reset.sh` step refuses unless `DRIZZLE_DEMO_RESET_CONFIRM` equals the value `nightly.sh` sets, the one in the cluster's ConfigMap. Run by hand, `nightly.sh reset` therefore refuses; the cron line is the one place that sets the confirm value. `nightly.sh load` posts `POST /v1/load` to `127.0.0.1:8091` with Ada's card.

### Check

`make hosted-compose-check` (Docker lock; stop other stacks and k3d first) runs `install.sh --no-cron` on Caddy ports 28080 and 28443, then the reset once (Ada's customer must be a new one afterwards), then the edge tests of `test/k8s` through Caddy, and last `install.sh --down --no-cron`. Those are the k3d edge tests run with `go test -tags compose`: control paths answer 401 with a Basic challenge, the acquirer path answers, nothing routes to the ops gRPC, and Grafana is read-only. `go test ./test/k8s/ -run 'TestCaddyfile|TestComposeFallback'` checks the same files with no Docker.

After a reboot the containers do not come back by themselves (the base stack's restart policy is `no`): run `install.sh` again, which keeps the Secrets and the data volumes.

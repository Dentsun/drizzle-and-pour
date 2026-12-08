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
| `staging/` | A component that switches every route to `le-staging`. Add it to `kustomization.yaml` for a first run on a new host. |
| `secrets.example.env` | Every key of every Secret, grouped by Secret, with names only. |

Host names end in the placeholder suffix `localhost`, and the install replaces it with the hosted domain.

## Make targets, in order

```sh
make hosted-secrets   # writes deploy/hosted/.secrets/ (Git ignores it); prints the basic-auth password once
make hosted-render    # kubectl kustomize deploy/hosted, offline
make hosted-check     # k3d cluster drizzle-hosted: build and import, Secrets, server dry run, apply, every pod ready
make hosted-down      # deletes that cluster
```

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

`jobs/` holds two CronJobs in namespace `drizzle`. `docs/hosting.md` has their times next to Allowance's reset.

**`demo-reset`, 02:00 UTC.** It puts the demo back to the state `make demo` leaves. One pod runs these steps in order, and a failed step is retried in place:

1. `stop`: each `outbox-*` connector is stopped, its offsets are deleted, and it is removed. The slot can then be dropped, and the connector starts over on the new database.
2. `scale-down`: the ten services with a database are scaled to zero, and the step waits until their pods are gone.
3. `databases`: the demo databases' replication slots are dropped, then each database is dropped and created again. The demo databases are the ones in the Postgres init script, `01-databases.sql`. Temporal's databases and `postgres` are never touched.
4. `temporal`: every workflow is deleted. The new day's close and settlement start new runs under the same workflow IDs, so they never get back the old day's result.
5. `migrate` and `connectors`: the setup Job's two steps.
6. `start`: the step waits until the connectors run, then scales the services back to one replica each and waits until they are ready.
7. `seed`: `scripts/demo.sh`, Ada's story, with drizzlectl. It runs as Connect's user, so the load can read the state file. The state file is on volume `demo-state` and holds Ada's password, card and closed day. A new database means a new customer, so the script drops the old card and starts the story over.

Steps 1 to 4 and 6 are `jobs/reset.sh`. Each refuses, before it calls any tool, unless `DRIZZLE_DEMO_RESET_CONFIRM` equals `DRIZZLE_DEMO_RESET_EXPECT`. The expected value comes from the `demo-reset` ConfigMap, so a cluster without that ConfigMap resets nothing. `DRIZZLE_DEMO_PSQL` is the psql command. Compose passes `docker compose exec -T postgres psql -U drizzle -d postgres`.

The reset runs only images the base already runs:

| Image | Steps |
| --- | --- |
| Connect | curl, for steps 1, 2 and 6 |
| Postgres | psql. It has no curl, so it runs step 3 alone |
| `temporalio/admin-tools` | step 4 |
| migrate | step 5's migrations, plus drizzlectl and `demo.sh`, which `deploy/docker/go-service.Dockerfile` adds |

The `demo-reset` ServiceAccount may get and scale only those ten Deployments and list pods.

**`demo-load`, 04:00 UTC.** `jobs/load.sh` reads Ada's card from `demo-state`. It then posts `POST /v1/load` to network-sim: 5 taps a second for 60 seconds, $0.01 each. The Job's name is the Idempotency-Key, so a retried pod replays the run and does not tap again. The basic auth comes from Secret `drizzle-app`. Inside the cluster no edge asks for it. The same script can run behind Caddy, which does ask.

**On k3d**, after `make hosted-check`, run a job now with `kubectl --context k3d-drizzle-hosted -n drizzle create job <name> --from=cronjob/demo-reset`. The k3d tests do that. `TestK3d_ResetTwiceReturnsToSeed` checks that a visitor's sign-up and tap are gone after a second reset and that the counts equal the seed's. `TestK3d_NightlyLoadWritesTaps` checks that the load writes approved taps.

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

Steps 1 to 4 and 6 are `jobs/reset.sh`. Each step refuses, before it calls any tool, unless `DRIZZLE_DEMO_RESET_CONFIRM` equals `DRIZZLE_DEMO_RESET_EXPECT`. The expected value comes from the `demo-reset` ConfigMap, so a cluster without that ConfigMap resets nothing. `DRIZZLE_DEMO_PSQL` is the psql command; Compose passes `docker compose exec -T postgres psql -U drizzle -d postgres`.

Every step runs in an image the base already runs:

| Image | Runs |
| --- | --- |
| Connect | steps 1, 2 and 6, with curl |
| Postgres | step 3, with psql (the image has no curl) |
| `temporalio/admin-tools` | step 4, with the temporal CLI |
| migrate | step 5's migrations, and the seed. `deploy/docker/go-service.Dockerfile` adds drizzlectl and `demo.sh` to it |

The `demo-reset` ServiceAccount may only get and scale those ten Deployments and list pods.

**`demo-load`, 04:00 UTC.** `jobs/load.sh` reads Ada's card from `demo-state` and posts `POST /v1/load` to network-sim: 5 taps a second for 60 seconds, $0.01 each. The Job's name is the Idempotency-Key, so a retried pod replays the run instead of tapping again. The basic auth comes from Secret `drizzle-app`. No edge asks for it inside the cluster, but Caddy does when the same script runs behind it.

**On k3d**, after `make hosted-check`, start either job now with `kubectl --context k3d-drizzle-hosted -n drizzle create job <name> --from=cronjob/demo-reset`. The k3d tests do the same:

- `TestK3d_ResetTwiceReturnsToSeed`: after a second reset, a visitor's sign-up and tap are gone and the counts equal the seed's.
- `TestK3d_NightlyLoadWritesTaps`: the load writes approved taps.

A reset takes several minutes.

# Hosted overlay

The hosted demo on one k3s node (ADRs 0084, 0103 and 0104): the Kustomize base from `deploy/k8s` plus the edge, which covers Traefik with TLS, the routes, basic auth on the control paths, read-only Grafana and the services' edge settings. `docs/hosting.md` is the convention the Allowance and Shop3 overlays follow. Its public-surface table lists every route.

## Layout

| Path | Holds |
| --- | --- |
| `kustomization.yaml` | The VM overlay: `../k8s/overlays/hosted` (no Anvil), the `edge` component, and `chain.yaml`. It has no top-level `namespace`, because that would move Traefik's `HelmChartConfig` out of `kube-system`. |
| `chain.yaml` | treasury's and network-sim's chain settings, from Secret `drizzle-chain`. No testnet value is committed. |
| `edge/` | A Kustomize component that the VM and k3d share. |
| `edge/traefik.yaml` | k3s's `HelmChartConfig` for Traefik: the HTTP to HTTPS redirect, the ACME resolvers `le` and `le-staging` (TLS challenge, stored on the chart's volume, no email), and `externalTrafficPolicy: Local`. |
| `edge/ingress.yaml` | The `control-auth` basic-auth middleware and one `IngressRoute` per public-surface row, with explicit priorities. |
| `edge/grafana.yaml` | Grafana with no log-in form, no basic auth and no sign-up. Visitors are anonymous Viewers, as in the base. |
| `edge/services.yaml` | Ops credentials, required on pour and recon and sent by them and the dashboard. Also the dashboard's ops-page auth (not optional), accounts-api's trusted proxies, and network-sim's merchant key (from the Secret) and Shop3's origin. |
| `k3d/` | The edge on a local k3d cluster: `../../k8s/overlays/local` (Anvil) plus `edge`, with no certificate resolver, so Traefik serves its default certificate and never calls Let's Encrypt. Only `make hosted-check` and the k3d tests use it. |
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
- Then run `go test -tags k3d -count=1 -timeout 20m -run TestK3d ./test/k8s/`. The tests call each route from outside the cluster with the route's host name.

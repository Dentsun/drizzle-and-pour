# Hosting convention

The hosted demo runs on one k3s node (ADRs 0084 and 0103). Drizzle, Allowance and Shop3 each ship their own Kustomize overlay, and this page is the convention all three follow. Drizzle's overlay is `deploy/hosted` (see its README). The public-surface table below is the only list of exposed paths: a new public path needs a row there and a test.

## Namespaces

| Namespace | Holds |
| --- | --- |
| `drizzle` | Drizzle's services, simulators and infrastructure, and Shop3 (Shop3's base sets this namespace). |
| `allowance` | Allowance. |
| `kube-system` | k3s's Traefik. Only Drizzle configures it (`HelmChartConfig` `traefik`). |

## Host names

Every committed host ends in the placeholder suffix `localhost`. The install replaces that suffix with the hosted domain, so `drizzle.localhost` becomes `drizzle.<domain>`. A real domain, an IP address or an `sslip.io` name never goes into a committed file.

| Service | Host |
| --- | --- |
| dashboard | `drizzle.localhost` |
| accounts-api | `accounts.drizzle.localhost` |
| network-sim | `network.drizzle.localhost` |
| Grafana | `grafana.drizzle.localhost` |
| Temporal UI | `temporal.drizzle.localhost` |
| Allowance | `allowance.localhost` (Allowance's own Ingress) |
| Shop3 | `shop.localhost` (Shop3's) |

## Secret names

| Secret | Namespace | Owner | Written by |
| --- | --- | --- | --- |
| `drizzle-pg`, `drizzle-app`, `drizzle-edge-auth`, `drizzle-chain` | `drizzle` | Drizzle | `make hosted-secrets` (`deploy/hosted/secrets.example.env` lists every key) |
| `mtls-certs` | `drizzle` | Drizzle | `make certs` |
| `shop3-app` | `drizzle` | Shop3 | Shop3's own secrets target |
| Allowance's Secrets | `allowance` | Allowance | Allowance's `make hosted-secrets` |

The rule: a repo writes only its own Secrets, never another repo's. A value two repos share (below) is copied by the install, not by either repo's manifests.

`make hosted-secrets` never rewrites an existing `pg.env`, so a file written before a key was added lacks it: `DRIZZLE_RECON_METRICS_PG_PASSWORD` (recon's `pg_monitor`-only login for the replication slot gauges) arrived after the first files. Add the line with a random value before installing. Postgres runs its init scripts only on a new data volume, so on an older volume run `deploy/compose/postgres/init/12-metrics-role.sh` once in the Postgres container; until then recon runs and its slot gauges report nothing.

## Ingress path ownership

- Each repo's manifests route only its own hosts, except Shop3's: its base has no Ingress (its ADR 0041), so the install creates the one for `shop.<domain>`. The table below still lists Shop3 as the owner of that row, and `test/k8s` checks the Ingress the install creates against it.
- Drizzle owns Traefik's configuration: the `websecure` entrypoint, the HTTP to HTTPS redirect, and the Let's Encrypt resolvers `le` and `le-staging`.
- Drizzle routes with Traefik `IngressRoute`s (`traefik.io/v1alpha1`). An app may use a plain `networking.k8s.io/v1` `Ingress` with `ingressClassName: traefik`. It gets TLS from Drizzle's resolver through three annotations:

  ```yaml
  metadata:
    annotations:
      traefik.ingress.kubernetes.io/router.entrypoints: websecure
      traefik.ingress.kubernetes.io/router.tls: "true"
      traefik.ingress.kubernetes.io/router.tls.certresolver: le
  ```

- Basic auth uses Drizzle's `control-auth` middleware only inside namespace `drizzle`. Another namespace defines its own.

## Shared values

- **Shop3's merchant key.** It is the value after `SHOP30000000001=` in Drizzle's `DRIZZLE_NETWORK_SIM_MERCHANT_KEYS` (Secret `drizzle-app`). It equals Shop3's `SHOP3_ACQUIRER_API_KEY`.
- **Shop3's acquirer URLs.** `SHOP3_ACQUIRER_URL` and `SHOP3_ACQUIRER_BROWSER_URL` are both `https://network.drizzle.<domain>`. network-sim allows the browser origin `https://shop.<domain>` (`DRIZZLE_NETWORK_SIM_MERCHANT_ORIGINS`).
- **Trusted proxies.** The trusted proxies are `10.42.0.0/16`, k3s's default pod network. It holds Traefik and the dashboard, which both forward the client address.

## Public surface

Every route on the hosted host. Auth is `public` or `basic auth` (Traefik's `control-auth` middleware, password from `make hosted-secrets`). `test/k8s` renders Drizzle's overlay and fails unless its routes equal the Drizzle rows. The k3d tests (`test/k8s/hosted_k3d_test.go`) call each Drizzle row from outside the cluster.

<!-- public-surface:begin -->
| Host | Path prefix | Service:port | Auth | Owner |
| --- | --- | --- | --- | --- |
| `drizzle.localhost` | `/` | `dashboard:8092` | public | Drizzle |
| `accounts.drizzle.localhost` | `/` | `accounts-api:8090` | public | Drizzle |
| `network.drizzle.localhost` | `/v1/acquirer/` | `network-sim:8091` | public | Drizzle |
| `network.drizzle.localhost` | `/` | `network-sim:8091` | basic auth | Drizzle |
| `temporal.drizzle.localhost` | `/` | `temporal-ui:8080` | basic auth | Drizzle |
| `grafana.drizzle.localhost` | `/` | `grafana:3000` | public | Drizzle |
| `allowance.localhost` | `/` | `gateway:8081` | public | Allowance |
| `shop.localhost` | `/` | `shop3:8082` | public | Shop3 |
<!-- public-surface:end -->

Notes on the Drizzle rows:

- **Dashboard.** The ops pages under `/ops` keep the dashboard's own basic auth (`DRIZZLE_DASHBOARD_OPS_AUTH`, the same password).
- **accounts-api.** Sign-up and log-in are rate limited in the service itself, by client address and by email.
- **network-sim.**
  - The acquirer API (`/v1/acquirer/`) authenticates merchants with their API key.
  - Every other path is the control API, behind basic auth. That includes `/v1/acquirer` with no trailing slash.
- **Grafana.** Visitors are anonymous Viewers. Log-in, basic auth and sign-up are all off.
- **No route.** The ops gRPC of pour and recon has no route; pour and recon check basic auth in the app. No other internal service has a route either: ledger, policy, card-auth, signer, treasury, bank-sim, Postgres, Kafka, Connect, Temporal's frontend, Prometheus, Tempo and the collector.

## Nightly jobs

Each repo resets its own demo data; none touches another's databases. The times are UTC, and each job must finish before the next starts:

| Time | Job | Owner |
| --- | --- | --- |
| 02:00 | `demo-reset`: Drizzle's demo databases dropped and created again, then Ada's story seeded (`deploy/hosted/jobs`) | Drizzle |
| 03:00 | Allowance's reset of its own schema. After Drizzle's, so no Allowance row outlives the Drizzle accounts it points at by more than an hour | Allowance |
| 04:00 | `demo-load`: taps on Ada's card through network-sim's load generator | Drizzle |
| 05:00 | The daily close: pour's `daily-close` Temporal schedule (`DRIZZLE_POUR_CLOSE_SCHEDULE`) cuts the day and settles it, the load's taps included (ADR 0126) | Drizzle |

Drizzle's reset drops only the databases its Postgres init script creates. Shop3's `shop3` database is not on that list.

## Compose fallback

If k3s does not fit on the VM, the same stack runs on Compose behind Caddy (ADR 0105; `deploy/hosted/compose`). The routes, the basic-auth paths and the host names above hold there too, and `test/k8s` fails unless Caddy's routes equal this table. Only Caddy publishes on a public interface. The nightly jobs run from the host's cron at the same UTC times.

## The install

`deploy/hosted/install` applies the three overlays in this order: Drizzle's, Allowance's, then Shop3's. It also does what no base does:

- It creates Shop3's `shop3` database and role on the platform Postgres, and Secret `shop3-app`. It creates Allowance's `allowance-secrets` from `allowance.env` in the secrets directory, or generates it once.
- It replaces the placeholder suffix `.localhost` in every host name and sets Shop3's three URLs.
- It adds the TLS annotations above to Allowance's Ingress, and an Ingress for `shop.<domain>` that carries them.

## Untested on the VM

- **The install itself** (`deploy/hosted/install`): every step of `install-k3s.sh` and `deploy.sh`, and the Allowance and Shop3 steps of `apply.sh`, which `make hosted-check` does not run. The list is in `deploy/hosted/install/README.md`.
- Let's Encrypt issuance, on production (`le`) and on staging (`le-staging`).
- **The ACME email.** Traefik's ACME reference marks `email` as required. The overlay sets none, because Let's Encrypt no longer needs one. Traefik may refuse to start, or refuse to register, without it.
- **acme.json permissions.** Traefik needs mode 0600 on `acme.json` on the chart's persistent volume. The chart's examples set that with an extra init container, which this overlay leaves out.
- `externalTrafficPolicy: Local` behind the VM's load balancer: whether the client address reaches accounts-api.
- The `drizzle-chain` Secret against Base Sepolia.
- The Compose fallback on the VM: Caddy's certificate issuance for the hosted name, `CRON_TZ=UTC` in the host's cron (a cron without it runs the jobs in the host's time zone), and a reboot (the stack does not restart by itself; `install.sh` brings it back).
- The public rate limits under real traffic.
- Grafana on the public address.
- **The reset's seed on the testnet.** `drizzlectl treasury topup` mints only on the local chain. On the VM, the seed's day close needs treasury already funded with testnet USDC above $100.00, or the seed stops.
- **Untested on k3d too.** The cluster check (`make hosted-check` and the k3d tests) has not run, because the local guard hook still denies `kubectl` against a k3d context.

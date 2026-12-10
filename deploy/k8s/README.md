# Kubernetes manifests

The same images and settings as Compose, as Kustomize manifests (ADR 0094), checked on a local k3d cluster (ADR 0085). Compose stays the reference: these files follow it.

| Path | Holds |
| --- | --- |
| `base/` | Every workload both environments run: one Deployment and Service each, the PVCs for Postgres, Kafka and the signer's SoftHSM token, and the one-shot Jobs (`setup`: migrations, then the outbox connectors; `temporal-schema`; `temporal-namespace`). Namespace `drizzle`. |
| `overlays/local/` | k3d: the base plus Anvil, the `token-deploy` Job, and the chain settings that point treasury and network-sim at Anvil. |
| `overlays/hosted/` | k3s on the hosted VM: the base with no Anvil, and pour's daily close scheduled at 05:00 UTC (`close-schedule.yaml`, ADR 0126). It is the hosted base: `deploy/hosted` adds the chain from a Secret, the ingress, TLS and the host names, and is what the VM applies. |
| `../compose/kustomization.yaml` | The Compose config files (Postgres init, Debezium connectors, Temporal scripts, the obs configs, Grafana provisioning and dashboards) as ConfigMaps, so both runtimes read one copy. `base/prometheus.yml` is the one k8s copy: it scrapes the ledger at its Service instead of the Docker host. |

## Run it

k3d and `kubectl` must be on PATH (or set `K3D=<path to k3d>`). Stop the Compose stack first: both use the same memory.

```sh
make k3d-up       # builds the Compose images, creates cluster `drizzle` (context k3d-drizzle), imports the images
make k8s-secrets  # the Secrets (below)
make k8s-apply    # kubectl apply -k overlays/local; re-creates the Jobs, which are all safe to re-run
make k8s-check    # every Job complete, every other pod Ready (10 minutes each at most), no pod in a crash or pull loop
kubectl --context k3d-drizzle -n drizzle port-forward svc/dashboard 8092   # to look at it
make k3d-down     # deletes the cluster and its volumes
```

Every `kubectl` call names the context `k3d-drizzle`; the local guard hook allows `kubectl` only that way, or `kubectl kustomize` (ADR 0085). The services start beside the setup Job and restart until their tables exist, and treasury restarts until the token is deployed and the signer answers, so a few restarts before `k8s-check` passes are expected. Send no traffic before it passes: an outbox event written before its connector exists is not published.

## Secrets

No Secret is in a manifest. `make k8s-secrets` creates three in namespace `drizzle` with `kubectl create secret --dry-run=client -o yaml | kubectl apply -f -`:

| Secret | Keys | From |
| --- | --- | --- |
| `drizzle-pg` | `DRIZZLE_PG_PASSWORD` and every `DRIZZLE_<SERVICE>_PG_PASSWORD` | `deploy/k8s/.env.pg` |
| `drizzle-app` | `DRIZZLE_PAN_HMAC_KEY`, `DRIZZLE_ACCOUNTS_JWT_KEY`, `DRIZZLE_BANK_SIM_WEBHOOK_SECRET` (bank-sim signs with it, accounts-api verifies), `DRIZZLE_HSM_PIN`, `DRIZZLE_HSM_SO_PIN`, `DRIZZLE_GRAFANA_ADMIN_PASSWORD`, and `DRIZZLE_DASHBOARD_OPS_AUTH` only when set | `deploy/k8s/.env.app` |
| `mtls-certs` | `ca.pem`, `signer.pem`, `signer-key.pem`, `treasury.pem`, `treasury-key.pem` | `make certs` (`deploy/certs/dev`, ADR 0083) |

The two env files are written on first use: each value from the environment when it is set there, otherwise random. Git ignores them. Later runs reuse them, because the values must match the Postgres volume and the SoftHSM token; to change one, delete both files and run `make k3d-down`. Certificates are rotated by hand: delete `deploy/certs/dev`, then run `make k8s-secrets` and restart treasury and signer. `mtls-certs` is mounted at `/certs` in treasury and signer, as Compose mounts the directory: the signer's readiness probe presents treasury's certificate, since the signer answers only treasury. `test/k8s` fails when a manifest holds a Secret with data, a PEM block, or a literal value for a secret-named variable.

## Topology (local overlay)

```mermaid
flowchart LR
  subgraph k3d["k3d cluster drizzle, namespace drizzle"]
    subgraph jobs["Jobs (run once)"]
      setup["setup: migrate, then connectors"]
      tschema[temporal-schema]
      tns[temporal-namespace]
      tdeploy[token-deploy]
    end
    subgraph infra["Infrastructure"]
      pg[("postgres + PVC")]
      kafka[("kafka + PVC")]
      connect[connect]
      temporal[temporal]
      tui[temporal-ui]
      anvil[anvil]
    end
    subgraph svc["Drizzle services"]
      card[card-auth]
      policy[policy]
      ledger[ledger]
      accounts[accounts-api]
      pour[pour]
      treasury[treasury]
      signer[("signer + token PVC")]
      recon[recon]
      netsim[network-sim]
      bank[bank-sim]
      dash[dashboard]
    end
    subgraph obs["Observability"]
      otel[otel-collector]
      prom[prometheus]
      tempo[tempo]
      graf[grafana]
    end
  end
  secrets{{"Secrets: drizzle-pg, drizzle-app, mtls-certs"}} -.-> svc
  setup --> pg
  setup --> connect
  connect --> pg
  connect --> kafka
  tschema --> pg
  temporal --> pg
  tns --> temporal
  tui --> temporal
  tdeploy --> anvil
  netsim --> card
  card --> policy
  card --> ledger
  accounts --> ledger
  accounts --> treasury
  bank --> accounts
  pour --> temporal
  pour --> treasury
  pour --> recon
  treasury -- mTLS --> signer
  treasury --> anvil
  netsim --> anvil
  recon --> bank
  dash --> accounts
  dash --> pour
  svc --> otel
  otel --> tempo
  prom --> otel
  prom --> ledger
  graf --> prom
  graf --> tempo
```

The hosted overlay is the same picture without Anvil and the token-deploy Job; its chain is a testnet.

## Resources

Memory limits follow the spec's per-container budget: 128 Mi for each Go service, simulator and the dashboard; 1.5 Gi for Postgres and for Kafka; 1 Gi for Connect and Temporal; 256 Mi for the Temporal UI, the collector and Anvil; 512 Mi each for Prometheus, Tempo and Grafana. Requests are smaller (about 3.3 Gi in all), so the cluster fits beside other work on a laptop. The JVM heaps and Go memory limits are Compose's.

## Ingress

The local overlay has no ingress. Reach the Temporal UI and the simulators' control APIs with `kubectl port-forward`. Ingress, TLS, public host names and basic auth on the control paths are in `deploy/hosted` (its README and `docs/hosting.md`).

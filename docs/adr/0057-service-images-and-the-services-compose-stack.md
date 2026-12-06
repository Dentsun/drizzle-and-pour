---
status: accepted
---

# Service images and the `services` Compose stack

Decided by Denton, 2026-12-05 (sprint 2 planning). It adds no dependency beyond the base images named below.

## Context

Until now the services ran as host processes in the end-to-end tests (ADR 0048) and nothing was packaged. The combined setup with Allowance and Shop3, the demo target and the later hardening milestone all need each Drizzle service as a container with a Compose entry. Sprint 2 also adds `pour`, which needs the same treatment.

## Options considered

- **One Dockerfile per service:** each is simple, but five or more near-identical files drift apart. Rejected.
- **One shared multi-stage Dockerfile with a `SERVICE` build argument:** one file to maintain, an image is a build argument. Chosen.
- **A build tool such as ko or buildpacks:** no Dockerfile at all, but a new tool and a new build path to learn for what one file does. Rejected.
- **Keep host processes and package only for the demo:** two ways to run the stack, and the demo would be the less tested one. Rejected.

## Decision

- `deploy/docker/go-service.Dockerfile`: multi-stage, `ARG SERVICE`, `CGO_ENABLED=0`, a distroless static runtime image, built for amd64 and arm64.
- `deploy/compose/compose.services.yml` holds `ledger`, `policy`, `accounts-api`, `card-auth` and `network-sim`, a one-shot `migrate` (every service's migrations) and a one-shot `connectors` (registers the Debezium connectors, as `make connector` does). Later tasks add `pour` and `dashboard` to it.
- Services bind `0.0.0.0` inside the containers through their existing address variables. Every service publishes its port to `127.0.0.1` on the host, so `drizzlectl` and other repositories' tests run from the host.
- The end-to-end harness gains an external mode, `DRIZZLE_E2E_EXTERNAL=1`, that targets the default ports instead of starting host processes. The same scenarios pass against both.
- `temporal` is listed in the stack from the start because `pour`'s worker needs it.

### Details settled while building it

- **Opt-in:** `compose.services.yml` is left out of the default file list (`STACKS` unset), so a plain `make up`, `make down` and CI's integration job neither build images nor take the service ports, and host-process `make test-e2e` still finds them free. `make up STACKS="postgres kafka temporal obs services"` includes it.
- **Keys:** the PAN and JWT keys have no default (`${VAR:?}` in the file). `make` writes random ones once to a Git-ignored `deploy/compose/.env.services` and passes it to Compose, so they survive restarts and cards stay resolvable.
- **Health checks:** the images have no shell, so the Dockerfile also builds `deploy/docker/probe` into each image as `/probe`, which Compose runs as the health check (a TCP connect, or a 200 from `/readyz` for accounts-api). No service code changed.
- **The two one-shots:** `migrate` is a `--target migrate` stage of the same Dockerfile: `debian:bookworm-slim` (it needs bash for the existing `scripts/migrate.sh`) plus goose at the Makefile's pin, built with `GOTOOLCHAIN=auto` because goose needs Go 1.26. `connectors` reuses the pinned Kafka Connect image, which has curl, and runs `debezium/register.sh`, the script `make connectors` now runs as well. Every service waits for both: the outbox tables must exist before a connector, and a connector's slot before the first event.
- **External mode:** `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` starts the stack with a random shop key and the roomy card-auth budgets and joins `obs`, so the trace tests run against the containers too.
- **Base images:** `golang:1.25.4-bookworm` (build only), `gcr.io/distroless/static-debian12:nonroot` (every service) and `debian:bookworm-slim` (`migrate`).

## Consequences

- Every Go service builds into a small static image with no shell; debugging a running container uses logs and the published ports.
- A service that hard-codes a loopback address breaks inside a container. Such a case is fixed with a failing test first.
- Image builds add time to CI if CI builds them; the suite does not require them unless external mode is used.
- cgo-based pieces (the signer, ADR 0012) are out of scope: they keep their own image.

## Revisit when

A service needs cgo or a shell in its image, or image build time starts to slow the CI loop. Also when a rebuild must be reproducible: the base images (`golang`, `debian:bookworm-slim`, distroless `static`) are pinned by tag, not digest, so a moved tag changes what `make up` builds.

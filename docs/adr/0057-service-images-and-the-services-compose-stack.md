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

## Consequences

- Every Go service builds into a small static image with no shell; debugging a running container uses logs and the published ports.
- A service that hard-codes a loopback address breaks inside a container. Such a case is fixed with a failing test first.
- Image builds add time to CI if CI builds them; the suite does not require them unless external mode is used.
- cgo-based pieces (the signer, ADR 0012) are out of scope: they keep their own image.

## Revisit when

A service needs cgo or a shell in its image, or image build time starts to slow the CI loop.

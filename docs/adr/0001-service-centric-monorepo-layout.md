---
status: accepted
---

# Service-centric monorepo layout

The spec first laid the repo out by kind (`cmd/<svc>`, `internal/<svc>`, `db/<svc>`), which spreads one service over four trees. We group by component instead (`services/<svc>/`, `sims/<sim>/` and `apps/<app>/`, each holding its own `cmd/`, `internal/`, `db/` and README) inside **one Go module**, so each component reads like its own repository. Go's `internal/` rule enforces the boundary. Only the shared layers stay at the root: `proto/` and `gen/` (Buf wants one proto root, and services depend on each other's contracts) and `platform/`.

## Considered Options

- **Spec layout by kind:** idiomatic Go, but understanding one service means opening four places.
- **Go workspace with one module per service:** the closest thing to multi-repo, but it gives up the single module and adds version and `replace` friction plus a larger CI matrix, for no gain inside one repository.

## Consequences

`platform/` sits at the root rather than under `internal/`, so it is easy to see. Nothing outside this repo imports the module, so the wider visibility costs nothing. The private design spec (ADR 0003) has been updated to match.

---
status: accepted
---

# CI shape: a fast job on dev, Docker suites on main

## Context

Decided by Denton, 2026-12-07. [ADR 0026](0026-ci-runs-only-on-release-pull-requests.md) runs CI only on pull requests into `main`, so `dev` gets no signal until a release, and a break then sits among several merges. Running every suite on every pull request would cost 8 to 16 minutes for a gate the task loop already runs locally.

## Considered Options

1. Pull requests into `dev` run `check-gen`, lint and unit tests. The Docker suites run on pull requests into `main` and on `workflow_dispatch`. `buf breaking` runs on `main` only and does not block until v1.
2. Every pull request runs everything. Rejected: it makes each merge wait for a check already run locally.
3. Release pull requests only, as in ADR 0026. Rejected: no fast signal on `dev`.

## Decision

Option 1. This amends the trigger rule of ADR 0026: pull requests into `dev` now run the fast job; ADR 0026's rule for the Docker suites and `main` stands. The jobs, pinning and caching of ADR 0025 are unchanged, and `fix-label.yml` is unchanged.

## Consequences

- A break in generated code, lint or unit tests shows within minutes of a pull request into `dev`.
- A break that only the Docker suites catch still surfaces at the release pull request, so the local Docker pass before a stream's merge (ADR 0068) stays.
- `buf breaking` against `main` guards released protos only, as ADR 0026 already notes.

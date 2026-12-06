---
status: superseded by 0026 (triggers only)
---

# CI pipeline

Decided by Denton, 2026-12-04. `.github/workflows/ci.yml` runs on every pull request and on pushes to `dev` and `main`, as four jobs on `ubuntu-latest`, and `.github/workflows/fix-label.yml` holds the fifth check. The repository is public, so that runner has 4 cores and 16 GB at no cost.

1. `generated`: `make check-gen` (`buf generate`, `sqlc diff` for each sqlc config, then fail if `gen/` changed), and on pull requests `buf breaking` against the PR's base branch.
2. `lint`: `make lint` (golangci-lint, `go vet`, `buf lint`, the import-boundary check).
3. `test`: `RACE=1 make test`, unit and property tests with the race detector.
4. `integration`: `make up` (every Compose file), then `CI=true make test-int`, then `make down`. Compose logs are printed when a step fails.
5. `fix-label` (its own workflow): a PR labelled `fix` must add or change at least one `_test.go` file (a deletion does not count), or the job fails. It is skipped without the label.

Go comes from `go.mod` through `actions/setup-go`. The pinned tools come from `make tools` (ADR 0010) and are cached in `./bin`, keyed on the Makefile and the golangci-lint installer. Only `generated` and `lint` install them. A local composite action, `.github/actions/setup`, holds the shared steps.

## Considered Options

- **Steps 1 to 4 in CI now (chosen); the end-to-end and chaos suites join when they exist.** They need the full stack, which fits on the 16 GB runner. Rejected: leaving them to be run by hand (nothing would stop a regression between runs).
- **Full `make up` in the integration job (chosen).** It proves the whole stack starts together, including Kafka and Connect, which no single test would. Rejected: starting only the stacks the tests use (`STACKS="postgres temporal obs"`), which is faster but leaves the combined start-up unchecked. `STACKS` stays as a local option.
- **govulncheck skipped for now.** It is not installed by `make tools` yet. Revisit before the hosted demo. Rejected: adding it now (another pinned tool to maintain before there is much code to scan).
- **`buf breaking` against the PR's base branch (chosen).** It catches a break as soon as it happens, including inside stacked PRs and on `dev`'s unreleased protos. When the base has no `buf.yaml` the check logs that it is skipped; it is also skipped on pushes, which have no base. Rejected: always against `main`, which only guards released protos, so a break would surface late, at the release PR.
- **Actions pinned by full commit SHA, official actions only** (`actions/checkout`, `actions/setup-go`, `actions/cache`). A tag can be moved to different code; a SHA cannot. Rejected: version tags (movable) and third-party actions for caching or buf (more code in the supply chain for a few shell lines).
- **Tools from `make tools`, cached in `./bin` (chosen).** CI runs the same versions as a laptop. `actions/setup-go` exports `GOTOOLCHAIN=local`, which would stop `go install` from downloading the Go 1.26 that buf, sqlc and goose need, so the install step sets `GOTOOLCHAIN=auto`. Rejected: marketplace actions for buf and sqlc (a second source of versions) and no cache (about 15 minutes on every run).

## Consequences

- A cold cache makes `generated` and `lint` slow (about 15 minutes for the Go 1.26 toolchain and the tools), so those jobs allow 45 minutes, as does `integration` for the full stack. Changing the Makefile or the installer script rebuilds the cache.
- Only the `fix-label` workflow listens to `labeled` and `unlabeled`, so adding an unrelated label reruns that one short job, not the pipeline. A newer push cancels a pull request's run in progress; pushes to `dev` and `main` are never cancelled, so every merged commit is checked.
- `make up` and `make down` take an optional `STACKS` list for local use. Unset, they use every `compose.*.yml`. `make check-gen` can be run locally.

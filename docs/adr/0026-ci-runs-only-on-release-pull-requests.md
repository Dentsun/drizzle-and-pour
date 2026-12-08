---
status: superseded by 0113 (trigger rule only)
---

# CI runs only on release pull requests

Decided by Denton, 2026-12-04. Its trigger rule is superseded by [ADR 0113](0113-ci-fast-job-on-dev-docker-suites-on-main.md) (pull requests into `dev` now run a fast job; the Docker suites stay on pull requests into `main`). Supersedes the trigger in [ADR 0025](0025-ci-pipeline.md); its jobs, pinning and caching stay as they are.

This is a solo project that will never run in production. Every task already runs `make lint`, `make test`, `make test-int` (and `make test-e2e` once it exists) locally, and the task loop's reviewers read that output before a pull request into `dev` is opened. CI repeats the work and makes each pull request wait on it. The same rule applies to Allowance and Shop3, so the three repositories follow one rule.

`.github/workflows/ci.yml` now runs only on pull requests into `main`, which are the release pull requests from `dev`. It no longer runs on pull requests into `dev` or on pushes to `dev` and `main`.

## Considered Options

- **Release pull requests only (chosen).** No CI waits on `dev`, and a release still cannot reach `main` without a full green run. Rejected: keeping ADR 0025's triggers, which double-check work the task loop already checked.
- **Release pull requests plus pushes to `dev`.** Catches a break that a local run missed soon after the merge. Rejected: one rule for all three repositories matters more here, and a break is still caught before it reaches `main`.

## Consequences

- A break that slips past the local checks surfaces only at the next release pull request, which then holds several merges to search through. Running the full local suite before each pull request into `dev` is what keeps that rare.
- `buf breaking` now always compares against `main`, so it guards released protos only. A break between two unreleased changes on `dev` is no longer flagged in CI; run `bin/buf breaking --against ".git#branch=dev"` locally before a pull request that changes a proto.
- `fix-label.yml` is unchanged: it runs no tests, finishes in seconds, and enforces the regression-test rule on every `fix` pull request.
- The CI workflow can still be started by hand from the Actions tab if a run on `dev` is wanted.

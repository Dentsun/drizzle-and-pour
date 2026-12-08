---
status: accepted
---

# Chaos and the full run on dev before the release

## Context

Decided by Denton, 2026-12-07 (issue #45). For this release, the three-kill chaos suite and the full 22-scenario end-to-end suite run on `dev` before the release pull request is opened. The earlier plan placed both suites on `main` only.

## Considered Options

- **Keep the earlier placement, on `main` only:** rejected by Denton's direction (issue #45).
- **Run both on `dev` before the release pull request, and again in the release pull request's CI (chosen).**

## Decision

- For this release, the chaos suite and the full end-to-end suite run on `dev` before the release pull request is opened. The Docker pass records that they are green.
- The same suites run again in the release pull request's CI.
- `main` keeps the same suites on every release pull request, as the earlier plan set.
- This placement applies to this release only. Later releases keep the earlier placement unless a new ADR changes it.

## Consequences

- A failure in these suites shows on `dev` before any release pull request exists.
- Both suites run once per stream, under the Docker lock, as ADR 0068 requires.
- The release pull request still runs them in CI, so the check on `main` does not go away.

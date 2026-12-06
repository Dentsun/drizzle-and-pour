---
status: accepted
---

# Pull requests into dev are allowed when Denton asks; main stays gated

Decided by Denton, 2026-12-05 ("pickforme", then "implement and merge into dev if needed"), for every agent working in this repository.

## Context

CLAUDE.md asks for approval before any commit, push or merge. A standing memory from 2026-12-04 allows commits, pushes and pull requests into dev, and never into main. The Orchestration section of the plan says the lead "opens the PR". The rules disagreed.

## Options considered

- **Ask every time:** safe, but slow for work already approved. Rejected.
- **Pull requests and merges into dev when Denton asks; main always gated:** Chosen. Matches the standing memory and the instructions given in the session.
- **Allow direct pushes to dev:** skips review. Rejected.

## Decision

An agent may commit, push, open a pull request into dev, and merge it into dev when Denton has asked for that work. Merging into main, and any release merge, needs Denton's explicit go-ahead. The guard hook still asks before a merge.

## Consequences

- The hard-stop wording in CLAUDE.md is updated locally to match.
- Pushes that touch `.github/workflows/` still go over SSH (a separate rule, unchanged).

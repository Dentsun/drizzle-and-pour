---
status: accepted
---

# AGENTS.md is the shared rules file; CLAUDE.md imports it

Decided by Denton, 2026-12-05 ("pickforme", then "implement"), for every agent working in this repository.

## Context

Two instruction files exist. AGENTS.md is tracked and read by any coding agent that follows the open convention. CLAUDE.md holds Claude-specific workflow and is git-ignored (`.gitignore`), so it does not reach a fresh clone or a git worktree. Several rules (one milestone per pull request, invariant tests, duplicate and concurrent request tests, the ADR rule, int64 money) were written in both files and could drift apart.

## Options considered

- **Import:** CLAUDE.md starts with `@AGENTS.md` and drops the duplicated rules. Chosen. One source for shared rules, about 600 tokens loaded each session.
- **Keep both with a sync note:** rules still drift. Rejected.
- **Merge into one file:** loses the cross-tool reach of AGENTS.md. Rejected.

## Decision

Shared rules live in AGENTS.md. CLAUDE.md imports it and keeps only Claude-specific workflow, environment and hard stops. New shared rules go into AGENTS.md, so worktrees and clones receive them.

## Consequences

- The import is a local edit to CLAUDE.md; the rules it points to are tracked.
- Deleting the import line restores the old layout. No code depends on it.

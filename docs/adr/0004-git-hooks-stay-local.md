---
status: accepted
---

# Git hooks stay local

The lefthook config (a gitleaks scan before each commit, and a block on pushes to `main`) and its scripts are kept out of the repository, with the rest of the local development setup. We keep them local rather than commit them.

## Considered Options

- **Commit `lefthook.yml` and the pre-push script:** every clone gets the secret scan and the `main` guard after `lefthook install`.
- **Keep them local:** chosen. The repository holds the application only.

## Consequences

A fresh clone has no secret scan and no push guard until the hooks are copied in by hand. Nothing in the repository enforces either rule, so any other machine or contributor relies on review alone.

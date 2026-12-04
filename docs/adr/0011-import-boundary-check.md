---
status: accepted
---

# Import boundaries checked with depguard

Go's `internal/` rule only protects code inside `internal/` folders, so a service's code in another folder could be imported by any other service unnoticed. The rule in `AGENTS.md` (a service imports only `platform/`, `gen/` and its own code; simulators and apps never import a service) is enforced by `depguard` rules in `.golangci.yml`, one per component, each denying the other components' packages.

## Considered Options

- **A Go test over `go list` output:** exact about "everything except my own folder", and no new rules to maintain, but custom code to own. Not chosen, since the linter is adopted anyway and is what most Go monorepos use.

## Consequences

`depguard` matches import paths by name, so each component needs its own rule. When a component is added, its rule is added too. The step that introduces the rules proves them: it adds a deliberate bad import, sees `make lint` fail, then removes it.

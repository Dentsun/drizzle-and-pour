---
status: accepted
---

# golangci-lint for linting

`make lint` runs `golangci-lint` v2 with a small committed `.golangci.yml`, plus `go vet`. The linter set is conservative, not `enable-all`: `govet`, `staticcheck`, `errcheck`, `ineffassign`, `unused`, `gosec`, `bodyclose`, `sqlclosecheck`, `gofmt` and `goimports`, plus `depguard` for the import rules (ADR 0011). Linters aimed at money handling can be added later.

## Considered Options

- **`go vet` and `gofmt` only:** no unchecked errors, no security checks, no import rules. Rejected.
- **`enable-all`:** noisy, and it changes with every release. Rejected.

## Consequences

Until the first Go package exists, `go vet ./...` fails (ADR 0006), so `make lint` skips cleanly while no package matches. The tool is installed by `make tools` (ADR 0010).

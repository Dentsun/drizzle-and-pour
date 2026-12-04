---
status: accepted
---

# No placeholder binaries

The skeleton had an empty `func main() {}` for each of the twelve components. Each built into a binary that exits at once with success, so anything that started it would see a healthy service that does nothing. We removed them: each `cmd/<name>/` folder holds only a `.gitkeep` until the milestone that builds that component adds its real `main.go`.

## Considered Options

- **Keep the stubs:** `go build ./...` has packages to build from day one.
- **Remove them:** chosen.

## Consequences

Until the first service lands, the module has no Go packages: `go build ./...` warns that it matched none, and `go vet ./...` exits with an error. The M0 lint and test targets must account for that, or arrive with the first package.

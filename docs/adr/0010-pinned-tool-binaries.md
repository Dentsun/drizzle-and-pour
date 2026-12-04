---
status: accepted
---

# Pinned tool binaries in ./bin

`buf`, `sqlc`, `goose` and `golangci-lint` are installed by `make tools` into `./bin` at exact versions kept at the top of the Makefile. CI installs the same versions. Nothing is installed globally, and `go.mod` carries no tool dependencies.

## Considered Options

- **`go tool` directives in `go.mod`:** `golangci-lint` and `buf` both tell users not to install that way, and tool dependencies join the project's own version resolution, so they can conflict with `pgx` or `grpc-go`. Rejected.
- **Global installs:** every machine and CI drifts to different versions. Rejected.

## Consequences

The first `make tools` run takes a minute or two. `go install pkg@vX.Y.Z` is used for the Go tools, and the official release binary for `golangci-lint`. If `go install` fails for a tool on Windows, that tool uses its release binary instead.

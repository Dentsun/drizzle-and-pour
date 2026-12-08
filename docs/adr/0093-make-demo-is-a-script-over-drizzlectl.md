---
status: accepted
---

# `make demo` is a script over `drizzlectl`

## Context

Decided in the sprint-4 plan, approved by Denton on 2026-12-07. Builds on ADR 0056 (operator funding through `drizzlectl`).

`make demo` runs the whole story for a first-time visitor: sign up, fund, tap, clear, settle. Someone running it should be able to follow each step without reading the code. The CLI is a thin client over the public API and the operator gRPC, and it holds no logic of its own.

## Considered Options

- **A Go subcommand that runs the story:** rejected. The story would move into the CLI, which should stay a thin client.
- **A script that calls the Compose stack and the API directly:** rejected. It duplicates `drizzlectl`'s calls in shell.
- **A POSIX shell script that calls only `drizzlectl` (chosen).**

## Decision

- `scripts/demo.sh` is POSIX sh, runs under Git Bash, and starts with `set -eu`. It calls only `drizzlectl` commands. Make brings the stack up before it runs.
- The script is re-runnable. It logs in when the customer exists and signs up when it does not.
- Each step prints one line and exits non-zero on failure. At the end it prints the dashboard, Grafana and Temporal UI links.
- Every mutating step uses a key that the CLI derives from its input, so a second run does not repeat a card or a tap.

## Consequences

- The story can change without a Go change.
- The script depends on Git Bash on Windows. Its syntax is checked by `sh -n` in `make test`.
- `drizzlectl` must have each command the script needs, and those commands are tested in the CLI.

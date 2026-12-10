# Development

How the repository is laid out, how to check a change, how to host the demo and how to contribute. The [README](../README.md) covers what the project is and how to run it.

## Repository layout

One Go module, laid out so each component reads like its own repository ([ADR 0001](adr/0001-service-centric-monorepo-layout.md)). Every component folder has a README covering its job, interfaces, data and failure modes.

```text
services/        the eight Drizzle and Pour services
  <svc>/
    cmd/<svc>/   entry point
    internal/    private code: no other component can import it
    db/          the service's own migrations and queries
    README.md
sims/            network-sim and bank-sim: the simulated outside world
apps/            dashboard and drizzlectl
platform/        shared Go packages, no business rules
proto/, gen/     gRPC and event contracts, generated code
contracts/       Foundry project for the mock USDC token
deploy/          Docker Compose, Kustomize manifests (k8s) and the hosted overlay
test/            end-to-end, chaos, contracts, k8s, load, observability, stack, docs and browser (ui) suites
docs/            the demo script, the scenarios by test name, hosting, the architecture notes and this page
docs/adr/        architecture decision records
```

Boundary rules are in [AGENTS.md](../AGENTS.md). The design record is [DECISIONS_AND_ARCHITECTURE.md](../DECISIONS_AND_ARCHITECTURE.md), and the terms are in [GLOSSARY.md](../GLOSSARY.md).

## Tests and checks

CI ([ADR 0025](adr/0025-ci-pipeline.md)) gives a pull request into `dev` the fast jobs: generated code, lint and unit tests. A release pull request into `main`, and a manual run (`workflow_dispatch`), adds the Docker integration suite. `buf breaking` runs against `main` only and never blocks ([ADR 0113](adr/0113-ci-fast-job-on-dev-docker-suites-on-main.md), which amends [ADR 0026](adr/0026-ci-runs-only-on-release-pull-requests.md)). Run all of them locally before every pull request into `dev`:

- `make tools` once, then `make check-gen` (generated code is current), `make lint` and `make test`.
- `make up STACKS="postgres temporal obs"` starts only the named Compose parts before `make test-int`.
- `make up STACKS="postgres kafka temporal obs services"` starts the Drizzle services as containers (opt-in; see [deploy/compose](../deploy/compose/README.md)). Then `DRIZZLE_E2E_EXTERNAL=1 make test-e2e` runs the end-to-end scenarios against them. `make test-e2e` alone starts the services itself.
- `make test-burst-report` runs the three same-card burst report tests (twenty taps on one card, each with its trace) at card-auth's production budgets. They skip under `make test-e2e` and `DRIZZLE_E2E_EXTERNAL=1`, which set other budgets, so this is how they run. Needs the host stack and no `DRIZZLE_CARD_AUTH_*` budget variables in the shell.
- `make test-chaos` runs the crash tests on a fresh stack. It kills treasury, the ledger and pour at their crash points (`DRIZZLE_*_CRASH_POINT`, one exit each, a marker file stops a second run) and checks that the money still moves once.
- `make test-ui` runs the Playwright browser tests against a running dashboard (default `http://127.0.0.1:8092`).
- `make load` runs 100 taps a second for five minutes against the real services and fails if p99 is over 100 ms, p50 is over 25 ms, any tap errors or declines, or the ledger's invariant check breaks (ADR 0049). It then runs a same-card burst, 50 taps at 25 a second on one card funded for one, and fails unless exactly one is approved, every other tap is declined 51 (no 91, no missing reply) and p99 is at or under 100 ms.
- `go test ./test/docs/...` checks that the Markdown cites no private spec, names only `make` targets and `DRIZZLE_` variables that exist, and that the scenario list and the demo script name only tests that exist.

## The demo script

[docs/demo-script.md](demo-script.md) has the steps for a video, what to say, and the test behind each. [docs/scenarios.md](scenarios.md) lists every acceptance scenario by test name.

`make demo` runs [`scripts/demo.sh`](../scripts/demo.sh), which calls `drizzlectl` and nothing else ([ADR 0093](adr/0093-make-demo-is-a-script-over-drizzlectl.md)). Running it again is safe. Sign-up replays by email, the bank transfer, the coffee tap and the clearing record carry keys derived from Ada's account and card, and the closed day is remembered, so the second run repeats the checks and changes nothing. The API shows a card number once, so the script keeps the card, the password and the closed day in an owner-only file under `~/.config/drizzlectl-demo/` (set `DRIZZLE_DEMO_STATE` to move it). After `make down STACKS="postgres kafka temporal obs chain services"` the file no longer matches the new database, and the story starts over. `make demo-check` checks the script's syntax and line endings and runs as part of `make test`.

## Hosting the demo

`docs/hosting.md` is the convention; `deploy/hosted` is the overlay (see its [README](../deploy/hosted/README.md)). One command takes a bare Ubuntu arm64 VM to Drizzle, Allowance and Shop3 on one k3s node: `deploy/hosted/install/deploy.sh` ([install README](../deploy/hosted/install/README.md)), after `make hosted-secrets` writes the Secrets and prints the basic-auth password once. A host where k3s does not fit runs the same stack on Compose behind Caddy (`deploy/hosted/compose/install.sh`).

Public: the dashboard, `accounts-api`, the acquirer API on `network-sim` and read-only Grafana. Behind one basic-auth password: the Temporal UI, the rest of `network-sim` and the dashboard's `/ops`. The table in `docs/hosting.md` is the only list of exposed paths, and `test/k8s` fails when the manifests and that table differ.

What is not yet run: the k3d check, the VM install, Let's Encrypt and the Base Sepolia settlement. `docs/hosting.md` lists what else is still to do.

## Contributing

- Read [AGENTS.md](../AGENTS.md) first. It holds the rules for every change: write a failing test before a bug fix, never weaken an invariant test (INV-1 to INV-9), one milestone task per pull request, a duplicate-request and a concurrent-request test for every new mutating endpoint, and no new dependency or container without an ADR.
- Work lands on `dev`, and `main` moves only by a release merge. Use a feature branch off `dev` for anything bigger than a trivial change.
- Every choice with more than one reasonable option becomes an ADR in `docs/adr/`. Take the next free number, copy the shape of the nearest ADR (context, options considered, decision, consequences) and add a line to [docs/adr/README.md](adr/README.md) in the same change. A change to a service boundary or schema updates the matching Mermaid diagram in the same pull request; the README holds the system overview and the tap and day-close flows, and [architecture.md](architecture.md) holds the rest ([ADR 0005](adr/0005-diagram-homes.md)).
- The design spec is private ([ADR 0003](adr/0003-design-spec-stays-private.md)), so committed files never cite its section numbers or its requirement and scenario IDs. `go test ./test/docs/...` enforces it.

## Milestones

| Milestone | Scope | Status |
| --- | --- | --- |
| M0 | Foundations: Compose stacks, platform packages, CI, spikes | Built |
| M1 | Ledger | Built |
| M2 | Authorization (Drizzle) | Built |
| M3 | Clearing (Pour, part 1) | Built |
| M4 | Treasury | Built |
| M5 | Settlement and reconciliation (Pour, part 2) | Built |
| M6 | USD account mode, ACH and ramp | Built |
| M7 | Demo, hosting and operations | Built; the k3d check, the VM install and testnet runs are still to do |

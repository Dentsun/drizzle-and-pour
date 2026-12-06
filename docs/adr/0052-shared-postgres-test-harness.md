---
status: accepted
---

# One Postgres test harness in platform/pgtest, and no copied helpers

Decided on Denton's review of codebase size, after a duplication scan.

## Context

Five packages (`ledgertest`, `policytest`, `accountstest`, `cardauthtest`, `networksimtest`) each held about 150 lines that start a Postgres container, create the service's app role, give every test its own migrated database and open owner and app pools. They differed only in the service name, the app role and the `migrations` package they import. The copies were deliberate: a task brief said "copied from `policytest`", and ADR 0011 stops a service importing another service's code, so nothing shared existed to reuse. The same Postgres image name was also written in three more test files. A fix to the harness meant five edits, and `pour`, `recon`, `treasury` and `bank-sim` were each about to add another copy.

## Considered Options

- **`platform/pgtest` plus thin wrappers:** chosen. `pgtest.Config{AppRole, Migrations, OwnerConns}` drives a shared `Main`, `New`, `NewEmpty`, `DB`, `Provision` and `AppConfig`. Each `*test` package keeps its name and exports, so no caller changes, and keeps its own seeds and fakes.
- **`platform/pgtest` only, wrappers deleted:** one way to do it, but every integration `TestMain` and call site across the stacked branches changes. Rejected for the churn.
- **Leave the copies and add a rule:** rejected: the copy count would grow from five to nine.

For preventing it again: a rule in `AGENTS.md` (search before writing a helper; a second copy goes to `platform/`). A duplicate-code linter was considered and left out for now: it is noisy on table-style code and needs tuning; revisit if the rule is not enough.

## Decision

`platform/pgtest` holds container start-up (`Start`, `Image`), the app role, migrations and the per-test database. `ledgertest` and `policytest` embed `*pgtest.DB` because they add methods to it; the other three alias it. `outboxtest` keeps its own container (non-default password, logical WAL, a network) and takes only `pgtest.Image`. The generated files (`gen/`, sqlc's `internal/db`, `*.gen.go`) stay committed and readable, and `.gitattributes` marks them `linguist-generated` so GitHub folds them in diffs; their `Code generated ... DO NOT EDIT.` header already tells agents not to edit them.

## Consequences

A new service adds one `pgtest.Config` and its own seeds, never a harness. Changing the Postgres image, the wait strategy or the role setup is one edit. The ledger keeps its 16-connection pools through `OwnerConns` and its own app pool. `platform` now imports testcontainers and goose in a non-test package (as `outboxtest` already did); the module already depends on both.

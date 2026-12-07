---
status: accepted
---

# Sub-accounts, not agents, in Drizzle's public contract

## Context

Decided by Denton, 2026-12-06, after a hands-on test of the running system. Drizzle calls its sub-wallets "agents": routes `/v1/accounts/{id}/agents` and `/v1/agents/{id}`, events `agent.created` and `agent.updated` on `drizzle.agent.v1`, the OAuth scope `agents`, the dashboard's Agents tab, `drizzlectl agent create`, and the stored fields `name`, `external_ref` and `created_by_client_id`.

In substance each one is a sub-account with a card and limits. Drizzle holds the money, makes the sub-wallets and enforces their rules; it knows nothing of Allowance's wallets, keys or seller rules. The word came from what Allowance needed (ADR 0051), so Drizzle appears to own agents when it does not. The agent is Allowance's.

## Considered Options

- **Relabel the docs and the dashboard only:** rejected. The contract (routes, events, scope) would still say agent.
- **Rename the public contract:** chosen. Routes, scope, events, dashboard and CLI all say sub-account.
- **Also drop `name` and `external_ref`:** rejected. `external_ref` is what makes creation idempotent after a lost reply (ADR 0043), and `name` labels the dashboard.

**Ledger posting types (`agent_allocate`, `agent_return`)**
- **Keep the stored names and translate at the API edge:** chosen. Ledger entries are append-only (INV-3), so no stored entry is rewritten.
- **Rename them:** rejected for now, for the same reason.

**`accounts-api`'s own tables and columns**
- **Rename by a goose migration:** chosen. The data is test data only, and `make down` resets it.

**The old names**
- **No aliases:** chosen. The project is unreleased; old routes and the old command are removed, not kept.

## Decision

- Term: `sub-account` in prose and URLs, `subaccount` in Go, proto and event names.
- Routes: `/v1/accounts/{id}/sub-accounts` and `/v1/sub-accounts/{id}`, with their allocations, returns, card and transactions.
- OAuth scope: `sub-accounts`.
- `external_ref` becomes `reference`, an opaque string that is still the idempotency key for create.
- Events: package `drizzle.subaccount.v1`, types `subaccount.created` and `subaccount.updated`; the generated code and `policy`'s consumer change with them.
- Dashboard tab "Sub-accounts"; `drizzlectl sub-account create`.
- Ledger posting types keep their stored names and are translated at the API edge. This holds unless the rename task's inventory of the ledger code shows it cannot; then a new ADR records the change.
- `accounts-api` renames its tables and columns by migration.
- No old route, scope or command is kept.
- The word "agent" stays where it means Allowance's agent.

This supersedes the names, not the reasoning, in ADRs 0031, 0032, 0042, 0043, 0044, 0051 and 0058. ADR 0027 is not superseded: its ledger posting types keep their names. Internal names (such as `policy`'s spender kind in ADR 0045) follow the rename task's inventory.

## Consequences

- A breaking change to the public contract. Allowance's adapter, link check and Connections page change with it, in the same sprint.
- The ledger's stored posting types still say agent; the API translates them.
- The interchange backlog item "agent rate" is reworded when that task is planned.

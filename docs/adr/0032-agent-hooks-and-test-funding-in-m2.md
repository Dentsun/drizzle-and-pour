---
status: accepted
---

# Agent hooks inside M2, and test-only funding

Decided by Denton, 2026-12-04. All the agent hooks the Allowance and shop3 projects need are built inside M2, in each service's first build, so there are no later migrations:

- `policy`: a spender kind `agent`, allowed merchants, an expiry time, and `usage_date` on reservations.
- `card-auth`: merchant fields (DE42, DE18 and the merchant name) passed to `policy`.
- `accounts-api`: a minimal real agent path (create, freeze and close an agent, publishing `agent.*` events), so the agent-rules scenario runs through the same path production uses.
- `network-sim`: the acquirer API with one-time payment tokens, as one of the last M2 steps.
- The OpenAPI contract for agents and API clients, also near the end.

The rest of the agent work (API clients, the closing job, the minimal dashboard) follows right after M2. Amended by ADR 0043: the closing job is built in M2 with the agent path.

**Test funding.** M2 tests put money on an account through a test-only helper under `test/` that calls the ledger's `adjustment` posting. No funding endpoint exists in any service until `treasury` (M4) and `bank-sim` (M6) provide the real paths. Amended by ADR 0056: operator funding through `drizzlectl`.

## Considered Options

- **Core first, agent hooks after M2:** the authorization scenarios pass sooner. But it means migrations and a second pass through every service. Rejected: the work is cheap now.
- **Agent creation as a test fixture publishing `agent.created`:** less code now, but the agent-rules scenario would not prove the real path, and the next step would redo the fixture. Rejected.
- **An admin funding endpoint on `accounts-api`:** convenient for demos, but it is a production money endpoint that M4 would have to remove or guard. Rejected.

## Consequences

M2 grows by about the agent-hook work. Allowance's card path can start once the OpenAPI contract and the acquirer API are merged.

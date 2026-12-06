---
status: accepted
---

# Operator funding through `drizzlectl`: an adjustment posting, not an endpoint

Decided by Denton, 2026-12-05 (sprint 2 planning). It amends ADR 0032, which allowed funding only through a test-only helper under `test/` until `treasury` (M4) and `bank-sim` (M6) exist.

## Context

Sprint 2 adds a command-line tool, `drizzlectl`, so a person can sign up, issue a card, tap and look at the balance by hand. Without money on an account none of that shows anything, and the combined demo with Allowance and Shop3 needs funded accounts too. The test helper is not reachable from outside the test tree, and the public API has no funding endpoint on purpose.

## Options considered

- **Keep funding test-only:** `drizzlectl` and the demos could not fund an account. Rejected.
- **An admin funding endpoint on `accounts-api`:** convenient, but a production money endpoint that M4 would have to remove or guard. Already rejected in ADR 0032 and still rejected.
- **Funding as an operator action in `drizzlectl`, over the ledger's internal gRPC:** the same `adjustment` posting the test helper already uses, moved into an exported package. No new public surface. Chosen.

## Decision

`drizzlectl fund` posts a ledger `adjustment`: debit `bank_cash`, credit the customer's account. The posting's reference carries a `reason` and an `authorized_by`, so every credit has a cause and an author. The ledger idempotency key is `fund:<key>`, and the caller must supply `--key`: the same key gives the same single posting (INV-5). The amount is parsed from text into integer cents; no floats (INV-1 keeps the posting balanced). The helper under `test/fund` moves to `apps/drizzlectl/fund` and the end-to-end harness uses it from there.

The public API still has no funding endpoint. `drizzlectl` talks to the ledger directly, as an operator would, and is not a customer path.

## Consequences

- Anyone who can reach the ledger's gRPC port can fund an account. That is acceptable for the local and demo stacks, which publish ports on `127.0.0.1` only, and wrong for any hosted setup.
- `bank_cash` is debited without a real bank behind it. Until `bank-sim` and `treasury` land, reconciliation has nothing outside to compare against, so INV-8 and INV-9 are not meaningful for funded demo money.
- `drizzlectl` depends on the ledger's proto and on the funding package, and nothing else from the services.

## Revisit when

`treasury` (M4) and `bank-sim` (M6) provide the real deposit path. Then `drizzlectl fund` should become a call into that path, or be restricted to development builds, in a new ADR that supersedes this one.

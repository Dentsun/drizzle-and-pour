---
status: accepted
---

# Shared proto package `drizzle.common.v1`

Decided by Denton, 2026-12-04. `Reason` (the decline and refusal codes) and `Money` move out of `drizzle.ledger.v1` into a new `drizzle.common.v1` package, in their own PR before any new service exists. `REASON_MERCHANT_NOT_ALLOWED` and `REASON_SPENDER_EXPIRED` are added in the same PR. The ledger imports the shared package; `policy` and `card-auth` import it too, so neither depends on the ledger's package.

Moving a message between packages is a breaking change under `buf breaking` with the `FILE` rule. Only the ledger uses these types today and nothing outside the repo consumes them, so the PR is reviewed as an intentional break. Waiting until `policy` exists would make it a break for a second service.

## Considered Options

- **Leave `Reason` and `Money` in the ledger package:** no churn. But `policy` and `card-auth` would import the ledger's types, which blurs the rule that a service depends only on `platform/`, `gen/` and its own code, and a later move is a worse break. Rejected.
- **Duplicate the enums per service:** no shared package, but reasons drift apart, and `card-auth` then translates between copies. Rejected.

## Consequences

The ledger's generated code, tests and README change with no behaviour change. `buf breaking` will report the move once; its CI step runs only on release pull requests, so the review notes it.

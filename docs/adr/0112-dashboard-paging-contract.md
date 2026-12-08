---
status: accepted
---

# Dashboard paging contract: keyset cursors on the list routes

## Context

Decided by Denton, 2026-12-07. The dashboard reads at most 200 rows per list and filters them in the page, so an account with more rows silently shows a partial list. The list routes of `accounts-api` (sub-accounts, transactions) have no server-side filter, search or cursor, and ledger `ListTransactions` has no date range (ADR 0041 orders lists newest first).

## Considered Options

1. Server-side filter, search, sort and a keyset cursor as additive query parameters on the `accounts-api` list routes, with a capped page size. Ledger `ListTransactions` gains an additive date range.
2. Keep the 200-row reads in the dashboard. Rejected: the status quo hides rows.
3. Dashboard-only endpoints. Rejected: a second list contract for the same data.

## Decision

Option 1. Cursors are keyset (the last row's sort key and ID), so a page is stable while rows are added, and the page size has a server-side maximum. Existing callers that send no new parameter get today's behaviour; Allowance and Shop3 use these routes and are checked before the change merges.

## Consequences

- The OpenAPI file and the ledger proto gain additive fields only; no response shape changes.
- Search is a filter on indexed columns, not full text.
- The accounts-api and ledger READMEs name the new parameters.

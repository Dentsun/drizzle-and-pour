---
status: accepted
---

# Balance summary: Available, Total and Pending from one server-side read

## Context

Denton decided the figures in the sprint 8 planning (2026-12-09); the shape of the ledger call was left to the implementer. The dashboard's Account page shows the main account's Available and a shelf of up to six sub-accounts, with a "set aside" figure that sums only the rows shown. A customer with money spread over many sub-accounts has no figure for everything they hold, or for how much of it has not cleared. The page cannot compute one: it sees one page of sub-accounts, and adding up per-account reads taken at different moments can give a total that never existed.

The three figures:

- **Available**: the main account's posted minus held, what can be spent now. It is not clamped and can be negative, as on the account.
- **Total**: the sum of the posted balances of the main account and every sub-account, everything the customer holds.
- **Pending**: the sum of active holds on the same accounts, the part of Total not cleared yet. Total minus Pending is what is spendable across all of them.

## Considered Options

1. **accounts-api calls `GetBalance` once per account and adds up.** Rejected: one call per sub-account, each in its own snapshot, so a sub-account allocation between two reads is counted twice or not at all.
2. **accounts-api sends the ledger the list of ledger account IDs it holds for the customer.** Workable, but accounts-api has to read every sub-account's ledger ID first, the request grows with the number of sub-accounts, and a sub-account the list misses drops out of Total silently.
3. **A ledger read RPC that finds the accounts by code prefix (chosen).** The ledger owns the codes: the main account is `customer:<id>` and each sub-account `customer:<id>:agent:<sub-account>` (the stored shape keeps the old name). One request with the main code, one SQL statement.

## Decision

Option 3. The ledger gets `SummarizeCustomer(account_code)`, which accepts only a main account code (`InvalidArgument` otherwise, `NotFound` with `ACCOUNT_NOT_FOUND` for an unknown one). One statement over `accounts` joined to `balances` returns the main account's stored balance, the sums of `posted_minor` and `held_minor` over the main account and its sub-accounts, and the number of sub-accounts, so every figure comes from one snapshot. Sums are `bigint` in Postgres, so an overflow is an error, never a wrapped number. Accounts in more than one currency are refused with `FailedPrecondition` rather than added together; today every account is USD.

Sub-accounts are matched as the byte range `[<code>:agent:, <code>:agent;)`, served by a new index on `code collate "C"` (migration 00005). Not `LIKE`: `_` and `%` are legal in a code and would match other customers' accounts. The `:agent:` separator keeps `customer:alice` from matching `customer:alicex`. The unique index on `code` uses the database collation, in which a range is not a prefix, so it cannot serve this query.

accounts-api serves `GET /v1/accounts/{id}/balance-summary` as `{currency, available_minor, total_minor, pending_minor, subaccount_count}`. It checks ownership as the other account routes do (another customer's account is the same 404 as an unknown one), then makes the one ledger call. The route is for a customer token only. A client token gets 403: no client needs it yet, and the guard denies by default.

`subaccount_count` is the number of sub-accounts the totals cover: every sub-account with a ledger account. Closed sub-accounts count, because they keep their ledger account and hold nothing after closing. This matches `counts.total` on the sub-account list, which counts closed ones too. A sub-account still being created has no ledger account yet and is not counted.

## Consequences

- The dashboard can show Total and Pending without adding up rows, and the figures always agree with each other. A test compares the summary with the per-account `GetBalance` replies over random allocations and holds (`TestProperty_SummaryEqualsSumOfBalances`).
- Total and Pending read the stored balances. There is no `as_of`; point-in-time totals would rebuild every account from entries, as `TrialBalance` does.
- The ledger has one more index on `accounts`, written once per account creation.
- The accounts-api contract gains one route and one schema, both additive; existing clients see no change.

---
status: accepted
---

# Operator adjustments, point-in-time balances and keyset paging

Three small additions to the ledger design (ADR 0017), taken from how the Movmint temp-ledger works in practice.

- **`adjustment` transaction type.** INV-3 says a mistake is corrected by a new transaction, but ADR 0017 had no type to post one. An `adjustment` carries balanced entries over any accounts, and `reference.reason` and `reference.authorized_by` must be non-empty or the post is refused with `INVALID_POSTING`. An optional `reverses` names the transaction being corrected and fills the unique `transactions.reverses` column. Debiting a customer account is allowed only within that customer's available funds, using the same conditional update as a hold, so only `clearing` and `ach_return` can ever overdraw a customer.
- **`as_of` on `GetBalance` and `TrialBalance`.** Balances rebuilt from the entries of transactions created at or before the given instant, so reconciliation can compare the ledger with the chain and the bank at one moment. Posted balances only: holds have no history, so `held_minor` is 0 in an `as_of` answer.
- **Keyset paging on `ListTransactions` and `ListHolds`.** Ascending by ID with a `limit` and a `page_token` that is the last ID seen. `uuidv7()` IDs are time-ordered, so the ID is a stable cursor and no offset scan is needed.

## Considered Options

- **A dedicated `reversal` type that mirrors the original entries:** stricter, but it needs a mirror check and handles only exact reversals. A correction is often partial or goes to a different account. Left as an upgrade (see the design doc, section 9).
- **Letting `adjustment` overdraw a customer like `clearing` does:** simpler, but a mistyped amount would silently make a customer negative with no network or bank event behind it. Rejected.
- **Offset paging, or a created-at cursor:** offset scans get slower with depth, and two rows can share a timestamp. Rejected.

## Consequences

`adjustment` is the one type that may touch any account, so it is the one an operator can misuse; its mandatory `reason` and `authorized_by` are the audit trail, and `reverses` links a correction to its subject. `PostTransactionRequest` gains an optional `reverses` field, allowed only on this type. A balance at an earlier time costs a scan of entries (an index on `transactions (created_at)` keeps it cheap enough for reconciliation, not for the hot path).

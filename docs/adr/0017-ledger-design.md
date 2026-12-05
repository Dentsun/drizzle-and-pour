---
status: accepted
---

# Ledger design

The ledger stores money as immutable entries plus one stored balance per account, in PostgreSQL. Full reasoning, schema and worked example are in `docs/ledger-design.md`. The decisions:

- **Entries:** a transaction is a set of entries, each with a direction (`D` or `C`) and a positive `bigint` amount in minor units. Balances are stored in the account's normal direction (asset and expense: debits minus credits; liability, revenue, equity: credits minus debits), so available funds are `posted_minor - held_minor`.
- **Balances:** the service updates them in the same database transaction as the entries, through one shared function. A replay (rebuild from entries and compare) runs as a property test and as a job every minute.
- **Enforced by the database:** a deferred constraint trigger on `transactions` and `entries` requires at least two entries and debits equal to credits at commit (INV-1); the service role has only `SELECT` and `INSERT` on the fact tables (INV-3), and tests connect as that role; the funds check and the hold are one conditional `UPDATE` (INV-4); a unique idempotency key on `transactions` and `hold_events` (INV-5); a status `CHECK` and `WHERE status = 'active'` on every hold transition (INV-6).
- **Posting rules:** a Go table says which account kinds each transaction type may debit and credit; callers send explicit entries and the ledger refuses misfits. Only `clearing` and `ach_return` debit a customer, and customer accounts may go negative that way (clearing and returns record money already owed). System accounts are seeded by the migration; `CreateAccount` accepts only `customer:<id>` codes.
- **Concurrency:** `READ COMMITTED`, with one lock order (holds before balances, ascending ID). `TrialBalance` and the replay run in `REPEATABLE READ, READ ONLY`.
- **IDs:** `uuidv7()` column defaults, which needs PostgreSQL 18 or later.

## Considered Options

- **A trigger that maintains balances, or no stored balance:** the first hides logic in the database, the second leaves no row to lock for the funds check. Rejected.
- **`SERIALIZABLE` writes:** every RPC would need a retry loop. Rejected.
- **A request fingerprint on idempotency keys, an entry-count seal, reject triggers on top of privileges, a hash chain, non-negative `CHECK`s on asset accounts, a `reversal` transaction type, a receivable account for overdrafts:** all sound, all left out of v1 as more than a personal project needs. The list and when to bring each back is in `docs/ledger-design.md`.

## Consequences

A key reused with a different request returns the first result silently. The table owner can still edit history (the service role cannot). Balances can drift if a code path skips the shared function; the replay detects it. Negative customer balances are common practice, not the only one. If the Postgres image is older than 18, the ledger falls back to a Go UUID library and this ADR is amended.

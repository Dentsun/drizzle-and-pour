---
status: accepted
---

# REST idempotency keys and the sign-up flow

Decided for M2 task 2.3. Every mutating REST call takes an `Idempotency-Key` (INV-5). `POST /v1/sessions` is not mutating: it accepts an `Idempotency-Key` and ignores it (it writes nothing, so a stored reply would only hold a token).

**The key table.** `idempotency_keys(key primary key, fingerprint, status_code, reply)` in the `accounts` database. A request claims its key with `insert ... on conflict do nothing` inside its own transaction and stores its reply in that same transaction. A concurrent duplicate blocks on the insert until the first transaction ends: after a commit it finds the stored reply and replays it (with an `Idempotent-Replayed: true` header); after a rollback it claims the key and does the work itself. Every query of the request runs on that transaction, never on a second pool connection, so a small pool cannot deadlock (the concurrent test uses a two-connection pool). The HTTP reply is written after the commit. Only 2xx replies are stored: a refusal rolls the transaction back, so the key stays free and a repeat is evaluated again.

**Scope and fingerprint.** Sign-up has no token yet, so the key is global, not per customer. The same key with the same email and password replays the reply; the same key with a different body is 409 `idempotency_conflict`. The fingerprint is an HMAC-SHA256 under a key derived from the JWT key, not a plain hash, because the body holds the password and a fast hash would sit next to the argon2id hash.

**Sign-up spans a ledger call and a database transaction.** Hash the password (before the transaction, so waiting for a hash slot holds no connection). Then, in one request transaction: claim the key; insert the customer (an existing email is 409 `email_taken` before the ledger is touched); call the ledger's `CreateAccount` with code `customer:<account id>`; insert the account row; store the reply; commit. The account ID is derived from the idempotency key (a version 5 UUID in a fixed namespace), not generated, so a retry after a failure between the ledger call and the commit names the same ledger account. The ledger's `CreateAccount` is keyed by code, so the retry returns the account the first attempt made instead of minting an orphan.

## Considered Options

- **A random account ID, ledger call first:** an orphan ledger account for every attempt that fails after the call. Rejected.
- **Commit a pending local row first, then call the ledger:** retry-safe, but adds a state, a recovery path and a status column for a flow that is already atomic here. Rejected.
- **Per-customer key scope:** right for authenticated routes later, impossible for sign-up. Later routes scope the key by customer; sign-up is the one global case.
- **Keep the transaction short by calling the ledger outside it:** the lock on the key would then not cover the ledger call, and two concurrent attempts could both call the ledger. Rejected; the ledger call carries a 3-second deadline, so a stalled ledger answers 503 `ledger_unavailable` and rolls the transaction back, and the pool is sized for the rest.

## Consequences

A ledger outage makes sign-up 503 `ledger_unavailable` and leaves nothing local. A sign-up holds one database connection for the length of the ledger call, not for the password hash: the hash runs before the transaction opens, so a replay wastes one hash but nothing waits for a hash slot while holding a connection or the key's row lock. Two clients that pick the same key for different sign-ups get a 409, so keys should be random. Old keys are never deleted (a demo-grade shortcut; add a sweep before real traffic). A sign-up for an email that exists answers 409 `email_taken`, which reveals that the email is registered; that is inherent to a sign-up that reports the conflict. The fingerprint key is derived from the JWT key, so rotating the JWT key turns a retry of an old sign-up key into 409 `idempotency_conflict`.

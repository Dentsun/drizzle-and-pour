---
status: accepted
---

# `network-sim` owns a database and holds synthetic card numbers

Decided by Denton, 2026-12-04. `network-sim` gets its own `network_sim` database (a Compose init entry, like the other services). It keeps the lifecycle ID sequence, authorizations, queued captures, idempotency replies, the business date and the payment tokens, so a crash does not lose a day's state.

`network-sim` must send real card numbers in the `0100`, so it stores synthetic card numbers in the clear, in this database only. This is a recorded exception to the rule that card numbers are never stored in the clear: the simulator plays the merchant and the network, which hold card numbers in real life, and the numbers are synthetic test data on a testnet. `card-auth`, `policy`, `accounts-api` and `pour` keep only HMACs of card numbers and the last four digits.

## Considered Options

- **Keep the state in memory or a file:** no database to run, but it loses crash safety, which the day-close crash scenario depends on. Rejected.
- **Hash the card numbers in the simulator too:** keeps the rule without an exception, but a hash cannot be turned back into a `0100`. Rejected.

## Consequences

The Compose Postgres init gains the database and its role. The rule's wording is updated where it is stated so the exception is visible.

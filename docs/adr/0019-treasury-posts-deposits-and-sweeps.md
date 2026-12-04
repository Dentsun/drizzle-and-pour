---
status: accepted
---

# Treasury posts deposits and sweeps to the ledger

`treasury` posts `deposit_usdc` and `sweep` by calling `PostTransaction`, with the keys `dep:<tx_hash>:<log_index>` and `sweep:<tx_hash>:<log_index>`, the same way it posts ramp transactions and `pour` posts clearing and settlement. The ledger consumes no Kafka events and has no `inbox` table. `treasury` still publishes `deposit.confirmed` and `sweep.confirmed` for other consumers such as the dashboard.

## Considered Options

- **The ledger consumes `deposit.confirmed` and `sweep.confirmed` through an inbox:** loosest coupling and Kafka buffers while the ledger is down. But it gives the ledger two ways to post and two idempotency mechanisms, needs Kafka to test fully, turns failures into retries and a dead-letter queue instead of an error to `treasury`, and the two events travel on different topics with no ordering between them. A sweep processed before its deposit would drive `deposit_usdc` negative until the deposit arrived. Rejected.

## Consequences

`treasury` retries the ledger itself and orders each deposit's posting before its sweep, and ledger downtime delays deposit credits. The ledger README no longer lists consumed events, and the treasury milestone plans these two postings.

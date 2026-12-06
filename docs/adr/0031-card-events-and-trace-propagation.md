---
status: accepted
---

# Self-contained card events and where a trace starts

Decided by Denton, 2026-12-04. Amended by [ADR 0049](0049-one-trace-test-load-generator-and-latency-gate.md): the test consumer lives in `test/e2e`.

**Self-contained events.** `card.created` carries the account ID and the ledger account ID itself, so `policy` never waits on `account.created` from another topic (Kafka does not order events across topics). A card issued for an agent publishes only `agent.*` events and never `card.created`, which keeps one spender per card number. Events may only be added to ([ADR 0022](0022-ledger-events-through-the-outbox.md)), so the extra fields cost nothing later.

**Trace start.** A trace starts in `card-auth`. The ISO 8583 message from `network-sim` has no field for a trace context, and none is invented. `card-auth`, `policy` and `accounts-api` set `traceparent` on their outbox rows (Debezium turns it into a Kafka header). The ledger leaves it empty, as [ADR 0022](0022-ledger-events-through-the-outbox.md) says. The one-trace check covers `card-auth`, `policy` and the ledger over gRPC, and a test consumer in `test/stack` reads the `traceparent` header of `card.authorized` to prove the event leg joins the trace. The dashboard, the real consumer, comes after M2.

## Considered Options

- **Park and retry in `policy`'s inbox until the account arrives:** minimal events, but retry state and a "parked forever" failure mode. Rejected.
- **A private ISO 8583 field carrying the trace, so it starts at `network-sim`:** a richer trace, but an invented field no real network has, honoured by two services. Rejected.

## Consequences

The platform helpers `Traceparent` and `ContextWithTraceparent` become the standard way for services to fill and read the header. The consumer's span is linked to the producer's trace through the header.

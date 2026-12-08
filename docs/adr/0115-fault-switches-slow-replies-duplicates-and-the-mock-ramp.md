---
status: accepted
---

# Fault switches: slow replies, duplicate messages and the mock ramp

## Context

Decided by Denton, 2026-12-07. The spec names fault switches for demonstrating failure handling. network-sim has a `Faults` object (ADR 0048) but no way to slow a reply or duplicate a message, and the mock ramp provider's delay and injected failure are not reachable from outside the treasury process.

## Considered Options

1. network-sim `Faults` gains `slow_replies_ms` and `duplicate_messages`, held as process state like the existing switches. The mock ramp provider's delay and injected failure become a treasury internal RPC that refuses unless the provider is the mock.
2. An environment variable for the ramp. Rejected: changing it needs a restart, which changes the scenario being shown.
3. A separate mock service. Rejected: another container for a switch.

## Decision

Option 1. Switches reset on restart. A duplicated message must give one hold and identical replies; a slow reply changes latency and never an outcome. The ramp RPC is a mutating endpoint and ships with the duplicate-request and concurrent-request tests. The body of `PUT /v1/faults` keeps replace semantics.

## Consequences

- With the real ramp provider the RPC answers a refusal, so it cannot be used against live money.
- Each switch is driven by a test, and `drizzlectl` can set it.
- The network-sim and treasury READMEs list the switches.

---
status: accepted
---

# Chain tests run on a private Anvil per test

## Context

Decided by Denton, 2026-12-06 (the planner's pick, confirmed). Treasury's hardest cases depend on the chain misbehaving: a reorg before 10 confirmations, a transaction stuck under a low fee, a crash between signing and submitting. A test must decide when blocks are mined and be able to undo them. Compose Anvil mines every second for everyone (ADR 0069), so a test cannot control it and tests sharing it see each other's blocks.

The signer's HSM tests already run in their own `hsmtest` container (ADR 0012).

## Considered Options

**Which Anvil a chain test uses**
- **A private Anvil per test, started by testcontainers from the pinned Foundry image, with mining controlled over RPC:** chosen. Each test owns its chain: it can stop automine, mine on demand, reorg, snapshot and revert, and set the base fee.
- **The shared Compose Anvil:** rejected. Its timed blocks make reorg and stuck-transaction tests racy, and tests leak state into each other.

**How the token reaches each Anvil**
- **Compile once per test binary and deploy the bytecode by transaction into each Anvil:** chosen. Compilation is slow and the same for every test; a deploy is one transaction.
- **Run `forge script` per test:** rejected. It runs the compiler in every test.

## Decision

- `platform/anviltest` starts a private Anvil per test with testcontainers-go and the pinned Foundry image, and exposes the RPC controls: `evm_setAutomine`, `evm_mine`, `anvil_reorg`, snapshots and the base fee.
- The token is compiled once per test binary; its bytecode is deployed by transaction into each test's Anvil.
- Signer HSM tests stay in the `hsmtest` container.
- Signer image verification on arm64 is parked until M7.

## Consequences

- Chain tests need Docker, like the Postgres tests (`platform/pgtest`).
- Each test pays an Anvil start (a second or two); tests can run in parallel because their chains are separate.

## Revisit when

M7 checks the signer image on arm64.

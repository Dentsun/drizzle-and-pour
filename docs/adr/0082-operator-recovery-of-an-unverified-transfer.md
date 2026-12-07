---
status: accepted
---

# Operator recovery of an unverified transfer

## Context

Decided by Denton, 2026-12-07: an operator resolves an unverified transfer after checking the chain. The steps below are the planner's detail, approved with the sprint plan on the same day. Extends ADR 0073 (nonce cancel) and ADR 0076 (operator actions on pour's ops gRPC).

An unverified transfer may still mine. The timeout and the attempt cap only mean that treasury cannot see a confirmation. A replacement sent under a new nonce could pay the same settlement twice. Only the nonce can make the original and a replacement mutually exclusive, because one nonce is used once. So recovery has to act on the nonce, not on the database row.

## Considered Options

- **Mark the transfer `failed` by hand in the database:** rejected. It records no chain evidence, and a retry would then pay the day again while the original may still mine.
- **A background watcher that cancels after a fixed time:** rejected. It makes a payment decision with no person in the loop, and a late original is only found by someone checking the chain.
- **An operator action, `ResolveUnverified`, on pour's ops gRPC, which calls treasury's `CancelUnverified` (chosen).** Treasury checks each stored hash itself, then either confirms the transfer or cancels its nonce.

## Decision

- `ResolveUnverified` on pour's ops gRPC calls treasury's internal `CancelUnverified` for the batch's current intent.
- Treasury checks every hash stored for the transfer:
  - a hash mined with the expected log and 10 confirmations makes the transfer `confirmed`; the day continues and no new transfer is sent;
  - if no hash is mined and the nonce is still free, treasury sends a zero-value self-transfer on the same nonce with key `cancel:<intent_key>`; the transfer becomes `cancelled` with `transfer.failed` and reason `cancelled_by_operator` once the cancel confirms;
  - a hash still pending, or mined with fewer than 10 confirmations, refuses the action with `FAILED_PRECONDITION`.
- If the original mines while a cancel is in flight, both share one nonce, so only one can mine. The receipt check decides the outcome, and the original's result stands.
- The operator's request key is `resolve-unverified:<date>:<note hash>`. The note is entered with the action, and its hash is part of the key.
- There is no background watcher. No path skips or reuses a nonce.
- After `ResolveUnverified` succeeds, the resumed day waits for the transfer to reach a terminal state. A `cancelled` result blocks the day with `transfer_cancelled`, and the operator then runs `RetrySettlement` (ADR 0081).

## Consequences

- Resolving a transfer costs one zero-value transaction's gas, paid by treasury.
- A pending hash stops the action. The operator waits and tries again; nothing is guessed.
- Treasury's own key, `cancel:<intent_key>`, means a second call sends no second cancel.
- Both `ResolveUnverified` and `CancelUnverified` have duplicate and concurrent tests.

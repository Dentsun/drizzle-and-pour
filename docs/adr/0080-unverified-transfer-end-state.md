---
status: accepted
---

# Unverified transfer end state

## Context

Decided by Denton, 2026-12-07. Extends ADR 0073 with a new terminal state.

A transfer from `treasury` can end in a state that treasury cannot classify from the chain. Sprint 3 left three gaps. A receipt with a bad or foreign `Transfer` log is non-retryable, so the workflow returned without a terminal event and the row stayed `submitted`. The wait for a confirmation had no timeout, and the re-sign loop had no cap. A refusal on a later attempt or on a cancel also left the row `submitted`. Pour's wait for the transfer polled forever, so the day never blocked and never said why.

A transfer whose outcome cannot be checked has to stop the day in the open. An event says what happened, recon records it, and an operator decides what to do.

## Considered Options

- **Leave the transfer `submitted` and alert on its age:** rejected. The day still waits with no classification, and an alert does not say whether the transfer can still mine.
- **Reuse `failed` for an unverifiable transfer:** rejected. `failed` means the chain reverted the transaction, and a retry is safe only after that (ADR 0081). Reusing `failed` would allow a retry while the original could still confirm.
- **A new terminal status, `unverified`, with `transfer.failed` carrying `reason: unverified` (chosen):** the state is explicit, the event is the one consumers already read, and only an operator can leave the state (ADR 0082).
- **Cancel automatically when the wait times out:** rejected. A cancel is only safe once the original is known not to mine, and that needs a chain check and a decision by a person.

## Decision

- A transfer ends in one of four states: `confirmed`, `failed` (reverted), `cancelled` (refused, or cancelled by an operator) or `unverified`.
- A transfer becomes `unverified` when any of these holds:
  - the receipt's `Transfer` log does not match the intended recipient and amount;
  - the receipt's transaction is not from treasury;
  - no confirmation arrives within `DRIZZLE_TREASURY_CONFIRM_TIMEOUT` (default 30 minutes);
  - the attempt count reaches `DRIZZLE_TREASURY_MAX_ATTEMPTS` (default 5);
  - the signer refuses an attempt after the first;
  - the signer refuses a cancel.
- Treasury writes the status and publishes `transfer.failed` with `reason: unverified` in the same database transaction.
- Recon opens an exception for that event, with the reason in its detail. Pour blocks the day with the reason `transfer_unverified`.
- A transfer never leaves `submitted` without an event.
- A refusal on the first attempt of a settlement keeps the existing behaviour: the nonce is cancelled, and the transfer ends `cancelled` with `transfer.failed` and reason `refused`.

## Consequences

- `unverified` has no automatic exit. The day stays blocked until the operator path in ADR 0082 resolves the transfer.
- Transfers from the same treasury address queue behind an unverified transfer's nonce until that nonce is used, so the operator path is the only way forward.
- The event gains a reason value. Consumers that read only the event type keep working.
- The timeout and the attempt cap are configuration, so a slow network can be given more time without a code change.

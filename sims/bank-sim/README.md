# bank-sim

Simulator, outside Drizzle. Milestone M6.

## Job

Plays Drizzle's bank. Holds one account for Drizzle.

## Interfaces

- **Serves:** HTTP: inbound transfer (sends the ACH webhook with retries), return, debit for a ramp order, daily statement, fault switches.
- **Calls:** `accounts-api` webhook.
- **Events:** None.

## Data

Its own ledger of Drizzle's bank account.

## Failure modes

- Webhook retries are expected; Drizzle dedupes them.
- Debits are idempotent on the `Idempotency-Key` header.

## Layout

- `cmd/bank-sim/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.

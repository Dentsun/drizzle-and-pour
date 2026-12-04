# network-sim

Simulator, outside Drizzle. Milestones M2, M3, M5.

## Job

Plays merchant, acquirer and card network. Talks to Drizzle only as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet.

## Interfaces

- **Serves:** HTTP control API: authorizations, reversals, named scenarios, day close, clearing files, settlement advice, settlement status, fault switches, load generator.
- **Calls:** `card-auth` over ISO 8583; the chain (watches its settlement wallet).
- **Events:** None. It is not part of Drizzle's event bus.

## Data

Its own state only. Owns the business date, assigns lifecycle IDs (DE62) and computes interchange.

## Failure modes

- Fault switches: slow replies, duplicate messages, bad clearing totals, advice mismatch.

## Layout

- `cmd/network-sim/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.

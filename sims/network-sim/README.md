# network-sim

Simulator, outside Drizzle. Milestones M2, M3, M5.

## Job

Plays merchant, acquirer and card network. Talks to Drizzle only as a real network would: ISO 8583, a clearing file, a settlement advice and an on-chain wallet.

## Interfaces

- **Serves:** HTTP control API: authorizations, reversals, named scenarios, day close, clearing files, settlement advice, settlement status, fault switches, load generator.
- **Serves (acquirer API):** payment tokens, authorizations, reversals, captures and refunds for outside merchants such as Shop3. The contract is `api/acquirer.openapi.yaml` ([ADR 0035](../../docs/adr/0035-acquirer-api-contract-first.md), [ADR 0038](../../docs/adr/0038-acquirer-api-conventions-and-contract-checks.md)). Tokens, authorizations and reversals are served from M2; captures and refunds from M3. Each operation's `x-served-from` says which.
- **Calls:** `card-auth` over ISO 8583; the chain (watches its settlement wallet).
- **Events:** None. It is not part of Drizzle's event bus.

## Data

Its own state only. Owns the business date, assigns lifecycle IDs (DE62) and computes interchange.

## Failure modes

- Fault switches: slow replies, duplicate messages, bad clearing totals, advice mismatch.

## Layout

- `api/`: the acquirer API contract. Checked by `test/contracts` and `make check-contracts`.
- `cmd/network-sim/`: the binary's entry point.
- `internal/`: code private to this component. Nothing outside this folder can import it.

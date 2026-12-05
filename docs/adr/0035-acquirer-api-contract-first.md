---
status: accepted
---

# The acquirer API contract is written first

Picked by Claude on Denton's delegation ("pickforme"), confirmed by Denton, 2026-12-04.

`network-sim`'s acquirer API lets an outside merchant charge a card without seeing the card number. The payer swaps the card for a one-time payment token. The merchant then authorizes the token and later reverses, captures or refunds the charge. Shop3 builds a built-in mock acquirer that serves the same API, and Allowance calls its payment-token endpoint. Both need the contract early. Drizzle's handlers come in the last authorization task, and captures and refunds come with clearing.

`sims/network-sim/api/acquirer.openapi.yaml` lands first, as a contract-only pull request off `dev`, before the authorization handlers. It defines all five operations: payment tokens, authorizations, reversals, captures and refunds. Each operation's description says which milestone serves it in `network-sim`: authorization for the first three, clearing for captures and refunds. Shop3 keeps a copy. The contract test that checks replies against the file runs on both sides. It skips the operations `network-sim` does not serve yet. A change to the contract starts here and is then copied to Shop3.

## Considered Options

- **Contract-only pull request in this repo first (chosen).** Drizzle stays the owner of the contract it serves, and Shop3 can build its mock against the real file from its first acquirer task.
- **Shop3 drafts the contract and Drizzle adopts it.** No wait for Drizzle, but the owner of the interface becomes unclear, and the first draft would be written without the authorization design at hand. Rejected.
- **Shop3 builds its mock without the file and adopts it later.** No coordination now, but the mock and its contract test would be redone when the file arrives. Rejected.

## Consequences

- The handler task implements against an existing contract. If it has to change the contract, that change is an ordinary pull request here plus a copy into Shop3, and the contract test on both sides shows any drift.
- No `cmd/` or handler code arrives with the contract (no placeholder binaries, ADR 0006). Generated Go types come with the handlers.
- Captures and refunds are specified before `network-sim` can serve them. Shop3's mock serves all five from the start.

---
status: accepted
---

# The mock token: a Foundry project, and a hand-written ABI in Go

## Context

Decided by Denton, 2026-12-06 (the planner's pick, confirmed). ADR 0069 puts a mock USDC on Anvil for development and CI. Drizzle has no Solidity yet. Allowance already has `MockUSDC.sol` (byte-identical to Shop3's), built with Foundry, forge-std as a git submodule and solc 0.8.39, and deployed by a forge script. Four Drizzle components call the token: `signer` (to decode what it signs), `treasury`, `network-sim` and `drizzlectl` (to mint). They need only a few calls: `transfer`, `transferWithAuthorization`, `balanceOf`, `mint` and the `Transfer` event.

go-ethereum is already a dependency (ADR 0007).

## Considered Options

**Where the token comes from**
- **Copy Allowance's `MockUSDC.sol` unchanged into a `contracts/` Foundry project:** chosen. The three repos run the same token, which already has EIP-3009, and Drizzle's own suites never depend on another repo.
- **Use Allowance's deployment:** rejected. Drizzle's tests would need Allowance's chain and its addresses (Allowance's ADR on two local chains keeps them apart).

**How Go calls it**
- **A small hand-written ABI in `platform/usdc`, shared by the four callers:** chosen. It is the sibling repos' pattern, a handful of methods, and no generator in the build.
- **Generated bindings with `abigen`:** rejected. A code generator and a large generated file for five calls.

**How it is deployed**
- **`forge script` in the pinned Foundry image, run by Compose:** chosen. The same image runs Anvil, so the deploy adds no tool, and the first deployment from Anvil account 0 gets a fixed address.
- **Deploy from Go at stack start:** rejected. Every stack starter would carry deploy code.

## Decision

- `contracts/` is a Foundry project. `MockUSDC.sol` is copied from Allowance unchanged; forge-std is a git submodule at the commit Allowance pins; solc is pinned to 0.8.39.
- Compose deploys the token with `forge script` in the pinned Foundry image (v1.10.1). The default `DRIZZLE_USDC_ADDRESS` is that first deployment's address.
- `platform/usdc` holds the hand-written ABI for the calls and event Drizzle uses, plus the unit conversions (`BaseFromCents`, `SplitBase`). `signer`, `treasury`, `network-sim` and `drizzlectl` share it.
- New dependencies: the Foundry project, the forge-std submodule and the solc 0.8.39 pin.

## Consequences

- A clone needs `git submodule update --init` before building the contracts.
- A change to Allowance's token is not picked up automatically; the copy is updated on purpose, and only unchanged.
- Adding a token call means adding it to the hand-written ABI and its test.

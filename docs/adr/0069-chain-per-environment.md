---
status: accepted
---

# Chain per environment: Anvil and a mock token locally, Base Sepolia by hand

## Context

Decided by Denton, 2026-12-06, for M4 and M5. From M4, USDC moves on a chain: deposits arrive, sweeps and the daily settlement transfer go out, and recon reads balances. Tests need a chain that is fast, deterministic and free. Base Sepolia is the real testnet, but Circle's faucet gives 20 USDC per 2 hours, blocks come every 2 seconds, and nothing on it can be reset.

Anvil is already in `compose.chain.yml` (chain 31337, automine). With automine, a block is mined only when a transaction arrives, so a deposit waiting for 10 confirmations never gets them on a quiet stack. `network-sim`'s defaults (chain 84532, Anvil account 4 as its settlement address) fit neither chain.

## Considered Options

**Which chain each environment uses**
- **Anvil plus a mock token for development and CI; Base Sepolia with Circle's USDC only in a by-hand session:** chosen. Tests are deterministic and need no faucet; the real token and network are still exercised once, by a person.
- **Base Sepolia everywhere:** rejected. The faucet limit and the block time make suites slow and flaky, and a run cannot be reset.

**How Compose Anvil mines**
- **A block every second:** chosen. Confirmations arrive without traffic, and 10 of them take about 10 seconds.
- **Automine, as today:** rejected. A deposit with no transaction after it never reaches 10 confirmations.

**`network-sim`'s defaults**
- **Chain 31337, the local token, Anvil account 4 as the settlement address:** chosen. The stack works with no settings; the testnet session sets a fresh settlement address by env.
- **Keep chain 84532 as the default:** rejected. Every local run would need overrides.

## Decision

- Development and CI run on Anvil with `MockUSDC` (ADR 0070). Base Sepolia with Circle's USDC is used only in the hands-on testnet session, never in CI.
- Compose Anvil mines a block every second.
- `network-sim` defaults to chain 31337 and the local token address, with Anvil account 4 as its settlement address. The testnet session sets a fresh settlement address, chain ID, RPC URL and token address by env.
- Drizzle services share `DRIZZLE_CHAIN_ID` (default 31337), `DRIZZLE_CHAIN_RPC_URL` (default `http://127.0.0.1:8545`) and `DRIZZLE_USDC_ADDRESS` (default: the first deployment from Anvil account 0). Testnet values live in a local env file and are never committed.

## Consequences

- Every chain path is tested against a token we deploy ourselves, so a difference in Circle's token (for example its EIP-712 name and version) shows up only in the testnet session. That session checks them first.
- A full stack spends a block per second on Anvil even when idle; it costs nothing measurable.
- Tests that need exact control of mining (reorgs, stuck transactions) do not use Compose Anvil; see ADR 0071.

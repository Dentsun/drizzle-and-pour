---
status: accepted
---

# Deposits: one address per customer, a gasless sweep, and the dust they leave

## Context

Decided by Denton, 2026-12-06. M4 lets a customer fund an account from a wallet. Drizzle must know whose deposit a transfer is, credit it exactly once, and move the money into treasury. The ledger counts USD cents (`int64`); USDC has 6 decimals, so one cent is 10,000 base units and a deposit can carry a remainder smaller than a cent. Recon must still find the ledger equal to the chain (INV-9).

Customer deposit keys never hold ETH, so they cannot pay gas for a normal transfer. The token supports EIP-3009 `transferWithAuthorization`: the holder signs, anyone submits.

## Considered Options

**How a deposit is attributed**
- **One deposit address per customer, with its own HSM key, swept to treasury:** chosen. It is how custodial platforms attribute deposits, and the sender needs no link to the account.
- **One treasury address, deposits matched to a linked sender wallet:** rejected. A transfer from an unlinked wallet has no owner, and one wallet cannot fund two accounts.

**How the deposit reaches treasury**
- **A gasless EIP-3009 sweep: the deposit key signs, treasury submits and pays the gas:** chosen. Deposit addresses never need ETH.
- **Send ETH to each deposit address, then a normal transfer:** rejected. Two transactions per deposit, and ETH left behind on every address.

**What happens to the sub-cent remainder**
- **Credit whole cents; keep the remainder (`dust_base`) on the deposit row, and recon counts it:** chosen. The ledger stays in cents and INV-9 stays exact in base units.
- **Drop or round the remainder:** rejected. The chain would hold money the books do not explain.
- **Keep the ledger in base units:** rejected. Every service counts in cents.

**What an inbound transfer to treasury is**
- **Classify by sender: a deposit address is a sweep, a capital source is `capital`, anyone else is `suspense_in`:** chosen. Each transfer is posted once, by one poster.

## Decision

- Each customer gets one deposit address and one HSM key (label `dep:<account_id>`). The sweep is a gasless `transferWithAuthorization` to treasury; its authorization nonce is `keccak256(intent key)`, and treasury pays the gas.
- Credits are whole cents. The remainder in base units (`dust_base`) stays on the deposit row, and recon counts it. A deposit under one cent is neither posted (the ledger refuses zero) nor swept; its status is `dust`.
- Inbound transfers to treasury are classified by sender: a deposit address (sweep), a capital source (`capital`; the zero address locally, so a mint is a top-up) or anyone else (`suspense_in`).
- `deposit_addresses` stores the ledger account code, because postings name accounts by code.
- The public deposit-address endpoint waits for M6, with the account-mode rule. Until then `drizzlectl deposit-address` asks `treasury` directly.

## Consequences

- Dust accumulates on deposit addresses and is never swept; recon's asset check includes it.
- A sweep posts only after its deposit's posting, so the deposit asset account never goes negative.
- A top-up is posted once, by treasury's scanner; `drizzlectl` only mints.
- A customer cannot see a deposit address through the public API until M6.

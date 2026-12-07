---
status: accepted
---

# Recon without the bank leg

## Context

Decided by Denton, 2026-12-06. `recon` arrives in M5. It must show that the ledger's assets equal the outside world, or that an exception explains the gap (INV-9). In M5 the outside world is the chain and the network's settlement advice; the bank and `bank-sim` come in M6.

ADR 0061 left exceptions as a record field and an event, and said `recon` builds its own table from the events in M5. `treasury` is the only chain client, so `recon` reads the chain through it.

## Considered Options

**What M5 recon matches**
- **Ledger, chain and network advice now; the bank leg with `bank-sim` in M6:** chosen. Every match M5 can check against something real is checked.
- **Wait for `bank-sim` and build recon whole in M6:** rejected. The interview-ready point at the end of M5 would have no reconciliation.

**How assets are compared**
- **In base units, at one block height, with dust and in-flight items:** chosen. `(treasury_usdc + deposit_usdc) * 10_000 + dust` is exact; comparing at the newest block with 10 confirmations avoids a moving target; items still in flight are listed as pending, not as breaks.
- **In cents:** rejected. Dust would be a permanent unexplained difference.

**Where exceptions from other services go**
- **They reach `recon` as events (`clearing.exception`, `settlement.exception`, `transfer.failed`), and `recon` owns the exceptions table:** chosen. One queue to work, and no service writes another's database. This extends ADR 0061.

## Decision

- `recon` matches clearing records with ledger transactions, each batch with its transfer, each batch with the advice, and ledger assets with chain balances.
- Assets are compared in base units: `(treasury_usdc + deposit_usdc) * 10_000 + dust`, at one block height (the newest with 10 confirmations), with in-flight items listed as pending.
- `recon` reads the chain only through `treasury.GetOnChainBalances` and has no RPC URL.
- `recon` owns the exceptions table, filled by its own checks and by `clearing.exception`, `settlement.exception` and `transfer.failed` events.
- The bank leg and INV-8 come with `bank-sim` in M6.

## Consequences

- Until M6, INV-8 (customer liabilities backed by USDC plus bank funds) has no runtime check.
- A run is keyed `recon:<date>`; repeating it gives the same result.

## Revisit when

M6 adds `bank-sim`, the bank leg and INV-8.

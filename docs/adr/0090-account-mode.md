---
status: accepted
---

# Account mode

## Context

Decided in the sprint-4 plan, approved by Denton on 2026-12-07. Builds on ADR 0072 (deposit addresses).

A customer can see the account in one of two modes: `usd`, where the customer sees dollars only, or `usdc_visible`, where the customer also sees the USDC deposit address. In `usd` mode, no route, field or page may reveal an address, a transaction hash or the word USDC. Setting the mode is a customer's choice.

## Considered Options

- **Set the mode with `PATCH` by the customer only (chosen).** An API client's token is refused with 403, because the mode is not a client-level setting.
- **Let API clients set the mode:** rejected. The mode is the customer's choice about how they see their money.
- **The deposit-address route returns 404 `not_found` in `usd` mode (chosen).** A page cannot tell that a crypto account exists.
- **The deposit-address route returns 403 in `usd` mode:** rejected. A 403 says the resource exists and is refused, which reveals the crypto mode.
- **`overdrawn` as an additive boolean derived from available balance (chosen).** It is computed from `available_minor < 0`, with no stored flag, and no other field changes shape.
- **`overdrawn` as a stored flag with a recon exception:** rejected for now. Raising an exception is a later decision; this sprint records the flag only.

## Decision

- `PATCH /v1/accounts/{id}` sets `usd` or `usdc_visible`. It accepts a customer token only.
- `GET /v1/accounts/{id}/deposit-address` answers 200 in `usdc_visible` and 404 `not_found` in `usd`.
- The account read gains `overdrawn`, true when `available_minor` is below zero. No other field changes shape.
- A negative available balance is possible after an ACH return. The ledger may overdraw on an ACH return, as it already may on clearing.
- In `usd` mode, the dashboard and the API show no address, no transaction hash and no USDC wording.

## Consequences

- Allowance's reads must accept a negative available balance and the new field. The change is additive.
- Recon raises no exception for an overdrawn account in this sprint. The flag is visible on the read and in the event.
- The no-crypto rule is tested in the dashboard, not only in the API.
- `PATCH` is a mutating endpoint, so it has duplicate and concurrent tests. Setting the mode it already has is a no-op.

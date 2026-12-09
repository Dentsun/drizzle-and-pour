---
status: accepted
---

# Ops timeline reads: lifecycle filters on pour and recon

## Context

Decided by Denton, 2026-12-07. The ops view shows a payment's life from tap to settlement, but the dashboard's `payment_timeline` stops at the card events. The later stages (clearing, settlement, reconciliation) live in `pour` and `recon`, and a service reads only its own database.

## Considered Options

1. `pour` gains a lifecycle filter on `ListClearingRecords`. `recon` gains a lifecycle filter on `ListExceptions` and on `GetRun` for a business date. The dashboard joins them with its `payment_timeline` into five stages. The reads sit behind the ops authentication of ADR 0104, and nothing writes.
2. The dashboard consumes events into stage tables. Rejected: a second copy of state that can drift from the services' own.
3. The dashboard reads the `pour` and `recon` databases. Rejected: it breaks the own-database rule.

## Decision

Option 1. The filters are additive request fields, so existing callers are unchanged.

## Consequences

- No new storage; the timeline is as fresh as the services' own data.
- A payment with no clearing record yet shows the earlier stages and the later ones as pending, not as missing.
- Each service README names the new filter.

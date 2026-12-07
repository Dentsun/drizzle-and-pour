---
status: accepted, amended by 0098 (timeline source, exception resolve without a confirm step, click memory)
---

# Ops view and dashboard basic auth

## Context

Decided in the sprint-4 plan, approved by Denton on 2026-12-07. Builds on ADR 0076 (operator actions on pour and recon's ops gRPC).

The ops pages show the trial balance, holds, settlement batches and exceptions, and they act on money: resume a day, retry a settlement, resolve an unverified transfer, resolve an exception. The pages must not be open on a hosted demo. The ops gRPC of pour and recon is never public; Compose publishes it on the loopback only.

## Considered Options

- **Basic auth at the ingress only:** rejected. Compose has no ingress, so local and hosted would behave differently.
- **Basic auth in the dashboard, enabled by configuration (chosen).** An empty setting means open, which is the local default.
- **Operator actions on the public REST API:** rejected by ADR 0076. The public API stays a cardholder API.
- **A random key per click:** rejected. A double click would then be two effects.
- **A key derived from the batch's state (chosen):** `ops:<action>:<date>:<batch updated_at>`. A double click gives the same key, and a click after the batch has changed gets a new key.

## Decision

- The ops pages are `/ops/timeline`, `/ops/money`, `/ops/exceptions` and `/ops/days`. They read ledger, pour and recon over gRPC. The timeline reads the dashboard's own table.
- Basic auth covers every `/ops` route when `DRIZZLE_DASHBOARD_OPS_AUTH` is set, in the form `user:password`. The comparison is constant-time. A failure returns 401 with a challenge.
- The four actions are `ResumeDay`, `RetrySettlement`, `ResolveUnverified` and `ResolveException`. Each is a POST form with an in-page confirm step. No browser dialog is used.
- Exception notes are escaped by the template engine. The ops pages never show a card number, a PIN or a secret.

## Consequences

- A hosted demo must set `DRIZZLE_DASHBOARD_OPS_AUTH`. If it is empty, the ops pages are open.
- The credential comes from the environment or a Secret, never from a manifest.
- Each click's key depends on the batch's `updated_at`, so the page must send the value it read when it rendered.

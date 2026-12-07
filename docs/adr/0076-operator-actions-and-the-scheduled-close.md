---
status: accepted
---

# Operator actions and the scheduled close

## Context

Decided by Denton, 2026-12-06. From M5 a day close can block (ADR 0074) and recon opens exceptions (ADR 0075), so an operator needs to resume a day and resolve an exception. Today a day closes only on demand, through `drizzlectl close-day` (ADR 0067). A real network closes on a cutoff, so the close should also be able to run on a schedule, without making demos wait for one.

## Considered Options

**Where operator actions live**
- **On the ops gRPC of `pour` and `recon`, called by `drizzlectl`:** chosen. The public REST API stays a cardholder API, and the CLI needs no new service.
- **Ops endpoints on `accounts-api`:** rejected. The cardholder API would carry operator actions it has to forward to services it does not own.

**What `ResumeDay` does**
- **Re-run the blocked step's checks:** chosen. If the cause is fixed, the close moves on; if not, it blocks again.
- **Force the blocked step through:** rejected. A resume would be able to pay a settlement the checks refused.

**How the day closes**
- **On demand, plus a Temporal schedule that is off by default:** chosen. Demos and tests close a day when they want; a deployment can turn the schedule on.
- **Wall-clock midnight UTC only:** rejected. `network-sim` owns the business date (ADR 0059), and demos would wait a day.

## Decision

- `ResumeDay` (on `pour`) and `ResolveException` (on `recon`) sit on ops gRPC, called by `drizzlectl`.
- `ResumeDay` re-runs the blocked step's checks; it never forces a payment.
- A Temporal schedule runs `ScheduledClose`: it cuts the day at `network-sim`, then runs `DailyClose`. It is off unless `DRIZZLE_POUR_CLOSE_SCHEDULE` is set.

## Consequences

- An operator works blocked days and exceptions from the terminal; the dashboard's ops view is M7.
- Ops gRPC is published to `127.0.0.1` only, like every service port; putting it behind basic auth for a hosted demo comes with M7.

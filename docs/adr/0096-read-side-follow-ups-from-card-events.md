---
status: accepted
---

# Read-side follow-ups from card events

## Context

Decided in the sprint-4 plan, approved by Denton on 2026-12-07. Builds on ADR 0077 (sub-account names) and ADR 0044 (the inbox).

The dashboard's sub-account view needs the card's last four digits, the time the sub-account was last used, a seven-day transaction count, and merchant names on transactions. The first two come from accounts-api's own tables. The rest come from card events, because merchant names are not in the ledger. A service reads only its own database, and services talk by gRPC or events, so the dashboard cannot read another service's tables for these values.

## Considered Options

- **Read the display name and card summary from accounts-api's own tables, and fill activity from card events (chosen).**
- **Call policy and the ledger from the dashboard on each page:** rejected. It crosses service boundaries and repeats the lookups on every page load.
- **Poll the ledger for each sub-account:** rejected. It is slower, and each poll adds load to the ledger.
- **Carry the merchant name on the existing `card.authorized` event (chosen).** If the event does not carry a merchant name, it gains one as an additive field. A separate lookup call is rejected for the same boundary reason.

## Decision

- Accounts-api stores `customers.display_name`: optional, 1 to 100 characters, trimmed. The top bar falls back to the email address when it is empty.
- The sub-account card summary (last four digits and status) is read from accounts-api's own `cards` table in the same query. The card number is never read.
- A consumer of card events, built on `platform/inbox`, writes two tables:
  - `subaccount_activity`, a count per sub-account per UTC day, with the last-used time;
  - `transaction_labels`, the merchant name for each lifecycle ID.
  Each event is applied once; the inbox row is keyed by event ID.
- The seven-day count is the sum over the last seven UTC days.
- A transaction whose merchant name is missing shows the posting type's title, as it does today.

## Consequences

- A redelivered card event adds nothing twice.
- Labels lag the ledger by however long the event takes to arrive.
- Consumers of `card.authorized` must ignore unknown fields, since the merchant name is additive.
- Accounts-api now consumes card events, so its consumer lag needs watching.

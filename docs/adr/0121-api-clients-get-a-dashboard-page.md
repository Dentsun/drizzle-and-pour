---
status: accepted
---

# API clients get a dashboard page

## Context

Decided by Claude on 2026-12-08 under Denton's standing grant for the sprint 7 click-through ("you can pick any decisions"), for GitHub issue 112 ("Connect"). A customer signs up on the dashboard, then goes to Allowance, whose Connections page asks for the ID and secret of an API client with the sub-accounts scope. No dashboard page creates one, so today it works only over REST. accounts-api already has `POST /v1/api-clients` (customer token, Idempotency-Key required, the secret only in the 201 reply), `GET /v1/api-clients` and `DELETE /v1/api-clients/{id}`.

## Considered Options

1. **A dedicated "API clients" page in the top nav (chosen).** It lists the clients, creates one and revokes one. The page has a place to show a secret once, and the nav entry is where a customer looks for credentials.
2. **A panel on the Account page.** Rejected: the Account page polls every 2 seconds and swaps parts of itself, which would swap the secret away; a panel kept outside the poll is one more special case on the busiest page, and a list of clients does not belong with balances.
3. **A "Connect Allowance" wizard.** Rejected: it would tie the dashboard to one consumer of the API, and the flow ends in Allowance's page anyway. The page serves any client of the sub-account API, Allowance first.

## Decision

Option 1. `GET /api-clients` lists the customer's clients (name, ID, scope, creation and last use; revoked ones are marked and have no button). The create form takes a name (default `allowance`); the scope is fixed to `sub-accounts`, because it is the only one. The form carries a hidden `idem` minted when it was drawn and sends it as `Idempotency-Key: api-client:<idem>`, like Add funds and Move money, so a double click, a retry or two tabs make one client. Revoke is a plain POST that redirects back to the list; accounts-api treats a repeat as a no-op, so it needs no key.

The secret is the one value that cannot be fetched again (accounts-api keeps only a hash). The reply to the call that made the client renders the client ID and the secret into the page and nowhere else: no redirect and so no URL, no cookie, no log line, `Cache-Control: no-store` (the page wrapper already sets it). The page does not poll. A repeat of the same form gets the stored client without a secret, and the page says so and tells the customer to revoke the client and create another. A failed list read after a create still shows the secret. The secret is plain selectable text: the page's content security policy allows no inline script, and a copy button would need a new script file.

## Consequences

- The "Connect Allowance" shortcut note in the dashboard's package comment and README is gone; the dashboard README documents the page.
- A customer who loses the secret revokes the client and creates another; there is no way to read it back.
- The page adds no dependency and no accounts-api change.
- The secret lives only in the reply that made the client: `no-store` stops a reload from showing it, but a browser's back-forward cache may still restore that page in the same tab. Clearing it on `pageshow` needs a static script of its own, which the dashboard does not have (ADR 0122's `tz.js` only sets a cookie).

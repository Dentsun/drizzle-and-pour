---
status: accepted
---

# The dashboard creates sub-accounts: a form that makes one sub-account, one card and one move

## Context

A customer could not make a sub-account from the dashboard; the only way was accounts-api's REST route. The sprint 8 plan asks for a "New sub-account" form (name, an optional opening amount, "issue a card" on by default, the spending limits the route accepts) that calls three routes, each under a key derived from one key on the form: the create, a card, and the allocation.

Reading `POST /v1/accounts/{id}/sub-accounts` and `POST /v1/sub-accounts/{id}/card` showed two things the plan did not say:

- The create issues the card in the same transaction, always. `SubaccountRequest` has no field to leave the card out. `POST /v1/sub-accounts/{id}/card` is *replace* the card: it closes the open card and issues another, and publishes `subaccount.updated`. Calling it after the create would leave every new sub-account with one closed card and one new card.
- The create is keyed by the body's `reference` (unique within the account), not by an `Idempotency-Key` header, which it ignores. The same reference with the same body returns the stored sub-account with 200; with another body it is 409 `idempotency_conflict`. An opening allocation inside the create body that the main balance cannot cover is not an error: it is recorded as `refused` and never retried by a repeat of the create.

## Considered Options

For the card:

1. **Drop the "issue a card" choice; say that every sub-account comes with a card (chosen).** No change to accounts-api. The key `subacct-card:<idem>` is not used, because no call needs it.
2. Add an optional `issue_card` field (default true) to `SubaccountRequest` in accounts-api, so a sub-account can be made without a card, and issue one later through the replace route. Rejected for this task: it changes a public contract that Allowance also calls, it changes what the create's stored fingerprint covers, and a sub-account with no card can spend nothing, so the choice has little use. It stays open: if a card-less sub-account is wanted, this is the change, and the form gets its checkbox back.
3. Show the checkbox and ignore it. Rejected: a control that does nothing.

For the opening amount:

1. **A separate allocation under its own key, `subacct-move:<idem>` (chosen).** A refused move is not stored, so the same form sent again, once there are funds, finishes it. The create's body does not hold the amount, so a corrected amount does not conflict with the stored create.
2. `opening_allocation_minor` in the create body. Rejected: a refusal is recorded on the sub-account and never retried, and a changed amount on a resubmit is a 409.

For where the form lives:

1. **A page of its own, `GET /sub-accounts/new`, posted as a plain form (chosen).** It never polls, so the key outlives the typing, and the answer is a redirect to the new sub-account's page, which an htmx fragment swap could not show.
2. A panel on the Sub-accounts page like Move money. Rejected: that page polls every 2 seconds, which needed an `hx-preserve` slot and its upkeep for a form used once, and the shelf on the Account page would need a second copy.

## Decision

The form (`name`, an optional opening amount, optional per-payment and per-day limits, a hidden `idem` minted when the page is drawn) posts to `POST /sub-accounts/new`. The handler takes the account from `/v1/me`, never from the form, and sends:

1. `POST /v1/accounts/{id}/sub-accounts` with `reference: subacct:<idem>`, the name, and the limits when given (a blank limit is left out, so accounts-api's default applies). It reads only the new sub-account's ID from the reply; the reply of the call that made the sub-account holds the card number, which the dashboard never decodes, shows or logs.
2. When there is an amount, `POST /v1/sub-accounts/{id}/allocations` with `Idempotency-Key: subacct-move:<idem>`.

A double click, a retry or two tabs holding the same form therefore make one sub-account and one move. After the create the answer is a 303 to the sub-account's page with `?notice=<code>`: `created`, or, when the move did not happen, `move_no_funds` (insufficient funds), `move_refused` or `move_unconfirmed`. The sub-account stays in every case, and the page says what step failed. The notice is one of four fixed codes with text in the page, never free text from the URL, and it is kept in the page's own polling URL so the 2-second poll does not drop it; links to other pages of the list do not carry it. A form refused before any call, a refusal of the create, or a create with no reply shows the form again with what was typed and the same key.

Amounts use the page's existing `parseCents`: $0.01 to $1,000,000.00, two decimals, integer arithmetic. A limit is held to the same range, though accounts-api allows up to 999,999,999,999 minor units.

## Consequences

- No accounts-api or contract change, no new dependency, no diagram change (no service boundary moved).
- The card is always issued, and the customer cannot see its number: the dashboard shows the last four digits only, as everywhere. A way to show the number once is a follow-up.
- The page is `no-store`, so going Back to the form and sending it reloads it with a new key and a second send makes a second sub-account. Sending the same form again (a double click, a second tab, a repeated post) never does. A move that failed is finished with Move money, not by resending.
- The `subacct-card:<idem>` key in the sprint plan is not used.

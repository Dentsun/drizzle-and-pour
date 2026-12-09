---
status: accepted
---

# Dashboard sub-account page, and a pending notice that follows the bank

## Context

Decided by Claude on 2026-12-08 under Denton's standing grant for the sprint 7 click-through ("you can pick any decisions"), after a click-through of the dashboard. An agent's sub-account had a card, took a $35.00 hold and posted it at close-day. The owner saw none of it: the Transactions page lists the main account's postings only (a transfer to a sub-account shows as "Moved to a sub-account"), and the rows on the Sub-accounts page and the shelf on the Account page were not links. The Account page said "Set aside" with no hold, posting or merchant to explain the money. `accounts-api` already serves the sub-account (`GET /v1/sub-accounts/{id}`) and its holds and postings (`GET /v1/sub-accounts/{id}/transactions`, the same shape as the account's, holds on the first page).

The same click-through found that the Add funds panel kept saying "Pending ... Available changes when the bank confirms it" after the hero showed the new balance. The panel sits outside the parts a poll replaces so that a typed amount survives, so nothing ever updated it.

## Considered Options

For the sub-account's activity:

1. A sub-account page at `/sub-accounts/{id}`: name, card, status, available and held, its On hold list and its Completed list. Each row on the Sub-accounts page and each card on the shelf links to it.
2. Mix the sub-accounts' activity into the Transactions page. Rejected: the page lists one account's ledger, and the main account's postings and a sub-account's would interleave with no way to tell which sub-account a card payment belongs to (a posting names none).
3. An expandable row on the Sub-accounts page. Rejected: it cannot hold a list of postings with paging, has no address to link to, and a poll that redraws the list would collapse it.

For the pending notice:

1. The notice reads its own transfer with a new pure read, `GET /v1/transfers/{id}` on bank-sim, through a new dashboard `GET /account/add-funds/{id}`. It turns to "Confirmed" on `delivered` and to a plain failure line on `failed`.
2. Re-post the form's key and amount every two seconds, since bank-sim answers a repeat with the transfer's status. First built, then rejected in review: a poll that is a POST can make a transfer. Bank-sim keys last only as long as its database; after a reset (`make down -v`, the nightly demo reset) an old tab that signed in again would post `addfunds:<old key>` and bank-sim would create a deposit nobody clicked. A read must never be able to move money.
3. Drop the poll and reword the notice. Rejected: the owner loses the Confirmed state.
4. Add the Add funds panel to the Account page's poll targets. Rejected: the page cannot say which transfer the panel is about, and the poll would replace a typed amount.

## Decision

Option 1 for each. The sub-account page reuses the Transactions page's holds and postings panels and its paging (50 postings a page, the same cursor, Show more) and polls like the other pages. It reads the sub-account first, so a refusal stops the page before its activity is read. A sub-account that is not the customer's is the same 404 as one that does not exist (a 403 or a malformed id counts as not found too): the page answers 404 with a not-found box that shows nothing of it and does not poll. For Add funds, option 1: bank-sim gains `GET /v1/transfers/{id}` (the transfer's account, amount and status; it writes nothing), and its `status` now reports `failed` for a webhook accounts-api refused for good, where it used to say `pending`. That changes the repeat of `POST /v1/transfers` and `POST /v1/returns` the same way: the contract's `status` enums gain `failed`. The dashboard's poll route checks the transfer's account against the signed-in customer's (from `/v1/me`) before it shows anything: an unknown or another account's transfer shows nothing and ends the polling. The POST is only ever a user's submit. A poll that cannot reach bank-sim or accounts-api answers 204, so htmx leaves the notice as it is and it polls again.

## Consequences

- No `accounts-api` change. The dashboard's calls grow by the two sub-account reads. bank-sim gains one read route and the `failed` status; its README and OpenAPI file say so, and the contract test counts the new path.
- The page shows the merchant names, amounts and times the API gives. A sub-account's postings that name no merchant keep their type's title, as on the Transactions page.
- The sub-account page has no filter and no date range; both can be added through the same state as the Transactions page.
- A bank-sim reset leaves an old tab's notice with nothing to show: the poll finds no transfer and removes the notice. No transfer is made.
- A consumer of the transfer's `status` now can also see `failed`. In this repo two read it: the dashboard's poll, which turns the notice to the failure line, and `drizzlectl fund`, which re-posts its own key until `delivered` and stops with an error as soon as it sees `failed`.

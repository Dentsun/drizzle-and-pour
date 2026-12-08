---
status: accepted
---

# Browser card tokenizer and merchant-origin CORS

## Context

Lead's pick under Denton's delegation of 2026-12-07. Denton ruled out sending the payer to another page to enter the card.

A shop's checkout page takes a card number. The payer's browser has to send that number somewhere other than the shop. Posting the card through the shop's server would give the shop card numbers, which breaks the shop's rule that it never sees one, and puts them in its logs. The shop then receives only a one-time token.

## Considered Options

- **Post the card number through the shop's server:** rejected. The shop would receive card numbers and could log them.
- **Redirect the payer to the network's own page:** rejected by Denton.
- **A small script on the shop's page posts the card straight to `network-sim`'s payment-token route, and the shop receives only the token (chosen).** The network allows the shop's origin through CORS.

## Decision

- The payment-token call goes from the payer's browser straight to `network-sim`. The shop receives only the token.
- Each merchant has an allow-list of origins, `merchants.allowed_origins`, set from configuration.
- The preflight answers with the request's origin when any merchant allows that origin. The POST answers with that origin only when it is on the body merchant's list. Any other origin gets 403 `origin_not_allowed` and no token.
- There is no wildcard origin and no credentials header.
- A request without an `Origin` header, such as a server-to-server call, still works under the same rate limit.
- The rate limit is per client and per merchant: 20 requests a minute with a burst of 10. It is a code constant with a test, not configuration.
- The preflight allows the `traceparent` header, so a trace continues from the browser.
- Logs record the method, path, status, merchant and duration only. A test scans the log buffer for the card number's digits.
- The token is random and stored as a hash. The card number stays in the payment-token row, as it does today.

## Consequences

- `network-sim` is reachable from payers' browsers, so its payment-token route is public. The allow-list and the rate limit are the guard.
- The shop's page needs a content security policy that allows connections to `network-sim`.
- Every new `network-sim` route has duplicate and concurrent tests (AGENTS rule 5). The payment-token route has them.
- The OpenAPI file is the contract the shop copies, so a change to it is recorded there.

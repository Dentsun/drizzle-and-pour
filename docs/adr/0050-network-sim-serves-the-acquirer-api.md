---
status: accepted
---

# network-sim serves the acquirer API: merchant keys, token spend, and which failures are stored

Decided for M2 task 2.11, by the task's implementer on Denton's delegation. It builds the handlers for the three M2 operations of the contract in `sims/network-sim/api/acquirer.openapi.yaml` (payment tokens, authorizations, reversals), on the control API's listener (`DRIZZLE_NETWORK_SIM_ADDR`, default `127.0.0.1:8091`). It follows ADR 0035 (contract first), ADR 0038 (the conventions the handlers must keep) and ADR 0048 (the claim-and-store machinery, reused).

**One text-only contract change.** Every rule below fits the 2.2a contract as written, except the `traceparent` sentence (below), which promised a span the ISO 8583 leg cannot carry. The contract's wording changed in two places, with no change to any schema, path, status or error code. Shop3 re-copies the YAML so its copy says the same.

**Order of checks.** The contract says a 400, 401 or 403 never touches an idempotency key. The handlers therefore check, in this order: the API key (401), the `Idempotency-Key` header and the body's shape (400), the merchant in the body against the key's merchant (403), and only then claim the key. Everything that needs the database after the claim (token checks, a lifecycle's owner) can refuse too, and a refusal is never stored, so the claim is dropped. The control API's `idempotent` path claimed first and compared bodies first; it was left alone except for the one rule below.

**One rule changed in the shared `run`.** A claim with no stored reply is in flight whatever body it holds, so a request with another body now waits for it, and answers 409 only against a stored reply. Before, it answered 409 at once, which the acquirer contract forbids. Taking over an abandoned claim now also replaces its fingerprint, so the stored reply always belongs to the body that produced it.

**Key scope.** `acquirer:<merchant>:<operation>`, where the merchant is the API key's, or `allowance.merchant_id` for tokens. It cannot collide with the control API's scopes, which start with a method. Merchant IDs have no leading or trailing space, so `shop3` and `shop3 ` are not two scopes.

**Merchant keys.** A merchant API key is random and long, so `merchants.api_key_hash` is a plain SHA-256 of it and a request finds its merchant with one indexed read. The keys come from `DRIZZLE_NETWORK_SIM_MERCHANT_KEYS` (`ID=key,ID=key`, keys at least 24 characters, no two the same); start-up clears every stored hash and sets exactly these, so removing a key from the setting revokes it. The default is `SHOP30000000001` with Shop3's public development key, so the two work together out of the box and a simulator reachable by others must set the variable. The migration seeds that merchant (`SHOP3 ONLINE`, category 5651), which Shop3's own default merchant ID points at. DE18, DE42 and DE43 come from this record, never from the request.

**Tokens.** A token is `pt_` plus 32 random bytes in base64url; only its SHA-256 is stored in `payment_tokens`, with the card number (as in ADR 0033), the merchant, the session, the maximum, the currency and the expiry. Its stored reply is the one other place the token lives, and it is deleted with its key when the token's `expires_at` passes: `idempotency_replies.expires_at` is set from the request at claim time, every token request sweeps first, and a once-a-minute sweep covers an idle simulator. `invalid_card` means the number fails the Luhn check, the one thing the simulator can tell about a card (it knows no cards; the issuer declines an unknown one). Currencies are `USD`, `EUR` and `GBP`, the ones the simulator maps to ISO 4217 numbers.

**Spending a token.** One conditional update checks everything and spends the token (unused, unexpired, this merchant, this session, this currency, amount at or under the maximum), and the same transaction stores the `0100` row with its lifecycle ID and STAN. Then the message is sent. Two requests for one token under two keys cannot both win, a refusal leaves the token unspent, and a refusal sends no card message. After the commit every failure ends in a stored `200` (the issuer's answer, or `approved: false` with code `91` when none is in hand), so the same key never meets `token_rejected` for its own spend. Two cases break this: a crash between the commit and the stored reply, and a delivery error after the commit (for example a `0100` that cannot be built). Either leaves the token spent with an authorization row in `sent`, and a retry under the same key answers `422 token_rejected`. It is marked with a `shortcut:` comment and left until a use needs it.

**Reversals.** The `0400` is sent for any lifecycle of the key's merchant, whatever its state, and card-auth answers `00`, so a reversal of a declined, timed-out or already reversed authorization succeeds. A lifecycle that is unknown, or another merchant's, is `404 not_found`. When no `0410` arrives the reply is `503 acquirer_unavailable`, not stored; the control API answers `200 timed_out` here, the acquirer must not. `409 invalid_state` for a captured authorization arrives with captures in M3.

**Errors.** Only the contract's codes are sent. Anything else (a database error, a closed issuer connection, a cancelled wait for another request) is `503 acquirer_unavailable`. `429 rate_limited` is not sent: the contract says the payment-token call is limited when hosted, and this simulator is not hosted yet. That is a `shortcut:` for the deployment work. Captures, refunds and every other route answer `404 not_found` with the error body, so a caller sees the contract's "not served before M3".

**What a waiting request gets.** The contract says a request whose key is in flight gets whatever the first request gets. Here it waits for the first claim to store its reply or drop it and then replays the stored reply, or evaluates the request itself after a drop. For a stored `2xx` that is the same reply. After a refusal the repeat is evaluated again and, being deterministic, gets the same refusal. After a `503` it sends its own message, which is safe because only a reversal can end in a `503` after a send.

**`traceparent`.** The header is accepted and ignored. ISO 8583 has no field to carry trace context and card-auth starts the trace (ADR 0049), so the contract's earlier promise that "one trace covers the payer, the merchant, the network and the issuer" could not be kept on the card leg; the contract now says the header is not carried onto that leg. The merchant call and the card message are tied by the lifecycle ID. This is a spec delta, not code.

## Considered Options

- **Merchant keys in the migration:** no setting to read, but a key (even a hash) is then fixed in the schema and a second merchant needs a migration. Rejected for a setting that start-up applies.
- **Keys only in the database, set by a script:** nothing to configure, but a fresh database has no working key and the e2e harness would need a second step. Rejected.
- **Argon2 for the key hash:** needless for 24 or more random characters, and it would cost every request tens of milliseconds. Rejected.
- **Claim inside the token transaction:** one transaction for the claim, the spend and the row, but it would hold a connection across the `0100`'s TCP send, which ADR 0048 ruled out.
- **An in-process shared result for waiting requests:** exact "gets what the first gets", but only inside one process. The claim table already serves several; the difference is not observable in the cases the contract lists.
- **A new error code for a token spent by an unfinished first attempt:** would change the contract and Shop3's copy for a crash window. Rejected.

## Consequences

`make migrate` adds `merchants.api_key_hash`, `payment_tokens` and `idempotency_replies.expires_at`; the e2e harness sets a random Shop3 merchant key per run. An existing development volume needs nothing more than a migrate, because no new role or database is added. A merchant key leaks no more than a bearer key would: it identifies the merchant and can only spend tokens made for that merchant. The tokens table is never purged (a `shortcut:` for hosting). Capture and refund handlers, the business date and `409 invalid_state` come with M3.

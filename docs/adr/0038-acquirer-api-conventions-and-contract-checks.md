---
status: accepted
---

# Acquirer API conventions and how the contract is checked

Picked by Claude on Denton's delegation of dependency and detail choices, 2026-12-05, while writing the contract that ADR 0035 asks for. The file is `sims/network-sim/api/acquirer.openapi.yaml`.

**Conventions the file fixes**

- **OpenAPI 3.0.3.** `oapi-codegen` reads 3.0 reliably and 3.1 only in part.
- **Errors** are `{"error": "<code>", "message": "<text>"}` with a closed set of `error` codes. This is the shape Shop3 already uses for `token_rejected` and `acquirer_unavailable`.
- **A decline is HTTP 200** with `approved: false` and a response code. HTTP errors are for a token that fails its checks (422 `token_rejected`, no card message), a bad request, a wrong key, a missing lifecycle ID, a wrong state and an outage.
- **Timeout.** If the issuer's `0110` does not arrive in time, `network-sim` sends a timeout reversal and replies `approved: false` with code `91`. That reply is stored, so a repeat with the same key returns it again. Once the `0100` has been sent, the call ends in a stored reply (the issuer's answer or `91`) and never in 503; the same key never gets `token_rejected` for the token its own first attempt spent, and a repeat never places a second hold. The `91` reply does not wait for the timeout reversal's `0410`. Before the `0100`, a 503 `acquirer_unavailable` is never stored, so a repeat is safe: for the other operations nothing was sent, and for a reversal the `0400` may have been sent, which is harmless to repeat.
- **Idempotency scope.** A key belongs to one merchant and one operation: the merchant of the API key on merchant calls, and `allowance.merchant_id` on `payment_tokens`. The same key on another operation or from another merchant is an unrelated key, so one merchant can never read another's stored reply. The key is looked up only after authentication, body validation and the merchant match, so a 400, 401 or 403 never touches it.
- **Which replies are stored.** Only 2xx replies, a decline and the `91` timeout reply included. No 4xx or 5xx reply is stored, so a repeat with the same key is evaluated again; none leaves an effect a repeat could double, because the only one that may have sent a card message is a reversal's 503, and a reversal is safe to repeat. Two bodies are the same when they parse to the same field values; whitespace and key order do not count. Same key and same body against a stored reply returns it with its status and sends no second card message; a different body is 409 `idempotency_conflict`, which applies only against a stored reply.
- **Duplicate in flight.** A request whose key is already being processed waits for the first request and gets whatever reply the first gets, a 503 included, which stays unstored. The waiting request has no separate time limit and no extra reply. The first request ends at the issuer timeout at the latest, because the `91` reply does not wait for the timeout reversal's `0410`. There is no "in progress" error code.
- **Token storage.** The token table holds only a hash of the token. The stored reply used for repeats is the one other place the token is kept; it is deleted together with its key when the token's `expires_at` passes, and kept until then even after the token is spent, otherwise a repeat after spending would mint a second token. A repeat within the token's life returns the same token. `expires_at` that is not in the future or is more than five minutes ahead is 400 `invalid_request`, with no clamping, so after expiry the same body is always refused and one key and body can never yield two tokens.
- **Authorizations that were never approved.** Capturing or refunding a declined or timed-out authorization is 409 `invalid_state`. Reversing one succeeds with `00`, because reversals are always accepted and safe to repeat (ADR 0030) and nothing is held. If a reversal's `0410` does not arrive, the reply is 503 `acquirer_unavailable`, which is not stored; a repeat sends the `0400` again.
- **Status codes.** 201 for a created token, capture or refund; 200 for an authorization and a reversal.
- **Amounts** are at most 999999999999, because ISO 8583 field 4 holds twelve digits; a larger one is 400 `invalid_request` instead of failing when the `0100` is packed. A caller asks for a token `expires_at` under five minutes ahead, to leave room for a clock difference.
- **Merchant ID** has no leading or trailing space (`^\S(.*\S)?$`) and is padded with spaces to 15 in ISO 8583 field 42, so `shop3` and `shop3 ` cannot be two idempotency scopes.
- **Card expiry** is `YYMM`, the format of ISO 8583 field 14, so it passes through unchanged.
- **Milestones.** Each operation carries `x-served-from` (`M2` or `M3`) and says so in its description. Until `M3`, `network-sim` answers 404 for captures and refunds and Shop3's mock serves them.
- **No server URL** is in the file. The address of `network-sim` is configuration, not part of the contract.

**Checks.** `test/contracts/acquirer_contract_test.go` loads the file with `kin-openapi`, validates it (examples included) and asserts the conventions above: five operations, API key on the merchant calls and none on the token call, a required `Idempotency-Key` and an optional `traceparent` on every POST, `int64` minor units, uppercase currency, two-digit response codes, no unknown request fields, the amount ceiling, a merchant ID without edge spaces, and no "request in progress" error code. It does not match the wording of the descriptions; behaviour is tested with the handlers and Shop3's mock. This test checks the file itself and calls no server; Shop3 copies it and changes the path. The test that checks replies against the file, skipping operations by `x-served-from`, arrives with the handlers (task 2.11) and with Shop3's mock. `make check-contracts`, part of `make lint`, also generates Go code from every `*.openapi.yaml` and `openapi.yaml` with `oapi-codegen` and throws the output away, because the file must generate with the code generator the handlers will use.

## Considered Options

- **Check with `oapi-codegen` alone.** It accepts a misspelt field name and a 3.1 file, so it cannot tell the contract is right. Kept only as the second check, to prove the file generates.
- **`kin-openapi` (chosen) for the contract test.** `oapi-codegen` already depends on it, so no new family of code enters the module. It loads a file, validates it and exposes the parsed tree to assert on. Added as a direct dependency at v0.153.0, which builds on Go 1.25. It also brings `go-openapi/jsonpointer`, `santhosh-tekuri/jsonschema/v6` and `yaml/v4` as indirect modules.
- **`libopenapi` or `swagger-cli`.** A second parser, or a Node tool, for the same job. Rejected.
- **Return decline as HTTP 402.** Lets a client branch on status, but a decline is an answer from the issuer, not a failure of the call, and Shop3's `payment_result` already models it. Rejected.
- **Store error replies too.** A stored 4xx or 5xx outlives its cause (a refund refused before the capture exists would stay refused for that key), and an error has no effect to protect. Rejected.
- **A repeat of a token request mints a fresh token or gets 409.** Breaks the rule that a repeat returns the same result (INV-5). Rejected in favour of keeping the stored reply until `expires_at`.
- **A separate "request in progress" error for a duplicate in flight.** Every concurrent call must succeed with the same result, so the duplicate waits instead. Rejected.
- **Put a server URL in the file.** Convenient for generated clients, but it would fix a port no task owns yet. Rejected.

## Consequences

- Handlers (task 2.11) implement this file. A needed change is made here and copied to Shop3.
- `oapi-codegen` v2.9.0 joins `make tools`; it needs Go 1.26 to build, like `buf`, `sqlc` and `goose`. `make lint` needs it on `PATH`.
- A task that adds an OpenAPI file (such as `accounts-api`) is covered by `make check-contracts` with no change to the target.

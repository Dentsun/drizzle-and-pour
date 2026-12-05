---
status: accepted
---

# Acquirer API conventions and how the contract is checked

Picked by Claude on Denton's delegation of dependency and detail choices, 2026-12-05, while writing the contract that ADR 0035 asks for. The file is `sims/network-sim/api/acquirer.openapi.yaml`.

**Conventions the file fixes**

- **OpenAPI 3.0.3.** `oapi-codegen` reads 3.0 reliably and 3.1 only in part.
- **Errors** are `{"error": "<code>", "message": "<text>"}` with a closed set of `error` codes. This is the shape Shop3 already uses for `token_rejected` and `acquirer_unavailable`.
- **A decline is HTTP 200** with `approved: false` and a response code. HTTP errors are for a token that fails its checks (422 `token_rejected`, no card message), a bad request, a wrong key, a missing lifecycle ID, a wrong state and an outage.
- **Timeout.** If the issuer's `0110` does not arrive in time, `network-sim` sends a timeout reversal and replies `approved: false` with code `91`. That reply is stored, so a repeat with the same key returns it again. A 503 `acquirer_unavailable` means nothing was sent and nothing changed; it is never stored, so a repeat is safe.
- **Idempotency.** Same key and same body returns the stored reply and status; same key and a different body is 409 `idempotency_conflict`. Replays never send a second card message.
- **Status codes.** 201 for a created token, capture or refund; 200 for an authorization and a reversal.
- **Card expiry** is `YYMM`, the format of ISO 8583 field 14, so it passes through unchanged.
- **Milestones.** Each operation carries `x-served-from` (`M2` or `M3`) and says so in its description. Until `M3`, `network-sim` answers 404 for captures and refunds and Shop3's mock serves them.
- **No server URL** is in the file. The address of `network-sim` is configuration, not part of the contract.

**Checks.** `test/contracts/acquirer_contract_test.go` loads the file with `kin-openapi`, validates it (examples included) and asserts the conventions above: five operations, API key on the merchant calls and none on the token call, a required `Idempotency-Key` and an optional `traceparent` on every POST, `int64` minor units, uppercase currency, two-digit response codes, no unknown request fields. Shop3 runs the same test against its copy and its mock; operations a server does not serve yet are skipped by `x-served-from`. `make check-contracts`, part of `make lint`, also generates Go code from every `*.openapi.yaml` and `openapi.yaml` with `oapi-codegen` and throws the output away, because generation fails on a broken `$ref` or an unknown type.

## Considered Options

- **Check with `oapi-codegen` alone.** It fails on a broken reference but accepts a misspelt field name and a 3.1 file, so it cannot tell the contract is right. Kept only as the second check.
- **`kin-openapi` (chosen) for the contract test.** `oapi-codegen` already depends on it, so no new family of code enters the module. It loads a file, validates it and exposes the parsed tree to assert on. Added as a direct dependency at v0.153.0, which builds on Go 1.25. It also brings `go-openapi/jsonpointer`, `santhosh-tekuri/jsonschema/v6` and `yaml/v4` as indirect modules.
- **`libopenapi` or `swagger-cli`.** A second parser, or a Node tool, for the same job. Rejected.
- **Return decline as HTTP 402.** Lets a client branch on status, but a decline is an answer from the issuer, not a failure of the call, and Shop3's `payment_result` already models it. Rejected.
- **Put a server URL in the file.** Convenient for generated clients, but it would fix a port no task owns yet. Rejected.

## Consequences

- Handlers (task 2.11) implement this file. A needed change is made here and copied to Shop3.
- `oapi-codegen` v2.9.0 joins `make tools`; it needs Go 1.26 to build, like `buf`, `sqlc` and `goose`. `make lint` needs it on `PATH`.
- A task that adds an OpenAPI file (such as `accounts-api`) is covered by `make check-contracts` with no change to the target.

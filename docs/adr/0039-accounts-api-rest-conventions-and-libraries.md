---
status: accepted
---

# accounts-api REST conventions and libraries

Decided for M2 task 2.3 (Denton delegated dependency picks, 2026-12-04; [ADR 0034](0034-public-api-auth-libraries.md) approved the JWT and password libraries).

**Contract first.** `services/accounts-api/api/openapi.yaml` (OpenAPI 3.0.3) is written before the handlers. `oapi-codegen` v2.9.0, a tool in `bin/` like `sqlc`, generates the models and the chi routes into `services/accounts-api/internal/api/`, not into `gen/`, because `buf generate` wipes `gen/`. `make gen` runs it and `make check-gen` fails when the generated file is stale. The tool needs Go 1.26 to build, which `go install` fetches; the module stays on Go 1.25.4.

**Libraries.** `github.com/go-chi/chi/v5` v5.5.0 (the router the generated code targets); `github.com/oapi-codegen/runtime` v1.8.0 (parameter binding; v1.9.x declares Go 1.26); `github.com/golang-jwt/jwt/v5` v5.4.0 and `golang.org/x/crypto` v0.55.0 for `argon2` (both ADR 0034); `github.com/apapsch/go-jsonmerge/v2` v2.0.0 comes in indirectly with the runtime. No other module is added.

**Models and chi-server only, never strict-server.** The strict-server output calls `runtime.JSONMarshalWrite`, which exists only from runtime v1.9.0. Handlers are plain methods on a struct that implements the generated `ServerInterface`, and they write their own JSON replies.

**Auth runs first.** The generated wrapper binds and validates parameters before it runs `ChiServerOptions.Middlewares`, so an unauthenticated call with a missing header would get 400 instead of 401. The generated routes are mounted in a chi `Group` that uses the guard, which then runs before the wrapper. The generator leaves no security marker in its output, so the guard is deny-by-default with a short list of public routes (`POST /v1/customers`, `POST /v1/sessions`); a test walks every route the router has and checks each other one answers 401 without a token.

**One error shape.** Every refusal is `{"reason","message"}` with a lowercase reason (`invalid_request`, `unauthorized`, `invalid_credentials`, `not_found`, `email_taken`, `idempotency_conflict`, `ledger_unavailable`, `internal_error`). A reason that exists in `drizzle.common.v1` `Reason` keeps its name in lowercase (for example `insufficient_funds` in task 2.4); the REST-only reasons above extend that set. `email` is a plain string (`format: email` makes the generated type validate inside `UnmarshalJSON`, a second validation path).

**The token decides the customer.** A request names an account in the URL, but the lookup is `where id = $1 and customer_id = <the token's customer>`. Another customer's account and an unknown account answer the same 404 `not_found`, byte for byte.

**Passwords and tokens.** argon2id with m=19456 KiB, t=2, p=1, a 16-byte salt and a 32-byte key (the same as Allowance), stored as a PHC string, at most four hashes at once (each holds 19 MiB). A login for an unknown email spends the same hashing work as a wrong password, and both answer the same 401. Tokens are HS256 only, expire after exactly 15 minutes (a token is invalid at its expiry second), and the parser takes the clock from `platform/clock`, so tests move time. The key comes from `DRIZZLE_ACCOUNTS_JWT_KEY` (32 bytes or more, no default). The password and the token are never logged.

## Considered Options

- **strict-server with runtime v1.9.x:** typed handlers, but forces the module to Go 1.26 and the Docker and CI images with it. Rejected.
- **Hand-written router and request structs:** no generator, but the contract and the code can drift. Rejected.
- **Auth in `ChiServerOptions.Middlewares`:** simpler wiring, but runs after parameter binding. Rejected.
- **403 for another customer's account:** tells a caller which account IDs exist. Rejected for 404.

## Consequences

Tasks 2.4 and 2.11 add routes to the same contract and the same guard; a route is protected unless someone adds it to the public list. The generated file is committed and `check-gen` keeps it honest. When the module moves to Go 1.26, strict-server can replace the hand-written decoding in one step.

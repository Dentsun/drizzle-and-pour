---
status: accepted
---

# Public API auth libraries: `golang-jwt/jwt/v5` and argon2id

Decided by Denton, 2026-12-04, for `accounts-api`. Access tokens are 15-minute JWTs signed with HS256 by `github.com/golang-jwt/jwt/v5`, and the parser accepts only HS256. Customer passwords are hashed with argon2id from `golang.org/x/crypto/argon2`. This is a demo-grade setup on a testnet with no clients, so there is no key rotation, refresh token or lockout.

This ADR approves the choice only. Adding the two modules to `go.mod` is a separate approval, requested in the `accounts-api` PR that first imports them, together with their `docs/deps.md` rows ([ADR 0007](0007-go-libraries.md)).

## Considered Options

- **Standard library only (hand-built HS256 and a KDF):** no dependency, but token signing is security-critical code to write and maintain. Rejected.
- **bcrypt:** older and simpler, but it truncates passwords at 72 bytes. Rejected.
- **`lestrrat-go/jwx`:** a fuller JOSE toolkit, but far more than a single signed token needs. Rejected.

## Consequences

The same JWT code later serves API clients (a client ID and secret exchanged for a 15-minute token). Moving to asymmetric keys later is a change inside `accounts-api` only, since other services never verify these tokens.

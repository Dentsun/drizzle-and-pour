---
status: accepted
---

# Go libraries

The stack uses these Go libraries, and no others without a new ADR: `pgx` v5 with `sqlc` (typed SQL, no ORM), `goose` (migrations), `grpc-go` and protobuf with Buf, `franz-go` (Kafka), `oapi-codegen` and Chi (public REST API), the Temporal Go SDK, `moov-io/iso8583` and `moov-io/iso8583-connection`, `go-ethereum`, `miekg/pkcs11`, the OpenTelemetry SDK, `pgregory.net/rapid` (property tests) and `testcontainers-go`.

A library enters `go.mod` in the pull request that first imports it, not before. `rapid` and `oapi-codegen` are approved now but arrive with the ledger and the public API.

## Considered Options

- **GORM:** hides the SQL that the ledger's invariants depend on. Rejected.
- **Sarama:** `franz-go` is pure Go and actively maintained. Rejected.
- **`ThalesGroup/crypto11`:** does not support the secp256k1 curve that Ethereum signatures need, so `miekg/pkcs11` is used directly.

## Consequences

`miekg/pkcs11` needs cgo. See ADR 0012 for how that is kept out of the default build.

# platform

Shared Go packages used by every service. A package belongs here only if two or more services need it and it holds no business rules.

## Packages

| Package | Purpose | Status |
| --- | --- | --- |
| `money` | `Amount{Minor int64, Currency string}` with `Add` and `Sub` that return `ErrCurrencyMismatch` or `ErrOverflow`; no floats | built |
| `clock` | `Clock` returning UTC; `System()` for production, `NewFake` (with `Set` and `Advance`) for tests | built |
| `pg` | `Config` from `DRIZZLE_PG_*` variables, `NewPool`, and `Healthy` (a ping that gives up after two seconds); transaction helpers come later | built |
| `idempotencytest` | Test helper for the duplicate-request and concurrent-request rule: `Duplicate` and `Concurrent` require every call to succeed with the same result; the caller counts the effect | built |
| `outbox` | Write an event row in the same transaction as the state change | planned |
| `inbox` | Idempotent event consumption by `(consumer, event_id)` | planned |
| `kafka` | Consumer loop with trace propagation and dead-letter handling | planned |
| `grpcx` | gRPC server and client setup, health service, interceptors | planned |
| `otel` | Tracing and metrics setup | planned |
| `ids` | UUIDv7 | planned |
| `config` | `DRIZZLE_` environment variables | planned |

## Rules

- `platform` never imports a service, a simulator or an app. `make lint` enforces it (ADR 0011).
- Money is `int64` minor units with an ISO 4217 code. Code never reads the system time directly; it takes a `clock.Clock`.

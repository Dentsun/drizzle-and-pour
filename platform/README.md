# platform

Shared Go packages used by every service. A package belongs here only if two or more services need it and it holds no business rules.

Planned packages:

| Package | Purpose |
| --- | --- |
| `pg` | Postgres pool and transaction helpers |
| `outbox` | Write an event row in the same transaction as the state change |
| `inbox` | Idempotent event consumption by `(consumer, event_id)` |
| `kafka` | Consumer loop with trace propagation and dead-letter handling |
| `grpcx` | gRPC server and client setup, health service, interceptors |
| `otel` | Tracing and metrics setup |
| `money` | `int64` minor units with a currency code; no floats |
| `ids` | UUIDv7 |
| `config` | `DRIZZLE_` environment variables |
| `clock` | Time source that tests can move |

Rules: `platform` never imports a service, a simulator or an app.

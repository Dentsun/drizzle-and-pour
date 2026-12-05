---
status: accepted
---

# Platform package scope

Decided by Denton on 2026-12-04. The planned shared platform list was `money`, `clock`, `pg`, `outbox`, `inbox`, `kafka`, `grpcx`, `otel`, `ids` and `config`. M0 built the first seven except `inbox`. This ADR settles the other four.

- **`otel` is built now**, ahead of the ledger's invariant metric job, because the ledger must export `ledger_invariant_ok` and every M2 service needs traces across gRPC and Kafka. `otel.Setup` installs the OTLP HTTP trace and metric exporters, the W3C TraceContext and Baggage propagator and a JSON `slog` default that adds `trace_id` and `span_id`; `Traceparent` and `ContextWithTraceparent` carry a span through the outbox row and the Kafka header. `grpcx.NewServer` traces every RPC except the health service. `go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc` is accepted under ADR 0007's "OpenTelemetry SDK" approval, as it is OpenTelemetry's official contrib module.
- **`inbox` is built in the first M2 task**, together with its first real consumer, `policy`. The ledger design has the ledger consume no events, so nothing needs it before then, and a package written without a consumer would guess its shape.
- **`ids` is dropped.** Go code calls `uuid.NewV7()` from `github.com/google/uuid` (already a dependency), or lets Postgres 18 generate `uuidv7()` in a column default.
- **`config` is dropped.** Each service loads its own `DRIZZLE_` variables the way `platform/pg.LoadConfig` does. A package is added if that becomes repetitive.

## Considered Options

- **`otel`: build it with the ledger's metric task instead.** One fewer task, but the ledger task would then carry exporter wiring and gRPC tracing that is not its concern, and the stack test's inline exporter setup would stay duplicated. Rejected.
- **`otel`: instrument gRPC with a hand-written interceptor instead of `otelgrpc`.** No new module, but it re-implements span naming, status mapping and propagation that `otelgrpc` already gets right. Rejected.
- **`inbox`: build it now with no consumer.** The table shape and the consume-once helper depend on how `policy` handles redelivery and ordering. Rejected: build it with the consumer.
- **`ids`: keep a one-function wrapper over `uuid.NewV7()`.** It would only rename a call that is already one line, and `uuid.NewV7` returns an error that a wrapper would have to hide or pass on. Rejected.
- **`config`: a shared loader for `DRIZZLE_` variables.** Services share few variables beyond `pg`'s, which already has a loader, so a generic one would be built before there is anything to generalise. Rejected for now.

## Consequences

- `platform` now imports OpenTelemetry. Binaries that call `grpcx.NewServer` link `otelgrpc` even before they call `otel.Setup`; until then the global providers are no-ops.
- Exporter endpoints use the standard `OTEL_EXPORTER_OTLP_*` variables, not `DRIZZLE_` ones. `env.example` sets `OTEL_EXPORTER_OTLP_ENDPOINT` for local runs.
- Three new modules enter `go.mod`: `otelgrpc` v0.70.0, `otlpmetrichttp` v1.46.0, `sdk/metric` v1.46.0 (`otel`, `otel/metric` and `otel/trace` also become direct requirements), all held to the versions that match the OpenTelemetry v1.46.0 already in use and build on Go 1.25.
- The `inbox` package is not available to M2 tasks before the first one that consumes events; that task owns its table, helper and tests.
- Services that need an ID or a setting beyond `pg` write it themselves. If three services end up with the same loader code, that is the trigger to add `config`.

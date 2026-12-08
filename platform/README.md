# platform

Shared Go packages used by every service. A package belongs here only if two or more services need it and it holds no business rules.

## Packages

| Package | Purpose | Status |
| --- | --- | --- |
| `money` | `Amount{Minor int64, Currency string}` with `Add` and `Sub` that return `ErrCurrencyMismatch` or `ErrOverflow`; no floats | built |
| `clock` | `Clock` returning UTC; `System()` for production, `NewFake` (with `Set` and `Advance`) for tests | built |
| `pg` | `Config` from `DRIZZLE_PG_*` variables, `NewPool`, and `Healthy` (a ping that gives up after two seconds); transaction helpers come later. Under a recording span, `NewPool`'s pools add a `pg.acquire` span per connection acquire and a `pg <name>` span per statement (`<name>` is sqlc's query name, else the first SQL word), with an error status on failure and never the SQL text or arguments | built |
| `pan` | Card numbers: `Generate` (main range, prefix 999942, Luhn), `GenerateWithPrefix` (any prefix of the same length; sub-account cards use `AgentPrefix` 999943), `IsAgentCard`, `Valid`, `Hash` (HMAC-SHA256 over the ASCII digits, 32 raw bytes) and `Last4`; `accounts-api` issues, `card-auth` and `pour` hash (ADR 0042, 0101) | built |
| `idempotencytest` | Test helper for the duplicate-request and concurrent-request rule: `Duplicate` and `Concurrent` require every call to succeed with the same result; the caller counts the effect | built |
| `pgtest` | Postgres for tests: `Start` runs the container (`Image` is the one place the version is named); `Main`, `New`, `NewEmpty`, `DB` give each test its own migrated database from a `Config{AppRole, Migrations, OwnerConns}`, with owner and app-role pools, and `AppDeletes` lists the tables the app role may delete from. Each service's `*test` package is a `Config` plus its own seeds and fakes (ADR 0052) | built |
| `outbox` | `Insert` writes an event row in the same transaction as the state change; `Enveloped` wraps a payload in the Envelope and returns the row to insert; `Prune(ctx, pool, before, batch)` deletes rows created before a cut-off, one batch per statement | built |
| `inbox` | `New(consumer).Handle(ctx, tx, eventID, fn)` records the event in the service's own `inbox` table and runs `fn` once, in the caller's transaction; `policy` is its first consumer (ADRs 0024 and 0044); `Prune(ctx, pool, before, batch)` deletes records handled before a cut-off, one batch per statement | built |
| `prune` | `Daily(ctx, pool, clock, Outbox(after), Inbox(after))`: the in-process prune every service with an outbox or inbox runs, once at start and then every 24 hours, 1,000 rows per statement, a failure logged and retried the next day; `After` reads a retention variable; defaults `OutboxAfter` 168 h (Kafka's topic retention) and `InboxAfter` 336 h (past any redelivery, INV-5) (ADR 0114) | built |
| `kafka` | `Consumer` (offsets committed only when told) and `Run`: a span from each record's `traceparent`, five attempts, then `<topic>.dlq` and the `drizzle_consumer_dead_letters_total` counter (ADR 0044) | built |
| `iso8583` | Drizzle's ISO 8583 profile (`0100`/`0110`, `0400`/`0410`, `0800`/`0810`): `Unpack` and `Pack` with the strict checks, helpers for DE62, DE90, DE95 and DE42, `BusinessDate` (DE15 has no year, so the caller passes the business date to read it against, not the clock), `NewReply`, two-byte framing, and a `Client` and `Server` on `moov-io/iso8583-connection` with many messages in flight per connection; `card-auth` serves, `network-sim` dials (ADR 0046) | built |
| `grpcx` | gRPC server with the health service, graceful shutdown and OpenTelemetry tracing (health checks are not traced); client setup comes later | built |
| `otel` | `Setup` installs OTLP HTTP trace and metric exporters, the W3C propagator and a JSON `slog` default with `trace_id` and `span_id`; `Traceparent` and `ContextWithTraceparent` carry a span through the outbox row and the Kafka header (ADR 0024) | built |
| `settlementkey` | A day's settlement intent keys: `Key(date, n)` builds `settlement:<date>` (n = 1) or `settlement:<date>:<n>` (an operator's retry), and `Parse` accepts only the canonical form; `treasury`, `pour` and `drizzlectl` parse keys with it | built |
| `mtls` | `ServerConfig` (requires a client certificate from the given CA that names one DNS SAN) and `ClientConfig` (trusts only the given CA), TLS 1.3 only; the treasury-to-signer link (ADR 0083) | built |
| `crashpoint` | The chaos tests' crash hook: `Load(prefix, known)` reads `<prefix>_CRASH_POINT` and `_CRASH_MARKER` (off when empty, an unknown point or a missing marker refused); `Once(point, marker, exit)` writes the marker and exits with `ExitCode` (3) once, so the restarted process runs on; `treasury` and `ledger` use it | built |
| `devca` | A CA held in memory (its key is never encoded) and `Issue` for server or client leaves; `tools/devca` (`make certs`) and the mTLS tests use it | built |
| `opsauth` | Basic auth on the ops gRPC of `pour` and `recon` (ADR 0104): `FromEnv` reads `DRIZZLE_OPS_USER`, `DRIZZLE_OPS_PASSWORD` (32 bytes or more) and `DRIZZLE_OPS_AUTH_REQUIRED` (unset credentials then refuse to start); `ServerOptions` are the unary and stream interceptors (SHA-256 of both sides, constant-time compare, `Unauthenticated`), `DialOption` the per-RPC credentials every caller sends. Off when unset | built |
| `ratelimit` | `New(clock, burst, interval)`: an in-memory token bucket per key (GCRA, at most 100,000 keys) whose `Allow` says how long to wait when refused; `ClientIP` keys a limit on the peer address, reading `X-Forwarded-For` right to left only when the peer is in the trusted prefixes; `ForwardedFor` is the header a server passes on for its caller; `ParsePrefixes` reads a CIDR list. `network-sim`'s payment-token limit and `accounts-api`'s sign-up and log-in limits (ADR 0104) | built |
| `usdc` | How the components talk to the USDC token: a hand-written ABI for the few calls and the one event they use (ADR 0070), pack and unpack helpers, the EIP-3009 digest, and the cent and base-unit conversions (int64 base units, 6 decimals; a negative amount is refused) | built |
| `anviltest` | A private Anvil for one test (ADR 0071): mining on demand, snapshots, reorgs and the base fee, and `DeployToken` and `Mint`; each Anvil has its own chain | built |
| `ids` | Dropped: call `uuid.NewV7()` from `github.com/google/uuid`, or let Postgres 18 generate `uuidv7()` (ADR 0024) | dropped |
| `config` | Dropped: each service loads its own `DRIZZLE_` variables as `pg.LoadConfig` does; add a package if that gets repetitive (ADR 0024) | dropped |

## Rules

- `platform` never imports a service, a simulator or an app. `make lint` enforces it (ADR 0011).
- Money is `int64` minor units with an ISO 4217 code. Code never reads the system time directly; it takes a `clock.Clock`.

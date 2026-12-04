---
status: accepted
---

# Outbox, Debezium and Kafka images

Services write events to an `outbox` table in the same transaction as the state change (`platform/outbox`, `outbox.Insert`). Debezium reads the write-ahead log and turns each new row into one Kafka record. No service talks to Kafka to publish. `platform/kafka` is the franz-go consumer helper services use to read.

Images, pinned and never `latest`:

- **`apache/kafka:4.3.2`**, a single KRaft node, 1.5 GB limit and a 1 GB heap cap. Docker Hub (`hub.docker.com/v2/repositories/apache/kafka/tags`) lists 4.4.0 (2026-10-22) and 4.3.2 (2026-10-20), and `kafka.apache.org/community/downloads` lists 4.4.0, 4.3.2 and 4.2.2 as supported on 2026-12-04. We take the previous minor's latest patch for the same reason as ADR 0013: a major line that has had bug-fix releases. Moving to 4.4.x is a one-line tag change.
- **`quay.io/debezium/connect:3.7.1.Final`**, Kafka Connect with Debezium, 1 GB limit and a 512 MB heap cap. The tag was read from `quay.io/api/v1/repository/debezium/connect/tag/` on 2026-12-04 (newest stable; later tags are alphas). Debezium publishes there now, so the Docker Hub `debezium/connect` name is not used.

The connector (`deploy/compose/debezium/outbox.json`) captures only `public.outbox` with `pgoutput` and the outbox event router: `id` becomes the `id` header, `aggregate_id` the record key, `aggregate_type` the topic `drizzle.<aggregate_type>.v1`, `payload` the record value, and `event_type` and `traceparent` become the `type` and `traceparent` headers. The key goes through `StringConverter` and the value through Kafka's `ByteArrayConverter`, so the protobuf bytes arrive unchanged. `snapshot.mode` is `no_data`: the connector streams from the replication slot and never re-publishes rows that were already in the table. `extended.headers.enabled` is `false` so records carry only the headers consumers use.

The database user and password are not in the connector file: it reads `${env:DRIZZLE_PG_USER}` and `${env:DRIZZLE_PG_PASSWORD}` through Connect's `EnvVarConfigProvider`, enabled with `CONNECT_CONFIG_PROVIDERS` on the Connect container, which gets the same two variables as the Postgres service. `make connector` registers the file with `PUT /connectors/<name>/config`, so running it twice is safe.

The integration test in `platform/outbox` proves the path against these images, with a non-default database password passed to Postgres and the connector through those variables: a committed row arrives with the right key, headers and bytes, a rolled-back transaction produces nothing, and the daily prune's `DELETE` produces nothing on the account topic or on the raw `ledger.public.outbox` topic (no record, no tombstone), the connector and its task stay `RUNNING`, and a later insert still arrives. The router drops deletes by itself, so no tombstone setting is needed.

`platform/outbox` depends directly on `github.com/google/uuid` for event IDs (UUIDs by the project's rules). It was already an indirect dependency through testcontainers, and it is accepted here as a direct one. `Insert` refuses an event with a nil ID, an empty aggregate ID, event type or payload, or an aggregate type that is not a legal topic fragment (`^[a-z][a-z0-9_]*$`), before it touches the transaction.

Kafka creates topics on first write with 3 partitions (`num.partitions`) and replication factor 1.

## Considered Options

- **A polling relay in `platform/outbox`:** works without Kafka Connect, but it is code we would own, adds a second writer path, and loses the WAL's ordering guarantee. The router handled raw bytes, headers and deletes, so the fallback was not needed.
- **`confluentinc/confluent-local` or a Bitnami image:** a vendor image where the Apache project ships its own. Rejected; the official image needs no extra configuration scripts.
- **Debezium's `BinaryDataConverter`:** also passes bytes through, but the Kafka-bundled `ByteArrayConverter` does the same with no Debezium-specific class. Switch only if heartbeat or schema-change topics are ever enabled, which `ByteArrayConverter` cannot serialize.
- **One connector per service database now:** M0 has one connector definition, named `outbox-ledger`, for the `ledger` database. Each service adds its own copy with its own database, slot and publication name when it gets an outbox table.

## Consequences

- The connector is not registered by `make up`: it needs a database that already has the `outbox` table, and none does until M1. `make connector` registers it by hand against a running stack.
- With `snapshot.mode` `no_data`, rows committed before the connector is created are never published. Create the connector before the first event is written, or republish by hand.
- Delivery is at least once. After a Connect restart the connector can re-send records from up to the offset flush interval (60 s by default), so consumers must be idempotent; the `inbox` table does that, keyed by the `id` header.
- A connector slot that is down retains WAL without limit. The lag metric and alert come with the observability work.
- Each image tag lives in two places, the compose file and the constants at the top of `platform/outbox/outboxtest` (the stack that `platform/outbox`'s test and the ledger's Kafka test share, ADR 0022), so a Kafka, Connect or Postgres upgrade changes both.
- `franz-go` is pinned at v1.21.7: v1.22 raises the module's Go version to 1.26, and the module stays on Go 1.25. The integration test starts its own Kafka, Connect and Postgres through `testcontainers-go`, so it needs about 3 GB of free Docker memory.
- Measured with one connector and one event: Kafka about 430 MiB, Connect about 820 MiB (before lowering the heap cap from 640 MB to 512 MB), Postgres about 50 MiB.

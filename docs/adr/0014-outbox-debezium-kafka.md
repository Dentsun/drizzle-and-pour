---
status: accepted
---

# Outbox, Debezium and Kafka images

Services write events to an `outbox` table in the same transaction as the state change (`platform/outbox`, `outbox.Insert`). Debezium reads the write-ahead log and turns each new row into one Kafka record. No service talks to Kafka to publish. `platform/kafka` is the franz-go consumer helper services use to read.

Images, pinned and never `latest`:

- **`apache/kafka:4.3.2`**, a single KRaft node, 1.5 GB limit and a 1 GB heap cap. Docker Hub (`hub.docker.com/v2/repositories/apache/kafka/tags`) lists 4.4.0 (2026-10-22) and 4.3.2 (2026-10-20), and `kafka.apache.org/community/downloads` lists 4.4.0, 4.3.2 and 4.2.2 as supported on 2026-12-04. We take the previous minor's latest patch for the same reason as ADR 0013: a major line that has had bug-fix releases. Moving to 4.4.x is a one-line tag change.
- **`quay.io/debezium/connect:3.7.1.Final`**, Kafka Connect with Debezium, 1 GB limit and a 512 MB heap cap. The tag was read from `quay.io/api/v1/repository/debezium/connect/tag/` on 2026-12-04 (newest stable; later tags are alphas). Debezium publishes there now, so the Docker Hub `debezium/connect` name is not used.

The connector (`deploy/compose/debezium/outbox.json`) captures only `public.outbox` with `pgoutput` and the outbox event router: `id` becomes the `id` header, `aggregate_id` the record key, `aggregate_type` the topic `drizzle.<aggregate_type>.v1`, `payload` the record value, and `event_type` and `traceparent` become the `type` and `traceparent` headers. The key goes through `StringConverter` and the value through Kafka's `ByteArrayConverter`, so the protobuf bytes arrive unchanged. `snapshot.mode` is `no_data`: the connector streams from the replication slot and never re-publishes rows that were already in the table. `extended.headers.enabled` is `false` so records carry only the headers consumers use.

The integration test in `platform/outbox` proves the path against these images: a committed row arrives with the right key, headers and bytes, a rolled-back transaction produces nothing, and the daily prune's `DELETE` produces no record and no tombstone. The router drops deletes by itself, so no tombstone setting is needed.

Kafka creates topics on first write with 3 partitions (`num.partitions`) and replication factor 1.

## Considered Options

- **A polling relay in `platform/outbox`:** works without Kafka Connect, but it is code we would own, adds a second writer path, and loses the WAL's ordering guarantee. The router handled raw bytes, headers and deletes, so the fallback was not needed.
- **`confluentinc/confluent-local` or a Bitnami image:** a vendor image where the Apache project ships its own. Rejected; the official image needs no extra configuration scripts.
- **Debezium's `BinaryDataConverter`:** also passes bytes through, but the Kafka-bundled `ByteArrayConverter` does the same with no Debezium-specific class. Switch only if heartbeat or schema-change topics are ever enabled, which `ByteArrayConverter` cannot serialize.
- **One connector per service database now:** M0 has one connector definition, named `outbox-ledger`, for the `ledger` database. Each service adds its own copy with its own database, slot and publication name when it gets an outbox table.

## Consequences

- The connector is not registered by `make up`: it needs a database that already has the `outbox` table, and none does until M1. `make connector` registers it by hand against a running stack.
- A connector slot that is down retains WAL without limit. The lag metric and alert come with the observability work.
- The Kafka and Connect image tags appear in `deploy/compose/compose.kafka.yml` and in `platform/outbox`'s integration test. Change them together.
- `franz-go` is pinned at v1.21.7: v1.22 raises the module's Go version to 1.26, and the module stays on Go 1.25. The integration test starts its own Kafka, Connect and Postgres through `testcontainers-go`, so it needs about 3 GB of free Docker memory.
- Measured with one connector and one event: Kafka about 430 MiB, Connect about 820 MiB (before lowering the heap cap from 640 MB to 512 MB), Postgres about 50 MiB.

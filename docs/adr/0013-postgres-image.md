---
status: accepted
---

# Postgres 18.7 on Debian (`postgres:18.7-trixie`)

One Postgres server runs every service database. Compose and the integration tests both use the official image `postgres:18.7-trixie`, pinned to the exact minor and base release, never `latest`. The tag was read from Docker Hub (`hub.docker.com/v2/repositories/library/postgres/tags?name=18.7`, tag pushed 2026-11-26) and the version status from `endoflife.date/api/postgresql.json` on 2026-12-04: 18.7 is the newest 18 release, supported until November 2030.

The server starts with `wal_level=logical`, `max_wal_senders=10` and `max_replication_slots=10` so Debezium can read each database's outbox later. The container is limited to 1.5 GB. An init script creates the eight databases (`ledger`, `policy`, `card_auth`, `accounts`, `pour`, `treasury`, `signer`, `recon`) when the data volume is first created. `make migrate` runs goose over each `services/<name>/db/migrations` that holds `.sql` files, against the database of the same name (`accounts-api` maps to `accounts`, hyphens to underscores).

## Considered Options

- **Postgres 19.0:** released 2026-11-16 and on Docker Hub since 2026-11-23, with no minor release yet. The ledger's guarantees rest on the database, so we take the major that has had bug-fix releases. Revisit when 19.2 or later ships; it is a one-line tag change.
- **Alpine variant (`18.7-alpine3.24`):** smaller, but uses musl, which has no real locale collation. Debian's glibc matches what most production Postgres runs. Image size does not count against the memory limit. Rejected.
- **A floating tag (`18`, `latest`):** a pull could change the server between two runs. Rejected.

## Consequences

- Postgres 18 images keep data in `/var/lib/postgresql/18/docker`, so the volume mounts at `/var/lib/postgresql`.
- The image tag appears in `deploy/compose/compose.postgres.yml` and in `platform/pg`'s integration test. Change both together.
- `testcontainers-go` is pinned at v0.44.0: v0.45 raises the module's Go version to 1.26, and the module stays on Go 1.25.

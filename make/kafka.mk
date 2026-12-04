# Kafka and Debezium (ADR 0014). The connector needs a service database that already has an outbox table.
DRIZZLE_CONNECT_PORT ?= 19083

.PHONY: connector

connector:
	curl -fsS -X POST -H 'Content-Type: application/json' --data @deploy/compose/debezium/outbox.json http://localhost:$(DRIZZLE_CONNECT_PORT)/connectors

# Kafka and Debezium (ADR 0014). The connector needs a service database that already has an outbox table.
DRIZZLE_CONNECT_PORT ?= 19083
CONNECTOR_NAME ?= outbox-ledger

.PHONY: connector

# PUT creates or updates, so this can be re-run; curl retries until Connect is up.
connector:
	curl -fsS --retry 10 --retry-connrefused --retry-delay 3 -X PUT -H 'Content-Type: application/json' \
		--data @deploy/compose/debezium/outbox.json http://localhost:$(DRIZZLE_CONNECT_PORT)/connectors/$(CONNECTOR_NAME)/config

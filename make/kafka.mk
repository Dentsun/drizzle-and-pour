# Kafka and Debezium (ADR 0014). A connector needs its service database to exist already with an outbox table, so run
# the service's migrations first (make migrate). Each service database has its own connector file, with its own slot,
# publication and topic prefix; CONNECTOR_NAME and CONNECTOR_FILE pick one.
DRIZZLE_CONNECT_PORT ?= 19083
CONNECTOR_NAME ?= outbox-ledger
CONNECTOR_FILE ?= deploy/compose/debezium/outbox.json

.PHONY: connector connectors

# PUT creates or updates, so this can be re-run; curl retries until Connect is up.
connector:
	curl -fsS --retry 10 --retry-connrefused --retry-delay 3 -X PUT -H 'Content-Type: application/json' \
		--data @$(CONNECTOR_FILE) http://localhost:$(DRIZZLE_CONNECT_PORT)/connectors/$(CONNECTOR_NAME)/config

# Every service that publishes events.
connectors:
	$(MAKE) connector CONNECTOR_NAME=outbox-ledger CONNECTOR_FILE=deploy/compose/debezium/outbox.json
	$(MAKE) connector CONNECTOR_NAME=outbox-accounts CONNECTOR_FILE=deploy/compose/debezium/outbox-accounts.json
	$(MAKE) connector CONNECTOR_NAME=outbox-card-auth CONNECTOR_FILE=deploy/compose/debezium/outbox-card-auth.json

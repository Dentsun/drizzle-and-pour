# End-to-end scenarios (ADR 0048). Compose runs Postgres, Kafka and Kafka Connect, plus the observability stack so the
# trace tests can read Tempo (ADR 0049); the test binary builds and starts the services as host processes, exporting
# their traces to the Collector. The init scripts run once per data volume, so after pulling a change that adds a
# database or role, run `make down` first. The stack is left up afterwards; `make down` removes it and its volumes.
OTLP_ENDPOINT = http://127.0.0.1:$${DRIZZLE_OTLP_HTTP_PORT:-4318}
# Roomy card-auth budgets: the 20-tap same-card race must not become a timeout test (latency is gated by make load at
# the production 80/20/30ms). The deadline stays under network-sim's 2s reply timeout.
CARD_AUTH_ROOMY = DRIZZLE_CARD_AUTH_DEADLINE=1500ms DRIZZLE_CARD_AUTH_POLICY_BUDGET=600ms DRIZZLE_CARD_AUTH_LEDGER_BUDGET=600ms

.PHONY: test-e2e
test-e2e:
	$(MAKE) up STACKS="postgres kafka obs"
	$(MAKE) migrate
	$(MAKE) connectors
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) $(CARD_AUTH_ROOMY) go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/...

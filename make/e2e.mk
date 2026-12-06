# End-to-end scenarios (ADR 0048). Compose runs Postgres, Kafka and Kafka Connect, plus the observability stack so the
# trace tests can read Tempo (ADR 0049); the test binary builds and starts the services as host processes, exporting
# their traces to the Collector. The init scripts run once per data volume, so after pulling a change that adds a
# database or role, run `make down` first. The stack is left up afterwards; `make down` removes it and its volumes.
OTLP_ENDPOINT = http://127.0.0.1:$${DRIZZLE_OTLP_HTTP_PORT:-4318}

.PHONY: test-e2e
test-e2e:
	$(MAKE) up STACKS="postgres kafka obs"
	$(MAKE) migrate
	$(MAKE) connectors
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/...

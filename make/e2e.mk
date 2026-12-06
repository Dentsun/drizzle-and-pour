# End-to-end scenarios (ADR 0048). Compose runs Postgres, Kafka and Kafka Connect, Temporal for pour's day close, and the
# observability stack so the trace tests can read Tempo (ADR 0049); the test binary builds and starts the services as
# host processes, exporting their traces to the Collector. The init scripts run once per data volume, so after pulling a
# change that adds a database or role, run `make down` first. The stack is left up afterwards; `make down` removes it
# and its volumes.
#
# DRIZZLE_E2E_EXTERNAL=1 make test-e2e runs the same scenarios against the services stack instead (ADR 0057): the
# services are containers, migrations and connectors are applied by its one-shot jobs, and the test binary starts
# nothing. The stack is left up; `make down STACKS="postgres kafka temporal obs services"` removes it.
OTLP_ENDPOINT = http://127.0.0.1:$${DRIZZLE_OTLP_HTTP_PORT:-4318}
# Roomy card-auth budgets: the 20-tap same-card race must not become a timeout test (latency is gated by make load at
# the production 80/20/30ms). The deadline stays under network-sim's 2s reply timeout.
CARD_AUTH_ROOMY = DRIZZLE_CARD_AUTH_DEADLINE=1500ms DRIZZLE_CARD_AUTH_POLICY_BUDGET=600ms DRIZZLE_CARD_AUTH_LEDGER_BUDGET=600ms
E2E_EXTERNAL_STACKS = postgres kafka temporal obs services

.PHONY: test-e2e
ifeq ($(DRIZZLE_E2E_EXTERNAL),1)
# The shop's acquirer key is random per run and reaches both the container and the test binary.
test-e2e:
	merchant=$$(openssl rand -hex 16); export DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=SHOP30000000001=$$merchant $(CARD_AUTH_ROOMY); \
	$(MAKE) up STACKS="$(E2E_EXTERNAL_STACKS)" && \
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) DRIZZLE_E2E_EXTERNAL=1 go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/...
else
test-e2e:
	$(MAKE) up STACKS="postgres kafka temporal obs"
	$(MAKE) migrate
	$(MAKE) connectors
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) $(CARD_AUTH_ROOMY) go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/...
endif

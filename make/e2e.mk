# End-to-end scenarios (ADR 0048). Compose runs Postgres, Kafka and Kafka Connect, Temporal for pour's day close, the
# observability stack so the trace tests can read Tempo (ADR 0049), Anvil with the mock token, and the signer; the test
# binary builds and starts the other services as host processes, exporting their traces to the Collector (host-stack in
# services.mk brings the containers up, and make load shares it). The init scripts run once per data volume, so after
# pulling a change that adds a database or role, run `make down` first. The stack is left up afterwards.
#
# DRIZZLE_E2E_EXTERNAL=1 make test-e2e runs the same scenarios against the services stack instead (ADR 0057): the
# services are containers, migrations and connectors are applied by its one-shot jobs, and the test binary starts
# nothing. Treasury exits at boot when no token is deployed, so the chain stack is brought up and waited for first.
#
# After either mode, remove everything with all the stacks named, the services file included, or the signer container
# and its token volume stay behind: make down STACKS="postgres kafka temporal obs chain services"
OTLP_ENDPOINT = http://127.0.0.1:$${DRIZZLE_OTLP_HTTP_PORT:-4318}
# Roomy card-auth budgets: the 20-tap same-card race must not become a timeout test (latency is gated by make load at
# the production 80/20/30ms). The deadline stays under network-sim's 2s reply timeout.
CARD_AUTH_ROOMY = DRIZZLE_CARD_AUTH_DEADLINE=1500ms DRIZZLE_CARD_AUTH_POLICY_BUDGET=600ms DRIZZLE_CARD_AUTH_LEDGER_BUDGET=600ms
E2E_EXTERNAL_STACKS = postgres kafka temporal obs chain services
# The suite signs every customer up from one address, past accounts-api's per-address burst of 20 (the harness sets the
# same value when it starts the services itself).
ACCOUNTS_ROOMY = DRIZZLE_ACCOUNTS_IP_BURST=10000

.PHONY: test-e2e
ifeq ($(DRIZZLE_E2E_EXTERNAL),1)
# The shop's acquirer key is random per run and reaches both the container and the test binary.
test-e2e:
	merchant=$$(openssl rand -hex 16); export DRIZZLE_NETWORK_SIM_MERCHANT_KEYS=SHOP30000000001=$$merchant $(CARD_AUTH_ROOMY) $(ACCOUNTS_ROOMY); \
	$(MAKE) up STACKS=chain && \
	DRIZZLE_CHAIN_RPC_URL=http://anvil:8545 $(MAKE) up STACKS="$(E2E_EXTERNAL_STACKS)" && \
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) DRIZZLE_E2E_EXTERNAL=1 go test -tags e2e -count=1 -v -timeout 25m ./test/e2e/...
else
# The second go test starts card-auth again at its production budgets for the same-card race alone.
test-e2e:
	$(MAKE) host-stack
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) $(CARD_AUTH_ROOMY) go test -tags e2e -count=1 -v -timeout 25m ./test/e2e/...
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) go test -tags e2e -count=1 -v -timeout 10m -run '^TestScenario_RaceLastFunds_AtMostOneApprovalAtProductionBudgets$$' ./test/e2e/...
endif

# The same-card burst report (the three TestAuth_SameCardBurst_ tests, ADR 0109): twenty taps on one card at card-auth's
# production budgets (80/20/30 ms, the mark's 250 ms), logged with each tap's trace. The tests skip when any budget
# variable is set or DRIZZLE_E2E_EXTERNAL=1, which is why neither make test-e2e run reaches them; this target starts
# card-auth from the defaults, so it needs the host stack and a shell without those variables. It reports, it does not
# gate latency. Run it on its own: it leaves the stack up like make test-e2e.
.PHONY: test-burst-report
test-burst-report:
	@test -z "$$DRIZZLE_E2E_EXTERNAL$$DRIZZLE_CARD_AUTH_DEADLINE$$DRIZZLE_CARD_AUTH_POLICY_BUDGET$$DRIZZLE_CARD_AUTH_LEDGER_BUDGET$$DRIZZLE_CARD_AUTH_MARK_BUDGET" || { echo "unset DRIZZLE_E2E_EXTERNAL and the DRIZZLE_CARD_AUTH_*_BUDGET and _DEADLINE variables: the burst report needs card-auth's defaults"; exit 1; }
	$(MAKE) host-stack
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) go test -tags e2e -count=1 -v -timeout 25m -run '^TestAuth_SameCardBurst_' ./test/e2e/...

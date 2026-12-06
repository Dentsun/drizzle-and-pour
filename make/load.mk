# The load run (ADR 0049): 100 authorizations a second for 5 minutes through network-sim against the real services,
# failing on any missed latency threshold, error, decline or broken ledger invariant. The report is JSON in
# test/load/results/latest.json (DRIZZLE_LOAD_RESULTS moves it). Traces are sampled at 1% so Tempo is not flooded with
# thirty thousand of them; metrics are not sampled. DRIZZLE_LOAD_RATE, DRIZZLE_LOAD_SECONDS and DRIZZLE_LOAD_CARDS
# shorten or reshape a run. The stack is left up afterwards; `make down` removes it. Temporal is in the stack because the harness starts pour.
.PHONY: load
load:
	$(MAKE) up STACKS="postgres kafka temporal obs"
	$(MAKE) migrate
	$(MAKE) connectors
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) OTEL_TRACES_SAMPLER=parentbased_traceidratio OTEL_TRACES_SAMPLER_ARG=0.01 \
		go test -tags load -count=1 -v -timeout 20m ./test/load/...

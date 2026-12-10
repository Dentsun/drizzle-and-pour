# The load run (ADR 0049): 100 authorizations a second for 5 minutes through network-sim against the real services,
# failing on any missed latency threshold, error, decline or broken ledger invariant. The report is JSON in
# test/load/results/latest.json (DRIZZLE_LOAD_RESULTS moves it). Traces are sampled at 1% so Tempo is not flooded with
# thirty thousand of them; metrics are not sampled. DRIZZLE_LOAD_RATE, DRIZZLE_LOAD_SECONDS and DRIZZLE_LOAD_CARDS
# shorten or reshape the main run. After it, a same-card burst (BurstTarget in test/load/gate.go) taps one card funded for
# one: it must give one approval and a 51 for every other tap, and meet its own p99. Its shape is fixed; the one report
# holds both runs. The stack is left up afterwards; `make down` removes it. The harness starts pour and treasury, so Temporal, the chain and the signer container are in the stack too (host-stack).
.PHONY: load
load:
	$(MAKE) host-stack
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) OTEL_TRACES_SAMPLER=parentbased_traceidratio OTEL_TRACES_SAMPLER_ARG=0.01 \
		go test -tags load -count=1 -v -timeout 20m ./test/load/...

# The chaos suite (test/chaos, build tag chaos): treasury is started with DRIZZLE_TREASURY_CRASH_POINT=after_submit, dies
# right after its settlement transaction reaches the node and before it records it, is restarted by the test, and the
# day still pays once (INV-7). Host-process mode only: the harness must own the treasury process to kill and restart it,
# so it needs the same stack as make test-e2e (host-stack) and its service ports free. Like make test-e2e it gives
# card-auth roomy budgets, so the one tap is not a latency test on a loaded machine.
#
# Run it on a fresh stack: an end-to-end run leaves a settlement no close ever posted (the unknown-recipient scenario),
# so the chain holds less than the books and every later recon run finds an asset break. Between the two:
# make down STACKS="postgres kafka temporal obs chain services"
.PHONY: test-chaos
test-chaos:
	$(MAKE) host-stack
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) $(CARD_AUTH_ROOMY) go test -tags chaos -count=1 -v -timeout 15m ./test/chaos/...

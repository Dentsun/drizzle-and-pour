# The chaos suite (test/chaos, build tag chaos) kills a service at its crash point (platform/crashpoint), restarts it and
# checks the money still moves exactly once:
# - treasury, DRIZZLE_TREASURY_CRASH_POINT=after_submit: dies right after its settlement transaction reaches the node and
#   before it records it; the day still pays once (INV-7).
# - ledger, DRIZZLE_LEDGER_CRASH_POINT=after_commit_before_reply: dies after a hold commits and before PlaceHold replies,
#   inside a burst of taps; retries get the stored replies and the stored hold, never a second hold (INV-5, INV-6).
# - pour, DRIZZLE_POUR_CRASH_POINT=mid_clearing_file: dies halfway through posting a clearing file of purchases and refunds,
#   after the ledger commits a record and before pour marks it posted; the restarted close posts each record once under its
#   clr:<file_id>:<seq> key, and the net is the file's trailer (INV-5, INV-1, INV-2).
# Each test starts its own host processes and waits out settlements and the ledger's invariant interval, hence 40m.
# Host-process mode only: the harness must own the process to kill and restart it, so it needs the same stack as make
# test-e2e (host-stack) and its service ports free. Like make test-e2e it gives card-auth roomy budgets, so the taps
# are not a latency test on a loaded machine.
#
# Run it on a fresh stack: an end-to-end run leaves a settlement no close ever posted (the unknown-recipient scenario),
# so the chain holds less than the books and every later recon run finds an asset break. Between the two:
# make down STACKS="postgres kafka temporal obs chain services"
.PHONY: test-chaos
test-chaos:
	$(MAKE) host-stack
	OTEL_EXPORTER_OTLP_ENDPOINT=$(OTLP_ENDPOINT) $(CARD_AUTH_ROOMY) go test -tags chaos -count=1 -v -timeout 40m ./test/chaos/...

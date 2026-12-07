# Browser tests for the dashboard (ADR 0086). They need the dashboard running and are not part of make test: bring it up
# with make up STACKS=chain, then DRIZZLE_CHAIN_RPC_URL=http://anvil:8545 make up STACKS="postgres kafka temporal obs chain services"
# (as make/e2e.mk does; the stream's Docker pass does this), then make test-ui. DRIZZLE_UI_BASE_URL points them at another dashboard (default http://127.0.0.1:8092); PW_HEADED=1 opens
# the browser. The browser itself is installed on the machine (npx playwright install chromium), not by this target.
.PHONY: test-ui
test-ui:
	cd test/ui && npm ci && npx playwright test

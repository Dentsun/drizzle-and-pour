# make demo (ADR 0093): the whole stack, then Ada's story through drizzlectl (scripts/demo.sh). The stack is the one
# test-e2e runs against (DRIZZLE_E2E_EXTERNAL=1 in e2e.mk): the chain first, because treasury exits at boot when no token is
# deployed, then everything with treasury pointed at the Anvil container. Running it again is safe: the script changes
# nothing a second time. Remove everything afterwards with every stack named, or the services stay up:
#   make down STACKS="postgres kafka temporal obs chain services"
DEMO_STACKS = postgres kafka temporal obs chain services

.PHONY: demo demo-check
demo:
	$(MAKE) up STACKS=chain
	DRIZZLE_CHAIN_RPC_URL=http://anvil:8545 $(MAKE) up STACKS="$(DEMO_STACKS)"
	mkdir -p "$(BIN)"
	go build -o "$(BIN)/" ./apps/drizzlectl/cmd/drizzlectl
	sh scripts/demo.sh

# The scripts' syntax, and no carriage returns (they break sh at run time): the demo and the nightly jobs that seed it
# (deploy/hosted/jobs) and the Compose fallback's scripts (deploy/hosted/compose). shellcheck is not in docs/environment.md, so sh -n alone.
DEMO_SCRIPTS = scripts/demo.sh $(wildcard deploy/hosted/jobs/*.sh deploy/hosted/compose/*.sh)
demo-check:
	@for f in $(DEMO_SCRIPTS); do \
	  sh -n "$$f" || exit 1; \
	  if [ "$$(tr -d '\r' < "$$f" | wc -c)" -ne "$$(wc -c < "$$f")" ]; then echo "$$f has CRLF line endings"; exit 1; fi; \
	done

test: demo-check

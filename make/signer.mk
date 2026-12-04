# SoftHSM signing tests (task 0.6): the softhsm tag needs cgo and libsofthsm2, so they run in a Linux container against Anvil.
COMPOSE_PROJECT_NAME ?= drizzle-and-pour
export COMPOSE_PROJECT_NAME
CHAIN_COMPOSE := docker compose -f deploy/compose/compose.chain.yml

.PHONY: test-int test-int-signer chain-down
test-int: test-int-signer

# Anvil is brought down afterwards even when the tests fail; the test status is kept.
test-int-signer:
	$(CHAIN_COMPOSE) up -d --wait anvil
	docker build --build-arg GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION) -f services/signer/Dockerfile.hsmtest -t $(COMPOSE_PROJECT_NAME)-signer-hsmtest .
	status=0; \
	docker run --rm --network $(COMPOSE_PROJECT_NAME)_default -e DRIZZLE_ANVIL_URL=http://anvil:8545 $(COMPOSE_PROJECT_NAME)-signer-hsmtest || status=$$?; \
	$(CHAIN_COMPOSE) down --volumes; \
	exit $$status

chain-down:
	$(CHAIN_COMPOSE) down --volumes

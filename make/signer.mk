# SoftHSM signing tests: the softhsm tag needs cgo and libsofthsm2, so they run in a Linux container against the Compose
# Anvil, with the token deployed at the default address.
COMPOSE_PROJECT_NAME ?= drizzle-and-pour
export COMPOSE_PROJECT_NAME
CHAIN_COMPOSE := docker compose -f deploy/compose/compose.chain.yml

.PHONY: test-int test-int-signer chain-down signer-image
test-int: test-int-signer

# Anvil is brought down afterwards even when the tests fail; the test status is kept.
test-int-signer:
	$(CHAIN_COMPOSE) up -d --wait --build anvil token-deploy
	docker build --build-arg GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION) -f services/signer/Dockerfile.hsmtest -t $(COMPOSE_PROJECT_NAME)-signer-hsmtest .
	status=0; \
	docker run --rm --network $(COMPOSE_PROJECT_NAME)_default -e DRIZZLE_ANVIL_URL=http://anvil:8545 $(COMPOSE_PROJECT_NAME)-signer-hsmtest || status=$$?; \
	$(CHAIN_COMPOSE) down --volumes; \
	exit $$status

chain-down:
	$(CHAIN_COMPOSE) down --volumes

# The signer's service image: SoftHSM2 and a cgo build for the build machine's architecture.
signer-image:
	docker build -f deploy/docker/signer.Dockerfile -t $(COMPOSE_PROJECT_NAME)-signer .

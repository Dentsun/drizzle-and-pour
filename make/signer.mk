# SoftHSM signing tests: the softhsm tag needs cgo and libsofthsm2, so they run in a Linux container against the Compose
# Anvil, with the token deployed at the default address.
COMPOSE_PROJECT_NAME ?= drizzle-and-pour
export COMPOSE_PROJECT_NAME
CHAIN_COMPOSE := docker compose -f deploy/compose/compose.chain.yml

.PHONY: test-int test-int-signer test-int-signer-arm64 chain-down signer-image signer-image-arm64
test-int: test-int-signer

# Anvil is brought down afterwards even when the tests fail; the test status is kept.
test-int-signer:
	$(CHAIN_COMPOSE) up -d --wait --build anvil token-deploy
	docker build --build-arg GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION) -f services/signer/Dockerfile.hsmtest -t $(COMPOSE_PROJECT_NAME)-signer-hsmtest .
	status=0; \
	docker run --rm --network $(COMPOSE_PROJECT_NAME)_default -e DRIZZLE_ANVIL_URL=http://anvil:8545 $(COMPOSE_PROJECT_NAME)-signer-hsmtest || status=$$?; \
	$(CHAIN_COMPOSE) down --volumes; \
	exit $$status

# The same tests in an arm64 container under QEMU (ADR 0097); Anvil stays amd64. Compiling and lint are slow under
# emulation, so the go test timeout is 20 minutes.
test-int-signer-arm64:
	$(CHAIN_COMPOSE) up -d --wait --build anvil token-deploy
	docker buildx build --platform linux/arm64 --load --build-arg GOLANGCI_LINT_VERSION=$(GOLANGCI_LINT_VERSION) -f services/signer/Dockerfile.hsmtest -t $(COMPOSE_PROJECT_NAME)-signer-hsmtest-arm64 .
	status=0; \
	docker run --rm --platform linux/arm64 --network $(COMPOSE_PROJECT_NAME)_default -e DRIZZLE_ANVIL_URL=http://anvil:8545 -e DRIZZLE_EXPECT_ARCH=arm64 -e GO_TEST_TIMEOUT=20m $(COMPOSE_PROJECT_NAME)-signer-hsmtest-arm64 || status=$$?; \
	$(CHAIN_COMPOSE) down --volumes; \
	exit $$status

chain-down:
	$(CHAIN_COMPOSE) down --volumes

# The signer's service image: SoftHSM2 and a cgo build for the build machine's architecture.
signer-image:
	docker build -f deploy/docker/signer.Dockerfile -t $(COMPOSE_PROJECT_NAME)-signer .

# The arm64 image, built natively inside an emulated arm64 build (the cgo signer is never cross-compiled). No manifest is
# pushed. The last step reads the shipped binary: the machine is aarch64 and the ELF machine is 0xB7 (EM_AARCH64).
signer-image-arm64:
	docker buildx build --platform linux/arm64 --load -f deploy/docker/signer.Dockerfile -t $(COMPOSE_PROJECT_NAME)-signer-arm64 .
	docker run --rm --platform linux/arm64 --entrypoint sh $(COMPOSE_PROJECT_NAME)-signer-arm64 -c 'test "$$(uname -m)" = aarch64 && test "$$(od -An -tx1 -j18 -N2 /signer | tr -d " ")" = b700'

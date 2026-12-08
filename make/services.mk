# The services stack (ADR 0057): images for the Drizzle services and the keys they need. The keys have no default, so
# the first `make up` that names the services stack writes random ones to a file Git ignores. To rotate them, delete
# that file and run `make down`: cards issued under the old PAN key stop resolving.
SERVICE_KEYS := deploy/compose/.env.services
COMPOSE_ENV = $(if $(filter services,$(STACKS)),--env-file $(SERVICE_KEYS))

# Compose builds an image only when it is missing, so up always rebuilds the images of the files it joins (the services,
# and the chain stack's token-deploy): what runs is what ships. Layer caching keeps an unchanged rebuild fast.
COMPOSE_UP_FLAGS = --build

# The services stack also mounts the dev mTLS certificates (certs.mk).
up: $(if $(COMPOSE_ENV),$(SERVICE_KEYS) certs)

# Compose only needs the variables to be set to read the file, so down takes placeholders and writes no key file.
down: COMPOSE_ENV =
down: export DRIZZLE_PAN_HMAC_KEY ?= unused
down: export DRIZZLE_ACCOUNTS_JWT_KEY ?= unused

$(SERVICE_KEYS):
	@umask 077; p=$$(openssl rand -hex 32) && j=$$(openssl rand -hex 32) && test -n "$$p" && test -n "$$j" && printf 'DRIZZLE_PAN_HMAC_KEY=%s\nDRIZZLE_ACCOUNTS_JWT_KEY=%s\n' "$$p" "$$j" > $@

# What the host-process runs (make test-e2e, make load) need running: the infrastructure, Anvil with the mock token, and the
# signer. The signer is the one service that is never a host process (it needs cgo and SoftHSM2 on Linux), so its container is
# started alone, after the migrations and the connectors, with --no-deps, so certs-init (its key copy, ADR 0117) runs just
# before it. Compose still reads every file the services file refers to, so the signer's file list names postgres, kafka
# and temporal too, and needs the key file to interpolate it.
# Teardown: make down STACKS="postgres kafka temporal obs chain services"
HOST_STACKS = postgres kafka temporal obs chain
SIGNER_STACKS = postgres kafka temporal chain services
SIGNER_FILES = $(addprefix -f deploy/compose/compose.,$(addsuffix .yml,$(SIGNER_STACKS)))

.PHONY: host-stack
host-stack: $(SERVICE_KEYS) certs
	$(MAKE) up STACKS="$(HOST_STACKS)"
	$(MAKE) migrate
	$(MAKE) connectors
	docker compose --env-file $(SERVICE_KEYS) $(SIGNER_FILES) run --rm --no-deps certs-init
	docker compose --env-file $(SERVICE_KEYS) $(SIGNER_FILES) up -d --wait --build --no-deps signer

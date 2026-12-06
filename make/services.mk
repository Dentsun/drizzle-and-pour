# The services stack (ADR 0057): images for the Drizzle services and the keys they need. The keys have no default, so
# the first `make up` or `make down` that names the services stack writes random ones to a file Git ignores. To rotate
# them, delete that file and run `make down`: cards issued under the old PAN key stop resolving.
SERVICE_KEYS := deploy/compose/.env.services
COMPOSE_ENV = $(if $(filter services,$(STACKS)),--env-file $(SERVICE_KEYS))

up down: $(if $(COMPOSE_ENV),$(SERVICE_KEYS))

$(SERVICE_KEYS):
	@umask 077; { echo "DRIZZLE_PAN_HMAC_KEY=$$(openssl rand -hex 32)"; echo "DRIZZLE_ACCOUNTS_JWT_KEY=$$(openssl rand -hex 32)"; } > $@

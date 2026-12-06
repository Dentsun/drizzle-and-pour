# Postgres stack and migrations (ADR 0013).
export COMPOSE_PROJECT_NAME ?= drizzle-and-pour

.PHONY: up down migrate test-int

up:
	docker compose $(COMPOSE_ENV) $(COMPOSE_FILES) up -d --wait $(COMPOSE_UP_FLAGS)

# -v removes the data volume, so the next `make up` re-runs the init scripts.
down:
	docker compose $(COMPOSE_ENV) $(COMPOSE_FILES) down -v

migrate:
	bash scripts/migrate.sh up

test-int:
	go test -p 4 -timeout $(TEST_TIMEOUT) -tags integration ./...

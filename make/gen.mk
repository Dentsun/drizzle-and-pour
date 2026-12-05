# Code generation: Buf first (it cleans gen/), then sqlc and oapi-codegen for each service that has a config.
.PHONY: gen check-gen

gen:
	buf generate
	for cfg in services/*/sqlc.yaml sims/*/sqlc.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && sqlc generate); done
	for cfg in services/*/api/oapi-codegen.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && oapi-codegen -config oapi-codegen.yaml openapi.yaml); done

# Fails when generated code does not match what the generators produce. sqlc diff covers each sqlc config;
# the REST code generated into services/*/internal/api is checked with the same git diff as gen/.
check-gen: gen
	@for cfg in $$(find services sims -name 'sqlc.y*ml'); do echo "sqlc diff -f $$cfg"; sqlc diff -f "$$cfg"; done
	@if [ -n "$$(git status --porcelain -- gen 'services/*/internal/api')" ]; then \
		echo "check-gen: generated code differs from the generators' output, run make gen and commit:"; \
		git status --porcelain -- gen 'services/*/internal/api'; exit 1; \
	fi

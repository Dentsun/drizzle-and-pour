# Code generation: Buf first (it cleans gen/), then sqlc and oapi-codegen for each service that has a config, then templ
# for each app's pages.
.PHONY: gen check-gen

gen:
	buf generate
	for cfg in services/*/sqlc.yaml sims/*/sqlc.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && sqlc generate); done
	for cfg in services/*/api/oapi-codegen.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && oapi-codegen -config oapi-codegen.yaml openapi.yaml); done
	for d in apps/*/internal/web; do [ -e "$$d" ] || continue; templ generate -path "$$d"; done

# Fails when generated code does not match what the generators produce. sqlc diff covers each sqlc config;
# the REST code generated into services/*/internal/api and the templ output in apps/*/internal/web are checked with the
# same git diff as gen/. The :(glob) pathspecs are needed: a plain services/*/internal/api matches no file under it.
check-gen: gen
	@for cfg in $$(find services sims -name 'sqlc.y*ml'); do echo "sqlc diff -f $$cfg"; sqlc diff -f "$$cfg"; done
	@if [ -n "$$(git status --porcelain -- gen ':(glob)services/*/internal/api/**' ':(glob)apps/*/internal/web/**')" ]; then \
		echo "check-gen: generated code differs from the generators' output, run make gen and commit:"; \
		git status --porcelain -- gen ':(glob)services/*/internal/api/**' ':(glob)apps/*/internal/web/**'; exit 1; \
	fi

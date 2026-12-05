# Code generation: Buf first (it cleans gen/), then sqlc for each service that has a sqlc.yaml.
.PHONY: gen check-gen

gen:
	buf generate
	for cfg in services/*/sqlc.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && sqlc generate); done

# Fails when generated code does not match what the generators produce. sqlc diff covers each sqlc config.
check-gen: gen
	@for cfg in $$(find services -name 'sqlc.y*ml'); do echo "sqlc diff -f $$cfg"; sqlc diff -f "$$cfg"; done
	@if [ -n "$$(git status --porcelain -- gen)" ]; then \
		echo "check-gen: gen/ differs from the generators' output, run make gen and commit:"; \
		git status --porcelain -- gen; exit 1; \
	fi

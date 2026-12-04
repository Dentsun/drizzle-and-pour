# Code generation: Buf first (it cleans gen/), then sqlc for each service that has a sqlc.yaml.
.PHONY: gen

gen:
	buf generate
	for cfg in services/*/sqlc.yaml; do [ -e "$$cfg" ] || continue; (cd "$$(dirname "$$cfg")" && sqlc generate); done

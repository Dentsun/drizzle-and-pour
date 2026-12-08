# ADR 0011: fail when a component directory has no depguard rule.
.PHONY: check-boundaries check-contracts check-scripts
check-boundaries:
	@bash scripts/check-boundaries.sh

# ADR 0038: every OpenAPI contract must generate Go code. The output is discarded, never committed.
check-contracts:
	@status=0; \
	for spec in $$(find sims services apps -name '*.openapi.yaml' -o -name openapi.yaml); do \
		echo "oapi-codegen $$spec"; \
		oapi-codegen -generate types,chi-server,strict-server -package contract "$$spec" > /dev/null || status=1; \
	done; \
	exit $$status

# Every tracked shell script must parse, with the shell its shebang names (sh -n alone would reject a bash script).
check-scripts:
	@status=0; for f in $$(git ls-files '*.sh'); do \
		case "$$(head -n 1 "$$f")" in *bash*) sh=bash ;; *) sh=sh ;; esac; \
		$$sh -n "$$f" || { echo "check-scripts: $$f does not parse as $$sh"; status=1; }; \
	done; exit $$status

lint: check-boundaries check-contracts check-scripts

# ADR 0011: fail when a component directory has no depguard rule.
.PHONY: check-boundaries check-contracts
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

lint: check-boundaries check-contracts

# ADR 0011: fail when a component directory has no depguard rule.
.PHONY: check-boundaries
check-boundaries:
	@bash scripts/check-boundaries.sh

lint: check-boundaries

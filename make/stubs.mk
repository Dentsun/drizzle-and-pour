# Targets nobody owns yet. Each fails loudly so nothing silently passes; the owning step replaces its line.
.PHONY: up down demo gen test-int test-e2e test-chaos load
up down:; @echo "$@: not built until step 0.2"; exit 1
gen:; @echo "gen: not built until step 0.3"; exit 1
test-int:; @echo "test-int: not built until step 0.2"; exit 1
test-e2e test-chaos load:; @echo "$@: not built until a later milestone"; exit 1
demo:; @echo "demo: not built until milestone M7"; exit 1

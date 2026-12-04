# Targets nobody owns yet. Each fails loudly so nothing silently passes; the owning step replaces its line.
.PHONY: demo gen test-e2e test-chaos load
gen:; @echo "gen: not built until step 0.3"; exit 1
test-e2e test-chaos load:; @echo "$@: not built until a later milestone"; exit 1
demo:; @echo "demo: not built until milestone M7"; exit 1

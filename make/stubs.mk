# Targets nobody owns yet. Each fails loudly so nothing silently passes; the owning step replaces its line.
.PHONY: demo test-e2e test-chaos load
test-e2e test-chaos load:; @echo "$@: not built until a later milestone"; exit 1
demo:; @echo "demo: not built until milestone M7"; exit 1

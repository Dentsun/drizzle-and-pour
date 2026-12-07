# Targets nobody owns yet. Each fails loudly so nothing silently passes; the owning step replaces its line.
.PHONY: demo
demo:; @echo "demo: not built until milestone M7"; exit 1

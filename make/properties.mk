# Nightly scale of the ledger property tests (1000 random sequences each; 100 on every push). Needs Docker. Not run by CI by default.
.PHONY: properties-nightly
properties-nightly:
	RAPID_SEQUENCES=1000 go test -tags integration -run Property -count=1 -timeout 30m ./services/ledger/internal/service

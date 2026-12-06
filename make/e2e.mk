# End-to-end scenarios (ADR 0048). Compose runs only Postgres, Kafka and Kafka Connect; the test binary builds and starts
# the services as host processes. The init scripts run once per data volume, so after pulling a change that adds a
# database or role, run `make down` first. The stack is left up afterwards; `make down` removes it and its volumes.
.PHONY: test-e2e
test-e2e:
	$(MAKE) up STACKS="postgres kafka"
	$(MAKE) migrate
	$(MAKE) connectors
	go test -tags e2e -count=1 -v -timeout 15m ./test/e2e/...

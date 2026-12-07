# MockUSDC tests (task 4.1). The image has the sources and forge-std baked in, not bind-mounted: no path conversion on
# Windows, no root-owned files on Linux. forge-std is a submodule, so a fresh clone checks it out first.
.PHONY: test-contracts

contracts/lib/forge-std/src/Test.sol:
	git submodule update --init contracts/lib/forge-std

test-contracts: contracts/lib/forge-std/src/Test.sol
	docker build --target test -t $(COMPOSE_PROJECT_NAME)-contracts-test contracts
	docker run --rm $(COMPOSE_PROJECT_NAME)-contracts-test

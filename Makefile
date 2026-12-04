SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# Tool versions (ADR 0010). CI installs the same ones with `make tools`.
BUF_VERSION           := v1.76.0
SQLC_VERSION          := v1.31.1
GOOSE_VERSION         := v3.30.2
GOLANGCI_LINT_VERSION := 2.15.0

BIN := $(CURDIR)/bin
export PATH := $(BIN):$(PATH)

# Every step adds its own compose.<stack>.yml, so no step edits a shared file.
COMPOSE_FILES := $(addprefix -f ,$(wildcard deploy/compose/compose.*.yml))

RACE ?=

.PHONY: help tools lint test

help:
	@echo "targets: tools lint test up down demo gen test-int test-e2e test-chaos load"

tools:
	GOBIN=$(BIN) go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN=$(BIN) go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOBIN=$(BIN) go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	scripts/install-golangci-lint.sh $(GOLANGCI_LINT_VERSION) $(BIN)

lint:
	@pkgs=$$(go list ./... 2>/dev/null) || { go list ./...; exit 1; }; \
	if [ -z "$$pkgs" ]; then echo "lint: no Go packages yet, skipping"; exit 0; fi; \
	golangci-lint run ./... && go vet ./...

# -race needs cgo, so it is off by default and on in CI: RACE=1 make test
test:
	go test $(if $(RACE),-race) ./...

-include make/*.mk

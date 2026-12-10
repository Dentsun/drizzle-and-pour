SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.DEFAULT_GOAL := help

# Tool versions (ADR 0010). CI installs the same ones with `make tools`.
BUF_VERSION                := v1.76.0
SQLC_VERSION               := v1.31.1
GOOSE_VERSION              := v3.30.2
GOLANGCI_LINT_VERSION      := 2.15.0
PROTOC_GEN_GO_VERSION      := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2
OAPI_CODEGEN_VERSION       := v2.9.0
# Newest templ that still declares go 1.25 (ADR 0058). Keep it equal to the github.com/a-h/templ line in go.mod.
TEMPL_VERSION              := v0.3.1020
# Compose passes it to the migrate image (compose.services.yml).
export GOOSE_VERSION

BIN := $(CURDIR)/bin
export PATH := $(BIN):$(PATH)

# Every step adds its own compose.<stack>.yml, so no step edits a shared file.
# STACKS limits up and down to some of them: make up STACKS="postgres temporal obs". The services stack is opt-in: an
# unset STACKS leaves it out (ADR 0057), so name it: make up STACKS="postgres kafka temporal obs services".
SERVICES_FILE := deploy/compose/compose.services.yml
STACKS ?=
COMPOSE_FILES := $(addprefix -f ,$(if $(STACKS),$(addprefix deploy/compose/compose.,$(addsuffix .yml,$(STACKS))),$(filter-out $(SERVICES_FILE),$(wildcard deploy/compose/compose.*.yml))))

RACE ?=

# Per test binary. Go's default is 10m, the same as the agent shell's cap, so a hang was cut off before Go could print where it hung (ADR 0068).
TEST_TIMEOUT ?= 5m

.PHONY: help tools lint test

help:
	@echo "targets: tools lint test certs up down connector connectors demo demo-check gen check-gen test-int test-e2e test-burst-report test-chaos load chain-down signer-image signer-image-arm64 test-int-signer-arm64 test-ui k3d-up k8s-secrets k8s-apply k8s-check k3d-down hosted-secrets hosted-render hosted-check hosted-down hosted-images hosted-compose-check hosted-compose-down"

# buf, sqlc, goose and oapi-codegen need Go 1.26 or newer; go install downloads it unless GOTOOLCHAIN=local.
tools:
	GOBIN="$(BIN)" go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN="$(BIN)" go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)
	GOBIN="$(BIN)" go install github.com/pressly/goose/v3/cmd/goose@$(GOOSE_VERSION)
	GOBIN="$(BIN)" go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN="$(BIN)" go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	GOBIN="$(BIN)" go install github.com/oapi-codegen/oapi-codegen/v2/cmd/oapi-codegen@$(OAPI_CODEGEN_VERSION)
	GOBIN="$(BIN)" GOTOOLCHAIN=auto go install github.com/a-h/templ/cmd/templ@$(TEMPL_VERSION)
	bash scripts/install-golangci-lint.sh $(GOLANGCI_LINT_VERSION) "$(BIN)"

lint:
	@pkgs=$$(go list ./... 2>/dev/null) || { go list ./...; exit 1; }; \
	if [ -z "$$pkgs" ]; then echo "lint: no Go packages yet, skipping"; exit 0; fi; \
	golangci-lint run ./... && go vet ./... && buf lint

# -race needs cgo, so it is off by default and on in CI: RACE=1 make test
test:
	go test -timeout $(TEST_TIMEOUT) $(if $(filter 1,$(RACE)),-race) ./...

-include make/*.mk

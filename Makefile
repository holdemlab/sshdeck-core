# sshdeck-core — common tasks. `make help` lists them.

BIN_DIR := $(abspath bin)

GOLANGCI_LINT_VERSION ?= v2.15.0
GOVULNCHECK_VERSION   ?= v1.10.0
GOLANGCI_LINT := $(BIN_DIR)/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOVULNCHECK   := $(BIN_DIR)/govulncheck-$(GOVULNCHECK_VERSION)

.DEFAULT_GOAL := help
.PHONY: help fmt lint test cross vuln check cover next-version clean

help: ## show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / {printf "  \033[36m%-13s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# The tools are built from source with the local Go, into bin/.
$(GOLANGCI_LINT):
	GOBIN=$(BIN_DIR) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	mv $(BIN_DIR)/golangci-lint $@

$(GOVULNCHECK):
	GOBIN=$(BIN_DIR) go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	mv $(BIN_DIR)/govulncheck $@

fmt: $(GOLANGCI_LINT) ## format all files
	$(GOLANGCI_LINT) fmt

lint: $(GOLANGCI_LINT) ## gofmt, vet, tidy and golangci-lint
	bash scripts/test.sh static
	$(GOLANGCI_LINT) run ./...

test: ## run the tests with the race detector
	bash scripts/test.sh test

cross: ## build for the other platforms and use the library from another module
	bash scripts/test.sh cross
	bash scripts/test.sh consumer

vuln: $(GOVULNCHECK) ## look for known vulnerabilities (needs network)
	$(GOVULNCHECK) ./...

check: lint test cross vuln ## everything CI checks on a pull request

cover: ## tests with a coverage report in coverage.html
	go test -coverpkg=./... -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html
	@go tool cover -func=coverage.out | tail -1

next-version: ## print the release the next merge would create
	@DRY_RUN=1 sh scripts/auto-tag.sh

clean: ## remove build output
	rm -rf bin .test-logs coverage.out coverage.html

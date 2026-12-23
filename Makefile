BINARY_NAME=fantasy-football-engine
VERSION=$(shell git describe --tags --always --dirty)

# Run Go and hk through mise so the versions pinned in .config/mise.toml are
# used (matching CI). Fall back to PATH without mise. The checks themselves are
# defined in .config/hk.pkl.
MISE_EXEC := $(if $(shell command -v mise 2>/dev/null),mise exec --)
GO := $(MISE_EXEC) go
HK := $(MISE_EXEC) hk

.PHONY: help build test test-coverage docker clean fmt lint lint-fix install-tools install-hooks check-all setup-dev deps run version

.DEFAULT_GOAL := help

build: ## Build the application
	$(GO) build -o $(BINARY_NAME) ./cmd/fantasy-football-engine

test: ## Run tests with the race detector
	$(HK) check --all --step go-test

test-coverage: ## Run tests with coverage
	$(GO) test -coverprofile=coverage.out ./...
	$(GO) tool cover -html=coverage.out -o coverage.html

docker: ## Build Docker image
	docker build -t $(BINARY_NAME):$(VERSION) -t $(BINARY_NAME):latest -f Containerfile .

clean: ## Clean build artifacts
	rm -f $(BINARY_NAME) coverage.out coverage.html

fmt: ## Format code
	$(HK) fix --all --step golangci-lint-fmt

lint: ## Run all linters
	$(HK) check --all --no-fail-fast --skip-step go-test

lint-fix: ## Run all linters and auto-fix issues
	$(HK) fix --all --no-fail-fast

install-tools: ## Install development tools (pinned by .config/mise.toml)
	mise install

check-all: fmt ## Format, then run all linters and tests
	$(HK) check --all --no-fail-fast

install-hooks: ## Install the pre-commit hook
	$(HK) install --mise

setup-dev: install-tools deps install-hooks ## Setup development environment
	@$(MAKE) help

deps: ## Tidy and download dependencies
	$(GO) mod tidy
	$(GO) mod download

run: ## Run the application with config.yaml
	$(GO) run ./cmd/fantasy-football-engine -config config.yaml

version: ## Show version
	@echo $(VERSION)

help: ## Show help
	@echo ''
	@echo 'Usage:'
	@echo '  make <target>'
	@echo ''
	@echo 'Targets:'
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / { printf "  %-15s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

BINARY_NAME=fantasy-football-engine
VERSION=$(shell git describe --tags --always --dirty)

# Promptfoo is pinned to the version the configs and README target; `@latest`
# drifts and can silently break the config schema.
PROMPTFOO_VERSION ?= 0.128.0
PROMPTFOO := npx --yes promptfoo@$(PROMPTFOO_VERSION)

# Run Go and hk through mise so the versions pinned in .config/mise.toml are
# used (matching CI). Fall back to PATH without mise. The checks themselves are
# defined in .config/hk.pkl.
MISE_EXEC := $(if $(shell command -v mise 2>/dev/null),mise exec --)
GO := $(MISE_EXEC) go
HK := $(MISE_EXEC) hk

.PHONY: help build test test-integration test-coverage docker clean fmt lint lint-fix install-tools install-hooks check-all setup-dev deps run version eval eval-smoke eval-baseline eval-view eval-last eval-validate

.DEFAULT_GOAL := help

build: ## Build the application
	$(GO) build -o $(BINARY_NAME) ./cmd/fantasy-football-engine

test: ## Run tests with the race detector
	$(HK) check --all --step go-test

# The image that compose.yml runs. Docker picks a free port on 127.0.0.1.
TEST_PG_IMAGE := pgvector/pgvector:0.8.7-pg16

# dash skips the EXIT trap on a signal, so Ctrl-C needs the second one. Postgres
# cannot stop while it creates its database, so it only gets a second to do so.
test-integration: ## Run all tests, with a throwaway Postgres
	@set -e; id=; \
	trap '[ -z "$$id" ] || docker stop -t 1 "$$id" >/dev/null' EXIT; \
	trap 'exit 1' HUP INT QUIT TERM; \
	id=$$(docker run -d --rm -e POSTGRES_PASSWORD=test -p 127.0.0.1::5432 --tmpfs /var/lib/postgresql/data $(TEST_PG_IMAGE)); \
	docker exec "$$id" timeout 60 sh -c 'until pg_isready -q -h 127.0.0.1 -U postgres; do sleep 0.5; done'; \
	addr=$$(docker port "$$id" 5432/tcp); \
	FF_TEST_DATABASE_URL="postgres://postgres:test@$$addr/postgres?sslmode=disable" $(GO) test -race -count=1 ./...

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

eval: ## Run full Promptfoo end-to-end MCP evaluation suite
	PF_PROMPTFOO_VERSION=$(PROMPTFOO_VERSION) node ./eval/scripts/run-eval.mjs $(PF_ARGS)

eval-smoke: ## Run fast 3-case Promptfoo smoke check
	PF_PROMPTFOO_VERSION=$(PROMPTFOO_VERSION) node ./eval/scripts/run-eval.mjs --smoke $(PF_ARGS)

eval-baseline: ## Record the newest pass rates (or RATES=<file>) as the baseline of later runs
	node ./eval/scripts/baseline.mjs $(RATES)

eval-view: ## Launch Promptfoo web UI and print the newest result artifact
	@ls -t eval/results/*.json 2>/dev/null | head -1 || true
	cd eval && $(PROMPTFOO) view -y

eval-last: ## Print the newest eval result artifact
	@ls -t eval/results/*.json 2>/dev/null | head -1

eval-validate: ## Validate Promptfoo configs and run unit tests
	node --test ./eval/assertions/mcp_assertions.test.mjs ./eval/providers/mcp_agent_provider.test.mjs ./eval/scripts/run-eval.test.mjs ./eval/scripts/baseline.test.mjs
	cd eval && $(PROMPTFOO) validate config -c promptfooconfig.yaml
	cd eval && $(PROMPTFOO) validate config -c promptfooconfig.agent.yaml
	cd eval && $(PROMPTFOO) validate config -c promptfooconfig.ci.yaml

version: ## Show version
	@echo $(VERSION)

help: ## Show help
	@echo ''
	@echo 'Usage:'
	@echo '  make <target>'
	@echo ''
	@echo 'Targets:'
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z_-]+:.*## / { printf "  %-17s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

# ReLab developer commands.
#
# `make check` is the gate every milestone has to pass and is what CI runs.

SHELL := /bin/bash
BIN := bin/relab
PKG := ./...
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -X main.version=$(VERSION)

# Point the integration tests at a PostgreSQL instance they may create and drop
# databases on. Unset, those tests skip rather than fail.
export RELAB_TEST_DSN ?= postgres://relab:relab@localhost:5432/postgres?sslmode=disable

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## Build the relab binary into bin/
	go build -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/relab

.PHONY: fmt
fmt: ## Format and fix imports
	gofmt -w .
	@command -v golangci-lint >/dev/null && golangci-lint fmt ./... || true

.PHONY: vet
vet: ## go vet
	go vet $(PKG)
	cd examples/bring-your-own && go vet ./...

.PHONY: lint
lint: ## golangci-lint
	golangci-lint run $(PKG)

.PHONY: test
test: ## Run every test, including the ones that need PostgreSQL
	go test -race -timeout 10m $(PKG)

.PHONY: test-unit
test-unit: ## Run only tests that need no database
	RELAB_TEST_DSN= go test -race -timeout 5m $(PKG)

.PHONY: scenarios
scenarios: ## Run every scenario in examples/scenarios as a regression suite
	go test -v -timeout 15m ./test/scenarios/

.PHONY: crash-tests
crash-tests: ## Run the process-level suite that SIGKILLs real worker binaries
	go test -v -timeout 15m ./test/process/

.PHONY: stress
stress: ## Run crash experiments with sub-second leases for a minute, under -race
	RELAB_STRESS_FOR=60s go test -race -v -timeout 5m ./test/stress/

.PHONY: vulns
vulns: ## Look for known vulnerabilities in what is built and shipped
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
	cd web && npm audit --omit=dev

.PHONY: module-tests
module-tests: ## Explore the handlers of a separate module through the public packages
	cd examples/bring-your-own && go test -v -timeout 5m ./...

.PHONY: explore
explore: build ## Crash an example at every point it has; needs $RELAB_DSN
	$(BIN) explore examples/effectful-keyed.yaml

.PHONY: check
check: vet lint test module-tests ## The milestone gate: vet, lint, and the full test suite

.PHONY: db-up
db-up: ## Start PostgreSQL via docker compose
	docker compose up -d postgres
	@echo "waiting for postgres..."
	@until docker compose exec -T postgres pg_isready -U relab >/dev/null 2>&1; do sleep 0.5; done

.PHONY: db-down
db-down: ## Stop and remove the compose stack and its volume
	docker compose down -v

.PHONY: migrate
migrate: build ## Apply migrations to $RELAB_DSN
	$(BIN) migrate

.PHONY: up
up: ## Start the whole stack (postgres, api, workers)
	docker compose up --build -d

.PHONY: down
down: ## Stop the whole stack
	docker compose down -v

.PHONY: clean
clean: ## Remove build output
	rm -rf bin dist coverage.out

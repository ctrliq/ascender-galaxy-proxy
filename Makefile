# Ascender Galaxy Proxy
#
# Go commands run from src/, where go.mod lives. Container commands run from
# the repo root and read configuration from .env (see .env.example).

SRC_DIR        := src
BINARY         := ascender_galaxy_proxy
SERVICE        := ascender-galaxy-proxy
LOCAL_PORT     ?= 8080
VERSION        ?= $(or $(shell git describe --tags --always --dirty 2>/dev/null),dev)
# Run a pinned golangci-lint through the local Go toolchain. Older releases
# cannot read the export data written by newer Go versions.
GOLANGCI_LINT_VERSION ?= v2.16.0
GOLANGCI_LINT  ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
COMPOSE        ?= docker compose

# Host port the container is published on. The environment wins over .env,
# matching Compose.
EXTERNAL_PORT  ?= $(or $(shell sed -n 's/^EXTERNAL_PORT=//p' .env 2>/dev/null),80)

.DEFAULT_GOAL := help

##@ General

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) }' $(MAKEFILE_LIST)

.PHONY: env
env: ## Create .env from .env.example if it does not exist
	@if [ -f .env ]; then echo ".env already exists"; else cp .env.example .env && echo "Created .env, set URL before starting"; fi

##@ Development

.PHONY: build
build: ## Build the proxy binary into src/
	cd $(SRC_DIR) && go build -ldflags "-X main.appVersion=$(VERSION)" -o $(BINARY) $(BINARY).go

.PHONY: run
run: build ## Build and run the binary locally on LOCAL_PORT, using .env
	@set -a; [ -f .env ] && . ./.env; set +a; \
		cd $(SRC_DIR) && ./$(BINARY) -port $(LOCAL_PORT)

.PHONY: test
test: ## Run tests (matches CI)
	cd $(SRC_DIR) && go test -v -count=1 -race ./...

.PHONY: cover
cover: ## Run tests and print a coverage summary
	cd $(SRC_DIR) && go test -count=1 -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1

.PHONY: vet
vet: ## Run go vet
	cd $(SRC_DIR) && go vet ./...

.PHONY: fmt
fmt: ## Format Go sources
	cd $(SRC_DIR) && gofmt -s -w .

.PHONY: lint
lint: ## Run golangci-lint (GOLANGCI_LINT_VERSION)
	cd $(SRC_DIR) && $(GOLANGCI_LINT) run

.PHONY: check
check: vet lint test ## Run everything CI runs

##@ Dependencies

.PHONY: tidy
tidy: ## Run go mod tidy
	cd $(SRC_DIR) && go mod tidy

.PHONY: update
update: ## Update all dependencies to latest minor/patch and tidy
	cd $(SRC_DIR) && go get -u ./... && go mod tidy

.PHONY: update-patch
update-patch: ## Update all dependencies to latest patch only and tidy
	cd $(SRC_DIR) && go get -u=patch ./... && go mod tidy

.PHONY: verify
verify: ## Verify module checksums
	cd $(SRC_DIR) && go mod verify

##@ Container

.PHONY: image
image: ## Build the container image
	$(COMPOSE) build

.PHONY: start
start: ## Build and start the container in the background
	$(COMPOSE) up --build -d

.PHONY: stop
stop: ## Stop and remove the container (keeps the cache volume)
	$(COMPOSE) down

.PHONY: restart
restart: ## Rebuild and restart the container
	$(MAKE) stop
	$(MAKE) start

.PHONY: logs
logs: ## Follow container logs
	$(COMPOSE) logs -f $(SERVICE)

.PHONY: status
status: ## Show container status
	$(COMPOSE) ps

.PHONY: health
health: ## Query the running proxy's health endpoint
	@curl -fsS http://localhost:$(EXTERNAL_PORT)/healthz && echo

.PHONY: metrics
metrics: ## Print the running proxy's Prometheus metrics
	@curl -fsS http://localhost:$(EXTERNAL_PORT)/metrics

##@ Cleanup

.PHONY: clean
clean: ## Remove build and coverage artifacts
	rm -f $(SRC_DIR)/$(BINARY) $(SRC_DIR)/coverage.out

.PHONY: clean-cache
clean-cache: ## Stop the container and delete its cache volume
	$(COMPOSE) down -v

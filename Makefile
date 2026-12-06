BINARY := ekravo-review
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILD_DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG := github.com/ekravo/Ekravo-review/v2
GOVULNCHECK_VERSION := v1.10.0
LDFLAGS := -s -w -X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.Date=$(BUILD_DATE)

.PHONY: help build test lint fmt vuln run check migrate cover clean docker docs-lint

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}'

build: ## Build bin/ekravo-review with version stamped from git
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/ekravo-review

test: ## Run the race-enabled test suite
	go test -race ./...

lint: ## Run go vet and check formatting
	go vet ./...
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

# Markdown lint needs npx; the shell checks do not, so they always run. CI
# runs the same three commands (see .github/workflows/ci.yml).
docs-lint: ## Lint Markdown and check relative links and documented keys
	@if command -v npx >/dev/null 2>&1; then \
		npx --yes markdownlint-cli2@0.24.2; \
	else \
		echo "docs-lint: npx not found, skipping markdownlint" >&2; \
	fi
	./scripts/check-docs.sh
	./scripts/check-links.sh

fmt: ## Format all Go sources
	gofmt -w .

# Pinned so a local scan matches CI.
vuln: ## Run govulncheck
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

run: ## Run the bot
	go run ./cmd/ekravo-review

check: ## Validate configuration and exit
	go run ./cmd/ekravo-review -check

migrate: ## Import legacy .processed_prs.json and exit
	go run ./cmd/ekravo-review -migrate

cover: ## Run tests with a coverage profile, summary, and per-package floor
	go test -race -covermode=atomic -coverprofile=coverage.out ./...
	@go tool cover -func=coverage.out | tail -1
	./scripts/check-coverage.sh coverage.out

clean: ## Remove build artifacts
	rm -rf bin coverage.out

docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
		--build-arg BUILD_DATE=$(BUILD_DATE) -t ekravo-review:$(VERSION) .

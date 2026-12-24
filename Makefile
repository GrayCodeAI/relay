# Canonical graycode-eco Makefile for Go LIBRARY repos.
# relay is a versioned Go library consumed by Reflect (no standalone binary).

# ---------------------------------------------------------------------------
# Project metadata
# ---------------------------------------------------------------------------
NAME      := relay

# ---------------------------------------------------------------------------
# Versioning — sourced only from VERSION.
# See https://github.com/GrayCodeAI/reflect/blob/main/docs/versioning.md.
# ---------------------------------------------------------------------------
VERSION := $(shell tr -d '[:space:]' < VERSION)
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
DATE    := $(shell date -u '+%Y-%m-%dT%H:%M:%SZ')

# No LDFLAGS — relay is a library; the version comes from the VERSION file
# via go:embed (version.go), not from linker-injected package-main vars.

# ---------------------------------------------------------------------------
# Tooling — pinned, install if missing.
# ---------------------------------------------------------------------------
GOBIN_DIR    := $(shell go env GOPATH)/bin
GOLANGCI     := $(GOBIN_DIR)/golangci-lint
GOFUMPT      := $(GOBIN_DIR)/gofumpt
GOIMPORTS    := $(GOBIN_DIR)/goimports
GOVULNCHECK  := $(GOBIN_DIR)/govulncheck

# ---------------------------------------------------------------------------
# Phony declarations (alphabetical).
# ---------------------------------------------------------------------------
.PHONY: all bench boundaries build check-replace ci clean cover fmt help lint lint-fix \
        security test test-10x test-race tidy version vet test-grpc test-sdk-go

boundaries: ## Enforce support-repo import boundaries.
	bash ./scripts/check-ecosystem-boundaries.sh
	bash ./scripts/check-provider-layering.sh

.PHONY: check-replace
check-replace: ## Fail if go.mod has local replace directives (run before tagging)
	@bash scripts/check-no-replace-directives.sh


# ---------------------------------------------------------------------------
# Default target.
# ---------------------------------------------------------------------------
all: lint test build ## Default — lint, test, build.

# ---------------------------------------------------------------------------
# Build / install / release.
# ---------------------------------------------------------------------------
build: version-sync ## Build all library packages (relay is a library consumed by Reflect; no standalone binary).
	go build ./...

# ---------------------------------------------------------------------------
# Tests.
# ---------------------------------------------------------------------------
test: ## Run unit tests.
	go test ./... -count=1 -timeout=120s

test-race: ## Run unit tests with the race detector.
	go test ./... -race -count=1 -timeout=180s

# The grpc build tag gates the real gRPC transport; untagged `go test ./...`
# compiles only the ErrUnimplemented stub, so exercise the tagged build.
test-grpc: ## Build and test the -tags grpc transport.
	go build -tags grpc ./internal/grpc/
	go test -tags grpc ./internal/grpc/ -count=1 -timeout=120s

.PHONY: test-sdks
test-sdks: ## Test the published Python and TypeScript SDKs, also against the gateway.
	cd sdk/python && uv run --extra test pytest -q
	cd sdk/typescript && node --test
	RELAY_REQUIRE_SDK_TESTS=1 go test ./httpapi -run TestSDKsAgainstTheGateway -count=1

# internal/sdk/go is a nested module; parent `go test ./...` never sees it.
test-sdk-go: ## Test the nested Go SDK module.
	cd internal/sdk/go && go test ./... -count=1 -timeout=120s

test-10x: ## Run tests 10 times to surface flakes.
	go test ./... -race -count=10 -timeout=600s

cover: ## Generate a coverage report (coverage.out + coverage.html).
	go test ./... -race -coverprofile=coverage.out -covermode=atomic -timeout=180s
	@go tool cover -func=coverage.out | grep "^total:"
	@go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

bench: ## Run benchmarks.
	go test ./... -bench=. -benchmem -count=3 -timeout=300s

# ---------------------------------------------------------------------------
# Quality gates.
# ---------------------------------------------------------------------------
fmt: ## Format source files (gofumpt + goimports).
	@command -v $(GOFUMPT)   >/dev/null 2>&1 || (echo "install: go install mvdan.cc/gofumpt@latest"   && exit 1)
	@command -v $(GOIMPORTS) >/dev/null 2>&1 || (echo "install: go install golang.org/x/tools/cmd/goimports@latest" && exit 1)
	$(GOFUMPT) -w .
	$(GOIMPORTS) -w .

vet: ## Run go vet.
	go vet ./...

lint: ## Run golangci-lint.
	@command -v $(GOLANGCI) >/dev/null 2>&1 || (echo "install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest" && exit 1)
	$(GOLANGCI) run ./... --timeout=5m

lint-fix: ## Run golangci-lint with --fix.
	@command -v $(GOLANGCI) >/dev/null 2>&1 || (echo "install: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest" && exit 1)
	$(GOLANGCI) run ./... --fix --timeout=5m

security: ## Run govulncheck.
	@command -v $(GOVULNCHECK) >/dev/null 2>&1 || (echo "install: go install golang.org/x/vuln/cmd/govulncheck@latest" && exit 1)
	$(GOVULNCHECK) ./...

tidy: ## Tidy go.mod / go.sum.
	go mod tidy
	go mod verify

# ---------------------------------------------------------------------------
# Composite gate used by CI and pre-push.
# ---------------------------------------------------------------------------
ci: version-check tidy fmt vet lint boundaries check-replace test-race test-grpc test-sdk-go security ## Run everything CI runs.
	@echo "All CI checks passed."

# ---------------------------------------------------------------------------
# Misc.
# ---------------------------------------------------------------------------
version: ## Print the version that will be embedded.
	@echo "Version: $(VERSION)"
	@echo "Commit:  $(COMMIT)"
	@echo "Date:    $(DATE)"

clean: ## Remove build artefacts.
	rm -rf bin/ dist/ coverage.out coverage.html
	go clean -testcache

help: ## Show this help.
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-15s\033[0m %s\n", $$1, $$2}'

.PHONY: hooks sync-clone
hooks: ## Install git hooks via lefthook (format, lint, conventional commits, co-author strip).
	@command -v lefthook >/dev/null 2>&1 || (echo "install: go install github.com/evilmartians/lefthook@latest" && exit 1)
	git config --unset core.hooksPath 2>/dev/null || true
	lefthook install

sync-clone: ## Hard-reset relay to origin/main (post history rewrite).
	@chmod +x scripts/sync-clone.sh scripts/commit-clean.sh
	@./scripts/sync-clone.sh

.PHONY: version-sync version-check
version-sync: ## Regenerate package/API metadata from VERSION.
	python3 scripts/sync-version.py

version-check: ## Reject stale generated version metadata.
	python3 scripts/sync-version.py --check

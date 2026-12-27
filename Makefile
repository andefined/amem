# amem developer commands. `make` lists them.
#
# Tools are pinned and built into ./bin, so whatever is installed system-wide does not matter.

GO ?= go
# Relative, so that a clone may live in a path with spaces.
BIN := bin
GOLANGCI_LINT_VERSION ?= v2.15.0
GOVULNCHECK_VERSION ?= v1.9.0
GITLEAKS_VERSION ?= v8.30.1
ACTIONLINT_VERSION ?= v1.7.12
MARKDOWNLINT_VERSION ?= v0.25.0
SHELLCHECK_VERSION ?= v0.11.0
BENCHSTAT_VERSION ?= v0.0.0-20261209194708-331cfee220ce

GOLANGCI_LINT := $(BIN)/golangci-lint-$(GOLANGCI_LINT_VERSION)
GOVULNCHECK := $(BIN)/govulncheck-$(GOVULNCHECK_VERSION)
GITLEAKS := $(BIN)/gitleaks-$(GITLEAKS_VERSION)
ACTIONLINT := $(BIN)/actionlint-$(ACTIONLINT_VERSION)
BENCHSTAT := $(BIN)/benchstat-$(BENCHSTAT_VERSION)

# Runs a command against a disposable Redis; the tests flush the database they use.
WITH_REDIS := ./scripts/with-redis.sh

# Tag names may hold shell syntax, so anything unusual is rejected.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | grep -E '^[A-Za-z0-9._+-]+$$' || echo dev)
LDFLAGS = -s -w -X main.version=$(VERSION)
PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

FUZZ ?= FuzzTokens FuzzReadReply FuzzHandle
FUZZTIME ?= 15s

BENCH ?= .
BENCH_COUNT ?= 6
BENCH_RUN = $(WITH_REDIS) $(GO) test -run '^$$' -bench '$(BENCH)' -benchmem -count $(BENCH_COUNT) .

.DEFAULT_GOAL := help
.PHONY: help build install dist start up down fmt fmt-check vet lint lint-ci lint-sh docs sec vuln secrets secrets-tree tidy tidy-check \
	test test-short cover fuzz bench bench-save bench-compare check precommit hooks tools clean

help: ## List the targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-z][a-zA-Z_-]*:.*## / {printf "  %-15s %s\n", $$1, $$2}' $(firstword $(MAKEFILE_LIST))

# --- build and run ---

build: ## Build ./bin/amem
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)/amem .

install: ## Install amem into GOPATH/bin
	$(GO) install -trimpath -ldflags '$(LDFLAGS)' .

dist: ## Release archives for every platform, with checksums, in ./dist
	rm -rf dist
	@set -e; for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; name=amem_$(VERSION)_$${os}_$$arch; \
		ext=; start=start.sh; [ $$os != windows ] || { ext=.exe; start=start.ps1; }; \
		mkdir -p dist/$$name; cp README.md compose.yml scripts/$$start dist/$$name/; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/$$name/amem$$ext .; \
		tar -C dist -czf dist/$$name.tar.gz $$name; rm -r dist/$$name; \
	done
	@cd dist && { command -v sha256sum >/dev/null && sha256sum *.tar.gz || shasum -a 256 *.tar.gz; } > checksums.txt && cat checksums.txt

start: ## Start Redis, Ollama and the model
	./scripts/start.sh

up: ## Start only the Redis that holds your memories
	docker compose up -d

down: ## Stop it (memories are kept)
	docker compose down

# --- code quality ---

fmt: $(GOLANGCI_LINT) ## Format the code (gofmt + goimports)
	$(GOLANGCI_LINT) fmt ./...

fmt-check: $(GOLANGCI_LINT) ## Fail if anything is unformatted
	$(GOLANGCI_LINT) fmt --diff ./...

vet: ## go vet
	$(GO) vet ./...

lint: $(GOLANGCI_LINT) ## All linters, gosec included
	$(GOLANGCI_LINT) run ./...

lint-ci: $(ACTIONLINT) ## Check the GitHub workflows
	$(ACTIONLINT)

lint-sh: ## Check the shell scripts (needs Docker)
	docker run --rm -v "$(CURDIR):/mnt:ro" koalaman/shellcheck:$(SHELLCHECK_VERSION) scripts/*.sh .githooks/pre-commit

docs: ## Lint the Markdown files (needs Docker)
	docker run --rm -v "$(CURDIR):/workdir:ro" davidanson/markdownlint-cli2:$(MARKDOWNLINT_VERSION)

sec: $(GOLANGCI_LINT) ## Only gosec
	$(GOLANGCI_LINT) run --enable-only gosec ./...

vuln: $(GOVULNCHECK) ## Known vulnerabilities in Go and dependencies (needs network)
	$(GOVULNCHECK) ./...

secrets: $(GITLEAKS) ## Scan the git history for credentials
	GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_0=color.ui GIT_CONFIG_VALUE_0=never GIT_CONFIG_KEY_1=color.diff GIT_CONFIG_VALUE_1=never \
		$(GITLEAKS) git --no-banner --redact --log-opts='--all --full-history --text' .

# Used by the hook. It reads files rather than a diff, so git's colour settings and
# attributes cannot hide anything.
secrets-tree: $(GITLEAKS)
	$(GITLEAKS) dir --no-banner --redact .

tidy: ## go mod tidy
	$(GO) mod tidy

tidy-check: ## Fail if go.mod is not tidy
	$(GO) mod tidy -diff

# --- tests ---

test: ## All tests with the race detector, on a disposable Redis
	$(WITH_REDIS) $(GO) test -race -count=1 ./...

test-short: ## Only the tests that need no Redis
	AMEM_TEST_REDIS= $(GO) test -count=1 ./...

cover: ## Test coverage by function; HTML in coverage.html
	$(WITH_REDIS) $(GO) test -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out
	$(GO) tool cover -html=coverage.out -o coverage.html

fuzz: ## Fuzz each target for FUZZTIME (FUZZ=name for one)
	@set -e; for f in $(FUZZ); do $(GO) test -run '^$$' -fuzz "^$$f\$$" -fuzztime $(FUZZTIME) .; done

bench: ## Benchmarks (BENCH=regexp BENCH_COUNT=n)
	$(BENCH_RUN)

bench-save: ## Save a benchmark baseline
	$(BENCH_RUN) > bench-old.txt
	@cat bench-old.txt

bench-compare: $(BENCHSTAT) ## Compare against the saved baseline
	@test -f bench-old.txt || { echo "run 'make bench-save' first"; exit 1; }
	$(BENCH_RUN) > bench-new.txt
	$(BENCHSTAT) bench-old.txt bench-new.txt

# --- workflow ---

check: tidy-check fmt-check vet lint lint-ci lint-sh docs test vuln secrets ## Everything, before a push

precommit: tidy-check fmt-check vet lint test-short ## What the git hook runs on the staged files

hooks: $(GOLANGCI_LINT) $(GITLEAKS) ## Enable the pre-commit hook in this clone
	git config core.hooksPath .githooks

tools: $(GOLANGCI_LINT) $(GOVULNCHECK) $(GITLEAKS) $(ACTIONLINT) $(BENCHSTAT) ## Build the pinned tools into ./bin

clean: ## Remove build output (keeps the pinned tools and the benchmark baseline)
	rm -rf dist
	rm -f $(BIN)/amem coverage.out coverage.html bench-new.txt

# go_tool builds package $(1) at version $(2) and stores it under a versioned name. Each build
# gets its own directory, so `make -j tools` is safe.
define go_tool
	@mkdir -p $@.tmp
	GOBIN="$(CURDIR)/$@.tmp" GOFLAGS=-mod=mod $(GO) install $(1)@$(2)
	@mv $@.tmp/$(notdir $(patsubst %/v8,%,$(1))) $@ && rmdir $@.tmp
endef

$(GOLANGCI_LINT):
	$(call go_tool,github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

$(GOVULNCHECK):
	$(call go_tool,golang.org/x/vuln/cmd/govulncheck,$(GOVULNCHECK_VERSION))

$(GITLEAKS):
	$(call go_tool,github.com/zricethezav/gitleaks/v8,$(GITLEAKS_VERSION))

$(ACTIONLINT):
	$(call go_tool,github.com/rhysd/actionlint/cmd/actionlint,$(ACTIONLINT_VERSION))

$(BENCHSTAT):
	$(call go_tool,golang.org/x/perf/cmd/benchstat,$(BENCHSTAT_VERSION))

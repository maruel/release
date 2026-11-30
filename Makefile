.DEFAULT_GOAL := help

LINT_VERSION := $(shell go list -m -f '{{.Version}}' github.com/golangci/golangci-lint/v2)
# Runtime and plugin changes each get a fresh custom binary.
LINT_PLATFORM := $(shell go env GOVERSION GOHOSTOS GOHOSTARCH | paste -sd- -)
PLUGIN_KEY := $(shell cksum < .custom-gcl.yml | cut -d' ' -f1)
LINT_DIR := .cache/golangci-lint/$(LINT_VERSION)-$(LINT_PLATFORM)-$(PLUGIN_KEY)
LINTER := $(LINT_DIR)/custom-gcl$(shell go env GOEXE)

.PHONY: help fix verify test
help:
	@printf '%s\n' 'make fix     Format Go and apply lint fixes' \
		'make verify  Check release notes, formatting, lint, and module metadata (builds the linter on first use)' \
		'make test    Run the Go tests'

$(LINTER):
	@mkdir -p "$(LINT_DIR)"
	@set -eu; tmp=$$(mktemp -d "$(LINT_DIR)/build.XXXXXX"); \
		trap 'rm -rf "$$tmp"' EXIT; \
		go tool golangci-lint custom \
			--version "$(LINT_VERSION)" --destination "$$tmp"; \
		mv "$$tmp/$(notdir $(LINTER))" "$@"

fix: $(LINTER)
	@$(LINTER) fmt ./...
	@$(LINTER) run --fix ./...

verify: $(LINTER)
	@go run . check
	@go mod tidy -diff
	@$(LINTER) run ./...
	@go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12

test:
	@go test ./...

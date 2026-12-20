.DEFAULT_GOAL := help
.DELETE_ON_ERROR:

GCL := custom-gcl$(if $(filter Windows_NT,$(OS)),.exe)

.PHONY: fix help test verify

help:
	@printf '%s\n' 'make fix     Format Go and apply lint fixes' \
		'make verify  Check release notes, formatting, lint, and module metadata (builds the linter on first use)' \
		'make test    Run the Go tests'

# Build the linter with its plugins.
$(GCL): .custom-gcl.yml Makefile go.mod
	@version=$$(go list -m -f '{{.Version}}' github.com/golangci/golangci-lint/v2) && \
		go tool golangci-lint custom --version "$$version"

fix: $(GCL)
	@go mod tidy
	@# The standalone fixer can move methods across files.
	@go run github.com/maruel/methodfilecheck/cmd/methodfilecheck@$$(awk '/maruel\/methodfilecheck$$/ {getline; print $$2}' .custom-gcl.yml) -fix ./...
	@./$(GCL) run --show-stats=false --fix ./...
	@./$(GCL) fmt

# custom-gcl run also checks the gofmt and goimports formatters configured in
# .golangci.yml.
verify: $(GCL)
	@go run . check
	@go mod tidy -diff
	@go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
	@./$(GCL) config verify
	@./$(GCL) run --show-stats=false ./...

test:
	@go test ./...

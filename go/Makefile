BINARY := lux
OUTDIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/jefflaplante/lux/cmd.Version=$(VERSION)

.PHONY: build install test test-race clean fmt fmt-check vet staticcheck ci lint help

build: ## Build bin/lux
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(OUTDIR)/$(BINARY) .

install: ## Install lux to ~/.local/bin
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(HOME)/.local/bin/$(BINARY) .

test: ## Run all tests
	CGO_ENABLED=0 go test ./... -count=1

test-race: ## Run all tests with the race detector
	go test ./... -race -count=1

clean: ## Remove bin/
	rm -rf $(OUTDIR)

fmt: ## Format the code
	gofmt -w .

fmt-check: ## Fail when any file is not gofmt-formatted
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vet: ## Run go vet
	go vet ./...

STATICCHECK_VERSION := v0.8.2

staticcheck: ## Run staticcheck (pinned version)
	go run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

ci: build fmt-check vet staticcheck test-race ## Everything the CI workflow runs

lint: ## Run golangci-lint, if installed
	golangci-lint run ./...

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

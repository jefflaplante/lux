BINARY := lux
OUTDIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/jefflaplante/lux/cmd.Version=$(VERSION)

.PHONY: build install upgrade install-service uninstall-service restart deploy status logs conduit-stanza \
	test test-race clean fmt fmt-check vet staticcheck ci lint help

build: ## Build bin/lux
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(OUTDIR)/$(BINARY) .

# Where `make install` puts lux, and the user service that runs lux publish.
BINDIR      := $(HOME)/.local/bin
UNIT        := lux-publish.service
UNITDIR     := $(HOME)/.config/systemd/user
ENVFILE     := $(HOME)/.config/lux/publish.env
SYSTEMCTL   := systemctl --user

install: ## Build and install lux to ~/.local/bin (the plugin and the service both run it)
	@mkdir -p $(BINDIR)
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(BINDIR)/.$(BINARY).new .
	chmod 755 $(BINDIR)/.$(BINARY).new
	mv -f $(BINDIR)/.$(BINARY).new $(BINDIR)/$(BINARY)
	@$(BINDIR)/$(BINARY) conduit manifest >/dev/null && echo "installed $(BINDIR)/$(BINARY) ($(VERSION))"

upgrade: ## Upgrade lux in place: find the unit running lux publish, keep its settings, swap the binary, restart
	../scripts/upgrade.sh $(ARGS)

install-service: install ## Install and start the lux publish user service (settings in ~/.config/lux/publish.env)
	@mkdir -p $(UNITDIR) $(dir $(ENVFILE))
	install -m 644 ../deploy/$(UNIT) $(UNITDIR)/$(UNIT)
	$(SYSTEMCTL) daemon-reload
	@if [ -f $(ENVFILE) ]; then $(SYSTEMCTL) enable --now $(UNIT); else \
		install -m 600 ../deploy/publish.env.example $(ENVFILE); $(SYSTEMCTL) enable $(UNIT); \
		echo "wrote $(ENVFILE): set LUX_HOST and LUX_BROKER in it, then: make restart"; fi
	@loginctl show-user "$$USER" -p Linger 2>/dev/null | grep -q yes || \
		echo "note: without lingering the service stops at logout and does not start at boot: loginctl enable-linger $$USER"

uninstall-service: ## Stop and remove the lux publish user service (keeps publish.env)
	-$(SYSTEMCTL) disable --now $(UNIT)
	rm -f $(UNITDIR)/$(UNIT)
	$(SYSTEMCTL) daemon-reload

restart: ## Restart the lux publish service
	$(SYSTEMCTL) restart $(UNIT)
	@$(SYSTEMCTL) --no-pager status $(UNIT) | head -3

deploy: install restart ## Install the new lux and restart the service (the plugin picks the binary up on its next call)

status: ## Show the lux publish service
	$(SYSTEMCTL) --no-pager status $(UNIT)

logs: ## Follow the lux publish service's log
	journalctl --user -u $(UNIT) -f

conduit-stanza: ## Print the Conduit plugins entry to paste into conduit.json
	@cat ../deploy/conduit-plugin.json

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

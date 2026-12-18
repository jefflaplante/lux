BINARY := lux
OUTDIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/jefflaplante/lux/cmd.Version=$(VERSION)

.PHONY: build install upgrade install-service uninstall-service restart deploy status logs conduit-stanza \
	test test-race clean fmt fmt-check vet staticcheck ci lint help

build: ## Build bin/lux
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(OUTDIR)/$(BINARY) .

# Where `make install` puts lux, and the user service install-service makes.
BINDIR      := $(HOME)/.local/bin
UNIT        := lux-publish.service
UNITDIR     := $(HOME)/.config/systemd/user
ENVFILE     := $(HOME)/.config/lux/publish.env
UPGRADE     := ../scripts/upgrade.sh

# The service targets act on the unit that actually runs lux publish here,
# system or user, as `upgrade.sh --find` names it: never on a guessed one.
# FIND_UNIT sets $$scope and $$unit, $$ctl (systemctl in that scope), $$sctl
# (the same with sudo when a system unit needs it) and $$jc (journalctl).
FIND_UNIT = u="$$($(UPGRADE) --find)" || exit 1; set -- $$u; scope=$$1 unit=$$2; \
	if [ "$$scope" = user ]; then ctl="systemctl --user" sctl="systemctl --user" jc="journalctl --user"; \
	else ctl=systemctl sctl=systemctl jc=journalctl; [ "$$(id -u)" = 0 ] || sctl="sudo systemctl"; fi

# NO_SERVICE stops a target when any unit, running or not, runs lux publish.
NO_SERVICE = units="$$($(UPGRADE) --list 2>/dev/null)"; if [ -n "$$units" ]; then \
	echo "$@: lux publish already has a unit here (scope, name, state, enabled):"; \
	echo "$$units" | sed 's/^/  /'; echo "$$1"; exit 1; fi

install: ## Build and install lux to ~/.local/bin, on a machine with no lux service (with one: make upgrade)
	@set -- "  To put a new lux behind it, with tests, a backup and a check: make upgrade"; $(NO_SERVICE)
	@if [ -L $(BINDIR)/$(BINARY) ]; then echo "install: $(BINDIR)/$(BINARY) is a link to $$(readlink $(BINDIR)/$(BINARY)); not replacing a link"; exit 1; fi
	@mkdir -p $(BINDIR)
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o $(BINDIR)/.$(BINARY).new .
	@$(BINDIR)/.$(BINARY).new conduit manifest >/dev/null || { rm -f $(BINDIR)/.$(BINARY).new; echo "install: the build does not answer its manifest"; exit 1; }
	@if [ -e $(BINDIR)/$(BINARY) ]; then b=$(BINDIR)/$(BINARY).prev-$$(date +%Y%m%d-%H%M%S); [ ! -e $$b ] || b=$$b-$$$$; cp -p $(BINDIR)/$(BINARY) $$b; echo "kept the old lux as $$b"; \
		chmod "$$(stat -c %a $(BINDIR)/$(BINARY))" $(BINDIR)/.$(BINARY).new; else chmod 755 $(BINDIR)/.$(BINARY).new; fi
	mv -f $(BINDIR)/.$(BINARY).new $(BINDIR)/$(BINARY)
	@echo "installed $(BINDIR)/$(BINARY) ($(VERSION))"

upgrade: ## Upgrade lux behind the unit that runs it: tests, backup, swap, restart, check, roll back on failure (ARGS=--dry-run)
	$(UPGRADE) $(ARGS)

deploy: upgrade ## Same as make upgrade

install-service: ## Install the lux publish user service, on a machine with no lux service (settings in ~/.config/lux/publish.env)
	@set -- "  Not adding a second publisher. To upgrade lux: make upgrade. To change that unit, edit it by hand."; $(NO_SERVICE)
	@$(MAKE) --no-print-directory install
	@mkdir -p $(UNITDIR) $(dir $(ENVFILE))
	@if [ -e $(UNITDIR)/$(UNIT) ] && ! cmp -s ../deploy/$(UNIT) $(UNITDIR)/$(UNIT); then \
		b=$(UNITDIR)/$(UNIT).bak-$$(date +%Y%m%d-%H%M%S); [ ! -e $$b ] || b=$$b-$$$$; cp -p $(UNITDIR)/$(UNIT) $$b; echo "kept the old $(UNIT) as $$b"; fi
	install -m 644 ../deploy/$(UNIT) $(UNITDIR)/$(UNIT)
	systemctl --user daemon-reload
	@if [ ! -e $(ENVFILE) ]; then install -m 600 ../deploy/publish.env.example $(ENVFILE); echo "wrote $(ENVFILE) from the example"; fi
	@if cmp -s ../deploy/publish.env.example $(ENVFILE); then \
		echo "$(ENVFILE) still has the example settings, so $(UNIT) is installed but not enabled."; \
		echo "Set LUX_HOST, LUX_BROKER and LUX_PREFIX in it, then: systemctl --user enable --now $(UNIT)"; \
	else systemctl --user enable --now $(UNIT); systemctl --user --no-pager status $(UNIT) | head -3; fi
	@loginctl show-user "$$USER" -p Linger 2>/dev/null | grep -q yes || \
		echo "note: without lingering the service stops at logout and does not start at boot: loginctl enable-linger $$USER"

uninstall-service: ## Stop and disable the user service install-service made; its unit file is kept, renamed (publish.env too)
	@u="$$($(UPGRADE) --find 2>/dev/null)" || true; if [ "$$u" != "user $(UNIT)" ]; then \
		echo "uninstall-service: this removes only the user unit $(UNIT) that install-service makes."; \
		echo "  lux publish runs here as: $${u:-no single unit (see: $(UPGRADE) --list)}. Not touching it."; exit 1; fi
	-systemctl --user disable --now $(UNIT)
	@b=$(UNITDIR)/$(UNIT).removed-$$(date +%Y%m%d-%H%M%S); [ ! -e $$b ] || b=$$b-$$$$; mv -n $(UNITDIR)/$(UNIT) $$b; echo "kept the unit file as $$b"
	systemctl --user daemon-reload

restart: ## Restart the unit that runs lux publish (system or user; sudo for system). No checks: see make upgrade
	@$(FIND_UNIT); echo "restarting $$scope unit $$unit"; $$sctl restart "$$unit"; sleep 3; \
		$$ctl --no-pager status "$$unit" | head -5

status: ## Show the unit that runs lux publish
	@$(FIND_UNIT); $$ctl --no-pager status "$$unit"

logs: ## Follow the log of the unit that runs lux publish
	@$(FIND_UNIT); $$jc -u "$$unit" -f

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
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-18s\033[0m %s\n", $$1, $$2}'

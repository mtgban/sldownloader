# The go commands from AGENTS.md §2. Homebrew's go is found by full path
# when /opt/homebrew/bin is not on PATH.

GO ?= $(shell command -v go 2>/dev/null || echo /opt/homebrew/bin/go)
GOFMT ?= $(dir $(GO))gofmt
REVIVE_VERSION := v1.17.1
STATICCHECK_VERSION := 2026.2.2

.PHONY: build vet test lint check

build:
	$(GO) build -o sldownloader .

vet:
	$(GO) vet ./...

test:
	$(GO) test -race ./...

lint:
	test -z "$$($(GOFMT) -s -l .)" || { echo "files are not gofmt-ed"; exit 1; }
	$(GO) run github.com/mgechev/revive@$(REVIVE_VERSION) -set_exit_status -config .revive.toml ./...
	$(GO) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...
	$(GO) run golang.org/x/vuln/cmd/govulncheck@latest ./...

# The gate every change passes before a PR (AGENTS.md §8)
check: build vet test lint

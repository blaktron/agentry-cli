# agentry CLI (Agentry). Depends on the core module
# github.com/blaktron/agentry, which resolves through the Go module proxy
# like any other dependency.
export PATH := /opt/homebrew/bin:$(PATH)
GO ?= go
LDFLAGS := -X github.com/blaktron/agentry-cli/internal/version.Version=$(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)

.PHONY: build test lint check cross clean accept-runner dist workflows-check test-inventory-check notices notices-check

build:
	$(GO) build -ldflags '$(LDFLAGS)' -o bin/agentry ./cmd/agentry

# -race: the engine and the session pump are goroutines over a docker
# process and a TUI, so the suites run under the race detector.
test:
	$(GO) test -race ./...

lint:
	@fmt_out=$$(gofmt -l .); if [ -n "$$fmt_out" ]; then echo "gofmt needed on:"; echo "$$fmt_out"; exit 1; fi
	$(GO) vet ./...
	@if command -v golangci-lint >/dev/null 2>&1; then golangci-lint run ./...; else echo "golangci-lint not installed; skipped"; fi

## notices: regenerate THIRD_PARTY_NOTICES, the licence text of every
## third-party module in the binary, from the module graph.
notices:
	GO='$(GO)' scripts/notices/generate.sh

## notices-check: fails when the committed THIRD_PARTY_NOTICES is stale.
## Reads the Go module cache; modules only some systems compile are
## downloaded into it on first use.
notices-check:
	GO='$(GO)' scripts/notices/check.sh

check: lint test build cross notices-check

## cross: every package, tests included, builds and vets for each release
## target other than this host's linux/amd64, so a symbol one system lacks
## in a file with no build constraint fails here rather than in a release.
CROSS_TARGETS := windows/amd64 darwin/arm64 darwin/amd64 linux/arm64
cross:
	@for t in $(CROSS_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; echo "  cross $$os/$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build ./... || exit 1; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) vet ./... || exit 1; \
	done

## workflows-check: no job a fork's pull request can start runs on a
## self-hosted runner without the fork guard, no workflow sets a live-test
## variable or names a model key, and the checks' own tests pass.
## Needs python3 with PyYAML; deliberately not part of `check`, which
## needs no Python. CI runs it as its own step in the `check` job.
workflows-check:
	python3 scripts/ci/workflow_guard.py
	python3 scripts/ci/no_model_use.py
	python3 -m unittest discover -s scripts/ci
	python3 -m unittest discover -s scripts/modelfacts

## test-inventory-check: docs/testing-inventory.json lists every test file,
## named test and fuzz target under its behavior family, and every
## acceptance script and workflow job; a test added or removed without
## `python3 scripts/testing/inventory.py --write` fails here. Needs python3
## (no packages), so like workflows-check it is not part of `check`; CI runs
## it as its own step in the `check` job.
test-inventory-check:
	python3 scripts/testing/inventory.py --check

# The five release binaries into dist/, named as the site's download manifest
# admits them. DIST_VERSION is the tag (bare semver) or the describe string;
# AGENTRY_DEFAULT_REGISTRY, when set, is baked in as the fallback registry;
# EXTRA_LDFLAGS is added to the linker flags (a build's own -X values).
# Pure Go, CGO off, so every target builds on any host with the toolchain and
# nothing else. Nothing here signs: the binaries are unsigned.
DIST_VERSION ?= $(shell v=$$(git describe --tags --always --dirty 2>/dev/null) || v=0.0.0-dev; echo "$$v" | sed 's/^v//')
DIST_TARGETS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64
dist:
	@mkdir -p dist
	@for t in $(DIST_TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=""; [ "$$os" = windows ] && ext=.exe; \
	  out="dist/agentry-$(DIST_VERSION)-$$os-$$arch$$ext"; echo "  $$out"; \
	  GOWORK=off CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath \
	    -ldflags "-s -w -X github.com/blaktron/agentry-cli/internal/version.Version=$(DIST_VERSION)$(if $(AGENTRY_DEFAULT_REGISTRY), -X main.defaultRegistryURL=$(AGENTRY_DEFAULT_REGISTRY),) $(EXTRA_LDFLAGS)" \
	    -o "$$out" ./cmd/agentry || exit 1; \
	done

# Runner acceptance: r0/r1 need no docker; r2 self-skips without a docker
# daemon + ANTHROPIC_API_KEY.
accept-runner: build
	scripts/acceptance/runner-r0.sh
	scripts/acceptance/runner-r1.sh
	scripts/acceptance/runner-r2.sh

clean:
	rm -rf bin

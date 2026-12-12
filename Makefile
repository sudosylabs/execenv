SHELL := /bin/sh

.PHONY: check test test-race vet generate generated build bake isolation network process-events certify

PKG := github.com/sudosylabs/execenv
# buf compiles proto/ into internal/gen. It runs from its module so building
# execenv never needs it; the code generators are go.mod tools.
BUF := go run github.com/bufbuild/buf/cmd/buf@v1.74.0
TAG ?= $(shell git describe --tags --exact-match 2>/dev/null || true)
VERSION ?= $(patsubst v%,%,$(TAG))
ifeq ($(VERSION),)
VERSION := dev
endif
BUILD ?= $(BUILD_NUMBER)
ifeq ($(BUILD),)
BUILD := $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo dev)
endif
LDFLAGS := -X $(PKG).Release=$(VERSION) -X $(PKG).Build=$(BUILD) -X $(PKG).Tag=$(TAG)

check: generated test test-race vet

# generate rewrites internal/gen from proto/. Generated code is committed.
generate:
	$(BUF) lint
	$(BUF) generate
	go run ./internal/cmd/boundclients

# generated fails when internal/gen does not match proto/.
generated: generate
	@git diff --exit-code -- internal/gen || (echo "internal/gen is stale: run make generate" >&2; exit 1)
	@test -z "$$(git status --porcelain -- internal/gen)" || (echo "internal/gen has untracked files: run make generate and commit" >&2; exit 1)

build:
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o execenv ./cmd/execenv
	CGO_ENABLED=0 go build -ldflags '$(LDFLAGS)' -o execenvctl ./cmd/execenvctl

test:
	go test ./...

test-race:
	go test -race ./...

vet:
	go vet ./...

# Live isolation tests need a Linux host with the isolation device and
# supervisor binaries. They are not part of check. Network allowlist
# guest-side proofs are in isolated/network_live_linux_test.go (root) and
# TestLiveAllowlistDeniesFromGuest (isolation hardware).
isolation:
	@test "$$(uname -s)" = Linux || (echo "isolation is linux-only" >&2; exit 2)
	@test -n "$$EXECENV_FIXTURE_KERNEL" && test -n "$$EXECENV_FIXTURE_ROOTFS" || (echo "set the fixture kernel and rootfs paths" >&2; exit 2)
	EXECENV_ISOLATION=1 sh scripts/test-in-netns go test -p 1 -tags=isolation -count=1 ./isolated ./daemon

# Guest-side allowlist proof. Needs root and ip/iptables. Not part of check.
network:
	EXECENV_NETWORK=1 sh scripts/test-in-netns go test -tags=network -count=1 ./isolated -run '^TestDeniedDestinationUnreachableFromGuestSide$$'

# The host kernel must provide process events, a unified hierarchy and cc.
process-events:
	@test "$$(uname -s)" = Linux || (echo "process-events is linux-only" >&2; exit 2)
	EXECENV_PROCESS_EVENTS=1 go test -count=1 ./agent -run '^TestKernel(ProcessesRecordAChild|TracksExitOfLastThread)$$'

# Certification path: a bootstrapped host through the daemon and remote
# client. Requires fixture disks; missing paths fail instead of skip.
certify:
	@test "$$(uname -s)" = Linux || (echo "certify is linux-only" >&2; exit 2)
	@test -n "$(EXECENV_FIXTURE_KERNEL)" || (echo "EXECENV_FIXTURE_KERNEL is required" >&2; exit 2)
	@test -n "$(EXECENV_FIXTURE_ROOTFS)" || (echo "EXECENV_FIXTURE_ROOTFS is required" >&2; exit 2)
	EXECENV_ISOLATION=1 go test -tags=isolation -count=1 ./daemon -run TestCertifyRemote

# CI bake. Not part of check, not an execenv command, not used on the
# grant host. KERNEL is a local vmlinux. AGENT is a linux execenv binary.
# SOURCE defaults to the universal-class pin.
OUT ?= out
KERNEL ?=
SOURCE ?=
DOCKERFILE ?=
ID ?= default
SIZE ?=
AGENT ?=
bake:
	@test -n "$(KERNEL)" || (echo "KERNEL=path/to/vmlinux is required" >&2; exit 2)
	@test -n "$(AGENT)" || (echo "AGENT=path/to/linux-execenv is required" >&2; exit 2)
	scripts/bake --out $(OUT) --kernel $(KERNEL) --agent $(AGENT) --id $(ID) \
		$(if $(SOURCE),--source $(SOURCE),) \
		$(if $(DOCKERFILE),--dockerfile $(DOCKERFILE),) \
		$(if $(SIZE),--size $(SIZE),)

# A Linux isolation host is installed with execenvctl bootstrap, then
# execenvctl install <id>. There is no make target and no shell installer.

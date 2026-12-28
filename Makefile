BIN := ax
PREFIX ?= $(HOME)/.local

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DIRTY  := $(shell git diff --quiet 2>/dev/null || echo -dirty)
DATE   := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG    := github.com/agentswitch-org/ax/internal/build
LDFLAGS := -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT)$(DIRTY) -X $(PKG).Date=$(DATE)

.PHONY: build install clean models linux deploy check check-portable check-harness-acceptance check-terminal-parity check-omp-parity check-web release-check canary dev

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/ax

install: build
	install -d $(PREFIX)/bin $(PREFIX)/share/man/man1
	install -m 0755 $(BIN) $(PREFIX)/bin/$(BIN)
	install -m 0644 man/ax.1 $(PREFIX)/share/man/man1/ax.1

ARCH ?= amd64
linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)-linux-$(ARCH) ./cmd/ax

deploy: linux
	scp $(BIN)-linux-$(ARCH) $(HOST):$(DEST)

models:
	./$(BIN) models update
	cp $${XDG_STATE_HOME:-$$HOME/.local/state}/ax/models.json internal/models/models.json
	$(MAKE) build

clean:
	rm -f $(BIN) $(BIN)-linux-* $(BIN)-darwin-* $(BIN)-windows-*

check:
	go vet ./...
	@files=$$(git ls-files '*.go' | xargs gofmt -l); \
	if [ -n "$$files" ]; then echo "gofmt: $$files"; exit 1; fi
	go test -race ./...

check-portable:
	python3 scripts/check-portable.py
	GOOS=windows GOARCH=amd64 go vet ./...
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for pkg in ./internal/mux ./internal/muxkeys ./internal/finder ./internal/update ./internal/app; do \
		GOOS=windows GOARCH=amd64 go test -c "$$pkg" -o "$$tmp/$$(basename "$$pkg").test.exe" || exit 1; \
	done

check-harness-acceptance:
	go test -count=1 ./internal/app ./internal/service ./internal/mux ./internal/broker -run '^Test(Census.*|NativeOMPJournal|RestoredTernPickerAndList|OMPSavedViewTracksCurrentWriter|ConcurrentTernOMPObservations|PiBeforeFirstSave|ManagedTargetReports|IdentitySwitchGapAndReacquire|InspectObservationFollowsPeerRefresh)$$'
	go test -count=1 -v ./internal/backup
	go test -count=1 -v ./internal/adapter ./adapters/...

check-terminal-parity:
	go test -count=1 -v ./internal/broker -run '^TestTerminalParity'
	go test -count=1 ./internal/broker -run '^Test(Mouse|OSC8|SoftWrap|WrapTracker|TTYCaps|Zoom|SplitPaint|Terminal[A-OQ-Z])'

check-omp-parity:
	@if ! command -v python3 >/dev/null 2>&1; then \
		echo "SKIP [omp-terminal-parity]: missing prerequisite(s): python3"; \
		exit 0; \
	fi; \
	python3 -B scripts/omp-terminal-parity.py --check-prereqs; rc=$$?; \
	if [ "$$rc" -eq 77 ]; then exit 0; fi; \
	if [ "$$rc" -ne 0 ]; then exit "$$rc"; fi; \
	tmp=$$(mktemp -d) || exit 1; trap 'rm -rf "$$tmp"' EXIT; \
	go build -trimpath -ldflags "$(LDFLAGS)" -o "$$tmp/ax" ./cmd/ax && \
	python3 -B scripts/omp-terminal-parity.py --ax "$$tmp/ax" --require-prereqs

check-web:
	node --test internal/serve/ui_test.mjs internal/serve/ui/js/sdk.test.mjs

release-check: check-portable check-harness-acceptance check-terminal-parity check-omp-parity check-web
	node scripts/check-emoji.mjs
	go vet ./...
	@files=$$(git ls-files '*.go' | xargs gofmt -l); \
	if [ -n "$$files" ]; then echo "gofmt: $$files"; exit 1; fi

canary:
	AX_TEST_CANARY=1 go test -count=1 -v ./internal/harness -run TestHarnessCanary

dev:
	air

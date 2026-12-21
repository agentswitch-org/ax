BIN := ax
PREFIX ?= $(HOME)/.local

VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0-dev)
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DIRTY  := $(shell git diff --quiet 2>/dev/null || echo -dirty)
DATE   := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG    := github.com/agentswitch-org/ax/internal/build
LDFLAGS := -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT)$(DIRTY) -X $(PKG).Date=$(DATE)

.PHONY: build install clean models linux deploy check check-portable release-check canary dev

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
	GOOS=windows GOARCH=amd64 go vet ./...
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	for pkg in ./internal/mux ./internal/muxkeys ./internal/finder ./internal/update ./internal/app; do \
		GOOS=windows GOARCH=amd64 go test -c "$$pkg" -o "$$tmp/$$(basename "$$pkg").test.exe" || exit 1; \
	done
	@python3 -c 'import pathlib, re, sys; bad = []' \
	  -c 'for p in sorted(pathlib.Path(".").rglob("*_test.go")):' \
	  -c '  if p.name.endswith("_unix_test.go") or p.name.endswith("_linux_test.go") or p.name.endswith("_darwin_test.go") or p.name.endswith("_windows_test.go"): continue' \
	  -c '  txt = p.read_text()' \
	  -c '  if "runtime.GOOS == \"windows\"" in txt or "//go:build !windows" in txt or "//go:build unix" in txt: continue' \
	  -c '  for i, ln in enumerate(txt.splitlines(), 1):' \
	  -c '    if "portable-ok" in ln or ln.lstrip().startswith("//"): continue' \
	  -c '    if re.search(r"\"/tmp/[^\"]+\"", ln): bad.append(f"{p}:{i}: {ln.strip()}")' \
	  -c 'assert not bad, "Hardcoded /tmp path in portable test (use t.TempDir()):\n" + "\n".join(bad)'

release-check: check-portable
	go vet ./...
	@files=$$(git ls-files '*.go' | xargs gofmt -l); \
	if [ -n "$$files" ]; then echo "gofmt: $$files"; exit 1; fi
	node --test internal/serve/ui_test.mjs
	@python3 -c 'import re, subprocess as sp; diff = sp.check_output(["git", "diff", "origin/master"], text=True)' \
	  -c 'added = "\n".join(ln[1:] for ln in diff.splitlines() if ln.startswith("+") and not ln.startswith("+++"))' \
	  -c 'emojis = re.findall(r"[\U0001F300-\U0001FAFF\uFE0F]", added)' \
	  -c 'assert not emojis, f"Color emoji in diff: {[hex(ord(c)) for c in emojis]}"'

canary:
	AX_TEST_CANARY=1 go test -count=1 -v ./internal/harness -run TestHarnessCanary

dev:
	air

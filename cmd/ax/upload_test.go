package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/service"
)

func TestUploadRequiresDedicatedSSHReceiverAndChecksPeerPolicy(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("auto_stores=false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("XDG_STATE_HOME", dir)

	// 1. Older receivers reach ordinary `serve`, which must fail closed with exit 2.
	var out, stderr bytes.Buffer
	if code := runServeCommand([]string{"--upload"}, &out, &stderr); code != 2 || !strings.Contains(stderr.String(), "unknown argument") {
		t.Fatalf("legacy serve --upload: code=%d stderr=%q", code, stderr.String())
	}

	// 2. Trailing arguments on hidden `serve --upload` endpoint are rejected.
	if handled, err := managedCommand([]string{"serve", "--upload", "extra"}); !handled || !errors.Is(err, service.ErrInvalidInput) {
		t.Fatalf("serve --upload extra: handled=%v err=%v", handled, err)
	}

	// 3. Hidden `serve --upload` enforces current [peer_policy] read_only before reading stdin.
	if err := os.WriteFile(cfgPath, []byte("auto_stores=false\n[peer_policy]\nread_only = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if handled, err := managedCommand([]string{"serve", "--upload"}); !handled || !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("serve --upload under read_only: handled=%v err=%v, want ErrForbidden", handled, err)
	}

	// 4. Hidden `serve --upload` fails closed on malformed config.toml.
	if err := os.WriteFile(cfgPath, []byte("[peer_policy\nbroken toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if handled, err := managedCommand([]string{"serve", "--upload"}); !handled || !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("serve --upload under broken config: handled=%v err=%v, want ErrForbidden", handled, err)
	}
}

package live

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestValidIDRejectsPathComponents(t *testing.T) {
	for _, id := range []string{"", ".", "..", "host/id", `host\id`, "bad\x00id"} {
		if err := axdir.ValidateSessionID(id); err == nil {
			t.Fatalf("axdir.ValidateSessionID(%q) accepted a path component", id)
		}
	}
	if err := axdir.ValidateSessionID("01234567-89ab-4cde-8123-456789abcdef"); err != nil {
		t.Fatal(err)
	}
}

func TestLocalStateRejectsHostSlashID(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	id := "box/secret"
	if err := StartDirect(id, os.Getpid(), "cat"); err == nil {
		t.Fatal("StartDirect wrote a nested live id")
	}
	Remove(id)
	if err := Kill(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(axdir.StatePath("live"), "box")); !os.IsNotExist(err) {
		t.Fatalf("live state escaped into %q: %v", "box", err)
	}
	outside := axdir.StatePath("escaped")
	axdir.State("live")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	Remove("../escaped")
	data, err := os.ReadFile(outside)
	if err != nil || string(data) != "keep" {
		t.Fatalf("Remove escaped the live directory: %q %v", data, err)
	}
}

package axdir

import (
	"os"
	"testing"
)

func TestLoadOrCreateNodeIDPersistsAndRespectsOverride(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	first := LoadOrCreateNodeID("")
	if !ValidNodeID(first) {
		t.Fatalf("generated invalid node id: %q", first)
	}
	second := LoadOrCreateNodeID("")
	if second != first {
		t.Fatalf("LoadOrCreateNodeID not stable: %q != %q", second, first)
	}
	if raw, err := os.ReadFile(StatePath("node-id")); err != nil || string(raw) != first+"\n" {
		t.Fatalf("persisted node-id = %q err=%v, want %q", string(raw), err, first)
	}
	if got := LoadOrCreateNodeID("custom-lab-node-01"); got != "custom-lab-node-01" {
		t.Fatalf("override = %q, want custom-lab-node-01", got)
	}
	if got := LoadOrCreateNodeID("bad/node"); got != first {
		t.Fatalf("invalid override should fall back to persisted ID, got %q want %q", got, first)
	}
}

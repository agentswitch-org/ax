package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestHookStateRejectsUnsafeID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := WriteHook("host/id", "blocked"); err == nil {
		t.Fatal("WriteHook accepted a slash id")
	}
	sentinel := axdir.StatePath("sentinel")
	hookStateDir()
	if err := os.WriteFile(sentinel, []byte("blocked"), 0600); err != nil {
		t.Fatal(err)
	}
	if Blocked("../sentinel") || WriteHook("../sentinel", "stop") == nil {
		t.Fatal("unsafe hook access")
	}
	RemoveHook("../sentinel")
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "blocked" {
		t.Fatalf("hook changed unrelated file: %q %v", b, err)
	}
	RemoveHook("host/id")
	if readHook(`..\secret`).value != "" {
		t.Fatal("readHook followed an unsafe id")
	}
	if _, err := os.Stat(filepath.Join(axdir.StatePath("hookstate"), "host")); !os.IsNotExist(err) {
		t.Fatalf("hook state created a nested directory: %v", err)
	}
}

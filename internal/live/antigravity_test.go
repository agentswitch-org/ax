//go:build darwin || linux

package live

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

const (
	agyFirst  = "c0000000-0000-4000-8000-000000000001"
	agySecond = "c0000000-0000-4000-8000-000000000002"
)

func holdPresence(t *testing.T, db, id string) *os.File {
	t.Helper()
	dir := filepath.Join(filepath.Dir(db), "presence")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, id+".lock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if err := axdir.Lock(f, false); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestAntigravityOwnershipRequiresOneHeldLockInConfiguredStore(t *testing.T) {
	db := filepath.Join(t.TempDir(), "a store", "conversation_summaries.db")
	h := []config.Harness{{Format: "antigravity", DB: config.StringList{db}}}
	if AntigravityOpen(db, agyFirst) {
		t.Fatal("missing presence file counted as live")
	}
	first := holdPresence(t, db, agyFirst)
	second := holdPresence(t, db, agySecond)
	other := holdPresence(t, filepath.Join(t.TempDir(), "other.db"), agyFirst)
	if !AntigravityOpen(db, agyFirst) || antigravityOwner(h, []string{other.Name()}) != "" {
		t.Fatal("ownership leaked across stores")
	}
	if got := antigravityOwner(h, []string{first.Name(), other.Name(), first.Name()}); got != agyFirst {
		t.Fatalf("one unique lock: %q", got)
	}
	if got := antigravityOwner(h, []string{first.Name(), second.Name()}); got != "" {
		t.Fatalf("ambiguous owner: %q", got)
	}
	first.Close()
	if AntigravityOpen(db, agyFirst) || antigravityOwner(h, []string{first.Name(), second.Name()}) != agySecond {
		t.Fatal("stale presence file hid the new conversation")
	}
	if AntigravityOpen(db, "../"+agySecond) || AntigravitySession(h, 0) != "" {
		t.Fatal("invalid ID or PID accepted")
	}
}

// Re-exec the test binary as agy, exercising the real OS descriptor lookup
// without contacting an agent or touching the user's Antigravity store.
func TestAntigravityForegroundProcess(t *testing.T) {
	if path := os.Getenv("AX_TEST_AGY_PRESENCE"); path != "" {
		_ = holdPresence(t, path, agyFirst)
		fmt.Println("ready")
		_, _ = bufio.NewReader(os.Stdin).ReadByte()
		return
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "store with spaces", "conversation_summaries.db")
	h := []config.Harness{{Format: "antigravity", DB: config.StringList{db}}}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agy := filepath.Join(dir, "agy")
	if err := os.Link(exe, agy); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), agy, "-test.run=^TestAntigravityForegroundProcess$")
	cmd.Env = append(os.Environ(), "AX_TEST_AGY_PRESENCE="+db)
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); cmd.Wait() }()
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("fixture startup: %q %v", line, err)
	}
	if got := AntigravitySession(h, cmd.Process.Pid); got != agyFirst {
		t.Fatalf("foreground client resolved to %q, want %q", got, agyFirst)
	}
	if got := AntigravitySession(h, os.Getpid()); got != "" {
		t.Fatalf("wrong process resolved to %q", got)
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := filepath.Join(dir, "config.toml")
	t.Setenv("AX_CONFIG", cfg)
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("auto_stores=false\n[[harness]]\nname='antigravity'\ndb=[%q]\n", db)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{agyFirst, agySecond} {
		if err := StartDirect(id, cmd.Process.Pid, "'agy' '--conversation' '"+id+"'"); err != nil {
			t.Fatal(err)
		}
	}
	if snap := Snapshot(); len(snap) != 1 || snap[agyFirst].PID != cmd.Process.Pid {
		t.Fatalf("stale resume marker survived conversation switch: %+v", snap)
	}
}

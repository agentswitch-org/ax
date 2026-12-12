//go:build unix

package mux

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Exercise the real Pi TUI with an isolated HOME, no credentials or model
// requests. The test extension observes Pi's identity independently of AX.
func TestTmuxDirectPiIntegration(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TMUX") != "1" || os.Getenv("AX_TEST_PI") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_TMUX=1, AX_TEST_PI=1 and absolute AX_TEST_BINARY")
	}
	home := t.TempDir()
	socket := fmt.Sprintf("ax-pi-%d-%d", os.Getpid(), time.Now().UnixNano())
	env := []string{
		"HOME=" + home, "PATH=" + os.Getenv("PATH"), "LANG=en_US.UTF-8",
		"AX_CONFIG=" + home + "/ax.toml", "XDG_STATE_HOME=" + home + "/state",
		"PI_OFFLINE=1",
	}
	command := func(bin string, args ...string) *exec.Cmd {
		c := exec.Command(bin, args...)
		c.Dir, c.Env = home, env
		return c
	}
	run := func(c *exec.Cmd) string {
		t.Helper()
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v: %s", c.Args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tmuxCmd := func(args ...string) *exec.Cmd {
		return command("tmux", append([]string{"-L", socket}, args...)...)
	}
	defer func() { _ = tmuxCmd("kill-server").Run() }()
	observer := filepath.Join(home, "observer.ts")
	if err := os.WriteFile(observer, []byte(`import {writeFileSync} from 'node:fs'
export default pi => pi.on('session_start', (_, ctx) => {
  writeFileSync('identity', ctx.sessionManager.getSessionId())
})`), 0600); err != nil {
		t.Fatal(err)
	}
	first := run(tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "-x", "120", "-y", "40", "-P", "-F", "#{pane_id}", "cat"))
	env = append(env, "TMUX="+run(tmuxCmd("display-message", "-p", "#{socket_path},#{pid},0")), "TMUX_PANE="+first)
	pane := run(tmuxCmd("new-window", "-d", "-t", "fixture:", "-P", "-F", "#{pane_id}", "-c", home, "--", ax, "pi", "--no-approve", "--no-mcp", "--no-tools", "--tui-mode", "regular", "-e", observer))
	screen := func() string { return run(tmuxCmd("capture-pane", "-p", "-t", pane)) }
	wait := func(check func() bool) {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out: %s\n%s", screen(), run(command(ax, "list", "--json")))
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// Pi normally persists its first transcript after a model response. Index
	// a separate fixture in this disposable store to test the same join offline.
	checkSession := func(previous string) string {
		t.Helper()
		var id string
		wait(func() bool {
			data, _ := os.ReadFile(filepath.Join(home, "identity"))
			id = string(data)
			return uuid.Validate(id) == nil && id != previous
		})
		store := filepath.Join(home, ".pi", "agent", "sessions", "fixture")
		if err := os.MkdirAll(store, 0700); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"timestamp":"2026-01-01T12:00:00Z","cwd":%q}
{"type":"message","id":"m1","timestamp":"2026-01-01T12:00:01Z","message":{"role":"user","content":"fixture"}}
`, id, home)
		if err := os.WriteFile(filepath.Join(store, "test_"+id+".jsonl"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		wait(func() bool {
			var result struct {
				Sessions []struct{ ID, Harness, State string }
			}
			if err := json.Unmarshal([]byte(run(command(ax, "list", "--json"))), &result); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, row := range result.Sessions {
				if row.Harness == "pi" && row.State == "live" {
					if found || row.ID != id {
						return false
					}
					found = true
				}
			}
			return found
		})
		return id
	}
	original := checkSession("")
	if tag := run(tmuxCmd("display-message", "-p", "-t", pane, "#{@ax_session}")); tag != "" {
		t.Fatalf("unexpected persistent tag %q", tag)
	}
	run(command(ax, "send", original, "/new"))
	active := checkSession(original)
	if err := command(ax, "send", original, "--no-enter", "wrong-route").Run(); err == nil {
		t.Fatal("send accepted a stale launch ID")
	}
	run(command(ax, "send", active, "--no-enter", "route-ok"))
	wait(func() bool { return strings.Contains(screen(), "route-ok") })
	if strings.Contains(screen(), "wrong-route") || run(tmuxCmd("display-message", "-p", "#{pane_id}")) != first {
		t.Fatal("stale input arrived or focus moved")
	}
}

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

	"github.com/agentswitch-org/ax/internal/testcmd"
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
	stateHome := filepath.Join(home, "state")
	t.Setenv("XDG_STATE_HOME", stateHome)
	socket := fmt.Sprintf("ax-pi-%d-%d", os.Getpid(), time.Now().UnixNano())
	// Pin every Pi process, including cold sends and detached resumes, before
	// TUI startup. A wrapper process would change the native route's PID.
	_, owner, _ := strings.Cut(testcmd.OwnSupervisors(t), "=")
	preload := filepath.Join(home, "owner.cjs")
	if err := os.WriteFile(preload, []byte(fmt.Sprintf(`
if (process.env.AX_AGENT_FEED_PID === String(process.pid)) {
  const pin = require("node:net").createConnection(%q)
  const parent = Buffer.alloc(4)
  parent.writeUInt32BE(process.ppid)
  pin.write(parent)
  pin.on("error", () => process.exit(1))
  pin.on("close", () => process.exit(0))
  pin.resume()
  pin.unref()
}
`, owner)), 0600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + home, "PATH=" + os.Getenv("PATH"), "LANG=en_US.UTF-8",
		"AX_CONFIG=" + home + "/ax.toml", "XDG_STATE_HOME=" + stateHome,
		"PI_OFFLINE=1", fmt.Sprintf("NODE_OPTIONS=--require=%q", preload),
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
	dormant := uuid.NewString()
	store := filepath.Join(home, ".pi", "agent", "sessions", "fixture")
	template, err := os.ReadFile(filepath.Join(store, "test_"+active+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "test_"+dormant+".jsonl"), []byte(strings.ReplaceAll(string(template), active, dormant)), 0600); err != nil {
		t.Fatal(err)
	}
	cmds := []*exec.Cmd{command(ax, "attach", "--detach", "--args", "--no-mcp --no-tools --tui-mode regular", dormant), command(ax, "attach", "--detach", "--args", "--no-mcp --no-tools --tui-mode regular", dormant)}
	for _, cmd := range cmds {
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	var resumed string
	wait(func() bool {
		for _, row := range strings.Split(run(tmuxCmd("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}")), "\n") {
			fields := strings.Fields(row)
			if len(fields) != 2 || fields[1] != dormant {
				continue
			}
			if resumed != "" && resumed != fields[0] {
				t.Fatal("two panes own the same resumed Pi session")
			}
			resumed = fields[0]
		}
		return resumed != "" && command(ax, "send", dormant, "--no-enter", "resumed-route").Run() == nil
	})
	deadline := time.Now().Add(6 * time.Second)
	for !strings.Contains(run(tmuxCmd("capture-pane", "-p", "-t", resumed)), "resumed-route") {
		if time.Now().After(deadline) {
			t.Fatalf("input missing from resumed pane: %s", run(tmuxCmd("capture-pane", "-p", "-t", resumed)))
		}
		time.Sleep(100 * time.Millisecond)
	}
	if run(tmuxCmd("display-message", "-p", "#{pane_id}")) != first {
		t.Fatal("detached resume moved focus")
	}
	cold := uuid.NewString()
	if err := os.WriteFile(filepath.Join(store, "test_"+cold+".jsonl"), []byte(strings.ReplaceAll(string(template), active, cold)), 0600); err != nil {
		t.Fatal(err)
	}
	extensions := filepath.Join(home, ".pi", "agent", "extensions")
	if err := os.MkdirAll(extensions, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extensions, "observe.ts"), []byte(`import {appendFileSync} from 'node:fs'
export default pi => pi.on('input', (event,ctx) => {
  if(event.text === "fixture message") {
    appendFileSync("received",ctx.sessionManager.getSessionId()+"\n")
    return {action:"handled"}
  }
})`), 0600); err != nil {
		t.Fatal(err)
	}
	output, sendErr := command(ax, "send", cold, "fixture message").CombinedOutput()
	var coldPane string
	for _, row := range strings.Split(run(tmuxCmd("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}")), "\n") {
		fields := strings.Fields(row)
		if len(fields) == 2 && fields[1] == cold {
			coldPane = fields[0]
		}
	}
	if coldPane == "" {
		t.Fatal("sending to a dormant session did not open its pane")
	}
	if sendErr != nil {
		t.Fatalf("cold send failed: %v: %s", sendErr, output)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(filepath.Join(home, "received"))
		if string(data) == cold+"\n" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Pi input event missing: %s", run(tmuxCmd("capture-pane", "-p", "-t", coldPane)))
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Detached new uses the same Service.Launch path as ax serve and ax
	// connect. The returned UUID must accept input before the first save.
	raw := run(command(ax, "new", "--detach", "--json", "--dir", home, "--target", "fixture", "pi", "--", "--no-approve", "--no-mcp", "--no-tools", "--tui-mode", "regular", "-e", observer))
	var launched struct {
		ID     string `json:"id"`
		PaneID string `json:"pane_id"`
	}
	if err := json.Unmarshal([]byte(raw), &launched); err != nil || launched.ID == "" || launched.PaneID == "" {
		t.Fatalf("bad detached launch: %s (%v)", raw, err)
	}
	if data, err := os.ReadFile(filepath.Join(home, "identity")); err != nil || string(data) != launched.ID {
		t.Fatalf("service returned %q but Pi reported %q: %v", launched.ID, data, err)
	}
	run(command(ax, "send", launched.ID, "--no-enter", "first-draft"))
	wait(func() bool {
		return strings.Contains(run(tmuxCmd("capture-pane", "-p", "-t", strings.TrimPrefix(launched.PaneID, "tmux::"))), "first-draft")
	})
}

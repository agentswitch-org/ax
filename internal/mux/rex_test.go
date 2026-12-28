//go:build darwin || linux

package mux

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/rexcli"
)

func TestRexUnavailable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("REX_SERVER", "unix://"+dir+"/missing.sock")
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", "block:short")
	if rexCaller() || currentRex().Active() {
		t.Fatal("relative selector accepted as a caller")
	}
	t.Setenv("REX_BLOCK", "block:01000000-0000-4000-8000-000000000000")
	if _, ok := probedRex(); ok || currentRex().Active() {
		t.Fatal("activated a missing CLI or server")
	}
	t.Chdir(dir)
	if err := os.WriteFile("rex", []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", ".")
	if _, err := rexcli.LookPath(); err == nil {
		t.Fatal("executed a relative rex binary")
	}
	t.Setenv("PATH", dir)
	for _, address := range []string{"ssh://host", "unix://other/path", "unix:relative", "unix://" + dir + "/rex"} {
		t.Setenv("REX_SERVER", address)
		if _, ok := probedRex(); ok {
			t.Fatalf("accepted nonlocal or non-socket endpoint %q", address)
		}
	}
}

func TestRexCommandErrorSanitization(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, wantScript, wantRPC string
		forbid                            []string
	}{
		{
			name:       "static script code",
			stderr:     "Error: ax_rex:origin_process\n",
			wantScript: "origin_process",
		},
		{
			name:       "script code with lua line",
			stderr:     "Error: -e:14: ax_rex:stale_revision\n",
			wantScript: "stale_revision",
		},
		{
			name:       "script code with rpc status redacts path",
			stderr:     "Error: ax_rex:new_window: stream response \"control-3\" failed: posix_spawn /secret/bin/tool: no such file (status=500 code=internal)\n",
			wantScript: "new_window",
			wantRPC:    "status=500 code=internal",
			forbid:     []string{"/secret/bin/tool", "posix_spawn"},
		},
		{
			name:    "rpc status without script tag",
			stderr:  "Error: stream response \"control-4\" failed: rex 1.0.1 did not answer (status=504 code=timeout)\n",
			wantRPC: "status=504 code=timeout",
		},
		{
			name:    "bare lua assertion",
			stderr:  "Error: -e:8: assertion failed!\n",
			wantRPC: "assertion failed",
		},
		{
			name:   "unlisted script or rpc tokens are ignored",
			stderr: "Error: ax_rex:unlisted_token (status=500 code=custom_secret_code)\n",
			forbid: []string{"unlisted_token", "custom_secret_code"},
		},
		{
			name:   "prompt content is never echoed or spoofed",
			stderr: "Error: bad paste \"ax_rex:origin_process secret prompt text\"\n",
			forbid: []string{"origin_process", "secret prompt text"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script, rpc, _ := parseRexStderr(tc.stderr)
			if script != tc.wantScript || rpc != tc.wantRPC {
				t.Fatalf("parseRexStderr = (%q, %q); want (%q, %q)", script, rpc, tc.wantScript, tc.wantRPC)
			}
			err := rexCommandError("do", &exec.ExitError{Stderr: []byte(tc.stderr)})
			msg := err.Error()
			if tc.wantScript != "" && !strings.Contains(msg, tc.wantScript) {
				t.Fatalf("missing script code %q in %q", tc.wantScript, msg)
			}
			if tc.wantRPC != "" && !strings.Contains(msg, tc.wantRPC) {
				t.Fatalf("missing rpc code %q in %q", tc.wantRPC, msg)
			}
			for _, bad := range tc.forbid {
				if strings.Contains(msg, bad) {
					t.Fatalf("leaked %q in %q", bad, msg)
				}
			}
		})
	}
	for _, code := range []string{"origin_process", "stale_revision", "focus_lost", "client_missing"} {
		if !rexManagedPreCreateError(code) {
			t.Fatalf("expected %q to be pre-create error", code)
		}
	}
	for _, code := range []string{"", "new_window", "duplicate_window", "focus_confirm", "target_process"} {
		if rexManagedPreCreateError(code) {
			t.Fatalf("unexpected pre-create classification for %q", code)
		}
	}
}

func TestRexLaunchError(t *testing.T) {
	const reason = "open /dev/ptmx: no pty is free"
	const status = " (status=500 code=internal)"
	for _, tc := range []struct {
		name, stderr string
		exhausted    bool
	}{
		{"direct", "Error: " + reason, true},
		{"API", "Error: stream response \"secret\" failed: " + reason + ", which usually means the system has as many open as sysctl kern.tty.ptmx_max" + status + "\n", true},
		{"managed", "Error: -e:8: ax_rex:new_window: stream response \"secret\" failed: " + reason + status, true},
		{"opaque", "Error: stream response \"secret\" failed: internal" + status, false},
		{"other failure", "Error: posix_spawn /secret: no such file" + status, false},
		{"other ptmx error", "Error: open /dev/ptmx: permission denied" + status, false},
		{"quoted content", "Error: bad command \"secret: " + reason + "\"" + status, false},
		{"other output", "secret: " + reason + "\nError: internal" + status, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit := &exec.ExitError{Stderr: []byte(tc.stderr)}
			cause := rexCommandError("api", exit)
			err := rexLaunchError("launch", fmt.Errorf("session.new_window: %w", cause))
			msg := err.Error()
			if !errors.Is(err, cause) || !errors.Is(err, exit) || !strings.Contains(msg, "check tabs before retrying") {
				t.Fatalf("lost launch warning or cause: %v", err)
			}
			if strings.Contains(msg, "no free PTYs") != tc.exhausted || strings.Contains(msg, "Close unused terminals") != tc.exhausted {
				t.Fatalf("incorrect PTY advice: %v", err)
			}
			for _, bad := range []string{"secret", "/dev/ptmx", "sysctl", "posix_spawn"} {
				if strings.Contains(msg, bad) {
					t.Fatalf("leaked %q in %q", bad, msg)
				}
			}
			if strings.Contains(tc.stderr, status) && !strings.Contains(msg, "status=500 code=internal") {
				t.Fatalf("lost RPC status: %v", err)
			}
		})
	}
}

func TestRexLaunchHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "user home")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	layout, err := rexTerminalLayout(AgentPlacement{Dir: config.ExpandHome("~"), Command: "agy"})
	if err != nil {
		t.Fatal(err)
	}
	opts := layout["block"].(map[string]any)["options"].(map[string]any)
	if opts["cwd"] != home {
		t.Fatalf("Rex cwd = %q, want %q", opts["cwd"], home)
	}
}

func TestRexProcessIdentity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Default()
	pid := os.Getpid()
	const id = "01000000-0000-4000-8000-000000000001"
	if err := live.StartDirect(id, pid, "claude --model example"); err != nil {
		t.Fatal(err)
	}
	entry, ok := live.Lookup(id)
	if !ok {
		t.Fatal("missing registry entry")
	}
	for _, tc := range []struct {
		argv       []string
		agent, tag string
	}{
		{[]string{"claude", "--model", "example"}, "claude", id},
		{[]string{"claude", "--model", "changed"}, "claude", ""},
		{[]string{"omp", "--session-id", id}, "omp", ""},
		{[]string{"bun", "/usr/local/bin/omp", "--session-id", id}, "omp", ""},
		{[]string{"vim", "claude", "--session-id", id}, "", ""},
		{[]string{"ssh", "host", "ax", "attach", id}, "", ""},
		{[]string{"tmux", "attach", "-t", id}, "", ""},
	} {
		p := Pane{PID: pid, Cmd: tc.argv[0], Title: "claude --session-id " + id}
		rexIdentify(&p, rexProcess{PID: pid, Name: p.Cmd}, tc.argv, cfg, cfg.HarnessNames(), id, entry)
		if p.Tag != tc.tag || p.Agent != tc.agent || p.SessionID != "" || p.Start != "" {
			t.Errorf("%s: agent=%q tag=%q session=%q", p.Cmd, p.Agent, p.Tag, p.SessionID)
		}
	}
}

// Opt in to a stock server in a private state directory. Never fall back
// to another endpoint, or run the caller's init.lua or shell profile.
func TestRexNativeDiscovery(t *testing.T) {
	if os.Getenv("AX_TEST_REX") != "1" {
		t.Skip("set AX_TEST_REX=1 to run against an isolated Rex server")
	}
	exe, err := rexcli.LookPath()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "ax-rex-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("HOME", dir)
	for _, k := range []string{"XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(dir, k))
	}
	for _, k := range []string{"AX_CONFIG", "REX_BLOCK", "REX_CLIENT", "REX_SERVER", "AX_REX_ORIGIN", "TERM_PROGRAM"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", filepath.Dir(exe)+":/usr/bin:/bin")
	sock := filepath.Join(dir, "private.sock")
	if runtime.GOOS == "darwin" {
		sock = filepath.Join(dir, "Library", "Application Support", "rex", "server.sock")
	}
	if err := os.MkdirAll(filepath.Dir(sock), 0700); err != nil {
		t.Fatal(err)
	}
	endpoint := (&url.URL{Scheme: "unix", Path: sock}).String()
	initFile := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(initFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	start := func() func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		cmd := exec.CommandContext(ctx, exe, "--autostart=false", "server", "run", "--listen", endpoint, "--state-dir", dir, "--restore=false", "--config", initFile)
		log, err := cmd.StderrPipe()
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		stop := func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Signal(os.Interrupt)
				_ = cmd.Wait()
			}
			cancel()
		}
		t.Cleanup(stop)
		scanner := bufio.NewScanner(log)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "Rex server ready") {
				go io.Copy(io.Discard, log)
				return stop
			}
		}
		t.Fatal("isolated Rex server failed to start")
		return nil
	}
	stop := start()
	t.Setenv("REX_SERVER", endpoint)
	r, ok := probedRex()
	if !ok || !r.Active() || r.currentPane() != "" {
		t.Fatal("cannot probe isolated server from outside Rex")
	}
	if runtime.GOOS == "darwin" {
		t.Setenv("REX_SERVER", "")
		outside, ok := probedRex()
		if !ok || outside.generation != r.generation || outside.scope() != r.scope() {
			t.Fatal("default Mac endpoint did not find isolated server")
		}
		t.Setenv("REX_SERVER", "unix://"+dir+"/stale.sock")
		if _, ok := probedRex(); ok {
			t.Fatal("unavailable explicit endpoint fell back to the default server")
		}
		t.Setenv("REX_SERVER", endpoint)
	}
	if inv, err := r.Inventory(); err != nil || !inv.Complete || len(inv.Windows) != 0 {
		t.Fatalf("empty inventory: %v %+v", err, inv)
	}
	// Distinct invoked paths point to the same harmless terminal reader.
	// Copying a system binary instead would invalidate its macOS signature.
	layout := func(name, label string, args ...string) map[string]any {
		path := filepath.Join(dir, name)
		if err := os.Symlink("/bin/cat", path); err != nil {
			t.Fatal(err)
		}
		opts := map[string]any{"shell": "none", "login": false, "command": append([]string{path}, args...), "cwd": dir}
		return map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": label, "options": opts}}
	}
	var created struct {
		ID      string `json:"session_id"`
		Initial []struct {
			ID     string   `json:"window_id"`
			Blocks []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	windows := []map[string]any{
		{"window_label": "source", "layout": layout("claude", "shell")},
		{"window_label": "viewer", "layout": layout("ssh", "claude")},
		{"window_label": "viewer2", "layout": layout("tmux", "omp")},
	}
	if err := r.call("session.create", map[string]any{"label": "sandbox", "initial_windows": windows}, &created); err != nil {
		t.Fatal(err)
	}
	wid, bid := created.Initial[0].ID, created.Initial[0].Blocks[0]
	inv, err := r.Inventory()
	if err != nil || !inv.Complete || len(inv.Panes) != 3 || inv.OriginPane != "" {
		t.Fatalf("native inventory: %v %+v", err, inv)
	}
	for _, viewer := range inv.Panes[1:] {
		if viewer.PID <= 1 || viewer.rootPID != viewer.PID || viewer.Cmd != "cat" || viewer.Agent != "" || viewer.SessionID != "" {
			t.Fatalf("viewer misidentified: %+v", viewer)
		}
	}
	p := inv.Panes[0]
	if p.ID != bid || p.PID <= 1 || p.Agent != "claude" || p.SessionID != "" || p.Location.Instance != r.generation || p.Location.WindowID != wid {
		t.Fatalf("unexpected foreground: %+v", p)
	}
	if _, ok := ObserveForeground(t.Context(), r, p); !ok {
		t.Fatal("native foreground not verified")
	}
	moved := p
	moved.Location.WindowID = created.Initial[1].ID
	if _, ok := ObserveForeground(t.Context(), r, moved); ok {
		t.Fatal("accepted a different Target")
	}
	if err := os.Symlink("/dev/tty", filepath.Join(dir, "pick")); err != nil {
		t.Fatal(err)
	}
	var layer struct {
		Blocks []string `json:"block_ids"`
	}
	if err := r.call("session.new_layer", map[string]any{"session_id": created.ID, "window_id": wid, "bounds": []float64{0.1, 0.1, 0.8, 0.8}, "layout": layout("ax", "AgentSwitch", "pick"), "focus": true}, &layer); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_BLOCK", layer.Blocks[0])
	t.Setenv("AX_REX_ORIGIN", bid)
	picker := currentRex()
	inv, err = picker.Inventory()
	if err != nil || len(inv.Panes) != 3 || inv.OriginPane != bid || inv.Origin.Key() != p.Location.Key() || picker.currentPane() != layer.Blocks[0] || len(r.Panes()) != 3 {
		t.Fatalf("picker origin: %v %+v", err, inv)
	}
	t.Setenv("AX_REX_ORIGIN", created.Initial[1].Blocks[0])
	if _, err := currentRex().Inventory(); err == nil {
		t.Fatal("accepted origin in another window")
	}
	if err := r.call("session.set_window_label", map[string]string{"session_id": created.ID, "window_id": wid, "label": "renamed"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := ObserveForeground(t.Context(), r, p); !ok {
		t.Fatal("a rename changed native identity")
	}
	const first = "01000000-0000-4000-8000-000000000001"
	const second = "01000000-0000-4000-8000-000000000002"
	cmd := filepath.Join(dir, "claude")
	if err := live.StartDirect(first, p.PID, cmd); err != nil {
		t.Fatal(err)
	}
	if err := r.SendChecked(bid, first, `literal $(echo unsafe) '"`, true, nil); err != nil {
		t.Fatal(err)
	}
	if text, err := r.ReadScreen(bid); err != nil || !strings.Contains(text, `literal $(echo unsafe) '"`) || !strings.Contains(r.PaneTail(first, 1), "unsafe") {
		t.Fatalf("capture: %v %q", err, text)
	}
	if err := r.SendChecked(bid, first, "staged", true, func(Pane) error {
		live.Remove(first)
		return live.StartDirect(second, p.PID, cmd)
	}); !errors.Is(err, ErrTextStaged) {
		t.Fatalf("switch after paste: %v", err)
	}
	if r.SendChecked(bid, first, "wrong", true, nil) == nil || r.InterruptChecked(bid, first, nil) == nil || r.closeChecked(bid, first, nil) == nil {
		t.Fatal("accepted stale owner")
	}
	if text, err := r.ReadScreen(bid); err != nil || strings.Contains(text, "wrong") || strings.Count(text, "staged") != 1 {
		t.Fatalf("unexpected input after owner switch: %v %q", err, text)
	}
	if err := r.closeChecked(bid, second, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadScreen(bid); err == nil {
		t.Fatal("read closed block")
	}
	if err := os.WriteFile(filepath.Join(dir, "lines"), []byte(strings.Repeat("line of text\n", 8000)+"last line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var extra struct {
		Blocks []string `json:"block_ids"`
	}
	if err := r.call("session.new_window", map[string]any{"session_id": created.ID, "layout": layout("codex", "test", "lines", "-")}, &extra); err != nil {
		t.Fatal(err)
	}
	id := extra.Blocks[0]
	current, found := SessionPane(r.Panes(), id)
	if !found || current.Agent != "codex" {
		t.Fatal("missing second terminal")
	}
	if text, err := r.ReadScreen(id); err != nil || len(text) > 65536 || !strings.Contains(text, "last line") {
		t.Fatalf("large capture: %v bytes=%d", err, len(text))
	}
	if err := live.StartDirect(first, current.PID, filepath.Join(dir, "codex")+" lines -"); err != nil {
		t.Fatal(err)
	}
	if err := r.InterruptChecked(id, first, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadScreen(id); err == nil {
		t.Fatal("interrupt did not stop the selected reader")
	}
	stop()
	if _, err := r.Inventory(); err == nil {
		t.Fatal("accepted disconnected server")
	}
	start()
	next, ok := probedRex()
	if !ok || next.generation == r.generation || next.scope() != r.scope() || r.Active() {
		t.Fatal("failed to separate generations at the same endpoint")
	}
}

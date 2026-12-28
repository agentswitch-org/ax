//go:build darwin || linux

package service

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestRexLayoutNativeActions(t *testing.T) {
	if os.Getenv("AX_TEST_REX") != "1" {
		t.Skip("set AX_TEST_REX=1 to use an isolated Rex server")
	}
	exe, err := rexcli.LookPath()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "ax-rex-layout-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	for _, k := range []string{"HOME", "ZDOTDIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, dir)
	}
	for _, k := range []string{"REX_BLOCK", "REX_CLIENT", "AX_REX_ORIGIN", "TERM_PROGRAM", "AX_CONFIG", "TMUX", "TMUX_PANE"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", filepath.Dir(exe)+":/usr/bin:/bin")
	// Reproduce macOS login -> zsh -> profile bash -> zsh. The profile
	// records the actual login PID only after the nested helper exits.
	if runtime.GOOS == "darwin" {
		t.Setenv("SHELL", "/bin/zsh")
		profile := `/bin/bash -c '/bin/sleep 0.35; :'
print -r -- "$$" > "$ZDOTDIR/ready-$REX_BLOCK"
`
		if err := os.WriteFile(filepath.Join(dir, ".zshrc"), []byte(profile), 0600); err != nil {
			t.Fatal(err)
		}
	}
	endpoint := "unix://" + dir + "/rex.sock"
	t.Setenv("REX_SERVER", endpoint)
	init := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(init, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	server := exec.CommandContext(ctx, exe, "--autostart=false", "server", "run", "--listen", endpoint, "--state-dir", dir, "--restore=false", "--config", init)
	log, err := server.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = server.Process.Signal(os.Interrupt); _ = server.Wait() }()
	scanner := bufio.NewScanner(log)
	for scanner.Scan() {
		if strings.Contains(scanner.Text(), "Rex server ready") {
			break
		}
	}
	// Rex logs each control request. Keep draining after readiness so a
	// full stderr pipe cannot stall the server during layout changes.
	go func() {
		for scanner.Scan() {
		}
	}()
	if out, err := exec.CommandContext(ctx, exe, "--server", endpoint, "--autostart=false", "new", "demo", "--window", "first", "--shell=none", "-c", dir, "--json", "--", "/bin/cat").CombinedOutput(); err != nil {
		t.Fatalf("create: %v %s", err, out)
	}
	serviceFor := func(names ...string) *Service {
		return New(Options{LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Muxes = names; return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	}
	svc := serviceFor("rex")
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil || len(snap.Sessions) != 1 || !adopt.IsNonAgentID(snap.Sessions[0].Key) {
		t.Fatalf("initial inventory: %+v %v", snap.Sessions, err)
	}
	layout, err := svc.SessionTargetLayout(ctx, snap.Sessions[0].Key)
	if err != nil || layout.Mux != "rex" || !layout.Controllable || !strings.HasPrefix(layout.ActivePaneID, "block:") || layout.Panes[0].Kind != "shell" {
		t.Fatalf("initial view: %+v %v", layout, err)
	}
	if _, err := svc.ResolvePaneStream(ctx, layout.Location.ToMux(), layout.ActivePaneID); err == nil {
		t.Fatal("Rex pane offered as tmux stream")
	}
	first := layout.Panes[0]
	act := func(action, dirName string, p TargetPane) {
		t.Helper()
		next, err := svc.TargetAction(ctx, TargetActionOptions{Action: action, Location: layout.Location, PaneID: p.PaneID, SessionID: p.SessionID, Direction: dirName, Dir: dir, Amount: 20})
		if err != nil {
			t.Fatalf("%s %s: %v", action, dirName, err)
		}
		layout = next
		if action != "split_h" && action != "split_v" && action != "new_target" {
			return
		}
		for _, tile := range layout.Panes {
			if !tile.Active {
				continue
			}
			plan, err := svc.PlanLocationTerminalWithOptions(ctx, layout.Location.ToMux(), tile.PaneID, TerminalOptions{AttachOnly: true})
			if err != nil {
				t.Fatalf("plan %s screen: %v", action, err)
			}
			ready, err := svc.FinalizeSessionTerminal(ctx, plan)
			if err != nil || ready.rexPane == nil || ready.rexPane.Cmd != tile.Cmd {
				t.Fatalf("%s screen changed owner from %s: %v", action, tile.Cmd, err)
			}
			if runtime.GOOS == "darwin" {
				pid, err := os.ReadFile(filepath.Join(dir, "ready-"+tile.PaneID))
				if err != nil || tile.Cmd != "zsh" || strings.TrimSpace(string(pid)) != strconv.Itoa(ready.rexPane.PID) {
					t.Fatalf("%s published %s pid %d before login finished: %s %v", action, tile.Cmd, ready.rexPane.PID, pid, err)
				}
			}
			fresh, err := svc.SessionTargetLayout(ctx, tile.SessionID)
			if err != nil || fresh.ActivePaneID != tile.PaneID {
				t.Fatalf("%s published stale process key %q: %v", action, tile.SessionID, err)
			}
			return
		}
		t.Fatalf("no active pane after %s", action)
	}
	act("split_h", "", first)
	if len(layout.Panes) != 2 || layout.Panes[1].Left != 500 || layout.Panes[1].PaneID != layout.ActivePaneID {
		t.Fatalf("horizontal: %+v", layout)
	}
	second := layout.Panes[1]
	act("split_v", "", first)
	if len(layout.Panes) != 3 || layout.Panes[1].Top != 500 || layout.Panes[2].PaneID != second.PaneID {
		t.Fatalf("vertical: %+v", layout)
	}
	act("focus_pane", "", first)
	if layout.ActivePaneID != first.PaneID {
		t.Fatal("focus changed Location")
	}
	act("focus_pane", "right", first)
	if layout.ActivePaneID != second.PaneID {
		t.Fatal("direction did not select right neighbor")
	}
	act("resize_pane", "left", second)
	if layout.Panes[2].Left != 480 {
		t.Fatalf("resize: %+v", layout.Panes)
	}
	act("zoom_pane", "", first)
	if !layout.Zoomed || layout.ActivePaneID != first.PaneID {
		t.Fatalf("zoom: %+v", layout)
	}
	act("zoom_pane", "", first)
	if layout.Zoomed {
		t.Fatal("zoom did not restore")
	}
	act("swap_pane", "up", first)
	if layout.Panes[2].PaneID != first.PaneID {
		t.Fatal("swap did not wrap")
	}
	orig := layout.Location
	act("new_target", "", first)
	if len(layout.Siblings) != 2 || layout.Location.WindowID == orig.WindowID {
		t.Fatalf("new window: %+v", layout)
	}
	newPane := layout.Panes[0]
	for _, bad := range []TargetActionOptions{
		{Action: "close_pane", Location: layout.Location, PaneID: first.PaneID, SessionID: first.SessionID},
		{Action: "close_pane", Location: layout.Location, PaneID: newPane.PaneID, SessionID: second.SessionID},
		{Action: "close_pane", Location: layout.Location, PaneID: newPane.PaneID},
		{Action: "split_h", Location: TargetLocation{Instance: "rex:stale", SessionID: orig.SessionID, WindowID: orig.WindowID}, PaneID: first.PaneID},
	} {
		if _, err := svc.TargetAction(ctx, bad); err == nil {
			t.Fatalf("stale action accepted: %+v", bad)
		}
	}
	act("prev_target", "", newPane)
	if layout.Location.WindowID != orig.WindowID || len(layout.Panes) != 3 {
		t.Fatalf("previous: %+v", layout)
	}
	act("next_target", "", first)
	if layout.ActivePaneID != newPane.PaneID {
		t.Fatalf("next: %+v", layout)
	}
	act("close_pane", "", newPane)
	if !layout.Closed {
		t.Fatal("last block did not close its window")
	}
	svc = serviceFor("rex", "zellij")
	composite := orig.ToMux()
	composite.Instance = "rex::" + composite.Instance
	layout, err = svc.TargetLayout(ctx, composite)
	if err != nil || layout.Location.Instance != composite.Instance || len(layout.Panes) != 3 || layout.Panes[2].PaneID != first.PaneID {
		t.Fatalf("composite layout: %+v %v", layout, err)
	}
	act("close_pane", "", layout.Panes[2])
	if len(layout.Panes) != 2 || layout.Closed {
		t.Fatalf("composite close: %+v", layout)
	}
	act("split_h", "", layout.Panes[0])
	if len(layout.Panes) != 3 {
		t.Fatalf("composite split replayed: %+v", layout)
	}
}

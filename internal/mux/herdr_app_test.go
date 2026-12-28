package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

func TestDesktopAgentIdentity(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000042"
	var term desktopTerminal
	if err := json.Unmarshal([]byte(`{"address":"t8","state":"live","foreground":{"name":"node","pid":44,"argv":["node","/bin/pi","--session","/example/2026-01-01_00000000-0000-4000-8000-000000000042.jsonl"]}}`), &term); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{"pi": true}
	if p := term.pane(Location{}, names); p.SessionID != id || p.PID != 44 {
		t.Fatalf("Pi identity: %+v", p)
	}
	term.Labels = map[string]string{desktopAgent: "old", desktopPID: "43"}
	if p := term.pane(Location{}, names); p.Tag != "" || p.SessionID != id {
		t.Fatalf("stale label overrode current process: %+v", p)
	}
	term.Foreground.Name = "zsh"
	term.Labels[desktopPID] = "44"
	if p := term.pane(Location{}, names); p.SessionID != "" {
		t.Fatalf("shell inherited conversation: %+v", p)
	}
	if desktopAddress("other/t8") || desktopAddress("") || !desktopAddress("t1b") {
		t.Fatal("unsafe Core address selection")
	}
	if _, ok := New("herdr-app").(desktop); !ok {
		t.Fatal("explicit Desktop selection lost")
	}
}

func TestDesktopPlacement(t *testing.T) {
	root := os.Getenv("AX_TEST_HERDR_APP_ROOT")
	if root == "" {
		t.Skip("requires an isolated, running Herdr Desktop fixture")
	}
	if !filepath.IsAbs(root) || os.Getenv("HERDR_APP_HOME") != filepath.Join(root, "app") || os.Getenv("HC_SOCKET") != filepath.Join(root, "run", "test.sock") || os.Getenv("XDG_STATE_HOME") != filepath.Join(root, "state") {
		t.Fatal("Desktop test requires dedicated app, socket and state directories")
	}
	d := desktop{}
	id := "ax-fixture-" + time.Now().Format("150405.000000000")
	space, err := CreateLocation(desktop{}, Location{}, id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		s, err := d.snapshot()
		if err == nil {
			if r, ok := s.Windows[space.Key()]; ok {
				if err = d.changeLocation(r.Location, "close", "", Location{}); err != nil {
					t.Error(err)
				}
			}
		}
	})
	dest, err := CreateLocation(desktop{}, space, "destination")
	if err != nil {
		t.Fatal(err)
	}
	// The mux test binary runs both the foreground viewer (TestMain) and
	// the isolated echo harness (TestHerdrHarnessProcess) under supervision.
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(exe)
	cfg := filepath.Join(t.TempDir(), "ax.toml")
	settings := fmt.Sprintf("mux_close_on_exit=true\noffline=true\nauto_stores=false\n[[harness]]\nname=%q\n", name)
	if err = os.WriteFile(cfg, []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfg)
	// A label matching the requested Session must not authorize a non-agent.
	nonAgent := id + "-cat"
	cat, err := d.PlaceAgent(space, AgentPlacement{Agent: nonAgent, Title: "non-agent", Dir: root, Command: "exec /bin/cat"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Send(nonAgent, "must not reach cat", true); err == nil || !strings.Contains(err.Error(), `running "cat", not the expected harness`) {
		t.Fatalf("non-agent ownership guard: %v", err)
	}
	if err := d.changeLocation(cat, "close", "", Location{}); err != nil {
		t.Fatal(err)
	}

	testcmd.OwnSupervisors(t)
	info, err := broker.Start(t.Context(), broker.Spec{
		ID: id, Harness: name, Format: "fixture", Dir: root, Env: os.Environ(),
		Argv: []string{exe, "-test.run=^TestHerdrHarnessProcess$", "fixture", "--resume", id},
		Cols: 100, Rows: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
	viewer := "exec " + quoteShellArgv([]string{"/usr/bin/env", "XDG_STATE_HOME=" + os.Getenv("XDG_STATE_HOME"), exe, "__ax_view", id, info.RunID})
	spec := AgentPlacement{Agent: id, Title: "source", Dir: root, Command: viewer}
	verifyViewer := func(p Pane) {
		t.Helper()
		inv, err := d.Inventory()
		fresh, ok := broker.Lookup(id)
		got := inv.LiveSessions[id]
		if err != nil || !ok || fresh.RunID != info.RunID || fresh.PID != info.PID ||
			len(fresh.Clients) != 1 || fresh.Clients[0] != p.PID || p.PID == info.PID ||
			!got.Managed || !got.SessionVerified || got.ID != p.ID || got.PID != p.PID || got.Location != p.Location {
			t.Fatalf("wrong Desktop viewer: %+v; owner=%+v, err=%v", got, fresh, err)
		}
	}
	src, err := d.PlaceAgent(space, spec)
	if err != nil {
		t.Fatal(err)
	}
	p, err := d.agent(id)
	if err != nil || p.Location != src || p.PID <= 0 {
		t.Fatalf("cold placement: %+v, %v", p, err)
	}
	verifyViewer(p)
	again, err := d.PlaceAgent(space, AgentPlacement{Agent: id, Pane: p.ID, Title: "source"})
	if err != nil || again != src {
		t.Fatalf("single terminal changed Target: %v -> %v %v", src, again, err)
	}
	retained, err := d.agent(id)
	if err != nil || retained.PID != p.PID || retained.ID != p.ID {
		t.Fatalf("terminal changed: %v %v", retained, err)
	}
	t.Setenv("HC_TERMINAL_ID", p.ID)
	if !desktopCaller() || CurrentPane("herdr-app") != p.ID {
		t.Fatal("inside Desktop auto detection failed")
	}
	if err = d.Send(id, "kept before move", true); err != nil {
		t.Fatal(err)
	}
	target, err := d.PlaceAgent(dest, AgentPlacement{Agent: id, Pane: p.ID})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := d.agent(id)
	if err != nil || target != dest || moved.Location != dest || moved.PID != p.PID || moved.ID != p.ID {
		t.Fatalf("live move changed identity or destination: %+v / %+v, %v", p, moved, err)
	}
	verifyViewer(moved)
	if err = d.Send(id, "must remain unsent", false); err == nil {
		t.Fatal("unsupported draft send succeeded")
	}
	output := d.PaneTail(id, 5)
	if !strings.Contains(output, "kept before move") || strings.Contains(output, "must remain unsent") {
		t.Fatalf("incorrect input or missing history after move: %q", output)
	}
	if err = d.Focus(p.ID); err != nil {
		t.Fatal(err)
	}
	if err = d.changeLocation(dest, "close", "", Location{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		s, err := d.snapshot()
		if err != nil {
			t.Fatal(err)
		}
		fresh, ok := broker.Lookup(id)
		if !ok || fresh.RunID != info.RunID || fresh.PID != info.PID {
			t.Fatal("closing the Desktop Target stopped or replaced its harness")
		}
		if _, exists := s.Windows[dest.Key()]; !exists && len(fresh.Clients) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("tab stayed open or viewer did not detach")
		}
		time.Sleep(60 * time.Millisecond)
	}
	t.Setenv("HC_TERMINAL_ID", "")
	if err = d.RestoreWindow(dest, spec, true); err != nil {
		t.Fatal(err)
	}
	restored, err := d.agent(id)
	if err != nil || restored.ID == p.ID || restored.Location != dest {
		t.Fatalf("wrong restored terminal: %+v, %v", restored, err)
	}
	verifyViewer(restored)
	var status struct{ Space, Tab string }
	if err = desktopApp(&status, "status"); err != nil || status.Space != space.SessionID || status.Tab != restored.Window {
		t.Fatalf("wrong Desktop focus: %+v, %v", status, err)
	}
}

func TestDesktopMenuVerb(t *testing.T) {
	const exe = "/opt/ax"
	for _, tc := range []struct {
		argv []string
		want string
	}{
		{[]string{exe, "bindings", "desktop", "pick"}, "pick"},
		{[]string{"wrapper", exe, "bindings", "desktop", "new"}, "new"},
		{[]string{"/bin/sh"}, ""},
		{[]string{exe, "pick"}, ""},
		{[]string{"/other/tool", "bindings", "desktop", "pick"}, ""},
	} {
		if got := desktopMenuVerb(tc.argv, exe); got != tc.want {
			t.Errorf("desktopMenuVerb(%q) = %q; want %q", tc.argv, got, tc.want)
		}
	}
}

func TestDesktopLauncherIsNotALocation(t *testing.T) {
	var layout desktopLayout
	if err := json.Unmarshal([]byte(`{"spaces":[{"id":"s","name":"AgentSwitch","tabs":[{"id":"real","name":"5","terminals":[{"terminal":"t1"}]},{"id":"menu","name":"5","terminals":[{"terminal":"t2"}]},{"id":"split","name":"shared","terminals":[{"terminal":"t3"},{"terminal":"t4"}]}]}]}`), &layout); err != nil {
		t.Fatal(err)
	}
	s := desktopSnapshot{Inventory: Inventory{Windows: map[string]LocationRecord{}}, shown: map[string]Location{}}
	s.readLayout(layout, "t2", "t2:s:real", map[string]bool{"t2": true, "t4": true})
	if len(s.Windows) != 3 || s.Origin.WindowID != "real" || s.shown["t2"].WindowID != "menu" {
		t.Fatalf("wrong inventory or origin: %+v", s)
	}
	for _, id := range []string{"real", "split", "menu"} {
		if _, ok := s.Windows[(Location{SessionID: "s", WindowID: id}).Key()]; ok != (id != "menu") {
			t.Errorf("tab %q present: %t", id, ok)
		}
	}
}

func TestDesktopLauncherPreservesExactPaneInSplit(t *testing.T) {
	var layout desktopLayout
	if err := json.Unmarshal([]byte(`{"spaces":[{"id":"s","tabs":[{"id":"split","terminals":[{"pane":"p1","terminal":"t1"},{"pane":"p2","terminal":"t2"}]}]}]}`), &layout); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ caller, launch, terminal string }{{"t8", "t8:s:split:p2", "t2"}, {"t8", "t8:s:split:gone", ""}, {"t1", "", "t1"}} {
		s := desktopSnapshot{Inventory: Inventory{Windows: map[string]LocationRecord{}}, shown: map[string]Location{}}
		s.readLayout(layout, tc.caller, tc.launch, nil)
		if s.Origin.WindowID != "split" || s.OriginPane != tc.terminal {
			t.Fatalf("%+v: got %+v %q", tc, s.Origin, s.OriginPane)
		}
	}
}

func TestDesktopLauncherOriginAndAgentlessInventory(t *testing.T) {
	var layout desktopLayout
	if err := json.Unmarshal([]byte(`{"spaces":[{"id":"s","name":"Orchard","active":true,"tabs":[{"id":"a","name":"Seedbed","terminals":[{"pane":"p1","terminal":"t1"}]},{"id":"b","name":"Launcher","active":true,"terminals":[{"pane":"p2","terminal":"t2"}]}]}]}`), &layout); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ caller, origin, want string }{{"t2", "t2:s:a", "Seedbed"}, {"t2", "", "Launcher"}, {"t1", "t2:s:b", "Seedbed"}, {"t2", "t2:gone", ""}} {
		s := desktopSnapshot{Inventory: Inventory{Windows: map[string]LocationRecord{}}, shown: map[string]Location{}}
		s.readLayout(layout, tc.caller, tc.origin, nil)
		if len(s.Windows) != 3 || s.Origin.Window != tc.want {
			t.Fatalf("got %d targets and origin %q, want 3 and %q", len(s.Windows), s.Origin.Window, tc.want)
		}
	}
	for cmd, want := range map[string]string{"pi --session-id fixture -n 'Aster bed'": "Aster bed", "pi -- --name ignored": "", "bash -c 'echo pi --name not-a-name'": ""} {
		if got := piLaunchName(cmd); got != want {
			t.Errorf("launch name = %q, want %q", got, want)
		}
	}
}

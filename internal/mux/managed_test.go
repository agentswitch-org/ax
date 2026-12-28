package mux

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestManagedViewerBindings(t *testing.T) {
	loc := Location{Instance: "tmux::1:2", SessionID: "$1", WindowID: "@3"}
	link := loc
	link.SessionID = "$2"
	origin := Location{Instance: "rex::rex:server", SessionID: "session:one", WindowID: "window:one"}
	inv := Inventory{Windows: map[string]LocationRecord{}, Origin: origin, OriginPane: "rex::block:3"}
	const pid = 2000000001
	inv.indexPanes([]Pane{
		{Location: loc, ID: "tmux::%1", Tag: "old", PID: pid, SessionID: "old", Cmd: "ax"},
		{Location: link, ID: "tmux::%1", Tag: "old", PID: pid, SessionID: "old", Cmd: "ax"},
		{Location: origin, ID: inv.OriginPane, PID: pid + 1, Cmd: "ax"},
		{Location: origin, ID: "rex::block:4", PID: pid + 2, Cmd: "ax", Tag: "old", SessionID: "old", Start: "ax __ax_view old deadbeef", Title: "new"},
		{Location: origin, ID: "rex::block:5", PID: pid, Dead: true},
		{Location: origin, ID: "rex::block:6", PID: pid, SessionID: "peer/new", Tag: "peer/new"},
		{Location: origin, ID: "rex::block:7", PID: pid + 3, Cmd: "omp"},
	})
	info := broker.Info{ID: "new", LaunchID: "old", RunID: "run", Harness: "omp", PID: pid + 3, Clients: []int{pid, pid + 1}}
	inv.bindViewers([]broker.Info{info, {ID: "detached", RunID: "two", Harness: "claude"}})
	for _, p := range inv.Panes[:3] {
		if !p.Managed || !VerifiedOMP(p, "new") || p.PID == info.PID || p.Locator == "" {
			t.Fatalf("not a managed viewer: %+v", p)
		}
		win := inv.Windows[p.Location.Key()]
		if !slices.Contains(win.Agents, "new") || slices.Contains(win.Agents, "old") {
			t.Fatalf("incorrect /new binding: %+v", win)
		}
	}
	if len(inv.LiveSessions) != 1 || inv.LiveSessions["new"].ID != inv.OriginPane {
		t.Fatalf("lost caller or synthesized a detached Target: %+v", inv.LiveSessions)
	}
	for _, p := range inv.Panes[3:] {
		if p.Managed {
			t.Fatalf("unverified viewer: %+v", p)
		}
	}
	if _, ok := SessionPane(inv.Panes, "old"); ok || inv.Panes[5].SessionID != "peer/new" {
		t.Fatal("accepted a stale launch or replaced a remote binding")
	}
}

func TestPreferredViewerSurvivesCompositeRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := broker.Info{ID: "chat", Harness: "custom", RunID: "generation", Clients: []int{81, 82}}
	runs := map[string]*broker.Info{run.ID: &run}
	loc := Location{Instance: "server", SessionID: "1", Session: "work", WindowID: "2", Window: "review"}
	a := Pane{ID: "a", Locator: "work:a", PID: 81, SessionID: run.ID, Agent: run.Harness, Managed: true, SessionVerified: true, Location: loc}
	b := a
	b.ID, b.Locator, b.PID = "b", "work:b", 82
	one, two := wrapCompositePane("tmux", a), wrapCompositePane("rex", b)
	inv := Inventory{Scope: "composite:rex+tmux", memberScopes: map[string]string{"tmux": "tmux:sock", "rex": "rex:app"},
		Panes: []Pane{two, one}, OriginPane: two.ID, Origin: two.Location, LiveSessions: map[string]Pane{run.ID: two}}
	if got := inv.PreferredViewers(runs)[run.ID]; got != one || inv.LiveSessions[run.ID] != two {
		t.Fatalf("caller or inventory order won: %+v", got)
	}
	// Neither an incomplete inventory nor a stale entry is evidence for a move.
	inv.Panes = []Pane{two}
	if got := inv.PreferredViewers(runs); len(got) != 0 {
		t.Fatalf("promoted a fallback: %+v", got)
	}
	run.Clients = []int{82}
	inv.Panes = []Pane{two, one}
	if got := inv.PreferredViewers(runs); len(got) != 0 {
		t.Fatalf("disconnected PID retained: %+v", got)
	}
	run.Clients = []int{82, 83}
	one.ID, one.PID, one.Location.Window = "tmux::new", 83, "renamed"
	inv.Panes = []Pane{two, one}
	if got := inv.PreferredViewers(runs)[run.ID]; got != one {
		t.Fatalf("reopening or renaming changed preference: %+v", got)
	}
	a.PID = one.PID
	single := Inventory{Scope: "tmux:sock", Panes: []Pane{a}}
	if got := single.PreferredViewers(runs)[run.ID]; got != a {
		t.Fatalf("lost native address outside composite: %+v", got)
	}
	single.Scope = "tmux:other"
	if got := single.PreferredViewers(runs); len(got) != 0 {
		t.Fatalf("same names and IDs on another server matched: %+v", got)
	}
}

func TestPartialPlacementPreservesViewerHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	a := Location{Instance: "server", SessionID: "$1", WindowID: "@1"}
	b := a
	b.WindowID = "@2"
	inv := Inventory{Scope: "tmux:test", Complete: true, Windows: map[string]LocationRecord{}}
	inv.add(a, "chat")
	inv.add(b, "chat")
	if _, err := RememberLocations(inv); err != nil {
		t.Fatal(err)
	}
	delete(inv.Windows, a.Key())
	for _, complete := range []bool{false, true} {
		inv.Complete = complete
		history, err := RememberLocations(inv)
		if err != nil || slices.Contains(history[a.Key()].Latest, "chat") == complete || !slices.Contains(history[b.Key()].Latest, "chat") {
			t.Fatalf("complete=%v: %+v, %v", complete, history, err)
		}
	}
}

func TestCrossMuxVisitRefusesUnverifiedCaller(t *testing.T) {
	clearMuxHost(t)
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("REX_SERVER", "unix://"+filepath.Join(root, "missing.sock"))
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "missing.sock"))
	t.Setenv("TERN_PANE", "1")
	for _, caller := range []string{"rex", "tern"} {
		t.Setenv("TERM_PROGRAM", caller)
		if DetectedName() != caller {
			t.Skip("native caller detection unavailable")
		}
		foreign := &stubCompositeMux{active: true}
		other := "tern"
		if caller == other {
			other = "rex"
		}
		c := newCompositeMembers([]compositeMember{{other, foreign}})
		if err := FocusSession(c, nil, other+"::pane"); err == nil || !strings.Contains(err.Error(), "save and exit") ||
			len(foreign.focused)+len(foreign.opened)+len(foreign.sent)+len(foreign.closed) != 0 {
			t.Fatalf("%s redirected to %s: %v", caller, other, err)
		}
	}
}

func TestManagedSSHPin(t *testing.T) {
	const run = "0123456789abcdef0123456789abcdef"
	for _, host := range []config.Host{{Ax: "/remote path/ax"}, {Shell: "pwsh"}, {RawArgv: true}} {
		a := sshAttach{host: host, id: "chat", fields: []string{"ssh", "-t", "box"}}
		for _, tc := range []struct {
			args []string
			want bool
		}{
			{[]string{"__ax_view", "chat", run}, false},
			{[]string{"__ax_view", "other", run}, false},
			{[]string{"__ax_view", "chat", run, "--yolo"}, false},
			{[]string{"__ax_view", "chat", ""}, false},
			{[]string{"attach", "chat"}, true},
		} {
			argv := append(slices.Clone(a.fields), host.AXWords(tc.args...)...)
			if a.matches(argv) != tc.want {
				t.Fatalf("SSH viewer mismatch: %q", argv)
			}
		}
		if !remoteAttachTailMatchesSlice(host.AXWords("__ax_view", "chat", run), host, "chat") {
			t.Fatal("explicit placement lost the pinned SSH client")
		}
		if remoteAttachTailMatchesSlice(host.AXWords("__ax_view", "chat", strings.Repeat("z", 32)), host, "chat") {
			t.Fatal("malformed generation accepted")
		}
	}
}

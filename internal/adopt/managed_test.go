package adopt

import (
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestManagedViewersRetainEveryTargetAcrossHostReconciliation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, harness := range []string{"omp", "pi", "codex", "custom"} {
		t.Run(harness, func(t *testing.T) {
			run := broker.Info{ID: "new", LaunchID: "old", Harness: harness, RunID: "run", Clients: []int{11, 12, 13}}
			s := session.Session{Details: session.Details{ID: run.ID, Harness: harness, Archived: true}, Managed: true, ManagedRun: &run}
			viewer := func(target, id string, pid int) mux.Pane {
				return mux.Pane{ID: id, Locator: id, Location: mux.Location{Instance: "mux", SessionID: "parent", WindowID: target}, PID: pid, Agent: harness, Cmd: "ax", Tag: "old", SessionID: run.ID, Managed: true, SessionVerified: true}
			}
			a, b := viewer("a", "%1", 11), viewer("b", "%2", 12)
			stale := viewer("c", "%4", 14)
			stale.SessionID = "old"
			inv := mux.Inventory{Origin: b.Location, OriginPane: b.ID, Panes: []mux.Pane{a, b, viewer("a", "%3", 13), stale, viewer("d", "%5", 15)}, Windows: map[string]mux.LocationRecord{}}
			for _, p := range inv.Panes {
				inv.Associate(p, p.SessionID)
			}
			names := map[string]bool{harness: true}
			m := &inventoryMux{inv: inv}
			rows, loc, got, err := Discover(m, []session.Session{s, {Details: session.Details{ID: "old", Harness: harness}}}, names)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				keys := LiveTargetKeys(got)
				if len(rows) != 2 || !rows[0].Archived || rows[0].LivePane != "" || len(loc) != 1 || loc[run.ID] != b.Locator || len(got.LiveSessions) != 1 || got.LiveSessions[run.ID] != b || len(keys) != 1 || !slices.Equal(keys[run.ID], []string{b.Location.Key(), a.Location.Key()}) {
					t.Fatalf("viewer duplication or wrong owner: %+v %+v %+v", rows, loc, keys)
				}
				if len(got.Windows[stale.Location.Key()].Agents) != 0 || len(DiscoverNonAgentPanes(got, rows, names)) != 0 {
					t.Fatal("stale viewer became a live Target or process row")
				}
				rows, loc, got = ReconcileHostRows(rows, names, *got)
			}
			if _, err := NativePane(got, nativeID(inv.Scope, a, harness), names); err == nil || VerifyPaneSession(m, a, run.ID, names, nil) == nil {
				t.Fatal("viewer accepted as a native action route")
			}
		})
	}
}

func TestManagedHeadlessCannotBeAdoptedByDirectory(t *testing.T) {
	now := time.Now()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	run := broker.Info{ID: "active", LaunchID: "10000000-0000-4000-8000-000000000001", Harness: "codex", RunID: "run", LaunchKey: "invocation", InitialLaunch: true}
	if _, err := TrackLaunch(run.LaunchID, config.Harness{Name: run.Harness, Format: "codex"}, run.LaunchKey); err != nil {
		t.Fatal(err)
	}
	s := session.Session{Details: session.Details{ID: run.ID, Harness: run.Harness, Dir: "/work"}, Managed: true, ManagedRun: &run, ManagedRunID: run.RunID, Created: now}
	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "claude"}
	p := mux.Pane{ID: "%1", Location: loc, Window: "@1", Cmd: s.Harness, Start: s.Harness, Cwd: s.Dir, PID: 10, Locator: "other"}
	names := map[string]bool{s.Harness: true}
	m := &inventoryMux{inv: mux.Inventory{
		Scope:   "tmux:managed-headless",
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
		Panes:   []mux.Pane{p},
	}}
	rows, locs, inv, err := Discover(m, []session.Session{s}, names)
	if err != nil {
		t.Fatal(err)
	}
	if locs[s.ID] != "" || inv.LiveSessions[s.ID].ID != "" {
		t.Fatalf("different terminal claimed a detached Session: locs=%v live=%+v", locs, inv.LiveSessions)
	}
	if len(rows) != 2 || !IsNativeID(rows[1].ID) || rows[1].LivePane != "%1" || rows[1].Harness != s.Harness {
		t.Fatalf("expected detached Session + explicit native row for %%1, got %+v", rows)
	}
	if got, ok := LaunchedSession(nil, []session.Session{s}, run.LaunchID, run.Harness); !ok || got.ID != s.ID {
		t.Fatal("synthetic launch could not resolve its headless owner")
	}
	duplicate := s
	duplicate.AmbiguousHistory = true
	if _, ok := LaunchedSession(nil, []session.Session{duplicate}, run.LaunchID, run.Harness); ok {
		t.Fatal("launch handle selected a transcript from competing stores")
	}
	run.LaunchKey = "replacement"
	if _, ok := LaunchedSession(nil, []session.Session{s}, run.LaunchID, run.Harness); ok {
		t.Fatal("other invocation inherited the handle")
	}
	s.Managed, s.ManagedRun, s.ManagedRunID = false, nil, ""
	p.Tag, p.SessionID = run.LaunchID, s.ID
	inv.LiveSessions = map[string]mux.Pane{s.ID: p}
	if _, ok := LaunchedSession(inv, []session.Session{s}, run.LaunchID, run.Harness); ok {
		t.Fatal("managed launch downgraded to a reused pane tag")
	}
}

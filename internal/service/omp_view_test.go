package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestOMPSavedViewTracksCurrentWriter(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	const id = "20000000-0000-4000-8000-000000000001"
	const other = "20000000-0000-4000-8000-000000000002"
	rows := []session.Session{
		{Details: session.Details{ID: id, Harness: "omp", Name: "Current name", Title: "Current title", Model: "actual-model", Dir: root}, Format: "omp", File: filepath.Join(root, "current.jsonl")},
		{Details: session.Details{ID: other, Harness: "omp", Title: "Another conversation", Dir: root}, Format: "omp", File: filepath.Join(root, "other.jsonl")},
	}
	if err := os.WriteFile(rows[0].File, []byte(`{"type":"session","id":"`+id+`"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tern", nil
	m := &fakeMux{active: true}
	place := func(instance, block string, pid int) mux.Location {
		loc := mux.Location{Instance: instance, SessionID: "1", Session: "work", WindowID: "2", Window: "old tab name"}
		p := mux.Pane{ID: block, Locator: block, Location: loc, PID: pid, Cmd: "omp", Agent: "omp", AgentName: "stale pane name", Cwd: root}
		m.inv = mux.Inventory{Scope: instance, Complete: true, Panes: []mux.Pane{p}, Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}
		return loc
	}
	loc := place("tern:first", "tern:first-3", 300001)
	svc := New(Options{Mux: m, LocalOnly: true, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return slices.Clone(rows) }})
	ctx := t.Context()
	proof, working, writer := false, true, 0
	svc.ompViewFn = func(_ context.Context, _ mux.Multiplexer, _ mux.Pane, indexed []session.Session) (session.Session, bool, bool) {
		return indexed[writer], working, proof
	}
	live := func() SessionView {
		t.Helper()
		snap, err := svc.Snapshot(ctx, ListOptions{State: "live"})
		if err != nil || len(snap.Sessions) != 1 {
			t.Fatalf("live rows: %+v, %v", snap.Sessions, err)
		}
		return snap.Sessions[0]
	}
	old := live().Key
	if !adopt.IsNativeID(old) {
		t.Fatalf("unverified pane promoted to %q", old)
	}
	proof = true
	check := func(loc mux.Location, native string) {
		t.Helper()
		snap, err := svc.Snapshot(ctx, ListOptions{})
		if err != nil || len(snap.Sessions) != 2 || snap.Sessions[1].Key != other || snap.Sessions[1].State == state.Live {
			t.Fatalf("duplicate or displaced Session: %+v, %v", snap.Sessions, err)
		}
		v := snap.Sessions[0]
		if v.ID != id || v.Key != id || !v.ObservedOnly || v.Name != rows[0].Name || v.Title != rows[0].Title || v.Model != rows[0].Model || v.LocationKey != loc.Key() || v.PaneID != m.inv.Panes[0].ID || v.Locator != m.inv.Panes[0].Locator || v.LivePane != "" || v.DisplayPhase != state.DisplayLiveWorking {
			t.Fatalf("incorrect projected Session: %+v", v)
		}
		result, err := svc.AXQL(ctx, AXQLRequest{Query: "SELECT observed_only, location_id, display_phase FROM sessions WHERE live"}, false)
		if err != nil || !slices.Equal(result.Keys, []string{id}) || result.Rows[0][0] != true ||
			result.Rows[0][1] != AXQLLocationKey("", v.LocationKey) || result.Rows[0][2] != v.DisplayPhase {
			t.Fatalf("query lost display-only alias: %+v %v", result, err)
		}
		rep, err := svc.BuildLocalReport(ctx)
		if err != nil || len(rep.Sessions) != 2 || rep.Sessions[0].ViewPaneID != native || !rep.Sessions[0].ObservedOnly || len(rep.Sessions[0].LocationKeys) != 0 || rep.Sessions[0].ID != id || rep.Sessions[0].Activity != state.Working || len(rep.Locations) != 1 || rep.Locations[0].Instance != loc.Instance || !slices.Equal(rep.Locations[0].Agents, []string{id}) {
			t.Fatalf("report: %+v, %v", rep, err)
		}
		got, err := svc.Inspect(ctx, id, InspectOptions{Terminal: true, Stage: true})
		if err != nil || !got.ObservedOnly || !slices.Equal(got.LocationKeys, []string{loc.Key()}) || got.Capabilities != (SessionCapabilities{Turns: true}) {
			t.Fatalf("journal-backed Location must be visible without input: %+v, %v", got, err)
		}
		for _, key := range []string{id, native} {
			layout, err := svc.SessionTargetLayout(ctx, key)
			if err != nil || !layout.Live || layout.Controllable || layout.Location.Instance != loc.Instance || len(layout.Panes) != 1 || layout.Panes[0].SessionID != id || layout.Panes[0].Title != rows[0].Name {
				t.Fatalf("Location for %s: %+v, %v", key, layout, err)
			}
		}
		if svc.CanonicalSessionKey(native) != native {
			t.Fatal("read-only pane projection became an action alias")
		}
	}
	rows[0].Managed = true
	if views := ompViews(ctx, m, &mux.Inventory{Windows: m.inv.Windows, LiveSessions: map[string]mux.Pane{old: m.inv.Panes[0]}}, rows, "", svc.ompViewFn); len(views) != 0 {
		t.Fatal("journal displaced a managed owner")
	}
	rows[0].Managed = false
	check(loc, old)
	for _, yolo := range []bool{false, true} {
		if err := svc.Resume(ctx, ResumeOptions{ID: id, Yolo: yolo}); !errors.Is(err, ErrObservedOnly) || len(m.opened)+len(m.sent) != 0 {
			t.Fatalf("Tern journal allowed a resume or input: %v", err)
		}
	}
	if _, status, err := svc.TurnsWithStatus(ctx, id, 5, false); err != nil || status.Phase != state.Working {
		t.Fatalf("missing canonical working status: %+v, %v", status, err)
	}
	if _, status, err := svc.TurnsWithStatus(ctx, other, 5, false); err != nil || !status.Empty() {
		t.Fatalf("status leaked to sibling: %+v, %v", status, err)
	}
	if err := svc.Send(ctx, SendOptions{ID: id, Text: "not delivered", Enter: true, ResumeIfStopped: true}); err == nil || len(m.opened)+len(m.sent) != 0 {
		t.Fatalf("view allowed input or relaunch: %v", err)
	}
	if err := svc.Kill(ctx, id); err == nil || len(m.closed) != 0 {
		t.Fatalf("view allowed close: %v", err)
	}
	if _, err := svc.PlanSessionTerminal(ctx, id, TerminalOptions{AttachOnly: true}); err == nil {
		t.Fatal("view allowed PTY attachment")
	}
	working = false
	if v := live(); v.Activity != state.Idle || v.Key != id {
		t.Fatalf("stale activity: %+v", v)
	}
	if _, status, err := svc.TurnsWithStatus(ctx, id, 5, false); err != nil || !status.Empty() {
		t.Fatalf("stale working status: %+v, %v", status, err)
	}
	writer = 1
	if v := live(); v.Key != other || v.Name != "" || v.Title != rows[1].Title {
		t.Fatalf("old identity survived switch: %+v", v)
	}
	if layout, err := svc.SessionTargetLayout(ctx, id); err != nil || layout.Live || layout.Panes[0].SessionID != id {
		t.Fatalf("UUID redirected after switch: %+v, %v", layout, err)
	}
	proof, writer, working = false, 0, true
	if v := live(); v.Key != old || v.ObservedOnly {
		t.Fatalf("binding survived loss of evidence: %+v", v)
	}
	loc = place("tern:restored", "tern:restored-9", 300002)
	next := live().Key
	proof = true
	check(loc, next)
	if _, err := svc.SessionTargetLayout(ctx, old); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old daemon handle survived restore: %v", err)
	}
	m.inv.Panes[0].Cwd = t.TempDir()
	if v := live(); v.Key != next {
		t.Fatalf("wrong-directory promotion: %+v", v)
	}
	m.inv.Panes[0].Cwd = root
	p := m.inv.Panes[0]
	p.ID, p.Locator, p.PID = "tern:restored-10", "tern:restored-10", 300003
	m.inv.Panes = append(m.inv.Panes, p)
	snap, err := svc.Snapshot(ctx, ListOptions{State: "live"})
	if err != nil || len(snap.Sessions) != 2 || !adopt.IsNativeID(snap.Sessions[0].Key) || !adopt.IsNativeID(snap.Sessions[1].Key) {
		t.Fatalf("ambiguous writers chose a Location: %+v, %v", snap.Sessions, err)
	}
}

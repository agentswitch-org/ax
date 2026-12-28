package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestInspectExactSessionCachedInventory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var scans int
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session {
		scans++
		return []session.Session{{Details: session.Details{ID: "s-local", Harness: "pi"}}}
	}})
	for range 3 {
		out, err := svc.Inspect(t.Context(), "s-local", InspectOptions{Stage: true, Draft: true, Events: true, Terminal: true})
		if err != nil || out.Key != "s-local" || out.LocationKeys == nil || out.Capabilities != (SessionCapabilities{Turns: true, Events: true, Draft: true}) {
			t.Fatalf("dormant Session: %+v, %v", out, err)
		}
	}
	svc.recordLocalLaunchAlias("s-local", "replacement")
	if _, err := svc.Inspect(t.Context(), "s-local", InspectOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cached alias advertised actions for a different Session: %v", err)
	}
	if scans != 1 {
		t.Fatalf("hot inspection rescanned inventory %d times", scans)
	}
	for _, id := range []string{"s-l", "s-local ", "missing/s-local", "a/b/c", "%2", "block:id", "../s-local", ""} {
		if _, err := svc.Inspect(t.Context(), id, InspectOptions{}); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
}

func TestInspectAmbiguousLocalAndLifecycle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{Mux: mux.New("none")})
	row := SessionView{Details: session.Details{ID: "same", Harness: "pi"}, Key: "same", State: state.Live, Done: true}
	other := row
	other.Harness = "omp"
	svc.last = &Snapshot{Sessions: []SessionView{row, other}}
	if got, err := svc.Inspect(t.Context(), "same", InspectOptions{Events: true, RunInput: true}); !errors.Is(err, ErrAmbiguousID) || got.Key != "" || got.Capabilities.Send {
		t.Fatalf("spliced ambiguous identity: %+v %v", got, err)
	}
	for _, tc := range []struct {
		process, lifecycle string
		done, failed       bool
	}{
		{state.Live, state.LifecycleConcluded, true, false},
		{state.Live, state.LifecycleConcluded, false, true},
		{state.Live, state.LifecycleLive, false, false},
		{state.Crash, state.LifecycleCrashed, false, false},
		{"", state.LifecycleDormant, false, false},
	} {
		row.State, row.Done, row.Failed = tc.process, tc.done, tc.failed
		svc.last = &Snapshot{Sessions: []SessionView{row}}
		got, err := svc.Inspect(t.Context(), "same", InspectOptions{RunInput: true})
		if err != nil || got.State != tc.process || got.Lifecycle != tc.lifecycle || got.Capabilities.RunInput || got.Capabilities.Send {
			t.Fatalf("activity inferred from lifecycle: %+v %v", got, err)
		}
	}
}

func TestInspectPeerViewDoesNotGrantInput(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "20000000-0000-4000-8000-000000000001"
	const pane = "pane-123456789012345678901234"
	loc := mux.Location{Instance: "tmux:one", SessionID: "$1", WindowID: "@2"}
	for _, tc := range []struct {
		name, view, route string
		input             bool
	}{
		{"journal", pane, "", false},
		{"journal-veto", pane, loc.Key(), false},
		{"invalid-handle", "%1", loc.Key(), false},
		{"legacy-no-proof", "", "", false},
		{"stale-route", "", "another-target", false},
		{"routed", "", loc.Key(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
				return config.Config{Mux: "none", Hosts: []config.Host{{Name: "peer", Transport: "ssh peer"}}}, nil
			}, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				ws := wire.Session{Details: session.Details{ID: id, Harness: "omp"}, Runtime: state.Runtime{State: state.Live}, ViewPaneID: tc.view}
				if tc.route != "" {
					ws.LocationKeys = []string{tc.route}
				}
				return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{ws},
					Locations: []wire.Location{{Instance: loc.Instance, SessionID: loc.SessionID, WindowID: loc.WindowID, Agents: []string{id}}}}, nil
			}})
			got, err := svc.Inspect(t.Context(), "peer/"+id, InspectOptions{Terminal: true, RelayTerminal: true, Stage: true})
			caps := got.Capabilities
			if err != nil || got.ObservedOnly != (tc.view == pane) || !slices.Equal(got.LocationKeys, []string{"peer::" + loc.Key()}) || caps.Send != tc.input || caps.Interrupt != tc.input || !tc.input && caps.Terminal || caps.Stage || caps.Respond {
				t.Fatalf("peer Location or permissions: %+v %v", got, err)
			}
		})
	}
}

func TestInspectObservationFollowsPeerRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "20000000-0000-4000-8000-000000000001"
	const pane = "pane-123456789012345678901234"
	host := config.Host{Name: "peer", Transport: "ssh peer"}
	loc := mux.Location{Instance: "tern:one", SessionID: "1", WindowID: "2"}
	row := wire.Session{Details: session.Details{ID: id, Harness: "omp"}, Runtime: state.Runtime{State: state.Live}}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", Hosts: []config.Host{host}}, nil
	}, IndexSessions: func(config.Config) []session.Session { return nil }, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
		return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{row},
			Locations: []wire.Location{{Instance: loc.Instance, SessionID: loc.SessionID, WindowID: loc.WindowID, Agents: []string{id}}}}, nil
	}})
	var prev *Snapshot
	for i, observed := range []bool{false, true, false, true, false} {
		row.ObservedOnly = i == 3 // explicit veto, even alongside a reported Target
		row.ViewPaneID, row.LocationKeys = "", []string{loc.Key()}
		if observed && !row.ObservedOnly {
			row.ViewPaneID, row.LocationKeys = pane, nil
		}
		svc.refreshPeerAsync(host)
		snap, err := svc.Snapshot(t.Context(), ListOptions{})
		if err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].ObservedOnly != observed {
			t.Fatalf("peer inventory: %+v %v", snap.Sessions, err)
		}
		got, err := svc.Inspect(t.Context(), "peer/"+id, InspectOptions{Terminal: true, Stage: true, Draft: true})
		if err != nil || got.ObservedOnly != observed || got.Capabilities.Send == observed || got.Capabilities.Interrupt == observed ||
			got.Capabilities.Terminal || got.Capabilities.Stage || !got.Capabilities.Draft || !got.Capabilities.Turns {
			t.Fatalf("peer inspection: %+v %v", got, err)
		}
		for _, public := range []any{snap.Sessions[0], got} {
			data, err := json.Marshal(public)
			if err != nil || strings.Contains(string(data), pane) || strings.Contains(string(data), `"observed_only"`) != observed {
				t.Fatalf("public observation: %s %v", data, err)
			}
		}
		if prev != nil {
			events := diffSnapshots(prev, &snap)
			if len(events) != 1 || events[0].Type != EventSessionUpdated || events[0].Session == nil || events[0].Session.ObservedOnly != observed {
				t.Fatalf("missing observation change: %+v", events)
			}
		}
		prev = &snap
	}
}

func TestInspectRejectsRememberedViewTarget(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "20000000-0000-4000-8000-000000000001"
	loc := mux.Location{Instance: "tern:old", SessionID: "1", WindowID: "2"}
	svc := New(Options{Mux: mux.New("none")})
	svc.last = &Snapshot{
		Sessions: []SessionView{{Details: session.Details{ID: id, Harness: "omp"}, Key: id, State: state.Live,
			LocationKey: loc.Key(), PaneID: "tern:old-1", ObservedOnly: true, viewPaneID: "pane-123456789012345678901234"}},
		Locations: []LocationView{{Key: loc.Key(), Instance: loc.Instance, SessionID: loc.SessionID, WindowID: loc.WindowID, Agents: []string{id}}},
	}
	got, err := svc.Inspect(t.Context(), id, InspectOptions{Terminal: true})
	if err != nil || len(got.LocationKeys) != 0 || got.Capabilities != (SessionCapabilities{Turns: true}) {
		t.Fatalf("remembered placement treated as live: %+v %v", got, err)
	}
}

func TestInspectPeerRejectsConflictingRunEvidence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	row := wire.Session{Details: session.Details{ID: "same", Harness: "pi"}, Managed: true, Runtime: state.Runtime{State: state.Live, ManagedRunID: "old"}}
	replacement := row
	replacement.ManagedRunID = "new"
	for _, tc := range []struct {
		rows []wire.Session
		want error
	}{
		{[]wire.Session{row, replacement}, ErrAmbiguousID},
		{[]wire.Session{{Details: row.Details, Runtime: row.Runtime}}, ErrNotFound},
	} {
		svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", Hosts: []config.Host{{Name: "other", Transport: "ssh other"}}}, nil
		}, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion, Capability: &wire.Capability{StageDraft: true}, Sessions: tc.rows}, nil
		}})
		got, err := svc.Inspect(t.Context(), "other/same", InspectOptions{Stage: true, Terminal: true})
		if !errors.Is(err, tc.want) || got.RunID != "" || got.Capabilities != (SessionCapabilities{}) {
			t.Fatalf("conflicting peer report: %+v %v, want %v", got, err, tc.want)
		}
	}
}

func TestInspectPeerStageRequiresManagedCapability(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		name           string
		managed, stage bool
		run            string
	}{
		{"legacy", false, false, ""}, {"unverified", true, true, ""}, {"old", true, false, "run"}, {"current", true, true, "run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
				return config.Config{Mux: "none", Hosts: []config.Host{{Name: "other", Transport: "ssh other"}}}, nil
			}, IndexSessions: func(config.Config) []session.Session { t.Fatal("peer fell back to local index"); return nil }, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				return wire.Report{SchemaVersion: wire.SchemaVersion, Capability: &wire.Capability{StageDraft: tc.stage}, Sessions: []wire.Session{{Details: session.Details{ID: "selected", Harness: "pi"}, Managed: tc.managed, Runtime: state.Runtime{State: state.Live, ManagedRunID: tc.run}}}, Locations: []wire.Location{{SessionID: "parent", Agents: []string{"selected"}}, {Instance: "tmux", SessionID: "parent", WindowID: "target", Agents: []string{"selected"}}}}, nil
			}})
			got, err := svc.Inspect(t.Context(), "other/selected", InspectOptions{Stage: true})
			if err != nil || got.Host != "other" || got.ID != "selected" || got.RunID != tc.run || got.Capabilities.Stage != (tc.name == "current") || got.Capabilities.Respond || len(got.LocationKeys) != 1 || !strings.Contains(got.LocationKeys[0], "other") {
				t.Fatalf("wrong owner: %+v %v", got, err)
			}
			ro, err := svc.Inspect(t.Context(), "other/selected", InspectOptions{ReadOnly: true, Stage: true, Terminal: true})
			if err != nil || ro.Capabilities != (SessionCapabilities{Turns: true}) {
				t.Fatalf("read only: %+v %v", ro, err)
			}
			if _, err := svc.Inspect(t.Context(), "other/sel", InspectOptions{}); !errors.Is(err, ErrNotFound) {
				t.Fatalf("prefix: %v", err)
			}
		})
	}
}

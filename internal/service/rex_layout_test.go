package service

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestRexLayoutNestedLayersAndOwners(t *testing.T) {
	var v mux.RexLayout
	if err := json.Unmarshal([]byte(`{"session_id":"session:s","label":"dev","windows":[
		{"window_id":"window:a","label":"one","focused_block_id":"block:b","layers":[
			{"kind":"tiled","layout":{"rect":[0,0,1,1],"split":{"direction":"horizontal","ratio":0.6,
				"before":{"rect":[0,0,0.6,1],"split":{"direction":"vertical","ratio":0.3,
					"before":{"block_id":"block:a","rect":[0,0,0.6,0.3]},
					"after":{"block_id":"block:b","rect":[0,0.3,0.6,0.7]}}},
				"after":{"block_id":"block:c","rect":[0.6,0,0.4,1]}}}},
			{"kind":"floating","layout":{"block_id":"block:f","rect":[0.15,0.1,0.4,0.5]}},
			{"kind":"floating","state":"minimized","layout":{"block_id":"block:m","rect":[0,0,0.8,0.8]}},
			{"kind":"floating","layout":{"block_id":"block:picker","rect":[0,0,1,1]}}]},
		{"window_id":"window:b","label":"two","layers":[{"layout":{"block_id":"block:d","rect":[0,0,1,1]}}]}]}`), &v); err != nil {
		t.Fatal(err)
	}
	loc := mux.Location{Instance: "rex::rex:run", SessionID: "session:s", WindowID: "window:a"}
	other := loc
	other.WindowID = "window:b"
	snap := Snapshot{}
	for _, id := range []string{"a", "b", "c", "d", "f", "m", "picker"} {
		sv := SessionView{Key: "key-" + id, PaneID: "rex::block:" + id, LocationKey: loc.Key(), State: state.Live, NonAgent: true, Cmd: "sh"}
		switch id {
		case "a":
			sv.Harness, sv.NonAgent = "pi", false
		case "d":
			sv.LocationKey = other.Key()
		case "picker":
			sv.State = "dormant"
		}
		snap.Sessions = append(snap.Sessions, sv)
	}
	peer := snap.Sessions[0]
	peer.Host, peer.Key = "peer", "peer/key-a"
	snap.Sessions = append(snap.Sessions, peer)
	got, err := assembleRexLayout(snap, loc, &v, "")
	if err != nil || len(got.Panes) != 4 || got.ActivePaneID != "block:b" || got.Label != "dev / one" || !got.Controllable {
		t.Fatalf("nested view: %+v, %v", got, err)
	}
	a, b, c, f := got.Panes[0], got.Panes[1], got.Panes[2], got.Panes[3]
	if a.SessionID != "key-a" || a.Kind != "agent" || b.Kind != "shell" || !b.Active || b.Top != 300 || b.Height != 699 || b.Width+1 != c.Left || c.Left != 600 || f.Left != 150 || f.Width != 399 {
		t.Fatalf("wrong geometry or owner: %+v", got.Panes)
	}
	if len(got.Siblings) != 2 || got.Siblings[0].Agents != 1 || got.Siblings[1].Agents != 0 || got.Siblings[1].Location.ToMux().Key() != other.Key() {
		t.Fatalf("sibling ownership: %+v", got.Siblings)
	}
	if _, err := assembleRexLayout(snap, loc, &v, "block:d"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("followed pane into another window: %v", err)
	}
	for _, opts := range []TargetActionOptions{
		{Action: "close_pane", PaneID: "block:b", SessionID: "key-a"},
		{Action: "focus_pane", PaneID: "block:m"},
		{Action: "new_target", PaneID: "block:d"},
		{Action: "split_h", PaneID: "block:picker"},
		{Action: "next_layout", PaneID: "block:a"},
		{Action: "resize_pane", PaneID: "block:f", Direction: "right"},
	} {
		if _, err := rexLayoutAction(got, &v, opts); err == nil {
			t.Errorf("unsafe gesture accepted: %+v", opts)
		}
	}
	for _, tc := range []struct {
		dir, before, after string
		ratio              float64
	}{
		{"up", "block:a", "block:b", 0.29}, {"right", "block:b", "block:c", 0.61},
	} {
		a, err := rexLayoutAction(got, &v, TargetActionOptions{Action: "resize_pane", PaneID: "block:b", Direction: tc.dir, Amount: 10})
		if err != nil || a.Block != tc.before || a.Other != tc.after || a.Ratio != tc.ratio {
			t.Errorf("resize %s: %+v %v", tc.dir, a, err)
		}
	}
}

type rexHistoryMux struct{ *fakeMux }

func (rexHistoryMux) ActiveMembers() []string { return []string{"tmux", "rex"} }

func TestRexLayoutDormantCompositeOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "rex::rex:old", SessionID: "session:s", WindowID: "window:w"}
	inv := mux.Inventory{Scope: "test-rex-history", Windows: map[string]mux.LocationRecord{}}
	if _, err := mux.EditLocationHistory(inv.Scope, func(records map[string]mux.LocationRecord) bool {
		records[loc.Key()] = mux.LocationRecord{Location: loc, Latest: []string{"saved"}}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Mux:        rexHistoryMux{&fakeMux{active: true, inv: inv}},
		LoadConfig: func() (config.Config, error) { return config.Config{Muxes: []string{"rex", "tmux"}}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "saved", Harness: "claude"}}}
		},
	})
	layout, err := svc.SessionTargetLayout(t.Context(), "saved")
	if err != nil || layout.Mux != "rex" || layout.Live || layout.Controllable || layout.Location.ToMux().IsTarget() {
		t.Fatalf("historical Rex owner: %+v %v", layout, err)
	}
	if _, err := svc.TargetAction(t.Context(), TargetActionOptions{Action: "split_h", SessionID: "saved"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("dormant Rex split fell through to resume: %v", err)
	}
}

func TestRexLayoutRelayNeverUsesLocalMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	conn := &peerlink.Conn{}
	capability := wire.Capability{OS: "darwin", Mux: "composite"}
	unregister, err := svc.ActivateRelayPeer("other", "node-rex", true, conn, capability)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	svc.ApplyRelayReport("other", conn, wire.Report{SchemaVersion: wire.SchemaVersion, Capability: &capability,
		Sessions:  []wire.Session{{Details: session.Details{ID: "agent", Harness: "pi"}, Runtime: state.Runtime{State: state.Live}}},
		Locations: []wire.Location{{Instance: "rex::rex:run", Mux: "rex", SessionID: "session:s", WindowID: "window:w", Agents: []string{"agent"}}},
	})
	ctx := t.Context()
	layout, err := svc.SessionTargetLayout(ctx, "other/agent")
	if err != nil || !layout.Relay || layout.Controllable || !layout.Live || layout.Mux != "rex" || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "other/agent" {
		t.Fatalf("relay layout: %+v %v", layout, err)
	}
	if _, err := svc.ResolvePaneStream(ctx, layout.Location.ToMux(), "%0"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("offered tmux stream: %v", err)
	}
	for _, action := range []string{"new_target", "close_pane", "split_v"} {
		if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: layout.Location, Action: action, PaneID: "block:b"}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("local %s on relay: %v", action, err)
		}
	}
	plan, err := svc.PlanSessionTerminal(ctx, "other/agent", TerminalOptions{AttachOnly: true})
	if err != nil || plan.Mode != "relay-pty" || plan.NeedsTmuxResume || plan.SessionID != "other/agent" {
		t.Fatalf("wrong relay endpoint: %+v, %v", plan, err)
	}
}

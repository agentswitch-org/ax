package service

import (
	"errors"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestManagedTerminalPeerGenerationAndTargetPins(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil }})
	conn := &peerlink.Conn{}
	unregister, err := svc.ActivateRelayPeer("peer", "node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	publish := func(run string) {
		svc.ApplyRelayReport("peer", conn, wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{
			Details: session.Details{ID: "shared", Harness: "fixture"}, Managed: true,
			Runtime: state.Runtime{State: state.Live, ManagedRunID: run},
		}}, Locations: []wire.Location{
			{Mux: "tern", Instance: "tern:one", SessionID: "1", WindowID: "2", Agents: []string{"shared"}},
			{Mux: "rex", Instance: "rex:two", SessionID: "session:x", WindowID: "window:y", Agents: []string{"shared"}},
		}})
	}
	publish("run-a")
	ctx := t.Context()
	plan, err := svc.PlanSessionTerminal(ctx, "peer/shared", TerminalOptions{})
	if err != nil || plan.Mode != "relay-pty" || plan.RunID != "run-a" || !plan.Options.AttachOnly {
		t.Fatal(plan, err)
	}
	for _, opts := range []TerminalOptions{{Location: mux.Location{SessionID: "1", WindowID: "2"}}, {PaneID: "block:gone"}, {RunID: "old"}, {Yolo: true}} {
		if _, err := svc.PlanSessionTerminal(ctx, "peer/shared", opts); err == nil {
			t.Fatalf("accepted stale pins: %+v", opts)
		}
	}
	publish("run-b")
	if _, err := svc.FinalizeSessionTerminal(ctx, plan); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attached replacement process: %v", err)
	}
	layout, err := svc.SessionTargetLayout(ctx, "peer/shared")
	if err != nil || !layout.Managed || !layout.Relay || layout.Controllable || layout.Location.ToMux().IsTarget() || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "peer/shared" {
		t.Fatal(layout, err)
	}
	publish("")
	if _, err := svc.PlanSessionTerminal(ctx, "peer/shared", TerminalOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing managed generation allowed a native fallback: %v", err)
	}
}

func TestManagedTargetUsesVerifiedViewerInsteadOfTags(t *testing.T) {
	first := mux.Location{Instance: "one", SessionID: "$1", WindowID: "@1"}
	second := mux.Location{Instance: "two", SessionID: "$2", WindowID: "@2"}
	snap := Snapshot{Sessions: []SessionView{{Details: session.Details{ID: "current", Harness: "fixture"}, Key: "current", Managed: true, State: state.Live, LocationKey: first.Key(), PaneID: "%1"}}, managedPanes: []mux.Pane{
		{ID: "%1", SessionID: "current", Location: first, Managed: true, SessionVerified: true},
		{ID: "%2", SessionID: "current", Location: second, Managed: true, SessionVerified: true},
	}}
	layout := assembleTmuxTargetLayout(config.Default(), snap.withTargetViewers(second), second, "second", nil, []rawTmuxPane{
		{PaneID: "%2", Cmd: "ax", Active: true},
		{PaneID: "%3", Cmd: "ax", Tag: "current"},
	}, "")
	if len(layout.Panes) != 2 || layout.Panes[0].SessionID != "current" || !layout.Panes[0].Session.Managed || layout.Panes[1].SessionID != "" {
		t.Fatal(layout.Panes)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].PaneID != "%1" {
		t.Fatal("layout mutated Session index", snap.Sessions)
	}
	if err := (TerminalOptions{}).checkTarget(snap.managedPanes[0]); err == nil {
		t.Fatal("native fallback accepted a managed viewer")
	}
}

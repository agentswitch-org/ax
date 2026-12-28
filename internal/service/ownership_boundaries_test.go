package service

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

type compositeTernTmuxMux struct{ *fakeMux }

func (compositeTernTmuxMux) ActiveMembers() []string { return []string{"tern", "tmux"} }

func TestPlanSessionTerminalReplacementOwnerAndPermissionBoundaries(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()

	t.Run("relay replacement connection rejected on finalize", func(t *testing.T) {
		svc := New(Options{
			Mux:           mux.New("none"),
			LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		connA := &peerlink.Conn{}
		unregA, err := svc.ActivateRelayPeer("peer", "node-a", true, connA, wire.Capability{})
		if err != nil {
			t.Fatal(err)
		}
		defer unregA()
		svc.ApplyRelayReport("peer", connA, wire.Report{
			SchemaVersion: wire.SchemaVersion,
			Sessions: []wire.Session{{
				Details: session.Details{ID: "s1", Harness: "claude"},
				Runtime: state.Runtime{State: state.Live},
			}},
		})
		plan, err := svc.PlanSessionTerminal(ctx, "peer/s1", TerminalOptions{AttachOnly: true})
		if err != nil || plan.Mode != "relay-pty" || plan.peerRelayConn != connA {
			t.Fatalf("PlanSessionTerminal(connA) = %+v, %v", plan, err)
		}

		// First relay peer disconnects and a replacement relay peer takes over the same host alias.
		unregA()
		connB := &peerlink.Conn{}
		unregB, err := svc.ActivateRelayPeer("peer", "node-b", true, connB, wire.Capability{})
		if err != nil {
			t.Fatal(err)
		}
		defer unregB()
		svc.ApplyRelayReport("peer", connB, wire.Report{
			SchemaVersion: wire.SchemaVersion,
			Sessions: []wire.Session{{
				Details: session.Details{ID: "s1", Harness: "claude"},
				Runtime: state.Runtime{State: state.Live},
			}},
		})
		if _, err := svc.FinalizeSessionTerminal(ctx, plan); !errors.Is(err, ErrNotFound) {
			t.Fatalf("FinalizeSessionTerminal accepted replacement relay conn: %v", err)
		}
	})

	t.Run("ssh endpoint change rejected on deferred resume finalize", func(t *testing.T) {
		transport := "ssh alice@host-a"
		svc := New(Options{
			Mux: mux.New("none"),
			LoadConfig: func() (config.Config, error) {
				return config.Config{
					Mux:   "none",
					Hosts: []config.Host{{Name: "box", Transport: transport}},
				}, nil
			},
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		svc.peers.mu.Lock()
		svc.peers.entries["box"] = &peerSnapshot{
			ownerKind:   "ssh",
			ownerTarget: sshTargetKey(config.Host{Name: "box", Transport: transport}),
			sessions:    []session.Session{{Host: "box", Details: session.Details{ID: "s1", Harness: "claude"}}},
			runtimes:    map[string]state.Runtime{"box/s1": {State: ""}},
			nextRefresh: time.Now().Add(time.Hour),
		}
		svc.peers.mu.Unlock()

		plan, err := svc.PlanSessionTerminal(ctx, "box/s1", TerminalOptions{Resume: true})
		if err != nil || plan.Mode != "remote-ssh" || !plan.NeedsTmuxResume {
			t.Fatalf("PlanSessionTerminal(ssh resume) = %+v, %v", plan, err)
		}
		transport = "ssh mallory@host-b"
		if _, err := svc.FinalizeSessionTerminal(ctx, plan); !errors.Is(err, ErrNotFound) {
			t.Fatalf("FinalizeSessionTerminal accepted replacement SSH target: %v", err)
		}
	})

	t.Run("observed-only peer and managed-changed local refuse fallback", func(t *testing.T) {
		svc := New(Options{
			Mux:           mux.New("none"),
			LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		conn := &peerlink.Conn{}
		unreg, err := svc.ActivateRelayPeer("peer", "node-obs", true, conn, wire.Capability{})
		if err != nil {
			t.Fatal(err)
		}
		defer unreg()
		const obsID = "01000000-0000-4000-8000-000000000099"
		svc.ApplyRelayReport("peer", conn, wire.Report{
			SchemaVersion: wire.SchemaVersion,
			Sessions: []wire.Session{{
				Details:    session.Details{ID: obsID, Harness: "omp"},
				Runtime:    state.Runtime{State: state.Live},
				ViewPaneID: "pane-0123456789abcdef01234567",
			}},
		})
		if _, err := svc.PlanSessionTerminal(ctx, "peer/"+obsID, TerminalOptions{}); !errors.Is(err, ErrObservedOnly) {
			t.Fatalf("observed-only peer terminal = %v, want ErrObservedOnly", err)
		}

		// Local managed row without a live broker run must never fall back to tmux resume.
		localMux := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:/sock"}}
		localSvc := New(Options{
			Mux:        localMux,
			LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "mgr-1", Harness: "claude"}, Managed: true}}
			},
		})
		if _, err := localSvc.PlanSessionTerminal(ctx, "mgr-1", TerminalOptions{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("managed local row without broker fell back: %v", err)
		}
		if _, err := localSvc.PlanSessionTerminal(ctx, "mgr-1", TerminalOptions{Managed: true}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("explicit managed request succeeded without broker: %v", err)
		}
	})

	t.Run("composite tern live session never falls through to tmux resume", func(t *testing.T) {
		ternLoc := mux.Location{Instance: "tern::tern:win-1", SessionID: "tern::s1", WindowID: "tern::t1"}
		fm := compositeTernTmuxMux{&fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "composite",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{ternLoc.Key(): {Location: ternLoc}},
				Panes:    []mux.Pane{{ID: "tern::p1", SessionID: "tern-sess", Tag: "tern-sess", Cmd: "claude", Location: ternLoc}},
				LiveSessions: map[string]mux.Pane{
					"tern-sess": {ID: "tern::p1", SessionID: "tern-sess", Tag: "tern-sess", Cmd: "claude", Location: ternLoc},
				},
			},
		}}
		svc := New(Options{
			Mux:        fm,
			LoadConfig: func() (config.Config, error) { return config.Default(), nil },
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "tern-sess", Harness: "claude"}}}
			},
		})
		if _, err := svc.PlanSessionTerminal(ctx, "tern-sess", TerminalOptions{}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("composite Tern session should fail with errTernTerminal, got %v", err)
		}
	})

	t.Run("option validation and tmux pane replacement on finalize", func(t *testing.T) {
		origRun, origLook := tmuxQueryRunner, tmuxLookPath
		t.Cleanup(func() { tmuxQueryRunner, tmuxLookPath = origRun, origLook })
		tmuxLookPath = func(string) (string, error) { return "/usr/bin/tmux", nil }
		livePaneID := "%10"
		tmuxQueryRunner = func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
			if slices.Contains(args, "#{session_id}\t#{window_id}\t#{pane_id}") {
				return []byte("$1\t@5\t" + livePaneID + "\n"), nil
			}
			return nil, nil
		}

		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@5", Window: "dev"}
		fm := &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:" + filepath.Join(t.TempDir(), "sock"),
				Complete: true,
				Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:    []mux.Pane{{ID: "%10", SessionID: "sess-live", Tag: "sess-live", Cmd: "claude", Location: loc}},
				LiveSessions: map[string]mux.Pane{
					"sess-live": {ID: "%10", SessionID: "sess-live", Tag: "sess-live", Cmd: "claude", Location: loc},
				},
			},
		}
		svc := New(Options{
			Mux:        fm,
			LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "sess-live", Harness: "claude"}}}
			},
		})

		// Invalid option combinations.
		if _, err := svc.PlanSessionTerminal(ctx, "sess-live", TerminalOptions{Resume: true, AttachOnly: true}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Resume+AttachOnly = %v, want ErrInvalidInput", err)
		}
		if _, err := svc.PlanSessionTerminal(ctx, "sess-live", TerminalOptions{Resume: true, RunID: "r1"}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Resume+RunID = %v, want ErrInvalidInput", err)
		}
		if _, err := svc.PlanSessionTerminal(ctx, "%10", TerminalOptions{}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("raw pane target = %v, want ErrNotFound", err)
		}

		plan, err := svc.PlanSessionTerminal(ctx, "sess-live", TerminalOptions{})
		if err != nil || plan.paneID != "%10" {
			t.Fatalf("PlanSessionTerminal(sess-live) = %+v, %v", plan, err)
		}

		// Pane replaced before finalize must be rejected.
		livePaneID = "%11"
		fm.inv.Panes[0].ID = "%11"
		fm.inv.LiveSessions["sess-live"] = fm.inv.Panes[0]
		if _, err := svc.FinalizeSessionTerminal(ctx, plan); !errors.Is(err, ErrNotFound) {
			t.Fatalf("FinalizeSessionTerminal accepted replacement pane %%11: %v", err)
		}
	})
}

func TestTargetActionPermissionAndOwnershipBoundaries(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origRun, origLook := tmuxQueryRunner, tmuxLookPath
	t.Cleanup(func() { tmuxQueryRunner, tmuxLookPath = origRun, origLook })
	tmuxLookPath = func(string) (string, error) { return "/usr/bin/tmux", nil }

	var cmds [][]string
	tmuxQueryRunner = func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
		cmds = append(cmds, slices.Clone(args))
		if slices.Contains(args, "#{session_id}\t#{window_id}\t#{pane_id}") {
			return []byte("$1\t@5\t%10\n"), nil
		}
		return []byte("%10\t0\t0\t120\t40\t120\t40\t0\t1\tclaude\t/tmp\tClaude\tsess-1\t0\n"), nil
	}

	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@5", Window: "dev"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:" + filepath.Join(t.TempDir(), "sock"),
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:    []mux.Pane{{ID: "%10", SessionID: "sess-1", Cmd: "claude", Location: loc}},
		},
	}
	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-1", Harness: "claude"}}}
		},
	})
	ctx := t.Context()

	// Remote peer key and raw pane target in SessionID must fail before any tmux query.
	if _, err := svc.TargetAction(ctx, TargetActionOptions{SessionID: "peer/sess-1", Action: "split_h"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("remote SessionID = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{SessionID: "%10", Action: "split_h"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("raw pane SessionID = %v, want ErrNotFound", err)
	}
	if len(cmds) != 0 {
		t.Fatalf("rejected inputs should not invoke tmux, got %v", cmds)
	}

	// Unknown harness on split_h must fail before running split-window.
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "split_h", Harness: "nonexistent-harness"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown harness = %v, want ErrInvalidInput", err)
	}
	for _, c := range cmds {
		if slices.Contains(c, "split-window") {
			t.Fatalf("unknown harness invoked split-window: %v", c)
		}
	}

	// Missing pane_id on close_pane and non-directional focus_pane rejected cleanly.
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), Action: "close_pane"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("close_pane without pane_id = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), Action: "focus_pane"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("focus_pane without direction or pane_id = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "resize_pane", Direction: "diagonal"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid resize direction = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "bogus_action"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown action = %v, want ErrInvalidInput", err)
	}

	// Amount clamping: 0 defaults to 4, 99 clamps to 50.
	cmds = nil
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "resize_pane", Direction: "left", Amount: 0}); err != nil {
		t.Fatalf("resize amount 0: %v", err)
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "resize_pane", Direction: "right", Amount: 99}); err != nil {
		t.Fatalf("resize amount 99: %v", err)
	}
	saw4, saw50 := false, false
	for _, c := range cmds {
		if slices.Equal(c, []string{"resize-pane", "-t", "%10", "-L", "4"}) {
			saw4 = true
		}
		if slices.Equal(c, []string{"resize-pane", "-t", "%10", "-R", "50"}) {
			saw50 = true
		}
	}
	if !saw4 || !saw50 {
		t.Fatalf("expected clamped resize amounts 4 and 50, got %v", cmds)
	}
}

func TestSnapshotOwnershipBoundariesAndFiltering(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)

	agentLoc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "agent"}
	shellLoc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "shell"}
	secondLoc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@3", Window: "viewer2"}

	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:" + filepath.Join(t.TempDir(), "sock"),
			Complete: true,
			Origin:   agentLoc,
			Windows: map[string]mux.LocationRecord{
				agentLoc.Key():  {Location: agentLoc, Agents: []string{"shared-id"}},
				shellLoc.Key():  {Location: shellLoc},
				secondLoc.Key(): {Location: secondLoc},
			},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: "shared-id", Locator: "work:1.0", Cmd: "claude", Location: agentLoc},
				{ID: "%2", Locator: "work:2.0", Cmd: "zsh", Location: shellLoc},
				// Unverified managed pane must never appear in managedPanes or attach to a managed Session.
				{ID: "%3", SessionID: "mgr-unverified", Locator: "work:3.0", Cmd: "ax", Location: secondLoc, Managed: true, SessionVerified: false},
			},
			LiveSessions: map[string]mux.Pane{
				"shared-id": {ID: "%1", SessionID: "shared-id", Locator: "work:1.0", Cmd: "claude", Location: agentLoc},
			},
		},
	}

	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "shared-id", Harness: "claude", Title: "Local", Last: now}},
				{Details: session.Details{ID: "mgr-unverified", Harness: "claude", Title: "Managed", Last: now}, Managed: true},
				{Details: session.Details{ID: "dormant-1", Harness: "codex", Title: "Dormant", Last: now.Add(-time.Hour)}},
			}
		},
	})

	// Attach a peer Session with the exact same ID ("shared-id") as the local live pane.
	conn := &peerlink.Conn{}
	unreg, err := svc.ActivateRelayPeer("peer", "remote-node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unreg()
	svc.ApplyRelayReport("peer", conn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Sessions: []wire.Session{{
			Details: session.Details{ID: "shared-id", Harness: "claude", Title: "Remote"},
			Runtime: state.Runtime{State: state.Live},
		}},
		Locations: []wire.Location{{
			Mux: "tmux", Instance: "r:1", SessionID: "$9", Session: "remote", WindowID: "@9", Window: "dev",
			Agents: []string{"shared-id"},
		}},
	})

	snap, err := svc.Snapshot(t.Context(), ListOptions{IncludeArchived: true})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.managedPanes) != 0 {
		t.Fatalf("unverified managed pane leaked into managedPanes: %+v", snap.managedPanes)
	}

	byKey := map[string]SessionView{}
	for _, sv := range snap.Sessions {
		byKey[sv.Key] = sv
	}
	localSV := byKey["shared-id"]
	if localSV.PaneID != "%1" || localSV.LocationKey != agentLoc.Key() || localSV.Host != "" {
		t.Fatalf("local shared-id ownership wrong: %+v", localSV)
	}
	peerSV := byKey["peer/shared-id"]
	if peerSV.Host != "peer" || peerSV.PaneID != "" || peerSV.LocationKey == agentLoc.Key() || peerSV.LocationKey == "" {
		t.Fatalf("peer shared-id stole local pane ownership: %+v", peerSV)
	}
	mgrSV := byKey["mgr-unverified"]
	if mgrSV.PaneID != "" || mgrSV.LocationKey != "" {
		t.Fatalf("managed session attached unverified pane: %+v", mgrSV)
	}

	locByKey := map[string]LocationView{}
	for _, lv := range snap.Locations {
		locByKey[lv.Key] = lv
	}
	if !locByKey[shellLoc.Key()].ShellOnly {
		t.Fatalf("expected shellLoc ShellOnly=true: %+v", locByKey[shellLoc.Key()])
	}
	if locByKey[agentLoc.Key()].ShellOnly {
		t.Fatalf("expected agentLoc ShellOnly=false: %+v", locByKey[agentLoc.Key()])
	}

	// Filtered snapshot must filter accurately without overwriting full snapCache.
	dormantSnap, err := svc.Snapshot(t.Context(), ListOptions{State: "dormant"})
	if err != nil {
		t.Fatalf("Snapshot(dormant): %v", err)
	}
	for _, sv := range dormantSnap.Sessions {
		if sv.State == state.Live {
			t.Fatalf("dormant filter returned live session: %+v", sv)
		}
	}
	svc.targetCacheMu.Lock()
	cachedCount := len(svc.snapCache.Sessions)
	svc.targetCacheMu.Unlock()
	if cachedCount != len(snap.Sessions) {
		t.Fatalf("filtered snapshot overwrote full snapCache: got %d, want %d", cachedCount, len(snap.Sessions))
	}
}

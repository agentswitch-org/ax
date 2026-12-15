package service

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestPeerGraphOneHopMergesSessionsAndLocations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	done := make(chan struct{})
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux: "none",
				Hosts: []config.Host{
					{Name: "cx-001", Transport: "ssh cx-001"},
					{Name: "offline-box", Transport: "ssh offline-box"},
				},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "local-1", Harness: "claude", Name: "Local work"}},
			}
		},
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			if h.Name == "offline-box" {
				return wire.Report{}, errors.New("unreachable")
			}
			defer func() {
				select {
				case <-done:
				default:
					close(done)
				}
			}()
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Hostname:      "cx-001",
				ActiveMuxes:   []string{"tmux"},
				Sessions: []wire.Session{
					{
						Details: session.Details{ID: "rem-1", Harness: "codex", Name: "Build lab"},
						Runtime: state.Runtime{State: state.Live, Activity: state.Working},
					},
					{
						// Transitively forwarded session from a third host must be dropped!
						Details: session.Details{ID: "cx-004/forwarded-99", Harness: "claude", Name: "Should drop"},
						Runtime: state.Runtime{State: state.Live},
					},
				},
				Locations: []wire.Location{
					{
						Instance:    "tmux:default",
						SessionID:   "$1",
						Session:     "work",
						WindowID:    "@2",
						Window:      "codex",
						DisplayName: "codex",
						DisplayPath: "work / codex",
						Agents:      []string{"rem-1", "cx-004/forwarded-99"},
						Dirs:        []string{"/home/worker/proj"},
					},
				},
			}, nil
		},
	})

	// First Snapshot triggers non-blocking peer fetch immediately.
	snap1, err := svc.Snapshot(context.Background(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.Sessions) < 1 {
		t.Fatalf("expected local session immediately")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async peer fetch")
	}
	// Give refreshPeerAsync a moment to commit the peer cache entry.
	deadline := time.Now().Add(time.Second)
	var snap2 Snapshot
	for time.Now().Before(deadline) {
		snap2, err = svc.Snapshot(context.Background(), ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if snap2.PeerStatus["cx-001"] == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if snap2.PeerStatus["cx-001"] != "online" {
		t.Fatalf("cx-001 peer status = %q, want online", snap2.PeerStatus["cx-001"])
	}
	var foundRem, foundForwarded bool
	var remLocKey string
	for _, s := range snap2.Sessions {
		if s.Host == "cx-001" && s.ID == "rem-1" {
			foundRem = true
			remLocKey = s.LocationKey
		}
		if s.ID == "cx-004/forwarded-99" {
			foundForwarded = true
		}
	}
	if !foundRem {
		t.Fatalf("missing 1-hop remote session rem-1 in %+v", snap2.Sessions)
	}
	if foundForwarded {
		t.Fatalf("transitively forwarded session was not stripped")
	}
	if len(snap2.Locations) != 1 || !snap2.Locations[0].Remote || snap2.Locations[0].Host != "cx-001" {
		t.Fatalf("unexpected peer locations: %+v", snap2.Locations)
	}
	if remLocKey != snap2.Locations[0].Key {
		t.Fatalf("remote session LocationKey = %q, want %q", remLocKey, snap2.Locations[0].Key)
	}
	if len(snap2.Locations[0].Agents) != 1 || snap2.Locations[0].Agents[0] != "cx-001/rem-1" {
		t.Fatalf("remote location agents = %v, want [cx-001/rem-1]", snap2.Locations[0].Agents)
	}

	// Mutating a remote peer Location locally must be rejected cleanly.
	remMuxLoc := mux.Location{Instance: snap2.Locations[0].Instance, SessionID: "$1", WindowID: "@2"}
	if _, err := svc.CreateLocation(context.Background(), remMuxLoc, "new"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("CreateLocation on remote peer = %v, want ErrInvalidInput", err)
	}
	if err := svc.ChangeLocation(context.Background(), "", remMuxLoc, "rename", "x", mux.Location{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("ChangeLocation on remote peer = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.MoveSession(context.Background(), "local-1", remMuxLoc); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("MoveSession into remote peer = %v, want ErrInvalidInput", err)
	}
}

func TestPeerFailureExpiresInventoryAndEmitsDeltas(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := config.Host{Name: "peer"}
	var fail error
	report := wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{Details: session.Details{ID: "dup"}, Runtime: state.Runtime{State: state.Live}}}, Locations: []wire.Location{{SessionID: "$1", WindowID: "@1", Agents: []string{"dup"}}}}
	s := New(Options{FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return report, fail }})
	for _, status := range []string{"offline", "stale"} {
		fail = nil
		report.SchemaVersion = wire.SchemaVersion
		s.refreshPeerAsync(h)
		if status == "offline" {
			fail = errors.New("unreachable")
		} else {
			report.SchemaVersion = wire.SchemaVersion + 1
		}
		s.refreshPeerAsync(h)
		rows, rt, locs, states := s.peerSnapshot([]config.Host{h})
		if len(rows)+len(rt)+len(locs) != 0 || states[h.Name] != status {
			t.Fatal(rows, rt, locs, states)
		}
	}
	local := SessionView{Key: "dup", Details: session.Details{ID: "dup"}}
	peer := local
	peer.Host, peer.Key = "peer", "peer/dup"
	prev := Snapshot{Sessions: []SessionView{peer, local}}
	peer.Unread = true
	curr := Snapshot{Sessions: []SessionView{peer, local}}
	diff := diffSnapshots(&prev, &curr)
	if len(diff) != 1 || diff[0].SessionID != peer.Key || diff[0].Type != EventSessionUpdated {
		t.Fatal(diff)
	}
	diff = diffSnapshots(&prev, &Snapshot{Sessions: []SessionView{local}})
	if len(diff) != 1 || diff[0].SessionID != peer.Key || diff[0].Type != EventSessionRemoved {
		t.Fatal(diff)
	}
	base := Snapshot{Locations: []LocationView{{}}}
	for _, next := range []Snapshot{
		{Locations: base.Locations, PeerStatus: map[string]string{"peer": "offline"}},
		{Locations: []LocationView{{ShellOnly: true}}}, {Locations: []LocationView{{Latest: []string{"dup"}}}}, {Locations: []LocationView{{DisplayPath: "work"}}},
	} {
		if got := diffSnapshots(&base, &next); len(got) != 1 || got[0].Type != EventLocationUpdated || got[0].Snapshot == nil {
			t.Fatal(next, got)
		}
	}
}

func TestPeerTurnsRouteOnlyToNamedOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "fixture", Transport: "ssh -tt fixture"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	svc := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "shared"}}}
	}, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
		return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{Details: session.Details{ID: "shared"}}}}, nil
	}})
	svc.refreshPeerAsync(host)
	orig := remoteHostExec
	t.Cleanup(func() { remoteHostExec = orig })
	remoteHostExec = func(_ context.Context, argv []string) ([]byte, error) {
		if !slices.Equal(argv, []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "fixture", "'ax' 'read' 'shared' '--limit' '2' '--format' 'json'"}) {
			t.Fatalf("unexpected peer request %q", argv)
		}
		return []byte("{\"id\":\"shared\",\"turns\":[{\"role\":\"assistant\",\"text\":\"peer\"},{\"role\":\"tool\",\"text\":\"tool\"}]}"), nil
	}
	for _, id := range []string{"fixture/shared", "fixture/sha"} {
		turns, err := svc.Turns(t.Context(), id, 2, false)
		if err != nil || len(turns) != 1 || turns[0].Text != "peer" {
			t.Fatal(id, turns, err)
		}
	}
	if _, err := svc.Turns(t.Context(), "fixture/other/shared", 2, true); !errors.Is(err, ErrInvalidInput) {
		t.Fatal(err)
	}
}

func TestSharedPeerTargetSelectsExactSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "peer"}
	svc := New(Options{
		Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Hosts: []config.Host{host}}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "second"}}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{
				{Details: session.Details{ID: "first"}, Runtime: state.Runtime{State: state.Live}},
				{Details: session.Details{ID: "second"}, Runtime: state.Runtime{State: state.Live}},
			}, Locations: []wire.Location{{SessionID: "$1", WindowID: "@4", Agents: []string{"first", "second"}}}}, nil
		},
	})
	svc.refreshPeerAsync(host)
	layout, err := svc.SessionTargetLayout(t.Context(), "peer/second")
	if err != nil || !layout.Live || layout.Controllable || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "peer/second" || layout.Panes[0].Session.Key != "peer/second" {
		t.Fatal(layout, err)
	}
}

func TestPeerSendAndRemoteSSHTerminalPlan(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "cx-001", Transport: "ssh cx-001", Ax: "/home/worker/.local/bin/ax"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return nil
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{
				{Details: session.Details{ID: "qwen-1", Harness: "pi", Title: "Qwen 4"}, Runtime: state.Runtime{State: state.Live}},
			}}, nil
		},
	})
	svc.refreshPeerAsync(host)

	// Unlocated live remote peer session must still report Live: true in SessionTargetLayout.
	layout, err := svc.SessionTargetLayout(t.Context(), "cx-001/qwen-1")
	if err != nil || !layout.Live || layout.ActivePaneID != "remote:cx-001/qwen-1" {
		t.Fatalf("unexpected remote SessionTargetLayout: %+v err=%v", layout, err)
	}

	// Send forwards cleanly to configured remote host via SSH ax send.
	orig := remoteHostExec
	t.Cleanup(func() { remoteHostExec = orig })
	var gotArgv []string
	remoteHostExec = func(_ context.Context, argv []string) ([]byte, error) {
		gotArgv = slices.Clone(argv)
		return nil, nil
	}
	if err := svc.Send(t.Context(), SendOptions{ID: "cx-001/qwen-1", Text: "hello qwen", Enter: true}); err != nil {
		t.Fatalf("Send(peer) failed: %v", err)
	}
	wantSend := []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "cx-001", "'/home/worker/.local/bin/ax' 'send' 'qwen-1' '--' 'hello qwen'"}
	if !slices.Equal(gotArgv, wantSend) {
		t.Fatalf("Send(peer) argv = %q, want %q", gotArgv, wantSend)
	}

	// PlanSessionTerminal builds an interactive SSH attach plan without requiring a local mux.
	plan, err := svc.PlanSessionTerminal(t.Context(), "cx-001/qwen-1", TerminalOptions{})
	if err != nil {
		t.Fatalf("PlanSessionTerminal(peer) failed: %v", err)
	}
	wantTerm := []string{"ssh", "-t", "cx-001", "'/home/worker/.local/bin/ax' 'attach' 'qwen-1'"}
	if plan.Mode != "remote-ssh" || !slices.Equal(plan.Argv, wantTerm) {
		t.Fatalf("PlanSessionTerminal(peer) = %+v, want Mode=remote-ssh Argv=%q", plan, wantTerm)
	}
}

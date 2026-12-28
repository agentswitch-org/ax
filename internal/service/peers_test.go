package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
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
					{Name: "worker-a", Transport: "ssh worker-a"},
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
				Hostname:      "worker-a",
				ActiveMuxes:   []string{"tmux"},
				Sessions: []wire.Session{
					{
						Details: session.Details{ID: "rem-1", Harness: "codex", Name: "Build lab"},
						Runtime: state.Runtime{State: state.Live, Activity: state.Working},
					},
					{
						// Transitively forwarded session from a third host must be dropped!
						Details: session.Details{ID: "worker-b/forwarded-99", Harness: "claude", Name: "Should drop"},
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
						Agents:      []string{"rem-1", "worker-b/forwarded-99"},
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
		if snap2.PeerStatus["worker-a"] == "online" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	if snap2.PeerStatus["worker-a"] != "online" {
		t.Fatalf("worker-a peer status = %q, want online", snap2.PeerStatus["worker-a"])
	}
	var foundRem, foundForwarded bool
	var remLocKey string
	for _, s := range snap2.Sessions {
		if s.Host == "worker-a" && s.ID == "rem-1" {
			foundRem = true
			remLocKey = s.LocationKey
		}
		if s.ID == "worker-b/forwarded-99" {
			foundForwarded = true
		}
	}
	if !foundRem {
		t.Fatalf("missing 1-hop remote session rem-1 in %+v", snap2.Sessions)
	}
	if foundForwarded {
		t.Fatalf("transitively forwarded session was not stripped")
	}
	if len(snap2.Locations) != 1 || !snap2.Locations[0].Remote || snap2.Locations[0].Host != "worker-a" {
		t.Fatalf("unexpected peer locations: %+v", snap2.Locations)
	}
	if snap2.Locations[0].Mux != "tmux" {
		t.Fatalf("peer Location mux = %q, want tmux from active inventory", snap2.Locations[0].Mux)
	}
	if remLocKey != snap2.Locations[0].Key {
		t.Fatalf("remote session LocationKey = %q, want %q", remLocKey, snap2.Locations[0].Key)
	}
	if len(snap2.Locations[0].Agents) != 1 || snap2.Locations[0].Agents[0] != "worker-a/rem-1" {
		t.Fatalf("remote location agents = %v, want [worker-a/rem-1]", snap2.Locations[0].Agents)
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

func TestConnectionKindUsesActualTransport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", Hosts: []config.Host{
				{Name: "box", Transport: "ssh -J jump box"},
				{Name: "worker", Transport: "work-command worker", RawArgv: true},
			}}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion}, nil
		},
	})
	conns, err := svc.ListConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range conns {
		got[c.Name] = c.Kind
	}
	if got["local"] != "local" || got["box"] != "ssh" || got["worker"] != "custom" {
		t.Fatalf("connection kinds: %v", got)
	}
}

func TestPeerLocationMuxBeforeHostQualification(t *testing.T) {
	for _, tc := range []struct {
		backend, instance, want string
	}{
		{"composite", "tmux::123:456", "tmux"},
		{"composite", "herdr::socket", "herdr"},
		{"composite", "herdr-app::desktop", "herdr-app"},
		{"composite", "tern::tern:abc-1", "tern"},
		{"tern", "tern:abc-1", "tern"},
		{"composite", "rex::rex:abc-1", "rex"},
		{"rex", "rex:abc-1", "rex"},
		{"", "tern:abc-1", "tern"},
		{"tmux", "123:456", "tmux"},
		{"herdr", "socket::name", "herdr"},
		{"herdr-app", "desktop", "herdr-app"},
		{"", "opaque", ""},
	} {
		rep := wire.Report{
			Capability: &wire.Capability{Mux: tc.backend},
			Locations:  []wire.Location{{Instance: tc.instance, SessionID: "parent", WindowID: "child"}},
		}
		_, _, locs := unpackPeerReport("worker", rep)
		if len(locs) != 1 || locs[0].Mux != tc.want || locs[0].Key != "worker::"+tc.instance+"\x00parent\x00child" {
			t.Errorf("backend %q instance %q: got %+v, want mux %q and unchanged address", tc.backend, tc.instance, locs, tc.want)
		}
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
		rows, rt, locs, states := s.peerSnapshot([]config.Host{h}, "")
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
		{Locations: []LocationView{{Mux: "herdr-app"}}},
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
		t.Error("a remote transcript lookup indexed local sessions")
		return nil
	}, FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
		return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{{Details: session.Details{ID: "shared"}}}}, nil
	}})
	svc.refreshPeerAsync(host)
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		if !slices.Equal(argv, []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "fixture", "'ax' 'read' 'shared' '--limit' '2' '--format' 'json'"}) {
			t.Fatalf("unexpected peer request %q", argv)
		}
		return []byte("{\"id\":\"shared\",\"turns\":[{\"role\":\"assistant\",\"text\":\"peer\"},{\"role\":\"tool\",\"text\":\"tool\"}]}"), nil
	}))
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

func TestLegacyPiHistoryDoesNotRedirectThePane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker", Transport: "ssh worker"}
	const pane = "pane-100000000000000000000001"
	const saved = "10000000-0000-4000-8000-000000000003"
	const first = "The report contains the updated chart for the most recent weekly totals across every department."
	const second = "The three labels now stay aligned when the reader changes the text size."
	screen := first + "\n" + second
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: []wire.Session{
				{Details: session.Details{ID: pane, Harness: "pi", Dir: "/demo"}, Runtime: state.Runtime{State: state.Live}},
				{Details: session.Details{ID: saved, Harness: "pi", Dir: "/demo"}},
			}}, nil
		},
	})
	svc.refreshPeerAsync(host)
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		cmd := strings.Join(argv, " ")
		switch {
		case strings.Contains(cmd, pane):
			return json.Marshal(map[string]any{"id": pane, "turns": []session.NormTurn{{Role: "screen", Text: screen}}})
		case strings.Contains(cmd, saved):
			return json.Marshal(map[string]any{"id": saved, "turns": []session.NormTurn{
				{Role: "user", Text: "Improve the chart"},
				{Role: "error", Text: "quota"},
				{Role: "trace", Trace: []session.TraceItem{{Kind: "tool", Output: first}}},
				{Role: "assistant", Text: "**Updated**\n\n" + second},
			}})
		}
		t.Fatalf("unexpected read %v", argv)
		return nil, nil
	}))
	key := host.Name + "/" + pane
	for _, tools := range []bool{false, true} {
		turns, _, err := svc.ReadTurns(t.Context(), key, 24, tools, false)
		want := 3
		if tools {
			want++
		}
		if err != nil || len(turns) != want || turns[0].Role != "user" || turns[1].Role != "error" || turns[1].Text != "quota" || turns[len(turns)-1].Text != "**Updated**\n\n"+second {
			t.Fatalf("tools=%v turns=%v error=%v", tools, turns, err)
		}
		if svc.CanonicalSessionKey(key) != key {
			t.Fatal("a read must never alias the send target")
		}
	}
	screen = first + "\n" + first
	turns, _, err := svc.ReadTurns(t.Context(), key, 24, true, false)
	if err != nil || len(turns) != 1 || turns[0].Role != "screen" {
		t.Fatalf("repeated or stale output selected a transcript: %v, %v", turns, err)
	}
}

func TestPiHistoryRequiresOneCandidateOnTheSameHost(t *testing.T) {
	p := session.Session{Host: "worker", Details: session.Details{Dir: "/demo", Harness: "pi", Model: "test"}}
	a, b := p, p
	a.ID, b.ID = "a", "b"
	if _, ok := piHistoryCandidate(p, []session.Session{a, b}, ""); ok {
		t.Fatal("two Pi transcripts in one directory are ambiguous")
	}
	if _, ok := piHistoryCandidate(p, []session.Session{a}, b.ID); ok {
		t.Fatal("verified identity fell back to a directory match")
	}
	if got, ok := piHistoryCandidate(p, []session.Session{a, b}, b.ID); !ok || got.ID != b.ID {
		t.Fatal("verified Pi ID must take precedence")
	}
	b.Host = "other"
	if got, ok := piHistoryCandidate(p, []session.Session{a, b}, ""); !ok || got.ID != a.ID {
		t.Fatal("wrong peer selected")
	}
	if _, ok := piHistoryCandidate(p, []session.Session{b}, b.ID); ok {
		t.Fatal("verified ID from an unrelated peer was accepted")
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

func TestRelaySessionPTYUsesOwningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	conn := &peerlink.Conn{}
	capability := wire.Capability{OS: "darwin", Mux: "composite"}
	unregister, err := svc.ActivateRelayPeer("mac", "node-mac", true, conn, capability)
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	svc.ApplyRelayReport("mac", conn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Capability:    &capability,
		Sessions: []wire.Session{
			{Details: session.Details{ID: "native"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "viewer"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "unlocated"}, Runtime: state.Runtime{State: state.Live}},
		},
		Locations: []wire.Location{
			{Instance: "tern::tern:mac", SessionID: "1", WindowID: "2", Agents: []string{"native"}},
			{Instance: "tmux::123:456", SessionID: "$1", WindowID: "@2", Agents: []string{"viewer"}},
		},
	})
	for id, backend := range map[string]string{"mac/native": "tern", "mac/viewer": "tmux", "mac/unlocated": ""} {
		layout, err := svc.SessionTargetLayout(t.Context(), id)
		if err != nil || !layout.Relay || !layout.Live || layout.Mux != backend || layout.Controllable || len(layout.Panes) != 1 || layout.Panes[0].SessionID != id {
			t.Fatalf("%s: layout=%+v err=%v", id, layout, err)
		}
		plan, err := svc.PlanSessionTerminal(t.Context(), id, TerminalOptions{AttachOnly: true})
		if backend == "tern" {
			if !errors.Is(err, errTernTerminal) {
				t.Fatalf("native Tern attachment: %v", err)
			}
		} else if err != nil || plan.Mode != "relay-pty" || plan.SessionID != id || !plan.Options.AttachOnly {
			t.Fatalf("%s: plan=%+v err=%v", id, plan, err)
		}
	}
}

func TestPeerSendAndRemoteSSHTerminalPlan(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a", Ax: "/home/ops/.local/bin/ax"}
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
	layout, err := svc.SessionTargetLayout(t.Context(), "worker-a/qwen-1")
	if err != nil || !layout.Live || layout.Relay || layout.ActivePaneID != "remote:worker-a/qwen-1" {
		t.Fatalf("unexpected remote SessionTargetLayout: %+v err=%v", layout, err)
	}

	// Send forwards cleanly to configured remote host via SSH ax send.
	var gotArgv []string
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		gotArgv = slices.Clone(argv)
		return nil, nil
	}))
	if err := svc.Send(t.Context(), SendOptions{ID: "worker-a/qwen-1", Text: "hello qwen", Enter: true}); err != nil {
		t.Fatalf("Send(peer) failed: %v", err)
	}
	wantBin := caller.SSH(caller.CLI(t.Context()), "'/home/ops/.local/bin/ax'", "")
	wantSend := []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=4", "worker-a", wantBin + " 'send' '--no-resume' 'qwen-1' '--' 'hello qwen'"}
	if !slices.Equal(gotArgv, wantSend) {
		t.Fatalf("Send(peer) argv = %q, want %q", gotArgv, wantSend)
	}
	calls := 0
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		calls++
		return nil, context.DeadlineExceeded
	}))
	lost := SendOptions{ID: "worker-a/qwen-1", Text: "once", Enter: true, RequestID: "00000000-0000-4000-8000-000000000044"}
	for range 2 {
		if err := svc.Send(t.Context(), lost); !errors.Is(err, ErrDeliveryUnknown) || calls != 1 {
			t.Fatalf("SSH lost receipt: %v, calls=%d", err, calls)
		}
	}

	// PlanSessionTerminal builds an interactive SSH attach plan without requiring a local mux.
	plan, err := svc.PlanSessionTerminal(t.Context(), "worker-a/qwen-1", TerminalOptions{})
	if err != nil {
		t.Fatalf("PlanSessionTerminal(peer) failed: %v", err)
	}
	wantTerm := []string{"ssh", "-t", "worker-a", wantBin + " 'attach' 'qwen-1'"}
	if plan.Mode != "remote-ssh" || !slices.Equal(plan.Argv, wantTerm) {
		t.Fatalf("PlanSessionTerminal(peer) = %+v, want Mode=remote-ssh Argv=%q", plan, wantTerm)
	}
}

func TestStatelessGatewayPeerForwarding(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a", Ax: "/home/agent/.local/bin/ax"}
	cfg := config.Config{
		Mux:   "none",
		Hosts: []config.Host{host},
	}

	var (
		mu       sync.Mutex
		commands [][]string
	)
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		mu.Lock()
		commands = append(commands, slices.Clone(argv))
		mu.Unlock()
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "sh -c"):
			return []byte("HOME:/home/agent\nEXISTS:1\nPREFIX:/home/agent/proj\n"), nil
		case strings.Contains(joined, "'new'") && strings.Contains(joined, "'--detach'"):
			return json.Marshal(LaunchResult{
				ID:      "new-rem-1",
				Harness: "codex",
				Dir:     "/home/agent/proj",
			})
		case strings.Contains(joined, "'search'"):
			return []byte(`{"results":[{"id":"rem-1","harness":"codex","title":"Remote work","dir":"/home/agent/proj","hits":3},{"id":"worker-b/evil-hop","harness":"claude","title":"Forwarded","hits":9}],"ids":["rem-1","worker-b/evil-hop"]}`), nil
		default:
			return nil, nil
		}
	}))

	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions: []wire.Session{
					{Details: session.Details{ID: "rem-1", Harness: "codex", Title: "Remote work", Dir: "/home/agent/proj"}, Runtime: state.Runtime{State: state.Live}},
				},
			}, nil
		},
	})
	svc.refreshPeerAsync(host)

	// 1. Stateless gateway Launch (Mux == none) forwards cleanly and updates peer cache immediately.
	launched, err := svc.Launch(t.Context(), LaunchOptions{
		Host:    "worker-a",
		Harness: "codex",
		Dir:     "/home/agent/proj",
		Model:   "gpt-5.4",
		Yolo:    true,
		Target:  "work",
		Args:    []string{"--fast"},
	})
	if err != nil {
		t.Fatalf("Launch(peer) on stateless gateway failed: %v", err)
	}
	if launched.Host != "worker-a" || launched.ID != "new-rem-1" || launched.PaneID != "remote:worker-a/new-rem-1" {
		t.Fatalf("Launch(peer) = %+v", launched)
	}
	// Immediate TargetLayout lookup succeeds via optimistic peer session cache.
	if layout, lErr := svc.SessionTargetLayout(t.Context(), "worker-a/new-rem-1"); lErr != nil || !layout.Live {
		t.Fatalf("immediate SessionTargetLayout(new peer) = %+v err=%v", layout, lErr)
	}

	// 2. Resume forwards detached attach over SSH without needing local mux.
	if err := svc.Resume(t.Context(), ResumeOptions{ID: "worker-a/rem-1", Yolo: true, RestoreTarget: true, Args: "--model foo"}); err != nil {
		t.Fatalf("Resume(peer) failed: %v", err)
	}

	// 3. SetPermissions forwards `ax permissions`.
	if err := svc.SetPermissions(t.Context(), "worker-a/rem-1", "on"); err != nil {
		t.Fatalf("SetPermissions(peer) failed: %v", err)
	}

	// 4. UpdateMeta forwards `ax tag` and `ax archive --force` / `unarchive`.
	name := "-dash-name"
	group := "ops"
	archived := true
	if err := svc.UpdateMeta(t.Context(), "worker-a/rem-1", MetaPatch{
		Name:         &name,
		Group:        &group,
		AddLabels:    []string{"env=dev"},
		RemoveLabels: []string{"old"},
		Archived:     &archived,
	}); err != nil {
		t.Fatalf("UpdateMeta(peer) failed: %v", err)
	}

	// 5. Kill forwards `ax kill`.
	if err := svc.Kill(t.Context(), "worker-a/rem-1"); err != nil {
		t.Fatalf("Kill(peer) failed: %v", err)
	}

	// 6. Touch persists local opened timestamp for peer key.
	if err := svc.Touch(t.Context(), "worker-a/rem-1"); err != nil {
		t.Fatalf("Touch(peer) failed: %v", err)
	}
	if meta.OpenedAt("worker-a/rem-1").IsZero() {
		t.Fatalf("Touch(peer) did not record OpenedAt")
	}

	// 7. Search fans out to peers, populates Host, and strips multi-hop forwarded IDs.
	hits, err := svc.Search(t.Context(), "remote", 20)
	if err != nil {
		t.Fatalf("Search(peer) failed: %v", err)
	}
	if len(hits) != 1 || hits[0].Host != "worker-a" || hits[0].ID != "rem-1" || hits[0].Matches != 3 {
		t.Fatalf("Search(peer) = %+v, want single 1-hop hit for worker-a/rem-1", hits)
	}

	// 8. Strict 1-hop & input-injection rejections never invoke SSH.
	mu.Lock()
	beforeRejects := len(commands)
	mu.Unlock()
	for _, badID := range []string{"worker-a/worker-b/rem-1", "worker-a/-flag", "unknown/rem-1", "worker-a/bad\nid"} {
		if err := svc.Kill(t.Context(), badID); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Kill(%q) = %v, want ErrInvalidInput", badID, err)
		}
		if err := svc.Resume(t.Context(), ResumeOptions{ID: badID}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("Resume(%q) = %v, want ErrInvalidInput", badID, err)
		}
		if err := svc.SetPermissions(t.Context(), badID, "on"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("SetPermissions(%q) = %v, want ErrInvalidInput", badID, err)
		}
		if err := svc.UpdateMeta(t.Context(), badID, MetaPatch{Name: &name}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("UpdateMeta(%q) = %v, want ErrInvalidInput", badID, err)
		}
	}
	badName := "bad\nname"
	if err := svc.UpdateMeta(t.Context(), "worker-a/rem-1", MetaPatch{Name: &badName}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("UpdateMeta(newline) = %v, want ErrInvalidInput", err)
	}
	mu.Lock()
	afterRejects := len(commands)
	captured := slices.Clone(commands)
	mu.Unlock()
	if afterRejects != beforeRejects {
		t.Fatalf("rejected calls still executed remoteHostExec: before=%d after=%d", beforeRejects, afterRejects)
	}

	// Verify exact expected SSH commands were issued.
	hasCmd := func(substrs ...string) bool {
		for _, argv := range captured {
			joined := strings.Join(argv, " ")
			ok := true
			for _, sub := range substrs {
				if !strings.Contains(joined, sub) {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}
	for _, check := range [][]string{
		{"'new'", "'--detach'", "'--dir=/home/agent/proj'", "'--json'", "'--model=gpt-5.4'", "'--yolo'", "'--target=work'", "'--'", "'codex'", "'--fast'"},
		{"'attach'", "'--detach'", "'--yolo'", "'--restore-target'", "'--args=--model foo'", "'--'", "'rem-1'"},
		{"'permissions'", "'rem-1'", "'on'"},
		{"'tag'", "'rem-1'", "'--name=-dash-name'", "'--group=ops'", "'--add-label=env=dev'", "'--rm-label=old'"},
		{"'archive'", "'--force'", "'rem-1'"},
		{"'kill'", "'rem-1'"},
		{"'search'", "'--json'", "'--'", "'remote'"},
	} {
		if !hasCmd(check...) {
			t.Fatalf("missing expected remote command containing %v in %v", check, captured)
		}
	}
}

func TestPeerPendingLaunchSurvivesFailedRefreshAndNodeIDDedup(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	hSelf := config.Host{Name: "self-loop", Transport: "ssh self-loop"}
	hPrimary := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	hDup := config.Host{Name: "worker-a-alt", Transport: "ssh worker-a-alt"}
	cfg := config.Config{
		Mux:    "none",
		NodeID: "local-node-uuid",
		Hosts:  []config.Host{hSelf, hPrimary, hDup},
	}

	failPrimary := false
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			switch h.Name {
			case "self-loop":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "local-node-uuid",
					Sessions:      []wire.Session{{Details: session.Details{ID: "loop-1", Harness: "codex"}}},
				}, nil
			case "worker-a":
				if failPrimary {
					return wire.Report{}, errors.New("transient ssh hiccup")
				}
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "worker-a-uuid",
					Sessions:      []wire.Session{{Details: session.Details{ID: "w1", Harness: "codex"}}},
				}, nil
			case "worker-a-alt":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "worker-a-uuid",
					Sessions:      []wire.Session{{Details: session.Details{ID: "w1", Harness: "codex"}}},
				}, nil
			default:
				return wire.Report{}, errors.New("unknown")
			}
		},
	})
	svc.refreshPeerAsync(hSelf)
	svc.refreshPeerAsync(hPrimary)
	svc.refreshPeerAsync(hDup)

	// Self-loop and duplicate alias reaching the same node_id must both be suppressed.
	snap, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if snap.PeerStatus["self-loop"] != "self" || snap.PeerStatus["worker-a"] != "online" || snap.PeerStatus["worker-a-alt"] != "duplicate" {
		t.Fatalf("unexpected PeerStatus: %+v", snap.PeerStatus)
	}
	if slices.Contains(snap.Hosts, "self-loop") || slices.Contains(snap.Hosts, "worker-a-alt") || !slices.Contains(snap.Hosts, "worker-a") {
		t.Fatalf("Snapshot.Hosts must exclude self/duplicate aliases: %+v", snap.Hosts)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].Key != "worker-a/w1" {
		t.Fatalf("expected deduplicated single session worker-a/w1, got %+v", snap.Sessions)
	}

	// Offline alias listed before an online alias with the same node_id must be marked duplicate.
	failPrimary = true
	svc.refreshPeerAsync(hPrimary) // worker-a now offline with cached worker-a-uuid, worker-a-alt still online
	_, _, _, statusesAfterFail := svc.peerSnapshot([]config.Host{hSelf, hPrimary, hDup}, "local-node-uuid")
	if statusesAfterFail["worker-a"] != "duplicate" || statusesAfterFail["worker-a-alt"] != "online" {
		t.Fatalf("online alias should supersede earlier offline alias: %+v", statusesAfterFail)
	}
	failPrimary = false
	svc.refreshPeerAsync(hPrimary)

	// Remote PTY attachment with --yolo defers detached resume to FinalizeSessionTerminal
	// instead of passing --yolo to interactive SSH attach.
	plan, err := svc.PlanSessionTerminal(t.Context(), "worker-a/w1", TerminalOptions{Yolo: true})
	if err != nil {
		t.Fatalf("PlanSessionTerminal remote yolo: %v", err)
	}
	if !plan.NeedsTmuxResume || len(plan.Argv) != 0 {
		t.Fatalf("remote yolo PTY must defer detached resume before interactive attach: %+v", plan)
	}

	// Pending launch survives a transient failed refresh until confirmed or deadline expires.
	svc.recordLaunchedPeerSession("worker-a", LaunchResult{ID: "booting-1", Host: "worker-a", Harness: "codex", Dir: "/work"}, "ssh", nil, sshTargetKey(hPrimary))
	failPrimary = true
	svc.refreshPeerAsync(hPrimary)
	rows, _, _, _ := svc.peerSnapshot([]config.Host{hPrimary}, "local-node-uuid")
	if !slices.ContainsFunc(rows, func(s session.Session) bool { return s.ID == "booting-1" }) {
		t.Fatalf("pending launch was dropped during transient failed refresh: %+v", rows)
	}

	// Failed peer search (including all-peers-in-backoff outage) surfaces an error instead of empty zero matches.
	t.Cleanup(setRemoteHostExec(func(context.Context, []string) ([]byte, error) {
		return nil, errors.New("ssh unreachable")
	}))
	if _, err := svc.Search(t.Context(), "needle", 20); err == nil {
		t.Fatalf("expected Search error when all attempted peer searches fail")
	}
	// Mark all peers offline and in backoff so eligiblePeers is empty.
	svc.peers.mu.Lock()
	for _, e := range svc.peers.entries {
		e.status = "offline"
		e.sessions = nil
		e.nextRefresh = time.Now().Add(time.Minute)
	}
	svc.peers.mu.Unlock()
	if _, err := svc.Search(t.Context(), "needle", 20); err == nil {
		t.Fatalf("expected Search error when all configured peers are in backoff outage")
	}
}

func TestPeerExecErrNoMux(t *testing.T) {
	for _, reason := range []string{"no active Client", "no active multiplexer"} {
		for _, prefix := range []string{"", "ax: ", "ax new: ", "ax attach: "} {
			detail := prefix + reason
			exit := &exec.ExitError{Stderr: []byte(detail + "\r\n")}
			err := peerExecErr("detached request", "worker", fmt.Errorf("ssh: %w", exit))
			if !errors.Is(err, ErrNoMux) || !strings.Contains(err.Error(), "on worker: "+detail) {
				t.Errorf("%q lost unavailable status or peer detail: %v", detail, err)
			}
		}
	}
	for _, detail := range []string{"ax read: no active Client", "ax new: invalid request: no active multiplexer"} {
		err := peerExecErr("request", "worker", &exec.ExitError{Stderr: []byte(detail)})
		if errors.Is(err, ErrNoMux) {
			t.Errorf("unrelated failure classified as unavailable: %v", err)
		}
	}
}

func TestPeerTurnsFallbackOnExitErrorStderr(t *testing.T) {
	cfg := config.Config{
		Hosts: []config.Host{{Name: "worker-a", Transport: "ssh worker-a"}},
	}
	calls := 0
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		calls++
		if calls == 1 {
			if !strings.Contains(strings.Join(argv, " "), "--trace") {
				t.Fatalf("expected --trace on first call, got %v", argv)
			}
			return nil, &exec.ExitError{Stderr: []byte(`ax read: unknown flag "--trace"` + "\n")}
		}
		if strings.Contains(strings.Join(argv, " "), "--trace") {
			t.Fatalf("expected fallback call without --trace, got %v", argv)
		}
		return []byte(`{"id":"s1","turns":[{"seq":1,"role":"user","text":"hello"}]}`), nil
	}))
	turns, _, err := peerTurns(t.Context(), cfg, "worker-a", "s1", 20, true)
	if err != nil {
		t.Fatalf("peerTurns fallback failed: %v", err)
	}
	if calls != 2 || len(turns) != 1 || turns[0].Text != "hello" {
		t.Fatalf("unexpected fallback result: calls=%d turns=%+v", calls, turns)
	}
}

func TestPeerPiLaunchKeepsItsUUIDUntilExactReport(t *testing.T) {
	const launch = "10000000-0000-4000-8000-000000000001"
	const other = "10000000-0000-4000-8000-000000000002"
	loc := wire.Location{Instance: "tmux::worker", SessionID: "$1", WindowID: "@2"}
	key := mux.Location{Instance: "mac::" + loc.Instance, SessionID: loc.SessionID, WindowID: loc.WindowID}.Key()
	for _, tc := range []struct{ name, harness, launchFormat, reportFormat string }{
		{"stock", "pi", "", ""},
		{"omp", "omp", "", ""},
		{"custom launch", "my-pi", "pi", ""},
		{"older connector", "my-pi", "", "pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := session.Session{Details: session.Details{ID: launch, Harness: tc.harness}, Format: tc.launchFormat}
			e := &peerSnapshot{pendingLaunches: map[string]pendingPeerLaunch{
				launch: {sess: sess, locationKey: key, expiresAt: time.Now().Add(time.Minute)},
			}}
			for _, id := range []string{"", "pane-123456789012345678901234", other, launch} {
				loc.Agents = []string{cmp.Or(id, other)}
				applyPeerReportLocked(e, "mac", wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Sessions:      []wire.Session{{Details: session.Details{ID: id, Harness: tc.harness}, Format: tc.reportFormat, Runtime: state.Runtime{State: state.Live}}},
					Locations:     []wire.Location{loc},
				}, nil, time.Now())
				if _, pending := e.pendingLaunches[launch]; pending != (id != launch) || len(e.launchAliases) > 0 {
					t.Fatalf("report %q: pending %t, aliases %v", id, pending, e.launchAliases)
				}
			}
		})
	}
}

func TestPeerLaunchAliasResolvesTurnsTargetAndUploads(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	loc := mux.Location{Instance: "tmux::default", SessionID: "$1", Session: "work", WindowID: "@10", Window: "codex"}

	var adopted atomic.Bool
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return nil
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			if !adopted.Load() {
				return wire.Report{SchemaVersion: wire.SchemaVersion}, nil
			}
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions: []wire.Session{{
					Details: session.Details{ID: "real-codex-id", Harness: "codex", Dir: "/work"},
					Runtime: state.Runtime{State: state.Live},
				}},
				Locations: []wire.Location{{
					Instance:  loc.Instance,
					SessionID: loc.SessionID,
					Session:   loc.Session,
					WindowID:  loc.WindowID,
					Window:    loc.Window,
					Agents:    []string{"real-codex-id"},
				}},
			}, nil
		},
	})

	tloc := toTargetLocation(loc)
	svc.recordLaunchedPeerSession("worker-a", LaunchResult{
		ID:       "synth-launch-id",
		Host:     "worker-a",
		Harness:  "codex",
		Dir:      "/work",
		Location: &tloc,
	}, "ssh", nil, sshTargetKey(host))

	adopted.Store(true)
	svc.refreshPeerAsync(host)

	if got := svc.CanonicalSessionKey("worker-a/synth-launch-id"); got != "worker-a/real-codex-id" {
		t.Fatalf("CanonicalSessionKey = %q, want worker-a/real-codex-id", got)
	}

	layout, err := svc.SessionTargetLayout(t.Context(), "worker-a/synth-launch-id")
	if err != nil {
		t.Fatalf("SessionTargetLayout via launch alias failed: %v", err)
	}
	if !layout.Live || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "worker-a/real-codex-id" {
		t.Fatalf("unexpected resolved layout: %+v", layout)
	}

	var gotReadID string
	t.Cleanup(setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "'read'") {
			gotReadID = joined
			return []byte(`{"id":"real-codex-id","resolved_id":"real-codex-id","turns":[{"seq":1,"role":"user","text":"hi"},{"seq":2,"role":"assistant","text":"hello"}]}`), nil
		}
		return nil, nil
	}))
	turns, _, err := svc.TurnsWithStatus(t.Context(), "worker-a/synth-launch-id", 20, true)
	if err != nil {
		t.Fatalf("TurnsWithStatus via launch alias failed: %v", err)
	}
	if !strings.Contains(gotReadID, "'real-codex-id'") || len(turns) != 2 || turns[1].Role != "assistant" {
		t.Fatalf("unexpected turns read: cmd=%q turns=%+v", gotReadID, turns)
	}
}

func TestPeerOnDemandRefreshResolvesBrandNewSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}

	var fetches atomic.Int32
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return nil
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			if fetches.Add(1) == 1 {
				return wire.Report{SchemaVersion: wire.SchemaVersion}, nil
			}
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions: []wire.Session{{
					Details: session.Details{ID: "fresh-remote-1", Harness: "codex", Dir: "/work"},
					Runtime: state.Runtime{State: state.Live},
				}},
			}, nil
		},
	})
	svc.refreshPeerAsync(host)

	layout, err := svc.SessionTargetLayout(t.Context(), "worker-a/fresh-remote-1")
	if err != nil {
		t.Fatalf("SessionTargetLayout after on-demand refresh failed: %v", err)
	}
	if layout.ActivePaneID != "remote:worker-a/fresh-remote-1" || !layout.Live {
		t.Fatalf("unexpected layout: %+v", layout)
	}
}

func TestLateSSHRefreshDoesNotClobberSharedTokenRelay(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	var cfgMu sync.Mutex
	curCfg := config.Config{Mux: "none", Hosts: []config.Host{host}}

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return curCfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			select {
			case <-fetchStarted:
			default:
				close(fetchStarted)
			}
			<-releaseFetch
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "ssh-node",
				Sessions: []wire.Session{{
					Details: session.Details{ID: "stale-ssh-sess", Harness: "codex", Dir: "/ssh"},
					Runtime: state.Runtime{State: state.Live},
				}},
			}, nil
		},
	})

	doneAsync := make(chan struct{})
	go func() {
		defer close(doneAsync)
		svc.refreshPeerAsync(host)
	}()
	<-fetchStarted

	cfgMu.Lock()
	curCfg = config.Config{Mux: "none"}
	cfgMu.Unlock()

	relayConn := &peerlink.Conn{}
	unreg, err := svc.ActivateRelayPeer("worker-a", "relay-node", false, relayConn, wire.Capability{OS: "darwin"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer: %v", err)
	}
	defer unreg()
	svc.ApplyRelayReport("worker-a", relayConn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "relay-node",
		Sessions: []wire.Session{{
			Details: session.Details{ID: "relay-sess-1", Harness: "codex", Dir: "/relay"},
			Runtime: state.Runtime{State: state.Live},
		}},
	})
	svc.recordPeerLaunchAlias("worker-a", "relay-launch-1", "relay-sess-1", "relay", relayConn, "")

	close(releaseFetch)
	<-doneAsync

	if svc.refreshPeerNow(t.Context(), host) {
		t.Fatalf("refreshPeerNow should skip when shared-token relay owns host")
	}
	svc.recordPeerLaunchAlias("worker-a", "ssh-launch-1", "stale-ssh-sess", "ssh", nil, sshTargetKey(host))

	svc.peers.mu.Lock()
	e := svc.peers.entries["worker-a"]
	if e == nil {
		svc.peers.mu.Unlock()
		t.Fatalf("expected peer snapshot")
	}
	ownerKind := e.ownerKind
	ownerConn := e.ownerConn
	sessCount := len(e.sessions)
	sessID := ""
	if sessCount > 0 {
		sessID = e.sessions[0].ID
	}
	_, hasRelayAlias := e.launchAliases["relay-launch-1"]
	_, hasSSHAlias := e.launchAliases["ssh-launch-1"]
	svc.peers.mu.Unlock()

	if ownerKind != "relay" || ownerConn != relayConn {
		t.Fatalf("expected relay ownership preserved, got kind=%q conn=%v", ownerKind, ownerConn)
	}
	if sessCount != 1 || sessID != "relay-sess-1" {
		t.Fatalf("expected relay session preserved, got count=%d id=%q", sessCount, sessID)
	}
	if !hasRelayAlias || hasSSHAlias {
		t.Fatalf("unexpected launch aliases: relay=%v ssh=%v", hasRelayAlias, hasSSHAlias)
	}
}

func TestStaleConfigBetweenReadAndLockDoesNotClobberActivatedRelay(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	var cfgMu sync.Mutex
	curCfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	var relayActivated atomic.Bool
	relayConn := &peerlink.Conn{}
	var unreg func()
	var svc *Service

	svc = New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfgMu.Lock()
			cfg := curCfg
			cfgMu.Unlock()
			if len(cfg.Hosts) > 0 && relayActivated.CompareAndSwap(false, true) {
				cfgMu.Lock()
				curCfg = config.Config{Mux: "none"}
				cfgMu.Unlock()
				var err error
				unreg, err = svc.ActivateRelayPeer("worker-a", "relay-node", false, relayConn, wire.Capability{OS: "darwin"})
				if err != nil {
					t.Errorf("ActivateRelayPeer: %v", err)
				} else {
					svc.ApplyRelayReport("worker-a", relayConn, wire.Report{
						SchemaVersion: wire.SchemaVersion,
						NodeID:        "relay-node",
						Sessions: []wire.Session{{
							Details: session.Details{ID: "relay-fresh-1", Harness: "codex", Dir: "/relay"},
							Runtime: state.Runtime{State: state.Live},
						}},
					})
				}
			}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "ssh-node",
				Sessions: []wire.Session{{
					Details: session.Details{ID: "stale-ssh-1", Harness: "codex", Dir: "/ssh"},
					Runtime: state.Runtime{State: state.Live},
				}},
			}, nil
		},
	})
	defer func() {
		if unreg != nil {
			unreg()
		}
	}()

	if svc.refreshPeerNow(t.Context(), host) {
		t.Fatalf("refreshPeerNow should reject result when ownerGen changed during stale config window")
	}

	svc.peers.mu.Lock()
	e := svc.peers.entries["worker-a"]
	ownerKind := e.ownerKind
	ownerConn := e.ownerConn
	gotID := ""
	if len(e.sessions) > 0 {
		gotID = e.sessions[0].ID
	}
	svc.peers.mu.Unlock()

	if ownerKind != "relay" || ownerConn != relayConn || gotID != "relay-fresh-1" {
		t.Fatalf("expected relay snapshot preserved, got kind=%q conn=%v id=%q", ownerKind, ownerConn, gotID)
	}
}

func TestRefreshRejectsReplacedOrDeletedPeerEntry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	cfg := config.Config{Mux: "none", Hosts: []config.Host{host}}
	var svc *Service
	svc = New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			svc.peers.mu.Lock()
			svc.peers.entries["worker-a"] = &peerSnapshot{
				ownerKind: "ssh",
				status:    "online",
				sessions:  []session.Session{{Details: session.Details{ID: "new-host-sess"}}},
			}
			svc.peers.mu.Unlock()
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions:      []wire.Session{{Details: session.Details{ID: "old-host-sess"}}},
			}, nil
		},
	})

	if svc.refreshPeerNow(t.Context(), host) {
		t.Fatalf("refreshPeerNow should reject replaced cache entry")
	}
	svc.peers.mu.Lock()
	gotID := svc.peers.entries["worker-a"].sessions[0].ID
	svc.peers.mu.Unlock()
	if gotID != "new-host-sess" {
		t.Fatalf("expected replacement entry preserved, got %q", gotID)
	}
}

func TestRepointedSSHHostRejectsStaleEndpointReport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	oldHost := config.Host{Name: "worker-a", Transport: "ssh old-box"}
	newHost := config.Host{Name: "worker-a", Transport: "ssh new-box"}
	var cfgMu sync.Mutex
	curCfg := config.Config{Mux: "none", Hosts: []config.Host{oldHost}}

	fetchStarted := make(chan struct{})
	releaseFetch := make(chan struct{})
	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return curCfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			if h.Transport == oldHost.Transport {
				close(fetchStarted)
				<-releaseFetch
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Sessions:      []wire.Session{{Details: session.Details{ID: "old-box-sess"}}},
				}, nil
			}
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions:      []wire.Session{{Details: session.Details{ID: "new-box-sess"}}},
			}, nil
		},
	})

	doneOld := make(chan struct{})
	go func() {
		defer close(doneOld)
		svc.refreshPeerAsync(oldHost)
	}()
	<-fetchStarted

	cfgMu.Lock()
	curCfg = config.Config{Mux: "none", Hosts: []config.Host{newHost}}
	cfgMu.Unlock()

	if !svc.refreshPeerNow(t.Context(), newHost) {
		svc.peerSnapshot([]config.Host{newHost}, "")
	}
	close(releaseFetch)
	<-doneOld

	svc.peers.mu.Lock()
	e := svc.peers.entries["worker-a"]
	var ids []string
	if e != nil {
		for _, s := range e.sessions {
			ids = append(ids, s.ID)
		}
	}
	svc.peers.mu.Unlock()
	if slices.Contains(ids, "old-box-sess") {
		t.Fatalf("stale SSH endpoint polluted repointed host: %v", ids)
	}
	svc.recordLaunchedPeerSession("worker-a", LaunchResult{
		ID:      "late-old-launch",
		Host:    "worker-a",
		Harness: "codex",
		Dir:     "/work",
	}, "ssh", nil, sshTargetKey(oldHost))
	svc.peers.mu.Lock()
	_, leakedPending := svc.peers.entries["worker-a"].pendingLaunches["late-old-launch"]
	svc.peers.mu.Unlock()
	if leakedPending {
		t.Fatalf("stale SSH endpoint launch leaked into repointed host pendingLaunches")
	}
}

func TestFinalizeSessionTerminalRejectsRepointedSSHEndpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	oldHost := config.Host{Name: "worker-a", Transport: "ssh old-box"}
	newHost := config.Host{Name: "worker-a", Transport: "ssh new-box"}
	var cfgMu sync.Mutex
	curCfg := config.Config{Mux: "none", Hosts: []config.Host{oldHost}}
	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfgMu.Lock()
			defer cfgMu.Unlock()
			return curCfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	directPlan, err := svc.PlanSessionTerminal(t.Context(), "worker-a/sess-1", TerminalOptions{})
	if err != nil {
		t.Fatalf("PlanSessionTerminal direct: %v", err)
	}
	resumePlan, err := svc.PlanSessionTerminal(t.Context(), "worker-a/sess-1", TerminalOptions{Yolo: true})
	if err != nil {
		t.Fatalf("PlanSessionTerminal resume: %v", err)
	}

	cfgMu.Lock()
	curCfg = config.Config{Mux: "none", Hosts: []config.Host{newHost}}
	cfgMu.Unlock()

	if _, err := svc.FinalizeSessionTerminal(t.Context(), directPlan); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FinalizeSessionTerminal direct err = %v, want ErrNotFound", err)
	}
	if _, err := svc.FinalizeSessionTerminal(t.Context(), resumePlan); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FinalizeSessionTerminal resume err = %v, want ErrNotFound", err)
	}
}

func TestRelayTerminalAndImportRejectReplacedConn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	conn1 := &peerlink.Conn{}
	unreg1, err := svc.ActivateRelayPeer("worker-a", "node-1", true, conn1, wire.Capability{OS: "darwin"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer conn1: %v", err)
	}
	plan, err := svc.PlanSessionTerminal(t.Context(), "worker-a/sess-1", TerminalOptions{})
	if err != nil {
		t.Fatalf("PlanSessionTerminal relay: %v", err)
	}

	unreg1()
	conn2 := &peerlink.Conn{}
	unreg2, err := svc.ActivateRelayPeer("worker-a", "node-2", true, conn2, wire.Capability{OS: "darwin"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer conn2: %v", err)
	}
	defer unreg2()

	if _, err := svc.OpenRelayPTY(t.Context(), plan, 80, 24); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenRelayPTY replaced conn err = %v, want ErrNotFound", err)
	}
	if _, err := svc.FinalizeSessionTerminal(t.Context(), plan); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FinalizeSessionTerminal replaced conn err = %v, want ErrNotFound", err)
	}
	if _, err := svc.relayForkLocal(t.Context(), "worker-a", "source", peerlink.ImportIRReq{Harness: "agy", Dir: "/work"}, conn1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("same-host fork on replaced connection: %v", err)
	}
	if _, _, err := svc.relayImportIR(t.Context(), "worker-a", peerlink.ImportIRReq{Harness: "codex", Dir: "/work"}, conn1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayImportIR replaced conn err = %v, want ErrNotFound", err)
	}
}

func TestRelayDispatchPinsResolvedAliasConn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	conn1 := &peerlink.Conn{}
	unreg1, err := svc.ActivateRelayPeer("worker-a", "node-1", true, conn1, wire.Capability{OS: "darwin"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer conn1: %v", err)
	}
	svc.ApplyRelayReport("worker-a", conn1, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "node-1",
		Sessions: []wire.Session{{
			Details: session.Details{ID: "real-sess-1", Harness: "codex", Dir: "/work"},
			Runtime: state.Runtime{State: state.Live},
		}},
	})
	svc.recordPeerLaunchAlias("worker-a", "launch-1", "real-sess-1", "relay", conn1, "")

	cfg := config.Config{Mux: "none"}
	host, remoteID, isPeer, useRelay, gotConn, err := svc.resolvePeerKey(cfg, "worker-a/launch-1")
	if err != nil || !isPeer || !useRelay || host != "worker-a" || remoteID != "real-sess-1" || gotConn != conn1 {
		t.Fatalf("resolvePeerKey = (%q,%q,%v,%v,%v,%v)", host, remoteID, isPeer, useRelay, gotConn, err)
	}

	unreg1()
	conn2 := &peerlink.Conn{}
	unreg2, err := svc.ActivateRelayPeer("worker-a", "node-2", true, conn2, wire.Capability{OS: "darwin"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer conn2: %v", err)
	}
	defer unreg2()

	if err := svc.relaySend(t.Context(), host, remoteID, SendOptions{Text: "hi"}, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relaySend stale conn err = %v, want ErrNotFound", err)
	}
	if err := svc.relayResume(t.Context(), host, remoteID, ResumeOptions{}, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayResume stale conn err = %v, want ErrNotFound", err)
	}
	if err := svc.relayKill(t.Context(), host, remoteID, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayKill stale conn err = %v, want ErrNotFound", err)
	}
	if err := svc.relaySetPermissions(t.Context(), host, remoteID, "on", gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relaySetPermissions stale conn err = %v, want ErrNotFound", err)
	}
	if err := svc.relayUpdateMeta(t.Context(), host, remoteID, MetaPatch{}, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayUpdateMeta stale conn err = %v, want ErrNotFound", err)
	}
	if _, _, _, _, err := svc.relayTurns(t.Context(), host, remoteID, TurnOptions{Limit: 10, IncludeStatus: true}, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayTurns stale conn err = %v, want ErrNotFound", err)
	}
	if _, _, err := svc.relayExportIR(t.Context(), host, remoteID, gotConn); !errors.Is(err, ErrNotFound) {
		t.Fatalf("relayExportIR stale conn err = %v, want ErrNotFound", err)
	}
}

func TestDisconnectedDynamicRelayPeerEvictsCacheEntry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	for i := range 20 {
		alias := "dyn-" + string(rune('a'+i))
		unreg, err := svc.ActivateRelayPeer(alias, "node-"+alias, false, &peerlink.Conn{}, wire.Capability{OS: "linux"})
		if err != nil {
			t.Fatalf("ActivateRelayPeer %s: %v", alias, err)
		}
		unreg()
	}
	svc.peers.mu.Lock()
	remaining := len(svc.peers.entries)
	svc.peers.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 cached dynamic peer entries after disconnect, got %d", remaining)
	}
}

func TestOfflineRelayRejectsSendAndKillWithoutWildcard(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{
		Mux: "none",
		Server: config.ServerConfig{
			Peers: []config.ServerPeer{
				{Name: "worker-a", Token: "secret-token-1234567890"},
			},
		},
	}
	svc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	if _, _, _, _, _, err := svc.resolvePeerKey(cfg, "worker-a/sess-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolvePeerKey offline relay err = %v, want ErrNotFound", err)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: "worker-a/sess-1", Text: "hello"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Send offline relay err = %v, want ErrNotFound", err)
	}
	if err := svc.Kill(t.Context(), "worker-a/sess-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Kill offline relay err = %v, want ErrNotFound", err)
	}

	conn := &peerlink.Conn{}
	unreg, err := svc.ActivateRelayPeer("worker-a", "node-1", true, conn, wire.Capability{OS: "linux"})
	if err != nil {
		t.Fatalf("ActivateRelayPeer: %v", err)
	}
	defer unreg()

	if _, err := svc.requireExpectedRelayConn("worker-a", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requireExpectedRelayConn nil err = %v, want ErrNotFound", err)
	}
	if _, err := svc.OpenRelayPTY(t.Context(), TerminalPlan{SessionID: "worker-a/sess-1", Mode: "relay-pty"}, 80, 24); !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenRelayPTY nil conn err = %v, want ErrNotFound", err)
	}
}

func TestSSHUploadEnforcesCurrentPeerPolicyAfterRevocation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	now := time.Now().UTC()

	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeSessionInteract}})

	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			c := config.Default()
			c.Mux = "none"
			c.PeerPolicy = *peerPolicy.Load()
			return c, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "r1", Harness: "codex", Dir: workDir, Last: now},
			}}
		},
	})

	var sshCalls atomic.Int32
	setRemoteHostExecStdinForTest(t, func(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
		sshCalls.Add(1)
		if !strings.Contains(argv[len(argv)-1], "'serve' '--upload'") {
			t.Errorf("expected dedicated serve --upload endpoint, got argv=%v", argv)
		}
		var out strings.Builder
		if err := peerSvc.ServeAttachmentUpload(caller.SSHReceiver(ctx), strings.NewReader(string(stdin)), &out); err != nil {
			return nil, &exec.ExitError{Stderr: []byte("ax: " + err.Error() + "\n")}
		}
		// Ensure POSIX path format when this test runs on Windows.
		raw := out.String()
		var resp sshUploadResponse
		if json.Unmarshal([]byte(raw), &resp) == nil {
			changed := false
			for i := range resp.Attachments {
				if !strings.HasPrefix(resp.Attachments[i].Path, "/") {
					p := strings.ReplaceAll(resp.Attachments[i].Path, "\\", "/")
					if idx := strings.LastIndex(p, "/"); idx >= 0 {
						resp.Attachments[i].Path = "/home/ops/.local/state/ax/uploads" + p[idx:]
						changed = true
					}
				}
			}
			if changed {
				b, _ := json.Marshal(resp)
				return b, nil
			}
		}
		return []byte(raw), nil
	})
	restoreRaw := setRemoteHostExec(func(_ context.Context, _ []string) ([]byte, error) {
		t.Error("unexpected raw shell execution during SSH upload")
		return nil, errors.New("raw shell forbidden")
	})
	defer restoreRaw()

	cfg := config.Default()
	cfg.Mux = "none"
	cfg.Hosts = []config.Host{{Name: "worker-a", Transport: "ssh worker-a"}}
	var fetchCalls atomic.Int32
	gwSvc := New(Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			fetchCalls.Add(1)
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Capability:    &wire.Capability{PeerScopes: AllScopes()},
				Sessions:      []wire.Session{{Details: session.Details{ID: "r1", Harness: "codex", Dir: workDir, Last: now}}},
			}, nil
		},
	})
	defer gwSvc.peers.refreshes.Wait()
	// Prime a fresh cached gateway report that STILL advertises session:interact.
	gwSvc.peers.mu.Lock()
	gwSvc.peers.entries["worker-a"] = &peerSnapshot{
		status:      "online",
		ownerKind:   "ssh",
		ownerTarget: sshTargetKey(cfg.Hosts[0]),
		lastFetched: now,
		nextRefresh: now.Add(time.Hour),
		capability:  &wire.Capability{PeerScopes: AllScopes()},
		sessions:    []session.Session{{Host: "worker-a", Details: session.Details{ID: "r1", Harness: "codex", Dir: workDir, Last: now}}},
	}
	gwSvc.peers.mu.Unlock()

	// 1. Revoke receiver peer_policy to read_only while gateway cache still allows session:interact.
	peerPolicy.Store(&config.PeerPolicyConfig{ReadOnly: true})
	if _, err := gwSvc.SaveSessionAttachment(t.Context(), "worker-a/r1", "secret.txt", "text/plain", []byte("blocked")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("SSH upload after read_only revocation err = %v, want ErrForbidden", err)
	}
	if sshCalls.Load() != 1 || fetchCalls.Load() != 0 {
		t.Fatalf("expected stale cache + receiver revocation: sshCalls=%d fetchCalls=%d", sshCalls.Load(), fetchCalls.Load())
	}

	// 2. Revoke only session:interact (keeping metadata:write) while gateway cache still allows.
	peerPolicy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeMetadataWrite}})
	if _, err := gwSvc.SaveSessionAttachment(t.Context(), "worker-a/r1", "secret.txt", "text/plain", []byte("blocked")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("SSH upload without session:interact err = %v, want ErrForbidden", err)
	}

	// 3. Re-grant session:interact on receiver -> upload succeeds immediately through receiver.
	peerPolicy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeSessionInteract}})
	att, err := gwSvc.SaveSessionAttachment(t.Context(), "worker-a/r1", "allowed.txt", "text/plain", []byte("permitted"))
	if err != nil {
		t.Fatalf("SSH upload after re-granting session:interact: %v", err)
	}
	if att.Name != "allowed.txt" || att.Size != 9 || !strings.HasSuffix(att.Path, "-allowed.txt") {
		t.Fatalf("unexpected attachment result after re-grant: %+v", att)
	}
}

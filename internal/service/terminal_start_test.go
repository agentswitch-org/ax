//go:build darwin || linux

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/creack/pty"
)

func TestTerminalStartRefusesCompetingResume(t *testing.T) {
	cfg, dir := managedFixture(t)
	ctx := t.Context()
	const id = "20000000-0000-4000-8000-000000000007"
	row := session.Session{Details: session.Details{ID: id, Dir: dir, Harness: "fixture"}, Format: "fixture"}
	var toggled int
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
		SetPermissions: func(context.Context, config.Config, mux.Multiplexer, session.Session, string) error {
			toggled++
			return nil
		},
	})
	var plans []TerminalPlan
	for _, yolo := range []bool{false, true} {
		p, err := s.PlanSessionTerminal(ctx, id, TerminalOptions{Resume: true, Yolo: yolo})
		if err != nil {
			t.Fatal(err)
		}
		plans = append(plans, p)
	}
	if err := s.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); err != nil {
		t.Fatal(err)
	}
	owner, ok := broker.Lookup(id)
	if !ok {
		t.Fatal("ordinary resume did not start")
	}
	defer broker.Stop(context.Background(), id, owner.RunID)
	for _, p := range plans {
		if ready, err := s.FinalizeSessionTerminal(ctx, p); !errors.Is(err, ErrRunChanged) || ready.RunID != "" || toggled != 0 {
			t.Fatalf("competing start: %+v %v, permissions=%d", ready, err, toggled)
		}
		if _, err := s.PlanSessionTerminal(ctx, id, p.Options); err == nil {
			t.Fatal("live Session accepted a stopped resume")
		}
	}
	if err := s.Resume(ctx, ResumeOptions{ID: id, NoFocus: true, Yolo: true}); err != nil || toggled != 1 {
		t.Fatalf("ordinary Resume: %v, permissions=%d", err, toggled)
	}
	if _, err := awaitTerminalStart(ctx, id, "another-invocation"); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("selected same-ID owner: %v", err)
	}
}

// Run only a synthetic command in a private PTY; no mux server is involved.
type terminalFixtureMux struct {
	*fakeMux
	t *testing.T
}

func (m *terminalFixtureMux) Open(dir, title, command, id, target string, focus bool) error {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Dir = dir
	f, err := pty.Start(cmd)
	if err != nil {
		return err
	}
	m.t.Cleanup(func() { f.Close(); _ = cmd.Wait() })
	m.inv.Panes = []mux.Pane{{ID: "%1", Tag: id, Cmd: "ax", PID: cmd.Process.Pid, Location: mux.Location{Instance: "fixture", SessionID: "$1", WindowID: "@1"}}}
	return nil
}

func TestTerminalStartMuxBindsFirstInvocation(t *testing.T) {
	cfg, dir := managedFixture(t)
	ctx := t.Context()
	const id = "20000000-0000-4000-8000-000000000008"
	row := session.Session{Details: session.Details{ID: id, Dir: dir, Harness: "fixture"}, Format: "fixture"}
	s := New(Options{Mux: &terminalFixtureMux{&fakeMux{active: true}, t}, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	p, err := s.PlanSessionTerminal(ctx, id, TerminalOptions{Resume: true})
	if err != nil {
		t.Fatal(err)
	}
	ready, err := s.FinalizeSessionTerminal(ctx, p)
	info, ok := broker.Lookup(id)
	if ok {
		defer broker.Stop(context.Background(), id, info.RunID)
	}
	if err != nil || !ok || !info.InitialLaunch || ready.RunID != info.RunID {
		t.Fatalf("mux start: %+v, %+v, %v", ready, info, err)
	}
	if err := broker.Stop(ctx, id, info.RunID); err != nil {
		t.Fatal(err)
	}
	replay, err := broker.Start(ctx, broker.Spec{ID: id, LaunchKey: info.LaunchKey, Harness: "fixture", Dir: dir, Argv: []string{"/bin/cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), id, replay.RunID)
	if _, err := awaitTerminalStart(ctx, id, info.LaunchKey); !errors.Is(err, ErrRunChanged) {
		t.Fatalf("joined replay: %v", err)
	}
	if client, err := ready.openManaged(ctx, 80, 24); err == nil {
		client.Close()
		t.Fatal("stale plan opened replacement")
	}
}

func TestTerminalStartPeersRequireOwnerReceipt(t *testing.T) {
	for _, transport := range []string{"ssh", "relay"} {
		for _, outcome := range []string{"started", "competed", "replaced", "legacy", "empty"} {
			t.Run(transport+"/"+outcome, func(t *testing.T) {
				cfg, dir := managedFixture(t)
				ctx := t.Context()
				const id = "20000000-0000-4000-8000-000000000009"
				row := session.Session{Details: session.Details{ID: id, Dir: dir, Harness: "fixture"}, Format: "fixture"}
				owner := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }, SetPermissions: func(context.Context, config.Config, mux.Multiplexer, session.Session, string) error {
					t.Error("modified competing owner")
					return nil
				}})
				defer func() {
					if info, ok := broker.Lookup(id); ok {
						_ = broker.Stop(context.Background(), id, info.RunID)
					}
				}()
				h := config.Host{Name: "peer", Transport: "ssh fixture"}
				gc := config.Config{Mux: "none", NodeID: "gateway"}
				if transport == "ssh" {
					gc.Hosts = []config.Host{h}
				}
				report := func() wire.Report {
					ws := wire.Session{Details: row.Details}
					if info, ok := broker.Lookup(id); ok {
						ws.Managed = true
						ws.State = state.Live
						ws.ManagedRunID = info.RunID
					}
					if outcome == "replaced" && ws.Managed {
						ws.ManagedRunID = "replacement"
					}
					return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "peer-node", Sessions: []wire.Session{ws}}
				}
				gw := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return gc, nil }, IndexSessions: func(config.Config) []session.Session { return nil }, FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return report(), nil }})
				var calls atomic.Int32
				start := func(payload []byte) ([]byte, error) {
					calls.Add(1)
					if outcome == "legacy" {
						return nil, errors.New("unknown operation")
					}
					if outcome == "empty" {
						return []byte(`{}`), nil
					}
					var out bytes.Buffer
					err := owner.ServeTerminalStart(ctx, bytes.NewReader(payload), &out)
					return out.Bytes(), err
				}
				if transport == "ssh" {
					if !gw.refreshPeerNow(ctx, h) {
						t.Fatal("missing stopped report")
					}
					remoteHostExecMu.Lock()
					prior := remoteHostExecStdin
					remoteHostExecStdin = func(_ context.Context, argv []string, data []byte) ([]byte, error) {
						if !strings.HasSuffix(argv[len(argv)-1], "'serve' '--start-terminal'") {
							t.Fatalf("unexpected SSH verb: %v", argv)
						}
						return start(data)
					}
					remoteHostExecMu.Unlock()
					defer func() { remoteHostExecMu.Lock(); remoteHostExecStdin = prior; remoteHostExecMu.Unlock() }()
					defer setRemoteHostExec(func(context.Context, []string) ([]byte, error) {
						t.Error("unsafe SSH fallback")
						return nil, ErrInvalidInput
					})()
				} else {
					conn := pipeRelayConn(t, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
						if method == peerlink.MethodReport {
							return report(), nil
						}
						if method != peerlink.MethodStartTerminal {
							t.Errorf("unexpected method: %s", method)
							return nil, ErrInvalidInput
						}
						data, err := start(payload)
						return json.RawMessage(data), err
					})
					unregister, err := gw.ActivateRelayPeer("peer", "peer-node", true, conn, wire.Capability{})
					if err != nil {
						t.Fatal(err)
					}
					defer unregister()
					gw.ApplyRelayReport("peer", conn, report())
				}
				p, err := gw.PlanSessionTerminal(ctx, "peer/"+id, TerminalOptions{Resume: true, Yolo: outcome == "competed"})
				if err != nil {
					t.Fatal(err)
				}
				if outcome == "competed" {
					if err := owner.Resume(ctx, ResumeOptions{ID: id, NoFocus: true}); err != nil {
						t.Fatal(err)
					}
				}
				ready, err := gw.FinalizeSessionTerminal(ctx, p)
				if calls.Load() != 1 || (err == nil) != (outcome == "started") {
					t.Fatalf("calls=%d ready=%+v err=%v", calls.Load(), ready, err)
				}
				if err == nil {
					if info, ok := broker.Lookup(id); !ok || ready.RunID != info.RunID || ready.SessionID != "peer/"+id {
						t.Fatalf("unbound plan: %+v", ready)
					}
				}
			})
		}
	}
}

func TestManagedLaunchNativeWorkspace(t *testing.T) {
	for _, withMux := range []bool{false, true} {
		t.Run("mux="+strconv.FormatBool(withMux), func(t *testing.T) {
			cfg, dir := managedFixture(t)
			cfg.Harnesses = []config.Harness{{Name: "opencode", Format: "opencode", LaunchArgv: []string{"/bin/cat"}}}
			ctx := t.Context()
			var m mux.Multiplexer = mux.New("none")
			if withMux {
				m = &terminalFixtureMux{&fakeMux{active: true}, t}
			}
			s := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return session.RefreshManaged(nil) }})
			res, err := s.Launch(ctx, LaunchOptions{Dir: dir, Harness: "opencode"})
			if err != nil || res.ManagedLaunchID != res.ID {
				t.Fatalf("launch: %+v %v", res, err)
			}
			deadline := time.Now().Add(3 * time.Second)
			info, ok := broker.Lookup(res.ID)
			for !ok && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
				info, ok = broker.Lookup(res.ID)
			}
			if !ok {
				t.Fatal("no provisional owner")
			}
			defer func() {
				for _, run := range broker.List() {
					if run.RunID == info.RunID {
						_ = broker.Stop(context.Background(), run.ID, run.RunID)
					}
				}
			}()
			axdir.State("opencode-tui")
			path := axdir.StatePath("opencode-tui", strconv.Itoa(info.PID))
			for i, id := range []string{"ses_first", "ses_second", "ses_first"} {
				if err := axdir.WriteFileAtomic(path, []byte(id), 0600); err != nil {
					t.Fatal(err)
				}
				current, ok := broker.Lookup(id)
				if !ok || current.RunID != info.RunID {
					t.Fatalf("missing native report %s: %+v", id, current)
				}
				_, _, resolved, readErr := s.ReadRecentTurns(ctx, res.ID, TurnOptions{})
				layout, layoutErr := s.SessionTargetLayout(ctx, res.ID)
				if i > 0 {
					if readErr == nil || layoutErr == nil || current.InitialLaunch {
						t.Fatalf("followed /new: %+v %s %v %v", current, resolved, readErr, layoutErr)
					}
					continue
				}
				if readErr != nil || resolved != id || layoutErr != nil || !layout.Managed || layout.Panes[0].SessionID != id || layout.Panes[0].Session.ManagedRunID != info.RunID {
					t.Fatalf("handoff: %s %v %+v %v", resolved, readErr, layout, layoutErr)
				}
				if s.CanonicalSessionKey(res.ID) != res.ID {
					t.Fatal("installed a control alias")
				}
				if _, err := s.Inspect(ctx, res.ID, InspectOptions{}); err == nil {
					t.Fatal("inspected via launch handle")
				}
				if _, err := s.PlanSessionTerminal(ctx, res.ID, TerminalOptions{RunID: info.RunID}); err == nil {
					t.Fatal("attached via alias")
				}
				if err := s.Send(ctx, SendOptions{ID: res.ID, RunID: info.RunID, Text: "wrong"}); err == nil {
					t.Fatal("sent via alias")
				}
				if ready, err := s.PlanSessionTerminal(ctx, id, TerminalOptions{RunID: info.RunID}); err != nil || ready.RunID != info.RunID {
					t.Fatalf("native PTY: %+v %v", ready, err)
				}
			}
		})
	}
}

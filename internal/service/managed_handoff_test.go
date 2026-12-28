package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestManagedWorkspacePeerHandoff(t *testing.T) {
	const launch = "10000000-0000-4000-8000-000000000030"
	const key = "peer/" + launch
	for _, transport := range []string{"ssh", "relay"} {
		for _, harness := range []string{"codex", "opencode", "agy"} {
			t.Run(transport+"/"+harness, func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				ctx := t.Context()
				h := config.Host{Name: "peer", Transport: "ssh fixture"}
				cfg := config.Config{NodeID: "gateway", Mux: "none"}
				if transport == "ssh" {
					cfg.Hosts = []config.Host{h}
				}
				row := wire.Session{Details: session.Details{ID: "ses_first", Harness: harness}, Managed: true, ManagedLaunchID: launch, Runtime: state.Runtime{State: state.Live, ManagedRunID: "original"}}
				rep := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "peer-node", Sessions: []wire.Session{row}}
				s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session { return nil }, FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return rep, nil }})
				var conn *peerlink.Conn
				if transport == "relay" {
					conn = pipeRelayConn(t, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
						if method == peerlink.MethodReport {
							return rep, nil
						}
						var req peerlink.TurnsReq
						if method != peerlink.MethodTurns || json.Unmarshal(payload, &req) != nil || req.SessionID != row.ID {
							return nil, fmt.Errorf("unexpected relay action %s: %s", method, payload)
						}
						return peerlink.TurnsRes{Turns: []session.Turn{{Role: "assistant", Text: "first reply"}}}, nil
					})
					unregister, err := s.ActivateRelayPeer(h.Name, rep.NodeID, true, conn, wire.Capability{})
					if err != nil {
						t.Fatal(err)
					}
					defer unregister()
					s.recordLaunchedPeerSession(h.Name, LaunchResult{ID: launch, Harness: harness, ManagedLaunchID: launch}, transport, conn, "")
					s.ApplyRelayReport(h.Name, conn, rep)
				} else {
					defer setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
						if !strings.Contains(strings.Join(argv, " "), "'read' 'ses_first'") {
							return nil, fmt.Errorf("unexpected SSH action %v", argv)
						}
						return []byte(`{"id":"ses_first","turns":[{"role":"assistant","text":"first reply"}]}`), nil
					})()
					s.recordLaunchedPeerSession(h.Name, LaunchResult{ID: launch, Harness: harness, ManagedLaunchID: launch}, transport, nil, sshTargetKey(h))
					s.refreshPeerAsync(h)
				}
				layout, err := s.SessionTargetLayout(ctx, key)
				if err != nil || !layout.Managed || layout.Panes[0].SessionID != "peer/ses_first" || layout.Panes[0].Session.ManagedRunID != "original" {
					t.Fatalf("layout %+v: %v", layout, err)
				}
				turns, _, resolved, err := s.ReadRecentTurns(ctx, key, TurnOptions{})
				if err != nil || resolved != "peer/ses_first" || len(turns) != 1 || turns[0].Text != "first reply" {
					t.Fatalf("history %v for %s: %v", turns, resolved, err)
				}
				if s.CanonicalSessionKey(key) != key {
					t.Fatal("cached managed alias")
				}
				if _, err := s.Inspect(ctx, key, InspectOptions{}); err == nil {
					t.Fatal("inspected a managed alias")
				}
				if _, err := s.PlanSessionTerminal(ctx, key, TerminalOptions{RunID: "original"}); err == nil {
					t.Fatal("attached via alias")
				}
				if _, err := s.PlanSessionTerminal(ctx, resolved, TerminalOptions{RunID: "original"}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestRunControlNeverFallsBackToUnmanagedPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	row := session.Session{Details: session.Details{ID: "saved", Harness: "claude"}}
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Panes: []mux.Pane{{ID: "%1", Cmd: "claude", SessionID: row.ID}}}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} },
		SetPermissions: func(context.Context, config.Config, mux.Multiplexer, session.Session, string) error {
			t.Fatal("reached the unmanaged permission path")
			return nil
		},
	})
	run := "previous"
	for _, id := range []string{row.ID, "save", "absent"} {
		if err := svc.ControlRun(t.Context(), RunControl{SessionID: id, RunID: run, Action: "stop"}); !errors.Is(err, ErrRunChanged) || len(m.closed) != 0 {
			t.Fatalf("unmanaged stop %q: %v closed=%v", id, err, m.closed)
		}
		if err := svc.SetPermissionsForRun(t.Context(), id, "on", &run); !errors.Is(err, ErrRunChanged) {
			t.Fatalf("unmanaged permissions %q: %v", id, err)
		}
	}
}

func TestRunControlMixedPeers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{NodeID: "gateway", Mux: "none", Hosts: []config.Host{{Name: "ssh", Transport: "ssh example"}}}
	svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return feedReport("ssh-node", "first"), nil },
	})
	defer setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		t.Errorf("legacy command: %q", argv)
		return nil, errors.New("unexpected command")
	})()
	received := make(chan RunControl, 8)
	record := func(payload []byte) {
		var req RunControl
		if err := json.Unmarshal(payload, &req); err != nil {
			t.Error(err)
		}
		received <- req
	}
	for _, host := range []string{"old", "current"} {
		attachFeedPeer(t, svc, host, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
			if method == peerlink.MethodReport {
				return feedReport(host+"-node", "first"), nil
			}
			if method != peerlink.MethodControlRun {
				t.Errorf("unpinned relay method: %s", method)
			}
			record(payload)
			if host == "old" {
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "unknown rpc method"}
			}
			return nil, nil
		})
	}
	remoteHostExecMu.Lock()
	prev := remoteHostExecStdin
	remoteHostExecStdin = func(_ context.Context, argv []string, data []byte) ([]byte, error) {
		if !strings.HasSuffix(argv[len(argv)-1], "'serve' '--run-control'") {
			t.Errorf("unsafe SSH invocation: %q", argv)
		}
		record(data)
		if strings.Contains(string(data), `"run_id":"old"`) {
			return nil, errors.New("unknown argument --run-control")
		}
		return []byte("first"), nil
	}
	remoteHostExecMu.Unlock()
	defer func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prev
		remoteHostExecMu.Unlock()
	}()
	defer svc.peers.refreshes.Wait()
	for _, tc := range []struct{ host, run string }{{"old", "old"}, {"current", "first"}, {"ssh", "old"}, {"ssh", "first"}} {
		key := tc.host + "/same"
		for _, action := range []string{"stop", "permissions"} {
			want := RunControl{SessionID: "same", Action: action, RunID: tc.run}
			var err error
			if action == "permissions" {
				want.Mode = "off"
				err = svc.SetPermissionsForRun(t.Context(), key, want.Mode, &tc.run)
			} else {
				err = svc.ControlRun(t.Context(), RunControl{SessionID: key, RunID: tc.run, Action: action})
			}
			if (err != nil) != (tc.run == "old") || len(received) != 1 {
				t.Fatalf("%s %s: %v, calls=%d", key, action, err, len(received))
			}
			if got := <-received; got != want {
				t.Fatalf("%s: got %+v, want %+v", key, got, want)
			}
		}
	}
}

func TestInvalidatePeerWaitsForAsyncHostHistoryWrites(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sshHost := config.Host{Name: "ssh", Transport: "ssh example"}
	cfg := config.Config{NodeID: "gateway", Mux: "none", Hosts: []config.Host{sshHost}}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		FetchPeer:  func(context.Context, config.Host) (wire.Report, error) { return feedReport("ssh-node", "first"), nil },
	})
	conn := pipeRelayConn(t, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method != peerlink.MethodReport {
			t.Errorf("unexpected relay method: %s", method)
			return nil, errors.New("unexpected method")
		}
		return feedReport("relay-node", "first"), nil
	})
	unregister, err := svc.ActivateRelayPeer("relay", "relay-node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unregister)

	svc.invalidatePeer(cfg, "ssh")
	svc.invalidatePeer(cfg, "relay")
	svc.peers.refreshes.Wait()

	hist, err := readHostHistory()
	if err != nil {
		t.Fatalf("readHostHistory: %v", err)
	}
	for _, node := range []string{"ssh-node", "relay-node"} {
		if _, ok := hist.Machines[hostMachineKey(node)]; !ok {
			t.Fatalf("missing host-history entry for %s: %+v", node, hist.Machines)
		}
	}
}

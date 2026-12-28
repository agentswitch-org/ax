package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

func newTestRelayConn(t *testing.T, onRPC peerlink.RPCHandler) *peerlink.Conn {
	t.Helper()
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		pc := peerlink.NewConn(ws, peerlink.Handlers{OnRPC: onRPC})
		_ = pc.Run(r.Context())
	}))
	t.Cleanup(peerSrv.Close)

	wsURL := "ws" + strings.TrimPrefix(peerSrv.URL, "http")
	wsConn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial fake relay peer: %v", err)
	}
	relayConn := peerlink.NewConn(wsConn, peerlink.Handlers{})
	relayCtx, cancelRelay := context.WithCancel(t.Context())
	relayDone := make(chan struct{})
	go func() {
		defer close(relayDone)
		_ = relayConn.Run(relayCtx)
	}()
	t.Cleanup(func() {
		cancelRelay()
		_ = relayConn.Close()
		<-relayDone
	})
	return relayConn
}

func TestSSHSendLifecycleScopeAlignment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	sshHost := config.Host{Name: "box", Transport: "ssh box", Shell: "posix"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:local",
			Complete: true,
			Panes: []mux.Pane{{
				ID:        "%1",
				Locator:   "work:1.0",
				Cmd:       "claude",
				Tag:       "local-s1",
				SessionID: "local-s1",
				Agent:     "claude",
				Location:  mux.Location{Instance: "tmux:local", SessionID: "$1", WindowID: "@1"},
			}},
		},
	}
	fm.inv.LiveSessions = map[string]mux.Pane{"local-s1": fm.inv.Panes[0]}

	var (
		mu       sync.Mutex
		sshCalls [][]string
	)
	restoreExec := setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		mu.Lock()
		sshCalls = append(sshCalls, append([]string(nil), argv...))
		mu.Unlock()
		return nil, nil
	})
	defer restoreExec()
	resetSSHCalls := func() {
		mu.Lock()
		sshCalls = nil
		mu.Unlock()
	}
	countSSHCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sshCalls)
	}

	svc := New(Options{
		Mux: fm,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{sshHost}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "local-s1", Harness: "claude"}}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "box-node-1",
				Sessions: []wire.Session{{
					Details: session.Details{ID: "s1", Harness: "claude"},
					Runtime: state.Runtime{State: state.Live},
				}},
			}, nil
		},
	})
	defer svc.peers.refreshes.Wait()

	// Seed a live relay peer so we can verify relay Send without ResumeIfStopped stays allowed.
	var (
		relayMu  sync.Mutex
		relayReq peerlink.SendReq
		relayHit bool
	)
	relayConn := newTestRelayConn(t, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
		if method == peerlink.MethodSend {
			var sr peerlink.SendReq
			if err := json.Unmarshal(payload, &sr); err != nil {
				return nil, err
			}
			relayMu.Lock()
			relayReq = sr
			relayHit = true
			relayMu.Unlock()
			return map[string]any{"ok": true}, nil
		}
		return nil, errors.New("unsupported")
	})
	unreg, err := svc.ActivateRelayPeer("rpeer", "rpeer-node", true, relayConn, wire.Capability{})
	if err != nil {
		t.Fatalf("ActivateRelayPeer: %v", err)
	}
	defer unreg()
	svc.ApplyRelayReport("rpeer", relayConn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Sessions: []wire.Session{{
			Details: session.Details{ID: "rs1", Harness: "claude"},
			Runtime: state.Runtime{State: state.Live},
		}},
	})

	interactOnly, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract}, false)
	interactRemote, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract, ScopeRemoteWrite}, false)
	interactRemoteLifecycle, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract, ScopeRemoteWrite, ScopeSessionLifecycle}, false)

	// Authorized live sends never imply consent to resume a stopped peer.
	const reqID = "00000000-0000-4000-8000-000000000101"
	for _, tc := range []struct {
		name string
		opts SendOptions
	}{
		{"plain submit", SendOptions{ID: "box/s1", Text: "hello", Enter: true, RequestID: reqID}},
		{"leading space slash submit", SendOptions{ID: "box/s1", Text: " /status", Enter: true}},
		{"whitespace submit", SendOptions{ID: "box/s1", Text: "   ", Enter: true}},
	} {
		resetSSHCalls()
		if err := svc.Send(WithCapabilities(t.Context(), interactRemote), tc.opts); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		mu.Lock()
		marked := len(sshCalls) == 1 && strings.Contains(strings.Join(sshCalls[0], " "), "'send' '--no-resume' 's1'")
		mu.Unlock()
		if !marked {
			t.Fatalf("%s lost its live-only restriction", tc.name)
		}
	}
	resetSSHCalls()
	resume := SendOptions{ID: "box/s1", Text: "hello", Enter: true, ResumeIfStopped: true}
	if err := svc.Send(WithCapabilities(t.Context(), interactRemote), resume); !errors.Is(err, ErrForbidden) || countSSHCalls() != 0 {
		t.Fatalf("unauthorized resume: %v", err)
	}

	// Explicit resume with lifecycle is allowed.
	resetSSHCalls()
	if replayed, err := svc.SendWithReceipt(WithCapabilities(t.Context(), interactRemoteLifecycle), SendOptions{
		ID: "box/s1", Text: "hello", Enter: true, ResumeIfStopped: true,
	}); err != nil || replayed {
		t.Fatalf("SSH submit with lifecycle = (replayed=%v, err=%v), want (false, nil)", replayed, err)
	}
	if got := countSSHCalls(); got != 1 {
		t.Fatalf("SSH submit with lifecycle executed %d SSH commands, want 1", got)
	}

	// 2. Non-resuming SSH sends stay allowed with session:interact + remote:write only.
	for _, tc := range []struct {
		name string
		opts SendOptions
	}{
		{"interrupt only", SendOptions{ID: "box/s1", Interrupt: true}},
		{"interrupt with text", SendOptions{ID: "box/s1", Text: "hello", Enter: true, Interrupt: true}},
		{"no-enter draft", SendOptions{ID: "box/s1", Text: "draft", Enter: false}},
		{"empty enter", SendOptions{ID: "box/s1", Text: "", Enter: true}},
		{"slash command", SendOptions{ID: "box/s1", Text: "/status", Enter: true}},
	} {
		resetSSHCalls()
		if err := svc.Send(WithCapabilities(t.Context(), interactRemote), tc.opts); err != nil {
			t.Fatalf("%s with interact+remote failed: %v", tc.name, err)
		}
		if got := countSSHCalls(); got != 1 {
			t.Fatalf("%s executed %d SSH commands, want 1", tc.name, got)
		}
	}

	// 3. Unscoped CLI / direct context stays allowed for SSH submit.
	resetSSHCalls()
	if err := svc.Send(t.Context(), SendOptions{ID: "box/s1", Text: "from cli", Enter: true}); err != nil {
		t.Fatalf("unscoped SSH submit failed: %v", err)
	}
	if got := countSSHCalls(); got != 1 {
		t.Fatalf("unscoped SSH submit executed %d SSH commands, want 1", got)
	}

	// 4. Relay submit without ResumeIfStopped stays allowed with interact+remote (no lifecycle).
	if err := svc.Send(WithCapabilities(t.Context(), interactRemote), SendOptions{ID: "rpeer/rs1", Text: "via relay", Enter: true}); err != nil {
		t.Fatalf("relay submit without lifecycle failed: %v", err)
	}
	relayMu.Lock()
	gotHit, gotReq := relayHit, relayReq
	relayMu.Unlock()
	if !gotHit || gotReq.SessionID != "rs1" || gotReq.Text != "via relay" || gotReq.ResumeIfStopped {
		t.Fatalf("unexpected relay send request: hit=%v req=%+v", gotHit, gotReq)
	}

	// 5. Local live submit without ResumeIfStopped stays allowed with interact-only.
	if err := svc.Send(WithCapabilities(t.Context(), interactOnly), SendOptions{ID: "local-s1", Text: "local msg", Enter: true}); err != nil {
		t.Fatalf("local submit with interact-only failed: %v", err)
	}
}

func TestTerminalLifecycleScopeAlignment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	sshHost := config.Host{Name: "box", Transport: "ssh box", Shell: "posix"}
	loc := mux.Location{Instance: "tmux:remote", SessionID: "$1", WindowID: "@1"}

	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			cfg.Hosts = []config.Host{sshHost}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "box-node-1",
				Capability:    &wire.Capability{StageDraft: true},
				Sessions: []wire.Session{
					{
						Details:      session.Details{ID: "unmanaged", Harness: "claude"},
						Runtime:      state.Runtime{State: state.Live},
						LocationKeys: []string{loc.Key()},
					},
					{
						Details: session.Details{ID: "managed", Harness: "claude"},
						Managed: true,
						Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-ssh-1"},
					},
				},
				Locations: []wire.Location{{
					Instance:  loc.Instance,
					SessionID: loc.SessionID,
					WindowID:  loc.WindowID,
					Agents:    []string{"unmanaged"},
				}},
			}, nil
		},
	})
	defer svc.peers.refreshes.Wait()

	// Seed peer snapshot cache for SSH host.
	if !svc.refreshPeerNow(t.Context(), sshHost) {
		t.Fatal("failed to seed SSH peer snapshot")
	}
	svc.peers.mu.Lock()
	if e := svc.peers.entries["box"]; e != nil {
		e.nextRefresh = time.Now().Add(time.Hour)
	}
	svc.peers.mu.Unlock()

	// Seed relay peer with both unmanaged and managed live sessions.
	relayReport := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "rpeer-node",
		Capability:    &wire.Capability{StageDraft: true},
		Sessions: []wire.Session{
			{
				Details:      session.Details{ID: "unmanaged", Harness: "claude"},
				Runtime:      state.Runtime{State: state.Live},
				LocationKeys: []string{loc.Key()},
			},
			{
				Details: session.Details{ID: "managed", Harness: "claude"},
				Managed: true,
				Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-relay-1"},
			},
		},
		Locations: []wire.Location{{
			Instance:  loc.Instance,
			SessionID: loc.SessionID,
			WindowID:  loc.WindowID,
			Agents:    []string{"unmanaged"},
		}},
	}
	relayConn := newTestRelayConn(t, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
		if method == peerlink.MethodReport {
			return relayReport, nil
		}
		return nil, errors.New("unsupported")
	})
	unreg, err := svc.ActivateRelayPeer("rpeer", "rpeer-node", true, relayConn, wire.Capability{StageDraft: true})
	if err != nil {
		t.Fatalf("ActivateRelayPeer: %v", err)
	}
	defer unreg()
	svc.ApplyRelayReport("rpeer", relayConn, relayReport)

	interactRemote, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract, ScopeRemoteWrite}, false)
	interactRemoteLifecycle, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract, ScopeRemoteWrite, ScopeSessionLifecycle}, false)
	ctxNoLifecycle := WithCapabilities(t.Context(), interactRemote)
	ctxWithLifecycle := WithCapabilities(t.Context(), interactRemoteLifecycle)

	// 1. Unmanaged remote SSH terminal is launch-capable (`ax attach`) even with AttachOnly=true.
	for _, opts := range []TerminalOptions{{}, {AttachOnly: true}} {
		if _, err := svc.PlanSessionTerminal(ctxNoLifecycle, "box/unmanaged", opts); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), ScopeSessionLifecycle) {
			t.Fatalf("PlanSessionTerminal(box/unmanaged, %+v) without lifecycle = %v, want ErrForbidden mentioning %s", opts, err, ScopeSessionLifecycle)
		}
	}
	sshPlan, err := svc.PlanSessionTerminal(ctxWithLifecycle, "box/unmanaged", TerminalOptions{AttachOnly: true})
	if err != nil || sshPlan.Mode != "remote-ssh" || sshPlan.RunID != "" || !sshPlan.RequiresLifecycleScope() {
		t.Fatalf("PlanSessionTerminal(box/unmanaged) with lifecycle = (%+v, %v)", sshPlan, err)
	}
	// FinalizeSessionTerminal also rejects unmanaged remote-ssh when lifecycle is absent.
	if _, err := svc.FinalizeSessionTerminal(ctxNoLifecycle, sshPlan); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), ScopeSessionLifecycle) {
		t.Fatalf("FinalizeSessionTerminal(box/unmanaged) without lifecycle = %v, want ErrForbidden mentioning %s", err, ScopeSessionLifecycle)
	}
	if _, err := svc.FinalizeSessionTerminal(ctxWithLifecycle, sshPlan); err != nil {
		t.Fatalf("FinalizeSessionTerminal(box/unmanaged) with lifecycle failed: %v", err)
	}

	// 2. Managed remote SSH terminal (`__ax_terminal` pinned to RunID) stays allowed without lifecycle.
	managedSSHPlan, err := svc.PlanSessionTerminal(ctxNoLifecycle, "box/managed", TerminalOptions{RunID: "run-ssh-1"})
	if err != nil || managedSSHPlan.Mode != "remote-ssh" || managedSSHPlan.RunID != "run-ssh-1" || managedSSHPlan.RequiresLifecycleScope() {
		t.Fatalf("PlanSessionTerminal(box/managed) without lifecycle = (%+v, %v)", managedSSHPlan, err)
	}
	if _, err := svc.FinalizeSessionTerminal(ctxNoLifecycle, managedSSHPlan); err != nil {
		t.Fatalf("FinalizeSessionTerminal(box/managed) without lifecycle failed: %v", err)
	}

	// 3. Relay terminal: unmanaged without AttachOnly needs lifecycle; AttachOnly and managed stay allowed.
	if _, err := svc.PlanSessionTerminal(ctxNoLifecycle, "rpeer/unmanaged", TerminalOptions{}); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), ScopeSessionLifecycle) {
		t.Fatalf("PlanSessionTerminal(rpeer/unmanaged, !AttachOnly) without lifecycle = %v, want ErrForbidden mentioning %s", err, ScopeSessionLifecycle)
	}
	relayAttachPlan, err := svc.PlanSessionTerminal(ctxNoLifecycle, "rpeer/unmanaged", TerminalOptions{AttachOnly: true})
	if err != nil || relayAttachPlan.Mode != "relay-pty" || relayAttachPlan.RequiresLifecycleScope() {
		t.Fatalf("PlanSessionTerminal(rpeer/unmanaged, AttachOnly) without lifecycle = (%+v, %v)", relayAttachPlan, err)
	}
	relayManagedPlan, err := svc.PlanSessionTerminal(ctxNoLifecycle, "rpeer/managed", TerminalOptions{RunID: "run-relay-1"})
	if err != nil || relayManagedPlan.Mode != "relay-pty" || relayManagedPlan.RunID != "run-relay-1" || relayManagedPlan.RequiresLifecycleScope() {
		t.Fatalf("PlanSessionTerminal(rpeer/managed) without lifecycle = (%+v, %v)", relayManagedPlan, err)
	}
	relayLaunchPlan, err := svc.PlanSessionTerminal(ctxWithLifecycle, "rpeer/unmanaged", TerminalOptions{})
	if err != nil || !relayLaunchPlan.RequiresLifecycleScope() {
		t.Fatalf("PlanSessionTerminal(rpeer/unmanaged) with lifecycle = (%+v, %v)", relayLaunchPlan, err)
	}
	if _, err := svc.OpenRelayPTY(ctxNoLifecycle, relayLaunchPlan, 80, 24); !errors.Is(err, ErrForbidden) || !strings.Contains(err.Error(), ScopeSessionLifecycle) {
		t.Fatalf("OpenRelayPTY(launch-capable) without lifecycle = %v, want ErrForbidden mentioning %s", err, ScopeSessionLifecycle)
	}

	// 4. Inspect aligns advertised Send and Terminal capabilities with caller scopes.
	inspOpts := InspectOptions{Terminal: true, RelayTerminal: true, Stage: true}
	sshUnmanagedNoLC, err := svc.Inspect(ctxNoLifecycle, "box/unmanaged", inspOpts)
	if err != nil {
		t.Fatalf("Inspect(box/unmanaged, no lifecycle): %v", err)
	}
	if !sshUnmanagedNoLC.Capabilities.Send || sshUnmanagedNoLC.Capabilities.Terminal || !sshUnmanagedNoLC.Capabilities.Interrupt {
		t.Fatalf("Inspect(box/unmanaged, no lifecycle) caps = %+v, want Send=true Terminal=false Interrupt=true", sshUnmanagedNoLC.Capabilities)
	}

	sshManagedNoLC, err := svc.Inspect(ctxNoLifecycle, "box/managed", inspOpts)
	if err != nil {
		t.Fatalf("Inspect(box/managed, no lifecycle): %v", err)
	}
	if !sshManagedNoLC.Capabilities.Send || !sshManagedNoLC.Capabilities.Terminal || !sshManagedNoLC.Capabilities.Interrupt || !sshManagedNoLC.Capabilities.Stage {
		t.Fatalf("Inspect(box/managed, no lifecycle) caps = %+v, want Send=true Terminal=true Interrupt=true Stage=true", sshManagedNoLC.Capabilities)
	}

	sshUnmanagedWithLC, err := svc.Inspect(ctxWithLifecycle, "box/unmanaged", inspOpts)
	if err != nil {
		t.Fatalf("Inspect(box/unmanaged, with lifecycle): %v", err)
	}
	if !sshUnmanagedWithLC.Capabilities.Send || !sshUnmanagedWithLC.Capabilities.Terminal {
		t.Fatalf("Inspect(box/unmanaged, with lifecycle) caps = %+v, want Send=true Terminal=true", sshUnmanagedWithLC.Capabilities)
	}

	relayNoLC, err := svc.Inspect(ctxNoLifecycle, "rpeer/unmanaged", inspOpts)
	if err != nil {
		t.Fatalf("Inspect(rpeer/unmanaged, no lifecycle): %v", err)
	}
	if !relayNoLC.Capabilities.Send || !relayNoLC.Capabilities.Terminal {
		t.Fatalf("Inspect(rpeer/unmanaged, no lifecycle) caps = %+v, want Send=true Terminal=true", relayNoLC.Capabilities)
	}
}

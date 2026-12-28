package relayagent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

func TestHandleRPCPeerPolicyEnforcementMatrix(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	var policyPtr atomic.Pointer[config.PeerPolicyConfig]
	policyPtr.Store(&config.PeerPolicyConfig{ReadOnly: true})

	svc := service.New(service.Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "agent-policy-node"
			cfg.Mux = "none"
			cfg.PeerPolicy = *policyPtr.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	a, err := New(Options{
		ServerURL: "http://127.0.0.1:7742",
		Token:     "test-token",
		Service:   svc,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx := t.Context()
	expectForbidden := func(method, payload string) {
		t.Helper()
		_, err := a.handleRPC(ctx, method, json.RawMessage(payload))
		var re *peerlink.RPCError
		if !errors.As(err, &re) || re.Code != peerlink.ErrCodeForbidden {
			t.Fatalf("%s(%s): got %v, want RPCError{Code: %q}", method, payload, err, peerlink.ErrCodeForbidden)
		}
	}

	// Under read_only = true, ALL write RPC methods return ErrCodeForbidden.
	writeCases := []struct {
		method  string
		payload string
	}{
		{peerlink.MethodSetMeta, `{"session_id":"s1"}`},
		{peerlink.MethodSend, `{"session_id":"s1","text":"hi"}`},
		{peerlink.MethodStageDraft, `{"id":"s1","run_id":"r1","text":"hi"}`},
		{peerlink.MethodSetPermissions, `{"session_id":"s1","mode":"on"}`},
		{peerlink.MethodControlRun, `{"session_id":"s1","run_id":"r1","action":"stop"}`},
		{peerlink.MethodLaunch, `{"harness":"claude","dir":"."}`},
		{peerlink.MethodResume, `{"session_id":"s1"}`},
		{peerlink.MethodStartTerminal, `{"session_id":"s1"}`},
		{peerlink.MethodKill, `{"session_id":"s1"}`},
		{peerlink.MethodForkLocal, `{"session_id":"s1"}`},
		{peerlink.MethodImportIR, `{"harness":"claude"}`},
		{peerlink.MethodImportIRBegin, `{"size":10}`},
		{peerlink.MethodImportIRChunk, `{"transfer_id":"x","data":"YQ=="}`},
		{peerlink.MethodImportIRCommit, `{"transfer_id":"x"}`},
		{peerlink.MethodLocation, `{"verb":"create","value":"work"}`},
		{peerlink.MethodLocation, `{"verb":"focus","location":{"session_id":"$1","window_id":"@1"}}`},
		{peerlink.MethodTernLocation, `{"verb":"create","value":"work"}`},
		{peerlink.MethodRexLocation, `{"verb":"native-focus-session","value":"s1"}`},
	}
	for _, tc := range writeCases {
		expectForbidden(tc.method, tc.payload)
	}

	// MethodAXQL under read_only = true allows SELECT and returns structured axql_read_only for writes.
	selRaw, err := a.handleRPC(ctx, peerlink.MethodAXQL, json.RawMessage(`{"schema_version":2,"query":"SELECT id FROM sessions"}`))
	if err != nil {
		t.Fatalf("MethodAXQL SELECT under read_only failed: %v", err)
	}
	selRes, ok := selRaw.(peerlink.AXQLRes)
	if !ok || selRes.Error != nil || selRes.Response == nil {
		t.Fatalf("MethodAXQL SELECT result = %+v", selRaw)
	}
	updRaw, err := a.handleRPC(ctx, peerlink.MethodAXQL, json.RawMessage(`{"schema_version":2,"query":"CREATE LOCATION 'work'"}`))
	if err != nil {
		t.Fatalf("MethodAXQL CREATE transport err = %v", err)
	}
	updRes, ok := updRaw.(peerlink.AXQLRes)
	if !ok || updRes.Error == nil || updRes.Error.Category != string(service.AXQLErrReadOnly) {
		t.Fatalf("MethodAXQL CREATE under read_only = %+v, want axql_read_only", updRaw)
	}

	// Scoped policy: grant ONLY session:interact -> focus passes policy gate (fails on no_mux),
	// while create location and set_meta still return ErrCodeForbidden.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract}})
	expectForbidden(peerlink.MethodLocation, `{"verb":"create","value":"work"}`)
	expectForbidden(peerlink.MethodSetMeta, `{"session_id":"s1"}`)
	expectForbidden(peerlink.MethodKill, `{"session_id":"s1"}`)
	_, focusErr := a.handleRPC(ctx, peerlink.MethodLocation, json.RawMessage(`{"verb":"focus","location":{"session_id":"$1","window_id":"@1"}}`))
	var re *peerlink.RPCError
	if errors.As(focusErr, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("focus should be allowed under session:interact, got forbidden: %v", focusErr)
	}

	// Grant ONLY location:write -> focus is forbidden, create passes policy gate (fails on no_mux).
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeLocationWrite}})
	expectForbidden(peerlink.MethodLocation, `{"verb":"focus","location":{"session_id":"$1","window_id":"@1"}}`)
	_, createErr := a.handleRPC(ctx, peerlink.MethodLocation, json.RawMessage(`{"verb":"create","value":"work"}`))
	if errors.As(createErr, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("create should be allowed under location:write, got forbidden: %v", createErr)
	}

	// Action-specific MethodControlRun and MethodSend(resume_if_stopped) checks:
	// 1. session:interact only: allows permissions and plain send; forbids stop and resume_if_stopped; fails closed on unknown action.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract}})
	expectForbidden(peerlink.MethodControlRun, `{"session_id":"s1","run_id":"r1","action":"stop"}`)
	expectForbidden(peerlink.MethodSend, `{"session_id":"s1","text":"hi","enter":true,"resume_if_stopped":true}`)
	if _, err := a.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(`{"session_id":"s1","run_id":"r1","action":"permissions","mode":"on"}`)); errors.As(err, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("control_run permissions should pass policy under session:interact, got %v", err)
	}
	if _, err := a.handleRPC(ctx, peerlink.MethodSend, json.RawMessage(`{"session_id":"s1","text":"hi","enter":true,"resume_if_stopped":false}`)); errors.As(err, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("send without resume should pass policy under session:interact, got %v", err)
	}
	if _, err := a.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(`{"session_id":"s1","run_id":"r1","action":"bogus"}`)); !errors.As(err, &re) || re.Code != peerlink.ErrCodeInvalidInput {
		t.Fatalf("unknown control_run action = %v, want invalid_input", err)
	}
	if _, err := a.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(`{bad`)); !errors.As(err, &re) || re.Code != peerlink.ErrCodeInvalidInput {
		t.Fatalf("malformed control_run = %v, want invalid_input", err)
	}

	// 2. session:lifecycle only: allows stop; forbids permissions and send.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionLifecycle}})
	expectForbidden(peerlink.MethodControlRun, `{"session_id":"s1","run_id":"r1","action":"permissions","mode":"on"}`)
	expectForbidden(peerlink.MethodSend, `{"session_id":"s1","text":"hi","enter":true,"resume_if_stopped":true}`)
	if _, err := a.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(`{"session_id":"s1","run_id":"r1","action":"stop"}`)); errors.As(err, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("control_run stop should pass policy under session:lifecycle, got %v", err)
	}

	// 3. session:interact + session:lifecycle: allows resume_if_stopped.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract, service.ScopeSessionLifecycle}})
	if _, err := a.handleRPC(ctx, peerlink.MethodSend, json.RawMessage(`{"session_id":"s1","text":"hi","enter":true,"resume_if_stopped":true}`)); errors.As(err, &re) && re.Code == peerlink.ErrCodeForbidden {
		t.Fatalf("send with resume_if_stopped should pass policy when both scopes granted, got %v", err)
	}
}

func TestRelayPTYOpenAndPlanPeerPolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	var policyPtr atomic.Pointer[config.PeerPolicyConfig]
	policyPtr.Store(&config.PeerPolicyConfig{ReadOnly: true})

	svc := service.New(service.Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "pty-policy-node"
			cfg.Mux = "none"
			cfg.PeerPolicy = *policyPtr.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	// Under read_only = true, both AttachOnly=true and AttachOnly=false are denied.
	if err := checkPTYOpenPolicy(svc, peerlink.PTYOpenReq{SessionID: "s1", AttachOnly: true}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("read_only AttachOnly=true err = %v, want forbidden", err)
	}
	if err := checkPTYOpenPolicy(svc, peerlink.PTYOpenReq{SessionID: "s1", AttachOnly: false}); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("read_only AttachOnly=false err = %v, want forbidden", err)
	}

	// Under session:interact only: AttachOnly=true is allowed, AttachOnly=false and resume plans are denied.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract}})
	if err := checkPTYOpenPolicy(svc, peerlink.PTYOpenReq{SessionID: "s1", AttachOnly: true}); err != nil {
		t.Fatalf("interact-only AttachOnly=true err = %v, want nil", err)
	}
	if err := checkPTYOpenPolicy(svc, peerlink.PTYOpenReq{SessionID: "s1", AttachOnly: false}); err == nil || !strings.Contains(err.Error(), service.ScopeSessionLifecycle) {
		t.Fatalf("interact-only AttachOnly=false err = %v, want session:lifecycle forbidden", err)
	}
	if err := checkPTYPlanPolicy(svc, service.TerminalPlan{NeedsTmuxResume: true}); err == nil || !strings.Contains(err.Error(), service.ScopeSessionLifecycle) {
		t.Fatalf("interact-only NeedsTmuxResume err = %v, want session:lifecycle forbidden", err)
	}
	if err := checkPTYPlanPolicy(svc, service.TerminalPlan{Options: service.TerminalOptions{Resume: true}}); err == nil || !strings.Contains(err.Error(), service.ScopeSessionLifecycle) {
		t.Fatalf("interact-only Options.Resume err = %v, want session:lifecycle forbidden", err)
	}
	if err := checkPTYPlanPolicy(svc, service.TerminalPlan{Mode: "tmux-viewer"}); err != nil {
		t.Fatalf("interact-only non-resume plan err = %v, want nil", err)
	}

	// Under session:interact + session:lifecycle: both open and resume plans pass.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract, service.ScopeSessionLifecycle}})
	if err := checkPTYOpenPolicy(svc, peerlink.PTYOpenReq{SessionID: "s1", AttachOnly: false}); err != nil {
		t.Fatalf("interact+lifecycle AttachOnly=false err = %v, want nil", err)
	}
	if err := checkPTYPlanPolicy(svc, service.TerminalPlan{NeedsTmuxResume: true}); err != nil {
		t.Fatalf("interact+lifecycle NeedsTmuxResume err = %v, want nil", err)
	}

	// End-to-end WebSocket OnPTYOpen enforcement: read_only peer immediately replies FramePTYClose with forbidden.
	policyPtr.Store(&config.PeerPolicyConfig{ReadOnly: true})
	gwSvc := service.New(service.Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "pty-gw-node"
			cfg.Mux = "none"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tokAuth, err := serve.NewTokenAuthenticator("pty-api-secret")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth, err := serve.NewPeerAuthenticator("", map[string]string{"ro-pty": "pty-peer-secret"}, "pty-api-secret")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serve.Options{Service: gwSvc, Auth: tokAuth, PeerAuth: peerAuth})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	agent, err := New(Options{ServerURL: ts.URL, Name: "ro-pty", Token: "pty-peer-secret", Service: svc})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, sErr := gwSvc.Snapshot(t.Context(), service.ListOptions{})
		if sErr == nil && snap.PeerStatus["ro-pty"] == "online" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Drive ptyManager.open directly over a live peerlink pipe to assert FramePTYClose arrives immediately.
	// Using a fresh httptest WS pair verifies OnPTYOpen -> FramePTYClose without needing a live tmux session.
	clientDone := make(chan peerlink.PTYEvent, 1)
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, uErr := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if uErr != nil {
			return
		}
		var peerConn *peerlink.Conn
		peerConn = peerlink.NewConn(ws, peerlink.Handlers{
			OnPTYOpen: func(pCtx context.Context, streamID uint64, req peerlink.PTYOpenReq) {
				agent.ptys.open(pCtx, svc, peerConn, streamID, req)
			},
		})
		_ = peerConn.Run(r.Context())
	}))
	defer wsSrv.Close()
	wsClient, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	clientConn := peerlink.NewConn(wsClient, peerlink.Handlers{})
	go func() { _ = clientConn.Run(ctx) }()
	defer clientConn.Close()

	st, err := clientConn.OpenPTY(ctx, peerlink.PTYOpenReq{SessionID: "s1", Cols: 80, Rows: 24, AttachOnly: true})
	if err != nil {
		t.Fatalf("OpenPTY: %v", err)
	}
	select {
	case ev := <-st.Events():
		clientDone <- ev
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FramePTYClose on forbidden PTY open")
	}
	ev := <-clientDone
	if !ev.Closed || !strings.Contains(ev.Error, "forbidden") {
		t.Fatalf("expected closed forbidden PTYEvent, got %+v", ev)
	}
}

type testLocationMux struct {
	mu  sync.Mutex
	inv mux.Inventory
}

func (m *testLocationMux) Active() bool      { return true }
func (m *testLocationMux) HasWindows() bool  { return true }
func (m *testLocationMux) Panes() []mux.Pane { return nil }
func (m *testLocationMux) Inventory() (mux.Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.inv
	inv.Windows = make(map[string]mux.LocationRecord, len(m.inv.Windows))
	for k, v := range m.inv.Windows {
		inv.Windows[k] = v
	}
	return inv, nil
}
func (m *testLocationMux) Focus(string) error                                      { return nil }
func (m *testLocationMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *testLocationMux) Send(string, string, bool) error                         { return nil }
func (m *testLocationMux) Interrupt(string) error                                  { return nil }
func (m *testLocationMux) PaneTail(string, int) string                             { return "" }
func (m *testLocationMux) ReadScreen(string) (string, error)                       { return "", nil }
func (m *testLocationMux) MoveWindow(string, string) error                         { return nil }
func (m *testLocationMux) FocusLocation(mux.Location) (string, error)              { return "", nil }
func (m *testLocationMux) NewPane(mux.Location, string) error                      { return nil }
func (m *testLocationMux) CloseWindow(string) error                                { return nil }
func (m *testLocationMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	loc := mux.Location{Instance: "tmux-ws-1", SessionID: "$42", Session: name}
	win := loc
	win.WindowID = "@42"
	win.Window = "shell"
	if m.inv.Windows == nil {
		m.inv.Windows = map[string]mux.LocationRecord{}
	}
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	return loc, nil
}

func TestRelayAgentWebSocketRemoteLocationAndAXQLEndToEnd(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	gwSvc := service.New(service.Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "ws-gw-node"
			cfg.Mux = "none"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tokAuth, err := serve.NewTokenAuthenticator("api-secret-e2e")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth, err := serve.NewPeerAuthenticator("", map[string]string{"worker": "peer-secret-e2e"}, "api-secret-e2e")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serve.Options{
		Service:  gwSvc,
		Auth:     tokAuth,
		PeerAuth: peerAuth,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	peerMux := &testLocationMux{
		inv: mux.Inventory{Scope: "tmux:ws-peer", Complete: true, Windows: map[string]mux.LocationRecord{}},
	}
	peerSvc := service.New(service.Options{
		LocalOnly: true,
		Mux:       peerMux,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "ws-peer-node"
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	agent, err := New(Options{
		ServerURL: ts.URL,
		Name:      "worker",
		Token:     "peer-secret-e2e",
		Service:   peerSvc,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- agent.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// Wait until the relay peer is connected and online.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := gwSvc.Snapshot(t.Context(), service.ListOptions{})
		if err == nil && snap.PeerStatus["worker"] == "online" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Verify peer report advertised RemoteLocations, RemoteAXQL, and PeerScopes.
	rep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil || rep.Capability == nil || !rep.Capability.RemoteLocations || !rep.Capability.RemoteAXQL || !slices.Contains(rep.Capability.PeerScopes, service.ScopeLocationWrite) {
		t.Fatalf("unexpected peer capability: %+v, err=%v", rep.Capability, err)
	}

	// 1. CreateLocationOnHost through live WebSocket relay.
	created, err := gwSvc.CreateLocationOnHost(t.Context(), "worker", mux.Location{}, "ws_loc")
	if err != nil {
		t.Fatalf("CreateLocationOnHost over WS relay: %v", err)
	}
	if created.Instance != "worker::tmux-ws-1" || created.Session != "ws_loc" || created.SessionID != "$42" {
		t.Fatalf("unexpected created location: %+v", created)
	}

	// 2. Remote AXQL CREATE LOCATION preview -> confirm -> apply over live WebSocket relay.
	const q = "CREATE LOCATION 'axql_ws' ON 'worker'"
	prev, err := gwSvc.AXQL(t.Context(), service.AXQLRequest{Query: q}, true)
	if err != nil || !prev.RequiresConfirm || prev.Host != "worker" || !strings.HasPrefix(prev.Confirm, "axqlr1.") {
		t.Fatalf("WS remote AXQL preview = %+v, err = %v", prev, err)
	}
	app, err := gwSvc.AXQL(t.Context(), service.AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
	if err != nil || app.Applied != 1 || app.Host != "worker" || app.Destination != "axql_ws" {
		t.Fatalf("WS remote AXQL apply = %+v, err = %v", app, err)
	}

	// Confirm ListConnections reports the active relay peer cleanly.
	conns, err := gwSvc.ListConnections(t.Context())
	if err != nil {
		t.Fatalf("ListConnections: %v", err)
	}
	foundWorker := false
	for _, c := range conns {
		if c.Name == "worker" && c.Kind == "relay" && c.Status == "online" {
			foundWorker = true
		}
	}
	if !foundWorker {
		t.Fatalf("expected online relay worker in ListConnections, got %+v", conns)
	}
}

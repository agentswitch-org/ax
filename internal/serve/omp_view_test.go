package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

func TestGatewayOMPViewUsesFreshPaneEvidence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "20000000-0000-4000-8000-000000000003"
	const old = "pane-123456789012345678901234"
	const next = "pane-223456789012345678901234"
	report := func(instance, native string) wire.Report {
		return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "mac-node", Sessions: []wire.Session{{
			Details: session.Details{ID: id, Harness: "omp", Dir: "/work", Title: "Current title", Model: "actual-model"},
			Runtime: state.Runtime{State: state.Live, Activity: state.Working}, ViewPaneID: native,
		}}, Locations: []wire.Location{{Mux: "tern", Instance: instance, SessionID: "1", WindowID: "2", Agents: []string{id}}}}
	}
	var current atomic.Pointer[wire.Report]
	first, restored := report("tern:first", old), report("tern:second", next)
	current.Store(&first)
	upgrader := websocket.Upgrader{}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		conn := peerlink.NewConn(ws, peerlink.Handlers{OnRPC: func(_ context.Context, method string, _ json.RawMessage) (any, error) {
			if method != peerlink.MethodReport {
				return nil, errors.New("unexpected action")
			}
			return current.Load(), nil
		}})
		_ = conn.Run(r.Context())
	}))
	defer peer.Close()
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(peer.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := peerlink.NewConn(ws, peerlink.Handlers{})
	defer conn.Close()
	go func() { _ = conn.Run(t.Context()) }()
	svc := service.New(service.Options{
		Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none", NodeID: "gateway"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "omp", Title: "local namesake"}}}
		},
	})
	unregister, err := svc.ActivateRelayPeer("mac", "mac-node", true, conn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	svc.ApplyRelayReport("mac", conn, first)
	srv, err := New(Options{Service: svc, Token: "fixture-token", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string, want int, into any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions"+path, nil)
		req.Header.Set("Authorization", "Bearer fixture-token")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != want || into != nil && json.Unmarshal(w.Body.Bytes(), into) != nil {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	check := func(instance, handle string) {
		t.Helper()
		var snap service.Snapshot
		get("?state=live", 200, &snap)
		if len(snap.Sessions) != 1 || snap.Sessions[0].Key != "mac/"+id || !snap.Sessions[0].ObservedOnly || snap.Sessions[0].DisplayPhase != state.DisplayLiveWorking || snap.Sessions[0].Model != "actual-model" {
			t.Fatalf("Live: %+v", snap.Sessions)
		}
		var inspected service.SessionInspection
		get("/"+id+"/inspect?host=mac", 200, &inspected)
		if !inspected.ObservedOnly || inspected.Key != "mac/"+id || inspected.Capabilities != (service.SessionCapabilities{Turns: true, Events: true}) {
			t.Fatalf("observed relay Session: %+v", inspected)
		}
		for _, key := range []string{id, handle} {
			var layout service.TargetLayout
			get("/"+key+"/target?host=mac", 200, &layout)
			if !layout.Live || layout.Controllable || layout.Location.Instance != "mac::"+instance || layout.Location.WindowID != "2" || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "mac/"+id || layout.Panes[0].Title != "Current title" {
				t.Fatalf("Target for %s: %+v", key, layout)
			}
		}
		if svc.CanonicalSessionKey("mac/"+handle) != "mac/"+handle {
			t.Fatal("view handle persisted as a launch alias")
		}
	}
	check("tern:first", old)
	current.Store(&restored)
	get("/"+old+"/target?host=mac", 404, nil)
	check("tern:second", next)
	get("/"+next+"/target?host=other", 404, nil)
	lost := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "mac-node", Sessions: []wire.Session{{Details: restored.Sessions[0].Details}}}
	current.Store(&lost)
	get("/"+next+"/target?host=mac", 404, nil)
	var inspected service.SessionInspection
	get("/"+id+"/inspect?host=mac", 200, &inspected)
	if inspected.ObservedOnly {
		t.Fatalf("observation persisted after proof loss: %+v", inspected)
	}
	var dormant service.TargetLayout
	get("/"+id+"/target?host=mac", 200, &dormant)
	if dormant.Live || dormant.Location.Instance != "" {
		t.Fatalf("Target persisted after proof loss: %+v", dormant)
	}
	unregister()
	get("/"+next+"/target?host=mac", 404, nil)
	get("/"+id+"/target?host=mac", 404, nil)
}

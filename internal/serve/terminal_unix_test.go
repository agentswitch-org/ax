//go:build !windows

package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

func TestServeTerminalWebSocketInteractivePTY(t *testing.T) {
	const tok = "test-secret-token-0123456789abcdef"
	srv, _, _, _ := newTestServer(t, false)
	srv.planSessionTerm = func(_ context.Context, id string, _ service.TerminalOptions) (service.TerminalPlan, error) {
		return service.TerminalPlan{
			Bin:      "/bin/sh",
			Args:     []string{"-c", `echo "READY:$TERM"; read line; echo "ECHO:$line"; exit 0`},
			Argv:     []string{"/bin/sh", "-c", `echo "READY:$TERM"; read line; echo "ECHO:$line"; exit 0`},
			Env:      map[string]string{"TERM": "xterm-256color"},
			UnsetEnv: []string{"TMUX", "TMUX_PANE"},
			Label:    "Shell Test " + id,
			Harness:  "claude",
			Target:   "work / api",
			Mode:     "shell",
		}, nil
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Embedded offline UI assets must be served cleanly.
	for _, asset := range []string{"/manifest.webmanifest", "/assets/icon.svg", "/assets/app.css", "/assets/js/main.js", "/assets/js/state.js", "/assets/js/actions.js", "/assets/js/outbox.js", "/assets/js/locations.js", "/assets/js/sessions.js", "/assets/js/target.js", "/assets/js/diagrams.js", "/assets/js/modals.js", "/assets/js/settings.js", "/assets/js/events.js", "/assets/markdown.js", "/assets/xterm.js", "/assets/xterm.css", "/assets/addon-fit.js", "/assets/mermaid.min.js"} {
		resp, err := http.Get(ts.URL + asset)
		if err != nil {
			t.Fatalf("GET %s: %v", asset, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", asset, resp.StatusCode)
		}
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/sessions/s1/terminal?cols=100&rows=30"

	// Cross-origin WebSocket upgrade must be rejected with 403.
	hdrBad := http.Header{
		"Authorization": []string{"Bearer " + tok},
		"Origin":        []string{"https://evil.example"},
	}
	if _, resp, err := websocket.DefaultDialer.Dial(wsURL, hdrBad); err == nil {
		t.Fatalf("expected cross-origin WebSocket dial to fail")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin WS status = %v (err=%v), want 403", resp, err)
	}

	// Valid authenticated WebSocket PTY session.
	hdr := http.Header{
		"Authorization": []string{"Bearer " + tok},
		"Origin":        []string{ts.URL},
	}
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("WS dial: %v", err)
	}
	defer conn.Close()

	// Expect initial meta frame.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	mt, data, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage {
		t.Fatalf("expected meta text frame, got mt=%d data=%q err=%v", mt, string(data), err)
	}
	var meta map[string]any
	if err := json.Unmarshal(data, &meta); err != nil || meta["type"] != "meta" || meta["mode"] != "shell" {
		t.Fatalf("unexpected meta frame: %s", string(data))
	}

	// Send resize control message + interactive input.
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":120,"rows":40}`)); err != nil {
		t.Fatalf("write resize: %v", err)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("hello-ax-pty\n")); err != nil {
		t.Fatalf("write stdin: %v", err)
	}

	var output strings.Builder
	sawExit := false
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(deadline)
		mt, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.BinaryMessage {
			output.Write(msg)
		} else if mt == websocket.TextMessage {
			var ev map[string]any
			if json.Unmarshal(msg, &ev) == nil && ev["type"] == "exit" {
				sawExit = true
				break
			}
		}
	}
	if !strings.Contains(output.String(), "READY:xterm-256color") || !strings.Contains(output.String(), "ECHO:hello-ax-pty") {
		t.Fatalf("unexpected PTY output: %q", output.String())
	}
	if !sawExit {
		t.Fatalf("expected clean exit event from PTY")
	}

	// Read-only or NoTerminal server must reject terminal upgrade with 403.
	roSrv, _, _, _ := newTestServer(t, true)
	roTS := httptest.NewServer(roSrv)
	defer roTS.Close()
	roURL := "ws" + strings.TrimPrefix(roTS.URL, "http") + "/api/v1/sessions/s1/terminal"
	if _, resp, err := websocket.DefaultDialer.Dial(roURL, http.Header{"Authorization": []string{"Bearer " + tok}}); err == nil {
		t.Fatalf("expected read-only WS dial to fail")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only WS status = %v, want 403", resp)
	}

	// Plain HTTP GET (failed WebSocket upgrade) to a dormant session terminal
	// must NOT resume or open the session.
	dormantSrv, fm, _, _ := newTestServer(t, false)
	fm.inv.LiveSessions = map[string]mux.Pane{}
	fm.inv.Panes = nil
	plainReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s1/terminal", nil)
	plainReq.Header.Set("Authorization", "Bearer "+tok)
	plainRec := httptest.NewRecorder()
	dormantSrv.ServeHTTP(plainRec, plainReq)
	if plainRec.Code == http.StatusOK || plainRec.Code == http.StatusSwitchingProtocols {
		t.Fatalf("non-upgrade GET /terminal = %d, expected upgrade failure", plainRec.Code)
	}
	if len(fm.opened) != 0 {
		t.Fatalf("failed WebSocket upgrade resumed dormant session: opened=%v", fm.opened)
	}
}

func TestBrowserRequiresPinnedManagedTerminal(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
		return service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: "s1", RunID: "current"}, nil
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	header := http.Header{"Authorization": {"Bearer test-secret-token-0123456789abcdef"}, "Origin": {ts.URL}}
	for _, path := range []string{
		"sessions/s1/terminal", "sessions/s1/terminal?managed=1", "sessions/s1/terminal?managed_run_id=old",
		"sessions/s1/terminal?managed_run_id=current&managed_run_id=other", "sessions/alias/terminal?managed_run_id=current",
		"locations/terminal?managed=1", "targets/pane-stream?managed_run_id=current",
	} {
		conn, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/"+path, header)
		if err == nil {
			conn.Close()
			t.Fatalf("upgraded unpinned or native request: %s", path)
		}
		if res == nil || res.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %v, %v", path, res, err)
		}
		res.Body.Close()
	}
}

func TestLogoutDuringDeferredTerminalResume(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	fm.inv.Panes = nil
	fm.inv.LiveSessions = nil
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
		return service.TerminalPlan{SessionID: "saved", NeedsTmuxResume: true}, nil
	}
	srv.svc = service.New(service.Options{Mux: fm, LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		close(started)
		<-release
		return []session.Session{{Details: session.Details{ID: "saved", Harness: "claude"}}}
	}})
	login := httptest.NewRecorder()
	srv.ServeHTTP(login, httptest.NewRequest("POST", "/api/v1/auth", strings.NewReader("{\"token\":\"test-secret-token-0123456789abcdef\"}")))
	cookie := login.Result().Cookies()[0]
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defer close(finished); srv.ServeHTTP(w, r) }))
	defer ts.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/sessions/saved/terminal", http.Header{"Cookie": []string{cookie.String()}, "Origin": []string{ts.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("resume did not start")
	}
	logout := httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	logout.AddCookie(cookie)
	out := httptest.NewRecorder()
	srv.ServeHTTP(out, logout)
	if out.Code != 200 {
		t.Fatal(out.Code)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err = conn.ReadMessage()
	if err == nil || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("socket remained open during logout: %v", err)
	}
	close(release)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not exit")
	}
	if len(fm.opened) > 0 {
		t.Fatal("logout allowed dormant resume")
	}
}

func TestServeRelayPTYRejectsUnexpectedManagedReady(t *testing.T) {
	const tok = "test-secret-token-0123456789abcdef"
	const id = "01777e1e-f0e0-468d-a115-111111811155"

	// Simulate an unpatched connector that unexpectedly emits FramePTYReady
	// (managed attachment) in response to an unpinned legacy PTYOpenReq.
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var pc *peerlink.Conn
		pc = peerlink.NewConn(ws, peerlink.Handlers{
			OnPTYOpen: func(_ context.Context, streamID uint64, req peerlink.PTYOpenReq) {
				if req.RunID != "" {
					t.Errorf("expected unpinned PTYOpenReq, got RunID=%q", req.RunID)
				}
				_ = pc.SendFrame(peerlink.Frame{Type: peerlink.FramePTYReady, StreamID: streamID})
				_ = pc.SendFrame(peerlink.Frame{Type: peerlink.FramePTYData, StreamID: streamID, Data: []byte("UNEXPECTED_MANAGED_BYTES")})
			},
		})
		_ = pc.Run(r.Context())
	}))
	defer peerSrv.Close()

	wsConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(peerSrv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	gwPeerConn := peerlink.NewConn(wsConn, peerlink.Handlers{})
	defer gwPeerConn.Close()
	go func() { _ = gwPeerConn.Run(t.Context()) }()

	svc := service.New(service.Options{
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none", NodeID: "gw-test"}, nil },
	})
	unregister, err := svc.ActivateRelayPeer("peer", "peer-node", true, gwPeerConn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	svc.ApplyRelayReport("peer", gwPeerConn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "peer-node",
		Sessions: []wire.Session{
			{Details: session.Details{ID: id, Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	})

	srv, err := New(Options{Service: svc, Token: tok})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	hdr := http.Header{"Authorization": {"Bearer " + tok}, "Origin": {ts.URL}}
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/api/v1/sessions/"+id+"/terminal?host=peer&attach_only=1", hdr)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	sawErr := false
	for {
		mt, data, err := c.ReadMessage()
		if err != nil {
			break
		}
		if mt == websocket.BinaryMessage {
			t.Fatalf("gateway forwarded binary data after unexpected FramePTYReady: %q", string(data))
		}
		var msg map[string]any
		if json.Unmarshal(data, &msg) == nil && msg["type"] == "error" {
			sawErr = true
			break
		}
	}
	if !sawErr {
		t.Fatal("gateway did not reject unexpected FramePTYReady on unpinned relay terminal")
	}
}

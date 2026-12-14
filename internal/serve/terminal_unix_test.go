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

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

func TestServeTerminalWebSocketInteractivePTY(t *testing.T) {
	const tok = "test-secret-token-0123456789abcdef"
	srv, _, _, _ := newTestServer(t, false)
	srv.planSessionTerm = func(_ context.Context, id string, _ service.TerminalOptions) (service.TerminalPlan, error) {
		return service.TerminalPlan{
			Argv:     []string{"/bin/sh", "-c", `echo "READY:$TERM"; read line; echo "ECHO:$line"; exit 0`},
			Env:      map[string]string{"TERM": "xterm-256color"},
			UnsetEnv: []string{"TMUX", "TMUX_PANE"},
			Label:    "Shell Test " + id,
			Harness:  "claude",
			Target:   "work / api",
			Mode:     "tmux-viewer",
		}, nil
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Embedded offline UI assets must be served cleanly.
	for _, asset := range []string{"/manifest.webmanifest", "/assets/icon.svg", "/assets/app.css", "/assets/js/main.js", "/assets/js/state.js", "/assets/js/locations.js", "/assets/js/sessions.js", "/assets/js/target.js", "/assets/js/modals.js", "/assets/js/events.js", "/assets/markdown.js", "/assets/xterm.js", "/assets/xterm.css", "/assets/addon-fit.js"} {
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
	if err := json.Unmarshal(data, &meta); err != nil || meta["type"] != "meta" || meta["mode"] != "tmux-viewer" {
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

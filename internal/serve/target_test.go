//go:build !windows

package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

func TestUnescapeTmuxOutput(t *testing.T) {
	in := `hello\015\012\033[32mgreen\033[0m\134end\303\251`
	got := unescapeTmuxOutput(in)
	want := []byte("hello\r\n\x1b[32mgreen\x1b[0m\\endé")
	if !bytes.Equal(got, want) {
		t.Fatalf("unescapeTmuxOutput = %q, want %q", got, want)
	}
}

func TestSendHexKeys(t *testing.T) {
	var cmds []string
	err := sendHexKeys(func(line string) error {
		cmds = append(cmds, line)
		return nil
	}, "%12", []byte("a\x03\r"))
	if err != nil {
		t.Fatalf("sendHexKeys: %v", err)
	}
	want := []string{"if-shell -F -t %12 '#{==:#{synchronize-panes},0}' 'send-keys -H -t %12 61 03 0d'"}
	if !slices.Equal(cmds, want) {
		t.Fatalf("sendHexKeys = %v, want %v", cmds, want)
	}
}

func TestServeSessionTargetEndpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now().UTC()
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			return cfg, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "sess-target-1", Harness: "claude", Title: "Design canvas", Last: now},
			}}
		},
	})
	srv, err := New(Options{Service: svc, Token: "tok-test"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess-target-1/target", nil)
	req.Header.Set("Authorization", "Bearer tok-test")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions/.../target status = %d body=%s", rec.Code, rec.Body.String())
	}
	var layout service.TargetLayout
	if err := json.Unmarshal(rec.Body.Bytes(), &layout); err != nil {
		t.Fatalf("decode layout: %v", err)
	}
	if len(layout.Panes) != 1 || layout.Panes[0].SessionID != "sess-target-1" || layout.Panes[0].Kind != "agent" {
		t.Fatalf("unexpected target layout response: %+v", layout)
	}

	// Verify TargetLocation serializes snake_case JSON keys for browser clients.
	locJSON, err := json.Marshal(service.TargetLocation{
		Instance:  "1:1",
		SessionID: "$1",
		Session:   "main",
		WindowID:  "@5",
		Window:    "ax",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(locJSON, []byte(`"session_id":"$1"`)) || !bytes.Contains(locJSON, []byte(`"window_id":"@5"`)) {
		t.Fatalf("TargetLocation must serialize snake_case keys, got %s", locJSON)
	}
}

func TestTargetControlDispatchAndReadOnlyRejection(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	respBad := srv.dispatchTargetControlMessage(t.Context(), []byte(`not-json`))
	if respBad.OK || respBad.Error == "" {
		t.Fatalf("expected error for malformed JSON, got %+v", respBad)
	}
	respUnknown := srv.dispatchTargetControlMessage(t.Context(), []byte(`{"req_id":7,"op":"bogus"}`))
	if respUnknown.OK || respUnknown.ReqID != 7 || respUnknown.Error == "" {
		t.Fatalf("expected error for unknown op, got %+v", respUnknown)
	}
	respMissing := srv.dispatchTargetControlMessage(t.Context(), []byte(`{"req_id":8,"op":"action"}`))
	if respMissing.OK || respMissing.ReqID != 8 {
		t.Fatalf("expected error for missing action, got %+v", respMissing)
	}

	roSrv, _, _, _ := newTestServer(t, true)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/targets/control", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
	rec := httptest.NewRecorder()
	roSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only target control WS, got %d", rec.Code)
	}
}

func TestStripTmuxClientProbeRepliesAndAltScreenSnapshot(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"da1", "\x1b[?1;2c", ""},
		{"da2", "\x1b[>0;276;0c", ""},
		{"osc11", "\x1b]11;rgb:0a0a/0c0c/1010\x1b\\", ""},
		{"decrpm", "\x1b[?2026;2$y", ""},
		{"preserve_shift_f3", "\x1b[1;2R", "\x1b[1;2R"},
		{"kitty_query", "\x1b[?0u", ""},
		{"decrqss", "\x1bP1$r2 q\x1b\\", ""},
		{"xtgettcap", "\x1bP1+r544e=787465726d\x1b\\", ""},
		{"mixed_with_user_input", ":q\r\x1b[?1;2c\x1b[>0;276;0c", ":q\r"},
		{"preserve_arrows", "\x1b[A\x1b[1;5C", "\x1b[A\x1b[1;5C"},
		{"preserve_csi_u_shift_enter", "\x1b[13;2u", "\x1b[13;2u"},
		{"preserve_sgr_mouse", "\x1b[<0;12;34M", "\x1b[<0;12;34M"},
		{"preserve_plain_esc", "\x1b", "\x1b"},
	}
	for _, tc := range cases {
		got := string(stripTmuxClientProbeReplies([]byte(tc.in)))
		if got != tc.want {
			t.Fatalf("%s: stripTmuxClientProbeReplies(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	if got := string(stripTmuxClientProbeRepliesWithCPR([]byte("\x1b[24;1R"), true)); got != "" {
		t.Fatalf("expected CPR reply stripped when probe active, got %q", got)
	}

	snap := string(formatTmuxPaneSnapshot("shell prompt %", "NVIM LINE 1\nNVIM LINE 2", tmuxPaneState{
		Cols:        100,
		Rows:        30,
		CursorX:     4,
		CursorY:     1,
		AlternateOn: true,
		CursorShown: true,
		MouseMode:   1002,
		MouseSGR:    true,
	}))
	if !strings.Contains(snap, "\x1b[?1002h\x1b[?1006h") || strings.Contains(string(formatTmuxPaneSnapshot("", "", tmuxPaneState{})), "\x1b[?1002h") {
		t.Fatal("mouse negotiation should follow the attached program")
	}
	if !bytes.Contains([]byte(snap), []byte("\x1b[?1049h")) {
		t.Fatalf("expected alt-screen entry in snapshot: %q", snap)
	}
	if !bytes.Contains([]byte(snap), []byte("\x1b[1;1Hshell prompt %\x1b[0m\x1b[K")) {
		t.Fatalf("expected normal screen before alt-screen entry: %q", snap)
	}
	if !bytes.Contains([]byte(snap), []byte("\x1b[2;1HNVIM LINE 2\x1b[0m\x1b[K")) {
		t.Fatalf("expected explicit row addressing in alt-screen snapshot: %q", snap)
	}
	if !bytes.Contains([]byte(snap), []byte("\x1b[2;5H")) {
		t.Fatalf("expected final 1-based cursor restore: %q", snap)
	}
}

func TestTargetControlStopsAfterCookieExpiry(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			return cfg, nil
		},
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy := DefaultProxyPolicy()
	var clockOffset atomic.Int64
	baseNow := time.Now()
	cookies := NewSessionCookies(bytes.Repeat([]byte{0x33}, 32), proxy, time.Hour)
	cookies.now = func() time.Time { return baseNow.Add(time.Duration(clockOffset.Load())) }
	auth, err := NewTokenAuthenticatorWithCookies("tok-expiry-test", cookies, proxy)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{
		Service:   svc,
		Auth:      auth,
		Cookies:   cookies,
		Proxy:     proxy,
		PingEvery: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	loginReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth", strings.NewReader(`{"token":"tok-expiry-test"}`))
	loginReq.Header.Set("Content-Type", "application/json")
	loginResp, err := http.DefaultClient.Do(loginReq)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK || len(loginResp.Cookies()) == 0 {
		t.Fatalf("expected login cookie, status=%d cookies=%v", loginResp.StatusCode, loginResp.Cookies())
	}

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/targets/control"
	hdr := http.Header{}
	hdr.Set("Origin", ts.URL)
	hdr.Set("Cookie", loginResp.Cookies()[0].Name+"="+loginResp.Cookies()[0].Value)
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
	if err != nil {
		t.Fatalf("dial target control ws: %v", err)
	}
	defer conn.Close()

	clockOffset.Store(int64(2 * time.Hour))

	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"req_id":1,"op":"action"}`)); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, msg, rErr := conn.ReadMessage()
	if rErr != nil {
		return
	}
	var resp targetControlResp
	if uErr := json.Unmarshal(msg, &resp); uErr != nil {
		t.Fatalf("decode resp: %v", uErr)
	}
	if resp.OK || !strings.Contains(resp.Error, "expired") {
		t.Fatalf("expected authentication expired error after cookie TTL, got %+v", resp)
	}
}

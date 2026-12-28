package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{ch: make(chan net.Conn, 8), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr("in-memory") }

func (l *pipeListener) dial() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.ch <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

type pipeAddr string

func (a pipeAddr) Network() string { return "pipe" }
func (a pipeAddr) String() string  { return string(a) }

func newPipeWSServer(t *testing.T, handler http.Handler) (*websocket.Dialer, string) {
	t.Helper()
	ln := newPipeListener()
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	dialer := &websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			return ln.dial()
		},
	}
	return dialer, "ws://127.0.0.1:8080"
}

func newWSTestServer(t *testing.T, opts Options) (*Server, *SessionCookies, *atomic.Int64) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy := DefaultProxyPolicy()
	var clockOffset atomic.Int64
	baseNow := time.Now()
	cookies := NewSessionCookies(bytes.Repeat([]byte{0x44}, 32), proxy, time.Hour)
	cookies.now = func() time.Time { return baseNow.Add(time.Duration(clockOffset.Load())) }
	auth, err := NewTokenAuthenticatorWithCookies("ws-test-token-0123456789abcdef", cookies, proxy)
	if err != nil {
		t.Fatal(err)
	}
	opts.Service = svc
	opts.Auth = auth
	opts.Cookies = cookies
	opts.Proxy = proxy
	if opts.PingEvery == 0 {
		opts.PingEvery = 25 * time.Millisecond
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return srv, cookies, &clockOffset
}

func TestRelayDimensionZeroAndClampRules(t *testing.T) {
	cases := []struct {
		raw  string
		want uint16
	}{
		{"", 120},
		{"abc", 120},
		{"0", 20},
		{"-5", 20},
		{"19", 20},
		{"80", 80},
		{"400", 400},
		{"99999", 400},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/terminal?cols="+tc.raw, nil)
		if got := parseRelayUint16Param(req, "cols", 120, 20, 400); got != tc.want {
			t.Errorf("parseRelayUint16Param(cols=%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
	if got := clampUint16(0, 20, 400); got != 20 {
		t.Fatalf("clampUint16(0, 20, 400) = %d, want 20", got)
	}
	if got := clampUint16(500, 400, 20); got != 400 {
		t.Fatalf("clampUint16(500, 400, 20) = %d, want 400", got)
	}
}

func TestAllowTerminalWebSocketPrivilegeAndOriginGuards(t *testing.T) {
	srv, _, _ := newWSTestServer(t, Options{})

	// Read-only principal must be rejected even on writable server.
	reqRO := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/sessions/s1/terminal", nil)
	reqRO.Header.Set("Origin", "http://127.0.0.1:8080")
	reqRO = reqRO.WithContext(withIdentity(reqRO.Context(), Identity{Subject: "viewer", ReadOnly: true}))
	rec := httptest.NewRecorder()
	if srv.allowTerminalWebSocket(rec, reqRO) || rec.Code != http.StatusForbidden {
		t.Fatalf("read-only identity allowed: code=%d", rec.Code)
	}

	// Cross-origin request must be rejected.
	reqCross := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/sessions/s1/terminal", nil)
	reqCross.Header.Set("Origin", "https://evil.example")
	reqCross = reqCross.WithContext(withIdentity(reqCross.Context(), Identity{Subject: "admin"}))
	rec = httptest.NewRecorder()
	if srv.allowTerminalWebSocket(rec, reqCross) || rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin allowed: code=%d", rec.Code)
	}

	// NoTerminal server rejects even writable same-origin principal.
	noTermSrv, _, _ := newWSTestServer(t, Options{NoTerminal: true})
	reqOK := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/sessions/s1/terminal", nil)
	reqOK.Header.Set("Origin", "http://127.0.0.1:8080")
	reqOK = reqOK.WithContext(withIdentity(reqOK.Context(), Identity{Subject: "admin"}))
	rec = httptest.NewRecorder()
	if noTermSrv.allowTerminalWebSocket(rec, reqOK) || rec.Code != http.StatusForbidden {
		t.Fatalf("NoTerminal server allowed terminal: code=%d", rec.Code)
	}

	// Writable same-origin principal is allowed on enabled server.
	rec = httptest.NewRecorder()
	if !srv.allowTerminalWebSocket(rec, reqOK) {
		t.Fatalf("expected valid request allowed, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// Peer relay endpoint keeps its own separate boundary: rejects any browser Origin.
	peerAuth, err := NewPeerAuthenticator("peer-secret-0123456789abcdef", nil, "ws-test-token-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	peerSrv, _, _ := newWSTestServer(t, Options{PeerAuth: peerAuth})
	peerReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/peers/connect", nil)
	peerReq.RemoteAddr = "127.0.0.1:12345"
	peerReq.Header.Set("Origin", "http://127.0.0.1:8080")
	peerReq.Header.Set("Authorization", "Bearer peer-secret-0123456789abcdef")
	rec = httptest.NewRecorder()
	peerSrv.ServeHTTP(rec, peerReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("peer connect accepted browser Origin: code=%d", rec.Code)
	}
}

func TestOpenTerminalWebSocketFramingRevocationMetricsAndExpiry(t *testing.T) {
	srv, cookies, clockOffset := newWSTestServer(t, Options{PingEvery: 15 * time.Millisecond})

	// Issue a revocable cookie via normal login.
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth", bytes.NewBufferString(`{"token":"ws-test-token-0123456789abcdef"}`))
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK || len(loginRec.Result().Cookies()) == 0 {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]
	checkReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/sessions", nil)
	checkReq.AddCookie(cookie)
	ident, ok := cookies.Authenticate(checkReq)
	if !ok || ident.SessionNonce == "" {
		t.Fatalf("cookie authenticate failed: %+v %v", ident, ok)
	}

	var (
		handlerDone   chan struct{}
		activeStreams int64
	)
	muxHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := srv.authenticate(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		r = r.WithContext(withIdentity(r.Context(), id))
		if !srv.allowTerminalWebSocket(w, r) {
			return
		}
		ws, ok := srv.openTerminalWebSocket(w, r, "terminal")
		if !ok {
			close(handlerDone)
			return
		}
		defer func() {
			ws.close()
			close(handlerDone)
		}()
		activeStreams = srv.telemetry.terminalStreams.Load()
		_ = ws.writer.text(map[string]any{"type": "ready"})
		for {
			ev, err := readTerminalInput(ws.conn)
			if err != nil {
				return
			}
			if ev.Cols != 0 {
				_ = ws.writer.text(map[string]any{"type": "resized", "cols": ev.Cols, "rows": ev.Rows})
			} else {
				_ = ws.writer.write(websocket.BinaryMessage, ev.Data)
			}
		}
	})
	dialer, wsBase := newPipeWSServer(t, muxHandler)
	hdr := http.Header{"Origin": []string{"http://127.0.0.1:8080"}, "Cookie": []string{cookie.String()}}

	// 1. Framing + resize clamping + telemetry open/close + live cookie revocation.
	handlerDone = make(chan struct{})
	conn, _, err := dialer.Dial(wsBase+"/ws", hdr)
	if err != nil {
		t.Fatalf("dial ws: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, msg, err := conn.ReadMessage()
	if err != nil || mt != websocket.TextMessage || !bytes.Contains(msg, []byte(`"ready"`)) {
		t.Fatalf("initial frame = (%d, %q, %v)", mt, msg, err)
	}
	if activeStreams != 1 {
		t.Fatalf("active terminal stream telemetry while open = %d, want 1", activeStreams)
	}

	// Empty binary frames and non-resize JSON are skipped; resize clamps 0 -> 20 and 999 -> 200.
	if err := conn.WriteMessage(websocket.BinaryMessage, nil); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"noop"}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":0,"rows":999}`)); err != nil {
		t.Fatal(err)
	}
	_, msg, err = conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var resized map[string]any
	if err := json.Unmarshal(msg, &resized); err != nil || resized["cols"] != float64(20) || resized["rows"] != float64(200) {
		t.Fatalf("unexpected resize echo: %s", msg)
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ping-data")); err != nil {
		t.Fatal(err)
	}
	mt, msg, err = conn.ReadMessage()
	if err != nil || mt != websocket.BinaryMessage || string(msg) != "ping-data" {
		t.Fatalf("binary echo = (%d, %q, %v)", mt, msg, err)
	}

	// Logging out revokes the session cookie, closes the active stream immediately, and zeroes telemetry.
	logoutReq := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/logout", nil)
	logoutReq.Header.Set("Origin", "http://127.0.0.1:8080")
	logoutReq.AddCookie(cookie)
	logoutRec := httptest.NewRecorder()
	srv.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout failed: %d body=%s", logoutRec.Code, logoutRec.Body.String())
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected revoked websocket to close")
	}
	_ = conn.Close()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not exit after cookie revocation")
	}
	if got := srv.telemetry.terminalStreams.Load(); got != 0 {
		t.Fatalf("active terminal telemetry after revocation = %d, want 0", got)
	}

	// 2. Pre-revoked cookie nonce during openTerminalWebSocket cleans up and balances pane telemetry.
	preRevokedDone := make(chan struct{})
	preRevokedHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(preRevokedDone)
		r = r.WithContext(withIdentity(r.Context(), Identity{Subject: "revoked", SessionNonce: ident.SessionNonce}))
		ws, ok := srv.openTerminalWebSocket(w, r, "pane")
		if ok {
			ws.close()
			t.Errorf("expected pre-revoked session nonce to abort openTerminalWebSocket")
		}
	})
	preDialer, preBase := newPipeWSServer(t, preRevokedHandler)
	preConn, _, err := preDialer.Dial(preBase+"/pane", http.Header{"Origin": []string{"http://127.0.0.1:8080"}})
	if err == nil {
		_ = preConn.SetReadDeadline(time.Now().Add(time.Second))
		if _, _, rErr := preConn.ReadMessage(); rErr == nil {
			t.Fatal("expected pre-revoked pane websocket to close immediately")
		}
		_ = preConn.Close()
	}
	select {
	case <-preRevokedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("pre-revoked handler did not exit")
	}
	if got := srv.telemetry.paneStreams.Load(); got != 0 {
		t.Fatalf("pane telemetry after pre-revoked abort = %d, want 0", got)
	}

	// 3. Expiry detected on periodic ping re-authentication closes the stream.
	loginRec2 := httptest.NewRecorder()
	srv.ServeHTTP(loginRec2, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth", bytes.NewBufferString(`{"token":"ws-test-token-0123456789abcdef"}`)))
	cookie2 := loginRec2.Result().Cookies()[0]
	hdr2 := http.Header{"Origin": []string{"http://127.0.0.1:8080"}, "Cookie": []string{cookie2.String()}}
	handlerDone = make(chan struct{})
	conn2, _, err := dialer.Dial(wsBase+"/ws", hdr2)
	if err != nil {
		t.Fatalf("dial ws2: %v", err)
	}
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn2.ReadMessage(); err != nil {
		t.Fatalf("ready2: %v", err)
	}
	clockOffset.Store(int64(2 * time.Hour))
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn2.ReadMessage(); err == nil {
		t.Fatal("expected expired cookie stream to close on ping re-auth")
	}
	_ = conn2.Close()
	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not exit after cookie expiry")
	}
	if got := srv.telemetry.terminalStreams.Load(); got != 0 {
		t.Fatalf("active terminal telemetry after expiry = %d, want 0", got)
	}
}

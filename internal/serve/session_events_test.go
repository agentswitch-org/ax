package serve

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

func TestSessionEventsHTTPSendWake(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	var prompts []string
	srv.notifyPrompt = func(key string) { prompts = append(prompts, key) }
	stageStatus := 200
	if !terminalSupported() {
		stageStatus = 403
	}
	for _, tc := range []struct {
		body   string
		status int
		wakes  int
	}{
		{`{"text":"draft","enter":false}`, stageStatus, 0},
		{`{"interrupt":true}`, 200, 0},
		{`{"text":"submit"}`, 200, 1},
		{`{"text":"submit","enter":true,"request_id":"00000000-0000-4000-8000-000000000027"}`, 200, 2},
		{`{"text":"submit","enter":true,"request_id":"00000000-0000-4000-8000-000000000027"}`, 200, 2},
		{`{"text":"submit","enter":true,"request_id":"00000000-0000-4000-8000-000000000027","resume_if_stopped":true}`, 400, 2},
		{`{"text":"staged only"}`, 409, 2},
	} {
		if tc.status == 409 {
			fm.sendErr = mux.ErrTextStaged
		}
		req := httptest.NewRequest("POST", "/api/v1/sessions/s1/send", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		if res.Code != tc.status || len(prompts) != tc.wakes || len(prompts) > 0 && prompts[len(prompts)-1] != "s1" {
			t.Fatalf("%s: %d %s; prompted %v", tc.body, res.Code, res.Body.String(), prompts)
		}
	}
}

func TestSessionEventsHTTPRecovery(t *testing.T) {
	srv, _, _, rows := newTestServer(t, true)
	srv.noTerminal = true
	path := (*rows)[0].File
	ts := httptest.NewServer(srv)
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const base = "/api/v1/sessions/s1/"
	request := func(path, cursor string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		if cursor != "" {
			req.Header.Set("Last-Event-ID", cursor)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	event := func(sc *bufio.Scanner, want string) service.SessionHistory {
		t.Helper()
		var name, id string
		var h service.SessionHistory
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				name = line[7:]
			case strings.HasPrefix(line, "id: "):
				id = line[4:]
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(line[6:]), &h); err != nil {
					t.Fatal(err)
				}
			case line == "" && name != "":
				if name != want || h.SessionID != "s1" || (name == "snapshot" || name == "turns.changed") && (id == "" || id != h.Cursor) {
					t.Fatalf("event=%s id=%q data=%+v, want %s", name, id, h, want)
				}
				return h
			}
		}
		t.Fatalf("stream closed before %s: %v", want, sc.Err())
		return h
	}
	appendRows := func(from, to int) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		var b strings.Builder
		for i := from; i <= to; i++ {
			fmt.Fprintf(&b, `{"type":"user","message":{"role":"user","content":"row-%d"}}`+"\n", i)
		}
		if _, err := f.WriteString(b.String()); err != nil {
			t.Fatal(err)
		}
	}
	resp := request("events", "")
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("stream %s: %v", resp.Status, resp.Header)
	}
	sc := bufio.NewScanner(resp.Body)
	first := event(sc, "snapshot")
	if len(first.Turns) != 1 || first.Turns[0].Text != "hello api" {
		t.Fatal(first)
	}
	event(sc, "status")
	appendRows(1, 1)
	second := event(sc, "turns.changed")
	if len(second.Turns) != 2 || second.Turns[1].Text != "row-1" {
		t.Fatal(second)
	}
	resp.Body.Close()
	resp = request("events?cursor=bogus", first.Cursor)
	defer resp.Body.Close()
	sc = bufio.NewScanner(resp.Body)
	h := event(sc, "snapshot")
	if h.Cursor != second.Cursor {
		t.Fatal("Last-Event-ID lost precedence")
	}
	event(sc, "status")
	appendRows(2, 610)
	event(sc, "reset")
	latest := event(sc, "snapshot")
	if !latest.Truncated || len(latest.Turns) != 32 || latest.Turns[31].Text != "row-610" {
		t.Fatal("missing bounded flood snapshot")
	}
	resp.Body.Close()
	resp = request("events?cursor="+second.Cursor, "")
	defer resp.Body.Close()
	sc = bufio.NewScanner(resp.Body)
	event(sc, "reset")
	if got := event(sc, "snapshot"); got.Cursor != latest.Cursor {
		t.Fatal("reconnect did not converge")
	}
	resp.Body.Close()
	after := "0"
	n := 0
	for {
		r := request("turns?limit=127&after="+after, "")
		var page peerlink.HistoryPage
		err := json.NewDecoder(r.Body).Decode(&page)
		r.Body.Close()
		if err != nil || r.StatusCode != 200 || page.Cursor == after || len(page.Turns) == 0 || len(page.Turns) > 127 {
			t.Fatalf("page %d: %s %v", n, r.Status, err)
		}
		for _, turn := range page.Turns {
			if n > 0 && turn.Text != fmt.Sprintf("row-%d", n) {
				t.Fatalf("lost interval at %d: %s", n, turn.Text)
			}
			n++
		}
		after = page.Cursor
		if !page.More {
			break
		}
		if n == 127 {
			appendRows(611, 612)
		}
	}
	if n != 613 {
		t.Fatalf("recovered %d turns", n)
	}
	if err := os.WriteFile(path, []byte(`{"type":"user","message":{"role":"user","content":"branch"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	resp = request("turns?after="+after, "")
	defer resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("rewrite returned %s", resp.Status)
	}
}

func TestSessionEventsHTTPGuards(t *testing.T) {
	srv, _, _, _ := newTestServer(t, true)
	for _, tc := range []struct {
		path, origin string
		auth         bool
		want         int
	}{
		{"s1/events", "", false, 401}, {"s1/events", "https://other.example", true, 403}, {"s1/turns?after=0", "https://other.example", true, 403},
		{"s1/events?host=unknown", "", true, 400}, {"s1/events?host=x%2Fy", "", true, 400}, {"s/events", "", true, 404}, {"pane-100000000000000000000001/events", "", true, 404},
		{"s1/turns?after=0&limit=501", "", true, 400}, {"s1/turns?after=bad", "", true, 400},
		{"s1/turns?after=0&after=wrong", "", true, 400}, {"s1/turns?after=0&limit=2&limit=3", "", true, 400},
		{"s1/turns?cursor=0", "", true, 400}, {"s1/turns?after=0&cursor=wrong", "", true, 400},
		{"s1/events?after=0", "", true, 400}, {"s1/events?cursor=one&cursor=two", "", true, 400},
		{"s1/turns?after=0&host=local&host=x", "", true, 400}, {"s1%09/events", "", true, 400},
	} {
		req := httptest.NewRequest("GET", "/api/v1/sessions/"+tc.path, nil)
		if tc.auth {
			req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != tc.want || w.Header().Get("Access-Control-Allow-Origin") != "" || strings.Contains(w.Body.String(), "hello api") {
			t.Errorf("%s: %d %s", tc.path, w.Code, w.Body.String())
		}
	}
}

func TestServeTurnsExactIdentityLocalAndPeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	srv, fm, mu, sessions := newTestServer(t, true)
	const tok = "test-secret-token-0123456789abcdef"

	dir := t.TempDir()
	writeTurn := func(name, text string) string {
		p := dir + "/" + name + ".jsonl"
		if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"type":"user","message":{"role":"user","content":%q}}`+"\n", text)), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	p1 := (*sessions)[0].File
	p10 := writeTurn("s10", "secret s10")
	p2 := writeTurn("s2", "secret s2")

	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	// Exact local Session succeeds for both Web UI and SDK recent query shape.
	w := get("s1/turns?limit=20&tools=summary&host=local")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"s1"`) || !strings.Contains(w.Body.String(), "hello api") || strings.Contains(w.Body.String(), "resolved_id") {
		t.Fatalf("exact local turns: %d %s", w.Code, w.Body.String())
	}

	// Unique prefix must NOT masquerade as the requested ID.
	for _, path := range []string{"s/turns?limit=20&tools=summary&host=local", "s/turns?limit=20"} {
		w := get(path)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "hello api") {
			t.Fatalf("unique local prefix %s: %d %s", path, w.Code, w.Body.String())
		}
	}

	// Multiple prefix matches -> 404; duplicate exact ID -> 400.
	mu.Lock()
	*sessions = []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
		{Details: session.Details{ID: "s2", Harness: "claude"}, Format: "claude", File: p2},
	}
	mu.Unlock()
	if w := get("s/turns?limit=20&tools=summary&host=local"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "secret") || strings.Contains(w.Body.String(), "hello api") {
		t.Fatalf("multiple local prefix: %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	*sessions = []session.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
		{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p2},
	}
	mu.Unlock()
	if w := get("s1/turns?limit=20&tools=summary&host=local"); w.Code != http.StatusBadRequest {
		t.Fatalf("duplicate exact local ID: %d %s", w.Code, w.Body.String())
	}

	// Stale local ID: s1 removed (both transcript and live pane) while s10 remains
	// must return 404, never s10.
	fm.mu.Lock()
	fm.inv.Panes = []mux.Pane{{ID: "%1", SessionID: "s10", Locator: "work:1.0", Location: fm.inv.Origin, Cmd: "claude"}}
	fm.inv.LiveSessions = map[string]mux.Pane{"s10": fm.inv.Panes[0]}
	fm.mu.Unlock()
	mu.Lock()
	*sessions = []session.Session{
		{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10},
	}
	mu.Unlock()
	if w := get("s1/turns?limit=20&tools=summary&host=local"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "secret s10") {
		t.Fatalf("stale local ID matched s10: %d %s", w.Code, w.Body.String())
	}

	// Peer (SSH) exact identity on /turns: unique prefix, multiple, stale.
	newSSHPeerServer := func(reported []wire.Session) *Server {
		t.Helper()
		host := config.Host{Name: "worker", Transport: "ssh worker"}
		peerSvc := service.New(service.Options{
			Mux:           mux.New("none"),
			LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none", Hosts: []config.Host{host}}, nil },
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				return wire.Report{SchemaVersion: wire.SchemaVersion, Sessions: reported}, nil
			},
		})
		s, err := New(Options{Service: peerSvc, Token: tok, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	peerGet := func(target *Server, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		target.ServeHTTP(w, req)
		return w
	}

	sshUnique := newSSHPeerServer([]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}})
	if w := peerGet(sshUnique, "s/turns?limit=20&tools=summary&host=worker"); w.Code != http.StatusNotFound {
		t.Fatalf("peer unique prefix: %d %s", w.Code, w.Body.String())
	}
	sshMulti := newSSHPeerServer([]wire.Session{
		{Details: session.Details{ID: "s1", Harness: "claude"}},
		{Details: session.Details{ID: "s2", Harness: "claude"}},
	})
	if w := peerGet(sshMulti, "s/turns?limit=20&tools=summary&host=worker"); w.Code != http.StatusNotFound {
		t.Fatalf("peer multiple prefix: %d %s", w.Code, w.Body.String())
	}
	sshStale := newSSHPeerServer([]wire.Session{{Details: session.Details{ID: "s10", Harness: "claude"}}})
	if w := peerGet(sshStale, "s1/turns?limit=20&tools=summary&host=worker"); w.Code != http.StatusNotFound {
		t.Fatalf("peer stale ID matched s10: %d %s", w.Code, w.Body.String())
	}

	// Peer (Relay) end-to-end exact identity on /turns over in-memory WebSocket pipe:
	// exact, unique prefix, multiple, duplicate exact, stale before/after refresh.
	var relayMu sync.Mutex
	var relayLocal []session.Session
	var relayReported []wire.Session
	var relayAlias map[string]string
	relayPeerSvc := service.New(service.Options{
		LocalOnly:  true,
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			relayMu.Lock()
			defer relayMu.Unlock()
			return append([]session.Session(nil), relayLocal...)
		},
	})
	lnCh := make(chan net.Conn, 1)
	var lnOnce sync.Once
	ln := servePipeListener{ch: lnCh, closeFn: func() { lnOnce.Do(func() { close(lnCh) }) }}
	wsSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		pc := peerlink.NewConn(ws, peerlink.Handlers{OnRPC: func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
			switch method {
			case peerlink.MethodReport:
				relayMu.Lock()
				rep := append([]wire.Session(nil), relayReported...)
				relayMu.Unlock()
				return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "node-mac", Sessions: rep}, nil
			case peerlink.MethodTurns:
				var req peerlink.TurnsReq
				if err := json.Unmarshal(payload, &req); err != nil {
					return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
				}
				relayMu.Lock()
				resolved := relayAlias[req.SessionID]
				relayMu.Unlock()
				lookupID := req.SessionID
				if resolved != "" {
					lookupID = resolved
				}
				turns, ls, err := relayPeerSvc.ReadTurnsWithOptions(ctx, lookupID, service.TurnOptions{
					Limit: req.Limit, IncludeTools: req.IncludeTools, IncludeStatus: !req.HistoryOnly, TraceSummary: req.TraceSummary,
				})
				if err != nil {
					code, msg := service.ClassifyServiceErr(err)
					return nil, &peerlink.RPCError{Code: code, Message: msg}
				}
				return peerlink.TurnsRes{Turns: turns, LiveStatus: ls, ResolvedID: resolved}, nil
			default:
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInternal, Message: method}
			}
		}})
		defer pc.Close()
		_ = pc.Run(r.Context())
	})}
	go func() { _ = wsSrv.Serve(ln) }()
	t.Cleanup(func() { _ = wsSrv.Close(); _ = ln.Close() })
	ws, _, err := (&websocket.Dialer{
		NetDialContext: func(context.Context, string, string) (net.Conn, error) {
			c, s := net.Pipe()
			lnCh <- s
			return c, nil
		},
	}).Dial("ws://pipe.local/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	gwConn := peerlink.NewConn(ws, peerlink.Handlers{})
	t.Cleanup(func() { _ = gwConn.Close() })
	go func() { _ = gwConn.Run(t.Context()) }()

	gwSvc := service.New(service.Options{
		Mux:           mux.New("none"),
		LoadConfig:    func() (config.Config, error) { return config.Config{Mux: "none", NodeID: "gateway"}, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	unregister, err := gwSvc.ActivateRelayPeer("mac", "node-mac", true, gwConn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	gwSrv, err := New(Options{Service: gwSvc, Token: tok, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	setRelay := func(local []session.Session, reported []wire.Session) {
		relayMu.Lock()
		relayLocal = local
		relayReported = reported
		relayMu.Unlock()
		gwSvc.ApplyRelayReport("mac", gwConn, wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "node-mac", Sessions: reported})
	}

	setRelay(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}},
		[]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if w := peerGet(gwSrv, "s1/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"mac/s1"`) || !strings.Contains(w.Body.String(), "hello api") || strings.Contains(w.Body.String(), "resolved_id") {
		t.Fatalf("relay exact turns: %d %s", w.Code, w.Body.String())
	}
	// Relay provisional launch alias: both initial resolution and subsequent cached-alias
	// reads must emit resolved_id atomically and never echo the noncanonical ID as exact.
	relayMu.Lock()
	relayAlias = map[string]string{"provisional-1": "s1"}
	relayMu.Unlock()
	setRelay(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}},
		[]wire.Session{
			{Details: session.Details{ID: "provisional-1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	)
	for _, step := range []string{"initial", "cached-alias"} {
		w := peerGet(gwSrv, "provisional-1/turns?limit=20&tools=summary&host=mac")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"id":"mac/provisional-1"`) || !strings.Contains(w.Body.String(), `"resolved_id":"mac/s1"`) || !strings.Contains(w.Body.String(), "hello api") {
			t.Fatalf("relay launch alias (%s): %d %s", step, w.Code, w.Body.String())
		}
	}
	relayMu.Lock()
	relayAlias = nil
	relayMu.Unlock()
	setRelay(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1}},
		[]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if w := peerGet(gwSrv, "s/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "hello api") {
		t.Fatalf("relay unique prefix: %d %s", w.Code, w.Body.String())
	}
	setRelay(
		[]session.Session{
			{Details: session.Details{ID: "s1", Harness: "claude"}, Format: "claude", File: p1},
			{Details: session.Details{ID: "s2", Harness: "claude"}, Format: "claude", File: p2},
		},
		[]wire.Session{
			{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "s2", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	)
	if w := peerGet(gwSrv, "s/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusNotFound {
		t.Fatalf("relay multiple prefix: %d %s", w.Code, w.Body.String())
	}
	// Stale relay ID before report refresh: gateway still caches s1 while peer only has s10.
	setRelay(
		[]session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}},
		[]wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if w := peerGet(gwSrv, "s1/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "secret s10") {
		t.Fatalf("relay stale before refresh matched s10: %d %s", w.Code, w.Body.String())
	}
	// Stale relay ID after report refresh.
	setRelay(
		[]session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}},
		[]wire.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
	)
	if w := peerGet(gwSrv, "s1/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "secret s10") {
		t.Fatalf("relay stale after refresh matched s10: %d %s", w.Code, w.Body.String())
	}
	// Duplicate exact ID on relay -> 400 Bad Request.
	setRelay(
		[]session.Session{{Details: session.Details{ID: "s10", Harness: "claude"}, Format: "claude", File: p10}},
		[]wire.Session{
			{Details: session.Details{ID: "s10", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
			{Details: session.Details{ID: "s10", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
		},
	)
	if w := peerGet(gwSrv, "s10/turns?limit=20&tools=summary&host=mac"); w.Code != http.StatusBadRequest {
		t.Fatalf("relay duplicate exact: %d %s", w.Code, w.Body.String())
	}
}

type servePipeListener struct {
	ch      chan net.Conn
	closeFn func()
}

func (l servePipeListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l servePipeListener) Close() error   { l.closeFn(); return nil }
func (l servePipeListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

func TestServeHistoryPageStrictAndSameSizeRewrite(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	srv, _, _, rows := newTestServer(t, true)
	const tok = "test-secret-token-0123456789abcdef"
	path := (*rows)[0].File

	get := func(query string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s1/turns?"+query, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		return w
	}

	const (
		line1   = `{"type":"user","message":{"role":"user","content":"aaaa"}}` + "\n"
		line2   = `{"type":"user","message":{"role":"user","content":"bbbb"}}` + "\n"
		partial = `{"type":"user","message":{"role":"user","content":"pend`
	)
	fixedTime := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	if err := os.WriteFile(path, []byte(line1+partial), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	// Append-pending partial tail returns only committed line1.
	w := get("after=0&limit=10")
	var p1 peerlink.HistoryPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p1) != nil || len(p1.Turns) != 1 || p1.Turns[0].Text != "aaaa" || p1.More {
		t.Fatalf("partial tail page: %d %s", w.Code, w.Body.String())
	}

	// Completing the second line resumes cleanly from p1.Cursor.
	if err := os.WriteFile(path, []byte(line1+line2), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	w = get("after=" + p1.Cursor + "&limit=10")
	var p2 peerlink.HistoryPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &p2) != nil || len(p2.Turns) != 1 || p2.Turns[0].Text != "bbbb" {
		t.Fatalf("resumed page: %d %s", w.Code, w.Body.String())
	}

	// Same-size rewrite with preserved mtime must return 409 history_changed.
	rewritten := strings.Replace(line1, "aaaa", "xxxx", 1) + line2
	if err := os.WriteFile(path, []byte(rewritten), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if w := get("after=" + p1.Cursor + "&limit=10"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"history_changed"`) {
		t.Fatalf("same-size rewrite: %d %s", w.Code, w.Body.String())
	}

	// Interior malformed line amid valid rows must fail with no success cursor.
	if err := os.WriteFile(path, []byte(line1+"{broken}\n"+line2), 0o600); err != nil {
		t.Fatal(err)
	}
	if w := get("after=0&limit=10"); w.Code == http.StatusOK || strings.Contains(w.Body.String(), `"cursor"`) {
		t.Fatalf("interior malformed returned cursor: %d %s", w.Code, w.Body.String())
	}
}

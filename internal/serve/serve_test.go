package serve

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/webtheme"
)

type stubMux struct {
	mu          sync.Mutex
	inv         mux.Inventory
	focused     []string
	focusedLocs []mux.Location
	opened      []string
	sendErr     error
	sent        []string
	closed      []string
	moved       []string
	screen      string
}

func (f *stubMux) Active() bool     { return true }
func (f *stubMux) HasWindows() bool { return true }
func (f *stubMux) Panes() []mux.Pane {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.inv.Panes)
}
func (f *stubMux) Inventory() (mux.Inventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inv, nil
}
func (f *stubMux) Focus(w string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.focused = append(f.focused, w)
	return nil
}
func (f *stubMux) Open(_, _, cmd, sessionID, _ string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, sessionID+":"+cmd)
	return nil
}
func (f *stubMux) Send(id, text string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, id+":"+text)
	return f.sendErr
}
func (f *stubMux) Interrupt(string) error      { return nil }
func (f *stubMux) PaneTail(string, int) string { return "" }
func (f *stubMux) ReadScreen(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screen, nil
}
func (f *stubMux) MoveWindow(id, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moved = append(f.moved, id+"->"+target)
	return nil
}
func (f *stubMux) FocusLocation(loc mux.Location) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.focusedLocs = append(f.focusedLocs, loc)
	return "%9", nil
}
func (f *stubMux) NewPane(mux.Location, string) error { return nil }
func (f *stubMux) CloseWindow(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, id)
	return nil
}

func newTestServer(t *testing.T, readOnly bool) (*Server, *stubMux, *sync.Mutex, *[]session.Session) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	transcript := filepath.Join(workDir, "s1.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"role":"user","content":"hello api"},"timestamp":"2026-12-13T10:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var mu sync.Mutex
	sessions := []session.Session{{
		Details:   session.Details{ID: "s1", Harness: "claude", Title: "HTTP API Test", Dir: workDir, Last: now},
		Format:    "claude",
		File:      transcript,
		TurnState: "working",
		TurnAt:    now,
	}}
	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	fm := &stubMux{
		inv: mux.Inventory{
			Scope:    "tmux:serve-test",
			Complete: true,
			Origin:   loc,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"s1"}}},
			Panes:    []mux.Pane{{ID: "%1", SessionID: "s1", Locator: "work:1.0", Location: loc, Cmd: "claude"}},
			LiveSessions: map[string]mux.Pane{
				"s1": {ID: "%1", SessionID: "s1", Locator: "work:1.0", Location: loc, Cmd: "claude"},
			},
		},
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(sessions)
		},
		SetPermissions: func(_ context.Context, _ config.Config, _ mux.Multiplexer, _ session.Session, _ string) error {
			return nil
		},
		PollInterval: 30 * time.Millisecond,
	})
	srv, err := New(Options{
		Service:   svc,
		Token:     "test-secret-token-0123456789abcdef",
		ReadOnly:  readOnly,
		EnableUI:  true,
		PingEvery: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, fm, &mu, &sessions
}

func TestIsLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:7742", "localhost:7742", "[::1]:7742"} {
		if !IsLoopbackAddr(ok) {
			t.Errorf("IsLoopbackAddr(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"0.0.0.0:7742", ":7742", "100.64.0.10:7742", "192.168.1.5:7742"} {
		if IsLoopbackAddr(bad) {
			t.Errorf("IsLoopbackAddr(%q) = true, want false", bad)
		}
	}
}

func TestServeAuthOriginReadOnlyAndEndpoints(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	// UI shell serves at / without auth (never leaks session data).
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "ax serve") || !strings.Contains(body, `id="locations-pane"`) || !strings.Contains(body, `id="col-header"`) {
		t.Fatalf("GET / = %d", rec.Code)
	}

	// Unauthenticated API request must fail with 401.
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/sessions", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/v1/sessions = %d, want 401", rec.Code)
	}

	// Cookie auth flow via POST /api/v1/auth.
	authReq := httptest.NewRequest("POST", "/api/v1/auth", strings.NewReader(`{"token":"`+tok+`"}`))
	authRec := httptest.NewRecorder()
	srv.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth = %d: %s", authRec.Code, authRec.Body.String())
	}
	cookies := authRec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != authCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly auth cookie, got %+v", cookies)
	}

	// Authenticated GET /api/v1/sessions via cookie.
	req := httptest.NewRequest("GET", "/api/v1/sessions", nil)
	req.AddCookie(cookies[0])
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions = %d: %s", rec.Code, rec.Body.String())
	}
	var snap service.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil || len(snap.Sessions) != 1 {
		t.Fatalf("unexpected sessions payload: %s (err=%v)", rec.Body.String(), err)
	}
	if len(snap.Keys) == 0 || len(snap.Columns) == 0 || len(snap.Harnesses) == 0 {
		t.Fatalf("expected Snapshot UI metadata (keys/columns/harnesses), got %+v", snap)
	}

	// Cross-origin CSRF mutation must be rejected with 403.
	csrfReq := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/sessions/s1/send", strings.NewReader(`{"text":"pwn"}`))
	csrfReq.Header.Set("Authorization", "Bearer "+tok)
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfRec := httptest.NewRecorder()
	srv.ServeHTTP(csrfRec, csrfReq)
	if csrfRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", csrfRec.Code)
	}

	// Valid Bearer mutation endpoints succeed.
	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7742"+path, bytes.NewBufferString(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	if w := do("GET", "/api/v1/sessions/s1/turns?limit=5", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello api") {
		t.Fatalf("turns = %d: %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/search?q=hello", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "s1") {
		t.Fatalf("search = %d: %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/locations", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "work / api") {
		t.Fatalf("locations = %d: %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/api/v1/adapters", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "claude") {
		t.Fatalf("adapters = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/sessions/s1/focus", ""); w.Code != http.StatusOK || len(fm.focused) != 1 {
		t.Fatalf("focus = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/sessions/s1/send", `{"text":"go ahead","enter":true}`); w.Code != http.StatusOK || len(fm.sent) != 1 {
		t.Fatalf("send = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/sessions/s1/permissions", `{"mode":"on","run_id":"old-run"}`); w.Code == http.StatusOK {
		t.Fatal("permissions followed an expired supervisor selection")
	}
	if w := do("POST", "/api/v1/sessions/s1/permissions", `{"mode":"on"}`); w.Code != http.StatusOK {
		t.Fatalf("permissions = %d: %s", w.Code, w.Body.String())
	}
	if w := do("PATCH", "/api/v1/sessions/s1", `{"name":"API Renamed"}`); w.Code != http.StatusOK {
		t.Fatalf("patch = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/sessions/s1/move", `{"destination":{"instance":"1","session_id":"$2","session":"other"}}`); w.Code != http.StatusOK || len(fm.moved) != 1 {
		t.Fatalf("move = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/locations/focus", `{"location":{"instance":"1","session_id":"$1","window_id":"@1"}}`); w.Code != http.StatusOK || len(fm.focusedLocs) != 1 {
		t.Fatalf("focus location = %d: %s", w.Code, w.Body.String())
	}
	if w := do("POST", "/api/v1/locations/action", `{"scope":"tmux:serve-test","location":{"instance":"1","session_id":"$1","window_id":"@1"},"verb":"forget"}`); w.Code != http.StatusOK {
		t.Fatalf("forget location = %d: %s", w.Code, w.Body.String())
	}
	if w := do("DELETE", "/api/v1/sessions/s1", ""); w.Code != http.StatusOK || len(fm.closed) != 1 {
		t.Fatalf("delete = %d: %s", w.Code, w.Body.String())
	}

	// Read-only server must reject mutations with 403 while allowing reads.
	roSrv, _, _, _ := newTestServer(t, true)
	roReq := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/sessions/s1/send", strings.NewReader(`{"text":"nope"}`))
	roReq.Header.Set("Authorization", "Bearer "+tok)
	roRec := httptest.NewRecorder()
	roSrv.ServeHTTP(roRec, roReq)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("read-only mutation = %d, want 403", roRec.Code)
	}
}

func TestManagedLocationAndPreferenceHTTP(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	// The previous LiveSessions report still identifies an unmanaged pane.
	fm.inv.Panes[0].Managed = true
	const target = `{"instance":"1","session_id":"$1","window_id":"@1"}`
	for _, tc := range []struct{ path, body string }{
		{"locations/focus", `{"location":` + target + `}`},
		{"locations/action", `{"location":` + target + `,"verb":"close"}`},
		{"locations/action", `{"location":{"instance":"1","session_id":"$1"},"verb":"rename","value":"new"}`},
		{"sessions/s1/move", `{"destination":` + target + `,"run_id":"old"}`},
		{"sessions/s1/move", `{"destination":` + target + `,"preference_only":true}`},
		{"sessions/s1/move", `{"destination":{"instance":"1","session_id":"$1"},"preference_only":true,"run_id":"old"}`},
	} {
		r := httptest.NewRequest("POST", "/api/v1/"+tc.path, strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest || len(fm.focusedLocs) != 0 {
			t.Errorf("%s %s: %d %s", tc.path, tc.body, w.Code, w.Body)
		}
	}
}

func TestServeSSELiveEvents(t *testing.T) {
	srv, _, mu, sessions := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE response: status=%d ct=%q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	sc := bufio.NewScanner(resp.Body)
	readEvent := func() string {
		for sc.Scan() {
			line := sc.Text()
			if ev, ok := strings.CutPrefix(line, "event: "); ok {
				return ev
			}
		}
		return ""
	}
	if ev := readEvent(); ev != service.EventSnapshot {
		t.Fatalf("first SSE event = %q, want %q", ev, service.EventSnapshot)
	}

	mu.Lock()
	(*sessions)[0].TurnState = "blocked"
	(*sessions)[0].TurnAt = time.Now().UTC().Add(time.Second)
	mu.Unlock()
	srv.svc.NotifyRefresh()

	if ev := readEvent(); ev != service.EventSessionNeedsInput {
		t.Fatalf("second SSE event = %q, want %q", ev, service.EventSessionNeedsInput)
	}
}

func TestWebUITaxonomyPurge(t *testing.T) {
	assets := map[string]string{
		"index.html": string(uiHTML),
	}
	entries, err := fs.ReadDir(uiJSFS, "ui/js")
	if err != nil {
		t.Fatalf("read embedded ui/js: %v", err)
	}
	if len(entries) < 5 {
		t.Fatalf("expected modular ES files under ui/js, got %d", len(entries))
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		b, err := fs.ReadFile(uiJSFS, "ui/js/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		assets["js/"+e.Name()] = string(b)
	}
	banned := []string{
		"Multiplexer workspaces",
		"Collapse all workspaces",
		"Expand all workspaces",
		"Create new workspace",
		"Live workspace",
		"Closed workspace",
		"Multiplexer workspace",
		"Default workspace",
		`meta: "workspace"`,
		"Target Canvas",
		"TARGET CANVAS",
		"no other live parents",
		"parent Location",
		"empty parent or Target",
	}
	for name, body := range assets {
		for _, term := range banned {
			if strings.Contains(body, term) {
				t.Errorf("%s still contains banned mux/internal term %q", name, term)
			}
		}
	}
}

func TestProjectPatchExactLocal(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		srv, _, _, _ := newTestServer(t, readOnly)
		patch := func(id, value string, want int) {
			t.Helper()
			body := `{"exact_local":true,"add_labels":["project=` + value + `"]}`
			req := httptest.NewRequest("PATCH", "/api/v1/sessions/"+id, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("patch %s: %d %s", id, rec.Code, rec.Body)
			}
		}
		if readOnly {
			patch("s1", "blocked", http.StatusForbidden)
			if len(meta.Load("s1").Labels) != 0 {
				t.Fatal("read-only mutation")
			}
			continue
		}
		patch("s", "prefix", http.StatusNotFound)
		patch("s1?host=peer", "peer", http.StatusBadRequest)
		if len(meta.Load("s1").Labels) != 0 {
			t.Fatal("non-exact mutation")
		}
		patch("s1?host=local", "Lab:Case Study", http.StatusOK)
		if got := session.LabelValue(meta.Load("s1").Labels, "project"); got != "Lab:Case Study" {
			t.Fatalf("wrong project %q", got)
		}
		patch("s1", "", http.StatusOK)
		if session.HasLabel(meta.Load("s1").Labels, "project") {
			t.Fatal("blank did not clear project")
		}
	}
}

func TestServeModularJSAssets(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	for _, p := range []string{"/assets/js/main.js", "/assets/js/state.js", "/assets/js/locations.js", "/assets/js/sessions.js", "/assets/js/target.js", "/assets/js/modals.js", "/assets/js/settings.js", "/assets/js/events.js"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
			t.Fatalf("GET %s Content-Type = %q", p, ct)
		}
	}
	for _, bad := range []string{"/assets/js/missing.js", "/assets/js/..%2Findex.html", "/assets/js/app.css"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", bad, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", bad, rec.Code)
		}
	}
}

func TestChatEntryPointAndVersionedAssets(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	get := func(path, encoding, match string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Accept-Encoding", encoding)
		req.Header.Set("If-None-Match", match)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	page := get("/s/s1", "", "")
	markup := page.Body.String()
	prefix := "/assets/" + embeddedUI().prefix
	csp := page.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") || strings.Contains(csp, "unsafe-eval") {
		t.Fatalf("unexpected UI CSP header: %q", csp)
	}
	if page.Code != 200 || !strings.Contains(markup, "<title>AgentSwitch "+build.Display()+"</title>") ||
		!strings.Contains(markup, prefix+"js/main.js") || !strings.Contains(markup, prefix+"app.css") ||
		!strings.Contains(markup, prefix+"js/diagrams.js") ||
		strings.Contains(markup, "xterm") || strings.Contains(markup, "addon-fit") || strings.Contains(markup, "mermaid") {
		t.Fatal("chat entry point missing build, versioned modules, or eagerly loading heavy vendor assets")
	}
	for _, file := range []string{"js/target.js", "js/events.js", "js/diagrams.js", "app.css", "xterm.js", "addon-fit.js", "xterm.css", "mermaid.min.js"} {
		plain := get("/assets/"+file, "identity", "")
		res := get(prefix+file, "br, gzip", plain.Header().Get("ETag"))
		if res.Code != 200 || res.Header().Get("Content-Encoding") != "gzip" ||
			!strings.Contains(res.Header().Get("Cache-Control"), "immutable") ||
			strings.Contains(plain.Header().Get("Cache-Control"), "immutable") ||
			!slices.Contains(res.Header().Values("Vary"), "Accept-Encoding") {
			t.Fatalf("%s: %d %v", file, res.Code, res.Header())
		}
		reader, err := gzip.NewReader(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(reader)
		reader.Close()
		if err != nil || !bytes.Equal(got, plain.Body.Bytes()) {
			t.Fatalf("%s compressed bytes: %v", file, err)
		}
		if cached := get(prefix+file, "gzip", res.Header().Get("ETag")); cached.Code != 304 || cached.Body.Len() != 0 {
			t.Fatalf("%s was sent again", file)
		}
	}
	if res := get("/assets/stale/js/main.js", "gzip", ""); res.Code != 404 {
		t.Fatal("served different content under a stale immutable path")
	}
}

func TestActiveSessionSubscriberDoesNotChangeSharedArchive(t *testing.T) {
	var archived service.SessionView
	archived.Key, archived.Archived = "studio/old", true
	full := service.Event{Type: service.EventSnapshot, Snapshot: &service.Snapshot{
		Sessions: []service.SessionView{{Key: "studio/active"}, archived},
	}}
	active := activeSessionEvent(full)
	if len(full.Snapshot.Sessions) != 2 || len(active.Snapshot.Sessions) != 1 || active.Snapshot.Sessions[0].Key != "studio/active" {
		t.Fatal("unexpected filtered snapshot")
	}
	delta := service.Event{Type: service.EventSessionUpdated, SessionID: archived.Key, Session: &archived}
	if got := activeSessionEvent(delta); got.Type != service.EventSessionRemoved || got.SessionID != archived.Key || got.Session != nil || delta.Session == nil {
		t.Fatal("archive did not remove the active row")
	}
	archived.Archived = false
	if got := activeSessionEvent(delta); got.Type != service.EventSessionUpdated || got.Session == nil {
		t.Fatal("unarchive did not restore the active row")
	}
}

type restoringMux struct {
	*stubMux
	saved mux.Location
	req   mux.AgentPlacement
	focus bool
}

func (m *restoringMux) RestoreWindow(loc mux.Location, req mux.AgentPlacement, focus bool) error {
	m.saved, m.req, m.focus = loc, req, focus
	return nil
}

func TestSessionKeyVisitRestoreAndOwnerHTTP(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	do := func(method, path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	do("POST", "sessions/peer%2Fs1/visit", "", 400)
	do("POST", "sessions/s1/send?host=peer", "{}", 400)
	do("DELETE", "sessions/peer%2Fs1", "", 400)
	do("GET", "sessions/s1/target?host=peer", "", 404)
	do("POST", "locations", "{\"mux\":\"missing\",\"name\":\"work\"}", 400)
	if !meta.OpenedAt("s1").IsZero() || len(fm.sent)+len(fm.closed) != 0 {
		t.Fatal("mutated local Session")
	}
	do("POST", "sessions/s1/visit", "", 200)
	if meta.OpenedAt("s1").IsZero() {
		t.Fatal("visit not recorded")
	}

	m := &restoringMux{stubMux: fm}
	fm.inv.Panes = nil
	fm.inv.LiveSessions = nil
	srv.svc = service.New(service.Options{Mux: m, LoadConfig: func() (config.Config, error) { return config.Default(), nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "saved", Harness: "claude"}}}
	}})
	dst := mux.Location{Instance: "old", SessionID: "$1", Session: "work", WindowID: "@7", Window: "saved"}
	_, err := mux.EditLocationHistory(fm.inv.Scope, func(records map[string]mux.LocationRecord) bool {
		records[dst.Key()] = mux.LocationRecord{Location: dst, Agents: []string{"saved"}, Latest: []string{"saved"}}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	do("POST", "sessions/saved/resume", "{\"restore_target\":true,\"no_focus\":true}", 200)
	if m.saved != dst || m.req.Agent != "saved" || m.req.Command == "" || m.focus || len(fm.opened) != 0 {
		t.Fatal(m.saved, m.req, m.focus)
	}
}

func TestServeUIPrefsAndSharedColumnRegistry(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	req := httptest.NewRequest("GET", "/api/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions = %d %s", rec.Code, rec.Body.String())
	}
	var snap service.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	foundYolo := false
	for _, col := range snap.ColumnRegistry {
		if col.Key == "yolo" {
			foundYolo = true
			if col.Header != "YOLO" || col.Label != "YOLO" || col.Width != 4 {
				t.Fatalf("unexpected yolo column metadata: %+v", col)
			}
		}
	}
	if !foundYolo || len(snap.ColumnSettings) == 0 {
		t.Fatalf("missing shared column registry/settings: foundYolo=%v settings=%d", foundYolo, len(snap.ColumnSettings))
	}

	patchBody := `{"layout":"side-by-side","groupBy":"host","locationsGroupBy":"mux","hideClosedLocations":true,"sortCol":"yolo","sortDesc":false,"columns":[{"key":"yolo","visible":true,"width":5},{"key":"name","visible":true,"width":32}]}`
	patchReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(patchBody))
	patchReq.Header.Set("Authorization", "Bearer "+tok)
	patchRec := httptest.NewRecorder()
	srv.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/ui-prefs = %d %s", patchRec.Code, patchRec.Body.String())
	}

	badReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"layout":"diagonal"}`))
	badReq.Header.Set("Authorization", "Bearer "+tok)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid PATCH /api/v1/ui-prefs = %d, want 400", badRec.Code)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/api/v1/sessions", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	srv.ServeHTTP(rec2, req2)
	var snap2 service.Snapshot
	if err := json.Unmarshal(rec2.Body.Bytes(), &snap2); err != nil {
		t.Fatal(err)
	}
	if snap2.Layout != "side-by-side" || snap2.UIPrefs.GroupBy != "host" || snap2.UIPrefs.LocationsGroupBy != "mux" || !snap2.UIPrefs.HideClosedLocations || snap2.ColWidths["yolo"] != 5 {
		t.Fatalf("persisted ui_prefs not reflected in snapshot: layout=%q prefs=%+v widths=%+v", snap2.Layout, snap2.UIPrefs, snap2.ColWidths)
	}

	roSrv, _, _, _ := newTestServer(t, true)
	roReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"layout":"stacked"}`))
	roReq.Header.Set("Authorization", "Bearer "+tok)
	roRec := httptest.NewRecorder()
	roSrv.ServeHTTP(roRec, roReq)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("read-only PATCH /api/v1/ui-prefs = %d, want 403", roRec.Code)
	}
}

func TestWebThemeProfilesAndSelection(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("AX_CONFIG", filepath.Join(cfgDir, "config.toml"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	themesDir := filepath.Join(cfgDir, "themes")
	if err := os.MkdirAll(themesDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(themesDir, "my-custom.toml"), []byte("name = \"My Custom\"\nappearance = \"dark\"\n[colors]\nbg = \"#10121a\"\naccent = \"#88c0d0\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, _, _, _ := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	patchReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"webTheme":"tokyo-night"}`))
	patchReq.Header.Set("Authorization", "Bearer "+tok)
	patchRec := httptest.NewRecorder()
	srv.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH tokyo-night = %d %s", patchRec.Code, patchRec.Body.String())
	}

	patchCustom := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"webTheme":"my-custom"}`))
	patchCustom.Header.Set("Authorization", "Bearer "+tok)
	patchCustomRec := httptest.NewRecorder()
	srv.ServeHTTP(patchCustomRec, patchCustom)
	if patchCustomRec.Code != http.StatusOK {
		t.Fatalf("PATCH my-custom = %d %s", patchCustomRec.Code, patchCustomRec.Body.String())
	}

	badReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"webTheme":"nonexistent-theme"}`))
	badReq.Header.Set("Authorization", "Bearer "+tok)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("unknown webTheme PATCH = %d, want 400", badRec.Code)
	}

	autoReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"webThemeAuto":true,"webThemeRandom":true,"webThemeDark":"og-steam","webThemeLight":"win95"}`))
	autoReq.Header.Set("Authorization", "Bearer "+tok)
	autoRec := httptest.NewRecorder()
	srv.ServeHTTP(autoRec, autoReq)
	if autoRec.Code != http.StatusOK {
		t.Fatalf("PATCH webThemeAuto = %d %s", autoRec.Code, autoRec.Body.String())
	}

	badDarkReq := httptest.NewRequest("PATCH", "/api/v1/ui-prefs", strings.NewReader(`{"webThemeDark":"missing-dark"}`))
	badDarkReq.Header.Set("Authorization", "Bearer "+tok)
	badDarkRec := httptest.NewRecorder()
	srv.ServeHTTP(badDarkRec, badDarkReq)
	if badDarkRec.Code != http.StatusBadRequest {
		t.Fatalf("unknown webThemeDark PATCH = %d, want 400", badDarkRec.Code)
	}

	getReq := httptest.NewRequest("GET", "/api/v1/sessions", nil)
	getReq.Header.Set("Authorization", "Bearer "+tok)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions = %d %s", getRec.Code, getRec.Body.String())
	}
	var snap service.Snapshot
	if err := json.Unmarshal(getRec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.WebTheme.Active != "my-custom" || len(snap.WebTheme.Profiles) != len(webtheme.BuiltInProfiles())+1 || !strings.HasSuffix(snap.WebTheme.ThemesDir, "themes") {
		t.Fatalf("unexpected web_theme snapshot: active=%q profiles=%d dir=%q", snap.WebTheme.Active, len(snap.WebTheme.Profiles), snap.WebTheme.ThemesDir)
	}
	if !snap.UIPrefs.WebThemeAuto || !snap.UIPrefs.WebThemeRandom || snap.UIPrefs.WebThemeDark != "og-steam" || snap.UIPrefs.WebThemeLight != "win95" {
		t.Fatalf("unexpected webThemeAuto prefs: %+v", snap.UIPrefs)
	}
}

func TestServeTurnsLiveStatus(t *testing.T) {
	srv, fm, mu, sessions := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	mu.Lock()
	transcriptPath := (*sessions)[0].File
	mu.Unlock()
	transcriptData := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-13T10:00:00Z","message":{"role":"user","content":"run tests"}}`,
		`{"type":"assistant","timestamp":"2026-12-13T10:00:02Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcriptData), 0o600); err != nil {
		t.Fatal(err)
	}
	fm.mu.Lock()
	fm.screen = "• Running tests (8s • esc to interrupt)\n  ↳ also check css layout\n› \n"
	fm.mu.Unlock()

	req := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?limit=20&tools=1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET turns = %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		ID         string              `json:"id"`
		Turns      []session.Turn      `json:"turns"`
		LiveStatus *session.LiveStatus `json:"live_status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.LiveStatus == nil {
		t.Fatalf("expected live_status in turns response, got %s", rec.Body.String())
	}
	if payload.LiveStatus.Phase != "working" || payload.LiveStatus.Summary != "Running: go test ./..." {
		t.Fatalf("unexpected live_status: %+v", payload.LiveStatus)
	}
	if len(payload.LiveStatus.Queued) != 1 || payload.LiveStatus.Queued[0] != "also check css layout" {
		t.Fatalf("unexpected queued messages: %+v", payload.LiveStatus.Queued)
	}

	fm.mu.Lock()
	fm.screen = "› \n"
	fm.mu.Unlock()
	mu.Lock()
	(*sessions)[0].TurnState = "stop"
	mu.Unlock()

	req2 := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?limit=20&tools=1", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	req2.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET idle turns = %d %s", rec2.Code, rec2.Body.String())
	}
	var idlePayload struct {
		LiveStatus *session.LiveStatus `json:"live_status"`
	}
	if err := json.Unmarshal(rec2.Body.Bytes(), &idlePayload); err != nil {
		t.Fatal(err)
	}
	if idlePayload.LiveStatus != nil {
		t.Fatalf("expected nil live_status for idle session, got %+v", idlePayload.LiveStatus)
	}
}

func TestServeForkEndpoint(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	srv, fm, mu, sessions := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	mu.Lock()
	workDir := (*sessions)[0].Dir
	transcriptPath := (*sessions)[0].File
	mu.Unlock()
	raw := `{"type":"user","uuid":"u1","timestamp":"2026-12-13T10:00:00Z","cwd":"` + filepath.ToSlash(workDir) + `","message":{"role":"user","content":"fork me"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-13T10:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"ready to fork"}]}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/api/v1/sessions/s1/fork", strings.NewReader(`{"harness":"claude","dir":`+strconvQuote(workDir)+`,"model":"claude-opus-4-6","name":"Forked via HTTP"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/sessions/s1/fork = %d %s", rec.Code, rec.Body.String())
	}
	var res service.ForkResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.ID == "" || res.Harness != "claude" || res.Model != "claude-opus-4-6" || !res.Launched || res.Messages != 2 {
		t.Fatalf("unexpected HTTP fork result: %+v", res)
	}
	fm.mu.Lock()
	openedCount := len(fm.opened)
	fm.mu.Unlock()
	if openedCount == 0 {
		t.Fatalf("expected stubMux.Open to be called on fork launch")
	}
}

func TestServeForkRequiresLossOptIn(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	srv, fm, _, sessions := newTestServer(t, false)
	const raw = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Bash","input":{"cmd":"false"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"failed"}]}}
`
	if err := os.WriteFile((*sessions)[0].File, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"", `,"allow_loss":false`, `,"allow_loss":true`} {
		req := httptest.NewRequest("POST", "/api/v1/sessions/s1/fork", strings.NewReader(`{"harness":"codex"`+field+`}`))
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		fm.mu.Lock()
		opened := len(fm.opened)
		fm.mu.Unlock()
		if field == `,"allow_loss":true` {
			var res service.ForkResult
			if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &res) != nil || len(res.Losses) == 0 || !res.Launched || opened != 1 {
				t.Fatalf("opted-in fork: %d %s, opened %d", rec.Code, rec.Body, opened)
			}
		} else if rec.Code < 400 || !strings.Contains(rec.Body.String(), "unsupported content") || opened != 0 {
			t.Fatalf("strict fork: %d %s, opened %d", rec.Code, rec.Body, opened)
		}
	}
}

func TestServeOMPFailureHistory(t *testing.T) {
	srv, _, mu, sessions := newTestServer(t, true)
	path := (*sessions)[0].File
	const start = `{"type":"session","id":"s1","cwd":"/example"}
{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"user","content":"Check the build"}}
{"type":"message","timestamp":"2026-01-01T00:00:02Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"read","name":"read","arguments":{"path":"example"}}],"stopReason":"toolUse"}}
`
	const failure = `{"type":"message","timestamp":"2026-01-01T00:00:03Z","message":{"role":"assistant","model":"small","provider":"old","stopReason":"error","errorStatus":429,"errorMessage":"You have reached your monthly allowance","credentialId":"private-credential","errorId":"private-id","content":[],"usage":{"input":3,"output":0}}}` + "\n"
	const recovery = `{"type":"model_change","model":"other/large"}
{"type":"message","timestamp":"2026-01-01T00:00:04Z","message":{"role":"user","content":"Try again"}}
{"type":"message","timestamp":"2026-01-01T00:00:05Z","message":{"role":"assistant","model":"large","provider":"other","stopReason":"stop","content":[{"type":"text","text":"Build passed"}]}}
`
	save := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		s := session.ParseByFormat("omp", path)
		s.Format, s.Harness = "omp", "omp"
		mu.Lock()
		(*sessions)[0] = *s
		mu.Unlock()
	}
	history := start + strings.Repeat(failure, 4)
	save(history)
	etags := map[string]string{}
	for _, recovered := range []bool{false, true} {
		if recovered {
			save(history + recovery)
		}
		for _, tools := range []string{"0", "summary", "1"} {
			req := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?tools="+tools, nil)
			req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
			req.Header.Set("If-None-Match", etags[tools])
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			var response struct {
				Turns        []session.Turn     `json:"turns"`
				Status       session.LiveStatus `json:"live_status"`
				TraceSummary bool               `json:"trace_summary"`
			}
			if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &response) != nil || strings.Contains(rec.Body.String(), "private-") || !response.Status.Empty() || response.TraceSummary != (tools == "summary") {
				t.Fatalf("tools=%s: %d %s", tools, rec.Code, rec.Body.String())
			}
			etags[tools] = rec.Header().Get("ETag")
			turns := response.Turns
			if recovered {
				if len(turns) < 2 || turns[len(turns)-2].Text != "Try again" || turns[len(turns)-1].Text != "Build passed" {
					t.Fatalf("later messages missing: %+v", turns)
				}
				turns = turns[:len(turns)-2]
			}
			first := 1
			if tools != "0" {
				first++ // tool trace
			}
			if len(turns) != first+4 {
				t.Fatalf("lost repeated failures: %+v", turns)
			}
			for _, turn := range turns[first:] {
				if turn.Role != "error" || turn.Text != "HTTP 429 You have reached your monthly allowance" || turn.Model != "small" || turn.Tokens == nil || turn.Tokens.In != 3 {
					t.Fatalf("wrong failure after switch: %+v", turn)
				}
			}
		}
	}
}

func TestServeTurnsIncludesStructuredTraceAndLiveGuts(t *testing.T) {
	srv, _, mu, sessions := newTestServer(t, false)
	const tok = "test-secret-token-0123456789abcdef"

	mu.Lock()
	transcriptPath := (*sessions)[0].File
	mu.Unlock()
	raw := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"trace test"}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"thinking","thinking":"Investigating trace extraction.\nChecking edge cases."},{"type":"tool_use","id":"tr1","name":"Bash","input":{"command":"go test ./..."}}]}}`,
		`{"type":"user","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tr1","content":"PASS"}]}}`,
		`{"type":"assistant","timestamp":"2026-12-16T05:00:03Z","message":{"role":"assistant","model":"claude-sonnet-4","content":[{"type":"tool_use","id":"tr2","name":"Read","input":{"file_path":"/work/trace.go"}}]}}`,
	}, "\n")
	if err := os.WriteFile(transcriptPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?limit=20&tools=1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET turns = %d %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Turns      []session.Turn      `json:"turns"`
		LiveStatus *session.LiveStatus `json:"live_status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Turns) != 2 || payload.Turns[1].Role != "trace" || len(payload.Turns[1].Trace) != 3 {
		t.Fatalf("unexpected trace turns: %+v", payload.Turns)
	}
	if payload.Turns[1].Trace[0].Kind != "thought" || !strings.Contains(payload.Turns[1].Trace[0].Text, "Checking edge cases.") {
		t.Fatalf("unexpected thought in HTTP trace: %+v", payload.Turns[1].Trace[0])
	}
	if payload.Turns[1].Trace[1].Output != "PASS" || payload.Turns[1].Trace[2].Status != "running" {
		t.Fatalf("unexpected tools in HTTP trace: %+v", payload.Turns[1].Trace)
	}
	if payload.LiveStatus == nil || !strings.Contains(payload.LiveStatus.Thinking, "Checking edge cases.") || len(payload.LiveStatus.Active) != 3 {
		t.Fatalf("unexpected live_status guts: %+v", payload.LiveStatus)
	}

	summaryReq := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?limit=20&tools=summary&status=0", nil)
	summaryReq.Header.Set("Authorization", "Bearer "+tok)
	summaryReq.Header.Set("If-None-Match", rec.Header().Get("ETag"))
	brief := httptest.NewRecorder()
	srv.ServeHTTP(brief, summaryReq)
	var summary struct {
		TraceSummary bool           `json:"trace_summary"`
		Turns        []session.Turn `json:"turns"`
	}
	if err := json.Unmarshal(brief.Body.Bytes(), &summary); err != nil || brief.Code != 200 || !summary.TraceSummary {
		t.Fatalf("summary = %d %s, %v", brief.Code, brief.Body.String(), err)
	}
	if len(summary.Turns) != len(payload.Turns) || summary.Turns[0].Text != "trace test" || len(summary.Turns[1].Trace) != 3 {
		t.Fatalf("missing messages or trace in summary: %+v", summary)
	}
	for i, item := range summary.Turns[1].Trace {
		full := payload.Turns[1].Trace[i]
		if item.Input != "" || item.Output != "" || item.Text != "" || item.Kind != full.Kind || item.ID != full.ID || item.Summary != full.Summary || item.Status != full.Status || item.Duration != full.Duration {
			t.Fatalf("unexpected summary item %d: %+v", i, item)
		}
	}
	summaryReq.Header.Set("If-None-Match", brief.Header().Get("ETag"))
	recheck := httptest.NewRecorder()
	srv.ServeHTTP(recheck, summaryReq)
	if recheck.Code != http.StatusNotModified || recheck.Body.Len() != 0 {
		t.Fatalf("summary revalidation: %d %s", recheck.Code, recheck.Body.String())
	}
	req.Header.Set("If-None-Match", brief.Header().Get("ETag"))
	expanded := httptest.NewRecorder()
	srv.ServeHTTP(expanded, req)
	if expanded.Code != 200 || !strings.Contains(expanded.Body.String(), `"output":"PASS"`) {
		t.Fatalf("expanding trace: %d %s", expanded.Code, expanded.Body.String())
	}
}

func TestCanceledHistoryRead(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	var logs bytes.Buffer
	srv.logger = newServerLogger(LogLevelInfo, &logs)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/v1/sessions/s1/turns?tools=summary", nil)
	req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 499 || !strings.Contains(logs.String(), "reason=client_closed") || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("canceled read = %d, logs = %s", rec.Code, logs.String())
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestMobileSendRetryAndStagedDelivery(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	var logs bytes.Buffer
	srv.logger = newServerLogger(LogLevelInfo, &logs)
	send := func(token, msg string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"text": msg, "request_id": token})
		req := httptest.NewRequest("POST", "/api/v1/sessions/s1/send", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		res := httptest.NewRecorder()
		srv.ServeHTTP(res, req)
		return res.Code, res.Body.String()
	}
	const token = "00000000-0000-4000-8000-000000000048"
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if code, body := send(token, "hello"); code != 200 {
				t.Errorf("send = %d %s", code, body)
			}
		})
	}
	wg.Wait()
	if code, body := send(token, "changed"); code != 400 || !strings.Contains(body, `"delivery":"rejected"`) || !strings.Contains(body, `"code":"invalid_input"`) {
		t.Fatalf("conflicting retry = %d %s", code, body)
	}
	if code, _ := send("00000000-0000-4000-8000-000000000049", "hello"); code != 200 {
		t.Fatalf("new submission = %d", code)
	}
	if len(fm.sent) != 2 {
		t.Fatalf("delivered %d times", len(fm.sent))
	}
	fm.sendErr = mux.ErrTextStaged
	for range 2 {
		code, body := send("00000000-0000-4000-8000-000000000050", "staged")
		if code != 409 || !strings.Contains(body, `"code":"text_staged"`) || !strings.Contains(body, `"delivery":"staged"`) {
			t.Fatalf("staged = %d %s", code, body)
		}
	}
	if !strings.Contains(logs.String(), "text_staged") || strings.Contains(logs.String(), token) || strings.Contains(logs.String(), "hello") {
		t.Fatalf("unexpected diagnostics: %s", logs.String())
	}
	if len(fm.sent) != 3 {
		t.Fatalf("partial send was replayed: %d", len(fm.sent))
	}
	fm.sendErr = io.ErrUnexpectedEOF
	const lost = "00000000-0000-4000-8000-000000000051"
	for range 2 {
		code, body := send(lost, "lost")
		if code != 409 || !strings.Contains(body, `"code":"delivery_unknown"`) || !strings.Contains(body, `"delivery":"unknown"`) || !strings.Contains(body, lost) {
			t.Fatalf("lost acknowledgement = %d %s", code, body)
		}
		fm.sendErr = nil
	}
	if code, _ := send(lost, "changed"); code != 400 || len(fm.sent) != 4 {
		t.Fatalf("lost receipt reused or replayed: %d %v", code, fm.sent)
	}
}

func TestCompressedHistoryAndAssetRevalidation(t *testing.T) {
	srv, _, _, sessions := newTestServer(t, false)
	req := httptest.NewRequest("GET", "/api/v1/sessions/s1/turns?tools=0&status=0", nil)
	req.Header.Set("Accept-Encoding", "br, gzip")
	res := httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != 401 {
		t.Fatalf("unauthenticated history = %d", res.Code)
	}
	req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
	res = httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != 200 || res.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(res.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("compressed history: %d %v", res.Code, res.Header())
	}
	r, err := gzip.NewReader(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var history struct {
		Turns  []session.Turn
		Status *session.LiveStatus `json:"live_status"`
	}
	if err := json.NewDecoder(r).Decode(&history); err != nil || len(history.Turns) == 0 || history.Status != nil {
		t.Fatalf("history %+v: %v", history, err)
	}
	historyTag := res.Header().Get("ETag")
	if historyTag == "" {
		t.Fatal("missing history validator")
	}
	req.Header.Set("If-None-Match", historyTag)
	res = httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != http.StatusNotModified || res.Body.Len() != 0 || !strings.Contains(res.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("unchanged history: %d %v", res.Code, res.Header())
	}
	replacement := `{"type":"user","message":{"role":"user","content":"hello web"},"timestamp":"2026-12-13T10:00:00Z"}`
	if err := os.WriteFile((*sessions)[0].File, []byte(replacement+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip;q=0, br")
	res = httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != 200 || res.Header().Get("Content-Encoding") != "" {
		t.Fatal("unexpected encoding")
	}
	if res.Header().Get("ETag") == historyTag || !strings.Contains(res.Body.String(), "hello web") {
		t.Fatal("replacement with the same length must invalidate the history")
	}
	req = httptest.NewRequest("GET", "/assets/js/target.js", nil)
	res = httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	tag := res.Header().Get("ETag")
	if tag == "" || res.Code != 200 {
		t.Fatalf("asset = %d %q", res.Code, tag)
	}
	req.Header.Set("If-None-Match", tag)
	res = httptest.NewRecorder()
	srv.ServeHTTP(res, req)
	if res.Code != 304 || res.Body.Len() != 0 {
		t.Fatal("asset was sent twice")
	}
}

func TestTranscriptEncoding(t *testing.T) {
	for header, want := range map[string]string{
		"": "identity", "gzip": "gzip", "br, gzip;q=0": "identity",
		"*;q=1, identity;q=0": "gzip", "gzip;q=0, *;q=1": "identity",
		"*;q=0": "", "br, identity;q=0": "", "gzip;q=0.2, identity;q=0.8": "identity",
	} {
		if got := transcriptEncoding([]string{header}); got != want {
			t.Errorf("%q selected %q, want %q", header, got, want)
		}
	}
}

package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func newAXQLTestServer(t *testing.T, readOnly bool, auth Authenticator) (*Server, *sync.Mutex, *[]session.Session) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	workDir := t.TempDir()
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	sessions := []session.Session{
		{
			Details: session.Details{
				ID:      "http-live-1",
				Harness: "claude",
				Title:   "Live <web> & \"api\"",
				Dir:     workDir,
				Last:    base.Add(3 * time.Hour),
				InTok:   1000,
			},
			Format: "claude",
		},
		{
			Details: session.Details{
				ID:      "http-stop-1",
				Harness: "codex",
				Title:   "Stopped alpha",
				Dir:     workDir,
				Last:    base.Add(2 * time.Hour),
				InTok:   400,
			},
			Format: "codex",
		},
		{
			Details: session.Details{
				ID:      "http-stop-2",
				Harness: "pi",
				Title:   "Stopped beta",
				Dir:     workDir,
				Last:    base.Add(1 * time.Hour),
				InTok:   250,
			},
			Format: "pi",
		},
	}

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	fm := &stubMux{
		inv: mux.Inventory{
			Scope:    "tmux:axql-http-test",
			Complete: true,
			Origin:   loc,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"http-live-1"}}},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: "http-live-1", SessionVerified: true, Agent: "claude", Locator: "work:1.0", Location: loc, Cmd: "claude"},
				{ID: "%2", Locator: "work:1.1", Location: loc, Cmd: "zsh"},
			},
			LiveSessions: map[string]mux.Pane{
				"http-live-1": {ID: "%1", SessionID: "http-live-1", SessionVerified: true, Agent: "claude", Locator: "work:1.0", Location: loc, Cmd: "claude"},
			},
		},
	}

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		Mux:       fm,
		LocalOnly: true,
		IndexSessions: func(config.Config) []session.Session {
			mu.Lock()
			defer mu.Unlock()
			out := slices.Clone(sessions)
			for i := range out {
				m := meta.Load(out[i].ID)
				if m.Archived {
					out[i].Archived = true
					out[i].ArchivedAt = m.ArchivedAt
					out[i].ArchiveOwner = m.ArchiveOwner
				}
			}
			return out
		},
		PollInterval: 50 * time.Millisecond,
	})

	opts := Options{
		Service:  svc,
		ReadOnly: readOnly,
	}
	if auth != nil {
		opts.Auth = auth
	} else {
		opts.Token = "test-axql-token-0123456789abcdef"
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	return srv, &mu, &sessions
}

func TestAXQLHTTPAuthOriginAndNoUnauthorizedRowLeak(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	// Unauthenticated requests MUST return 401 with no-store and leak zero session/location rows.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{"POST", "/api/v1/query", `{"query":"SELECT id, title FROM sessions"}`},
		{"GET", "/api/v1/query/schema", ""},
		{"POST", "/api/v1/query/complete", `{"query":"SELECT "}`},
		{"POST", "/api/v1/query/statements", `{"query":"SELECT id FROM sessions"}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, "http://127.0.0.1:7742"+tc.path, strings.NewReader(tc.body))
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401 (%s)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unauth %s %s missing Cache-Control: no-store", tc.method, tc.path)
		}
		if strings.Contains(rec.Body.String(), "http-live-1") || strings.Contains(rec.Body.String(), "Stopped alpha") {
			t.Fatalf("unauth %s %s leaked session data: %s", tc.method, tc.path, rec.Body.String())
		}
		var env axqlErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "unauthorized" {
			t.Fatalf("unauth %s %s error envelope = %s", tc.method, tc.path, rec.Body.String())
		}
	}

	// Cross-origin POSTs MUST be rejected with 403 even with a valid token, leaking zero rows.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/api/v1/query", `{"query":"SELECT id FROM sessions"}`},
		{"/api/v1/query/complete", `{"query":"SELECT "}`},
		{"/api/v1/query/statements", `{"query":"SELECT id FROM sessions"}`},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "http://127.0.0.1:7742"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "https://evil.example")
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("cross-origin %s = %d, want 403 (%s)", tc.path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "http-live-1") {
			t.Fatalf("cross-origin %s leaked session data", tc.path)
		}
		var env axqlErrorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Code != "forbidden" {
			t.Fatalf("cross-origin %s envelope = %s", tc.path, rec.Body.String())
		}
	}

	// Authorized SELECT on sessions must never expose non-agent panes or HTML-escape exact values.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", strings.NewReader(`{"query":"SELECT id, title FROM sessions ORDER BY id ASC"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authorized SELECT = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("authorized SELECT missing Cache-Control: no-store")
	}
	if strings.Contains(rec.Body.String(), `\u003c`) || strings.Contains(rec.Body.String(), `\u0026`) {
		t.Fatalf("JSON response HTML-escaped exact characters: %s", rec.Body.String())
	}
	var resp service.AXQLResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || len(resp.Rows) != 3 {
		t.Fatalf("unexpected SELECT response: %s (err=%v)", rec.Body.String(), err)
	}
	if resp.Rows[0][1] != `Live <web> & "api"` {
		t.Fatalf("unexpected exact title: %q", resp.Rows[0][1])
	}
}

func TestAXQLHTTPReadOnlyPolicyServerAndPerUser(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"

	t.Run("server read-only allows SELECT and schema but blocks UPDATE", func(t *testing.T) {
		srv, _, _ := newAXQLTestServer(t, true, nil)
		do := func(method, path, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(method, "http://127.0.0.1:7742"+path, strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			return w
		}

		if w := do("POST", "/api/v1/query", `{"query":"SELECT id FROM sessions"}`); w.Code != http.StatusOK {
			t.Fatalf("read-only SELECT = %d: %s", w.Code, w.Body.String())
		}

		for _, sql := range []string{
			`WITH history AS (SELECT content FROM "messages") SELECT COUNT(*) FROM history`,
			`SELECT id FROM sessions WHERE EXISTS (SELECT 1 FROM "session_activity")`,
			`SELECT id FROM sessions UNION ALL SELECT session_id FROM messages`,
		} {
			body, _ := json.Marshal(map[string]string{"query": sql})
			w := do("POST", "/api/v1/query", string(body))
			var denied axqlErrorEnvelope
			if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &denied) != nil ||
				!strings.Contains(denied.Error, service.ScopeTranscriptRead) || strings.Contains(w.Body.String(), `"rows"`) {
				t.Fatalf("read-only transcript query %q = %d: %s", sql, w.Code, w.Body)
			}
		}

		// Schema advertises read_only=true and allow_write=false.
		w := do("GET", "/api/v1/query/schema", "")
		if w.Code != http.StatusOK {
			t.Fatalf("read-only schema = %d: %s", w.Code, w.Body.String())
		}
		var schemaResp struct {
			ReadOnly   bool `json:"read_only"`
			AllowWrite bool `json:"allow_write"`
			Support    struct {
				WritableEntities []string `json:"writable_entities"`
			} `json:"support"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &schemaResp); err != nil || !schemaResp.ReadOnly || schemaResp.AllowWrite || len(schemaResp.Support.WritableEntities) != 0 {
			t.Fatalf("unexpected read-only schema: %s", w.Body.String())
		}

		// Completion omits UPDATE keyword in read-only mode.
		w = do("POST", "/api/v1/query/complete", `{"query":""}`)
		if w.Code != http.StatusOK {
			t.Fatalf("read-only complete = %d: %s", w.Code, w.Body.String())
		}
		var comp axql.CompletionResult
		if err := json.Unmarshal(w.Body.Bytes(), &comp); err != nil {
			t.Fatal(err)
		}
		for _, c := range comp.Candidates {
			if strings.EqualFold(c.Label, "UPDATE") {
				t.Fatalf("read-only completion unexpectedly suggested UPDATE: %+v", comp.Candidates)
			}
		}

		// UPDATE preview and UPDATE apply both rejected with 403 axql_read_only.
		for _, body := range []string{
			`{"query":"UPDATE sessions SET status = 'archived' WHERE live = false"}`,
			`{"query":"UPDATE sessions SET status = 'archived' WHERE live = false","confirm":"fake"}`,
		} {
			w := do("POST", "/api/v1/query", body)
			if w.Code != http.StatusForbidden {
				t.Fatalf("read-only UPDATE = %d, want 403 (%s)", w.Code, w.Body.String())
			}
			var env axqlErrorEnvelope
			if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Code != "axql_read_only" {
				t.Fatalf("read-only UPDATE envelope = %s", w.Body.String())
			}
		}
		if meta.Load("http-stop-1").Archived {
			t.Fatal("read-only server mutated session")
		}
	})

	t.Run("per-user read-only identity blocked while writable user succeeds", func(t *testing.T) {
		roHash, err := HashPassword("viewer-secret")
		if err != nil {
			t.Fatal(err)
		}
		rwHash, err := HashPassword("admin-secret")
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := NewProxyPolicy(nil, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		cookies := NewSessionCookies([]byte("0123456789abcdef0123456789abcdef"), proxy, 0)
		pwAuth, err := NewPasswordAuthenticator([]PasswordUser{
			{Username: "viewer", PasswordHash: roHash, ReadOnly: true},
			{Username: "admin", PasswordHash: rwHash, ReadOnly: false},
		}, cookies)
		if err != nil {
			t.Fatal(err)
		}
		srv, _, _ := newAXQLTestServer(t, false, pwAuth)

		login := func(user, pass string) *http.Cookie {
			r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/auth", strings.NewReader(`{"method":"password","username":"`+user+`","password":"`+pass+`"}`))
			r.Header.Set("Origin", "http://127.0.0.1:7742")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("login %s = %d: %s", user, w.Code, w.Body.String())
			}
			return w.Result().Cookies()[0]
		}
		viewerCookie := login("viewer", "viewer-secret")
		adminCookie := login("admin", "admin-secret")

		postWithCookie := func(c *http.Cookie, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", strings.NewReader(body))
			r.Header.Set("Origin", "http://127.0.0.1:7742")
			r.AddCookie(c)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			return w
		}

		// Viewer can SELECT, cannot UPDATE.
		if w := postWithCookie(viewerCookie, `{"query":"SELECT id FROM sessions"}`); w.Code != http.StatusOK {
			t.Fatalf("viewer SELECT = %d: %s", w.Code, w.Body.String())
		}
		if w := postWithCookie(viewerCookie, `{"query":"UPDATE sessions SET status = 'archived' WHERE live = false"}`); w.Code != http.StatusForbidden {
			t.Fatalf("viewer UPDATE = %d, want 403 (%s)", w.Code, w.Body.String())
		}

		// Admin can preview UPDATE on the same writable server.
		if w := postWithCookie(adminCookie, `{"query":"UPDATE sessions SET status = 'archived' WHERE live = false"}`); w.Code != http.StatusOK {
			t.Fatalf("admin UPDATE preview = %d: %s", w.Code, w.Body.String())
		}
	})
}

func TestAXQLHTTPSchemaCompletionAndContract(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	do := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7742"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Contract discovery advertises query endpoints.
	w := do("GET", "/api/v1/contract", "")
	var contract struct {
		Query struct {
			Schema               string `json:"schema"`
			Statements           string `json:"statements"`
			MaxScriptStatements  int    `json:"max_script_statements"`
			StatementsPerRequest int    `json:"statements_per_request"`
		} `json:"query"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &contract) != nil ||
		contract.Query.Schema != "GET /api/v1/query/schema" || contract.Query.Statements != "POST /api/v1/query/statements" ||
		contract.Query.MaxScriptStatements != axql.MaxScriptStatements || contract.Query.StatementsPerRequest != 1 {
		t.Fatalf("contract = %d: %s", w.Code, w.Body.String())
	}

	// Schema exposes sessions, locations, functions, limits, and write support.
	w = do("GET", "/api/v1/query/schema", "")
	if w.Code != http.StatusOK {
		t.Fatalf("schema = %d: %s", w.Code, w.Body.String())
	}
	var schemaResp struct {
		Entities   []axql.EntitySpec   `json:"entities"`
		Functions  []axql.FunctionSpec `json:"functions"`
		Limits     axql.Limits         `json:"limits"`
		Support    service.AXQLSupport `json:"support"`
		ReadOnly   bool                `json:"read_only"`
		AllowWrite bool                `json:"allow_write"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &schemaResp); err != nil {
		t.Fatal(err)
	}
	wantLimits := service.AXQLParseLimits()
	if len(schemaResp.Entities) < 2 || len(schemaResp.Functions) == 0 ||
		schemaResp.Limits != wantLimits || schemaResp.Limits.MaxLimit != schemaResp.Support.MaxResultRows ||
		schemaResp.ReadOnly || !schemaResp.AllowWrite {
		t.Fatalf("unexpected writable schema: %+v (want limits %+v)", schemaResp, wantLimits)
	}

	// Completion works with explicit cursor and omitted cursor (defaults to end).
	w = do("POST", "/api/v1/query/complete", `{"query":"SELECT id FROM "}`)
	if w.Code != http.StatusOK {
		t.Fatalf("complete FROM = %d: %s", w.Code, w.Body.String())
	}
	var comp axql.CompletionResult
	if err := json.Unmarshal(w.Body.Bytes(), &comp); err != nil {
		t.Fatal(err)
	}
	hasSessions, hasLocations := false, false
	for _, c := range comp.Candidates {
		if c.Label == "sessions" {
			hasSessions = true
		}
		if c.Label == "locations" {
			hasLocations = true
		}
	}
	if !hasSessions || !hasLocations {
		t.Fatalf("FROM completion missing entities: %+v", comp.Candidates)
	}

	// Out-of-range completion cursor rejected with 400 axql_invalid.
	for _, body := range []string{`{"query":"SELECT ","cursor":-1}`, `{"query":"SELECT ","cursor":99}`} {
		w = do("POST", "/api/v1/query/complete", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("bad cursor %s = %d, want 400 (%s)", body, w.Code, w.Body.String())
		}
	}
}

func TestAXQLHTTPBoundedRequestsAndStableErrors(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	post := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Oversized HTTP body (> 32 KiB) returns 413 axql_limit_exceeded.
	hugeBody := `{"query":"` + strings.Repeat("a", int(maxAXQLRequestBodyBytes)+128) + `"}`
	if w := post(hugeBody); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body = %d, want 413 (%s)", w.Code, w.Body.String())
	} else {
		var env axqlErrorEnvelope
		if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_limit_exceeded" {
			t.Fatalf("oversized body envelope = %s", w.Body.String())
		}
	}

	// Oversized query (> MaxQueryBytes) returns 400 axql_limit_exceeded.
	longQuery := `{"query":"SELECT id FROM sessions WHERE title = '` + strings.Repeat("x", axql.DefaultLimits().MaxQueryBytes+10) + `'"}`
	if w := post(longQuery); w.Code != http.StatusBadRequest {
		t.Fatalf("oversized query = %d, want 400 (%s)", w.Code, w.Body.String())
	} else {
		var env axqlErrorEnvelope
		if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_limit_exceeded" {
			t.Fatalf("oversized query envelope = %s", w.Body.String())
		}
	}

	// Unknown JSON fields, trailing JSON, empty query, negative page_size, oversized cursor -> 400 axql_invalid.
	for _, body := range []string{
		`{"query":"SELECT id FROM sessions","unknown_field":true}`,
		`{"query":"SELECT id FROM sessions"}{"extra":1}`,
		`{"query":"   "}`,
		`{"query":"SELECT id FROM sessions","page_size":-1}`,
		`{"query":"SELECT id FROM sessions","cursor":""}`,
		`{"query":"SELECT id FROM sessions","cursor":"` + strings.Repeat("a", service.MaxAXQLTokenBytes+1) + `"}`,
		`{"query":"SELECT id FROM sessions","confirm":""}`,
		`{"query":"SELECT id FROM sessions","confirm":"bad\nline"}`,
	} {
		w := post(body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("bad body %q = %d, want 400 (%s)", body[:min(len(body), 60)], w.Code, w.Body.String())
			continue
		}
		var env axqlErrorEnvelope
		if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_invalid" {
			t.Errorf("bad body envelope = %s", w.Body.String())
		}
	}

	// Syntax/schema/type errors return 400 axql_invalid with structured diagnostics.
	w := post(`{"query":"SELECT nonexistent_col FROM sessions"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("schema error = %d, want 400 (%s)", w.Code, w.Body.String())
	}
	var env axqlErrorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Code != "axql_invalid" || len(env.Diagnostics) == 0 {
		t.Fatalf("expected structured diagnostics, got %s", w.Body.String())
	}

	// Excessive page_size returns 400 axql_limit_exceeded.
	w = post(`{"query":"SELECT id FROM sessions","page_size":999999}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("excessive page_size = %d, want 400 (%s)", w.Code, w.Body.String())
	}
	env = axqlErrorEnvelope{}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil || env.Code != "axql_limit_exceeded" {
		t.Fatalf("excessive page_size envelope = %s", w.Body.String())
	}
}

func TestAXQLHTTPDeleteConfirmation(t *testing.T) {
	srv, _, rows := newAXQLTestServer(t, false, nil)
	file := filepath.Join(t.TempDir(), "saved.jsonl")
	if err := os.WriteFile(file, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	(*rows)[1].File = file
	(*rows)[1].Harness, (*rows)[1].Format = "fixture", "fixture"
	post := func(req service.AXQLRequest, status int) service.AXQLResponse {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer test-axql-token-0123456789abcdef")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var result service.AXQLResponse
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
		}
		return result
	}
	req := service.AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'http-stop-1'", LocalOnly: true}
	prev := post(req, http.StatusOK)
	if prev.Applied != 0 || prev.Confirm == "" || !prev.RequiresConfirm || !slices.Equal(prev.Keys, []string{"http-stop-1"}) {
		t.Fatalf("preview: %+v", prev)
	}
	req.Confirm = prev.Confirm
	if got := post(req, http.StatusOK); got.Applied != 1 || got.RequiresConfirm || got.Kind != "delete" {
		t.Fatalf("apply: %+v", got)
	}
	post(req, http.StatusConflict)
	post(service.AXQLRequest{Query: "DELETE FROM sessions WHERE true"}, http.StatusBadRequest)
	post(service.AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'http-live-1'"}, http.StatusConflict)
}

func TestAXQLHTTPPagingAndPreviewApplyFlow(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	post := func(payload any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Paging across all 3 rows with page_size=1.
	var seenIDs []string
	cursor := ""
	for range 5 {
		w := post(service.AXQLRequest{
			Query:    "SELECT id FROM sessions ORDER BY id ASC",
			PageSize: 1,
			Cursor:   cursor,
		})
		if w.Code != http.StatusOK {
			t.Fatalf("paged SELECT = %d: %s", w.Code, w.Body.String())
		}
		var page service.AXQLResponse
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, row := range page.Rows {
			seenIDs = append(seenIDs, row[0].(string))
		}
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
	}
	if !slices.Equal(seenIDs, []string{"http-live-1", "http-stop-1", "http-stop-2"}) {
		t.Fatalf("paged IDs = %v, want all 3 in order", seenIDs)
	}

	// Tampered cursor -> 409 axql_stale_cursor.
	w := post(service.AXQLRequest{
		Query:  "SELECT id FROM sessions ORDER BY id ASC",
		Cursor: "tampered.cursor.value",
	})
	if w.Code != http.StatusConflict {
		t.Fatalf("tampered cursor = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	var env axqlErrorEnvelope
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_stale_cursor" {
		t.Fatalf("tampered cursor envelope = %s", w.Body.String())
	}

	// UPDATE preview -> 200, applied=0, confirm token issued, no disk mutation.
	updateQuery := "UPDATE sessions SET status = 'archived' WHERE live = false"
	w = post(service.AXQLRequest{Query: updateQuery})
	if w.Code != http.StatusOK {
		t.Fatalf("UPDATE preview = %d: %s", w.Code, w.Body.String())
	}
	var prev service.AXQLResponse
	if err := json.Unmarshal(w.Body.Bytes(), &prev); err != nil || prev.Applied != 0 || prev.Confirm == "" || prev.Total != 2 {
		t.Fatalf("unexpected preview: %s", w.Body.String())
	}
	if meta.Load("http-stop-1").Archived || meta.Load("http-stop-2").Archived {
		t.Fatal("preview mutated archive state")
	}

	// UPDATE apply with exact confirm token -> 200, applied=2.
	w = post(service.AXQLRequest{Query: updateQuery, Confirm: prev.Confirm})
	if w.Code != http.StatusOK {
		t.Fatalf("UPDATE apply = %d: %s", w.Code, w.Body.String())
	}
	var applied service.AXQLResponse
	if err := json.Unmarshal(w.Body.Bytes(), &applied); err != nil || applied.Applied != 2 {
		t.Fatalf("unexpected apply response: %s", w.Body.String())
	}
	if !meta.Load("http-stop-1").Archived || !meta.Load("http-stop-2").Archived {
		t.Fatal("confirmed sessions were not archived")
	}

	// Replaying confirm token -> 409 axql_stale_confirm.
	w = post(service.AXQLRequest{Query: updateQuery, Confirm: prev.Confirm})
	if w.Code != http.StatusConflict {
		t.Fatalf("replayed confirm = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	env = axqlErrorEnvelope{}
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_stale_confirm" {
		t.Fatalf("replayed confirm envelope = %s", w.Body.String())
	}

	// UPDATE targeting live session -> 409 axql_mutation_rejected with rejected key list.
	w = post(service.AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 'http-live-1'"})
	if w.Code != http.StatusConflict {
		t.Fatalf("live UPDATE = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	env = axqlErrorEnvelope{}
	if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code != "axql_mutation_rejected" || !slices.Contains(env.Rejected, "http-live-1") {
		t.Fatalf("live UPDATE envelope = %s", w.Body.String())
	}

	// Query read-only locations entity (opaque loc:<hex> keys) and verify UPDATE locations fails closed.
	w = post(service.AXQLRequest{Query: "SELECT id, path, kind, live FROM locations"})
	if w.Code != http.StatusOK {
		t.Fatalf("locations SELECT = %d: %s", w.Code, w.Body.String())
	}
	var locResp service.AXQLResponse
	if err := json.Unmarshal(w.Body.Bytes(), &locResp); err != nil || locResp.Entity != "locations" || len(locResp.Rows) == 0 {
		t.Fatalf("unexpected locations response: %s (err=%v)", w.Body.String(), err)
	}
	if key, _ := locResp.Rows[0][0].(string); !strings.HasPrefix(key, "loc:") {
		t.Fatalf("expected opaque loc:<hex> key, got %q", key)
	}
	w = post(service.AXQLRequest{Query: "UPDATE locations SET name = 'x' WHERE live = true"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("UPDATE locations = %d, want 400 (%s)", w.Code, w.Body.String())
	}

	// No gateway access widening: verify no saved-query files are created or accessible via HTTP.
	if _, err := os.Stat(filepath.Join(filepath.Dir(os.Getenv("AX_CONFIG")), "queries")); !os.IsNotExist(err) {
		t.Fatalf("HTTP query routes unexpectedly touched queries dir: %v", err)
	}
}

func TestAXQLHTTPPartialArchiveReturns409WithAppliedAndFailedKeys(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	post := func(payload any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	updateQuery := "UPDATE sessions SET status = 'archived' WHERE live = false"
	w := post(service.AXQLRequest{Query: updateQuery})
	if w.Code != http.StatusOK {
		t.Fatalf("preview = %d: %s", w.Code, w.Body.String())
	}
	var prev service.AXQLResponse
	if err := json.Unmarshal(w.Body.Bytes(), &prev); err != nil || prev.Confirm == "" {
		t.Fatalf("unexpected preview: %s", w.Body.String())
	}

	// Obstruct one session's metadata path in isolated state so ArchiveSessions
	// archives http-stop-1 and fails on http-stop-2.
	if err := os.MkdirAll(filepath.Join(axdir.State("meta"), "http-stop-2.json"), 0o700); err != nil {
		t.Fatal(err)
	}

	w = post(service.AXQLRequest{Query: updateQuery, Confirm: prev.Confirm})
	if w.Code != http.StatusConflict {
		t.Fatalf("partial archive = %d, want 409 (%s)", w.Code, w.Body.String())
	}
	var env axqlErrorEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode partial error: %v (%s)", err, w.Body.String())
	}
	if env.Code != string(service.AXQLErrPartial) || env.Applied == nil || *env.Applied != 1 || !slices.Equal(env.Failed, []string{"http-stop-2"}) {
		t.Fatalf("unexpected partial error envelope: %s", w.Body.String())
	}
	if !meta.Load("http-stop-1").Archived {
		t.Fatal("expected http-stop-1 to remain archived")
	}
}

type axqlHTTPPlaceMux struct {
	stubMux
	members  []string
	nextSess int
	nextWin  int
	created  []string
	placed   []mux.AgentPlacement
}

func (m *axqlHTTPPlaceMux) Inventory() (mux.Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.inv
	inv.Panes = slices.Clone(inv.Panes)
	inv.Windows = make(map[string]mux.LocationRecord, len(m.inv.Windows))
	for k, v := range m.inv.Windows {
		inv.Windows[k] = v
	}
	return inv, nil
}

func (m *axqlHTTPPlaceMux) ActiveMembers() []string { return slices.Clone(m.members) }

func (m *axqlHTTPPlaceMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.created = append(m.created, parent.Instance+"|"+name)
	m.nextSess++
	sessID := "$3" + string(rune('0'+m.nextSess))
	inst := parent.Instance
	if owner, rest, ok := mux.UnwrapLocation(parent); ok && rest.Instance == "" {
		inst = owner + "::http-place-" + owner
	} else if inst == "" {
		inst = "http-place-tmux"
	}
	loc := mux.Location{Instance: inst, SessionID: sessID, Session: name}
	win := loc
	win.WindowID = "@3" + string(rune('0'+m.nextSess))
	win.Window = "shell"
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	return loc, nil
}

func (m *axqlHTTPPlaceMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func (m *axqlHTTPPlaceMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placed = append(m.placed, req)
	m.nextWin++
	win := mux.Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   dst.Session,
		WindowID:  "@4" + string(rune('0'+m.nextWin)),
		Window:    req.Title,
	}
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	paneID := req.Pane
	if paneID == "" {
		paneID = "tmux::%4" + string(rune('0'+m.nextWin))
	}
	for i := range m.inv.Panes {
		if m.inv.Panes[i].ID == paneID {
			m.inv.Panes[i].Location = win
		}
	}
	return win, paneID, nil
}

func TestAXQLHTTPCreateLocationAndPlacementPolicy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	origin := mux.Location{Instance: "tmux::http-place-tmux", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &axqlHTTPPlaceMux{
		members: []string{"tmux", "rex", "tern"},
		stubMux: stubMux{
			inv: mux.Inventory{
				Scope:      "composite:tmux+rex+tern",
				Complete:   true,
				Origin:     origin,
				OriginPane: "tmux::%1",
				Windows:    map[string]mux.LocationRecord{origin.Key(): {Location: origin}},
				Panes: []mux.Pane{
					{ID: "tmux::%1", Locator: "tmux:work:1.0", Location: origin, PID: os.Getpid(), Cmd: "zsh"},
					{ID: "tmux::%2", Locator: "tmux:work:1.1", Location: origin, PID: os.Getpid(), Cmd: "codex", Agent: "codex", SessionID: "http-place-1", SessionVerified: true, Tag: "http-place-1"},
				},
			},
		},
	}

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "all"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		Mux:       fm,
		LocalOnly: true,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "http-place-1", Harness: "codex", Dir: workDir, Title: "HTTP Place"},
				Format:  "codex",
				Created: base.Add(-1 * time.Hour),
			}}
		},
	})

	const header = "X-Test-Principal"
	srv, err := New(Options{Service: svc, Auth: testTrustedHeaderAuth{header: header}})
	if err != nil {
		t.Fatal(err)
	}
	do := func(user, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7742"+path, strings.NewReader(body))
		r.Header.Set(header, user)
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// 1. Read-only viewer: schema omits placement actions; completions omit CREATE/LOCATION; queries return 403.
	w := do("viewer@example.com", "GET", "/api/v1/query/schema", "")
	if w.Code != http.StatusOK {
		t.Fatalf("ro schema = %d: %s", w.Code, w.Body.String())
	}
	var roSchema struct {
		Support service.AXQLSupport `json:"support"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &roSchema); err != nil ||
		len(roSchema.Support.WritableActions) != 0 || len(roSchema.Support.AllowedUpdateFields) != 0 || len(roSchema.Support.CreatableEntities) != 0 {
		t.Fatalf("ro schema advertised writes: %s", w.Body.String())
	}
	for _, q := range []string{"", "CREATE ", "CREATE LOCATION "} {
		cw := do("viewer@example.com", "POST", "/api/v1/query/complete", `{"query":"`+q+`"}`)
		var comp axql.CompletionResult
		if cw.Code != http.StatusOK || json.Unmarshal(cw.Body.Bytes(), &comp) != nil {
			t.Fatalf("ro complete %q = %d: %s", q, cw.Code, cw.Body.String())
		}
		for _, c := range comp.Candidates {
			if strings.EqualFold(c.Label, "CREATE") || strings.EqualFold(c.Label, "LOCATION") {
				t.Fatalf("ro complete %q leaked %q: %+v", q, c.Label, comp.Candidates)
			}
		}
		if q != "" && len(comp.Candidates) != 0 {
			t.Fatalf("ro complete %q expected empty candidates, got %+v", q, comp.Candidates)
		}
	}
	for _, q := range []string{
		`CREATE LOCATION 'tmux::axql_test';`,
		`UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 1;`,
	} {
		rw := do("viewer@example.com", "POST", "/api/v1/query", `{"query":"`+q+`"}`)
		if rw.Code != http.StatusForbidden {
			t.Fatalf("ro %q = %d, want 403 (%s)", q, rw.Code, rw.Body.String())
		}
	}

	// 2. Writable user schema advertises placement actions and bounds.
	w = do("first", "GET", "/api/v1/query/schema", "")
	var rwSchema struct {
		Support service.AXQLSupport `json:"support"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &rwSchema) != nil ||
		!slices.Equal(rwSchema.Support.WritableActions, []string{"archive", "metadata", "place", "create", "delete"}) ||
		!slices.Equal(rwSchema.Support.DeletableEntities, []string{"sessions", "locations"}) ||
		!slices.Equal(rwSchema.Support.AllowedUpdateFields, []string{"status", "name", "group", "labels", "archived", "location"}) ||
		!slices.Equal(rwSchema.Support.CreatableEntities, []string{"locations"}) ||
		rwSchema.Support.MaxPlacementRows != service.MaxAXQLPlacementRows {
		t.Fatalf("rw schema mismatch: %s", w.Body.String())
	}

	// 3. HTTP NEVER infers calling mux from server terminal even when Origin/OriginPane are live.
	w = do("first", "POST", "/api/v1/query", `{"query":"CREATE LOCATION 'axql_test';"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "tmux::axql_test") {
		t.Fatalf("expected HTTP composite ambiguity rejection with guidance, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Explicit backend CREATE LOCATION preview -> login-scoped confirm -> replay blocked.
	w = do("first", "POST", "/api/v1/query", `{"query":"CREATE LOCATION 'tmux::axql_test';"}`)
	var cPrev service.AXQLResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &cPrev) != nil || !cPrev.RequiresConfirm || cPrev.Confirm == "" || cPrev.DestinationMux != "tmux" {
		t.Fatalf("explicit CREATE preview failed: %d %s", w.Code, w.Body.String())
	}
	// Another user cannot confirm first's token.
	if ow := do("other", "POST", "/api/v1/query", `{"query":"CREATE LOCATION 'tmux::axql_test';","confirm":"`+cPrev.Confirm+`"}`); ow.Code != http.StatusConflict {
		t.Fatalf("cross-user confirm = %d, want 409 (%s)", ow.Code, ow.Body.String())
	}
	w = do("first", "POST", "/api/v1/query", `{"query":"CREATE LOCATION 'tmux::axql_test';","confirm":"`+cPrev.Confirm+`"}`)
	var cApp service.AXQLResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &cApp) != nil || cApp.Applied != 1 || cApp.Destination != "axql_test" || cApp.DestinationParentID == "" {
		t.Fatalf("explicit CREATE confirm failed: %d %s", w.Code, w.Body.String())
	}
	if rw := do("first", "POST", "/api/v1/query", `{"query":"CREATE LOCATION 'tmux::axql_test';","confirm":"`+cPrev.Confirm+`"}`); rw.Code != http.StatusConflict {
		t.Fatalf("replayed CREATE confirm = %d, want 409", rw.Code)
	}

	// 5. Unique bare destination in UPDATE SET location works directly over HTTP.
	const placeQ = "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 1;"
	w = do("first", "POST", "/api/v1/query", `{"query":"`+placeQ+`"}`)
	var pPrev service.AXQLResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pPrev) != nil || !pPrev.RequiresConfirm || pPrev.WillMove != 1 {
		t.Fatalf("HTTP place preview failed: %d %s", w.Code, w.Body.String())
	}
	w = do("first", "POST", "/api/v1/query", `{"query":"`+placeQ+`","confirm":"`+pPrev.Confirm+`"}`)
	var pApp service.AXQLResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &pApp) != nil || pApp.Applied != 1 || len(fm.placed) != 1 {
		t.Fatalf("HTTP place confirm failed: %d %s", w.Code, w.Body.String())
	}
}

func TestAXQLHTTPRelationalContract(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, _, _ := newAXQLTestServer(t, false, nil)

	type axqlWireResponse struct {
		Kind        string   `json:"kind"`
		Entity      string   `json:"entity"`
		Columns     []string `json:"columns"`
		ColumnTypes []string `json:"column_types"`
		Rows        [][]any  `json:"rows"`
		Keys        []string `json:"keys"`
		SessionKeys []string `json:"session_keys"`
		Aggregated  bool     `json:"aggregated"`
		Total       int      `json:"total"`
	}

	post := func(query string, wantStatus int) axqlWireResponse {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"query": query, "local_only": true})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742/api/v1/query", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != wantStatus {
			t.Fatalf("query %q = %d, want %d (%s)", query, w.Code, wantStatus, w.Body.String())
		}
		var out axqlWireResponse
		if wantStatus == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode %q: %v (%s)", query, err, w.Body.String())
			}
		}
		return out
	}

	// Non-aggregated sessions carries session_keys and uses sessions.location (no legacy target / last_*).
	sess := post("SELECT id, location FROM sessions ORDER BY id", http.StatusOK)
	if sess.Entity != "sessions" || sess.Aggregated || len(sess.SessionKeys) != len(sess.Rows) || len(sess.Rows) != 3 {
		t.Fatalf("sessions relational response = %+v", sess)
	}
	post("SELECT target FROM sessions", http.StatusBadRequest)
	post("SELECT last_user_message FROM sessions", http.StatusBadRequest)

	// Locations uses path and kind ('parent'|'concrete'), omitting session_keys.
	locs := post("SELECT id, path, kind FROM locations WHERE kind = 'concrete' ORDER BY id", http.StatusOK)
	if locs.Entity != "locations" || len(locs.SessionKeys) != 0 || len(locs.Rows) == 0 {
		t.Fatalf("locations relational response = %+v", locs)
	}
	post("SELECT target FROM locations", http.StatusBadRequest)
	post("SELECT is_target FROM locations", http.StatusBadRequest)

	// Core table session_locations (non-empty verified live attachment AND valid empty detached association)
	// and built-in read-only views.
	sl := post("SELECT id, session_id, location_id, preferred, representative FROM session_locations ORDER BY id", http.StatusOK)
	if sl.Entity != "session_locations" || sl.Aggregated || len(sl.Rows) != 1 || len(sl.Keys) != 1 || !slices.Equal(sl.SessionKeys, []string{"http-live-1"}) {
		t.Fatalf("session_locations response = %+v", sl)
	}
	emptySL := post("SELECT id, session_id, location_id FROM session_locations WHERE session_id = 'http-stop-1'", http.StatusOK)
	if emptySL.Entity != "session_locations" || emptySL.Aggregated || emptySL.Total != 0 || len(emptySL.Rows) != 0 || len(emptySL.Keys) != 0 || len(emptySL.SessionKeys) != 0 {
		t.Fatalf("empty session_locations response = %+v", emptySL)
	}
	occ := post("SELECT id, path, kind, session_count, pane_count, shell_only FROM location_occupancy ORDER BY id", http.StatusOK)
	if occ.Entity != "location_occupancy" || len(occ.SessionKeys) != 0 || len(occ.Rows) == 0 {
		t.Fatalf("location_occupancy response = %+v", occ)
	}
	hs := post("SELECT id, name, status, session_count, live_session_count, location_count FROM host_summary ORDER BY id", http.StatusOK)
	if hs.Entity != "host_summary" || len(hs.SessionKeys) != 0 || len(hs.Rows) != 1 {
		t.Fatalf("host_summary response = %+v", hs)
	}
	act := post("SELECT id, harness, last_user_message FROM session_activity ORDER BY id", http.StatusOK)
	if act.Entity != "session_activity" || act.Aggregated || len(act.SessionKeys) != len(act.Rows) {
		t.Fatalf("session_activity response = %+v", act)
	}

	text := post(`SELECT lower('ÉA'), upper('éa'), trim(char(9) || ' x '), 'é' ILIKE 'É'`, http.StatusOK)
	if len(text.Rows) != 1 || len(text.Rows[0]) != 4 || !slices.Equal(text.Rows[0][:3], []any{"Éa", "éA", "\t x"}) ||
		(text.Rows[0][3] != true && text.Rows[0][3] != float64(1)) {
		t.Errorf("SQLite text functions and AXQL ILIKE: %+v", text)
	}

	// Projected names and values cannot turn a derived row into a Session.
	native := post(`WITH active AS (
		SELECT s.id, l.path FROM sessions AS s JOIN locations AS l ON l.id = s.location_id
		WHERE s.live AND s.harness ILIKE '%CLAUDE%'
	) SELECT json_extract(json_object('id', id), '$.id') AS session_id, COUNT(*) AS n
	FROM active GROUP BY id`, http.StatusOK)
	if native.Entity != "query" || native.SessionKeys != nil || len(native.Keys) != 1 || len(native.Rows) != 1 ||
		!slices.Equal(native.Columns, []string{"session_id", "n"}) || !slices.Equal(native.Rows[0], []any{"http-live-1", float64(1)}) {
		t.Fatalf("native SELECT response = %+v", native)
	}

	// JOIN preserves left entity, unique composite keys, and unambiguous session_keys.
	joined := post("SELECT s.id, l.path FROM sessions s LEFT JOIN locations l ON s.location_id = l.id ORDER BY s.id", http.StatusOK)
	if joined.Entity != "sessions" || joined.Aggregated || len(joined.Keys) != len(joined.Rows) || len(joined.SessionKeys) != len(joined.Rows) {
		t.Fatalf("join response = %+v", joined)
	}

	// GROUP BY + AVG returns aggregated:true, float type, unique keys, and NO session_keys.
	agg := post("SELECT harness, COUNT(*) AS n, AVG(in_tokens) AS avg_in FROM sessions GROUP BY harness ORDER BY harness", http.StatusOK)
	if agg.Entity != "sessions" || !agg.Aggregated || len(agg.SessionKeys) != 0 || !slices.Equal(agg.ColumnTypes, []string{"string", "int", "float"}) {
		t.Fatalf("aggregate response = %+v", agg)
	}
}

func TestAXQLHTTPBareLikeLiteralEscapeAndComplete(t *testing.T) {
	const tok = "test-axql-token-0123456789abcdef"
	srv, mu, sessions := newAXQLTestServer(t, false, nil)
	mu.Lock()
	*sessions = append(*sessions, session.Session{
		Details: session.Details{
			ID:      "http-pct-1",
			Harness: "codex",
			Title:   "%alpha%",
			Dir:     (*sessions)[0].Dir,
			Last:    (*sessions)[0].Last,
		},
		Format: "codex",
	})
	mu.Unlock()

	doPost := func(path string, body map[string]any, wantStatus int) []byte {
		t.Helper()
		raw, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742"+path, bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != wantStatus {
			t.Fatalf("POST %s %s = %d, want %d (%s)", path, raw, w.Code, wantStatus, w.Body.String())
		}
		return w.Body.Bytes()
	}

	runIDs := func(query string) []string {
		t.Helper()
		raw := doPost("/api/v1/query", map[string]any{"query": query, "local_only": true}, http.StatusOK)
		var out struct {
			Rows [][]any `json:"rows"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(out.Rows))
		for i, row := range out.Rows {
			ids[i], _ = row[0].(string)
		}
		return ids
	}

	// Multiline bare LIKE matches both "Stopped alpha" and "%alpha%".
	gotBare := runIDs("select id\nfrom sessions\nwhere lower(description) LIKE %alpha%\nORDER BY id\n;")
	if !slices.Equal(gotBare, []string{"http-pct-1", "http-stop-1"}) {
		t.Fatalf("REST bare LIKE = %v, want [http-pct-1 http-stop-1]", gotBare)
	}
	for pattern, want := range map[string][]string{
		"LIKE '%alpha%'":  gotBare,
		"LIKE '%ALPHA%'":  gotBare,
		"LIKE '%alph_'":   {"http-stop-1"},
		"ILIKE '%ALPHA%'": gotBare,
	} {
		if got := runIDs("SELECT id FROM sessions WHERE description " + pattern + " ORDER BY id"); !slices.Equal(got, want) {
			t.Errorf("REST %s = %v, want %v", pattern, got, want)
		}
	}
	gotLit := runIDs(`SELECT id FROM sessions WHERE description LIKE '\%alpha\%' ESCAPE '\'`)
	if !slices.Equal(gotLit, []string{"http-pct-1"}) {
		t.Fatalf("REST escaped percents = %v, want [http-pct-1]", gotLit)
	}
	// NOT ILIKE bare excludes alpha rows.
	gotNot := runIDs("SELECT id FROM sessions WHERE description NOT ILIKE %ALPHA% ORDER BY id")
	if !slices.Equal(gotNot, []string{"http-live-1", "http-stop-2"}) {
		t.Fatalf("REST NOT ILIKE = %v, want [http-live-1 http-stop-2]", gotNot)
	}
	// Multiword quoted wildcard with ESCAPE '\'.
	gotEsc := runIDs(`SELECT id FROM sessions WHERE description LIKE '%Stopped alpha%' ESCAPE '\'`)
	if !slices.Equal(gotEsc, []string{"http-stop-1"}) {
		t.Fatalf("REST ESCAPE LIKE = %v, want [http-stop-1]", gotEsc)
	}
	// Malformed bare LIKE + ESCAPE fails with HTTP 400.
	doPost("/api/v1/query", map[string]any{"query": `SELECT id FROM sessions WHERE description LIKE %alpha% ESCAPE '\'`, "local_only": true}, http.StatusBadRequest)

	// /query/complete stays quiet inside bare pattern and offers ESCAPE after quoted string.
	var comp axql.CompletionResult
	if err := json.Unmarshal(doPost("/api/v1/query/complete", map[string]any{"query": "SELECT id FROM sessions WHERE description LIKE %alp"}, http.StatusOK), &comp); err != nil || comp.Context != "pattern" || len(comp.Candidates) != 0 {
		t.Fatalf("REST complete inside bare pattern = %+v err=%v", comp, err)
	}
	if err := json.Unmarshal(doPost("/api/v1/query/complete", map[string]any{"query": "SELECT id FROM sessions WHERE description LIKE '%alpha%' ESC"}, http.StatusOK), &comp); err != nil || len(comp.Candidates) == 0 || comp.Candidates[0].Label != "ESCAPE" {
		t.Fatalf("REST complete ESCAPE = %+v err=%v", comp, err)
	}

	// /query/statements splits multiline bare LIKE with escaped \; cleanly.
	var stmts struct {
		Statements []axql.Span `json:"statements"`
	}
	script := "SELECT id FROM sessions WHERE description LIKE %a\\;b%;\nSELECT id FROM sessions WHERE description LIKE %alpha%;"
	if err := json.Unmarshal(doPost("/api/v1/query/statements", map[string]any{"query": script}, http.StatusOK), &stmts); err != nil || len(stmts.Statements) != 2 {
		t.Fatalf("REST statements = %+v err=%v", stmts, err)
	}

	// /query/schema exposes like_syntax.
	sReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7742/api/v1/query/schema", nil)
	sReq.Header.Set("Authorization", "Bearer "+tok)
	sRec := httptest.NewRecorder()
	srv.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/query/schema = %d %s", sRec.Code, sRec.Body.String())
	}
	var schemaResp struct {
		LikeSyntax *axql.LikeSyntaxSpec `json:"like_syntax"`
	}
	if err := json.Unmarshal(sRec.Body.Bytes(), &schemaResp); err != nil || schemaResp.LikeSyntax == nil ||
		!schemaResp.LikeSyntax.StandardWildcards || schemaResp.LikeSyntax.BareEscape != `\` {
		t.Fatalf("GET /api/v1/query/schema like_syntax = %+v err=%v", schemaResp.LikeSyntax, err)
	}
}

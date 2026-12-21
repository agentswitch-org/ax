package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestBackupHTTPEndpointsAndReadOnlyGuard(t *testing.T) {
	home := t.TempDir()
	proj := filepath.Join(home, "proj")
	bakDir := t.TempDir()
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))

	cfg := config.Default()
	for i := range cfg.Harnesses {
		if cfg.Harnesses[i].Format == "claude" {
			cfg.Harnesses[i].Glob = config.StringList{filepath.Join(home, ".claude", "projects", "*", "*.jsonl")}
		} else {
			cfg.Harnesses[i].Glob = nil
			cfg.Harnesses[i].DB = nil
		}
	}
	cfg.Backups = []config.BackupLocation{{Name: "ssd", URI: bakDir}, {Name: "remote", URI: "s3://invalid", Endpoint: "http://invalid?private-endpoint", Profile: "private-profile"}}
	config.ResolveStores(&cfg, map[string]bool{"claude": true})

	var claudeH config.Harness
	for _, h := range cfg.Harnesses {
		if h.Format == "claude" {
			claudeH = h
			break
		}
	}
	sid := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	_, err := convert.WriteWithID(convert.Conversation{
		Source: session.Session{
			Details: session.Details{ID: sid, Harness: "claude", Dir: proj, Title: "HTTP backup session", Last: now},
			Format:  "claude",
			Created: now,
		},
		Messages: []convert.Message{
			{Role: "user", Time: now, Parts: []convert.Part{{Kind: "text", Text: "hello http backup"}}},
			{Role: "assistant", Model: "claude-sonnet", Time: now.Add(time.Second), Parts: []convert.Part{{Kind: "text", Text: "saved safely"}}},
		},
	}, claudeH, sid, true)
	if err != nil {
		t.Fatal(err)
	}

	const tok = "0123456789abcdef0123456789abcdef"
	srv, err := New(Options{
		Service:    service.New(service.Options{}),
		Token:      tok,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
	})
	if err != nil {
		t.Fatal(err)
	}

	doReq := func(method, target string, body any) *httptest.ResponseRecorder {
		var rdr *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		} else {
			rdr = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, target, rdr)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Origin", "http://example.com")
		req.Host = "example.com"
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "private-") || strings.Contains(rec.Body.String(), bakDir) {
			t.Fatalf("%s exposed backup configuration", target)
		}
		return rec
	}

	// 1. Locations
	w := doReq(http.MethodGet, "/api/v1/backups/locations", nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"ssd"`)) {
		t.Fatalf("locations failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Create
	w = doReq(http.MethodPost, "/api/v1/backups/create", map[string]any{"target": "ssd"})
	if w.Code != http.StatusOK {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Filename     string `json:"filename"`
		SessionCount int    `json:"session_count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.SessionCount != 1 {
		t.Fatalf("bad create response: %s", w.Body.String())
	}

	// 3. List + Merged
	w = doReq(http.MethodGet, "/api/v1/backups?from=ssd", nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(created.Filename)) {
		t.Fatalf("list failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(http.MethodGet, "/api/v1/backups?from=ssd&merged=1", nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(sid)) {
		t.Fatalf("merged list failed: %d %s", w.Code, w.Body.String())
	}

	// 4. Inspect manifest & session preview
	w = doReq(http.MethodGet, "/api/v1/backups/inspect?from=ssd&archive="+created.Filename, nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("hello http backup")) {
		t.Fatalf("inspect manifest failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(http.MethodGet, "/api/v1/backups/inspect?from=ssd&archive="+created.Filename+"&session="+sid, nil)
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte("saved safely")) {
		t.Fatalf("inspect session failed: %d %s", w.Code, w.Body.String())
	}

	// 5. Verify + Restore dry-run
	w = doReq(http.MethodPost, "/api/v1/backups/verify", map[string]any{"from": "ssd", "archive": created.Filename})
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"ok":true`)) {
		t.Fatalf("verify failed: %d %s", w.Code, w.Body.String())
	}
	w = doReq(http.MethodPost, "/api/v1/backups/restore", map[string]any{
		"from": "ssd", "archive": created.Filename, "all": true, "on_conflict": "fork", "dry_run": true,
	})
	if w.Code != http.StatusOK || !bytes.Contains(w.Body.Bytes(), []byte(`"forked":1`)) {
		t.Fatalf("restore dry-run failed: %d %s", w.Code, w.Body.String())
	}

	fileURI := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(bakDir), "/")}).String()
	for _, target := range []string{"", "-", bakDir, fileURI, "s3://invalid", "sftp://invalid"} {
		if got := doReq("GET", "/api/v1/backups?from="+url.QueryEscape(target), nil); got.Code != 400 {
			t.Fatalf("list accepted %q: %d", target, got.Code)
		}
		if got := doReq("POST", "/api/v1/backups/create", map[string]any{"target": target}); got.Code != 400 {
			t.Fatalf("create accepted %q: %d", target, got.Code)
		}
	}
	for _, name := range []string{"-", "../other.axbak", "a/../b.axbak", `C:\data.axbak`, filepath.Join(bakDir, created.Filename), fileURI + "/" + created.Filename, "s3://invalid/a.axbak", "sftp://invalid/a.axbak", "~/a.axbak"} {
		if got := doReq("GET", "/api/v1/backups/inspect?from=ssd&archive="+url.QueryEscape(name), nil); got.Code != 400 || !strings.Contains(got.Body.String(), "relative") {
			t.Fatalf("inspect accepted %q: %d %s", name, got.Code, got.Body.String())
		}
		for _, action := range []string{"verify", "restore"} {
			got := doReq("POST", "/api/v1/backups/"+action, map[string]any{"from": "ssd", "archive": name})
			if got.Code != 400 || !strings.Contains(got.Body.String(), "relative") {
				t.Fatalf("%s accepted %q: %d", action, name, got.Code)
			}
		}
	}
	for _, body := range []map[string]any{{}, {"query": " "}, {"all": true, "dir": home}, {"all": true, "remap_dirs": map[string]string{proj: home}}} {
		body["from"], body["archive"], body["dry_run"] = "ssd", created.Filename, true
		if got := doReq("POST", "/api/v1/backups/restore", body); got.Code != 400 {
			t.Fatalf("unsafe restore %v: %d", body, got.Code)
		}
	}
	if got := doReq("GET", "/api/v1/backups?from=remote", nil); got.Code != 400 {
		t.Fatalf("invalid endpoint %d", got.Code)
	}
	cfg.Mux = "none"
	gateway, err := New(Options{Token: tok, Service: service.New(service.Options{LoadConfig: func() (config.Config, error) { return cfg, nil }})})
	if err != nil {
		t.Fatal(err)
	}
	srv = gateway
	for _, path := range []string{"", "/locations", "/inspect", "/create", "/verify", "/restore"} {
		method := "GET"
		if path == "/create" || path == "/verify" || path == "/restore" {
			method = "POST"
		}
		got := doReq(method, "/api/v1/backups"+path+"?from=ssd", map[string]any{"from": "ssd", "target": "ssd", "archive": created.Filename, "all": true})
		if got.Code != 403 {
			t.Fatalf("stateless %s: %d", path, got.Code)
		}
	}
	cfg.Mux = ""

	// 6. Read-only server rejects backup mutations.
	roSrv, err := New(Options{
		Service:    service.New(service.Options{}),
		Token:      tok,
		ReadOnly:   true,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/backups/create", bytes.NewReader([]byte(`{"target":"ssd"}`)))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Origin", "http://example.com")
	req.Host = "example.com"
	rec := httptest.NewRecorder()
	roSrv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only create, got %d", rec.Code)
	}
}

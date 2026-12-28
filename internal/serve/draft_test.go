package serve

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/service"
)

func TestDraftAccessAndDurability(t *testing.T) {
	s, fm, _, _ := newTestServer(t, false)
	const path = "/api/v1/sessions/s1/draft"
	const token = "test-secret-token-0123456789abcdef"
	const saved = `{"version":1,"text":"private\nline"}`
	var logs bytes.Buffer
	s.logger = newServerLogger(LogLevelInfo, &logs)
	newServer := func(token string, ro bool) *Server {
		a, err := NewTokenAuthenticator(token)
		if err != nil {
			t.Fatal(err)
		}
		other, err := New(Options{Auth: NewChainAuthenticator(testTrustedHeaderAuth{header: "X-User"}, a), Service: s.svc, ReadOnly: ro})
		if err != nil {
			t.Fatal(err)
		}
		return other
	}
	request := func(s *Server, method, path, body, user, origin, scope string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if strings.HasPrefix(user, "Bearer ") {
			r.Header.Set("Authorization", user)
		} else if user != "" {
			r.Header.Set("X-User", user)
		}
		r.Header.Set("Origin", origin)
		r.Header.Set("X-AX-Draft-Scope", scope)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s = %d %s, want %d no-store", method, path, w.Code, w.Body.String(), status)
		}
		return strings.TrimSpace(w.Body.String())
	}
	const auth = "Bearer " + token
	const empty = `{"version":0,"text":""}`
	const put = `{"version":0,"text":"private\nline"}`
	for _, method := range []string{"GET", "PUT"} {
		request(s, method, path, put, "", "", "", 401)
		request(s, method, path, put, auth, "https://elsewhere.test", "", 403)
		request(newServer(token, true), method, path, put, auth, "", "", 403)
		request(newServer(token, false), method, path, put, "viewer@example.com", "", "", 403)
		request(s, method, path, put, auth, "", "old-login", 401)
	}
	for _, body := range []string{`{}`, `{"version":0}`, `{"text":"x"}`, `{"version":0,"text":null}`, `{"version":-1,"text":""}`, `{"version":0,"text":"","attachments":[]}`, put + `{}`} {
		request(s, "PUT", path, body, auth, "", "", 400)
	}
	request(s, "PUT", path, `{"version":0,"text":"`+strings.Repeat("界", service.MaxDraftBytes/3+1)+`"}`, auth, "", "", 413)
	request(s, "GET", "/api/v1/sessions/s/draft", "", auth, "", "", 404)
	request(s, "GET", "/api/v1/sessions/other%2Fs1/draft?host=local", "", auth, "", "", 400)
	if got := request(s, "GET", path, "", auth, "", "", 200); got != empty {
		t.Fatal(got)
	}
	if got := request(s, "PUT", path, put, auth, "", "", 200); got != saved {
		t.Fatal(got)
	}
	wantMode := os.FileMode(0600)
	if runtime.GOOS == "windows" {
		wantMode = 0666 // Go reports only the read-only attribute, not ACLs.
	}
	for _, f := range mustDraftFiles(t) {
		info, err := f.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != wantMode {
			t.Fatalf("unsafe draft file: %v, %v", info, err)
		}
	}
	restarted := newServer(token, false)
	if got := request(restarted, "GET", path+"?host=local", "", auth, "", "", 200); got != saved {
		t.Fatal(got)
	}
	if got := request(newServer("rotated", false), "GET", path, "", "Bearer rotated", "", "", 200); got != empty {
		t.Fatal("previous token draft disclosed")
	}
	if got := request(restarted, "GET", path, "", "local", "", "", 200); got != empty {
		t.Fatal("different provider disclosed")
	}
	request(restarted, "PUT", path, put, "one", "", "", 200)
	if got := request(restarted, "GET", path, "", "two", "", "", 200); got != empty {
		t.Fatal("different user disclosed")
	}
	if got := request(restarted, "PUT", path, put, auth, "", "", 409); got != saved {
		t.Fatal(got)
	}
	request(restarted, "PUT", path, `{"version":1,"text":""}`, auth, "", "", 200)
	if got := request(s, "PUT", path, put, auth, "", "", 409); got != `{"version":2,"text":""}` {
		t.Fatal(got)
	}
	if len(fm.sent) != 0 || strings.Contains(logs.String(), "private") {
		t.Fatal("draft input was sent or logged")
	}
}

func mustDraftFiles(t *testing.T) []os.DirEntry {
	t.Helper()
	files, err := os.ReadDir(axdir.StatePath("drafts"))
	if err != nil || len(files) == 0 {
		t.Fatal("no draft storage", err)
	}
	return files
}

func TestDraftConcurrentWritersAndCorruption(t *testing.T) {
	a, _, _, _ := newTestServer(t, false)
	b, err := New(Options{Service: a.svc, Auth: a.auth})
	if err != nil {
		t.Fatal(err)
	}
	put := func(s *Server, text string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("PUT", "/api/v1/sessions/s1/draft", strings.NewReader(`{"version":0,"text":"`+text+`"}`))
		r.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	var wg sync.WaitGroup
	var first, second *httptest.ResponseRecorder
	wg.Go(func() { first = put(a, "phone") })
	wg.Go(func() { second = put(b, "desktop") })
	wg.Wait()
	if first.Code == 409 {
		first, second = second, first
	}
	var doc draftDocument
	if first.Code != 200 || second.Code != 409 || first.Body.String() != second.Body.String() || json.Unmarshal(first.Body.Bytes(), &doc) != nil || doc.Version != 1 || (doc.Text != "phone" && doc.Text != "desktop") {
		t.Fatal(first, second)
	}
	for _, f := range mustDraftFiles(t) {
		if filepath.Ext(f.Name()) == ".json" {
			if err := os.WriteFile(axdir.StatePath("drafts", f.Name()), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if put(a, "overwrite").Code != 500 {
		t.Fatal("corrupt copy treated as empty")
	}
}

func TestPinnedStageRejectsFallback(t *testing.T) {
	s, m, _, _ := newTestServer(t, false)
	for _, pin := range []string{`null`, `""`, `"old-run"`} {
		for _, extra := range []string{`"enter":false`, `"enter":true`, `"interrupt":true`, `"resume_if_stopped":true`} {
			r := httptest.NewRequest("POST", "/api/v1/sessions/s1/send", strings.NewReader(`{"run_id":`+pin+`,"text":"not a mux paste","request_id":"00000000-0000-4000-8000-000000000048",`+extra+`}`))
			r.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code < 400 || w.Code >= 500 || !strings.Contains(w.Body.String(), `"delivery":"rejected"`) || len(m.sent) != 0 || len(m.opened) != 0 {
				t.Fatalf("pin %s: %d %s", pin, w.Code, w.Body.String())
			}
		}
	}
}

func TestNoTerminalRejectsStagingOnly(t *testing.T) {
	s, m, _, _ := newTestServer(t, false)
	s.noTerminal = true
	for _, tc := range []struct {
		body     string
		status   int
		delivery string
	}{
		{`{"text":"x","enter":false,"run_id":"old"}`, 403, "rejected"},
		{`{"text":"x","enter":false}`, 403, "rejected"},
		{`{"text":"x","enter":false,"interrupt":true}`, 403, "rejected"},
		{`{"text":"x","interrupt":true,"run_id":"old"}`, 403, "rejected"},
		{`{"interrupt":true,"enter":false}`, 200, "interrupted"},
		{`{"interrupt":true}`, 200, "interrupted"},
		{`{"text":"submit"}`, 200, "submitted"},
	} {
		r := httptest.NewRequest("POST", "/api/v1/sessions/s1/send", strings.NewReader(tc.body))
		r.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), `"delivery":"`+tc.delivery+`"`) {
			t.Fatalf("%s: %d %s", tc.body, w.Code, w.Body)
		}
	}
	if len(m.sent) != 1 || m.sent[0] != "%1:submit" || len(m.opened) != 0 {
		t.Fatalf("sent %v, opened %v", m.sent, m.opened)
	}
}

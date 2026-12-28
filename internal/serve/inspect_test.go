package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestSessionContractDiscovery(t *testing.T) {
	srv, _, _, rows := newTestServer(t, true)
	get := func(path string, auth bool, status int) []byte {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/"+path, nil)
		if auth {
			req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	get("contract", false, 401)
	var contract struct {
		Version int
		Enums   map[string][]string
		History struct {
			StartAfter string `json:"start_after"`
			MaxLimit   int    `json:"max_limit"`
		}
	}
	data := get("contract", true, 200)
	if json.Unmarshal(data, &contract) != nil || contract.Version != 1 ||
		!slices.Contains(contract.Enums["capabilities"], "history_pages") || !slices.Contains(contract.Enums["capabilities"], "run_input") ||
		!slices.Contains(contract.Enums["delivery"], "unknown") || !slices.Contains(contract.Enums["event"], "reset") {
		t.Fatalf("missing client contract: %s", data)
	}
	var inspected service.SessionInspection
	if err := json.Unmarshal(get("sessions/s1/inspect?host=local", true, 200), &inspected); err != nil ||
		!inspected.Capabilities.HistoryPages || !inspected.Capabilities.Events || inspected.Capabilities.RunInput || inspected.Capabilities.Send {
		t.Fatalf("read-only inspection: %+v %v", inspected, err)
	}
	var page struct {
		SessionID string `json:"session_id"`
		Cursor    string
		Turns     []session.Turn
	}
	path := fmt.Sprintf("sessions/s1/turns?host=local&after=%s&limit=%d", contract.History.StartAfter, contract.History.MaxLimit)
	if err := json.Unmarshal(get(path, true, 200), &page); err != nil || page.SessionID != inspected.Key || page.Cursor == "" || len(page.Turns) != 1 || page.Turns[0].Text != "hello api" {
		t.Fatalf("discovered page settings: %+v %v", page, err)
	}
	get("sessions/s1/turns?after=0&limit="+strconv.Itoa(contract.History.MaxLimit+1), true, 400)
	if err := os.Remove((*rows)[0].File); err != nil {
		t.Fatal(err)
	}
	inspected = service.SessionInspection{}
	if err := json.Unmarshal(get("sessions/s1/inspect?host=local", true, 200), &inspected); err != nil || inspected.Capabilities.HistoryPages || inspected.Capabilities.Events {
		t.Fatalf("advertised missing journal: %+v %v", inspected, err)
	}
	get(path, true, 404)
	get("sessions/s1/events?host=local", true, 404)
}

func TestSessionInspectSendReceipt(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	const requestID = "00000000-0000-4000-8000-000000000046"
	for range 2 {
		req := httptest.NewRequest("POST", "/api/v1/sessions/s1/send", strings.NewReader(`{"text":"one","request_id":"`+requestID+`"}`))
		req.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		var got struct {
			OK        bool   `json:"ok"`
			RequestID string `json:"request_id"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.OK || got.RequestID != requestID {
			t.Fatalf("unexpected receipt: %d %s", w.Code, w.Body)
		}
	}
	if len(fm.sent) != 1 {
		t.Fatalf("request replayed: %v", fm.sent)
	}
}

func TestSessionInspectManagedStageRequiresTerminal(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	srv.svc = service.New(service.Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", Hosts: []config.Host{{Name: "peer", Transport: "ssh peer"}}}, nil
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion, Capability: &wire.Capability{StageDraft: true},
				Sessions: []wire.Session{{Details: session.Details{ID: "s1", Harness: "pi"}, Managed: true,
					Runtime: state.Runtime{State: state.Live, ManagedRunID: "current"}}},
			}, nil
		},
	})
	for _, disabled := range []bool{false, true} {
		srv.noTerminal = disabled
		r := httptest.NewRequest("GET", "/api/v1/sessions/s1/inspect?host=peer", nil)
		r.Header.Set("Authorization", "Bearer test-secret-token-0123456789abcdef")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var got service.SessionInspection
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.RunID != "current" ||
			got.Capabilities.HistoryPages || got.Capabilities.RunInput ||
			got.Capabilities.Stage != (!disabled && terminalSupported()) || !got.Capabilities.Send || disabled && got.Capabilities.Terminal {
			t.Fatalf("no-terminal=%t: %d %s", disabled, w.Code, w.Body)
		}
	}
}

type unidentifiedDraftUser struct{ Authenticator }

func (unidentifiedDraftUser) Authenticate(*http.Request) (Identity, bool) {
	return Identity{Provider: "test"}, true
}

func TestSessionInspectMirrorsDraftIdentity(t *testing.T) {
	srv, _, _, _ := newTestServer(t, false)
	srv.auth = unidentifiedDraftUser{srv.auth}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/sessions/s1/inspect", nil))
	var got service.SessionInspection
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.Capabilities.Draft || !got.Capabilities.Events {
		t.Fatalf("unidentified user: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/sessions/s1/draft", nil))
	if w.Code != 403 {
		t.Fatalf("draft access: %d %s", w.Code, w.Body)
	}
}

func TestSessionInspectRespondAuthorization(t *testing.T) {
	srv, fm, _, _ := newTestServer(t, false)
	srv.auth = testTrustedHeaderAuth{header: "X-User"}
	srv.noTerminal = true
	var logs bytes.Buffer
	srv.logger = newServerLogger(LogLevelInfo, &logs)
	call := func(method, path, user, origin, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/sessions/"+path, strings.NewReader(body))
		req.Header.Set("X-User", user)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	const body = `{"run_id":"old","prompt_id":"per_1","challenge":"never-log-this","choice":"once"}`
	call("GET", "s1/inspect", "", "", "", 401)
	call("POST", "s1/respond", "", "", body, 401)
	call("POST", "s1/respond", "viewer@example.com", "", body, 403)
	call("POST", "s1/respond", "writer", "https://elsewhere.example", body, 403)
	call("GET", "s1/events", "writer", "https://elsewhere.example", "", 403)
	var crossOrigin service.SessionInspection
	data := call("GET", "s1/inspect", "writer", "https://elsewhere.example", "", 200)
	if json.Unmarshal([]byte(data), &crossOrigin) != nil || crossOrigin.Capabilities != (service.SessionCapabilities{Turns: true}) || crossOrigin.Prompt != nil {
		t.Fatalf("cross-origin capabilities: %s", data)
	}
	call("POST", "s1/respond", "writer", "", `{"text":"yes"}`, 400)
	call("POST", "s1/respond", "writer", "", body+`{}`, 400)
	call("POST", "s1/respond", "writer", "", strings.Replace(body, "once", "always", 1), 400)
	if got := call("POST", "s1/respond", "writer", "", body, 409); !strings.Contains(got, `"code":"prompt_changed"`) {
		t.Fatalf("stale reply: %s", got)
	}
	call("GET", "s/inspect", "writer", "", "", 404)
	call("GET", "s1/inspect?host=missing", "writer", "", "", 400)
	call("POST", "host%2Fs1/send?host=other", "writer", "", `{"text":"wrong"}`, 400)
	call("POST", "s1/send?host=local&host=other", "writer", "", `{"text":"wrong"}`, 400)
	call("POST", "s1/send?host=%FF%zz", "writer", "", `{"text":"wrong"}`, 400)
	for _, path := range []string{
		"peer%2Fs1/send?host=", "s1/send?host=&host=peer", "s1/send?host=peer&host=", "s1/send?host=&host=",
		"s1/send?Host=peer", "s1/send?host[]=peer", "s1/send?host=%FF", "s1/send?host=box%09one",
		"local%2Fs1/send", "peer%2Fs1%2Fmore/send", "%20s1/send",
	} {
		call("POST", path, "writer", "", `{"text":"wrong"}`, 400)
	}
	var local service.SessionInspection
	data = call("GET", "s1/inspect?host=", "writer", "", "", 200)
	if err := json.Unmarshal([]byte(data), &local); err != nil || local.Host != "" || local.Key != "s1" || local.ID != "s1" || local.Harness != "claude" {
		t.Fatalf("empty host did not select local Session: %s %v", data, err)
	}
	for _, user := range []string{"writer", "viewer@example.com"} {
		var got service.SessionInspection
		data := call("GET", "s1/inspect?host=local", user, "", "", 200)
		if err := json.Unmarshal([]byte(data), &got); err != nil || got.ID != "s1" || got.Host != "" || got.Harness != "claude" || got.Prompt != nil || !got.Capabilities.Turns || !got.Capabilities.Events || got.Capabilities.Terminal || got.Capabilities.Stage || got.Capabilities.Draft != (user == "writer") {
			t.Fatalf("%s %s: %v", user, data, err)
		}
		if user != "writer" && (got.Capabilities.Interrupt || got.Capabilities.Send || got.Capabilities.Respond) {
			t.Fatalf("read-only capabilities %s", data)
		}
	}
	srv.readOnly = true
	call("POST", "s1/respond", "writer", "", body, 403)
	if len(fm.sent) != 0 || len(fm.opened) != 0 || strings.Contains(logs.String(), "never-log-this") || !strings.Contains(logs.String(), "/api/v1/sessions/{id}/respond") {
		t.Fatalf("unexpected mutation or diagnostics: %s", logs.String())
	}
}

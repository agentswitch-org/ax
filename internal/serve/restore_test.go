package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type serveRestoreMux struct {
	inv       mux.Inventory
	paneCalls []string
}

func (m *serveRestoreMux) Active() bool                                            { return true }
func (m *serveRestoreMux) HasWindows() bool                                        { return true }
func (m *serveRestoreMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *serveRestoreMux) Panes() []mux.Pane                                       { return m.inv.Panes }
func (m *serveRestoreMux) Focus(string) error                                      { return nil }
func (m *serveRestoreMux) Send(string, string, bool) error                         { return nil }
func (m *serveRestoreMux) Interrupt(string) error                                  { return nil }
func (m *serveRestoreMux) PaneTail(string, int) string                             { return "" }
func (m *serveRestoreMux) MoveWindow(string, string) error                         { return nil }
func (m *serveRestoreMux) CloseWindow(string) error                                { return nil }
func (m *serveRestoreMux) Inventory() (mux.Inventory, error)                       { return m.inv, nil }
func (m *serveRestoreMux) IdleShells(panes []mux.Pane) map[string]bool {
	out := make(map[string]bool, len(panes))
	for _, p := range panes {
		if k := p.Target(); k != "" && p.Shell() && p.SessionID == "" && p.Agent == "" {
			out[k] = true
		}
	}
	return out
}
func (m *serveRestoreMux) RestorePane(_ mux.Location, paneID string, _ int, a mux.AgentPlacement) error {
	m.paneCalls = append(m.paneCalls, paneID+"="+a.Agent)
	return nil
}

func TestServeRestoreEndpoints(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/serve-restore.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldWin := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "web"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldWin, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-web", "claude", true, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newWin := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@0", Window: "web"}
	sm := &serveRestoreMux{
		inv: mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]mux.LocationRecord{newWin.Key(): {Location: newWin, WindowIndex: 1, Dirs: []string{repo}}},
			Panes:    []mux.Pane{{Location: newWin, WindowIndex: 1, PaneIndex: 0, ID: "%8", Window: "@0", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 444}},
		},
	}
	cfg := config.Config{
		Mux: "tmux",
		Harnesses: []config.Harness{{
			Name:            "claude",
			Format:          "claude",
			ResumeArgv:      []string{"claude", "--resume", "{id}"},
			SkipPermissions: "--dangerously-skip-permissions",
		}},
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        sm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-web", Harness: "claude", Dir: repo, Title: "Web restore"}}}
		},
	})
	const tok = "test-secret-token-0123456789abcdef"
	srv, err := New(Options{Service: svc, Token: tok})
	if err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/v1/restore/plan
	req := httptest.NewRequest(http.MethodGet, "/api/v1/restore/plan", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/restore/plan status=%d body=%s", rec.Code, rec.Body.String())
	}
	var plan service.RestorePlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "sess-web" {
		t.Fatalf("plan = %+v, want 1 entry for sess-web", plan)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/v1/restore/plan?scope=invalid", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("GET /api/v1/restore/plan?scope=invalid status=%d, want 400", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/restore", bytes.NewBufferString(`{"stagger_ms":-1}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res service.RestoreResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res.Restored != 1 || len(sm.paneCalls) != 1 || sm.paneCalls[0] != "%8=sess-web" {
		t.Fatalf("unexpected restore result=%+v calls=%v", res, sm.paneCalls)
	}

	// 3. Read-only server must reject POST /api/v1/restore and /dismiss.
	ro, err := New(Options{Service: svc, Token: tok, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/api/v1/restore", bytes.NewBufferString(`{}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	rec = httptest.NewRecorder()
	ro.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only POST /api/v1/restore status=%d, want 403", rec.Code)
	}
}

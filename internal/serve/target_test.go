//go:build !windows

package serve

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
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
	want := []string{"send-keys -H -t %12 61 03 0d"}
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

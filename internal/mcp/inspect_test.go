package mcp

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestMCPInspectRespondAndReceipt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := &stubMux{}
	svc := service.New(service.Options{Mux: m, LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: "chosen", Harness: "pi"}}}
	}})
	for _, ro := range []bool{true, false} {
		srv, err := New(Options{Service: svc, ReadOnly: ro})
		if err != nil {
			t.Fatal(err)
		}
		tools, _ := json.Marshal(srv.tools())
		if !strings.Contains(string(tools), `"ax_inspect_session"`) || strings.Contains(string(tools), `"ax_respond"`) == ro {
			t.Fatalf("tools readOnly=%t: %s", ro, tools)
		}
		out, failed := srv.callTool(t.Context(), "ax_inspect_session", json.RawMessage(`{"id":"chosen"}`))
		var inspect service.SessionInspection
		if failed || json.Unmarshal([]byte(out), &inspect) != nil || inspect.ID != "chosen" || inspect.Capabilities != (service.SessionCapabilities{Turns: true}) {
			t.Fatalf("inspect: %s", out)
		}
		out, failed = srv.callTool(t.Context(), "ax_respond", json.RawMessage(`{"id":"chosen","run_id":"old","prompt_id":"per_1","challenge":"old","choice":"reject"}`))
		if !failed || strings.Contains(out, "read-only") != ro || len(m.sent) != 0 {
			t.Fatalf("respond: %s", out)
		}
		if ro {
			continue
		}
		const args = `{"id":"chosen","text":"once","request_id":"00000000-0000-4000-8000-000000000005"}`
		for range 2 {
			out, failed = srv.callTool(t.Context(), "ax_send_message", json.RawMessage(args))
			if failed || !strings.Contains(out, `"request_id":"00000000-0000-4000-8000-000000000005"`) {
				t.Fatalf("receipt: %s", out)
			}
		}
		for _, bad := range []string{strings.Replace(args, "once", "changed", 1), `{"id":"chosen","text":"stale","run_id":null}`, `{"id":"chosen","text":"stale","run_id":"old","enter":false,"request_id":"00000000-0000-4000-8000-000000000006"}`} {
			if _, failed := srv.callTool(t.Context(), "ax_send_message", json.RawMessage(bad)); !failed {
				t.Fatalf("accepted %s", bad)
			}
		}
		if len(m.sent) != 1 || m.sent[0] != "chosen:once" {
			t.Fatalf("unexpected delivery: %v", m.sent)
		}
	}
}

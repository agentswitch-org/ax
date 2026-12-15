package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type stubMux struct {
	sent []string
}

func (stubMux) Active() bool                            { return true }
func (stubMux) HasWindows() bool                        { return true }
func (stubMux) Open(_, _, _, _, _ string, _ bool) error { return nil }
func (stubMux) Panes() []mux.Pane                       { return nil }
func (stubMux) Focus(string) error                      { return nil }
func (s *stubMux) Send(id, text string, _ bool) error {
	s.sent = append(s.sent, id+":"+text)
	return nil
}
func (stubMux) Interrupt(string) error          { return nil }
func (stubMux) PaneTail(string, int) string     { return "" }
func (stubMux) MoveWindow(string, string) error { return nil }
func (stubMux) CloseWindow(string) error        { return nil }

func TestMCPServerInitializeListAndCall(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fm := &stubMux{}
	now := time.Now().UTC()
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "mcp-s1", Harness: "claude", Title: "MCP Test Session", Last: now},
				Format:  "claude",
			}}
		},
	})

	srv, err := New(Options{Service: svc, ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ax_list_sessions","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ax_send_message","arguments":{"id":"mcp-s1","text":"hi from mcp"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"nonexistent/method"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d responses, want 5 (notification should not reply):\n%s", len(lines), out.String())
	}

	var r1, r2, r3, r4, r5 map[string]any
	for i, dst := range []*map[string]any{&r1, &r2, &r3, &r4, &r5} {
		if err := json.Unmarshal([]byte(lines[i]), dst); err != nil {
			t.Fatalf("response %d invalid JSON: %v", i+1, err)
		}
	}
	if !strings.Contains(lines[0], ProtocolVersion) {
		t.Fatalf("initialize missing protocol version: %s", lines[0])
	}
	if !strings.Contains(lines[1], "ax_list_sessions") || !strings.Contains(lines[1], "ax_send_message") {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}
	if !strings.Contains(lines[2], "MCP Test Session") {
		t.Fatalf("ax_list_sessions missing session: %s", lines[2])
	}
	if len(fm.sent) != 1 || fm.sent[0] != "mcp-s1:hi from mcp" {
		t.Fatalf("ax_send_message did not deliver: %v (resp=%s)", fm.sent, lines[3])
	}
	for _, name := range []string{"ax_send_message", "ax_focus_session", "ax_update_metadata"} {
		got, failed := srv.callTool(t.Context(), name, json.RawMessage(`{"id":"peer/mcp-s1","text":"unsafe"}`))
		if !failed || !strings.Contains(got, service.ErrInvalidInput.Error()) || len(fm.sent) != 1 {
			t.Fatalf("%s peer key: %s %v", name, got, fm.sent)
		}
	}
	if r5["error"] == nil {
		t.Fatalf("expected JSON-RPC error for unknown method: %s", lines[4])
	}

	// Read-only server hides and rejects mutating tools.
	roSrv, err := New(Options{Service: svc, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var roOut bytes.Buffer
	roIn := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"ax_send_message\",\"arguments\":{\"id\":\"mcp-s1\",\"text\":\"blocked\"}}}\n"
	if err := roSrv.Serve(context.Background(), strings.NewReader(roIn), &roOut); err != nil {
		t.Fatal(err)
	}
	roLines := strings.Split(strings.TrimSpace(roOut.String()), "\n")
	if strings.Contains(roLines[0], "ax_send_message") {
		t.Fatalf("read-only tools/list exposed ax_send_message: %s", roLines[0])
	}
	if !strings.Contains(roLines[1], `"isError":true`) || !strings.Contains(roLines[1], "read-only") {
		t.Fatalf("read-only call should fail with isError: %s", roLines[1])
	}
}

func TestMCPServeCancelsIdleReader(t *testing.T) {
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	srv, err := New(Options{Service: svc, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	defer pw.Close()
	defer pr.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(ctx, pr, io.Discard)
	}()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("Serve error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Serve blocked on idle stdin after context cancellation")
	}
}

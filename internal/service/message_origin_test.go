package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/messageorigin"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

type originTestMux struct {
	sent        []string
	interrupted []string
	sendErr     error
	inv         mux.Inventory
}

func (m *originTestMux) Active() bool                      { return true }
func (m *originTestMux) HasWindows() bool                  { return true }
func (m *originTestMux) Panes() []mux.Pane                 { return m.inv.Panes }
func (m *originTestMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *originTestMux) Focus(string) error                { return nil }
func (m *originTestMux) Send(target, text string, enter bool) error {
	if m.sendErr != nil {
		return m.sendErr
	}
	m.sent = append(m.sent, target+":"+text)
	return nil
}
func (m *originTestMux) Interrupt(target string) error {
	m.interrupted = append(m.interrupted, target)
	return nil
}
func (m *originTestMux) PaneTail(string, int) string                             { return "" }
func (m *originTestMux) MoveWindow(string, string) error                         { return nil }
func (m *originTestMux) CloseWindow(string) error                                { return nil }
func (m *originTestMux) Open(string, string, string, string, string, bool) error { return nil }

func newOriginTestService(t *testing.T, id string, m *originTestMux) *Service {
	t.Helper()
	loc := mux.Location{Instance: "1:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "agent"}
	m.inv = mux.Inventory{
		Scope:    "tmux:/tmp/origin-test.sock",
		Complete: true,
		Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
		Panes: []mux.Pane{
			{
				ID:              "%1",
				Locator:         "work:1.0",
				Location:        loc,
				Cmd:             "claude",
				Agent:           "claude",
				SessionID:       id,
				SessionVerified: true,
			},
		},
	}
	sess := session.Session{
		Details: session.Details{ID: id, Harness: "claude", Dir: t.TempDir()},
		Format:  "claude",
	}
	cfg := config.Config{Offline: true, Mux: "tmux", Harnesses: []config.Harness{{Name: "claude", Format: "claude"}}}
	return New(Options{
		AllowHeadless: true,
		LocalOnly:     true,
		Mux:           m,
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
	})
}

func TestServiceSendOriginAttributionAndReplayAndFailures(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("AX_ORIGIN_CLIENT", "")

	targetID := uuid.NewString()
	m := &originTestMux{}
	svc := newOriginTestService(t, targetID, m)

	// 1. MCP send via short ID prefix pins the canonical full targetID and records automation.
	const mcpPrompt = "MCP-SECRET-SEND-TOKEN-31415"
	reqID := uuid.NewString()
	tMCP := time.Now().UTC()
	replayed, err := svc.SendWithReceipt(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID:        targetID[:8],
		Text:      mcpPrompt,
		Enter:     true,
		RequestID: reqID,
	})
	if err != nil || replayed {
		t.Fatalf("MCP SendWithReceipt = (replayed=%v, err=%v), want (false, nil)", replayed, err)
	}

	// 2. Replaying the same RequestID must NOT record a second attribution entry.
	replayed, err = svc.SendWithReceipt(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID:        targetID[:8],
		Text:      mcpPrompt,
		Enter:     true,
		RequestID: reqID,
	})
	if err != nil || !replayed {
		t.Fatalf("replay SendWithReceipt = (replayed=%v, err=%v), want (true, nil)", replayed, err)
	}

	// 3. No-enter staging and interrupt-only must record NOTHING.
	if err := svc.Send(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID: targetID, Text: "staged-no-enter", Enter: false,
	}); err != nil {
		t.Fatalf("no-enter Send: %v", err)
	}
	if err := svc.Send(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID: targetID, Interrupt: true,
	}); err != nil {
		t.Fatalf("interrupt-only Send: %v", err)
	}

	// 4. Partial send (ErrTextStaged) and delivery-unknown (io.EOF) must record NOTHING.
	m.sendErr = mux.ErrTextStaged
	if err := svc.Send(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID: targetID, Text: "partial-staged-err", Enter: true,
	}); !errors.Is(err, mux.ErrTextStaged) {
		t.Fatalf("expected ErrTextStaged, got %v", err)
	}
	m.sendErr = io.EOF
	if err := svc.Send(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID: targetID, Text: "delivery-unknown-err", Enter: true,
	}); !IsDeliveryUnknown(err) {
		t.Fatalf("expected ErrDeliveryUnknown, got %v", err)
	}
	m.sendErr = nil

	// 5. HTTP with spoofed X-AX-Web-Client header must NEVER attribute human or automation,
	//    AND must suppress any coincidental native submit marker in the same window.
	tHTTP := time.Now().UTC()
	if err := messageorigin.RecordNativeSubmit(targetID, "run1", tHTTP); err != nil {
		t.Fatalf("RecordNativeSubmit: %v", err)
	}
	const httpPrompt = "HTTP-HEADER-SPOOF-PROMPT-9981"
	if err := svc.Send(caller.HTTP(t.Context(), "0123456789abcdef0123456789abcdef"), SendOptions{
		ID: targetID, Text: httpPrompt, Enter: true,
	}); err != nil {
		t.Fatalf("HTTP Send: %v", err)
	}

	// Verify no raw prompt text appears anywhere on disk.
	originDir := filepath.Join(stateDir, "ax", "message-origin")
	entries, err := os.ReadDir(originDir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", originDir, err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(originDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{mcpPrompt, httpPrompt, "staged-no-enter", "partial-staged-err", "delivery-unknown-err"} {
			if strings.Contains(string(raw), secret) {
				t.Fatalf("raw text %q leaked into %s", secret, e.Name())
			}
		}
	}

	// Verify lookups on the canonical targetID.
	ov := messageorigin.Load()
	if o, s := ov.Lookup(targetID, 1, tMCP.Add(100*time.Millisecond), mcpPrompt); o != messageorigin.OriginAutomation || s != "" {
		t.Fatalf("MCP turn 1 = (%q, %q), want (automation, '')", o, s)
	}
	// Second identical turn must NOT match because replay did not create a second record.
	if o, s := ov.Lookup(targetID, 2, tMCP.Add(200*time.Millisecond), mcpPrompt); o != "" || s != "" {
		t.Fatalf("replayed duplicate turn 2 = (%q, %q), want empty", o, s)
	}
	// Staged / failed / delivery-unknown texts have zero records.
	for i, text := range []string{"staged-no-enter", "partial-staged-err", "delivery-unknown-err"} {
		if o, s := ov.Lookup(targetID, 10+i, tMCP.Add(150*time.Millisecond), text); o != "" || s != "" {
			t.Fatalf("unsubmitted/failed %q attributed (%q, %q)", text, o, s)
		}
	}
	// HTTP send with web header returns conservative empty (not human, not automation).
	if o, s := ov.Lookup(targetID, 20, tHTTP.Add(100*time.Millisecond), httpPrompt); o != "" || s != "" {
		t.Fatalf("HTTP send with header attributed (%q, %q), want empty", o, s)
	}
}

func TestServiceSendUnaffectedByAttributionStorageError(t *testing.T) {
	// Place a regular file specifically at $XDG_STATE_HOME/ax/message-origin so
	// messageorigin.RecordSend fails with ENOTDIR while AX state itself works.
	stateRoot := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateRoot)
	axRoot := filepath.Join(stateRoot, "ax")
	if err := os.MkdirAll(axRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(axRoot, "message-origin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	targetID := uuid.NewString()
	m := &originTestMux{}
	svc := newOriginTestService(t, targetID, m)

	if err := svc.Send(caller.Stdio(t.Context(), "mcp"), SendOptions{
		ID: targetID, Text: "must still deliver", Enter: true,
	}); err != nil {
		t.Fatalf("attribution storage failure disturbed normal send: %v", err)
	}
	if len(m.sent) != 1 {
		t.Fatalf("expected 1 mux delivery, got %v", m.sent)
	}
}

func TestServeDraftStageNeverRecordsOrigin(t *testing.T) {
	if runtime.GOOS == "windows" || !broker.Available() {
		t.Skip("managed broker is unix-only")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	testcmd.OwnSupervisors(t)
	cfgPath := filepath.Join(dir, "ax.toml")
	if err := os.WriteFile(cfgPath, []byte("offline = true\nauto_stores = false\nmux = \"none\"\n[peer_policy]\nmode = \"full\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)

	id := uuid.NewString()
	info, err := broker.Start(t.Context(), broker.Spec{
		ID:      id,
		Harness: "fixture",
		Format:  "fixture",
		Dir:     dir,
		Env:     os.Environ(),
		Argv:    []string{"/bin/sh", "-c", "stty raw -echo; exec /bin/cat >/dev/null"},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("broker.Start: %v", err)
	}

	payload, err := json.Marshal(SendOptions{
		ID:        id,
		RunID:     info.RunID,
		RequestID: uuid.NewString(),
		Text:      "draft-only-not-submitted",
		Enter:     false,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := ServeDraftStage(caller.SSHReceiver(t.Context()), bytes.NewReader(payload), &out); err != nil {
		t.Fatalf("ServeDraftStage: %v", err)
	}
	originDir := filepath.Join(dir, "ax", "message-origin")
	if entries, err := os.ReadDir(originDir); err == nil && len(entries) > 0 {
		t.Fatalf("ServeDraftStage created unexpected origin files: %v", entries)
	}
}

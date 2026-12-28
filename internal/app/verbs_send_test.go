package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
)

func TestParseSendArgsEdgeCases(t *testing.T) {
	// Text containing flag-like tokens must not be parsed as ax flags once text starts.
	id, text, stdin, noEnter, interrupt, hasText, noResume, err := parseSendArgs([]string{"sess1", "run", "--foo", "--no-enter"})
	if err != nil {
		t.Fatalf("parseSendArgs: %v", err)
	}
	if id != "sess1" || text != "run --foo --no-enter" || stdin || noEnter || interrupt || !hasText || noResume {
		t.Fatalf("unexpected result: id=%q text=%q stdin=%v noEnter=%v interrupt=%v hasText=%v", id, text, stdin, noEnter, interrupt, hasText)
	}

	// Explicit -- stops flag parsing before flag-like text.
	id, text, _, noEnter, _, hasText, noResume, err = parseSendArgs([]string{"--no-resume", "--no-enter", "sess1", "--", "--literal"})
	if err != nil {
		t.Fatalf("parseSendArgs(--): %v", err)
	}
	if id != "sess1" || text != "--literal" || !noEnter || !hasText || !noResume {
		t.Fatalf("unexpected -- result: id=%q text=%q noEnter=%v hasText=%v", id, text, noEnter, hasText)
	}

	// --interrupt with no text sets hasText=false so no stray Enter is sent.
	id, text, _, _, interrupt, hasText, _, err = parseSendArgs([]string{"--interrupt", "sess1"})
	if err != nil {
		t.Fatalf("parseSendArgs(--interrupt): %v", err)
	}
	if id != "sess1" || text != "" || !interrupt || hasText {
		t.Fatalf("unexpected --interrupt result: id=%q text=%q interrupt=%v hasText=%v", id, text, interrupt, hasText)
	}

	// --stdin combined with positional text must fail.
	if _, _, _, _, _, _, _, err := parseSendArgs([]string{"--stdin", "sess1", "extra"}); err == nil {
		t.Fatal("expected error combining --stdin with positional text")
	}
}

func TestSnippetLinesStreaming(t *testing.T) {
	p := filepath.Join(t.TempDir(), "transcript.txt")
	content := "line one\n\nline three\nline four\nline five\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got := snippetLines(p, []int{5, 2, 1, 99, 3}, 2)
	want := []string{"line five", "line one"}
	if !slices.Equal(got, want) {
		t.Fatalf("snippetLines = %q, want %q", got, want)
	}
}

func TestStoreRootAndGrokBinarySharedHelpers(t *testing.T) {
	root, ok := config.StoreRoot("claude", config.Store{Glob: "/home/u/.claude/projects/*/*.jsonl"})
	if !ok || filepath.ToSlash(root) != "/home/u/.claude" {
		t.Fatalf("StoreRoot(claude) = %q, %v", root, ok)
	}
	root, ok = config.StoreRoot("codex", config.Store{Glob: "/home/u/.codex/archived_sessions/rollout-*.jsonl"})
	if !ok || filepath.ToSlash(root) != "/home/u/.codex" {
		t.Fatalf("StoreRoot(codex archived) = %q, %v", root, ok)
	}
	if !live.IsGrokBinary("grok") || !live.IsGrokBinary("grok-1.2.3-macos-arm64") || live.IsGrokBinary("grok-wrapper") {
		t.Fatal("IsGrokBinary classification mismatch")
	}
}

type openCodeHomeStubMux struct {
	sent        []string
	interrupted []string
	inv         mux.Inventory
}

func (m *openCodeHomeStubMux) Active() bool                      { return true }
func (m *openCodeHomeStubMux) HasWindows() bool                  { return true }
func (m *openCodeHomeStubMux) Panes() []mux.Pane                 { return m.inv.Panes }
func (m *openCodeHomeStubMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *openCodeHomeStubMux) Focus(string) error                { return nil }
func (m *openCodeHomeStubMux) Send(target, text string, _ bool) error {
	m.sent = append(m.sent, target+":"+text)
	return nil
}
func (m *openCodeHomeStubMux) Interrupt(target string) error {
	m.interrupted = append(m.interrupted, target)
	return nil
}
func (m *openCodeHomeStubMux) PaneTail(string, int) string                             { return "" }
func (m *openCodeHomeStubMux) MoveWindow(string, string) error                         { return nil }
func (m *openCodeHomeStubMux) CloseWindow(string) error                                { return nil }
func (m *openCodeHomeStubMux) Open(string, string, string, string, string, bool) error { return nil }

func TestAppSendRejectsOpenCodeHomeScreenWithStaleLaunchTag(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ax.toml")
	if err := os.WriteFile(cfgPath, []byte("mux = \"tmux\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("XDG_STATE_HOME", dir)

	loc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "oc"}
	stub := &openCodeHomeStubMux{
		inv: mux.Inventory{
			Scope:    "tmux:/tmp/oc-home.sock",
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes: []mux.Pane{
				{ID: "%5", Locator: "work:1.0", Location: loc, Cmd: "opencode", Agent: "opencode", Tag: "ses_old123456", SessionID: ""},
			},
		},
	}
	origExit := exitFn
	t.Cleanup(func() { exitFn = origExit })
	exitCode := 0
	exitFn = func(code int) { exitCode = code }

	App{mux: stub}.Send([]string{"--interrupt", "ses_old123456", "should not paste"})
	if exitCode == 0 {
		t.Fatal("expected App.Send to exit non-zero when OpenCode pane is on home screen")
	}
	if len(stub.sent) != 0 || len(stub.interrupted) != 0 {
		t.Fatalf("expected zero deliveries to OpenCode home screen, sent=%v interrupted=%v", stub.sent, stub.interrupted)
	}
}

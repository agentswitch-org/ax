package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestParseSendArgsEdgeCases(t *testing.T) {
	// Text containing flag-like tokens must not be parsed as ax flags once text starts.
	id, text, stdin, noEnter, interrupt, hasText, err := parseSendArgs([]string{"sess1", "run", "--foo", "--no-enter"})
	if err != nil {
		t.Fatalf("parseSendArgs: %v", err)
	}
	if id != "sess1" || text != "run --foo --no-enter" || stdin || noEnter || interrupt || !hasText {
		t.Fatalf("unexpected result: id=%q text=%q stdin=%v noEnter=%v interrupt=%v hasText=%v", id, text, stdin, noEnter, interrupt, hasText)
	}

	// Explicit -- stops flag parsing before flag-like text.
	id, text, _, noEnter, _, hasText, err = parseSendArgs([]string{"--no-enter", "sess1", "--", "--literal"})
	if err != nil {
		t.Fatalf("parseSendArgs(--): %v", err)
	}
	if id != "sess1" || text != "--literal" || !noEnter || !hasText {
		t.Fatalf("unexpected -- result: id=%q text=%q noEnter=%v hasText=%v", id, text, noEnter, hasText)
	}

	// --interrupt with no text sets hasText=false so no stray Enter is sent.
	id, text, _, _, interrupt, hasText, err = parseSendArgs([]string{"--interrupt", "sess1"})
	if err != nil {
		t.Fatalf("parseSendArgs(--interrupt): %v", err)
	}
	if id != "sess1" || text != "" || !interrupt || hasText {
		t.Fatalf("unexpected --interrupt result: id=%q text=%q interrupt=%v hasText=%v", id, text, interrupt, hasText)
	}

	// --stdin combined with positional text must fail.
	if _, _, _, _, _, _, err := parseSendArgs([]string{"--stdin", "sess1", "extra"}); err == nil {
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

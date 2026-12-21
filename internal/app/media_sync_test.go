package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func testSharedMediaKey(id, abs string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+abs)))
}

func writeMediaTestTranscript(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	line, err := json.Marshal(map[string]any{
		"type":      "assistant",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"message": map[string]any{
			"role":    "assistant",
			"content": []map[string]any{{"type": "text", "text": text}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStageHookSessionMediaFastPath(t *testing.T) {
	home := isolate(t)
	stateDir := os.Getenv("XDG_STATE_HOME")

	docsWork := filepath.Join(home, "Documents", "hook-proj")
	srcWork := filepath.Join(home, "src", "hook-proj")
	transcriptDir := t.TempDir()
	for _, d := range []string{docsWork, srcWork} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRhook")
	docsImg := filepath.Join(docsWork, "result.png")
	srcImg := filepath.Join(srcWork, "result.png")
	if err := os.WriteFile(docsImg, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcImg, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	docsTranscript := writeMediaTestTranscript(t, transcriptDir, "docs.jsonl", "Done: ![Result](result.png)")
	srcTranscript := writeMediaTestTranscript(t, transcriptDir, "src.jsonl", "Done: ![Result](result.png)")

	protected := func(p string) bool { return service.IsProtectedMediaDir(home, p) }

	// Protected directory: must stage.
	stageHookSessionMedia("hook-sess-1", docsWork, docsTranscript, protected)
	stagedPath := filepath.Join(stateDir, "ax", "session-media", testSharedMediaKey("hook-sess-1", docsImg))
	if _, err := os.Stat(stagedPath); err != nil {
		t.Fatalf("expected hook to stage protected media at %s: %v", stagedPath, err)
	}

	// Non-protected directory: must skip.
	stageHookSessionMedia("hook-sess-2", srcWork, srcTranscript, protected)
	srcStaged := filepath.Join(stateDir, "ax", "session-media", testSharedMediaKey("hook-sess-2", srcImg))
	if _, err := os.Stat(srcStaged); !os.IsNotExist(err) {
		t.Fatalf("expected non-protected dir to be skipped, got err=%v", err)
	}
}

func TestSyncLocalSessionMediaSingleAndBatch(t *testing.T) {
	home := isolate(t)
	stateDir := os.Getenv("XDG_STATE_HOME")
	transcriptDir := t.TempDir()

	docsA := filepath.Join(home, "Documents", "proj-a")
	deskB := filepath.Join(home, "Desktop", "proj-b")
	srcC := filepath.Join(home, "src", "proj-c")
	for _, d := range []string{docsA, deskB, srcC} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsync")
	imgA := filepath.Join(docsA, "a.png")
	imgB := filepath.Join(deskB, "b.png")
	imgC := filepath.Join(srcC, "c.png")
	for _, p := range []string{imgA, imgB, imgC} {
		if err := os.WriteFile(p, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	trA := writeMediaTestTranscript(t, transcriptDir, "a.jsonl", "![A](a.png)")
	trB := writeMediaTestTranscript(t, transcriptDir, "b.jsonl", "![B](b.png)")
	trC := writeMediaTestTranscript(t, transcriptDir, "c.jsonl", "![C](c.png)")

	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "aaaa1111", Harness: "claude", Dir: docsA, Last: now}, Format: "claude", File: trA},
		{Details: session.Details{ID: "bbbb2222", Harness: "claude", Dir: deskB, Last: now.Add(-60 * 24 * time.Hour)}, Format: "claude", File: trB}, // old, only included when live
		{Details: session.Details{ID: "cccc3333", Harness: "claude", Dir: srcC, Last: now}, Format: "claude", File: trC},                            // non-protected
		{Details: session.Details{ID: "dddd4444", Harness: "claude", Dir: docsA, Last: now, Archived: true}, Format: "claude", File: trA},           // archived
	}
	protected := func(p string) bool { return service.IsProtectedMediaDir(home, p) }

	// Single session by prefix.
	single, err := syncLocalSessionMedia(mediaSyncOptions{
		ID:          "aaaa",
		Sessions:    sessions,
		IsProtected: protected,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("sync single: %v", err)
	}
	if single != (MediaSyncSummary{Staged: 1, Skipped: 0, Sessions: 1}) {
		t.Fatalf("single summary = %+v", single)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ax", "session-media", testSharedMediaKey("aaaa1111", imgA))); err != nil {
		t.Fatalf("expected imgA staged: %v", err)
	}

	// Batch sync: aaaa1111 is recent (already staged -> skipped), bbbb2222 is live (staged),
	// cccc3333 is unprotected (ignored), dddd4444 is archived (ignored).
	batch, err := syncLocalSessionMedia(mediaSyncOptions{
		Sessions:    sessions,
		LiveIDs:     map[string]bool{"bbbb2222": true},
		IsProtected: protected,
		Now:         now,
	})
	if err != nil {
		t.Fatalf("sync batch: %v", err)
	}
	if batch != (MediaSyncSummary{Staged: 1, Skipped: 1, Sessions: 2}) {
		t.Fatalf("batch summary = %+v, want staged=1 skipped=1 sessions=2", batch)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ax", "session-media", testSharedMediaKey("bbbb2222", imgB))); err != nil {
		t.Fatalf("expected live old session imgB staged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ax", "session-media", testSharedMediaKey("cccc3333", imgC))); !os.IsNotExist(err) {
		t.Fatalf("unprotected session imgC should not be staged: %v", err)
	}

	// Missing session ID returns an error.
	if _, err := syncLocalSessionMedia(mediaSyncOptions{ID: "nonexistent", Sessions: sessions, IsProtected: protected}); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}

	// JSON marshaling shape matches {staged, skipped, sessions}.
	raw, err := json.Marshal(batch)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"staged":1,"skipped":1,"sessions":2}` {
		t.Fatalf("JSON output = %s", raw)
	}
}

package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGrokNativeModeReports(t *testing.T) {
	var g grokPermissions
	g.consume([]byte(`{"type":"turn_started","ts":"2026-12-12T05:00:00Z","session_id":"s","yolo_mode":true}`), "s")
	if !g.mode.Enabled {
		t.Fatal("missed starting mode")
	}
	g.consume([]byte(`{"type":"yolo_toggled","ts":"2026-12-12T05:01:00Z","enabled":false}`), "s")
	if g.mode.Enabled || g.mode.At.IsZero() {
		t.Fatal("missed native toggle off")
	}
	g.consume([]byte(`{"type":"yolo_toggled","ts":"2026-12-12T05:02:00Z","enabled":true,"session_id":"other"}`), "s")
	if g.mode.Enabled {
		t.Fatal("foreign Session changed mode")
	}
}

func TestGrokPermissionJournalPartialAppendAndReplacement(t *testing.T) {
	dir := t.TempDir()
	s := Session{Details: Details{ID: filepath.Base(dir)}, File: filepath.Join(dir, "updates.jsonl")}
	path := filepath.Join(dir, "events.jsonl")
	const ask = `{"type":"permission_requested","ts":"2026-12-12T04:00:00Z","tool_name":"Edit"}`
	const answer = `{"type":"permission_resolved","ts":"2026-12-12T04:10:57Z","tool_name":"Edit"}`
	check := func(want string) {
		t.Helper()
		if status, _, _ := GrokTurnSignal(s); status != want {
			t.Fatalf("got %q, want %q", status, want)
		}
	}
	if err := os.WriteFile(path, []byte(ask+"\n"+answer[:30]), 0600); err != nil {
		t.Fatal(err)
	}
	check("blocked")
	check("blocked")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString(answer[30:] + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	check("working")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := os.WriteFile(path, []byte(`{"type":"turn_started","session_id":"other","ts":"2026-12-12T04:11:00Z"}`+"\n"+ask+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := os.WriteFile(path, []byte(ask+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("blocked")
	if err := os.WriteFile(path, []byte(ask+"\n"+`{"type":"turn_ended","ts":"2026-12-12T04:12:00Z"}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	check("stop")
}

func TestGrokPermissionJournalSameSizeEdit(t *testing.T) {
	dir := t.TempDir()
	s := Session{Details: Details{ID: filepath.Base(dir)}, File: filepath.Join(dir, "updates.jsonl")}
	path := filepath.Join(dir, "events.jsonl")
	const ask = `{"type":"permission_requested","ts":"2026-12-12T04:00:00Z","tool_name":"Edit"}` + "\n"
	const answer = `{"type":"permission_resolved","ts":"2026-12-12T04:00:00Z","tool_name":"Edit"} ` + "\n"
	if err := os.WriteFile(path, []byte(ask), 0600); err != nil {
		t.Fatal(err)
	}
	waitSessionSettle()
	before, err := os.Stat(path)
	if err != nil || before.Size() != int64(len(answer)) {
		t.Fatalf("invalid journal fixture: %v %v", before, err)
	}
	if state, _, _ := GrokTurnSignal(s); state != "blocked" {
		t.Fatalf("initial journal: %q", state)
	}
	if err := os.WriteFile(path, []byte(answer), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	if state, _, _ := GrokTurnSignal(s); state != "working" {
		t.Fatalf("stale journal: %q", state)
	}
}

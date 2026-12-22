package session

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func ompActivityView(t *testing.T, data string) (LiveStatus, []Turn) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "example.jsonl")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	ls := ReadLiveStatus("omp", "example", path, "")
	turns := RecentTurnsWithTrace("omp", "example", path, "", false, 20)
	for _, v := range []any{ls, turns} {
		b, err := json.Marshal(v)
		if err != nil || strings.Contains(string(b), "private-") {
			t.Fatalf("unexpected private activity or encoding error: %s, %v", b, err)
		}
	}
	return ls, turns
}

func TestOMPActivityLabelsAndHistory(t *testing.T) {
	const data = `{"type":"message","message":{"role":"user","content":"Check the build"}}
{"type":"message","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"Checking now."},{"type":"thinking","thinking":"private-thinking","summary":"private-heading"},{"type":"toolCall","id":"a","name":"bash","intent":"Checking   packages","arguments":{"i":"fallback","command":"private-command"}},{"type":"toolCall","id":"b","name":"read","arguments":{"i":"Reading settings","path":"private-path"}},{"type":"toolCall","id":"c","name":"eval","arguments":{"title":"Measuring time","code":"private-code"}},{"type":"toolCall","id":"d","name":"task","arguments":{"intent":"Reviewing changes","prompt":"private-prompt"}},{"type":"toolCall","id":"e","name":"wait","arguments":{"i":"Waiting for tests"}}]}}
{"type":"custom","customType":"tool_execution_start","data":{"toolCallId":"e","intent":"Waiting for tests"}}
{"type":"message","message":{"role":"toolResult","toolCallId":"b","content":"Settings found"}}
`
	ls, turns := ompActivityView(t, data)
	if ls.Summary != "Waiting for tests" || ls.Tool != "wait" || ls.Thinking != "" || len(turns) != 3 || turns[1].Text != "Checking now." {
		t.Fatal(ls, turns)
	}
	want := []string{"Checking packages", "Reading settings", "Measuring time", "Reviewing changes", "Waiting for tests"}
	for _, items := range [][]TraceItem{ls.Active, turns[2].Trace} {
		if len(items) != len(want) {
			t.Fatal(items)
		}
		for i := range items {
			if items[i].Summary != want[i] {
				t.Fatal(items[i])
			}
		}
	}
	if turns[2].Trace[1].Output != "Settings found" || turns[2].Trace[1].Status != "done" {
		t.Fatal(turns[2])
	}
	for _, end := range []string{`"stopReason":"stop","content":"Done."`, `"stopReason":"aborted"`} {
		ls, turns = ompActivityView(t, data+`{"type":"message","message":{"role":"assistant",`+end+`}}`)
		if !ls.Empty() || turns[2].Trace[0].Status != "done" || strings.Contains(end, "Done.") && turns[3].Text != "Done." {
			t.Fatal(ls, turns)
		}
	}
}

func TestOMPTraceAcrossTailBoundary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trace.jsonl")
	data := `{"type":"message","message":{"role":"user","content":"start"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"a","name":"read"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"a","content":"` + strings.Repeat("x", 160<<10) + `"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"b","name":"bash"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"b","isError":true,"content":"failed"}}
{"type":"message","message":{"role":"assistant","content":"done"}}
{"type":"message","message":{"role":"assistant","content":"unfinished`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, summary := range []bool{true, false} {
		turns := RecentOMPTrace(path, 2, summary)
		if len(turns) != 2 || turns[1].Text != "done" || len(turns[0].Trace) != 2 {
			t.Fatalf("lost a split trace: %d turns", len(turns))
		}
		a, b := turns[0].Trace[0], turns[0].Trace[1]
		if a.ID != "a" || a.Status != "done" || b.ID != "b" || b.Status != "error" || (a.Output == "") != summary || (b.Output == "") != summary {
			t.Fatalf("incorrect trace projection, summary=%t", summary)
		}
	}
}

func BenchmarkOMPTraceTail(b *testing.B) {
	path := filepath.Join(b.TempDir(), "trace.jsonl")
	line := `{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"a","name":"read"}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"a","content":"` + strings.Repeat("x", 2048) + `"}}
{"type":"message","message":{"role":"assistant","content":"done"}}
`
	if err := os.WriteFile(path, []byte(strings.Repeat(line, 2200)), 0600); err != nil {
		b.Fatal(err)
	}
	b.Run("previous", func(b *testing.B) {
		for b.Loop() {
			got := readTailOrFullTrace(path, 80, func(r io.Reader) []Turn { return readOMPTrace(r, false) })
			if len(got) != 80 || got[79].Text != "done" {
				b.Fatal("lost tail")
			}
		}
	})
	b.Run("summary", func(b *testing.B) {
		for b.Loop() {
			got := RecentOMPTrace(path, 80, true)
			if len(got) != 80 || got[79].Text != "done" {
				b.Fatal("lost tail")
			}
		}
	})
}

func TestOMPBackgroundActivity(t *testing.T) {
	data := `{"type":"message","message":{"role":"user","content":"Check packages"}}
{"type":"message","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"a","name":"bash","arguments":{"i":"Building packages","command":"private-command"}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"a","details":{"backgroundJobs":[{"id":"one","label":"private-label"},{"id":"two"}]}}}
`
	for i := range 15 {
		data += fmt.Sprintf(`{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"r%d","name":"read","arguments":{"i":"Checking results"}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"r%d","content":"OK"}}
`, i, i)
	}
	data += `{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"b","name":"wait","arguments":{}}]}}
{"type":"message","message":{"role":"toolResult","toolCallId":"b","details":{"jobs":[{"id":"one","status":"failed"},{"id":"two","status":"running"}]}}}
`
	ls, turns := ompActivityView(t, data)
	if ls.Summary != "Building packages" || ls.Active[0].Status != "running" || turns[1].Trace[0].Status != "running" || ls.Active[len(ls.Active)-1].Summary != "Waiting for background work" {
		t.Fatal(ls, turns)
	}
	data += `{"type":"custom_message","customType":"async-result","timestamp":"2026-01-01T00:00:05Z","details":{"jobs":[{"jobId":"two","status":"completed","label":"private-label"}]}}
`
	ls, turns = ompActivityView(t, data)
	if ls.Phase != "thinking" || turns[1].Trace[0].Status != "error" || turns[1].Trace[0].Duration != 4000 {
		t.Fatal(ls, turns)
	}
	ls, _ = ompActivityView(t, data+`{"type":"message","message":{"role":"user","content":"Try again"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"toolCall","name":"bash","arguments":{"command":"private-command"}}]}}`)
	if len(ls.Active) != 1 || ls.Summary != "Running command" {
		t.Fatal(ls)
	}
}

package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRecentTextKeepsLastTurnsInOrder(t *testing.T) {
	for _, format := range []string{"claude", "codex", "pi"} {
		t.Run(format, func(t *testing.T) {
			var data strings.Builder
			for i := 0; i < 25; i++ {
				content := fmt.Sprintf(`[{"type":"text","text":"turn %d"},{"type":"tool_use"},{"type":"text","text":"second block"}]`, i)
				switch format {
				case "claude":
					fmt.Fprintf(&data, "{\"type\":\"user\",\"message\":{\"content\":%s}}\n", content)
				case "pi":
					fmt.Fprintf(&data, "{\"type\":\"message\",\"message\":{\"role\":\"user\",\"content\":%s}}\n", content)
				case "codex":
					fmt.Fprintf(&data, "{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":%s}}\n", content)
				}
			}
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(data.String()), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, count := range []int{-1, 0, 1, 12, 25, 30} {
				got := RecentText(format, path, count)
				wantLen := max(0, min(count, 25))
				if len(got) != wantLen {
					t.Fatalf("count %d: got %d turns", count, len(got))
				}
				for i, turn := range got {
					want := fmt.Sprintf("turn %d\nsecond block", 25-wantLen+i)
					if turn.Text != want {
						t.Fatalf("count %d, turn %d: got %q, want %q", count, i, turn.Text, want)
					}
				}
			}
			full := FullText(format, path)
			if !strings.HasPrefix(full, "turn 0\nsecond block\n") || strings.Count(full, "second block") != 25 {
				t.Fatalf("FullText lost message blocks: %q", full)
			}
		})
	}
}

func TestPreviewToolOutputKeepsTranscriptAPIsUnchanged(t *testing.T) {
	for format, data := range map[string]string{
		"claude": `{"type":"user","timestamp":"2026-01-02T03:04:05Z","message":{"content":[{"type":"tool_result","content":[{"type":"text","text":"check passed"}]}]}}` + "\n" + `{"type":"assistant","message":{"content":"done"}}`,
		"codex":  `{"type":"response_item","timestamp":"2026-01-02T03:04:05Z","payload":{"type":"function_call_output","output":"check passed"}}` + "\n" + `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"done"}}`,
		"pi":     `{"type":"message","timestamp":"2026-01-02T03:04:05Z","message":{"role":"toolResult","content":[{"type":"text","text":"check passed"}]}}` + "\n" + `{"type":"message","message":{"role":"assistant","content":"done"}}`,
	} {
		t.Run(format, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(data+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			before := FullText(format, path)
			turns, cursor := Turns(format, path, 0)
			preview := RecentText(format, path, 12, true)
			if len(preview) != 2 || preview[0].Text != "check passed" || preview[0].Time.IsZero() || preview[0].Role != "tool" && preview[0].Role != "toolResult" || preview[1].Text != "done" {
				t.Fatalf("tool output missing or mislabeled: %+v", preview)
			}
			if tail := RecentText(format, path, 1, true); len(tail) != 1 || tail[0].Text != "done" {
				t.Fatalf("tail order changed: %+v", tail)
			}
			after, next := Turns(format, path, 0)
			if FullText(format, path) != before || fmt.Sprint(turns) != fmt.Sprint(after) || cursor != next {
				t.Fatal("preview changed normalized transcript")
			}
			if format != "pi" && strings.Contains(before, "check passed") {
				t.Fatal("tool output leaked into existing transcript API")
			}
		})
	}
}

func TestRecentTextAcrossLongRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "thread.jsonl")
	record := func(text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"` + text + `"}}` + "\n"
	}
	large := strings.Repeat("x", 600000)
	if err := os.WriteFile(path, []byte(record("first")+record(large)+record("last")), 0600); err != nil {
		t.Fatal(err)
	}
	for limit := 1; limit <= 4; limit++ {
		want := []string{"first", large, "last"}[max(0, 3-limit):]
		got := RecentText("codex", path, limit)
		if len(got) != len(want) {
			t.Fatalf("limit %d: got %d", limit, len(got))
		}
		for i := range want {
			if got[i].Text != want[i] {
				t.Fatalf("limit %d: incomplete turn %d", limit, i)
			}
		}
	}
}

func TestRecentOMPContinuationAcrossPartialRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	const turn = `{"type":"message","message":{"role":"assistant","content":"reply"}}` + "\n"
	tool := `{"type":"message","message":{"role":"toolResult","content":"` + strings.Repeat("x", 600000) + `"}}` + "\n"
	complete := strings.Repeat(turn, 40) + tool + turn
	partial := turn[:len(turn)-5]
	if err := os.WriteFile(path, []byte(complete+partial), 0600); err != nil {
		t.Fatal(err)
	}
	history, offset, err := RecentJSONLText("omp", path, 24)
	if err != nil || len(history) != 24 || history[23].Text != "reply" || offset != int64(len(complete)) {
		t.Fatalf("tail: %d turns, offset %d, %v", len(history), offset, err)
	}
	if turns, _, next := TurnsFromOffset("omp", path, 0, offset); len(turns) != 0 || next != offset {
		t.Fatal("partial record consumed or history replayed")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(turn[len(partial):] + turn); err != nil {
		t.Fatal(err)
	}
	fresh, cursor, next := TurnsFromOffset("omp", path, 0, offset)
	if len(fresh) != 2 || fresh[0].Text != "reply" || fresh[1].Text != "reply" || next != offset+int64(2*len(turn)) {
		t.Fatalf("lost or replayed an identical reply: %+v at %d", fresh, next)
	}
	if turns, _, _ := TurnsFromOffset("omp", path, cursor, next); len(turns) != 0 {
		t.Fatal("completed records replayed")
	}
}

func BenchmarkRecentCodexHistory(b *testing.B) {
	path := filepath.Join(b.TempDir(), "history.jsonl")
	msg := `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"` + strings.Repeat("A", 1024) + `"}}` + "\n"
	if err := os.WriteFile(path, []byte(strings.Repeat(msg, 16384)), 0600); err != nil {
		b.Fatal(err)
	}
	b.Run("full_scan", func(b *testing.B) {
		for b.Loop() {
			got := recentTextTurns(24, func(emit func(NormTurn)) { walkNormTurns("codex", path, 0, true, emit) })
			if len(got) != 24 {
				b.Fatal(len(got))
			}
		}
	})
	b.Run("recent_window", func(b *testing.B) {
		for b.Loop() {
			if got := RecentText("codex", path, 24); len(got) != 24 {
				b.Fatal(len(got))
			}
		}
	})
}

func TestPiTextPreviewKeepsConversationMarkdown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pi.jsonl")
	data := `{"type":"message","message":{"role":"system","content":"fixture system"}}
{"type":"message","message":{"role":"user","content":"example"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":"## Result\n\n- **Done**"}]}}
{"type":"message","message":{"role":"toolResult","content":[{"type":"text","text":"fixture log"}]}}
`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	turns := RecentTextForSession("pi", "fixture", path, 2, false)
	if len(turns) != 2 || turns[0].Role != "user" || turns[1].Role != "assistant" || turns[1].Text != "## Result\n\n- **Done**" {
		t.Fatal(turns)
	}
}

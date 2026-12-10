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

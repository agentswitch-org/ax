package session

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestRecordDecoderPreservesCursorAndClearsMalformedValues(t *testing.T) {
	type record struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	d := newRecordDecoder[record](strings.NewReader("{\"name\":\"stale\",\"count\":\"invalid\"}\n{\"count\":2}\n{\"partial\":"))
	if !d.Next() || d.Cursor != 2 || d.Record != (record{Count: 2}) {
		t.Fatalf("record=%+v cursor=%d error=%v", d.Record, d.Cursor, d.Err)
	}
	if d.Next() || d.Cursor != 3 || !errors.Is(d.Err, io.EOF) {
		t.Fatalf("partial record: cursor=%d error=%v", d.Cursor, d.Err)
	}
}

type failedRecordReader struct{ err error }

func (r failedRecordReader) Read([]byte) (int, error) { return 0, r.err }

func TestRecordDecoderRetainsReadFailureAfterFinalRecord(t *testing.T) {
	d := newRecordDecoder[map[string]int](io.MultiReader(strings.NewReader(`{"value":1}`), failedRecordReader{io.ErrUnexpectedEOF}))
	if !d.Next() || d.Record["value"] != 1 || d.Cursor != 1 {
		t.Fatalf("final record lost: %+v", d)
	}
	for range 2 {
		if d.Next() || d.Cursor != 1 || !errors.Is(d.Err, io.ErrUnexpectedEOF) {
			t.Fatalf("read failure lost: %+v", d)
		}
	}
}

func TestRecentRecordsSurviveCorruptLine(t *testing.T) {
	for _, format := range []string{"claude", "codex", "pi"} {
		t.Run(format, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var record string
			switch format {
			case "claude":
				record = `{"type":"user","timestamp":"2026-12-07T12:00:00Z","message":{"content":"recent prompt"}}`
			case "codex":
				record = `{"type":"response_item","timestamp":"2026-12-07T12:00:00Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"recent prompt"}]}}`
			case "pi":
				record = `{"type":"message","timestamp":"2026-12-07T12:00:00Z","message":{"role":"user","content":"recent prompt"}}`
			}
			path := filepath.Join(t.TempDir(), "chat.jsonl")
			data := "{\"type\":\"broken\"\n" + record + "\n{\"partial\":"
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := config.Config{Harnesses: []config.Harness{{Name: format, Format: format, Glob: config.StringList{path}, IDRe: `/(?P<id>chat)\.jsonl$`}}}
			for range 2 {
				got := Index(cfg)
				if len(got) != 1 || got[0].Title != "recent prompt" || !got[0].Last.Equal(time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)) {
					t.Fatalf("recent session missing: %+v", got)
				}
			}
			if got := RecentText(format, path, 1); len(got) != 1 || got[0].Text != "recent prompt" {
				t.Fatalf("recent preview missing: %+v", got)
			}
			turns, cursor := Turns(format, path, 0)
			if len(turns) != 1 || turns[0].Text != "recent prompt" {
				t.Fatalf("recent turns missing: %+v", turns)
			}
			if next, _ := Turns(format, path, cursor); len(next) != 0 {
				t.Fatalf("cursor replayed old turns: %+v", next)
			}
		})
	}
}

func TestRecordLargerThanBufferAndNoFinalNewline(t *testing.T) {
	text := strings.Repeat("x", 2*1024*1024)
	path := filepath.Join(t.TempDir(), "large.jsonl")
	data := fmt.Sprintf(`{"type":"user","message":{"content":%q}}`, text)
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ParseByFormat("claude", path); got == nil || got.Title != text {
		t.Fatal("large final record was truncated")
	}
}

func TestRecordDecoderBufferBoundaries(t *testing.T) {
	for _, size := range []int{65523, 65524, 65525, 131059, 131060, 131061} {
		for _, ending := range []string{"\n", "\r\n"} {
			t.Run(fmt.Sprintf("%d/%q", size, ending), func(t *testing.T) {
				value := strings.Repeat("x", size)
				data := `{"value":"` + value + `"}` + ending + ending + "{broken}" + ending + `{"value":"last"}`
				d := newRecordDecoder[map[string]string](io.MultiReader(strings.NewReader(data), failedRecordReader{io.ErrUnexpectedEOF}))
				if !d.Next() || d.Cursor != 1 || d.Record["value"] != value {
					t.Fatalf("large record: cursor=%d error=%v", d.Cursor, d.Err)
				}
				first := d.Record
				if !d.Next() || d.Cursor != 4 || d.Record["value"] != "last" || first["value"] != value {
					t.Fatalf("final record: cursor=%d error=%v", d.Cursor, d.Err)
				}
				if d.Next() || d.Cursor != 4 || !errors.Is(d.Err, io.ErrUnexpectedEOF) {
					t.Fatalf("read failure: cursor=%d error=%v", d.Cursor, d.Err)
				}
			})
		}
	}
}

package convert

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/agentswitch-org/ax/internal/session"
)

func TestConversionPreservesLiteralNewlines(t *testing.T) {
	original := conversionFixture(t)
	original.Messages[0].Parts[0].Text = strings.Repeat("large 界 ", 10000) + "USER_FIRST\nUSER_SECOND with \"quotes\", literal \\n and trailing \\"
	original.Messages[1].Parts[0].Text = "ASSISTANT_FIRST\rASSISTANT_SECOND"
	original.Messages[3].Parts[0].Text = "RESULT_FIRST\r\nRESULT_SECOND"
	for _, from := range []string{"codex", "claude", "pi"} {
		for _, ending := range []string{"\n", "\r\n"} {
			t.Run(fmt.Sprintf("%s/%q", from, ending), func(t *testing.T) {
				result, err := Write(original, targetHarness(from, t.TempDir()), false)
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(result.Path)
				if err != nil {
					t.Fatal(err)
				}
				data = bytes.ReplaceAll(data, []byte("\n"), []byte(ending))
				if err := os.WriteFile(result.Path, data, 0600); err != nil {
					t.Fatal(err)
				}
				valid, err := Load(from, session.Session{File: result.Path})
				if err != nil || valid.Notes["literal newlines preserved from source"] != 0 {
					t.Fatalf("valid transcript: %v, %+v", err, valid.Notes)
				}
				assertHistory(t, valid, original)
				for _, pair := range [][2]string{{`USER_FIRST\nUSER_SECOND`, "USER_FIRST\nUSER_SECOND"}, {`ASSISTANT_FIRST\rASSISTANT_SECOND`, "ASSISTANT_FIRST\rASSISTANT_SECOND"}, {`RESULT_FIRST\r\nRESULT_SECOND`, "RESULT_FIRST\r\nRESULT_SECOND"}} {
					if !bytes.Contains(data, []byte(pair[0])) {
						t.Fatalf("missing fixture text %q", pair[0])
					}
					data = bytes.ReplaceAll(data, []byte(pair[0]), []byte(pair[1]))
				}
				if err := os.WriteFile(result.Path, data, 0600); err != nil {
					t.Fatal(err)
				}
				loaded, err := Load(from, session.Session{File: result.Path})
				if err != nil {
					t.Fatal(err)
				}
				assertHistory(t, loaded, original)
				if loaded.Notes["literal newlines preserved from source"] != 4 {
					t.Fatalf("missing recovery accounting: %+v", loaded.Notes)
				}
				for _, to := range []string{"codex", "claude", "pi", "antigravity"} {
					h := targetHarness(to, t.TempDir())
					converted, err := Write(loaded, h, false)
					if err != nil {
						t.Fatal(err)
					}
					s := session.Session{Details: session.Details{ID: converted.ID, Dir: loaded.Source.Dir}, File: converted.Path}
					if to == "antigravity" {
						s.Database = h.DB[0]
					}
					again, err := Load(to, s)
					if err != nil {
						t.Fatal(err)
					}
					assertHistory(t, again, original)
				}
				after, err := os.ReadFile(result.Path)
				if err != nil || !bytes.Equal(data, after) {
					t.Fatalf("source changed: %v", err)
				}
			})
		}
	}
}

func TestMultilineReaderChunkBoundariesAndErrors(t *testing.T) {
	source := "{\"text\":\"first\nsecond\r\nquote \\\" and slash \\\\ literal \\n\"}\r\n"
	want := "first\nsecond\r\nquote \" and slash \\ literal \n"
	for _, size := range []int{1, 2, 3, 7, 512} {
		r := newMultilineJSONReader(iotest.OneByteReader(strings.NewReader(source)))
		var out bytes.Buffer
		buffer := make([]byte, size)
		for {
			n, err := r.Read(buffer)
			out.Write(buffer[:n])
			if err == io.EOF {
				break
			}
			if err != nil || n == 0 {
				t.Fatalf("read %d bytes: %v", n, err)
			}
		}
		var record map[string]string
		if err := json.Unmarshal(out.Bytes(), &record); err != nil || record["text"] != want || r.Newlines != 3 {
			t.Fatalf("buffer %d: %q, count=%d, error=%v", size, record["text"], r.Newlines, err)
		}
	}
	r := newMultilineJSONReader(io.MultiReader(strings.NewReader(source), iotest.ErrReader(io.ErrUnexpectedEOF)))
	if _, err := io.ReadAll(r); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read failure lost: %v", err)
	}
}

func TestMultilineConversionStillRejectsDamagedRecords(t *testing.T) {
	for _, broken := range []string{
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"unfinished\n",
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"escape\\\ncontinued\"}}",
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"first\nsecond\" \"missing comma\":true}}",
		"{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"first\nsecond\x00\"}}",
	} {
		for _, tail := range []string{"", "\n" + `{"type":"response_item","payload":{"type":"message","role":"assistant","content":"later intact record"}}`} {
			original := conversionFixture(t)
			data, err := os.ReadFile(original.Source.File)
			if err != nil {
				t.Fatal(err)
			}
			data = append(data, []byte(broken+tail)...)
			if err := os.WriteFile(original.Source.File, data, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load("codex", original.Source); err == nil {
				t.Fatalf("accepted damaged transcript: %q", broken+tail)
			}
		}
	}
}

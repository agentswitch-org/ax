package finder

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/view"
)

func TestFitPreservesWholeGraphemes(t *testing.T) {
	for _, tc := range []struct {
		text  string
		width int
		want  string
	}{
		{"a\U0001f469\u200d\U0001f4bbZ", 3, "a\U0001f469\u200d\U0001f4bb"},
		{"\x1b[32ma\U0001f469\u200d\U0001f4bbZ\x1b[0m", 3, "a\U0001f469\u200d\U0001f4bb"},
		{"\x1b[32mabcdef", 3, "abc"},
		{"éxy", 1, "é"},
		{"a界b", 2, "a"},
	} {
		got := view.Fit(tc.text, tc.width)
		if plain := view.StripANSI(got); plain != tc.want || view.Width(got) > tc.width {
			t.Fatalf("view.Fit(%q, %d) = %q, want %q", tc.text, tc.width, got, tc.want)
		}
		if strings.Contains(tc.text, "\x1b") && !strings.HasSuffix(got, "\x1b[0m") {
			t.Fatalf("clipped text left a terminal style active: %q", got)
		}
	}
}

func TestRenderSkipsUnchangedFrames(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	s := &screen{out: out}
	frame := []string{"alpha", "beta"}
	s.render(frame)
	first, _ := out.Stat()
	for range 10 {
		s.render(frame)
	}
	same, _ := out.Stat()
	if same.Size() != first.Size() {
		t.Fatal("idle redraw wrote duplicate terminal frames")
	}
	frame[1] = "changed"
	s.render(frame)
	changed, _ := out.Stat()
	if changed.Size() <= same.Size() {
		t.Fatal("changed frame was not drawn")
	}
	s.lastFrame = nil
	s.render(frame)
	resumed, _ := out.Stat()
	if resumed.Size() <= changed.Size() {
		t.Fatal("invalidated screen was not repainted")
	}
}

func TestRenderWritesOnlyChangedRows(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	s := &screen{out: out, cols: 212, rows: 44}
	frame := make([]string, s.rows)
	for i := range frame {
		frame[i] = fmt.Sprintf("row %02d %s", i, strings.Repeat("x", 205))
	}
	s.render(frame)
	before, _ := out.Stat()
	frame[10] = "changed " + strings.Repeat("y", 204)
	s.render(frame)
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	delta := string(data[before.Size():])
	t.Logf("212x44 frame: initial=%d bytes, one changed row=%d bytes", before.Size(), len(delta))
	if strings.Contains(delta, "row 00") || strings.Contains(delta, "row 43") || len(delta) > 256 {
		t.Fatalf("one-row update repainted unchanged rows: %d bytes", len(delta))
	}
	if !strings.Contains(delta, "\x1b[11;1H") || !strings.Contains(delta, "changed") {
		t.Fatalf("row update not positioned correctly: %q", delta)
	}
	if strings.Contains(delta, "\x1b[2K") || strings.Contains(delta, "\x1b[2J") {
		t.Fatal("row was erased before repainting")
	}
	if strings.Contains(delta, "\x1b[K") {
		t.Fatal("full-width row cleared its last character")
	}
}

func TestRenderClearsShortenedAndRemovedRows(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	s := &screen{out: out, cols: 20, rows: 4}
	s.render([]string{"unchanged", "long previous row", "removed", "removed too"})
	before, _ := out.Stat()
	s.render([]string{"unchanged", "short"})
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	delta := string(data[before.Size():])
	if strings.Contains(delta, "unchanged") {
		t.Fatal("unchanged row repainted")
	}
	if !strings.Contains(delta, "short\x1b[0m\x1b[K") {
		t.Fatalf("shortened row did not clear stale tail: %q", delta)
	}
	if !strings.Contains(delta, "\x1b[3;1H\x1b[0J") {
		t.Fatalf("removed rows not cleared: %q", delta)
	}
	s.lastFrame = nil
	before, _ = out.Stat()
	s.render([]string{"unchanged", "short"})
	data, err = os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data[before.Size():]), "unchanged") {
		t.Fatal("invalidated screen was not fully repainted")
	}
}

func TestFrameBoundsWithLongSelectedGroups(t *testing.T) {
	for _, mode := range []string{"stacked", "side-by-side"} {
		for _, width := range []int{15, 81, 160} {
			p := inputPicker()
			p.sc = &screen{cols: width, rows: 24}
			p.layout, p.groupBy = mode, "dir"
			for i := range p.Sessions {
				p.Sessions[i].Dir = "/fixture/" + strings.Repeat("日本語", 100)
			}
			p.recompute()
			for _, line := range p.frameLines() {
				if view.Width(line) > width {
					t.Fatalf("%s at %d columns overflowed: %d", mode, width, view.Width(line))
				}
			}
		}
	}
}

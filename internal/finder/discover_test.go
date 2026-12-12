package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestHintRowUsesAvailableWidth(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p := mousePicker(t, layout)
			for _, s := range p.Sessions[:9] {
				p.marks[session.Key(s)] = true
			}
			for _, cols := range []int{40, 80, 120, 160, 200, 240} {
				p.sc.cols = cols
				lines := p.frameLines()
				g := p.geometry()
				first := view.StripANSI(lines[g.promptY])
				if len(p.helpLines()) != 1 {
					t.Fatalf("%d columns: hints must occupy one row", cols)
				}
				if !strings.HasSuffix(strings.TrimSpace(first), "? help") {
					t.Fatalf("%d columns: help must be last: %q", cols, first)
				}
				if strings.Count(first, "\\ columns") != 1 {
					t.Fatalf("%d columns: expected one columns hint: %q", cols, first)
				}
				if cols >= 200 {
					remaining := first
					for _, want := range []string{"j/k ↓/↑", "h/l ←/→", "v select", "i filter", "/ search", "c new session", "b group", "t state", "D archive", "| layout", "\\ columns", "? help"} {
						var found bool
						_, remaining, found = strings.Cut(remaining, want)
						if !found {
							t.Fatalf("missing or unordered %q: %q", want, first)
						}
					}
				}
				for _, removed := range []string{"enter open", "x stop", "kill", "tag", "scope", "quick", "detach", "  w ", "  o ", "  A "} {
					if strings.Contains(first, removed) {
						t.Errorf("removed hint %q: %q", removed, first)
					}
				}
				if g.list.contains(2, g.promptY) || g.preview.contains(g.preview.x, g.promptY) {
					t.Fatal("help bar overlaps a mouse target")
				}
				for _, line := range lines {
					if view.Width(line) > cols {
						t.Fatalf("line exceeds viewport: %q", view.StripANSI(line))
					}
				}
			}
			for _, mode := range []int{mFilter, mContent} {
				p.mode, p.query = mode, "界 session"
				lines := p.frameLines()
				g := p.geometry()
				hints := view.StripANSI(lines[g.promptY+1])
				if !strings.Contains(lines[g.promptY], p.query) || !strings.Contains(hints, "enter keep search") || strings.Contains(hints, "\\ columns") {
					t.Fatal("editing prompt lost its separate hint row")
				}
			}
		})
	}
}

func TestLoadingHintsOnlyAdvertiseAvailableActions(t *testing.T) {
	p := loadingPicker()
	hints := view.StripANSI(p.hintLine())
	if strings.TrimSpace(hints) != "q quit" {
		t.Fatalf("loading must only show its available quit action: %q", hints)
	}
	if strings.Contains(hints, "reset") || strings.Contains(hints, "help") || strings.Contains(hints, "open") {
		t.Fatalf("loading hints advertise unavailable actions: %q", hints)
	}
}

func TestEmptyStateTeachesHowToStart(t *testing.T) {
	p := loadingPicker()
	p.loading = false
	p.recompute()
	p.sc = &screen{cols: 120, rows: 30}
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"No sessions yet", "start a session"} {
		if !strings.Contains(frame, want) {
			t.Errorf("empty-state frame missing %q", want)
		}
	}

	p.Sessions = []session.Session{{Details: session.Details{ID: "x"}}}
	p.recompute()
	if lines := p.emptyStateLines(); lines != nil {
		t.Errorf("emptyStateLines with sessions = %d lines, want none", len(lines))
	}
	p.Sessions = nil
	p.loading = true
	if lines := p.emptyStateLines(); lines != nil {
		t.Error("emptyStateLines while loading, want none")
	}
}

func TestSearchGeometryChangesBeforeRedraw(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p := mousePicker(t, layout)
			p.frameLines()
			check := func() {
				t.Helper()
				before := p.geometry()
				p.frameLines()
				if after := p.geometry(); before != after {
					t.Fatalf("mouse geometry depends on redraw: before=%+v after=%+v", before, after)
				}
			}
			for _, mode := range []int{mFilter, mContent} {
				p.enter(mode)
				check()
				p.handle(ev{t: evEsc})
				check()
			}
		})
	}
}

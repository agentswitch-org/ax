package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func inputPicker() *picker {
	return &picker{View: View{Config: config.Config{Columns: []string{"dir", "title"}},
		Sessions: []session.Session{
			{Details: session.Details{ID: "a", Dir: "/src/blog/app", Title: "blog one"}},
			{Details: session.Details{ID: "b", Dir: "/src/blog/app", Title: "blog two"}},
			{Details: session.Details{ID: "c", Dir: "/src/ax", Title: "other"}},
		},
		Meta: map[string]view.RowMeta{}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
		selCol: 1,
	}
}

func TestEnterCommitsFilter(t *testing.T) {
	p := inputPicker()
	p.enter(mFilter)
	for _, r := range "blog" {
		p.handle(ev{t: evRune, r: r})
	}
	if len(p.matches) != 2 {
		t.Fatalf("filtered matches = %v", p.matches)
	}

	if done := p.handle(ev{t: evEnter}); done {
		t.Fatal("Enter in filter mode ended the picker (opened a session)")
	}
	if p.mode != mNormal || p.committed != mFilter {
		t.Fatalf("mode=%d committed=%d", p.mode, p.committed)
	}
	if len(p.matches) != 2 {
		t.Fatalf("committed filter lost: matches = %v", p.matches)
	}
	if seg := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(seg, "filter:Title:blog") {
		t.Fatalf("toolbar missing committed filter: %q", seg)
	}

	p.handle(ev{t: evEsc})
	if p.committed != 0 || len(p.matches) != 3 {
		t.Fatalf("Esc should clear the filter: committed=%d matches=%v", p.committed, p.matches)
	}
}

func TestSessionSelectionKeys(t *testing.T) {
	p := inputPicker()
	p.recompute()
	if p.handle(ev{t: evTab}) || len(p.marks) != 0 || p.cursor != 0 || p.visual >= 0 {
		t.Fatal("Tab selected a session")
	}
	p.handle(ev{t: evRune, r: 'V'})
	if !p.marks["a"] || p.cursor != 1 {
		t.Fatal("V should mark the row and advance")
	}
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'j'})
	if got := p.selection(); len(got) != 3 {
		t.Fatalf("visual range plus marked rows = %v", got)
	}
}

func TestVisualSelectTag(t *testing.T) {
	p := inputPicker()
	p.recompute()
	p.dispatch(keys.Visual)
	p.move(1)
	if got := p.visualSessions(); len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("visual range = %v", got)
	}

	if sel := p.selection(); len(sel) != 2 {
		t.Fatalf("selection = %d rows", len(sel))
	}

	if done := p.open(); done {
		t.Fatal("Enter in visual opened sessions")
	}
	if p.visual != -1 || !p.marks["a"] || !p.marks["b"] || p.marks["c"] {
		t.Fatalf("visual commit wrong: visual=%d marks=%v", p.visual, p.marks)
	}

	p.marks = map[string]bool{}
	p.dispatch(keys.Visual)
	p.move(1)
	p.handle(ev{t: evEsc})
	if p.visual != -1 || len(p.marks) != 0 {
		t.Fatalf("Esc should cancel visual cleanly: visual=%d marks=%v", p.visual, p.marks)
	}
}

func TestVisualSkipsHeaders(t *testing.T) {
	p := inputPicker()
	p.groupBy = "dir"
	p.recompute()
	p.cursor = 1
	p.dispatch(keys.Visual)
	p.cursor = len(p.matches) - 1
	got := p.visualSessions()
	if len(got) != 3 {
		t.Fatalf("range over headers should yield 3 sessions, got %d", len(got))
	}
}

func TestHeaderSelectsGroup(t *testing.T) {
	p := inputPicker()
	p.groupBy = "dir"
	p.recompute()
	p.cursor = 0
	p.dispatch(keys.Visual)
	if len(p.marks) != 2 || !p.marks["a"] || !p.marks["b"] {
		t.Fatalf("v on a header should select its group: %v", p.marks)
	}

	p.headerToggle()
	p.cursor = 0
	p.dispatch(keys.Visual)
	if len(p.marks) != 0 {
		t.Fatalf("v again should deselect the group: %v", p.marks)
	}
}

func TestVisualSurvivesResort(t *testing.T) {
	p := inputPicker()
	p.recompute()
	p.cursor = 0
	p.dispatch(keys.Visual)
	p.cursor = 1

	p.Sessions[0], p.Sessions[1], p.Sessions[2] = p.Sessions[2], p.Sessions[0], p.Sessions[1]
	p.recompute()
	if p.visual != 1 {
		t.Fatalf("anchor did not follow the session: visual=%d", p.visual)
	}
}

package finder

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestPlaceSessionsPartialFailureKeepsFailedMarks(t *testing.T) {
	a := session.Session{Details: session.Details{ID: "sess-a", Title: "A"}}
	b := session.Session{Details: session.Details{ID: "sess-b", Title: "B"}}
	p := newTestPicker([]session.Session{a, b}, nil)
	p.marks = map[string]bool{"sess-a": true, "sess-b": true}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p.mx = &movePickerMux{}
	p.Config.DefaultLocation = "all"
	p.OnPlace = func(_ config.Config, picked, _ []session.Session, target mux.Location) (mux.Location, map[string]error) {
		return target, map[string]error{"sess-b": errors.New("pane busy")}
	}
	frame := runViewKeys(t, p, "M", "w", "enter", "esc")
	if p.marks["sess-a"] {
		t.Fatal("succeeded session should not remain marked")
	}
	if !p.marks["sess-b"] {
		t.Fatal("failed session should stay marked for retry")
	}
	if !strings.Contains(frame, "Move failed for 1 of 2 Sessions") || !strings.Contains(frame, "pane busy") ||
		!strings.Contains(frame, "Session: sess-b") || strings.Contains(frame, "Session: sess-a") {
		t.Fatalf("wrong partial failure details:\n%s", frame)
	}
}

func TestPreviewFocusVimNavigation(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a"}}}, nil)
	p.sc = &screen{rows: 20, cols: 80}
	lines := make([]string, 40)
	for i := range lines {
		lines[i] = fmt.Sprintf("line %02d %s", i, "012345678901234567890123456789012345678901234567890123456789012345678901234567890123456789")
	}
	p.preview = lines
	p.previewFocused = true
	p.previewTop = 0

	p.handle(ev{t: evRune, r: 'j'})
	if p.previewTop != 1 {
		t.Fatalf("j did not scroll preview down: previewTop=%d", p.previewTop)
	}
	p.handle(ev{t: evRune, r: 'k'})
	if p.previewTop != 0 {
		t.Fatalf("k did not scroll preview up: previewTop=%d", p.previewTop)
	}
	p.handle(ev{t: evRune, r: 'G'})
	if p.previewTop == 0 {
		t.Fatal("G did not jump to preview bottom")
	}
	p.handle(ev{t: evRune, r: 'g'})
	if p.previewTop != 0 {
		t.Fatalf("g did not jump to preview top: previewTop=%d", p.previewTop)
	}
	p.handle(ev{t: evRune, r: 'l'})
	if p.previewLeft == 0 {
		t.Fatal("l did not pan preview right")
	}
	p.handle(ev{t: evRune, r: 'h'})
	if p.previewLeft != 0 {
		t.Fatalf("h did not pan preview left: previewLeft=%d", p.previewLeft)
	}
	p.handle(ev{t: evEsc})
	if p.previewFocused {
		t.Fatal("Esc did not leave preview focus")
	}
}

func TestEnterAllFilterPreservesCommittedQuery(t *testing.T) {
	p := newTestPicker([]session.Session{
		{Details: session.Details{ID: "a", Name: "alpha"}},
		{Details: session.Details{ID: "b", Name: "beta"}},
	}, nil)
	p.enterAllFilter()
	for _, r := range "alpha" {
		p.handle(ev{t: evRune, r: r})
	}
	p.handle(ev{t: evEnter})
	if p.mode != mNormal || p.committed != mFilter || p.query != "alpha" {
		t.Fatalf("expected committed filter: mode=%d committed=%d query=%q", p.mode, p.committed, p.query)
	}
	// Re-entering all-column filter from NORMAL mode preserves the committed query for refinement.
	p.enterAllFilter()
	if p.mode != mFilter || p.query != "alpha" {
		t.Fatalf("re-entering all filter wiped query: mode=%d query=%q", p.mode, p.query)
	}
	// Esc clears the query and returns to NORMAL.
	p.handle(ev{t: evEsc})
	if p.mode != mNormal || p.query != "" || p.committed != 0 {
		t.Fatalf("Esc did not clear filter: mode=%d query=%q committed=%d", p.mode, p.query, p.committed)
	}
}

func TestColumnPreviewDoesNotMutateLivePickerMaps(t *testing.T) {
	p := newTestPicker([]session.Session{{Details: session.Details{ID: "a", Cost: 1.5, HasCost: true}}}, nil)
	p.Config = view.WithDefaultColumns(config.Config{ColWidths: map[string]int{"name": 20}})
	p.locations.activity = map[string]locationActivity{"loc-1": locationUnread}
	rows := p.currentColRows()
	for i := range rows {
		if rows[i].key == "cost" {
			rows[i].visible = true
		}
	}
	_ = p.columnPreview(rows, map[string]bool{"name": true}, "cost")
	if p.locations.activity["loc-1"] != locationUnread {
		t.Fatal("columnPreview mutated live picker locations.activity map")
	}
	if p.Config.ColWidths["name"] != 20 {
		t.Fatalf("columnPreview mutated live picker Config.ColWidths: %v", p.Config.ColWidths)
	}
}

func TestPreviewCacheEvictsLRU(t *testing.T) {
	p := newTestPicker(nil, nil)
	for i := 0; i < maxCachedPreviews; i++ {
		p.cachePreview(previewResult{
			previewID: previewID{key: fmt.Sprintf("k%02d", i)},
			lines:     []string{"hello"},
		})
	}
	// Touch k00 so k01 becomes the least recently used entry.
	p.touchPreviewLRU(previewID{key: "k00"})
	p.cachePreview(previewResult{
		previewID: previewID{key: "k-new"},
		lines:     []string{"world"},
	})
	if _, ok := p.previewCache[previewID{key: "k00"}]; !ok {
		t.Fatal("recently touched entry k00 was evicted")
	}
	if _, ok := p.previewCache[previewID{key: "k01"}]; ok {
		t.Fatal("least recently used entry k01 was not evicted")
	}
}

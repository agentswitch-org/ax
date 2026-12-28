package finder

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func axqlNavKeys(t *testing.T, p *picker, keys string) {
	t.Helper()
	for _, r := range keys {
		if p.handle(ev{t: evRune, r: r}) {
			t.Fatalf("%q unexpectedly opened a Session or quit", r)
		}
	}
}

func axqlNavSessions(n int) []session.Session {
	rows := make([]session.Session, n)
	for i := range rows {
		rows[i].Details = session.Details{ID: fmt.Sprintf("s%02d", i), Name: fmt.Sprintf("value-%02d", i), Harness: "pi", Last: time.Unix(1000, 0)}
	}
	return rows
}

func axqlNavPicker(t *testing.T, count, pageSize int) *picker {
	t.Helper()
	p := newAXQLFixture(t, axqlNavSessions(count), nil).picker
	p.axqlPageSize = pageSize
	openInlineAXQL(p, "SELECT id, name FROM sessions ORDER BY id")
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evShiftEnter})
	if !p.axqlResultsActive() || p.axql.focused {
		t.Fatalf("query failed: %s", p.axql.errText)
	}
	return p
}

func TestAXQLNavigationVisiblePanes(t *testing.T) {
	p := axqlNavPicker(t, 15, 20)
	rs := p.axql.activeResult()
	axqlNavKeys(t, p, "lGK0ll")
	if !p.axql.focused || p.axql.ed.cursor != 2 || rs.rowCursor != 14 || rs.colCursor != 1 || rs.rowTop == 0 {
		t.Fatalf("expected editor at byte 2 over last grid cell: %+v", rs)
	}
	axqlNavKeys(t, p, "KvJK")
	if !p.axql.focused || !p.axql.ed.hasIntentionalSelection() {
		t.Fatal("pane shortcuts stole editor Visual input")
	}
	p.handle(ev{t: evEsc})
	axqlNavKeys(t, p, "iJK")
	if !strings.HasPrefix(p.axql.ed.text, "SEJKLECT") || !p.axql.focused {
		t.Fatalf("Insert lost literal J/K: %q", p.axql.ed.text)
	}
	p.handle(ev{t: evEsc})
	cursor := p.axql.ed.cursor
	axqlNavKeys(t, p, "JJjlJ")
	if !p.previewFocused || p.axql.detail.row != 1 || p.axql.detail.col != 1 {
		t.Fatalf("detail cursor: %+v", p.axql.detail)
	}
	axqlNavKeys(t, p, "KK")
	if !p.axql.focused || p.axql.ed.cursor != cursor || p.previewFocused {
		t.Fatal("editor cursor changed on round trip")
	}
	axqlNavKeys(t, p, "JJ")
	if !p.previewFocused || p.axql.detail.row != 1 || p.axql.detail.col != 1 || rs.colCursor != 1 || rs.rowCursor != 14 {
		t.Fatal("returning reset a pane's cursor")
	}
	p.sc.rows, p.sc.cols = 12, 40
	p.frameLines()
	axqlNavKeys(t, p, "J")
	if p.previewFocused || p.axql.focused || p.geometry().preview.h != 0 {
		t.Fatal("focus entered hidden preview")
	}
	axqlNavKeys(t, p, "eK")
	if p.axql.open || p.axql.focused {
		t.Fatal("K reopened hidden worksheet")
	}
	axqlNavKeys(t, p, "JK")
	if p.previewFocused || p.axql.focused {
		t.Fatal("preview did not return to results")
	}
}

func TestAXQLNavigationGridTransitions(t *testing.T) {
	p := axqlNavPicker(t, 8, 4)
	axqlNavKeys(t, p, "vgGl")
	if !strings.Contains(view.StripANSI(strings.Join(p.frameLines(), "\n")), "VISUAL · this page") {
		t.Fatal("rectangle did not advertise page scope")
	}
	if p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 0 {
		t.Fatal("visual Enter opened a Session")
	}
	axqlNavKeys(t, p, "a")
	if p.axqlFilter.active {
		t.Fatal("visual a applied a filter")
	}
	p.handle(ev{t: evEsc})
	if p.axqlSelecting() || !p.axqlResultsActive() {
		t.Fatal("Esc did not clear selection first")
	}
	axqlNavKeys(t, p, "V]")
	if p.axqlSelecting() || p.axql.activeResult().pageIdx != 1 {
		t.Fatal("selection crossed page boundary")
	}
	axqlNavKeys(t, p, "v[r")
	if p.axqlSelecting() || p.axql.activeResult().pageIdx != 0 {
		t.Fatal("refresh left a stale selection")
	}
	axqlNavKeys(t, p, "G$")
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "s03" {
		t.Fatalf("plain Enter did not open selected owner: %+v", p.choice)
	}
}

func TestAXQLNavigationEmptyAndMultiResult(t *testing.T) {
	p := axqlNavPicker(t, 0, 10)
	axqlNavKeys(t, p, "hjkl0$gGvVy")
	if p.axqlSelecting() || !p.axqlResultsActive() || strings.Contains(p.axql.notice, "Yanked") {
		t.Fatal("empty result copied or selected a cell")
	}
	p = axqlNavPicker(t, 3, 3)
	p.axql.results = append(p.axql.results, axqlResultSet{pages: p.axql.results[0].pages})
	axqlNavKeys(t, p, "Glv}V{")
	if p.axqlSelecting() || p.axql.resultIdx != 0 || p.axql.activeResult().rowCursor != 2 || p.axql.activeResult().colCursor != 1 {
		t.Fatal("result switch lost cursor or retained a stale range")
	}
}

func TestAXQLNavigationNeovimNormalOnly(t *testing.T) {
	p := newNvimTestPicker(t, axqlNavSessions(2))
	n := openTestNvim(t, p, "")
	typeNvimQuery(t, n, "SELECT name FROM sessions;")
	p.handle(ev{t: evCtrl, r: 'r'})
	axqlNavKeys(t, p, "KJK")
	waitNvimFrame(t, n, "sessions;JK")
	if _, err := n.client.Input("<Esc>0llv"); err != nil {
		t.Fatal(err)
	}
	waitNvimFrame(t, n, "-- VISUAL --")
	var mapped bool
	if err := n.client.ExecLua(`return vim.fn.maparg('J','n',false,true).buffer == 1 and vim.fn.maparg('K','n',false,true).buffer == 1 and vim.fn.maparg('J','v') == '' and vim.fn.maparg('K','i') == ''`, &mapped); err != nil || !mapped {
		t.Fatalf("not Normal-only buffer mappings: %v %v", mapped, err)
	}
	p.handle(ev{t: evEsc})
	before, ok := p.nvimSnapshot()
	if !ok || before.Mode != "n" || !before.Modified {
		t.Fatalf("missing modified Normal buffer: %+v", before)
	}
	axqlNavKeys(t, p, "KJl")
	if p.axql.focused || p.axql.activeResult().colCursor != 0 || p.axql.nvim != n {
		t.Fatal("Normal J did not synchronously leave Neovim open behind results")
	}
	axqlNavKeys(t, p, "K")
	after, ok := p.nvimSnapshot()
	if !ok || !p.axql.focused || after.Text != before.Text || after.Cursor != before.Cursor || !after.Modified || after.Mode != "n" {
		t.Fatalf("native draft changed across pane jumps: before=%+v after=%+v", before, after)
	}
}

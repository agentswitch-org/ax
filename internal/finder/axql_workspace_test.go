package finder

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLInlineWorkspaceToggleSidebarAndLayoutSplits(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/alpha", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/bravo", Last: now.Add(-time.Hour)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/charlie", Last: now.Add(-2 * time.Hour)}},
	}
	meta := map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live}},
		"s2": {Runtime: state.Runtime{State: state.Live}},
	}
	fx := newAXQLFixture(t, sessions, meta)
	p := fx.picker
	p.sc.cols, p.sc.rows = 120, 36

	locA := historyLocation("work", "api")
	locB := historyLocation("work", "jobs")
	inv := mux.Inventory{
		Scope: "tmux:inline",
		Windows: map[string]mux.LocationRecord{
			locA.Key(): {Location: locA},
			locB.Key(): {Location: locB},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {Location: locA},
			"s2": {Location: locB},
		},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.recompute()

	// 1. Default state: inline editor hidden, sidebar present, live native Sessions fast path.
	if p.axql.open || p.axqlResultsActive() {
		t.Fatalf("expected AXQL editor/results hidden by default: open=%v results=%v", p.axql.open, p.axqlResultsActive())
	}
	gClosed := p.geometry()
	if gClosed.header.x <= 0 || gClosed.editor.h != 0 {
		t.Fatalf("expected sidebar visible and editor closed: %+v", gClosed)
	}

	// 2. AXQL opens fixed top-third editor strictly to the right of the Locations sidebar.
	p.handle(ev{t: evRune, r: ';'})
	if !p.axql.open || !p.axql.focused {
		t.Fatalf("AXQL did not open & focus inline editor: open=%v focused=%v", p.axql.open, p.axql.focused)
	}
	gOpen := p.geometry()
	if gOpen.editor.x != gOpen.header.x || gOpen.editor.x+gOpen.editor.w != p.sc.cols || gOpen.editor.h != 12 {
		t.Fatalf("inline editor geometry wrong with sidebar: %+v (cols=%d)", gOpen, p.sc.cols)
	}
	if gOpen.header.h != 1 || gOpen.toolbar.h != 1 || gOpen.list.h < 2 {
		t.Fatalf("table headers/rows lost with editor open: %+v", gOpen)
	}
	frameOpen := p.frameLines()
	plainOpen := view.StripANSI(strings.Join(frameOpen, "\n"))
	if !strings.Contains(plainOpen, "api") || !strings.Contains(plainOpen, "AXQL") || strings.Contains(plainOpen, "alpha") {
		t.Fatalf("expected sidebar, inline editor, and no native Session rows before execution:\n%s", plainOpen)
	}

	// Sidebar width resize propagates cleanly to editor, table, and preview without overflow.
	p.setSidebarWidth(gOpen.header.x + 6)
	gWideSide := p.geometry()
	if gWideSide.editor.x != gWideSide.header.x || gWideSide.editor.x <= gOpen.editor.x {
		t.Fatalf("sidebar resize did not shift editor: before=%+v after=%+v", gOpen.editor, gWideSide.editor)
	}
	for i, ln := range p.frameLines() {
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("after sidebar resize line %d width %d > %d", i, w, p.sc.cols)
		}
	}

	// 3. Shift+Enter executes statement and keeps BOTH inline editor AND typed results visible.
	if err := p.axql.ed.setText("SELECT name AS label, harness FROM sessions ORDER BY id ASC"); err != nil {
		t.Fatal(err)
	}
	p.handle(ev{t: evShiftEnter})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() {
		t.Fatalf("Shift+Enter should keep editor visible and focus results: open=%v focused=%v results=%v err=%q",
			p.axql.open, p.axql.focused, p.axqlResultsActive(), p.axql.errText)
	}
	frameRes := p.frameLines()
	plainRes := view.StripANSI(strings.Join(frameRes, "\n"))
	if !strings.Contains(plainRes, "AXQL") || !strings.Contains(plainRes, "[RESULTS]") || !strings.Contains(plainRes, "label") || !strings.Contains(plainRes, "alpha") {
		t.Fatalf("expected both editor and projected results visible:\n%s", plainRes)
	}

	// 4. e expands results to full height without switching modes.
	gWithEd := p.geometry()
	p.handle(ev{t: evRune, r: 'e'})
	if p.axql.open || !p.axqlResultsActive() {
		t.Fatalf("AXQL from results should hide editor while keeping results: open=%v results=%v", p.axql.open, p.axqlResultsActive())
	}
	gNoEd := p.geometry()
	if gNoEd.editor.h != 0 || gNoEd.list.h <= gWithEd.list.h {
		t.Fatalf("hiding editor did not expand results table: withEd=%+v noEd=%+v", gWithEd, gNoEd)
	}

	p.handle(ev{t: evRune, r: 'e'})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() || p.axql.ed.text != "SELECT name AS label, harness FROM sessions ORDER BY id ASC" {
		t.Fatalf("second AXQL did not restore editor over results: open=%v focused=%v results=%v text=%q",
			p.axql.open, p.axql.focused, p.axqlResultsActive(), p.axql.ed.text)
	}

	p.handle(ev{t: evRune, r: 'i'})
	p.handle(ev{t: evEsc})
	if p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("expected NORMAL mode after Esc, got %v", p.axql.ed.mode)
	}
	p.handle(ev{t: evRune, r: ';'})
	if p.inAXQL() {
		t.Fatal("mode shortcut in NORMAL did not return to AX")
	}

	// 5. Stacked and side-by-side ('|') layouts with inline editor open + divider drag.
	p.handle(ev{t: evRune, r: ';'})
	p.handle(ev{t: evEsc})
	p.layout = "stacked"
	gStacked := p.geometry()
	if gStacked.sideBySide || gStacked.editor.h == 0 || gStacked.preview.h == 0 || gStacked.divider.h != 1 {
		t.Fatalf("stacked inline workspace geometry wrong: %+v", gStacked)
	}
	p.handle(ev{t: evRune, r: '|'})
	gSide := p.geometry()
	if !gSide.sideBySide || gSide.editor.h == 0 || gSide.editor.w != p.sc.cols-gSide.header.x || gSide.preview.h == 0 {
		t.Fatalf("side-by-side inline workspace geometry wrong: %+v", gSide)
	}
	for i, ln := range p.frameLines() {
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("side-by-side line %d width %d > %d", i, w, p.sc.cols)
		}
		assertNoColorEmoji(t, ln)
	}

	// 6. Adaptive tiny and large screen sizes keep headers, editor, and results in bounds.
	p.layout = "stacked"
	p.locations.hidden = true
	for _, sz := range [][2]int{{40, 8}, {40, 12}, {44, 12}, {60, 16}, {80, 24}, {120, 36}, {160, 48}} {
		p.sc.cols, p.sc.rows = sz[0], sz[1]
		g := p.geometry()
		if g.editor.h < 1 || g.header.h != 1 || g.toolbar.h != 1 || g.list.h < 1 {
			t.Fatalf("%dx%d: collapsed workspace geometry: %+v", sz[0], sz[1], g)
		}
		if sz[1] >= 12 && g.list.h < 2 {
			t.Fatalf("%dx%d: expected list.h >= 2, got %d (%+v)", sz[0], sz[1], g.list.h, g)
		}
		frame := p.frameLines()
		if len(frame) > sz[1] {
			t.Fatalf("%dx%d: frame height %d > rows %d", sz[0], sz[1], len(frame), sz[1])
		}
		for i, ln := range frame {
			if w := view.Width(ln); w > sz[0] {
				t.Fatalf("%dx%d: line %d width %d > cols %d", sz[0], sz[1], i, w, sz[0])
			}
			assertNoColorEmoji(t, ln)
		}
	}
}

func TestAXQLSharedGridArbitraryEntitiesCachedFormattingAndHorizontalScroll(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}

	responses := map[string]service.AXQLResponse{
		"sessions": {
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "label", "col_wide_one", "col_wide_two", "col_wide_three", "tail_sentinel"},
			Rows:        [][]any{{"s1", "alpha", "value_one_padding_12345", "value_two_padding_67890", "value_three_padding_abcde", "RIGHT_EDGE_MARKER"}},
			Keys:        []string{"s1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		},
		"locations": {
			Entity:  axql.EntityLocations,
			Columns: []string{"id", "path", "mux"},
			Rows:    [][]any{{"loc1", "work / api", "tmux"}},
			Keys:    []string{"loc1"},
			Total:   1,
		},
		"hosts": {
			Entity:  axql.EntityHosts,
			Columns: []string{"name", "status", "latency_ms"},
			Rows:    [][]any{{"peer1", "online", 12}},
			Keys:    []string{"peer1"},
			Total:   1,
		},
		"messages": {
			Entity:      axql.EntityMessages,
			Columns:     []string{"session_id", "role", "content"},
			Rows:        [][]any{{"s1", "assistant", "hello from transcript"}},
			Keys:        []string{"m1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		},
		"session_activity": {
			Entity:      axql.EntitySessionActivity,
			Columns:     []string{"session_id", "messages", "state"},
			Rows:        [][]any{{"s1", 42, "live"}},
			Keys:        []string{"s1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		},
		"location_occupancy": {
			Entity:  axql.EntityLocationOccupancy,
			Columns: []string{"location", "live_sessions", "archived"},
			Rows:    [][]any{{"work / api", 2, 0}},
			Keys:    []string{"loc1"},
			Total:   1,
		},
		"host_summary": {
			Entity:  axql.EntityHostSummary,
			Columns: []string{"host", "sessions", "live"},
			Rows:    [][]any{{"local", 2, 1}},
			Keys:    []string{"local"},
			Total:   1,
		},
		"join": {
			Entity:      axql.EntitySessions,
			Columns:     []string{"s_name", "loc_path"},
			Rows:        [][]any{{"alpha", "work / api"}},
			Keys:        []string{"s1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		},
		"aggregate": {
			Entity:     axql.EntitySessions,
			Aggregated: true,
			Columns:    []string{"harness", "cnt", "avg_ctx", "note"},
			Rows:       [][]any{{"claude", 3, 42.5, nil}},
			Total:      1,
		},
	}

	var nextKey string
	p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return responses[nextKey], nil
	})
	p.sc.cols, p.sc.rows = 100, 30

	// 1. Every projected entity shape renders cleanly via the shared grid without panics or leaks.
	cases := []struct {
		key      string
		sql      string
		wantCell string
	}{
		{"sessions", "SELECT id, name FROM sessions", "alpha"},
		{"locations", "SELECT id, path, mux FROM locations", "work / api"},
		{"hosts", "SELECT name, status FROM hosts", "peer1"},
		{"messages", "SELECT session_id, role, content FROM messages", "hello from transcript"},
		{"session_activity", "SELECT id, last_user_message FROM session_activity", "42"},
		{"location_occupancy", "SELECT path, kind, session_count FROM location_occupancy", "work / api"},
		{"host_summary", "SELECT name, status, session_count FROM host_summary", "local"},
		{"join", "SELECT s.name, l.path FROM sessions s JOIN session_locations sl ON s.id = sl.session_id JOIN locations l ON sl.location_id = l.id", "work / api"},
		{"aggregate", "SELECT harness, COUNT(*), AVG(context_pct) FROM sessions GROUP BY harness", "42.5"},
	}
	for _, tc := range cases {
		nextKey = tc.key
		openInlineAXQL(p, tc.sql)
		p.runAXQLQuery()
		if !p.axqlResultsActive() || p.axql.errText != "" {
			t.Fatalf("%s: query failed: active=%v err=%q", tc.key, p.axqlResultsActive(), p.axql.errText)
		}
		plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
		if !strings.Contains(plain, tc.wantCell) {
			t.Fatalf("%s: expected cell %q in rendered shared grid:\n%s", tc.key, tc.wantCell, plain)
		}
		if tc.key == "aggregate" && !strings.Contains(plain, "NULL") {
			t.Fatalf("aggregate: expected NULL formatting:\n%s", plain)
		}
	}

	// 2. Cached page formatting: 25 consecutive renders + cursor moves + horizontal scroll format ONCE.
	nextKey = "sessions"
	p.sc.cols, p.sc.rows = 64, 24
	openInlineAXQL(p, "SELECT id, name FROM sessions")
	p.runAXQLQuery()
	rs := p.axql.activeResult()
	if rs == nil {
		t.Fatal("missing active result set")
	}
	for i := range 25 {
		if i%3 == 0 {
			p.handle(ev{t: evRune, r: 'l'})
		} else if i%3 == 1 {
			p.handle(ev{t: evRune, r: 'h'})
		}
		frame := p.frameLines()
		for li, ln := range frame {
			if w := view.Width(ln); w > p.sc.cols {
				t.Fatalf("render %d line %d width %d > %d", i, li, w, p.sc.cols)
			}
		}
	}
	if rs.formatRuns != 1 {
		t.Fatalf("expected page to be formatted once across 25 frames, got formatRuns=%d", rs.formatRuns)
	}

	// 3. Horizontal scroll reveals rightmost sentinel and 0/resize clamps cleanly.
	p.handle(ev{t: evRune, r: '0'})
	if rs.tableLeft != 0 {
		t.Fatalf("0 did not reset horizontal scroll: %d", rs.tableLeft)
	}
	leftFrame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if strings.Contains(leftFrame, "RIGHT_EDGE_MARKER") {
		t.Fatalf("narrow 64-col viewport should clip far-right column initially:\n%s", leftFrame)
	}
	p.handle(ev{t: evRune, r: '$'})
	if rs.tableLeft <= 0 {
		t.Fatalf("$ did not pan horizontally on wide table: left=%d", rs.tableLeft)
	}
	rightFrame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(rightFrame, "RIGHT_EDGE_MARKER") || !strings.Contains(rightFrame, "› ") {
		t.Fatalf("panning right did not reveal far-right sentinel with pinned cursor:\n%s", rightFrame)
	}
	// Growing terminal wider than full table automatically clamps tableLeft back to 0.
	p.sc.cols = 200
	_ = p.frameLines()
	if rs.tableLeft != 0 {
		t.Fatalf("wide resize did not clamp tableLeft to 0: got %d", rs.tableLeft)
	}
}

func TestAXQLNoStaleUnderlyingActionsAndNeverInferFromColumnNames(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Hour)}},
	}
	meta := map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live, Waiting: "input"}},
		"s2": {Runtime: state.Runtime{State: state.Live}},
	}
	var spoofResp service.AXQLResponse
	p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return spoofResp, nil
	})
	p.Meta = meta
	p.sc.cols, p.sc.rows = 120, 36
	locA := historyLocation("work", "api")
	inv := mux.Inventory{
		Scope:        "tmux:guard",
		Windows:      map[string]mux.LocationRecord{locA.Key(): {Location: locA}},
		LiveSessions: map[string]mux.Pane{"s1": {Location: locA}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false

	// Establish rich native Sessions state to preserve across inline AXQL results.
	p.groupBy = "harness"
	p.committed, p.query, p.filterKey = mFilter, "a", filterAllKey
	p.sortCol, p.sortDesc = 1, true
	p.selCol = 2
	p.recompute()
	if _, ok := p.cur(); !ok {
		p.move(1)
	}
	p.marks["s2"] = true
	origCursor := p.cursor
	origSortCol, origSortDesc := p.sortCol, p.sortDesc
	origSelCol := p.selCol
	origGroupBy := p.groupBy
	origScope := p.scope
	origLoc := p.locations.selected.Location

	// 1. Adversarial non-owning and aggregated responses with columns literally named id / session_id / session_key.
	for _, tc := range []struct {
		name string
		sql  string
		resp service.AXQLResponse
	}{
		{
			name: "locations_with_session_like_column_names",
			sql:  "SELECT id, id AS session_id, id AS session_key FROM locations",
			resp: service.AXQLResponse{
				Entity:  axql.EntityLocations,
				Columns: []string{"id", "session_id", "session_key", "key"},
				Rows:    [][]any{{"s1", "s1", "s1", "s1"}},
				Keys:    []string{"s1"},
				Total:   1,
			},
		},
		{
			name: "aggregated_sessions_with_session_like_column_names",
			sql:  "SELECT MAX(id) AS id, MAX(id) AS session_id, MAX(id) AS session_key FROM sessions GROUP BY harness",
			resp: service.AXQLResponse{
				Entity:      axql.EntitySessions,
				Aggregated:  true,
				Columns:     []string{"id", "session_id", "session_key"},
				Rows:        [][]any{{"s1", "s1", "s1"}},
				Keys:        []string{"s1"},
				SessionKeys: []string{"s1"},
				Total:       1,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spoofResp = tc.resp
			openInlineAXQL(p, tc.sql)
			p.runAXQLQuery()
			subj := p.currentPreviewSubject()
			if subj.kind != previewKindAXQLRow || subj.sessionKey != "" || subj.hasSession {
				t.Fatalf("must never infer Session identity from column names: %+v", subj)
			}
			hint := view.StripANSI(p.hintLine())
			if strings.Contains(hint, "open (Enter)") || strings.Contains(hint, "apply (a)") {
				t.Fatalf("non-owning/aggregated hint bar leaked open/apply: %q", hint)
			}
			if p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 0 {
				t.Fatalf("Enter opened a Session from spoofed column names: %+v", p.choice)
			}
			p.handle(ev{t: evRune, r: 'a'})
			if p.axqlFilter.active {
				t.Fatal("apply (a) activated from spoofed column names")
			}
		})
	}

	// 2. Fire stale underlying native Session keys + mouse gestures while AXQL results are active.
	spoofResp = service.AXQLResponse{
		Entity:  axql.EntityHosts,
		Columns: []string{"name", "status"},
		Rows:    [][]any{{"local", "online"}, {"peer1", "online"}},
		Keys:    []string{"local", "peer1"},
		Total:   2,
	}
	openInlineAXQL(p, "SELECT name, status FROM hosts")
	p.runAXQLQuery()
	_ = p.frameLines()
	g := p.geometry()

	for _, r := range []rune{'D', 'x', 'M', 'R', 'T', 'F', 'U', '\\', ' ', 'v', 'V', 'm', 'N', 'S', 'W', 'e', 'L', 'X', 'f'} {
		if p.handle(ev{t: evRune, r: r}) {
			t.Fatalf("stale key %q unexpectedly exited picker during AXQL results", r)
		}
	}
	// Click header, toolbar, top bar, and drag row toward sidebar: none may mutate underlying native picker state.
	for _, pt := range [][2]int{
		{g.header.x + 4, g.header.y},
		{g.toolbar.x + 4, g.toolbar.y},
		{g.header.x + 20, 0},
	} {
		p.handle(ev{t: evMouse, m: mouseEvent{x: pt[0], y: pt[1], button: 0, action: mouseDown}})
		p.handle(ev{t: evMouse, m: mouseEvent{x: pt[0], y: pt[1], button: 0, action: mouseUp}})
	}
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: g.list.y + 1, button: 0, action: mouseDrag}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: g.list.y + 1, button: 0, action: mouseUp}})

	if p.gesture.target == "move" || len(p.choice.Picked) != 0 || p.axqlFilter.active {
		t.Fatalf("stale mouse/key action leaked during AXQL results: gesture=%q choice=%+v filter=%v", p.gesture.target, p.choice, p.axqlFilter.active)
	}

	// 3. Dismiss AXQL results via Esc: native Sessions state and marks are preserved intact!
	p.handle(ev{t: evEsc})
	if p.axqlResultsActive() || p.axql.open {
		t.Fatalf("Esc did not dismiss AXQL results: active=%v open=%v", p.axqlResultsActive(), p.axql.open)
	}
	if p.cursor != origCursor || !p.marks["s2"] || len(p.marks) != 1 ||
		p.committed != mFilter || p.query != "a" ||
		p.groupBy != origGroupBy || p.sortCol != origSortCol || p.sortDesc != origSortDesc ||
		p.selCol != origSelCol || p.scope != origScope || p.locations.selected.Location != origLoc {
		t.Fatalf("native Sessions state mutated across AXQL results: cursor=%d/%d marks=%v filter=%v/%q group=%q/%q sort=%d/%v col=%d/%d scope=%v/%v",
			p.cursor, origCursor, p.marks, p.committed, p.query, p.groupBy, origGroupBy, p.sortCol, p.sortDesc, p.selCol, origSelCol, p.scope, origScope)
	}
	if subj := p.currentPreviewSubject(); subj.kind != previewKindSession {
		t.Fatalf("dismissing AXQL results did not restore native Session preview subject: %+v", subj)
	}
}

func TestAXQLInlineEscChainSelectionEditResultReturn(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 32

	locA := historyLocation("work", "api")
	inv := mux.Inventory{
		Scope:        "tmux:esc",
		Windows:      map[string]mux.LocationRecord{locA.Key(): {Location: locA}},
		LiveSessions: map[string]mux.Pane{"s1": {Location: locA}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false

	// 1. Open editor (INSERT), type SQL, Esc -> NORMAL, V selects line (VISUAL), Esc clears selection and returns to NORMAL in one key.
	p.handle(ev{t: evRune, r: ';'})
	for _, r := range "SELECT id, name FROM sessions WHERE id = 's1'" {
		p.handle(ev{t: evRune, r: r})
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("Esc from INSERT did not enter NORMAL: open=%v focused=%v mode=%v", p.axql.open, p.axql.focused, p.axql.ed.mode)
	}
	p.handle(ev{t: evRune, r: 'V'})
	if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("V did not enter VISUAL selection: mode=%v sel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("Esc with selection should clear selection and return to NORMAL: open=%v focused=%v mode=%v sel=%v",
			p.axql.open, p.axql.focused, p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}

	// 2. Run statement -> Results focused with editor visible; 'i' re-focuses editor; Esc->Esc returns to Results keeping editor visible.
	p.handle(ev{t: evShiftEnter})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() {
		t.Fatalf("Shift+Enter state wrong: open=%v focused=%v results=%v", p.axql.open, p.axql.focused, p.axqlResultsActive())
	}
	p.handle(ev{t: evRune, r: 'i'})
	if !p.axql.focused || p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("i from results did not focus editor in INSERT: focused=%v mode=%v", p.axql.focused, p.axql.ed.mode)
	}
	p.handle(ev{t: evEsc}) // INSERT -> VISUAL
	p.handle(ev{t: evEsc}) // VISUAL -> Results (editor stays visible!)
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() {
		t.Fatalf("Esc from VISUAL with results should return to Results keeping editor open: open=%v focused=%v results=%v",
			p.axql.open, p.axql.focused, p.axqlResultsActive())
	}

	// 3. Preview focus -> Esc returns to Results; Sidebar focus -> Esc returns to Results.
	p.previewFocused = true
	p.handle(ev{t: evEsc})
	if p.previewFocused || !p.axqlResultsActive() {
		t.Fatalf("Esc from preview did not return to Results: previewFocused=%v results=%v", p.previewFocused, p.axqlResultsActive())
	}
	p.handle(ev{t: evRune, r: 'H'})
	if !p.locations.focused {
		t.Fatal("H did not focus Locations sidebar from Results")
	}
	p.handle(ev{t: evEsc})
	if p.locations.focused || !p.axqlResultsActive() {
		t.Fatalf("Esc from sidebar did not return to Results: locFocused=%v results=%v", p.locations.focused, p.axqlResultsActive())
	}

	// 4. Esc from Results dismisses results & editor back to native Sessions.
	p.handle(ev{t: evEsc})
	if p.axqlResultsActive() || p.axql.open {
		t.Fatalf("Esc from Results did not return to native Sessions: results=%v open=%v", p.axqlResultsActive(), p.axql.open)
	}

	// The unused results grid must not activate hidden native rows.
	p.handle(ev{t: evRune, r: ';'})
	g := p.geometry()
	click(p, g.list.x+2, g.list.y)
	if !p.axql.focused || len(p.choice.Picked) != 0 {
		t.Fatal("empty result grid leaked a native action")
	}
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evEsc})

	// 6. Live apply ('a') -> Esc clears axqlFilter and restores full native Sessions list.
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	if !p.axqlFilter.active || !slices.Equal(testMatchIDs(p), []string{"s1"}) {
		t.Fatalf("live apply failed: active=%v matches=%v", p.axqlFilter.active, testMatchIDs(p))
	}
	p.handle(ev{t: evEsc})
	if p.axqlFilter.active || len(testMatchIDs(p)) != 2 {
		t.Fatalf("Esc did not clear axqlFilter: active=%v matches=%v", p.axqlFilter.active, testMatchIDs(p))
	}
}

func TestAXQLSelectedRowDetailPreviewAndPreviewSubjectIdentity(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha-session", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo-session", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}, Host: "peer1"},
	}

	var resp service.AXQLResponse
	p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return resp, nil
	})
	p.sc.cols, p.sc.rows = 100, 34

	// 1. Native mode exposes previewKindSession with exact Session identity.
	nativeSubj := p.currentPreviewSubject()
	if nativeSubj.kind != previewKindSession || !nativeSubj.hasSession || nativeSubj.sessionKey != "s1" {
		t.Fatalf("unexpected native previewSubject: %+v", nativeSubj)
	}

	// 2. Messages row exposes exact Session/message identity, unwrapped multiline content, ANSI/BiDi sanitization, and size bounding.
	longBody := "line one with \x1b[31mANSI\x1b[0m and \u202eBiDi\u202c\nsecond line exceeding thirty-six column cell clipping cleanly\n" + strings.Repeat("Z", 5000)
	resp = service.AXQLResponse{
		Entity:      axql.EntityMessages,
		Columns:     []string{"session_id", "role", "content"},
		Rows:        [][]any{{"s1", "assistant", longBody}, {"s2", "user", "remote message body"}},
		Keys:        []string{"msg-001", "msg-002"},
		SessionKeys: []string{"s1", "peer1/s2"},
		Total:       2,
	}
	openInlineAXQL(p, "SELECT session_id, role, content FROM messages")
	p.runAXQLQuery()

	subj0 := p.currentPreviewSubject()
	if subj0.kind != previewKindAXQLRow || subj0.entity != axql.EntityMessages || subj0.rowKey != "msg-001" || subj0.sessionKey != "s1" || !subj0.hasSession || subj0.session.Name != "alpha-session" {
		t.Fatalf("row 0 previewSubject mismatch: %+v", subj0)
	}
	plainPreview0 := view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(plainPreview0, "Session: s1 (alpha-session)") ||
		!strings.Contains(plainPreview0, "Message: msg-001") ||
		!strings.Contains(plainPreview0, "second line exceeding thirty-six column cell clipping cleanly") ||
		strings.Contains(plainPreview0, "\x1b[31m") || strings.Contains(plainPreview0, "\u202e") ||
		len(p.preview) > maxAXQLPreviewLines {
		t.Fatalf("row 0 detail preview check failed (lines=%d):\n%s", len(p.preview), plainPreview0)
	}
	footer0 := view.StripANSI(strings.Join(p.previewFooter(p.geometry().preview), "\n"))
	if !strings.Contains(footer0, "messages") || !strings.Contains(footer0, "Session s1") || !strings.Contains(footer0, "Enter opens") {
		t.Fatalf("row 0 footer mismatch: %q", footer0)
	}

	// Background native preview arrival must NOT clobber active AXQL row preview.
	p.applyPreview(previewResult{
		previewID: previewID{key: "s1"},
		lines:     []string{"STALE NATIVE PREVIEW LINE"},
	})
	if strings.Contains(strings.Join(p.preview, "\n"), "STALE NATIVE PREVIEW LINE") {
		t.Fatal("stale background native preview overwrote active AXQL row detail")
	}

	// Moving cursor to row 1 updates previewSubject and detail to peer1/s2 / msg-002.
	p.handle(ev{t: evRune, r: 'j'})
	subj1 := p.currentPreviewSubject()
	if subj1.rowKey != "msg-002" || subj1.sessionKey != "peer1/s2" || !subj1.hasSession || subj1.session.Name != "bravo-session" {
		t.Fatalf("row 1 previewSubject mismatch: %+v", subj1)
	}
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "remote message body") {
		t.Fatalf("row 1 preview did not update:\n%s", view.StripANSI(strings.Join(p.preview, "\n")))
	}

	// 3. Messages row without SessionKeys stays fail-closed (never falls back to resp.Keys).
	resp = service.AXQLResponse{
		Entity:  axql.EntityMessages,
		Columns: []string{"role", "content"},
		Rows:    [][]any{{"user", "orphan message"}},
		Keys:    []string{"s1"},
		Total:   1,
	}
	openInlineAXQL(p, "SELECT role, content FROM messages")
	p.runAXQLQuery()
	subjNoOwner := p.currentPreviewSubject()
	if subjNoOwner.sessionKey != "" || subjNoOwner.hasSession || subjNoOwner.rowKey != "s1" {
		t.Fatalf("missing SessionKeys must not fall back to Keys: %+v", subjNoOwner)
	}

	// 4. Read-only entity (locations) and CREATE preview render clean read-only/create detail & footer.
	resp = service.AXQLResponse{
		Entity:  axql.EntityLocations,
		Columns: []string{"path", "mux"},
		Rows:    [][]any{{"work / api", "tmux"}},
		Keys:    []string{"loc1"},
		Total:   1,
	}
	openInlineAXQL(p, "SELECT path, mux FROM locations")
	p.runAXQLQuery()
	locFooter := view.StripANSI(strings.Join(p.previewFooter(p.geometry().preview), "\n"))
	if !strings.Contains(locFooter, "locations") || !strings.Contains(locFooter, "read-only") {
		t.Fatalf("locations footer mismatch: %q", locFooter)
	}

	resp = service.AXQLResponse{
		Kind:            string(axql.StmtCreate),
		Entity:          axql.EntityLocations,
		Action:          "create",
		Destination:     "ops",
		DestinationMux:  "tmux",
		Preview:         "Will create live local parent Location \"ops\" in tmux",
		RequiresConfirm: true,
		Confirm:         "tok-create",
	}
	openInlineAXQL(p, "CREATE LOCATION 'ops'")
	p.runAXQLQuery()
	createPreview := view.StripANSI(strings.Join(p.preview, "\n"))
	createFooter := view.StripANSI(strings.Join(p.previewFooter(p.geometry().preview), "\n"))
	if !strings.Contains(createPreview, "destination: ops") || !strings.Contains(createFooter, "y confirms") {
		t.Fatalf("CREATE preview/footer mismatch (err=%q): preview=%q footer=%q", p.axql.errText, createPreview, createFooter)
	}
}

func TestAXQLIntegratedMouseHitTestingAndBalancedEditorModes(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Hour)}},
	}

	outPath := filepath.Join(t.TempDir(), "tty-out.bin")
	outFile, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outFile.Close()
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.out = outFile
	p.sc.cols, p.sc.rows = 110, 34

	locA := historyLocation("work", "api")
	inv := mux.Inventory{
		Scope:        "tmux:mouse",
		Windows:      map[string]mux.LocationRecord{locA.Key(): {Location: locA}},
		LiveSessions: map[string]mux.Pane{"s1": {Location: locA}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.recompute()

	// 1. Click editor canvas places cursor & focuses; click sidebar unfocuses editor; wheel scrolls multiline editor.
	lines := make([]string, 15)
	for i := range lines {
		lines[i] = fmt.Sprintf("-- line %02d SELECT id, name FROM sessions", i+1)
	}
	openInlineAXQL(p, strings.Join(lines, "\n"))
	_ = p.frameLines()
	g := p.geometry()

	// Click sidebar (x=2, y=3) -> focuses sidebar and unfocuses editor.
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: 3, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: 3, button: 0, action: mouseUp}})
	if !p.locations.focused || p.axql.focused {
		t.Fatalf("sidebar click did not shift focus out of editor: loc=%v axql=%v", p.locations.focused, p.axql.focused)
	}

	// Click inside editor canvas -> focuses editor in INSERT mode.
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 10, y: g.editor.y + 1, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 10, y: g.editor.y + 1, button: 0, action: mouseUp}})
	if !p.axql.focused || p.locations.focused || p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("editor click did not focus INSERT mode: axql=%v loc=%v mode=%v", p.axql.focused, p.locations.focused, p.axql.ed.mode)
	}

	// Mouse wheel inside editor scrolls editor without moving native list cursor.
	scrollBefore := p.axql.ed.scrollY
	edCursorBefore := p.axql.ed.cursor
	cursorBefore := p.cursor
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 4, y: g.editor.y + 1, button: 0, action: mouseWheel}})
	_ = p.frameLines()
	if p.axql.ed.cursor == edCursorBefore || p.axql.ed.scrollY == scrollBefore || p.cursor != cursorBefore {
		t.Fatalf("editor wheel failed: edCursor %d->%d scroll %d->%d listCursor %d->%d",
			edCursorBefore, p.axql.ed.cursor, scrollBefore, p.axql.ed.scrollY, cursorBefore, p.cursor)
	}

	// 2. Run query, test click select vs double-click open, grid wheel vertical + horizontal, hint-bar click, divider drag.
	if err := p.axql.ed.setText("SELECT id, name, harness, dir FROM sessions ORDER BY id ASC"); err != nil {
		t.Fatal(err)
	}
	p.runAXQLQuery()
	_ = p.frameLines()
	g = p.geometry()

	// Single click on row 1 selects row 1 without opening and updates preview.
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y + 1, button: 0, action: mouseDown}})
	if p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y + 1, button: 0, action: mouseUp}}) || len(p.choice.Picked) != 0 {
		t.Fatalf("single click on AXQL row should not open: %+v", p.choice)
	}
	if p.axql.activeResult().rowCursor != 1 || p.currentPreviewSubject().sessionKey != "s2" {
		t.Fatalf("single click did not select row 1 / s2: cursor=%d subj=%+v", p.axql.activeResult().rowCursor, p.currentPreviewSubject())
	}

	// Wheel down in AXQL list moves cursor to row 2.
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y + 1, button: 1, action: mouseWheel}})
	if p.axql.activeResult().rowCursor != 2 {
		t.Fatalf("wheel down did not move AXQL cursor to 2: %d", p.axql.activeResult().rowCursor)
	}

	// Drag divider in stacked mode updates stackedPreviewPercent cleanly.
	beforePct := p.stackedPreviewPercent
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.divider.x + 4, y: g.divider.y, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.divider.x + 4, y: g.divider.y - 2, button: 0, action: mouseDrag}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.divider.x + 4, y: g.divider.y - 2, button: 0, action: mouseUp}})
	if p.stackedPreviewPercent == beforePct {
		t.Fatalf("divider drag during AXQL results did not resize stacked preview: pct=%d", p.stackedPreviewPercent)
	}

	// Hint bar click on "hide AXQL" hides inline editor while keeping results active.
	_ = p.frameLines()
	g = p.geometry()
	plainHint := view.StripANSI(p.hintLine())
	hideIdx := strings.Index(plainHint, "hide (e)")
	if hideIdx < 0 {
		t.Fatalf("expected 'hide AXQL' in results hint bar: %q", plainHint)
	}
	clickX := g.header.x + view.Width(plainHint[:hideIdx]) + 1
	p.handle(ev{t: evMouse, m: mouseEvent{x: clickX, y: g.promptY, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: clickX, y: g.promptY, button: 0, action: mouseUp}})
	if p.axql.open || !p.axqlResultsActive() {
		t.Fatalf("clicking 'hide AXQL' did not hide editor keeping results: open=%v results=%v", p.axql.open, p.axqlResultsActive())
	}

	// Double-click row 1 opens exact Session s2.
	_ = p.frameLines()
	g = p.geometry()
	p.lastClickKey = ""
	for range 2 {
		p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y + 1, button: 0, action: mouseDown}})
		if p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 4, y: g.list.y + 1, button: 0, action: mouseUp}}) {
			break
		}
	}
	if len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "s2" {
		t.Fatalf("double-click on AXQL Session row failed to open s2: %+v", p.choice)
	}

	// 3. Balanced terminal editor-mode negotiation across toggle, apply, open, and exit.
	p.dismissAXQLResults()
	p.choice = Choice{}
	if err := outFile.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := outFile.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	p.handle(ev{t: evRune, r: ';'}) // push 1
	p.handle(ev{t: evShiftEnter})   // editor stays open (still 1)
	p.handle(ev{t: evRune, r: ';'}) // pop 1 (editor hidden, results stay)
	p.handle(ev{t: evRune, r: ';'}) // push 2
	p.handle(ev{t: evCtrlC})        // pop 2 (dismiss results + editor)
	if p.sc.editorKeys || p.sc.paste {
		t.Fatalf("editor modes still active after dismiss: editorKeys=%v paste=%v", p.sc.editorKeys, p.sc.paste)
	}
	rawOut, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	seq := string(rawOut)
	pushes := strings.Count(seq, kittyKeyboardPush)
	pops := strings.Count(seq, kittyKeyboardPop)
	pasteOn := strings.Count(seq, bracketedPasteOn)
	pasteOff := strings.Count(seq, bracketedPasteOff)
	if pushes != 2 || pops != 2 || pasteOn != 2 || pasteOff != 2 {
		t.Fatalf("unbalanced terminal editor modes: kitty push=%d pop=%d paste on=%d off=%d", pushes, pops, pasteOn, pasteOff)
	}
}

func TestAXQLInlineEditorHeightStrictlyMonotoneAcrossViewportHeights(t *testing.T) {
	now := time.Now().UTC()
	fx := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}, nil)
	p := fx.picker
	openInlineAXQL(p, "SELECT id, name FROM sessions")

	for _, cols := range []int{40, 80, 120} {
		prevEdH := 0
		for h := 2; h <= 96; h++ {
			p.sc.cols, p.sc.rows = cols, h
			g := p.geometry()
			if g.editor.h < prevEdH {
				t.Fatalf("%dx%d: editor height decreased from %d to %d (not monotone)", cols, h, prevEdH, g.editor.h)
			}
			prevEdH = g.editor.h
			if h >= 12 && (g.editor.h < 6 || g.header.h != 1 || g.list.h < 2) {
				t.Fatalf("%dx%d: expected readable editor & grid (>=2 rows): %+v", cols, h, g)
			}
			if h == 48 && g.editor.h != 16 {
				t.Fatalf("%dx%d: editor height = %d, want 16 (must not cap at 14)", cols, h, g.editor.h)
			}
			if h == 60 && g.editor.h != 20 {
				t.Fatalf("%dx%d: editor height = %d, want 20", cols, h, g.editor.h)
			}
			if h == 90 && g.editor.h != 30 {
				t.Fatalf("%dx%d: editor height = %d, want 30", cols, h, g.editor.h)
			}
			if h <= 16 || h%12 == 0 {
				frame := p.frameLines()
				if len(frame) > h {
					t.Fatalf("%dx%d: frame height %d > %d", cols, h, len(frame), h)
				}
				for i, ln := range frame {
					if w := view.Width(ln); w > cols {
						t.Fatalf("%dx%d: line %d width %d > %d", cols, h, i, w, cols)
					}
				}
			}
		}
	}
}

func TestAXQLEditorSyntaxHighlightingPrecedenceWrappingWideRunesAndNoColor(t *testing.T) {
	now := time.Now().UTC()
	fx := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 110, 36

	query := strings.Join([]string{
		"-- query comment",
		"SELECT COUNT(*), current_date(), name FROM sessions",
		"WHERE name = 'alpha 界 𠮷' AND context_pct >= 42.5 AND live = true /* block",
		"still open",
	}, "\n")
	openInlineAXQL(p, query)
	// Place caret at end so line 1-3 tokens are untouched by caret.
	p.axql.ed.cursor = len(p.axql.ed.text)
	raw := strings.Join(p.frameLines(), "\n")

	// 1. Distinct syntax styles for comments, keywords, functions, entities, strings, numbers, literals.
	wantTokens := []struct {
		text string
		kind axql.HighlightKind
	}{
		{"-- query comment", axql.HighlightComment},
		{"SELECT", axql.HighlightKeyword},
		{"COUNT", axql.HighlightFunction},
		{"current_date", axql.HighlightFunction},
		{"FROM", axql.HighlightKeyword},
		{"sessions", axql.HighlightEntity},
		{"WHERE", axql.HighlightKeyword},
		{"'alpha 界 𠮷'", axql.HighlightString},
		{"42.5", axql.HighlightNumber},
		{"true", axql.HighlightLiteral},
		{"/* block", axql.HighlightComment},
		{"still open", axql.HighlightComment},
	}
	for _, tc := range wantTokens {
		styled := view.ANSI(axqlHighlightStyle(tc.kind), tc.text)
		if !strings.Contains(raw, styled) {
			t.Fatalf("missing syntax highlight for %q (want %q) in rendered editor:\n%s", tc.text, styled, view.StripANSI(raw))
		}
	}

	// 2. Cached tokenization: 20 redraws + cursor/visual moves do not re-lex unchanged text.
	runsAfterFirst := p.axql.ed.hlRuns
	if runsAfterFirst != 1 {
		t.Fatalf("expected 1 highlight run after initial render, got %d", runsAfterFirst)
	}
	p.handle(ev{t: evEsc}) // VISUAL
	for range 20 {
		p.handle(ev{t: evRune, r: 'h'})
		_ = p.frameLines()
	}
	if p.axql.ed.hlRuns != 1 {
		t.Fatalf("redraws/cursor movement re-tokenized unchanged buffer: hlRuns=%d", p.axql.ed.hlRuns)
	}

	// 3. Precedence: caret > visual selection > error span > syntax highlighting.
	openInlineAXQL(p, "SELECT id FROM sessions WHERE live = true")
	// Put caret on 'S' of SELECT in INSERT mode -> caret inverse wins over keyword style.
	p.axql.ed.cursor = 0
	rawCaret := strings.Join(p.frameLines(), "\n")
	if !strings.Contains(rawCaret, view.ANSI("1;7", "S")) || !strings.Contains(rawCaret, view.ANSI(axqlHighlightStyle(axql.HighlightKeyword), "ELECT")) {
		t.Fatalf("caret precedence over keyword failed:\n%s", view.StripANSI(rawCaret))
	}

	// VISUAL selection across "SELECT": caret on 'T' is 1;7, 'S'..'C' are 7;35 (never keyword style).
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'v'})
	for range 5 {
		p.handle(ev{t: evRune, r: 'l'})
	}
	rawSel := strings.Join(p.frameLines(), "\n")
	assertVisualSelectionVisible(t, rawSel, "T", "SELEC")

	// Error span over "sessions" overrides entity highlight, while caret inside error span still wins.
	p.axql.ed.enterInsert()
	sessIdx := strings.Index(p.axql.ed.text, "sessions")
	p.axql.ed.errSpan = &axql.Span{Start: sessIdx, End: sessIdx + len("sessions")}
	p.axql.ed.cursor = sessIdx
	rawErr := strings.Join(p.frameLines(), "\n")
	if !strings.Contains(rawErr, view.ANSI("1;7", "s")) || !strings.Contains(rawErr, view.ANSI("4;31", "e")) {
		t.Fatalf("error/caret precedence over entity highlight failed:\n%s", view.StripANSI(rawErr))
	}

	// 4. Incomplete string + wrapped narrow width + wide runes stay within column bounds and preserve exact text.
	incomplete := "SELECT id FROM sessions WHERE name = 'unterminated 界 𠮷 value wrapping cleanly across lines"
	p.sc.cols, p.sc.rows = 44, 18
	openInlineAXQL(p, incomplete)
	frameWrap := p.frameLines()
	for i, ln := range frameWrap {
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("wrapped highlighted line %d width %d > %d: %q", i, w, p.sc.cols, view.StripANSI(ln))
		}
	}
	rawWrap := strings.Join(frameWrap, "\n")
	if !strings.Contains(rawWrap, view.ANSI(axqlHighlightStyle(axql.HighlightString), "'unterminated")) &&
		!strings.Contains(rawWrap, "\x1b[38;5;114m") && axqlColorsEnabled() {
		t.Fatalf("wrapped unterminated string lost highlight:\n%s", view.StripANSI(rawWrap))
	}

	// 5. Terminal sanitization: raw escape/C1/BiDi runes injected directly never leak raw escapes.
	p.sc.cols, p.sc.rows = 80, 24
	p.axql.ed.text = "SELECT '\x1b]52;c;evil\x07\u202e' FROM sessions"
	p.axql.ed.cursor = len(p.axql.ed.text)
	rawSan := strings.Join(p.frameLines(), "\n")
	if strings.Contains(rawSan, "\x1b]52;") || strings.Contains(rawSan, "\x07") || strings.Contains(rawSan, "\u202e") {
		t.Fatalf("unsafe terminal escape leaked through highlighted editor row")
	}

	// 6. NO_COLOR subprocess check: syntax highlight emits zero color SGR escapes and preserves caret/selection.
	if os.Getenv("AX_TEST_HL_NOCOLOR") == "1" {
		if axqlColorsEnabled() {
			t.Fatal("expected colors disabled under NO_COLOR=1")
		}
		openInlineAXQL(p, "SELECT COUNT(*) FROM sessions WHERE name = 'alpha' -- note")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'v'})
		p.handle(ev{t: evRune, r: 'h'})
		p.handle(ev{t: evRune, r: 'h'})
		noColorRaw := strings.Join(p.frameLines(), "\n")
		assertNoColorSGR(t, noColorRaw)
		if !strings.Contains(noColorRaw, "\x1b[1mSELECT\x1b[0m") || !strings.Contains(noColorRaw, "\x1b[7m") {
			t.Fatalf("NO_COLOR mode lost bold keyword or inverse selection:\n%s", view.StripANSI(noColorRaw))
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestAXQLEditorSyntaxHighlightingPrecedenceWrappingWideRunesAndNoColor$")
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "AX_TEST_HL_NOCOLOR=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("NO_COLOR subprocess check failed: %v\n%s", err, string(out))
	}
}

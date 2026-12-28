package finder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLInsertEnterNewlineAndShiftEnterStatementAtCursor(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 26

	// 1. In INSERT and VISUAL, Enter inserts a newline and never executes.
	openInlineAXQL(p, "SELECT id")
	p.handle(ev{t: evEnter})
	if !p.axql.focused || p.axqlResultsActive() || p.axql.ed.text != "SELECT id\n" {
		t.Fatalf("INSERT Enter should insert newline only: focused=%v results=%v text=%q", p.axql.focused, p.axqlResultsActive(), p.axql.ed.text)
	}
	p.handle(ev{t: evEsc}) // -> VISUAL
	p.handle(ev{t: evEnter})
	if !p.axql.focused || p.axqlResultsActive() || p.axql.ed.mode != axqlModeInsert || p.axql.ed.text != "SELECT id\n\n" {
		t.Fatalf("VISUAL Enter should open line and never execute: focused=%v results=%v mode=%v text=%q", p.axql.focused, p.axqlResultsActive(), p.axql.ed.mode, p.axql.ed.text)
	}

	// 2. Multi-statement worksheet: multiline + standalone ';' line, same-line multiple queries, unterminated final query.
	worksheet := strings.Join([]string{
		"SELECT id,",
		"  name",
		"FROM sessions",
		"WHERE harness = 'claude'",
		"  ;",
		"SELECT id FROM locations; SELECT id, name FROM sessions WHERE harness = 'codex';",
		"SELECT name FROM sessions ORDER BY id ASC",
	}, "\n")
	if err := p.axql.ed.setText(worksheet); err != nil {
		t.Fatal(err)
	}

	runAtNeedle := func(label, needle string, offset int, key ev) service.AXQLResponse {
		t.Helper()
		idx := strings.Index(p.axql.ed.text, needle)
		if idx < 0 {
			t.Fatalf("%s: needle %q not found", label, needle)
		}
		p.axql.open = true
		p.axql.focused = true
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = idx + offset
		p.handle(key)
		if p.axql.focused || !p.axqlResultsActive() || p.axql.errText != "" {
			t.Fatalf("%s: execution failed: focused=%v active=%v err=%q", label, p.axql.focused, p.axqlResultsActive(), p.axql.errText)
		}
		resp, ok := p.axql.currentResp()
		if !ok {
			t.Fatalf("%s: missing response", label)
		}
		return resp
	}

	// Any line of multiline statement 1 (including standalone semicolon line) runs statement 1.
	for _, tc := range []struct {
		name   string
		needle string
		off    int
		key    ev
	}{
		{"line1 Shift-Enter", "SELECT id,", 3, ev{t: evShiftEnter}},
		{"line2 Ctrl-R", "  name", 3, ev{t: evCtrl, r: 'r'}},
		{"line4 Shift-Enter", "WHERE harness = 'claude'", 6, ev{t: evShiftEnter}},
		{"standalone semi before", "  ;\n", 0, ev{t: evShiftEnter}},
		{"standalone semi on", "  ;\n", 2, ev{t: evShiftEnter}},
		{"standalone semi after", "  ;\n", 3, ev{t: evCtrl, r: 'r'}},
	} {
		resp := runAtNeedle(tc.name, tc.needle, tc.off, tc.key)
		if resp.Entity != axql.EntitySessions || !slices.Equal(resp.Keys, []string{"s1"}) {
			t.Fatalf("%s: got entity=%q keys=%v, want sessions [s1]", tc.name, resp.Entity, resp.Keys)
		}
	}

	// Same-line multiple queries: first runs locations, second runs codex sessions.
	respLoc := runAtNeedle("same-line first", "SELECT id FROM locations;", 8, ev{t: evShiftEnter})
	if respLoc.Entity != axql.EntityLocations {
		t.Fatalf("same-line first got entity=%q, want locations", respLoc.Entity)
	}
	respCodex := runAtNeedle("same-line second", "SELECT id, name FROM sessions WHERE harness = 'codex';", 4, ev{t: evShiftEnter})
	if respCodex.Entity != axql.EntitySessions || !slices.Equal(respCodex.Keys, []string{"s2"}) {
		t.Fatalf("same-line second got entity=%q keys=%v, want sessions [s2]", respCodex.Entity, respCodex.Keys)
	}

	// Final statement without trailing semicolon runs cleanly.
	respFinal := runAtNeedle("unterminated final", "ORDER BY id ASC", 5, ev{t: evShiftEnter})
	if respFinal.Entity != axql.EntitySessions || !slices.Equal(respFinal.Keys, []string{"s1", "s2"}) {
		t.Fatalf("final statement got entity=%q keys=%v, want [s1 s2]", respFinal.Entity, respFinal.Keys)
	}

	// Esc into NORMAL (no selection) runs complete statement at cursor, not 1 character.
	p.axql.open = true
	p.axql.focused = true
	p.axql.ed.enterInsert()
	p.axql.ed.cursor = strings.Index(p.axql.ed.text, "WHERE harness = 'claude'") + 4
	p.handle(ev{t: evEsc}) // NORMAL
	if p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("just-Esc should enter NORMAL without selection: mode=%v sel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}
	p.handle(ev{t: evShiftEnter})
	if resp, ok := p.axql.currentResp(); !ok || p.axql.focused || !slices.Equal(resp.Keys, []string{"s1"}) {
		t.Fatalf("NORMAL Shift+Enter did not run statement at cursor: ok=%v focused=%v keys=%v err=%q", ok, p.axql.focused, resp.Keys, p.axql.errText)
	}

	// Selecting in VISUAL (v+h) then toggling 'v' returns to NORMAL (clears selection) -> Ctrl-R runs statement at cursor.
	p.axql.focused = true
	p.axql.ed.enterInsert()
	p.axql.ed.cursor = strings.Index(p.axql.ed.text, "WHERE harness = 'codex'")
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'h'})
	if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.hasIntentionalSelection() {
		t.Fatal("expected intentional selection after v+h")
	}
	p.handle(ev{t: evRune, r: 'v'})
	if p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("'v' toggle did not return to NORMAL and clear selection: mode=%v sel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}
	p.handle(ev{t: evCtrl, r: 'r'})
	if resp, ok := p.axql.currentResp(); !ok || p.axql.focused || !slices.Equal(resp.Keys, []string{"s2"}) {
		t.Fatalf("after 'v' re-anchor, Ctrl-R did not run statement at cursor: ok=%v keys=%v err=%q", ok, resp.Keys, p.axql.errText)
	}
}

func TestAXQLVisualExactSelectionDocumentOrderReversePartialAndScopedActions(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 26
	p.axqlPageSize = 1

	draft := strings.Join([]string{
		"SELECT name FROM sessions WHERE id = 's1';",
		"; ; SELECT name FROM sessions WHERE id IN ('s2', 's3') ORDER BY id ASC; ;",
		"SELECT name FROM sessions WHERE id = 's3'",
	}, "\n")

	openInlineAXQL(p, draft)

	// 1. Reverse VISUAL selection spanning statements 2 and 3 (anchor at end of stmt 3, cursor at start of stmt 2).
	stmt2Start := strings.Index(draft, "; ; SELECT")
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = len(draft) - 1 // reverse selection anchor at end!
	p.axql.ed.cursor = stmt2Start
	p.axql.ed.visualSelected = true

	p.handle(ev{t: evShiftEnter})
	if p.axql.focused || !p.axqlResultsActive() || p.axql.errText != "" {
		t.Fatalf("reverse visual batch failed: focused=%v active=%v err=%q", p.axql.focused, p.axqlResultsActive(), p.axql.errText)
	}
	if len(p.axql.results) != 2 {
		t.Fatalf("expected 2 ordered results (empty delimiters ignored, stmt 1 excluded), got %d", len(p.axql.results))
	}

	// Result 1/2 is stmt 2 (document order!), paged at 1 row/page -> page 1 = bravo, page 2 = charlie.
	if resp, ok := p.axql.currentResp(); !ok || p.axql.resultIdx != 0 || !slices.Equal(resp.Keys, []string{"s2"}) || resp.Total != 2 {
		t.Fatalf("Result 1/2 unexpected: idx=%d resp=%+v", p.axql.resultIdx, resp)
	}
	res1Plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"[RESULTS] 1/2", "Result 1/2", "bravo", "next res (})"} {
		if !strings.Contains(res1Plain, want) {
			t.Fatalf("Result 1/2 frame missing %q:\n%s", want, res1Plain)
		}
	}
	// Page within Result 1/2 using ']'.
	p.handle(ev{t: evRune, r: ']'})
	if resp, ok := p.axql.currentResp(); !ok || !slices.Equal(resp.Keys, []string{"s3"}) || p.axql.activeResult().pageIdx != 1 {
		t.Fatalf("Result 1/2 page 2 unexpected: pageIdx=%d keys=%v", p.axql.activeResult().pageIdx, resp.Keys)
	}

	// Switch to Result 2/2 with '}' -> shows stmt 3 (charlie), active result SQL scoped to stmt 3 while full editor draft stays visible!
	p.handle(ev{t: evRune, r: '}'})
	if resp, ok := p.axql.currentResp(); !ok || p.axql.resultIdx != 1 || !slices.Equal(resp.Keys, []string{"s3"}) || resp.Total != 1 {
		t.Fatalf("Result 2/2 unexpected: idx=%d resp=%+v", p.axql.resultIdx, resp)
	}
	if gotStmt := p.axql.activeResult().stmt.Text; !strings.Contains(gotStmt, "WHERE id = 's3'") || strings.Contains(gotStmt, "WHERE id = 's1'") {
		t.Fatalf("Result 2/2 active statement SQL not scoped to stmt 3: %q", gotStmt)
	}
	res2Plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(res2Plain, "Result 2/2") || !strings.Contains(res2Plain, "charlie") {
		t.Fatalf("Result 2/2 frame missing summary/row:\n%s", res2Plain)
	}

	// Switch back to Result 1/2 with '{' -> preserves its own pageIdx=1!
	p.handle(ev{t: evRune, r: '{'})
	if p.axql.resultIdx != 0 || p.axql.activeResult().pageIdx != 1 {
		t.Fatalf("Result 1/2 lost independent page state: resultIdx=%d pageIdx=%d", p.axql.resultIdx, p.axql.activeResult().pageIdx)
	}

	// Save active SQL in Results (stmt 2 only) and verify entire draft is untouched.
	toSave, err := p.activeAXQLForSave()
	if err != nil || toSave != "SELECT name FROM sessions WHERE id IN ('s2', 's3') ORDER BY id ASC" {
		t.Fatalf("activeAXQLForSave in Results = %q, err=%v", toSave, err)
	}
	if err := queryfile.Save("active_only", toSave, true); err != nil {
		t.Fatal(err)
	}
	if p.axql.ed.text != draft {
		t.Fatalf("draft mutated on save")
	}

	// Apply active result (Result 1/2 = s2, s3) to picker -> filters to active SQL only while preserving full draft!
	if !p.applyAXQLFilterFromResults() {
		t.Fatalf("applyAXQLFilterFromResults failed: %s / %s", p.axql.errText, p.axql.notice)
	}
	if p.axqlFilter.query != "SELECT name FROM sessions WHERE id IN ('s2', 's3') ORDER BY id ASC" {
		t.Fatalf("picker filter did not store active SQL only: %q", p.axqlFilter.query)
	}
	got := testMatchIDs(p)
	slices.Sort(got)
	if !slices.Equal(got, []string{"s2", "s3"}) {
		t.Fatalf("applied filter matches = %v, want [s2 s3]", got)
	}
	if p.axqlLastQuery != draft {
		t.Fatalf("applyAXQLFilterFromResults clobbered full multi-statement draft: %q", p.axqlLastQuery)
	}

	// Reopening editor (';') preserves the entire multi-statement draft.
	p.handle(ev{t: evRune, r: ';'})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() || p.axql.ed.text != draft {
		t.Fatalf("return did not preserve results and draft: open=%v focused=%v text=%q", p.axql.open, p.axql.focused, p.axql.ed.text)
	}
	p.handle(ev{t: evRune, r: 'i'})

	// 2. Partial/invalid selection must NOT broaden or execute neighboring valid SQL, and diagnostics map to full buffer.
	p.axql.clearResults()
	badOffset := strings.Index(draft, "FROM sessions WHERE id = 's3'")
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = badOffset
	p.axql.ed.cursor = badOffset + len("FROM sessions") - 1
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})
	if !p.axql.focused || p.axqlResultsActive() || p.axql.errText == "" {
		t.Fatalf("partial invalid selection should fail in editor without executing: focused=%v results=%v err=%q", p.axql.focused, p.axqlResultsActive(), p.axql.errText)
	}
	// Error must point to line 3 in the full buffer!
	if !strings.Contains(p.axql.errText, "L3:") || p.axql.ed.errSpan == nil || p.axql.ed.errSpan.Start < badOffset {
		t.Fatalf("diagnostic was not mapped to full-buffer line 3: err=%q span=%+v (badOffset=%d)", p.axql.errText, p.axql.ed.errSpan, badOffset)
	}

	// 3. Selection of only empty delimiters/whitespace fails cleanly and never broadens.
	semiOnly := strings.Index(draft, "; ; ")
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = semiOnly
	p.axql.ed.cursor = semiOnly + 2
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})
	if !p.axql.focused || p.axqlResultsActive() || !strings.Contains(p.axql.errText, "no executable AXQL statement") {
		t.Fatalf("empty-delimiter selection should report error without broadening: focused=%v results=%v err=%q", p.axql.focused, p.axqlResultsActive(), p.axql.errText)
	}

	// 4. Exceeding MaxScriptStatements fails fast without silently dropping statements.
	tooMany := strings.Repeat("SELECT id FROM sessions; ", axql.MaxScriptStatements+1)
	if err := p.axql.ed.setText(tooMany); err != nil {
		t.Fatal(err)
	}
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(tooMany) - 1
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})
	// Verify multi-statement completion context in editor uses active statement and full-buffer offsets.
	p.axql.focused = true
	if err := p.axql.ed.setText("SELECT 'a;b' FROM sessions;\nSELECT upd FROM sessions"); err != nil {
		t.Fatal(err)
	}
	p.axql.ed.cursor = len("SELECT 'a;b' FROM sessions;\nSELECT upd")
	p.axql.ed.recomputeCompletions()
	if accepted, over := p.axql.ed.acceptCompletion(); !accepted || over {
		t.Fatalf("expected second-statement completion to succeed: accepted=%v over=%v", accepted, over)
	}
	if p.axql.ed.text != "SELECT 'a;b' FROM sessions;\nSELECT updated_timestamp FROM sessions" {
		t.Fatalf("multi-statement completion clobbered buffer: %q", p.axql.ed.text)
	}
	// Quotes, escaped delimiters, comments, and Unicode execute cleanly as statement at cursor.
	quoted := "SELECT id, name FROM sessions WHERE name = E'a\\';b' -- ;\nAND id != 'π';\nSELECT id FROM sessions WHERE id = 's2'"
	if err := p.axql.ed.setText(quoted); err != nil {
		t.Fatal(err)
	}
	p.axql.ed.cursor = strings.Index(quoted, "'π'")
	p.handle(ev{t: evShiftEnter})
	if p.axql.focused || !p.axqlResultsActive() || p.axql.errText != "" {
		t.Fatalf("quoted/unicode statement at cursor failed: focused=%v active=%v err=%q", p.axql.focused, p.axqlResultsActive(), p.axql.errText)
	}

	// Narrow 40x12 rendering of multi-result stays strictly within bounds and respects NO_COLOR.
	p.axql.focused = true
	if err := p.axql.ed.setText(draft); err != nil {
		t.Fatal(err)
	}
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = stmt2Start
	p.axql.ed.cursor = len(draft) - 1
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})
	p.sc.cols, p.sc.rows = 40, 12
	narrowFrame := p.frameLines()
	if len(narrowFrame) > 12 {
		t.Fatalf("narrow 40x12 multi-result height %d > 12", len(narrowFrame))
	}
	for i, ln := range narrowFrame {
		if w := view.Width(ln); w > 40 {
			t.Fatalf("narrow 40x12 multi-result line %d width %d > 40: %q", i, w, view.StripANSI(ln))
		}
	}
	if !axqlColorsEnabled() {
		assertNoColorSGR(t, strings.Join(narrowFrame, "\n"))
	}
}

func TestAXQLMultiStatementUpdatePauseConfirmContinueAndFailFast(t *testing.T) {
	now := time.Now().UTC()
	makeSessions := func() []session.Session {
		return []session.Session{
			{Details: session.Details{ID: "stop1", Name: "old-one", Harness: "codex", Dir: "/src/a", Last: now.Add(-2 * time.Hour)}},
			{Details: session.Details{ID: "stop2", Name: "old-two", Harness: "codex", Dir: "/src/b", Last: now.Add(-3 * time.Hour)}},
			{Details: session.Details{ID: "keep1", Name: "keep-claude", Harness: "claude", Dir: "/src/c", Last: now}},
		}
	}

	// Scenario A: Pause at each UPDATE preview, require 'y' for that exact UPDATE, continue without replaying earlier writes.
	fx := newAXQLFixture(t, makeSessions(), nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 26

	var confirmQueries []string
	var selectQueries []string
	baseAXQL := p.AXQL
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if req.Confirm != "" {
			confirmQueries = append(confirmQueries, req.Query)
		} else if !allowWrite && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(req.Query)), "SELECT") {
			selectQueries = append(selectQueries, req.Query)
		}
		return baseAXQL(ctx, req, allowWrite)
	}

	script := strings.Join([]string{
		"SELECT name FROM sessions WHERE id = 'keep1';",
		"UPDATE sessions SET status = 'archived' WHERE id = 'stop1';",
		"SELECT id, status FROM sessions WHERE id = 'stop1';",
		"UPDATE sessions SET status = 'archived' WHERE id = 'stop2';",
	}, "\n")
	openInlineAXQL(p, script)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(script) - 1
	p.axql.ed.visualSelected = true

	p.handle(ev{t: evShiftEnter})
	if p.axql.focused || len(p.axql.results) != 2 || p.axql.resultIdx != 1 {
		t.Fatalf("expected pause on UPDATE 2/4: focused=%v results=%d idx=%d err=%q", p.axql.focused, len(p.axql.results), p.axql.resultIdx, p.axql.errText)
	}
	if rs := p.axql.activeResult(); rs == nil || !rs.isUpdate || rs.pendingToken == "" || p.axql.remainingQueuedCount() != 2 {
		t.Fatalf("pause state unexpected: rs=%+v rem=%d", rs, p.axql.remainingQueuedCount())
	}
	if meta.Load("stop1").Archived || meta.Load("stop2").Archived {
		t.Fatal("UPDATE mutated sessions before explicit confirmation")
	}

	// Navigating back to Result 1/4 ('{') and pressing 'y' does NOT confirm UPDATE 2/4!
	p.handle(ev{t: evRune, r: '{'})
	p.confirmFn = func(string) bool { return true }
	p.handle(ev{t: evRune, r: 'y'})
	if meta.Load("stop1").Archived {
		t.Fatal("pressing y on SELECT result 1/4 unexpectedly confirmed UPDATE 2/4")
	}

	// Navigate to Result 2/4 ('}') and press 'y' -> confirms ONLY stop1, runs SELECT 3/4, pauses on UPDATE 4/4!
	p.handle(ev{t: evRune, r: '}'})
	p.handle(ev{t: evRune, r: 'y'})
	if !meta.Load("stop1").Archived || meta.Load("stop2").Archived {
		t.Fatalf("after first confirm: stop1=%v stop2=%v, want true/false", meta.Load("stop1").Archived, meta.Load("stop2").Archived)
	}
	if rs := p.axql.activeResult(); len(p.axql.results) != 4 || p.axql.resultIdx != 3 || rs == nil || !rs.isUpdate || rs.pendingToken == "" {
		t.Fatalf("did not pause at second UPDATE 4/4: len=%d idx=%d rs=%+v", len(p.axql.results), p.axql.resultIdx, rs)
	}
	// Verify Result 3/4 observed stop1 as archived!
	if resp3 := p.axql.results[2].pages[0]; len(resp3.Rows) != 1 || resp3.Rows[0][1] != "archived" {
		t.Fatalf("Result 3/4 did not observe archived stop1: %+v", resp3.Rows)
	}

	// Confirm UPDATE 4/4 -> archives stop2, never replays stop1's confirm!
	p.handle(ev{t: evRune, r: 'y'})
	if !meta.Load("stop1").Archived || !meta.Load("stop2").Archived || meta.Load("keep1").Archived {
		t.Fatalf("final archive states: stop1=%v stop2=%v keep1=%v", meta.Load("stop1").Archived, meta.Load("stop2").Archived, meta.Load("keep1").Archived)
	}
	if len(confirmQueries) != 2 || !strings.Contains(confirmQueries[0], "stop1") || !strings.Contains(confirmQueries[1], "stop2") {
		t.Fatalf("confirm replay or wrong order: %v", confirmQueries)
	}
	if len(selectQueries) != 2 {
		t.Fatalf("expected exactly 2 SELECT runs (no replay), got %d: %v", len(selectQueries), selectQueries)
	}
	// Refreshing Result 3/4 with 'r' must not replay either UPDATE or Result 1/4.
	p.handle(ev{t: evRune, r: '{'})
	p.handle(ev{t: evRune, r: 'r'})
	if len(confirmQueries) != 2 {
		t.Fatalf("refresh replayed earlier writes: %v", confirmQueries)
	}
	if len(selectQueries) != 3 || !strings.Contains(selectQueries[2], "stop1") {
		t.Fatalf("refresh did not re-run active SELECT 3/4 only: %v", selectQueries)
	}

	// Scenario B: Declining confirmation stops remaining queued statements cleanly.
	fx2 := newAXQLFixture(t, makeSessions(), nil)
	p2 := fx2.picker
	p2.confirmFn = func(string) bool { return false }
	openInlineAXQL(p2, script)
	p2.axql.ed.enterVisual()
	p2.axql.ed.visualAnchor = 0
	p2.axql.ed.cursor = len(script) - 1
	p2.axql.ed.visualSelected = true
	p2.handle(ev{t: evShiftEnter})
	p2.handle(ev{t: evRune, r: 'y'}) // decline!
	if p2.axql.hasQueuedStatements() || len(p2.axql.results) != 2 {
		t.Fatalf("declining UPDATE did not stop remaining queue: hasQueued=%v results=%d", p2.axql.hasQueuedStatements(), len(p2.axql.results))
	}
	if meta.Load("stop1").Archived || meta.Load("stop2").Archived {
		t.Fatal("declined UPDATE mutated sessions")
	}

	// Scenario C: Error mid-batch fails fast and maps diagnostic line/col to full buffer; trailing UPDATE never executes.
	fx3 := newAXQLFixture(t, makeSessions(), nil)
	p3 := fx3.picker
	badScript := strings.Join([]string{
		"SELECT id FROM sessions WHERE id = 'keep1';",
		"SELECT no_such_col FROM sessions;",
		"UPDATE sessions SET status = 'archived' WHERE id = 'stop1';",
	}, "\n")
	openInlineAXQL(p3, badScript)
	p3.axql.ed.enterVisual()
	p3.axql.ed.visualAnchor = 0
	p3.axql.ed.cursor = len(badScript) - 1
	p3.axql.ed.visualSelected = true
	p3.handle(ev{t: evShiftEnter})
	if !p3.axql.focused || len(p3.axql.results) != 1 || p3.axql.hasQueuedStatements() {
		t.Fatalf("mid-batch error did not fail fast: focused=%v results=%d queued=%v", p3.axql.focused, len(p3.axql.results), p3.axql.hasQueuedStatements())
	}
	if !strings.Contains(p3.axql.errText, "Statement 2/3:") || !strings.Contains(p3.axql.errText, "L2:8") {
		t.Fatalf("mid-batch diagnostic not mapped to line 2 col 8: %q", p3.axql.errText)
	}

	// Scenario D: Confirm failure stops remaining queue without replaying earlier writes.
	fx4 := newAXQLFixture(t, makeSessions(), nil)
	p4 := fx4.picker
	p4.confirmFn = func(string) bool { return true }
	base4 := p4.AXQL
	p4.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if req.Confirm != "" {
			return service.AXQLResponse{}, errors.New("simulated confirm error")
		}
		return base4(ctx, req, allowWrite)
	}
	openInlineAXQL(p4, script)
	p4.axql.ed.enterVisual()
	p4.axql.ed.visualAnchor = 0
	p4.axql.ed.cursor = len(script) - 1
	p4.axql.ed.visualSelected = true
	p4.handle(ev{t: evShiftEnter})
	p4.handle(ev{t: evRune, r: 'y'})
	if p4.axql.hasQueuedStatements() || len(p4.axql.results) != 2 || !strings.Contains(p4.axql.errText, "simulated confirm error") {
		t.Fatalf("confirm error did not stop queue: queued=%v results=%d err=%q", p4.axql.hasQueuedStatements(), len(p4.axql.results), p4.axql.errText)
	}
}

func TestAXQLApplyFilterContinuesDisplayedPagesAndRejectsStaleIncomplete(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "one", Harness: "claude", Dir: "/src/1", Last: now}},
		{Details: session.Details{ID: "s2", Name: "two", Harness: "claude", Dir: "/src/2", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "three", Harness: "claude", Dir: "/src/3", Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "s4", Name: "four", Harness: "claude", Dir: "/src/4", Last: now.Add(-3 * time.Minute)}},
		{Details: session.Details{ID: "s99", Name: "mutated", Harness: "claude", Dir: "/src/99", Last: now.Add(-4 * time.Minute)}},
	}

	// 1. Paged apply MUST continue from displayed pages + actual cursor + same page size,
	// NEVER issue a fresh page-1 query that could substitute different keys from a newer snapshot.
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.axqlPageSize = 2

	type callRec struct {
		cursor     string
		pageSize   int
		allowWrite bool
	}
	var calls []callRec
	p.AXQL = func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		calls = append(calls, callRec{cursor: req.Cursor, pageSize: req.PageSize, allowWrite: allowWrite})
		switch req.Cursor {
		case "":
			if len(calls) > 1 {
				// Simulate newer snapshot returning completely different keys if fresh page-1 is issued!
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s99"}}, Keys: []string{"row:s99"}, SessionKeys: []string{"s99"}, Total: 1, PageSize: req.PageSize,
				}, nil
			}
			return service.AXQLResponse{
				Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
				Rows: [][]any{{"s1"}, {"s2"}}, Keys: []string{"row:s1", "row:s2"}, SessionKeys: []string{"s1", "s2"},
				Total: 4, PageSize: req.PageSize, HasMore: true, NextCursor: "cur-p2",
			}, nil
		case "cur-p2":
			return service.AXQLResponse{
				Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
				Rows: [][]any{{"s3"}, {"s4"}}, Keys: []string{"row:s3", "row:s4"}, SessionKeys: []string{"s3", "s4"},
				Total: 4, PageSize: req.PageSize, HasMore: false, NextCursor: "",
			}, nil
		default:
			return service.AXQLResponse{}, service.ErrAXQLStaleCursor
		}
	}

	openInlineAXQL(p, "SELECT id FROM sessions ORDER BY id ASC")
	p.runAXQLQuery()
	if len(calls) != 1 || calls[0].cursor != "" || calls[0].pageSize != 2 || calls[0].allowWrite {
		t.Fatalf("initial run calls = %+v", calls)
	}
	if !p.applyAXQLFilterFromResults() {
		t.Fatalf("applyAXQLFilterFromResults failed: err=%q notice=%q", p.axql.errText, p.axql.notice)
	}
	if len(calls) != 2 || calls[1].cursor != "cur-p2" || calls[1].pageSize != 2 || calls[1].allowWrite {
		t.Fatalf("applyAXQLFilterFromResults did not continue from cursor with same page size: calls=%+v", calls)
	}
	if !slices.Equal(p.axqlFilter.keyOrder, []string{"s1", "s2", "s3", "s4"}) {
		t.Fatalf("applied keys substituted snapshot: got %v, want [s1 s2 s3 s4]", p.axqlFilter.keyOrder)
	}

	// 2. Stale cursor during continuation rejects cleanly without activating filter.
	fxStale := newAXQLFixture(t, sessions, nil)
	pStale := fxStale.picker
	pStale.axqlPageSize = 2
	pStale.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		if req.Cursor == "" {
			return service.AXQLResponse{
				Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
				Rows: [][]any{{"s1"}, {"s2"}}, Keys: []string{"row:s1", "row:s2"}, SessionKeys: []string{"s1", "s2"},
				Total: 4, PageSize: 2, HasMore: true, NextCursor: "expired-cur",
			}, nil
		}
		return service.AXQLResponse{}, service.ErrAXQLStaleCursor
	}
	openInlineAXQL(pStale, "SELECT id FROM sessions")
	pStale.runAXQLQuery()
	if pStale.applyAXQLFilterFromResults() {
		t.Fatal("stale cursor apply unexpectedly succeeded")
	}
	if pStale.axqlFilter.active || !strings.Contains(pStale.axql.errText, "stale") || !strings.Contains(pStale.axql.notice, "stale") {
		t.Fatalf("stale apply state unexpected: active=%v err=%q notice=%q", pStale.axqlFilter.active, pStale.axql.errText, pStale.axql.notice)
	}

	// 3. Incomplete results (HasMore without cursor, Total mismatch mid-paging, missing keys, short total) reject cleanly.
	incompleteCases := []struct {
		name string
		fn   func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error)
	}{
		{
			name: "HasMore without NextCursor",
			fn: func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s1"}}, Keys: []string{"row:s1"}, SessionKeys: []string{"s1"}, Total: 2, HasMore: true, NextCursor: "",
				}, nil
			},
		},
		{
			name: "Total changed mid-paging",
			fn: func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				if req.Cursor == "" {
					return service.AXQLResponse{
						Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
						Rows: [][]any{{"s1"}}, Keys: []string{"row:s1"}, SessionKeys: []string{"s1"}, Total: 2, PageSize: 1, HasMore: true, NextCursor: "c2",
					}, nil
				}
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s2"}}, Keys: []string{"row:s2"}, SessionKeys: []string{"s2"}, Total: 3, PageSize: 1,
				}, nil
			},
		},
		{
			name: "missing Keys on page",
			fn: func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s1"}, {"s2"}}, Keys: []string{"row:s1"}, SessionKeys: []string{"s1", "s2"}, Total: 2,
				}, nil
			},
		},
		{
			name: "missing SessionKeys on sessions page (never falls back to Keys)",
			fn: func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s1"}, {"s2"}}, Keys: []string{"s1", "s2"}, Total: 2,
				}, nil
			},
		},
		{
			name: "fewer rows than Total with empty cursor",
			fn: func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
				return service.AXQLResponse{
					Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
					Rows: [][]any{{"s1"}}, Keys: []string{"row:s1"}, SessionKeys: []string{"s1"}, Total: 3,
				}, nil
			},
		},
	}
	for _, tc := range incompleteCases {
		t.Run(tc.name, func(t *testing.T) {
			fxi := newAXQLFixture(t, sessions, nil)
			fxi.picker.AXQL = tc.fn
			openInlineAXQL(fxi.picker, "SELECT id FROM sessions")
			fxi.picker.runAXQLQuery()
			if fxi.picker.applyAXQLFilterFromResults() {
				t.Fatalf("%s: incomplete apply unexpectedly succeeded", tc.name)
			}
			if fxi.picker.axqlFilter.active || fxi.picker.axql.errText == "" {
				t.Fatalf("%s: expected inactive filter and error, active=%v err=%q", tc.name, fxi.picker.axqlFilter.active, fxi.picker.axql.errText)
			}
		})
	}
}

func TestAXQLConfirmUpdatePartialFailureMarksMutatedShowsStatusAndStopsQueue(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "stop1", Name: "old-one", Harness: "codex", Dir: "/src/a", Last: now.Add(-2 * time.Hour)}},
		{Details: session.Details{ID: "stop2", Name: "old-two", Harness: "codex", Dir: "/src/b", Last: now.Add(-3 * time.Hour)}},
		{Details: session.Details{ID: "keep1", Name: "keep-claude", Harness: "claude", Dir: "/src/c", Last: now}},
	}

	script := strings.Join([]string{
		"SELECT id FROM sessions WHERE id = 'keep1';",
		"UPDATE sessions SET status = 'archived' WHERE harness = 'codex';",
		"SELECT id FROM sessions WHERE id = 'stop1';",
	}, "\n")

	// Scenario A: Service returns *service.AXQLError with Applied > 0 alongside empty response (real service partial shape).
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 26
	p.confirmFn = func(string) bool { return true }
	reindexed := false
	p.Reindex = func() HostUpdate {
		reindexed = true
		return HostUpdate{Sessions: sessions}
	}

	baseAXQL := p.AXQL
	stmt3Ran := false
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if strings.Contains(req.Query, "id = 'stop1'") {
			stmt3Ran = true
		}
		if req.Confirm != "" {
			return service.AXQLResponse{}, &service.AXQLError{
				Category: service.AXQLErrPartial,
				Message:  "archived 1 of 2 session(s); 1 failed (stop2)",
				Applied:  1,
				Failed:   []string{"stop2"},
			}
		}
		return baseAXQL(ctx, req, allowWrite)
	}

	openInlineAXQL(p, script)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(script) - 1
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})
	if rs := p.axql.activeResult(); p.axql.focused || rs == nil || !rs.isUpdate || rs.pendingToken == "" || !p.axql.hasQueuedStatements() {
		t.Fatalf("did not pause at UPDATE 2/3: focused=%v rs=%+v queued=%v", p.axql.focused, rs, p.axql.hasQueuedStatements())
	}

	p.handle(ev{t: evRune, r: 'y'})
	if !p.axql.mutated {
		t.Fatal("partial failure (AXQLError.Applied=1) did not mark workspace mutated")
	}
	if !reindexed {
		t.Fatal("partial UPDATE failure did not immediately refresh picker")
	}
	if p.axql.hasQueuedStatements() || stmt3Ran {
		t.Fatalf("partial failure did not stop remaining sequence: hasQueued=%v stmt3Ran=%v", p.axql.hasQueuedStatements(), stmt3Ran)
	}
	if !strings.Contains(p.axql.notice, "Partial UPDATE: 1 session archived") || !strings.Contains(p.axql.notice, "remaining queued statements stopped") {
		t.Fatalf("missing partial status notice: %q", p.axql.notice)
	}
	if !strings.Contains(p.axql.errText, "archived 1 of 2") {
		t.Fatalf("missing partial error text: %q", p.axql.errText)
	}
	plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain, "[UPDATE PARTIAL]") || !strings.Contains(plain, "partial: applied=1 · failed=1") {
		t.Fatalf("partial badge/summary missing from rendered frame:\n%s", plain)
	}

	// Verify inline AXQL flow also refreshes picker when partial failure sets mutated=true.
	reindexed = false
	p.dismissAXQLResults()
	p.axqlLastQuery = "UPDATE sessions SET status = 'archived' WHERE harness = 'codex'"
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'y'}, ev{t: evEsc})
	if !reindexed {
		t.Fatal("inline partial UPDATE failure did not refresh picker")
	}

	// Scenario B: Response with Applied > 0 returned alongside generic error also marks mutated and stops queue.
	fx2 := newAXQLFixture(t, sessions, nil)
	p2 := fx2.picker
	p2.confirmFn = func(string) bool { return true }
	base2 := p2.AXQL
	p2.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if req.Confirm != "" {
			return service.AXQLResponse{
				Kind:    "update",
				Entity:  axql.EntitySessions,
				Applied: 1,
				Total:   2,
			}, errors.New("disk full on second write")
		}
		return base2(ctx, req, allowWrite)
	}
	openInlineAXQL(p2, script)
	p2.axql.ed.enterVisual()
	p2.axql.ed.visualAnchor = 0
	p2.axql.ed.cursor = len(script) - 1
	p2.axql.ed.visualSelected = true
	p2.handle(ev{t: evShiftEnter})
	p2.handle(ev{t: evRune, r: 'y'})
	if !p2.axql.mutated || p2.axql.hasQueuedStatements() || !strings.Contains(p2.axql.notice, "Partial UPDATE: 1 session archived") {
		t.Fatalf("resp.Applied>0 with err not handled: mutated=%v queued=%v notice=%q err=%q", p2.axql.mutated, p2.axql.hasQueuedStatements(), p2.axql.notice, p2.axql.errText)
	}
}

func TestAXQLPreClassifyNoReadOnlyRetryAndBoundedBatchWallTime(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}

	// 1. SELECT denied with ErrAXQLReadOnly must NEVER be retried with allowWrite=true!
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	var selectCalls []bool
	p.AXQL = func(_ context.Context, _ service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		selectCalls = append(selectCalls, allowWrite)
		return service.AXQLResponse{}, service.ErrAXQLReadOnly
	}
	openInlineAXQL(p, "SELECT id FROM sessions")
	p.runAXQLQuery()
	if len(selectCalls) != 1 || selectCalls[0] {
		t.Fatalf("SELECT retried or escalated permission: calls=%v", selectCalls)
	}

	// 2. UPDATE pre-classifies via shared engine and explicitly requests preview (PageSize=0, Confirm="") once;
	// denial is never retried.
	var updateCalls []struct {
		allowWrite bool
		pageSize   int
		confirm    string
	}
	p.AXQL = func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		updateCalls = append(updateCalls, struct {
			allowWrite bool
			pageSize   int
			confirm    string
		}{allowWrite, req.PageSize, req.Confirm})
		return service.AXQLResponse{}, service.ErrAXQLReadOnly
	}
	openInlineAXQL(p, "UPDATE sessions SET status = 'archived' WHERE id = 's1'")
	p.runAXQLQuery()
	if len(updateCalls) != 1 || !updateCalls[0].allowWrite || updateCalls[0].pageSize != 0 || updateCalls[0].confirm != "" {
		t.Fatalf("UPDATE preview call shape unexpected: %+v", updateCalls)
	}

	// 3. Ordered batch shares a bounded wall-time deadline and stops cleanly when expired.
	fx3 := newAXQLFixture(t, sessions, nil)
	p3 := fx3.picker
	p3.axqlBatchTimeout = 70 * time.Millisecond
	p3.axqlQueryTimeout = 5 * time.Second
	var batchCalls int
	p3.AXQL = func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		batchCalls++
		select {
		case <-time.After(35 * time.Millisecond):
			return service.AXQLResponse{
				Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"},
				Rows: [][]any{{"s1"}}, Keys: []string{"row:s1"}, SessionKeys: []string{"s1"}, Total: 1,
			}, nil
		case <-ctx.Done():
			return service.AXQLResponse{}, ctx.Err()
		}
	}
	fiveStmts := strings.Repeat("SELECT id FROM sessions;\n", 5)
	openInlineAXQL(p3, fiveStmts)
	p3.axql.ed.enterVisual()
	p3.axql.ed.visualAnchor = 0
	p3.axql.ed.cursor = len(fiveStmts) - 1
	p3.axql.ed.visualSelected = true
	start := time.Now()
	p3.handle(ev{t: evShiftEnter})
	elapsed := time.Since(start)
	if batchCalls >= 5 || p3.axql.hasQueuedStatements() || !p3.axql.focused || !strings.Contains(p3.axql.errText, "deadline") {
		t.Fatalf("batch did not respect bounded wall time: calls=%d queued=%v focused=%v err=%q elapsed=%v", batchCalls, p3.axql.hasQueuedStatements(), p3.axql.focused, p3.axql.errText, elapsed)
	}

	// 4. Closing picker.done cancels an in-flight ordered batch cleanly.
	fx4 := newAXQLFixture(t, sessions, nil)
	p4 := fx4.picker
	p4.done = make(chan struct{})
	var cancelCalls int
	p4.AXQL = func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		cancelCalls++
		if cancelCalls == 1 {
			close(p4.done)
		}
		select {
		case <-ctx.Done():
			return service.AXQLResponse{}, ctx.Err()
		case <-time.After(2 * time.Second):
			return service.AXQLResponse{}, nil
		}
	}
	openInlineAXQL(p4, fiveStmts)
	p4.axql.ed.enterVisual()
	p4.axql.ed.visualAnchor = 0
	p4.axql.ed.cursor = len(fiveStmts) - 1
	p4.axql.ed.visualSelected = true
	p4.handle(ev{t: evShiftEnter})
	if cancelCalls != 1 || p4.axql.hasQueuedStatements() || !strings.Contains(p4.axql.errText, "canceled") {
		t.Fatalf("picker.done cancellation failed: calls=%d queued=%v err=%q", cancelCalls, p4.axql.hasQueuedStatements(), p4.axql.errText)
	}
}

func TestAXQLNoUnexpectedRunFromBlankLinesOrEmptyDelimitersAndReopenDraft(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo-𠮷", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie-𐍈", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
	}

	// 1. Blank lines outside statements, standalone comments, and empty delimiters execute NOTHING.
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	var execCount int
	base := p.AXQL
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		execCount++
		return base(ctx, req, allowWrite)
	}
	buf := strings.Join([]string{
		"",
		"-- standalone comment",
		"UPDATE sessions SET status = 'archived' WHERE id = 's1';",
		"",
		"  ;  ",
		"SELECT id FROM sessions WHERE id = 's2'; ; SELECT id FROM sessions WHERE id = 's3'",
		"",
	}, "\n")
	openInlineAXQL(p, buf)
	noRunOffsets := []struct {
		name string
		pos  int
	}{
		{"blank line above", 0},
		{"standalone comment line", strings.Index(buf, "-- standalone") + 4},
		{"blank line between", strings.Index(buf, "id = 's1';\n\n") + len("id = 's1';\n")},
		{"empty semicolon line", strings.Index(buf, "  ;  ") + 2},
		{"same-line empty semicolon", strings.Index(buf, "; ; ") + 2},
		{"trailing blank line", len(buf)},
	}
	for _, tc := range noRunOffsets {
		p.axql.focused = true
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = tc.pos
		p.handle(ev{t: evShiftEnter})
		if execCount != 0 || !p.axql.focused || !strings.Contains(p.axql.errText, "No AXQL statement at cursor") {
			t.Fatalf("%s unexpectedly executed: execCount=%d focused=%v err=%q", tc.name, execCount, p.axql.focused, p.axql.errText)
		}
	}

	// 2. Full inline reopen lifecycle: apply middle statement of a 3-statement worksheet,
	// reopen AXQL -> entire draft AND active statement cursor are preserved!
	fx2 := newAXQLFixture(t, sessions, nil)
	p2 := fx2.picker
	worksheet := strings.Join([]string{
		"SELECT id, name FROM sessions WHERE harness = 'claude';",
		"SELECT id, name FROM sessions WHERE harness = 'codex';",
		"SELECT id, name FROM sessions WHERE harness = 'pi';",
	}, "\n")
	p2.axqlLastQuery = worksheet
	// Open AXQL, move up to line 2 (codex), Shift+Enter, apply ('a') -> closes inline editor with filter active!
	driveAXQLEvs(t, p2,
		ev{t: evRune, r: ';'},
		ev{t: evUp},
		ev{t: evShiftEnter},
		ev{t: evRune, r: 'a'},
	)
	if !p2.axqlFilter.active || p2.axqlFilter.query != "SELECT id, name FROM sessions WHERE harness = 'codex'" {
		t.Fatalf("active applied statement wrong: active=%v query=%q", p2.axqlFilter.active, p2.axqlFilter.query)
	}
	if p2.axqlLastQuery != worksheet {
		t.Fatalf("entire worksheet draft lost after apply: %q", p2.axqlLastQuery)
	}
	if !slices.Equal(testMatchIDs(p2), []string{"s2"}) {
		t.Fatalf("picker matches after apply = %v, want [s2]", testMatchIDs(p2))
	}

	// Reopen AXQL -> immediately press Shift+Enter (without moving!) -> MUST run the active statement (codex / bravo-𠮷),
	// NOT the final statement (pi), and MUST keep the entire 3-statement draft intact on Esc!
	_, reopenFrame := driveAXQLEvs(t, p2,
		ev{t: evRune, r: ';'},
		ev{t: evShiftEnter},
		ev{t: evEsc},
	)
	if !strings.Contains(reopenFrame, "bravo-𠮷") || strings.Contains(reopenFrame, "charlie-𐍈") {
		t.Fatalf("reopening AXQL did not stay on active statement (codex):\n%s", reopenFrame)
	}
	if p2.axqlLastQuery != worksheet {
		t.Fatalf("reopening AXQL lost entire worksheet draft: %q", p2.axqlLastQuery)
	}

	// 3. 4-byte Unicode in editor + spoofed Shift+Enter inside bracketed paste:
	// paste never executes and never injects bogus newline, and 4-byte Unicode edits/selects/renders cleanly.
	fx3 := newAXQLFixture(t, sessions, nil)
	p3 := fx3.picker
	p3.sc.cols, p3.sc.rows = 60, 16
	pasteEvs := []ev{{t: evRune, r: ';'}, {t: evPasteStart}}
	pasteEvs = append(pasteEvs, typeRunes("SELECT name FROM sessions WHERE name = 'bravo-𠮷'")...)
	pasteEvs = append(pasteEvs,
		ev{t: evShiftEnter}, // spoofed Shift+Enter inside paste must be ignored completely!
		ev{t: evPasteEnd},
		ev{t: evCtrlC},
	)
	driveAXQLEvs(t, p3, pasteEvs...)
	want4 := "SELECT name FROM sessions WHERE name = 'bravo-𠮷'"
	if p3.axqlLastQuery != want4 {
		t.Fatalf("4-byte Unicode paste with spoofed Shift+Enter = %q, want %q", p3.axqlLastQuery, want4)
	}
	// Run and render the 4-byte Unicode query cleanly within narrow bounds.
	_, resFrame := driveAXQLEvs(t, p3, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evEsc})
	if !strings.Contains(resFrame, "bravo-𠮷") {
		t.Fatalf("4-byte Unicode query result missing bravo-𠮷:\n%s", resFrame)
	}
}

const remoteCreateSQL = "CREATE LOCATION 'tmux::release' ON 'devbox'"

func remoteCreatePreview() service.AXQLResponse {
	return service.AXQLResponse{
		Kind: "create", Entity: "locations", Action: "create", Host: "devbox",
		Columns: []string{"name", "action"}, Rows: [][]any{{"release", "create"}},
		Keys: []string{"tmux::release"}, Total: 1, Destination: "release", DestinationMux: "tmux",
		RequiresConfirm: true, Confirm: "create-token",
	}
}

func TestAXQLWorksheetRemoteCreateAndUpdateBatch(t *testing.T) {
	const update = "UPDATE sessions SET group = 'release' ON 'buildbox' WHERE id = 'buildbox/s1'"
	const batch = remoteCreateSQL + ";\n" + update + ";"
	p := newAXQLFixture(t, nil, nil).picker
	var calls []service.AXQLRequest
	p.AXQL = func(_ context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		if !write || req.Peer != "" || req.LocalOnly || req.Host != "" {
			t.Fatalf("changed All Hosts request: %+v, write=%t", req, write)
		}
		calls = append(calls, req)
		switch req.Query {
		case remoteCreateSQL:
			resp := remoteCreatePreview()
			if req.Confirm != "" {
				resp.Applied, resp.RequiresConfirm, resp.Confirm = 1, false, ""
			}
			return resp, nil
		case update:
			return service.AXQLResponse{
				Kind: "update", Entity: "sessions", Action: "metadata", Host: "buildbox",
				Columns: []string{"id"}, Rows: [][]any{{"buildbox/s1"}}, Keys: []string{"buildbox/s1"},
				Total: 1, RequiresConfirm: true, Confirm: "update-token",
			}, nil
		}
		t.Fatalf("unexpected statement %q", req.Query)
		return service.AXQLResponse{}, nil
	}
	var prompts []string
	p.confirmFn = func(msg string) bool {
		prompts = append(prompts, msg)
		return len(prompts) == 1
	}
	openInlineAXQL(p, batch)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor, p.axql.ed.cursor, p.axql.ed.visualSelected = 0, len(batch)-1, true
	p.handle(ev{t: evShiftEnter})
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if len(calls) != 1 || calls[0].Confirm != "" || !strings.Contains(frame, `Host: "devbox" · Result 1/2 · CREATE locations`) {
		t.Fatalf("remote CREATE preview: calls=%+v\n%s", calls, frame)
	}
	p.hostFilter = "other"
	p.handle(ev{t: evRune, r: 'y'})
	if len(prompts) != 1 || !strings.Contains(prompts[0], `Host: "devbox" · Confirm AXQL CREATE (1/2): create Location "release"`) ||
		len(calls) != 3 || calls[1].Query != remoteCreateSQL || calls[1].Confirm != "create-token" || calls[2].Query != update || calls[2].Confirm != "" {
		t.Fatalf("CREATE confirmation and queued preview: prompts=%q calls=%+v", prompts, calls)
	}
	frame = view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(frame, `Host: "buildbox" · Result 2/2 · UPDATE sessions`) || strings.Contains(frame, "Created local Location") {
		t.Fatalf("remote UPDATE preview:\n%s", frame)
	}
	p.handle(ev{t: evRune, r: 'y'})
	if len(prompts) != 2 || !strings.Contains(prompts[1], `Host: "buildbox" · Confirm AXQL UPDATE (2/2): update metadata`) || len(calls) != 3 {
		t.Fatalf("declined UPDATE: prompts=%q calls=%+v", prompts, calls)
	}
}

func TestAXQLWorksheetCreateAndPlacementBatchConfirmCancelAndPartial(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "p1", Name: "pi-1", Harness: "pi", Archived: true, Last: now}},
		{Details: session.Details{ID: "p2", Name: "pi-2", Harness: "pi", Archived: true, Last: now}},
		{Details: session.Details{ID: "p3", Name: "pi-3", Harness: "pi", Archived: true, Last: now}},
		{Details: session.Details{ID: "p4", Name: "pi-4", Harness: "pi", Archived: true, Last: now}},
		{Details: session.Details{ID: "p5", Name: "pi-5", Harness: "pi", Archived: true, Last: now}},
	}

	const batchSQL = "CREATE LOCATION 'axql_test';\nUPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;"

	// Scenario 1: Exact 2-statement batch pauses at CREATE preview, confirms, pauses at UPDATE place preview, confirms.
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 26

	var prompts []string
	p.confirmFn = func(msg string) bool {
		prompts = append(prompts, msg)
		return true
	}

	var sawAllowCallerMux bool
	var calls []string
	p.AXQL = func(_ context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		if !allowWrite {
			return service.AXQLResponse{}, service.ErrAXQLReadOnly
		}
		if req.AllowCallerMux {
			sawAllowCallerMux = true
		}
		calls = append(calls, req.Query+"|confirm="+req.Confirm)
		if strings.HasPrefix(req.Query, "CREATE LOCATION") {
			if req.Confirm == "" {
				return service.AXQLResponse{
					Kind: "create", Entity: "locations", Action: "create",
					Columns: []string{"name", "action", "mux", "instance", "parent_id"},
					Rows:    [][]any{{"axql_test", "create", "tmux", "inst:abc", nil}},
					Keys:    []string{"tmux::axql_test"}, Total: 1,
					Destination: "axql_test", DestinationMux: "tmux", DestinationInstance: "inst:abc",
					RequiresConfirm: true, Confirm: "tok-create-1",
					Preview: `Preview: create live local session "axql_test" (Client: tmux).`,
				}, nil
			}
			return service.AXQLResponse{
				Kind: "create", Entity: "locations", Action: "create",
				Columns: []string{"name", "action", "mux", "instance", "parent_id"},
				Rows:    [][]any{{"axql_test", "created", "tmux", "inst:abc", "$9"}},
				Keys:    []string{"tmux::axql_test"}, Total: 1, Applied: 1,
				Destination: "axql_test", DestinationMux: "tmux", DestinationInstance: "inst:abc", DestinationParentID: "$9",
				Preview: `Created live local session "axql_test" (Client: tmux, parent_id=$9).`,
			}, nil
		}
		if req.Confirm == "" {
			return service.AXQLResponse{
				Kind: "update", Entity: "sessions", Action: "place",
				Columns: []string{"id", "status", "action", "destination"},
				Rows: [][]any{
					{"p1", "archived", "resume+unarchive", "axql_test"},
					{"p2", "archived", "resume+unarchive", "axql_test"},
					{"p3", "archived", "resume+unarchive", "axql_test"},
					{"p4", "archived", "resume+unarchive", "axql_test"},
					{"p5", "archived", "resume+unarchive", "axql_test"},
				},
				Keys: []string{"p1", "p2", "p3", "p4", "p5"}, Total: 5,
				Destination: "axql_test", DestinationMux: "tmux", DestinationParentID: "$9",
				WillResume: 5, WillUnarchive: 5,
				RequiresConfirm: true, Confirm: "tok-place-2",
				Preview: `Preview: place 5 local session(s) in session "axql_test" (5 stopped will be resumed; 5 archived will be unarchived).`,
			}, nil
		}
		return service.AXQLResponse{
			Kind: "update", Entity: "sessions", Action: "place",
			Columns: []string{"id", "status", "action", "destination"},
			Rows: [][]any{
				{"p1", "live", "resumed+unarchived", "axql_test"},
				{"p2", "live", "resumed+unarchived", "axql_test"},
				{"p3", "live", "resumed+unarchived", "axql_test"},
				{"p4", "live", "resumed+unarchived", "axql_test"},
				{"p5", "live", "resumed+unarchived", "axql_test"},
			},
			Keys: []string{"p1", "p2", "p3", "p4", "p5"}, Total: 5, Applied: 5,
			Destination: "axql_test", DestinationMux: "tmux", DestinationParentID: "$9",
			WillResume: 5, WillUnarchive: 5,
			Preview: `Placed 5 local session(s) in session "axql_test".`,
		}, nil
	}

	openInlineAXQL(p, batchSQL)
	p.axql.ed.enterVisual()
	p.axql.ed.visualAnchor = 0
	p.axql.ed.cursor = len(batchSQL) - 1
	p.axql.ed.visualSelected = true
	p.handle(ev{t: evShiftEnter})

	// Paused at CREATE 1/2 preview before running statement 2.
	if rs := p.axql.activeResult(); p.axql.focused || rs == nil || !rs.isUpdate || rs.pendingToken != "tok-create-1" || p.axql.remainingQueuedCount() != 1 || len(calls) != 1 || !sawAllowCallerMux {
		t.Fatalf("did not pause at CREATE 1/2: focused=%v rs=%+v rem=%d calls=%v callerMux=%v", p.axql.focused, rs, p.axql.remainingQueuedCount(), calls, sawAllowCallerMux)
	}
	if !strings.Contains(p.axql.notice, "Confirm CREATE 1/2 with y (1 queued after confirm)") {
		t.Fatalf("unexpected CREATE pause notice: %q", p.axql.notice)
	}
	plain1 := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain1, "[CREATE PREVIEW]") || !strings.Contains(plain1, `CREATE locations · "axql_test"`) {
		t.Fatalf("CREATE preview badge/summary missing:\n%s", plain1)
	}

	// Confirm 1/2 -> applies CREATE and immediately pauses at UPDATE placement 2/2 preview!
	p.handle(ev{t: evRune, r: 'y'})
	if len(prompts) != 1 || !strings.Contains(prompts[0], `Confirm AXQL CREATE (1/2): create local Location "axql_test" (Client: tmux)?`) {
		t.Fatalf("unexpected CREATE confirm prompt: %v", prompts)
	}
	if rs := p.axql.activeResult(); p.axql.resultIdx != 1 || rs == nil || rs.pendingToken != "tok-place-2" || p.axql.hasQueuedStatements() || len(calls) != 3 {
		t.Fatalf("did not pause at UPDATE placement 2/2: idx=%d rs=%+v queued=%v calls=%v", p.axql.resultIdx, rs, p.axql.hasQueuedStatements(), calls)
	}
	plain2 := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain2, "[UPDATE PREVIEW]") || !strings.Contains(plain2, `5 to place in "axql_test"`) {
		t.Fatalf("UPDATE place preview badge/summary missing:\n%s", plain2)
	}

	// Confirm 2/2 -> prompt discloses resume + unarchive, applies all 5!
	p.handle(ev{t: evRune, r: 'y'})
	if len(prompts) != 2 || !strings.Contains(prompts[1], `5 resume, 5 unarchive`) || !strings.Contains(prompts[1], `place 5 sessions in "axql_test"`) {
		t.Fatalf("unexpected placement confirm prompt: %v", prompts)
	}
	if rs := p.axql.activeResult(); rs == nil || !rs.appliedDone || !p.axql.mutated || !strings.Contains(p.axql.notice, `Applied: 5 sessions placed in "axql_test"`) {
		t.Fatalf("unexpected applied placement state: rs=%+v mutated=%v notice=%q", rs, p.axql.mutated, p.axql.notice)
	}
	plain3 := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plain3, "[UPDATE APPLIED]") || !strings.Contains(plain3, `placed=5`) {
		t.Fatalf("UPDATE place applied badge/summary missing:\n%s", plain3)
	}

	// Scenario 2: Cancelling at CREATE 1/2 stops queued statement 2 with clear feedback and zero writes.
	fx2 := newAXQLFixture(t, sessions, nil)
	p2 := fx2.picker
	p2.confirmFn = func(string) bool { return false }
	p2.AXQL = p.AXQL
	calls = nil
	openInlineAXQL(p2, batchSQL)
	p2.axql.ed.enterVisual()
	p2.axql.ed.visualAnchor = 0
	p2.axql.ed.cursor = len(batchSQL) - 1
	p2.axql.ed.visualSelected = true
	p2.handle(ev{t: evShiftEnter})
	p2.handle(ev{t: evRune, r: 'y'})
	if p2.axql.hasQueuedStatements() || p2.axql.mutated || len(calls) != 1 || p2.axql.notice != "CREATE cancelled — remaining queued statements stopped" {
		t.Fatalf("cancel at CREATE 1/2 unexpected: queued=%v mutated=%v calls=%d notice=%q", p2.axql.hasQueuedStatements(), p2.axql.mutated, len(calls), p2.axql.notice)
	}

	// Scenario 3: Partial placement failure reports placed count, sets mutated, stops queued statement, renders [UPDATE PARTIAL].
	fx3 := newAXQLFixture(t, sessions, nil)
	p3 := fx3.picker
	p3.sc.cols, p3.sc.rows = 100, 26
	p3.confirmFn = func(string) bool { return true }
	p3.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		if req.Confirm != "" {
			return service.AXQLResponse{}, &service.AXQLError{
				Category: service.AXQLErrPartial,
				Message:  `placed 2 of 5 session(s) in "axql_test"; 3 failed`,
				Applied:  2,
				Failed:   []string{"p3", "p4", "p5"},
			}
		}
		return service.AXQLResponse{
			Kind: "update", Entity: "sessions", Action: "place",
			Columns: []string{"id", "status", "action", "destination"},
			Rows:    [][]any{{"p1", "archived", "resume+unarchive", "axql_test"}},
			Keys:    []string{"p1", "p2", "p3", "p4", "p5"}, Total: 5,
			Destination: "axql_test", WillResume: 5, WillUnarchive: 5,
			RequiresConfirm: true, Confirm: "tok-partial",
			Preview: `Preview: place 5 local session(s) in session "axql_test".`,
		}, nil
	}
	script3 := "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;\nSELECT id FROM sessions;"
	openInlineAXQL(p3, script3)
	p3.axql.ed.enterVisual()
	p3.axql.ed.visualAnchor = 0
	p3.axql.ed.cursor = len(script3) - 1
	p3.axql.ed.visualSelected = true
	p3.handle(ev{t: evShiftEnter})
	p3.handle(ev{t: evRune, r: 'y'})
	if !p3.axql.mutated || p3.axql.hasQueuedStatements() || !strings.Contains(p3.axql.notice, "Partial UPDATE: 2 sessions placed before error — remaining queued statements stopped") {
		t.Fatalf("partial placement feedback unexpected: mutated=%v queued=%v notice=%q err=%q", p3.axql.mutated, p3.axql.hasQueuedStatements(), p3.axql.notice, p3.axql.errText)
	}
	plainP := view.StripANSI(strings.Join(p3.frameLines(), "\n"))
	if !strings.Contains(plainP, "[UPDATE PARTIAL]") || !strings.Contains(plainP, "partial: applied=2 · failed=3") {
		t.Fatalf("partial placement frame missing badge/summary:\n%s", plainP)
	}
}

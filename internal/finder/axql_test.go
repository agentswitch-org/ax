package finder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

type axqlTestFixture struct {
	t        *testing.T
	root     string
	mu       sync.Mutex
	sessions []session.Session
	svc      *service.Service
	picker   *picker
}

func newAXQLFixture(t *testing.T, sessions []session.Session, rowMeta map[string]view.RowMeta) *axqlTestFixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("AX_CONFIG", filepath.Join(root, "config", "ax", "config.toml"))

	out, err := os.CreateTemp(root, "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })

	fx := &axqlTestFixture{
		t:        t,
		root:     root,
		sessions: slices.Clone(sessions),
	}
	cfg := config.Default()
	cfg.AXQL.Editor = "builtin"
	cfg.Mux = "none"
	cfg.DefaultLocation = "all"

	fx.svc = service.New(service.Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			fx.mu.Lock()
			defer fx.mu.Unlock()
			out := make([]session.Session, len(fx.sessions))
			for i, s := range fx.sessions {
				m := meta.Load(s.ID)
				if m.Archived {
					s.Archived = true
					s.ArchivedAt = m.ArchivedAt
				}
				out[i] = s
			}
			return out
		},
	})

	p := newTestPicker(slices.Clone(sessions), rowMeta)
	p.Config = view.WithDefaultColumns(cfg)
	p.sc = &screen{out: out, rows: 24, cols: 110, events: make(chan ev, 256)}
	p.AXQL = fx.svc.AXQL
	p.recompute()
	fx.picker = p
	return fx
}

func openInlineAXQL(p *picker, initial string) {
	p.axql = axqlWorkspace{}
	p.axqlLastQuery = initial
	p.axqlHasCursor = false
	p.axqlLastSaved = ""
	p.openAXQLEditor(true)
}

// driveAXQLEvs feeds events into the real inline picker via p.sc.events so
// nested subdialogs (Ctrl-O load, Ctrl-S save, y confirm) consume their events
// from the same channel and bracketed paste suppresses per-byte redraws.
// It returns whether an action chose/opened a Session and the last rendered
// frame observed while AXQL was active (or the final frame if never active).
func driveAXQLEvs(t *testing.T, p *picker, events ...ev) (opened bool, frame string) {
	t.Helper()
	p.sc.lastFrame = nil
	need := len(events) + 16
	if p.sc.events == nil || cap(p.sc.events) < need {
		p.sc.events = make(chan ev, need)
	} else {
		for len(p.sc.events) > 0 {
			<-p.sc.events
		}
	}
	for _, e := range events {
		p.sc.events <- e
	}
	renderIf := func() {
		if p.sc != nil && p.sc.out != nil && !p.axql.ed.inPaste {
			p.sc.render(p.frameLines())
		}
	}
	renderIf()
	var axqlFrame string
	captureAXQL := func() {
		if p.axql.open || p.axqlResultsActive() {
			if p.sc != nil && len(p.sc.lastFrame) > 0 {
				axqlFrame = view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
			}
		}
	}
	captureAXQL()
	for len(p.sc.events) > 0 {
		e := <-p.sc.events
		if p.handle(e) {
			opened = true
			renderIf()
			captureAXQL()
			break
		}
		renderIf()
		captureAXQL()
	}
	if axqlFrame != "" {
		return opened, axqlFrame
	}
	if p.sc != nil && len(p.sc.lastFrame) > 0 {
		return opened, view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	}
	return opened, ""
}

func typeRunes(s string) []ev {
	out := make([]ev, 0, len(s))
	for _, r := range s {
		switch r {
		case '\n':
			out = append(out, ev{t: evCtrl, r: 'j'})
		case '\r':
			out = append(out, ev{t: evEnter})
		case '\t':
			out = append(out, ev{t: evTab})
		default:
			out = append(out, ev{t: evRune, r: r})
		}
	}
	return out
}

func TestAXQLEditorByteOffsetsCompletionAndMultilineEditing(t *testing.T) {
	ed := newAXQLEditor("")
	if len(ed.comp.Candidates) < 4 || ed.comp.Candidates[0].Label != "CREATE" || ed.comp.Candidates[1].Label != "DELETE" || ed.comp.Candidates[2].Label != "SELECT" {
		t.Fatalf("initial completions = %+v, want CREATE/DELETE/SELECT/UPDATE", ed.comp.Candidates)
	}

	// Step to SELECT and accept via Tab.
	ed.stepCompletion(1)
	ed.stepCompletion(1)
	if ok, over := ed.acceptCompletion(); !ok || over || ed.text != "SELECT" || ed.cursor != len("SELECT") {
		t.Fatalf("after Tab: ok=%v over=%v text=%q cursor=%d", ok, over, ed.text, ed.cursor)
	}
	ed.insertString(" 'café界', na")
	// Verify UTF-8 byte offset is accurate after multi-byte characters.
	if ed.cursor != len(ed.text) {
		t.Fatalf("cursor=%d want %d", ed.cursor, len(ed.text))
	}
	if len(ed.comp.Candidates) == 0 || ed.comp.Candidates[0].Label != "name" {
		t.Fatalf("expected 'name' completion after UTF-8 literal, got %+v", ed.comp.Candidates)
	}
	if ok, over := ed.acceptCompletion(); !ok || over || ed.text != "SELECT 'café界', name" {
		t.Fatalf("UTF-8 byte-offset completion corrupted text: ok=%v over=%v text=%q", ok, over, ed.text)
	}

	// Contextual entity completion after FROM.
	ed.insertString(" FROM loc")
	if len(ed.comp.Candidates) != 2 || ed.comp.Candidates[0].Label != axql.EntityLocationOccupancy || ed.comp.Candidates[1].Label != axql.EntityLocations {
		t.Fatalf("expected 'location_occupancy' and 'locations' completions, got %+v", ed.comp.Candidates)
	}
	ed.stepCompletion(1)
	ed.acceptCompletion()
	if ed.text != "SELECT 'café界', name FROM locations" {
		t.Fatalf("entity completion got %q", ed.text)
	}

	// UPDATE SET status allowed value completion inside string literal.
	if err := ed.setText("UPDATE sessions SET status = 'arch"); err != nil {
		t.Fatal(err)
	}
	if len(ed.comp.Candidates) == 0 || ed.comp.Candidates[0].Label != "'archived'" {
		t.Fatalf("expected 'archived' value completion, got %+v", ed.comp.Candidates)
	}
	ed.acceptCompletion()
	if ed.text != "UPDATE sessions SET status = 'archived'" {
		t.Fatalf("SET status completion got %q", ed.text)
	}

	// Multiline editing and vertical line navigation preserving rune column.
	if err := ed.setText("SELECT id, name\nFROM sessions\nWHERE live = true"); err != nil {
		t.Fatal(err)
	}
	// Cursor is at end of line 3; move up twice to line 1.
	if !ed.moveLine(-1) {
		t.Fatal("moveLine(-1) failed from line 3")
	}
	if line, _ := byteOffsetLineCol(ed.text, ed.cursor); line != 2 {
		t.Fatalf("line after first moveLine(-1) = %d, want 2", line)
	}
	if !ed.moveLine(-1) {
		t.Fatal("moveLine(-1) failed from line 2")
	}
	if line, _ := byteOffsetLineCol(ed.text, ed.cursor); line != 1 {
		t.Fatalf("line after second moveLine(-1) = %d, want 1", line)
	}
	ed.moveHome()
	if ed.cursor != 0 {
		t.Fatalf("moveHome cursor = %d, want 0", ed.cursor)
	}
	ed.moveEnd()
	if ed.text[:ed.cursor] != "SELECT id, name" {
		t.Fatalf("moveEnd prefix = %q", ed.text[:ed.cursor])
	}
}

func TestAXQLProjectedHeadersPagingAndLocations(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-1 * time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "claude", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "s4", Name: "delta", Harness: "pi", Dir: "/src/d", Last: now.Add(-3 * time.Minute)}},
		{Details: session.Details{ID: "s5", Name: "echo", Harness: "claude", Dir: "/src/e", Last: now.Add(-4 * time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.axqlPageSize = 2

	// Open AXQL, type projected SELECT (id omitted), run with Shift+Enter, inspect page 1, page 2 (]), page 3 (]), back to page 2 ([), close.
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name AS label, harness FROM sessions ORDER BY id ASC")...)
	evs = append(evs, ev{t: evShiftEnter})
	evs = append(evs, ev{t: evRune, r: ']'}) // page 2: charlie, delta
	evs = append(evs, ev{t: evRune, r: ']'}) // page 3: echo
	evs = append(evs, ev{t: evRune, r: '['}) // back to page 2: charlie, delta
	evs = append(evs, ev{t: evEsc})
	_, frame := driveAXQLEvs(t, p, evs...)
	for _, want := range []string{"[RESULTS]", "label", "harness", "charlie", "delta", "rows 3-4 of 5", "page 2"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("paged AXQL frame missing %q:\n%s", want, frame)
		}
	}
	// Closing with Esc must NOT apply filter to picker.
	if p.axqlFilter.active || p.axql.open || p.axqlResultsActive() {
		t.Fatalf("closing AXQL workspace with Esc left unexpected state: filter=%v open=%v results=%v", p.axqlFilter.active, p.axql.open, p.axqlResultsActive())
	}

	// An empty Locations result applies an explicit empty Location scope, never Sessions.
	evs = append(
		[]ev{{t: evRune, r: ';'}, {t: evCtrl, r: 'u'}},
		append(typeRunes("SELECT id, name FROM locations"), ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})...,
	)
	_, frame = driveAXQLEvs(t, p, evs...)
	if p.inAXQL() || p.axqlFilter.active || p.locations.queryLocations == nil || !strings.Contains(view.StripANSI(p.navbar()), "Locations:0") {
		t.Fatalf("expected explicit empty Location scope:\n%s", frame)
	}
	p.handle(ev{t: evEsc})
	if p.hasQueryScope() {
		t.Fatal("Esc retained empty Location scope")
	}
}

func TestAXQLApplyFilterRestoreRefreshAndStaleIDs(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-1 * time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie-arch", Harness: "codex", Dir: "/src/c", Archived: true, Last: now.Add(-2 * time.Minute)}},
		{Details: session.Details{ID: "s4", Name: "delta-sub", Harness: "codex", Dir: "/src/d", Subagent: true, Last: now.Add(-3 * time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.axqlPageSize = 2 // force multi-page key collection when applying filter!

	// Establish distinct prior picker state to verify full restore on clear.
	p.scope = scopeMain
	p.archive = retention.ActiveOnly
	p.committed = mFilter
	p.query = "alpha"
	p.filterKey = filterAllKey
	p.marks = map[string]bool{"s1": true}
	p.recompute()
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("initial filtered picker matches = %v, want [s1]", got)
	}

	// Run SELECT projecting ONLY name (independent of id/id!), spanning 2 pages (3 codex sessions), and explicitly apply via 'a'.
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name FROM sessions WHERE harness = 'codex' ORDER BY id ASC")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	driveAXQLEvs(t, p, evs...)
	if !p.axqlFilter.active {
		t.Fatal("expected AXQL Session filter to be active after pressing a")
	}
	got := testMatchIDs(p)
	slices.Sort(got)
	if !slices.Equal(got, []string{"s2", "s3", "s4"}) {
		t.Fatalf("applied AXQL filter matches = %v, want [s2 s3 s4] (independent of projection, archive, subagent, and paging)", got)
	}
	if tb := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(tb, "axql:3") {
		t.Fatalf("toolbar missing axql:3 badge: %q", tb)
	}

	// Mark s2 and simulate a refresh where s2 disappears (stale ID).
	p.marks["s2"] = true
	p.applyReindex(HostUpdate{
		Config:   p.Config,
		Sessions: []session.Session{sessions[0], sessions[2], sessions[3]}, // s2 removed!
	})
	if p.axqlFilter.staleCount != 1 {
		t.Fatalf("stale reconciliation failed: count=%d", p.axqlFilter.staleCount)
	}
	if p.marks["s2"] {
		t.Fatal("stale session s2 remained marked after refresh")
	}
	if tb := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(tb, "axql:2/3 (1 stale)") {
		t.Fatalf("toolbar missing stale indicator: %q", tb)
	}

	// Remove remaining matched sessions so all 3 are stale; empty state must explain stale state safely.
	p.applyReindex(HostUpdate{
		Config:   p.Config,
		Sessions: []session.Session{sessions[0]},
	})
	if len(p.matches) != 0 || p.axqlFilter.staleCount != 3 {
		t.Fatalf("all-stale state unexpected: matches=%v stale=%d", p.matches, p.axqlFilter.staleCount)
	}
	empty := view.StripANSI(strings.Join(p.emptyStateLines(), "\n"))
	if !strings.Contains(empty, "no longer present (stale)") || !strings.Contains(empty, "Esc to restore") {
		t.Fatalf("all-stale empty state unclear:\n%s", empty)
	}

	// Press Esc in picker -> clears AXQL filter and restores previous state (including committed "alpha" filter & s1 mark).
	p.handle(ev{t: evEsc})
	if p.axqlFilter.active {
		t.Fatal("Esc did not clear active AXQL filter")
	}
	if p.scope != scopeMain || p.archive != retention.ActiveOnly || p.committed != mFilter || p.query != "alpha" || !p.marks["s1"] {
		t.Fatalf("previous picker state not restored: scope=%v archive=%v committed=%d query=%q marks=%v",
			p.scope, p.archive, p.committed, p.query, p.marks)
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("restored matches = %v, want [s1]", got)
	}
}

func TestAXQLDeletePreviewDeclineAndApply(t *testing.T) {
	file := filepath.Join(t.TempDir(), "saved.jsonl")
	if err := os.WriteFile(file, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	fx := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "saved", Harness: "fixture"}, File: file}}, nil)
	p := fx.picker
	var prompt string
	p.confirmFn = func(msg string) bool { prompt = msg; return false }
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("DELETE FROM sessions WHERE id = 'saved'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'y'}, ev{t: evEsc})
	_, frame := driveAXQLEvs(t, p, evs...)
	if !strings.Contains(frame, "[DELETE PREVIEW]") || !strings.Contains(frame, "DELETE cancelled") || !strings.Contains(prompt, "DELETE") || !strings.Contains(prompt, "saved") {
		t.Fatalf("preview or decline: %s\n%s", prompt, frame)
	}
	if rows := session.VisibleRecords(fx.sessions, nil); len(rows) != 1 {
		t.Fatal("decline removed Session")
	}
	p.confirmFn = func(string) bool { return true }
	_, frame = driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'y'}, ev{t: evEsc})
	if !strings.Contains(frame, "[DELETE APPLIED]") || !strings.Contains(frame, "removed=1") || len(session.VisibleRecords(fx.sessions, nil)) != 0 {
		t.Fatalf("receipt:\n%s", frame)
	}
}

func TestAXQLUpdatePreviewAndTwoStepConfirm(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "stop1", Name: "old-one", Harness: "codex", Dir: "/src/a", Last: now.Add(-2 * time.Hour)}},
		{Details: session.Details{ID: "stop2", Name: "old-two", Harness: "codex", Dir: "/src/b", Last: now.Add(-3 * time.Hour)}},
		{Details: session.Details{ID: "keep1", Name: "keep-claude", Harness: "claude", Dir: "/src/c", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// Step 1: Preview UPDATE and cancel with Esc -> zero mutations!
	query := "UPDATE sessions SET status = 'archived' WHERE harness = 'codex'"
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes(query)...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evEsc})
	_, frame := driveAXQLEvs(t, p, evs...)
	for _, want := range []string{"[UPDATE PREVIEW]", "stop1", "stop2", "archive", "confirm (y)"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("UPDATE preview missing %q:\n%s", want, frame)
		}
	}
	if meta.Load("stop1").Archived || meta.Load("stop2").Archived {
		t.Fatal("UPDATE preview mutated sessions without confirmation!")
	}

	// Step 2a: Press 'y' then decline explicit confirmation ('n') -> still zero mutations!
	var seenConfirmMsg string
	p.confirmFn = func(msg string) bool {
		seenConfirmMsg = msg
		return false
	}
	_, frame = driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'y'}, ev{t: evEsc})
	if !strings.Contains(seenConfirmMsg, "archive 2 stopped sessions") || !strings.Contains(seenConfirmMsg, "stop1") {
		t.Fatalf("unexpected confirmation message: %q", seenConfirmMsg)
	}
	if !strings.Contains(frame, "UPDATE cancelled") {
		t.Fatalf("declined confirmation did not report cancellation:\n%s", frame)
	}
	if meta.Load("stop1").Archived || meta.Load("stop2").Archived {
		t.Fatal("declined UPDATE confirmation mutated sessions!")
	}

	// Step 2b: Press 'y' and explicitly confirm -> archives both stopped local sessions, leaves keep1 untouched!
	p.confirmFn = func(msg string) bool { return true }
	_, frame = driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'y'}, ev{t: evEsc})
	for _, want := range []string{"[UPDATE APPLIED]", "applied=2", "Archived 2 stopped local session"} {
		if !strings.Contains(frame, want) {
			t.Fatalf("applied UPDATE frame missing %q:\n%s", want, frame)
		}
	}
	if !meta.Load("stop1").Archived || !meta.Load("stop2").Archived || meta.Load("keep1").Archived {
		t.Fatalf("archive state mismatch: stop1=%v stop2=%v keep1=%v",
			meta.Load("stop1").Archived, meta.Load("stop2").Archived, meta.Load("keep1").Archived)
	}
}

func TestAXQLStoredPatternReviewSurvivesDraftAndSelection(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	const legacy = `UPDATE sessions SET status = 'archived' WHERE name LIKE '%old%'`
	if err := queryfile.Save("legacy", legacy, false); err != nil {
		t.Fatal(err)
	}
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		t.Fatal("legacy pattern reached the service")
		return service.AXQLResponse{}, nil
	}
	p.handle(ev{t: evRune, r: ';'})
	pushScreenEvents(p.sc, ev{t: evEnter})
	p.handle(ev{t: evCtrl, r: 'o'})
	p.handle(ev{t: evCtrl, r: 'r'})
	if p.axql.ed.text != legacy || !strings.Contains(p.axql.errText, "ESCAPE") {
		t.Fatalf("missing review on load: %q %q", p.axql.ed.text, p.axql.errText)
	}
	p.handle(ev{t: evRune, r: ' '})
	p.closeAXQLEditor()
	reopened := newTestPicker(nil, nil)
	reopened.AXQL, reopened.sc, reopened.Config = p.AXQL, p.sc, p.Config
	reopened.openAXQLEditor(true)
	reopened.axql.ed.selectCurrentLine()
	reopened.runAXQLQuery()
	if !strings.Contains(reopened.axql.errText, "ESCAPE") || reopened.axqlResultsActive() {
		t.Fatalf("old draft lost review on reopen: %q", reopened.axql.errText)
	}
}

func TestAXQLWithCompletionAndHighlights(t *testing.T) {
	ed := newAXQLEditor("WIT")
	if ok, _ := ed.acceptCompletion(); !ok || strings.TrimSpace(ed.text) != "WITH" {
		t.Fatalf("built-in completion: %q", ed.text)
	}
	completion, err := nvimCompletions("WIT", 3)
	if err != nil || len(completion[1].([]map[string]string)) == 0 || strings.TrimSpace(completion[1].([]map[string]string)[0]["word"]) != "WITH" {
		t.Fatalf("Neovim completion: %v %v", completion, err)
	}
	const sql = "WITH x AS (SELECT id FROM sessions) SELECT id FROM x"
	ed = newAXQLEditor(sql)
	spans := ed.highlightSpans()
	highlights, err := nvimHighlights(sql)
	if err != nil || len(spans) == 0 || spans[0].Kind != axql.HighlightKeyword || len(highlights) == 0 || highlights[0] != [5]any{0, 0, 0, 4, "Keyword"} {
		t.Fatalf("WITH highlights: %v %v %v", spans, highlights, err)
	}
}

func TestAXQLSavedQueriesViaQueryfile(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// Type a query and save as "claude_only" via Ctrl-S.
	q1 := "SELECT id, name FROM sessions WHERE harness = 'claude'"
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes(q1)...)
	evs = append(evs, ev{t: evCtrl, r: 's'})
	evs = append(evs, typeRunes("claude_only")...)
	evs = append(evs, ev{t: evEnter}, ev{t: evCtrlC})
	_, frame := driveAXQLEvs(t, p, evs...)
	if !strings.Contains(frame, "Saved claude_only.axql") {
		t.Fatalf("save confirmation missing:\n%s", frame)
	}

	// Verify stored via shared internal/queryfile convention.
	names, err := queryfile.List()
	if err != nil || !slices.Equal(names, []string{"claude_only"}) {
		t.Fatalf("queryfile.List() = %v, %v; want [claude_only]", names, err)
	}
	loaded, err := queryfile.Load("claude_only")
	if err != nil || loaded != q1 {
		t.Fatalf("queryfile.Load() = %q, %v; want %q", loaded, err, q1)
	}

	// Overwrite protection: decline overwrite keeps original; accept overwrite updates file.
	q2 := "SELECT id, name FROM sessions WHERE harness = 'codex'"
	p.axqlLastQuery = ""
	p.axqlLastSaved = ""
	p.confirmFn = func(msg string) bool { return false }
	evs = append([]ev{{t: evRune, r: ';'}}, typeRunes(q2)...)
	evs = append(evs, ev{t: evCtrl, r: 's'})
	evs = append(evs, typeRunes("claude_only")...)
	evs = append(evs, ev{t: evEnter}, ev{t: evEsc}, ev{t: evEsc})
	driveAXQLEvs(t, p, evs...)
	if got, _ := queryfile.Load("claude_only"); got != q1 {
		t.Fatalf("declined overwrite modified saved query: %q", got)
	}

	p.confirmFn = func(msg string) bool { return true }
	// Save prompt starts blank since axqlLastSaved was ""; type name explicitly.
	evs = append([]ev{{t: evRune, r: ';'}, {t: evCtrl, r: 's'}}, append(typeRunes("claude_only"), ev{t: evEnter}, ev{t: evEsc}, ev{t: evEsc})...)
	driveAXQLEvs(t, p, evs...)
	if got, _ := queryfile.Load("claude_only"); got != q2 {
		t.Fatalf("confirmed overwrite did not update saved query: got %q want %q", got, q2)
	}

	// Load saved query via Ctrl-O -> Enter selects it into editor (never auto-executes) -> Shift-Enter runs it!
	p.axqlLastQuery = ""
	p.axqlLastSaved = ""
	_, frame = driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evCtrl, r: 'o'}, ev{t: evEnter}, ev{t: evShiftEnter}, ev{t: evEsc})
	if !strings.Contains(frame, "bravo") || !strings.Contains(frame, "claude_only.axql") {
		t.Fatalf("loaded saved query did not run cleanly:\n%s", frame)
	}
}

func TestAXQLSanitizesUntrustedContentErrorsAndSmallScreens(t *testing.T) {
	now := time.Now().UTC()
	// Adversarial session name with OSC 52 clipboard injection, CSI clear, bidi override, and control chars.
	evilName := "evil\x1b]52;c;ZGF0YQ==\x07\x1b[2J\x1b[31m\u202e\x01payload\r\ninjected"
	unterminated := "pre\x1b]52;c;unterminated"
	if got := sanitizeAXQLDisplay(unterminated); got != "pre" {
		t.Fatalf("sanitizeAXQLDisplay(unterminated) = %q, want %q", got, "pre")
	}
	if got := sanitizeAXQLQueryText("SELECT\x1b[31m id\r\n\x1b]52;c;x\x07FROM sessions"); got != "SELECT id\nFROM sessions" {
		t.Fatalf("sanitizeAXQLQueryText = %q", got)
	}

	// Background picker holds benign display text; real AXQL service indexes the adversarial session name.
	cleanSessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "clean-bg", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	fx := newAXQLFixture(t, cleanSessions, nil)
	fx.mu.Lock()
	fx.sessions[0].Name = evilName
	fx.mu.Unlock()
	p := fx.picker

	// 1. Error diagnostic with byte span stays in editor and shows L1:col + message.
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT nope_col FROM sessions")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evCtrlC})
	_, frame := driveAXQLEvs(t, p, evs...)
	if !strings.Contains(frame, "[INSERT]") || !strings.Contains(frame, "Host: All") || !strings.Contains(frame, "L1:8") || !strings.Contains(frame, "Error:") {
		t.Fatalf("expected structured error with span in editor:\n%s", frame)
	}

	// 2. Render adversarial session content across tiny and large screens.
	for _, size := range [][2]int{{40, 12}, {60, 16}, {80, 24}, {140, 40}} {
		p.sc.cols, p.sc.rows = size[0], size[1]
		p.axqlLastQuery = ""
		runEvs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT id, name FROM sessions")...)
		runEvs = append(runEvs, ev{t: evShiftEnter})
		_, plain := driveAXQLEvs(t, p, runEvs...)

		if len(p.sc.lastFrame) > size[1] {
			t.Fatalf("%dx%d: frame height %d > rows %d", size[0], size[1], len(p.sc.lastFrame), size[1])
		}
		joined := strings.Join(p.sc.lastFrame, "\n")
		for _, forbidden := range []string{"\x1b]52", "\x1b[2J", "\u202e", "\x01", "\x07"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("%dx%d: untrusted sequence %q leaked into rendered frame", size[0], size[1], forbidden)
			}
		}
		for i, ln := range p.sc.lastFrame {
			if w := view.Width(ln); w > size[0] {
				t.Fatalf("%dx%d: line %d width %d > cols %d: %q", size[0], size[1], i, w, size[0], view.StripANSI(ln))
			}
		}
		if !strings.Contains(plain, "evil") {
			t.Fatalf("%dx%d: sanitized cell text missing from output:\n%s", size[0], size[1], plain)
		}
		p.handle(ev{t: evEsc})
	}
}

func TestAXQLMultilineBracketedPasteEvents(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// Simulate bracketed paste containing CR, CRLF, and TAB — must NOT execute mid-paste!
	evs := []ev{{t: evRune, r: ';'}, {t: evPasteStart}}
	evs = append(evs, typeRunes("SELECT name\rFROM sessions\r\nWHERE harness = 'claude'")...)
	evs = append(evs, ev{t: evPasteEnd})
	// Closing before pressing Shift+Enter must NOT have executed yet.
	driveAXQLEvs(t, p, append(evs, ev{t: evEsc}, ev{t: evEsc})...)
	want := "SELECT name\nFROM sessions\nWHERE harness = 'claude'"
	if p.axqlLastQuery != want {
		t.Fatalf("pasted multiline query = %q, want %q", p.axqlLastQuery, want)
	}

	// Now run the pasted query with Shift-Enter and apply it.
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	if got := testMatchIDs(p); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("applied pasted multiline query matches = %v, want [s1]", got)
	}
}

// Keep reference to axql.EntitySessions & context verified in unit tests.
func TestAXQLModalHandlesReadOnlyServiceRejection(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return fx.svc.AXQL(ctx, req, false) // force read-only service
	}
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("UPDATE sessions SET status = 'archived' WHERE id = 's1'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evCtrlC})
	_, frame := driveAXQLEvs(t, p, evs...)
	if !strings.Contains(frame, "read-only") {
		t.Fatalf("expected read-only rejection message:\n%s", frame)
	}
	if meta.Load("s1").Archived {
		t.Fatal("read-only service unexpectedly archived s1")
	}
	_ = axql.EntitySessions
}

func TestAXQLPickerLocationFocusAndResetView(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live}},
	})
	p := fx.picker
	p.locations.focused = true

	// Pressing AXQL from Locations focus opens inline AXQL editor cleanly.
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name FROM sessions WHERE id = 's2'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	driveAXQLEvs(t, p, evs...)
	if !p.axqlFilter.active || !slices.Equal(testMatchIDs(p), []string{"s2"}) {
		t.Fatalf("AXQL from Locations focus failed: active=%v matches=%v", p.axqlFilter.active, testMatchIDs(p))
	}

	// Ctrl-R (resetView) clears AXQL filter cleanly.
	p.resetView()
	if p.axqlFilter.active {
		t.Fatal("resetView did not clear AXQL filter")
	}
}

func TestAXQLClearFromModalAsyncRefreshAndLiveUpdateRejection(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.scope = scopeMain
	p.archive = retention.ActiveOnly
	p.recompute()

	// Apply AXQL filter to s2, then reopen AXQL, browse results, press 'c' to clear & restore from inside workspace.
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name FROM sessions WHERE id = 's2'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	driveAXQLEvs(t, p, evs...)
	if !p.axqlFilter.active || !slices.Equal(testMatchIDs(p), []string{"s2"}) {
		t.Fatalf("expected active s2 filter, got active=%v matches=%v", p.axqlFilter.active, testMatchIDs(p))
	}

	// Verify async refresh updates keys when generation matches and ignores stale generation.
	gen := p.axqlRefreshGen
	p.applyAXQLRefresh(axqlRefreshResult{gen: gen + 99, keys: map[string]bool{"s1": true}, keyOrder: []string{"s1"}})
	if !slices.Equal(testMatchIDs(p), []string{"s2"}) {
		t.Fatalf("stale refresh generation mutated active filter: %v", testMatchIDs(p))
	}
	p.applyAXQLRefresh(axqlRefreshResult{gen: gen, keys: map[string]bool{"s1": true}, keyOrder: []string{"s1"}})
	if !slices.Equal(testMatchIDs(p), []string{"s1"}) {
		t.Fatalf("matching refresh generation did not update filter: %v", testMatchIDs(p))
	}

	// Reopen AXQL, run query, press 'c' in Results mode to clear active filter and restore previous picker view.
	_, frame := driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'c'}, ev{t: evEsc})
	if p.axqlFilter.active || len(testMatchIDs(p)) != 2 {
		t.Fatalf("clear from inside workspace failed: active=%v matches=%v\n%s", p.axqlFilter.active, testMatchIDs(p), frame)
	}

	// Reject UPDATE against remote session via real service without mutating anything.
	p.AXQL = newPickerScopeService(sessions, true, nil).AXQL
	p.axqlLastQuery = ""
	evs = append([]ev{{t: evRune, r: ';'}}, typeRunes("UPDATE sessions SET status = 'archived' WHERE id = 'east/r1'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evCtrlC})
	_, frame = driveAXQLEvs(t, p, evs...)
	if !strings.Contains(frame, "Error:") || !strings.Contains(frame, "remote") {
		t.Fatalf("expected service rejection for remote session UPDATE:\n%s", frame)
	}
}

func TestAXQLBoundedRefreshAndErrorSurfacing(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.done = make(chan struct{})
	defer close(p.done)
	p.axqlRefreshReady = make(chan axqlRefreshResult, 4)
	p.axqlRefreshInterval = 10 * time.Millisecond

	var mu sync.Mutex
	calls := 0
	startedCh := make(chan struct{})
	blockCh := make(chan struct{})
	failRefresh := false
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		mu.Lock()
		calls++
		callNum := calls
		shouldFail := failRefresh
		mu.Unlock()
		if callNum == 2 {
			close(startedCh)
			<-blockCh
		}
		if shouldFail {
			return service.AXQLResponse{}, service.ErrAXQLStaleCursor
		}
		return fx.svc.AXQL(ctx, req, allowWrite)
	}

	// Apply filter via workspace (call #1).
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name FROM sessions WHERE harness = 'claude'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	driveAXQLEvs(t, p, evs...)

	// Unchanged catalog reindex must NOT trigger any AXQL refresh call.
	time.Sleep(15 * time.Millisecond)
	p.kickAXQLRefresh(false)
	mu.Lock()
	if calls != 1 || p.axqlRefreshInFlight {
		mu.Unlock()
		t.Fatalf("unchanged catalog triggered refresh: calls=%d inFlight=%v", calls, p.axqlRefreshInFlight)
	}
	mu.Unlock()

	var blockOnce sync.Once
	unblock := func() { blockOnce.Do(func() { close(blockCh) }) }
	t.Cleanup(unblock)
	// Change catalog and kick 3 times with no further change while call #2 is blocked -> single in-flight, not dirty.
	p.Sessions[0].Name = "alpha-renamed"
	for range 3 {
		p.kickAXQLRefresh(false)
	}
	<-startedCh
	if !p.axqlRefreshInFlight || p.axqlRefreshDirty {
		t.Fatalf("expected single-flight without redundant dirty flag: inFlight=%v dirty=%v", p.axqlRefreshInFlight, p.axqlRefreshDirty)
	}
	// Mutating catalog again while call #2 is still blocked marks dirty without spawning an overlapping scan.
	p.Sessions[0].Name = "alpha-renamed-2"
	for range 3 {
		p.kickAXQLRefresh(false)
	}
	if !p.axqlRefreshInFlight || !p.axqlRefreshDirty {
		t.Fatalf("expected single-flight coalesced dirty flag: inFlight=%v dirty=%v", p.axqlRefreshInFlight, p.axqlRefreshDirty)
	}
	mu.Lock()
	duringBlocked := calls
	mu.Unlock()
	if duringBlocked != 2 {
		t.Fatalf("overlapping refresh scans fired while blocked: calls=%d want 2", duringBlocked)
	}
	unblock()
	ar := <-p.axqlRefreshReady
	p.applyAXQLRefresh(ar)
	// Coalesced dirty follow-up fires at most one bounded refresh once interval elapses.
	time.Sleep(15 * time.Millisecond)
	p.kickAXQLRefresh(false)
	ar = <-p.axqlRefreshReady
	p.applyAXQLRefresh(ar)
	mu.Lock()
	afterCoalesced := calls
	mu.Unlock()
	if afterCoalesced != 3 {
		t.Fatalf("expected exactly one coalesced follow-up scan: calls=%d want 3", afterCoalesced)
	}

	// Refresh failure must surface in p.notice, toolbar, empty state, and reopening AXQL.
	mu.Lock()
	failRefresh = true
	mu.Unlock()
	time.Sleep(15 * time.Millisecond)
	p.Sessions[0].Name = "alpha-changed-again"
	p.kickAXQLRefresh(false)
	ar = <-p.axqlRefreshReady
	p.applyAXQLRefresh(ar)
	if !strings.Contains(view.StripANSI(p.notice), "AXQL refresh failed:") {
		t.Fatalf("refresh error not surfaced in picker notice: %q", p.notice)
	}
	if tb := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(tb, "refresh err") {
		t.Fatalf("refresh error not surfaced in toolbar: %q", tb)
	}
	_, frame := driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evCtrlC})
	if !strings.Contains(frame, "Last refresh failed:") {
		t.Fatalf("refresh error not surfaced on reopening AXQL:\n%s", frame)
	}
}

func TestAXQLPasteSafetyInAllSubdialogsAndNoPerByteRedraw(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "stop1", Name: "old-one", Harness: "codex", Dir: "/src/a", Last: now.Add(-time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// 1. Pasting a 400-byte query into AXQL must NOT redraw per byte!
	longQuery := "SELECT id, name FROM sessions WHERE " + strings.Repeat("harness = 'codex' AND ", 15) + "live = false"
	if err := p.sc.out.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := p.sc.out.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	pasteEvs := append([]ev{{t: evRune, r: ';'}, {t: evPasteStart}}, typeRunes(longQuery)...)
	pasteEvs = append(pasteEvs, ev{t: evPasteEnd}, ev{t: evCtrlC})
	driveAXQLEvs(t, p, pasteEvs...)
	outInfo, err := p.sc.out.Stat()
	if err != nil {
		t.Fatal(err)
	}
	// Two frames (initial + post-paste) are far smaller than ~400 per-byte full redraws (>200 KiB).
	if outInfo.Size() > 32*1024 {
		t.Fatalf("bracketed paste triggered excessive redraw output: %d bytes", outInfo.Size())
	}
	if p.axqlLastQuery != longQuery {
		t.Fatalf("pasted query mismatch: got len %d want %d", len(p.axqlLastQuery), len(longQuery))
	}

	// 2. Save subdialog (editText): pasted newline must NOT prematurely submit a truncated name!
	p.axqlLastQuery = "SELECT id FROM sessions"
	p.axqlLastSaved = ""
	saveEvs := []ev{{t: evRune, r: ';'}, {t: evCtrl, r: 's'}, {t: evPasteStart}}
	saveEvs = append(saveEvs, typeRunes("my_query\r\n_full")...)
	saveEvs = append(saveEvs, ev{t: evPasteEnd}, ev{t: evEnter}, ev{t: evCtrlC})
	driveAXQLEvs(t, p, saveEvs...)
	names, err := queryfile.List()
	if err != nil || !slices.Equal(names, []string{"my_query_full"}) {
		t.Fatalf("save subdialog pasted newline truncated name: got %v, err=%v", names, err)
	}

	// 3. Load subdialog (chooseItems): pasted newline must NOT auto-select or fire normal hotkeys!
	p.axqlLastQuery = ""
	p.axqlLastSaved = ""
	loadEvs := []ev{{t: evRune, r: ';'}, {t: evCtrl, r: 'o'}, {t: evPasteStart}}
	loadEvs = append(loadEvs, typeRunes("my_query\r")...)
	loadEvs = append(loadEvs, ev{t: evPasteEnd}, ev{t: evEsc}, ev{t: evEsc}, ev{t: evEsc}, ev{t: evEsc})
	// Note: filterInsert -> Esc -> filterNormal -> Esc cancels chooser -> Esc enters VISUAL -> Esc closes AXQL editor.
	driveAXQLEvs(t, p, loadEvs...)
	if p.axqlLastSaved != "" || p.axqlLastQuery != "" {
		t.Fatalf("pasted newline auto-selected saved query in load subdialog: saved=%q query=%q", p.axqlLastSaved, p.axqlLastQuery)
	}

	// 4. Confirm subdialog (p.confirm): pasting "y\r" or "l\r" MUST NEVER confirm UPDATE!
	p.confirmFn = nil // exercise real picker.confirm!
	p.axqlLastQuery = ""
	updEvs := append([]ev{{t: evRune, r: ';'}}, typeRunes("UPDATE sessions SET status = 'archived' WHERE id = 'stop1'")...)
	updEvs = append(updEvs, ev{t: evShiftEnter})
	updEvs = append(updEvs, ev{t: evRune, r: 'y'}) // open real confirm dialog
	updEvs = append(updEvs, ev{t: evPasteStart}, ev{t: evRune, r: 'y'}, ev{t: evRune, r: 'Y'}, ev{t: evRune, r: 'l'}, ev{t: evEnter}, ev{t: evPasteEnd})
	updEvs = append(updEvs, ev{t: evEsc}, ev{t: evEsc}) // cancel confirm, dismiss results
	driveAXQLEvs(t, p, updEvs...)
	if meta.Load("stop1").Archived {
		t.Fatal("pasted y/Enter inside confirm dialog unexpectedly confirmed UPDATE!")
	}
}

func TestAXQLPreSaveIdentityViewStateExitAndNoInvisibleMarks(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "native:%1", Name: "presave-pi", Harness: "pi", Dir: "/src/pi", Last: now}, LivePane: "%1"},
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{
		"native:%1": {Runtime: state.Runtime{State: state.Live}},
		"s1":        {Runtime: state.Runtime{State: state.Live}},
	})
	p := fx.picker
	// Picker retains native:%1 while service.AXQL emits the verified pre-save UUID.
	p.Targets = &service.CatalogTargets{PreSave: map[string]string{"native:%1": "uuid-presave-1"}}
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        "select",
			Entity:      axql.EntitySessions,
			Columns:     []string{"name"},
			Rows:        [][]any{{"presave-pi"}},
			Keys:        []string{"row:presave-1"},
			SessionKeys: []string{"uuid-presave-1"},
			Total:       1,
		}, nil
	}

	// Mark s2 before entering AXQL; apply AXQL matching only the pre-save Pi row.
	p.marks["s2"] = true
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT name FROM sessions WHERE harness = 'pi'")...)
	evs = append(evs, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	driveAXQLEvs(t, p, evs...)
	if !p.axqlFilter.active || p.axqlFilter.staleCount != 0 {
		t.Fatalf("PreSave row wrongly marked stale: active=%v stale=%d", p.axqlFilter.active, p.axqlFilter.staleCount)
	}
	if got := testMatchIDs(p); !slices.Equal(got, []string{"native:%1"}) {
		t.Fatalf("PreSave row missing from filtered picker: %v", got)
	}
	// s2 is invisible under AXQL and MUST NOT remain marked!
	if p.marks["s2"] {
		t.Fatal("invisible session s2 remained in bulk marks after applying AXQL filter")
	}
	// Toolbar dims State to show AXQL owns membership.
	if tb := view.StripANSI(p.sessionsToolbarSegment()); !strings.Contains(tb, "State: (AXQL)") {
		t.Fatalf("toolbar did not indicate State overridden by AXQL: %q", tb)
	}

	// Archive s2 while in AXQL so s2 will be hidden by restored ActiveOnly scope on Esc.
	p.Sessions[2].Archived = true
	p.handle(ev{t: evEsc})
	if p.axqlFilter.active {
		t.Fatal("Esc did not clear AXQL filter")
	}
	if p.marks["s2"] {
		t.Fatal("clearAXQLFilter resurrected invisible mark for archived session s2")
	}

	// Re-apply AXQL, mark native:%1, then explicitly switch State ('t') -> exits AXQL and prunes invisible marks!
	p.Sessions[2].Archived = false
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evShiftEnter}, ev{t: evRune, r: 'a'})
	p.marks["native:%1"] = true
	// Opening State popup and cancelling with Ctrl-C must preserve AXQL filter.
	runPopupEvs(t, p, ev{t: evRune, r: 't'}, ev{t: evCtrlC})
	if !p.axqlFilter.active || !p.marks["native:%1"] {
		t.Fatalf("cancelled State popup disturbed AXQL filter: active=%v marks=%v", p.axqlFilter.active, p.marks)
	}
	// Confirming Archived state exits AXQL and prunes non-archived native:%1 from marks!
	runPopupEvs(t, p, ev{t: evRune, r: 't'}, ev{t: evRune, r: 'G'}, ev{t: evEnter})
	if p.axqlFilter.active || p.stateLabel() != "Archived" {
		t.Fatalf("confirming State did not exit AXQL cleanly: active=%v state=%q", p.axqlFilter.active, p.stateLabel())
	}
	if p.marks["native:%1"] {
		t.Fatal("invisible session native:%1 remained marked after exiting AXQL into Archived state")
	}
}

func TestAXQLNoSilentTruncationOnLoadPasteOrCollection(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// An external editor can exceed the limit enforced by queryfile.Save.
	hugeQuery := "SELECT id FROM sessions WHERE name = '" + strings.Repeat("a", axql.DefaultLimits().MaxQueryBytes+64) + "'"
	if err := os.MkdirAll(queryfile.Dir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(queryfile.Dir(), "too_big.axql"), []byte(hugeQuery), 0600); err != nil {
		t.Fatal(err)
	}
	p.axqlLastQuery = "SELECT id FROM sessions"
	_, frame := driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evCtrl, r: 'o'}, ev{t: evEnter}, ev{t: evCtrlC})
	if !strings.Contains(frame, "Cannot load too_big.axql") || p.axqlLastQuery != "SELECT id FROM sessions" {
		t.Fatalf("oversize saved file was silently truncated instead of rejected: query=%q\n%s", p.axqlLastQuery, frame)
	}

	// 2. Oversize bracketed paste (>8192 bytes) rolls back cleanly with error, NOT silent truncation!
	overPaste := []ev{{t: evRune, r: ';'}, {t: evPasteStart}}
	overPaste = append(overPaste, typeRunes(strings.Repeat("x", axql.DefaultLimits().MaxQueryBytes+10))...)
	overPaste = append(overPaste, ev{t: evPasteEnd}, ev{t: evCtrlC})
	_, frame = driveAXQLEvs(t, p, overPaste...)
	if !strings.Contains(frame, "Paste rejected: exceeds maximum query size") || p.axqlLastQuery != "SELECT id FROM sessions" {
		t.Fatalf("oversize paste was silently truncated: len=%d\n%s", len(p.axqlLastQuery), frame)
	}

	// 3. collectAllAXQLSessionKeys must return error if NextCursor remains past axqlMaxCollectPages.
	pageNum := 0
	_, err := collectAllAXQLSessionKeys(context.Background(), func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		pageNum++
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id"},
			Rows:        [][]any{{"s1"}},
			Keys:        []string{fmt.Sprintf("row-%d", pageNum)},
			SessionKeys: []string{"s1"},
			Total:       axqlMaxCollectPages + 5,
			HasMore:     true,
			NextCursor:  fmt.Sprintf("page-%d", pageNum+1),
		}, nil
	}, service.AXQLRequest{Query: "SELECT id FROM sessions"})
	if err == nil || !strings.Contains(err.Error(), "exceeded collection limit") {
		t.Fatalf("expected explicit collection limit error, got %v", err)
	}
}

func axqlColorsEnabled() bool {
	return view.ANSI("36", "x") != "x"
}

func assertNoColorSGR(t *testing.T, raw string) {
	t.Helper()
	for _, seq := range []string{"\x1b[38;5;", "\x1b[90m", "\x1b[31m", "\x1b[32m", "\x1b[33m", "\x1b[35m", "\x1b[36m", "\x1b[1;31m", "\x1b[1;32m", "\x1b[1;33m", "\x1b[1;35m", "\x1b[1;36m", "\x1b[7;35m"} {
		if strings.Contains(raw, seq) {
			t.Fatalf("color escape %q leaked under NO_COLOR:\n%s", seq, view.StripANSI(raw))
		}
	}
}

func assertVisualSelectionVisible(t *testing.T, raw, caretRune, selectedRunes string) {
	t.Helper()
	wantCaret := view.ANSI("1;7", caretRune)
	if !strings.Contains(raw, wantCaret) {
		t.Fatalf("VISUAL caret inverse highlight %q missing from rendered output:\n%s", wantCaret, view.StripANSI(raw))
	}
	var wantSel strings.Builder
	for _, r := range selectedRunes {
		wantSel.WriteString(view.ANSI("7;35", string(r)))
	}
	if wantSel.Len() > 0 && !strings.Contains(raw, wantSel.String()) {
		t.Fatalf("VISUAL selection inverse highlight %q missing from rendered output:\n%s", wantSel.String(), view.StripANSI(raw))
	}
	if !axqlColorsEnabled() {
		// In NO_COLOR mode, selection MUST still use inverse SGR 7 and emit no color codes.
		if !strings.Contains(raw, "\x1b[7m") {
			t.Fatalf("VISUAL selection missing inverse SGR 7 under NO_COLOR:\n%s", view.StripANSI(raw))
		}
		assertNoColorSGR(t, raw)
	}
}

func assertNoColorEmoji(t *testing.T, s string) {
	t.Helper()
	for _, r := range s {
		if r == '\ufe0f' || (r >= 0x1f300 && r <= 0x1faff) {
			t.Fatalf("found forbidden color emoji rune U+%04X in frame:\n%s", r, view.StripANSI(s))
		}
	}
}

func TestAXQLFormHeadingHostScopeAndVisualHierarchy(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-5 * 24 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 28

	// 1. Empty inline form: AXQL, [INSERT], Host: All, stable top-third canvas, bounded calm suggestions.
	openInlineAXQL(p, "")
	p.sc.cols, p.sc.rows = 100, 36
	g := p.geometry()
	lines := p.frameLines()
	edPane := lines[g.editor.y : g.editor.y+g.editor.h]
	raw := strings.Join(lines, "\n")
	plain := view.StripANSI(raw)
	t.Logf("\n=== EMPTY INLINE WORKSPACE (100x36) ===\n%s", plain)
	assertNoColorEmoji(t, raw)

	for _, want := range []string{"AXQL", "[INSERT]", "Host: All", "1 ▎", "Suggestions", "SELECT", "UPDATE", "run (Shift-Enter/^R)", "normal (Esc)"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("empty form missing %q:\n%s", want, plain)
		}
	}
	if axqlColorsEnabled() {
		if !strings.Contains(edPane[0], "\x1b[38;5;247mHost: All\x1b[0m") {
			t.Fatalf("heading Host metadata did not use readable muted gray 247: %q", edPane[0])
		}
		hintRaw := lines[g.promptY]
		if !strings.Contains(hintRaw, "\x1b[38;5;247mnormal (Esc)\x1b[0m") {
			t.Fatalf("footer shortcuts did not use readable muted gray 247: %q", hintRaw)
		}
	} else {
		assertNoColorSGR(t, raw)
	}
	canvasH, _ := axqlEditorPaneSplits(g.editor.h)
	if canvasH < 4 {
		t.Fatalf("editor canvas too small at 100x36: got %d rows, want >=4:\n%s", canvasH, plain)
	}

	// 2. Host filter reflected in heading ("local" and remote peer name).
	p.hostFilter = "local"
	if plainLocal := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(plainLocal, "Host: local") {
		t.Fatalf("heading missing Host: local:\n%s", plainLocal)
	}
	p.hostFilter = "worker-a"
	p.axql.savedName = "stale_check"
	plainHost := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plainHost, "Host: worker-a") || !strings.Contains(plainHost, "stale_check.axql") {
		t.Fatalf("heading missing Host: worker-a or saved file:\n%s", plainHost)
	}
	p.hostFilter = ""
	p.axql.savedName = ""

	// 3. Large completion set bounded to axqlMaxVisibleSuggestions (5), calm styling (no full dim rows,
	// normal foreground keyword, muted gray description, exactly one selected marker).
	if err := p.axql.ed.setText("SELECT * FROM sessions WHERE "); err != nil {
		t.Fatal(err)
	}
	if len(p.axql.ed.comp.Candidates) <= axqlMaxVisibleSuggestions {
		t.Fatalf("expected many completions after WHERE, got %d", len(p.axql.ed.comp.Candidates))
	}
	p.axql.ed.stepCompletion(6) // verify scrolling past first page
	linesSug := p.frameLines()
	sugPane := linesSug[g.editor.y : g.editor.y+g.editor.h]
	rawSug := strings.Join(sugPane, "\n")
	plainSug := view.StripANSI(rawSug)
	t.Logf("\n=== MANY COMPLETIONS SCROLLED (100x36) ===\n%s", plainSug)
	assertNoColorEmoji(t, rawSug)

	sugSection := sugPane[1+canvasH:]
	// 1 quiet header + max 5 suggestion items = 6 lines max.
	if len(sugSection) > 1+axqlMaxVisibleSuggestions {
		t.Fatalf("suggestions wall too tall: got %d lines, want <= %d:\n%s", len(sugSection), 1+axqlMaxVisibleSuggestions, plainSug)
	}
	selectedMarkers := 0
	for _, sl := range sugSection[1:] {
		if strings.TrimSpace(view.StripANSI(sl)) == "" {
			continue
		}
		if strings.Contains(view.StripANSI(sl), "› ") {
			selectedMarkers++
		}
		// Never dim the whole suggestion row with SGR 2.
		if strings.Contains(sl, "\x1b[2m") {
			t.Fatalf("suggestion row used full dim SGR 2 instead of calm foreground+muted gray: %q", sl)
		}
		if axqlColorsEnabled() {
			if !strings.Contains(sl, "\x1b[38;5;247m") {
				t.Fatalf("suggestion row missing readable muted gray 247 description/detail: %q", sl)
			}
			if strings.Contains(sl, "\x1b[90m") {
				t.Fatalf("suggestion row content used too-dark ANSI 90 instead of 247: %q", sl)
			}
		} else {
			assertNoColorSGR(t, sl)
		}
	}
	if selectedMarkers != 1 {
		t.Fatalf("expected exactly 1 selected marker in suggestions, got %d:\n%s", selectedMarkers, plainSug)
	}

	// 4. Empty completion candidates suppress empty filler completely.
	if err := p.axql.ed.setText("select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;"); err != nil {
		t.Fatal(err)
	}
	if len(p.axql.ed.comp.Candidates) != 0 {
		t.Fatalf("expected 0 completions after complete query with semicolon, got %d", len(p.axql.ed.comp.Candidates))
	}
	plainEmptySug := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	t.Logf("\n=== COMPLETE QUERY NO EMPTY FILLER (100x36) ===\n%s", plainEmptySug)
	if strings.Contains(plainEmptySug, "Suggestions") || strings.Contains(plainEmptySug, "none at cursor") {
		t.Fatalf("empty completion filler was not suppressed:\n%s", plainEmptySug)
	}
}

func TestAXQLEscOrderVisualMovementSelectionAndEdits(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-5 * 24 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 96, 26

	// 1. Esc from INSERT switches to NORMAL without closing or losing text; 'v' enters VISUAL; Esc from VISUAL returns to NORMAL in one key; next Esc closes editor preserving draft.
	openInlineAXQL(p, "SELECT id\nFROM sessions\nWHERE live = true")
	if p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("initial mode = %v, want INSERT", p.axql.ed.mode)
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused {
		t.Fatal("first Esc from INSERT unexpectedly closed inline editor")
	}
	if p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("mode after first Esc = %v, want NORMAL", p.axql.ed.mode)
	}
	if p.axql.ed.text != "SELECT id\nFROM sessions\nWHERE live = true" {
		t.Fatalf("first Esc lost query text: %q", p.axql.ed.text)
	}

	// Enter VISUAL with 'v', move with h and verify selection is visible in rendered ANSI output.
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'h'})
	p.handle(ev{t: evRune, r: 'h'})
	p.handle(ev{t: evRune, r: 'h'}) // selects "true"
	lo, hi, ok := p.axql.ed.selectionRange()
	if !ok || p.axql.ed.text[lo:hi] != "true" {
		t.Fatalf("visual selection after hhh = %q (ok=%v), want \"true\"", p.axql.ed.text[lo:hi], ok)
	}
	rawVis := strings.Join(p.frameLines(), "\n")
	plainVis := view.StripANSI(rawVis)
	t.Logf("\n=== VISUAL MODE WITH SELECTION (96x26) ===\n%s", plainVis)
	if !strings.Contains(plainVis, "[VISUAL]") || !strings.Contains(plainVis, "4 sel") {
		t.Fatalf("VISUAL badge/selection count missing:\n%s", plainVis)
	}
	assertVisualSelectionVisible(t, rawVis, "t", "rue")

	// Change selection ('c') replaces "true" with "false" in INSERT mode.
	p.handle(ev{t: evRune, r: 'c'})
	if p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("mode after visual 'c' = %v, want INSERT", p.axql.ed.mode)
	}
	for _, r := range "false" {
		p.handle(ev{t: evRune, r: r})
	}
	if p.axql.ed.text != "SELECT id\nFROM sessions\nWHERE live = false" {
		t.Fatalf("text after visual change = %q", p.axql.ed.text)
	}

	// Enter VISUAL, move up with k / Up arrow, add line below with 'o' and above with 'O'.
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'k'}) // line 2: FROM sessions
	p.handle(ev{t: evUp})           // line 1: SELECT id
	p.handle(ev{t: evRune, r: 'o'})
	if p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("mode after 'o' = %v, want INSERT", p.axql.ed.mode)
	}
	for _, r := range "-- middle" {
		p.handle(ev{t: evRune, r: r})
	}
	if p.axql.ed.text != "SELECT id\n-- middle\nFROM sessions\nWHERE live = false" {
		t.Fatalf("text after visual 'o' = %q", p.axql.ed.text)
	}
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'V'}) // select entire "-- middle" line
	p.handle(ev{t: evRune, r: 'd'}) // linewise deletion includes the separator
	if got := p.axql.ed.text; got != "SELECT id\nFROM sessions\nWHERE live = false" {
		t.Fatalf("Vd left a stray line: %q", got)
	}
	p.handle(ev{t: evRune, r: 'g'}) // top of buffer
	p.handle(ev{t: evRune, r: 'O'}) // open line above line 1
	for _, r := range "-- top" {
		p.handle(ev{t: evRune, r: r})
	}
	if !strings.HasPrefix(p.axql.ed.text, "-- top\nSELECT id") {
		t.Fatalf("text after visual 'O' = %q", p.axql.ed.text)
	}

	// 'i' returns to INSERT without changing text; Esc -> VISUAL -> Esc closes!
	p.handle(ev{t: evEsc})
	beforeI := p.axql.ed.text
	p.handle(ev{t: evRune, r: 'i'})
	if p.axql.ed.mode != axqlModeInsert || p.axql.ed.text != beforeI {
		t.Fatalf("visual 'i' failed: mode=%v text=%q", p.axql.ed.mode, p.axql.ed.text)
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open {
		t.Fatal("first Esc from INSERT closed inline editor")
	}
	p.handle(ev{t: evEsc})
	if p.axql.open {
		t.Fatal("second Esc from VISUAL did not close inline editor")
	}

	// End-to-end via AXQL toggle: draft preserved across Esc->Esc and Ctrl-C.
	p.axqlLastQuery = ""
	p.axql = axqlWorkspace{}
	driveAXQLEvs(t, p, append([]ev{{t: evRune, r: ';'}}, append(typeRunes("SELECT name FROM sessions"), ev{t: evEsc}, ev{t: evEsc})...)...)
	if p.axqlLastQuery != "SELECT name FROM sessions" {
		t.Fatalf("Esc->Esc lost draft: %q", p.axqlLastQuery)
	}
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evRune, r: ' '}, ev{t: evCtrlC})
	if p.axqlLastQuery != "SELECT name FROM sessions " {
		t.Fatalf("Ctrl-C lost draft: %q", p.axqlLastQuery)
	}
}

func TestAXQLWrappedErrorsNearQueryScreenshotQueriesAndNarrowSizes(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "old1", Name: "stale-one", Harness: "claude", Dir: "/src/old1", Last: now.Add(-5 * 24 * time.Hour)}},
		{Details: session.Details{ID: "old2", Name: "stale-two", Harness: "codex", Dir: "/src/old2", Last: now.Add(-10 * 24 * time.Hour)}},
		{Details: session.Details{ID: "new1", Name: "fresh-one", Harness: "claude", Dir: "/src/new1", Last: now.Add(-2 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// 1. Wrapped actionable error near the query (not clipped) across normal & narrow widths.
	longErrQuery := "SELECT completely_unknown_column_name_for_wrap_check FROM sessions"
	for _, size := range [][2]int{{80, 24}, {52, 14}, {40, 12}} {
		p.sc.cols, p.sc.rows = size[0], size[1]
		openInlineAXQL(p, longErrQuery)
		p.runAXQLQuery()
		frame := p.frameLines()
		plain := view.StripANSI(strings.Join(frame, "\n"))
		t.Logf("\n=== WRAPPED ERROR (%dx%d) ===\n%s", size[0], size[1], plain)
		if len(frame) > size[1] {
			t.Fatalf("%dx%d: frame height %d > rows %d", size[0], size[1], len(frame), size[1])
		}
		for i, ln := range frame {
			if w := view.Width(ln); w > size[0] {
				t.Fatalf("%dx%d: line %d width %d > cols %d: %q", size[0], size[1], i, w, size[0], view.StripANSI(ln))
			}
		}
		// Full error text must be present across wrapped lines (never clipped with …).
		noSpaces := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(plain, "│", ""), " ", ""), "\n", "")
		if !strings.Contains(noSpaces, "completely_unknown_column_name_for_wrap_check") || !strings.Contains(plain, "Error:") || !strings.Contains(noSpaces, "nosuchcolumn") {
			t.Fatalf("%dx%d: error text was clipped:\n%s", size[0], size[1], plain)
		}
		// Error must appear BEFORE any Suggestions section (near the query).
		errPos := strings.Index(plain, "Error:")
		sugPos := strings.Index(plain, "Suggestions")
		if sugPos >= 0 && errPos > sugPos {
			t.Fatalf("%dx%d: error appeared after Suggestions instead of near query:\n%s", size[0], size[1], plain)
		}
	}

	// 2. Both screenshot queries execute cleanly and render cleanly at normal & narrow sizes.
	queries := []string{
		"select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;",
		"select * from sessions where updated_timestamp < current_date() - 3 limit 10;",
	}
	for qi, q := range queries {
		for _, size := range [][2]int{{100, 26}, {60, 16}, {40, 12}} {
			p.sc.cols, p.sc.rows = size[0], size[1]
			openInlineAXQL(p, q)
			edLines := p.frameLines()
			edPlain := view.StripANSI(strings.Join(edLines, "\n"))
			if qi == 0 && size[0] == 60 {
				t.Logf("\n=== SCREENSHOT QUERY 1 SOFT-WRAPPED (60x16) ===\n%s", edPlain)
			}
			// Entire query visible via soft-wrap at 60x16 and 40x12!
			var edJoined strings.Builder
			for _, ln := range edLines {
				pLine := view.StripANSI(ln)
				if idx := strings.Index(pLine, "▎ "); idx >= 0 {
					edJoined.WriteString(strings.TrimRight(pLine[idx+len("▎ "):], " "))
				}
			}
			compactEd := edJoined.String()
			for _, token := range []string{"select", "updated_timestamp", "limit 10;"} {
				if !strings.Contains(compactEd, token) {
					t.Fatalf("q%d %dx%d: soft-wrapped editor dropped %q (joined=%q):\n%s", qi+1, size[0], size[1], token, compactEd, edPlain)
				}
			}

			// Run via Ctrl-R and inspect inline Results view (editor stays visible above!).
			p.handle(ev{t: evCtrl, r: 'r'})
			if p.axql.focused || !p.axqlResultsActive() || !p.axql.open {
				t.Fatalf("q%d %dx%d: Ctrl-R did not enter inline Results keeping editor visible (focused=%v active=%v open=%v err=%q)",
					qi+1, size[0], size[1], p.axql.focused, p.axqlResultsActive(), p.axql.open, p.axql.errText)
			}
			resp, ok := p.axql.currentResp()
			if !ok || resp.Total != 2 {
				t.Fatalf("q%d %dx%d: got total=%d (ok=%v), want 2 old sessions", qi+1, size[0], size[1], resp.Total, ok)
			}
			resLines := p.frameLines()
			resPlain := view.StripANSI(strings.Join(resLines, "\n"))
			if qi == 0 && (size[0] == 100 || size[0] == 40) {
				t.Logf("\n=== SCREENSHOT QUERY 1 RESULTS (%dx%d) ===\n%s", size[0], size[1], resPlain)
			}
			if len(resLines) > size[1] {
				t.Fatalf("q%d %dx%d: results height %d > rows %d", qi+1, size[0], size[1], len(resLines), size[1])
			}
			for i, ln := range resLines {
				if w := view.Width(ln); w > size[0] {
					t.Fatalf("q%d %dx%d: results line %d width %d > cols %d", qi+1, size[0], size[1], i, w, size[0])
				}
			}
			if !strings.Contains(resPlain, "[RESULTS]") || !strings.Contains(resPlain, "open (Enter)") || (size[0] >= 60 && !strings.Contains(resPlain, "apply (a)")) {
				t.Fatalf("q%d %dx%d: results missing badge or primary action:\n%s", qi+1, size[0], size[1], resPlain)
			}
		}
	}

	// 3. Resize mid-workspace and Ctrl-J multiline editing preserve state cleanly.
	p.sc.cols, p.sc.rows = 96, 26
	p.axql = axqlWorkspace{}
	p.axqlLastQuery = ""
	evs := append([]ev{{t: evRune, r: ';'}}, typeRunes("SELECT id, name")...)
	evs = append(evs, ev{t: evCtrl, r: 'j'})
	evs = append(evs, typeRunes("FROM sessions")...)
	evs = append(evs, ev{t: evResize}, ev{t: evCtrl, r: 'j'})
	evs = append(evs, typeRunes("WHERE harness = 'codex'")...)
	evs = append(evs, ev{t: evCtrl, r: 'r'}, ev{t: evEsc})
	_, frame := driveAXQLEvs(t, p, evs...)
	wantMulti := "SELECT id, name\nFROM sessions\nWHERE harness = 'codex'"
	if p.axqlLastQuery != wantMulti {
		t.Fatalf("Ctrl-J multiline query = %q, want %q", p.axqlLastQuery, wantMulti)
	}
	if !strings.Contains(frame, "rows 1-1 of 1") || !strings.Contains(frame, "stale-two") {
		t.Fatalf("Ctrl-R multiline run returned unexpected rows:\n%s", frame)
	}
}

func TestAXQLSanitizationC1MultilinePinnedGutterAndExactSessionLookup(t *testing.T) {
	// 1. 8-bit C1 CSI/OSC sequences and Unicode line separators are stripped/normalized cleanly.
	raw := "head\u009b31m\u009d52;c;SECRET\u009c\x1b]8;;https://bad\x1b\\mid\r\nline2\u2028line3\u2029tail\u202e"
	got := sanitizeAXQLDisplay(raw)
	if got != "headmid line2 line3 tail" {
		t.Fatalf("sanitizeAXQLDisplay = %q, want %q", got, "headmid line2 line3 tail")
	}
	if unterminated := sanitizeAXQLDisplay("ok\u009d52;c;leaked"); unterminated != "ok" {
		t.Fatalf("unterminated C1 OSC = %q, want %q", unterminated, "ok")
	}

	// 2. Pinned 2-cell selection gutter remains visible while panning horizontally on narrow multibyte tables.
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "日本語テスト𠮷-alpha", Harness: "claude", Dir: "/src/very/long/path/alpha", Last: now}},
		{Details: session.Details{ID: "s2", Name: "remote-bravo", Harness: "codex", Dir: "/src/bravo", Last: now}, Host: "peer1"},
		{Details: session.Details{ID: "s3", Name: "dup-host", Harness: "codex", Dir: "/src/c", Last: now}, Host: "peer2"},
		{Details: session.Details{ID: "pane-9", Name: "shell", Harness: "shell", Last: now}, NonAgent: true},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 40, 12

	p.axql = axqlWorkspace{
		open:        true,
		focused:     false,
		initialized: true,
		ed:          newAXQLEditor("SELECT id, name, dir FROM sessions"),
		results: []axqlResultSet{{
			stmt:      axql.StatementSlice{Text: "SELECT id, name, dir FROM sessions"},
			tableLeft: 12,
			pages: []service.AXQLResponse{{
				Kind:    string(axql.StmtSelect),
				Entity:  axql.EntitySessions,
				Columns: []string{"id", "name", "dir"},
				Rows: [][]any{
					{"s1", "日本語テスト𠮷\r\n\u009b31malpha", "/src/very/long/path/alpha"},
					{"s2", "bravo", "/src/bravo"},
				},
				Keys:        []string{"row:s1", "row:peer1/s2"},
				SessionKeys: []string{"s1", "peer1/s2"},
				Total:       2,
			}},
		}},
	}

	frame := p.frameLines()
	if len(frame) > 12 {
		t.Fatalf("narrow panned height %d > 12", len(frame))
	}
	sawGutter := false
	for i, ln := range frame {
		if w := view.Width(ln); w > 40 {
			t.Fatalf("narrow panned line %d width %d > 40: %q", i, w, view.StripANSI(ln))
		}
		if strings.Contains(view.StripANSI(ln), "› ") {
			sawGutter = true
		}
	}
	if !sawGutter {
		t.Fatalf("selected row gutter lost when horizontally panned:\n%s", view.StripANSI(strings.Join(frame, "\n")))
	}

	// 3. exactSessionForAXQLKey matches exact local and host-qualified keys only; never wrong host, non-agent, or stale.
	if sess, reason := p.exactSessionForAXQLKey("s1"); reason != "" || sess.ID != "s1" || sess.Host != "" {
		t.Fatalf("exact local lookup = (%+v, %q)", sess, reason)
	}
	if sess, reason := p.exactSessionForAXQLKey("peer1/s2"); reason != "" || sess.ID != "s2" || sess.Host != "peer1" {
		t.Fatalf("exact remote lookup = (%+v, %q)", sess, reason)
	}
	for _, badKey := range []string{"", "s2", "peer2/s2", "peer1/s1", "missing", "pane-9"} {
		if sess, reason := p.exactSessionForAXQLKey(badKey); reason == "" {
			t.Fatalf("exactSessionForAXQLKey(%q) unexpectedly matched %+v", badKey, sess)
		}
	}
	// Opening exact key populates normal picker Choice; stale key keeps draft & sets error without opening.
	p.axql.ed = newAXQLEditor("SELECT id FROM sessions -- keep draft")
	if p.openSessionByExactAXQLKey("missing") || len(p.choice.Picked) != 0 || p.axql.errText == "" || p.axql.ed.text != "SELECT id FROM sessions -- keep draft" {
		t.Fatalf("stale openSessionByExactAXQLKey did not fail cleanly preserving draft: choice=%+v err=%q draft=%q", p.choice.Picked, p.axql.errText, p.axql.ed.text)
	}
	if !p.openSessionByExactAXQLKey("peer1/s2") || len(p.choice.Picked) != 1 || session.Key(p.choice.Picked[0]) != "peer1/s2" {
		t.Fatalf("valid openSessionByExactAXQLKey failed: choice=%+v err=%q", p.choice.Picked, p.axql.errText)
	}
}

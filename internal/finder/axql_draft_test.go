package finder

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLTrueThreeModeEscVisualToNormalAndBadges(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 104, 28

	// 1. Opening AXQL starts in INSERT by default with truthful [INSERT] badge & hints.
	p.handle(ev{t: evRune, r: ';'})
	if !p.axql.open || !p.axql.focused {
		t.Fatal("AXQL did not open and focus inline editor")
	}
	if p.axql.ed.mode != axqlModeInsert || p.modeName() != "INSERT" {
		t.Fatalf("default mode = %v (%q), want INSERT", p.axql.ed.mode, p.modeName())
	}
	insertPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(insertPlain, "[INSERT]") || !strings.Contains(insertPlain, "normal (Esc)") {
		t.Fatalf("INSERT frame missing truthful badge/hints:\n%s", insertPlain)
	}

	// Type multiline worksheet text in INSERT.
	wantText := "SELECT id, name\nFROM sessions\nWHERE id = 's2'"
	for _, r := range wantText {
		if r == '\n' {
			p.handle(ev{t: evEnter})
		} else {
			p.handle(ev{t: evRune, r: r})
		}
	}
	if p.axql.ed.text != wantText {
		t.Fatalf("typed text = %q, want %q", p.axql.ed.text, wantText)
	}

	// 2. Esc from INSERT -> actual NORMAL mode (no selection, truthful [NORMAL] badge & hints).
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused {
		t.Fatal("Esc from INSERT unexpectedly closed editor")
	}
	if p.axql.ed.mode != axqlModeNormal || p.modeName() != "NORMAL" {
		t.Fatalf("mode after Esc from INSERT = %v (%q), want NORMAL", p.axql.ed.mode, p.modeName())
	}
	if p.axql.ed.hasIntentionalSelection() {
		t.Fatal("NORMAL mode unexpectedly had an active selection")
	}
	normalPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"[NORMAL]", "insert (i)", "select (v/V)", "close (Esc)"} {
		if !strings.Contains(normalPlain, want) {
			t.Fatalf("NORMAL frame missing %q:\n%s", want, normalPlain)
		}
	}

	// 3. Vim motions in NORMAL move caret without selecting.
	for _, r := range []rune{'g', 'l', 'j', '0', '$', 'k', 'h'} {
		p.handle(ev{t: evRune, r: r})
		if p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
			t.Fatalf("NORMAL motion %q unexpectedly entered visual/selection: mode=%v sel=%v", r, p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
		}
	}

	// 4. 'v' enters VISUAL; extend selection; Esc clears selection and returns
	// to ACTUAL NORMAL mode in ONE key, retaining exact text and caret, NEVER exiting!
	p.handle(ev{t: evRune, r: 'g'})
	p.handle(ev{t: evRune, r: 'v'})
	if p.axql.ed.mode != axqlModeVisual || p.modeName() != "VISUAL" {
		t.Fatalf("mode after 'v' = %v (%q), want VISUAL", p.axql.ed.mode, p.modeName())
	}
	for range 5 {
		p.handle(ev{t: evRune, r: 'l'})
	} // selects "SELECT"
	sel, ok := p.axql.ed.selectedText()
	if !ok || sel != "SELECT" {
		t.Fatalf("visual selection = %q (ok=%v), want %q", sel, ok, "SELECT")
	}
	visPlain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"[VISUAL]", "6 sel", "yank (y)", "run sel (Shift-Enter/^R)", "normal (Esc)"} {
		if !strings.Contains(visPlain, want) {
			t.Fatalf("VISUAL frame missing %q:\n%s", want, visPlain)
		}
	}
	caretBeforeEsc := p.axql.ed.cursor
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused {
		t.Fatal("Esc during active VISUAL selection closed or unfocused editor")
	}
	if p.axql.ed.mode != axqlModeNormal || p.modeName() != "NORMAL" {
		t.Fatalf("Esc during VISUAL did not return to NORMAL in one key: mode=%v (%q)", p.axql.ed.mode, p.modeName())
	}
	if p.axql.ed.hasIntentionalSelection() {
		t.Fatal("Esc during VISUAL left active selection")
	}
	if _, _, hasRange := p.axql.ed.selectionRange(); hasRange {
		t.Fatal("Esc during VISUAL left selectionRange active")
	}
	if p.axql.ed.text != wantText {
		t.Fatalf("Esc during VISUAL mutated text: got %q, want %q", p.axql.ed.text, wantText)
	}
	if p.axql.ed.cursor != caretBeforeEsc {
		t.Fatalf("Esc during VISUAL moved caret: got %d, want %d", p.axql.ed.cursor, caretBeforeEsc)
	}

	// 5. Linewise 'V' selection -> extend down -> Esc also returns to NORMAL in one key, retaining text & caret.
	p.handle(ev{t: evRune, r: 'V'})
	p.handle(ev{t: evRune, r: 'j'})
	if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.visualLine {
		t.Fatal("V+j did not enter linewise VISUAL mode")
	}
	lineCaret := p.axql.ed.cursor
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("Esc during linewise VISUAL failed: open=%v focused=%v mode=%v", p.axql.open, p.axql.focused, p.axql.ed.mode)
	}
	if p.axql.ed.hasIntentionalSelection() || p.axql.ed.text != wantText || p.axql.ed.cursor != lineCaret {
		t.Fatalf("Esc during linewise VISUAL broke state: sel=%v cursor=%d (want %d)", p.axql.ed.hasIntentionalSelection(), p.axql.ed.cursor, lineCaret)
	}

	// 6. 'i' from NORMAL enters INSERT at exact caret without losing text; Esc -> NORMAL -> 'v' + 'G$' -> Shift+Enter runs selection!
	p.handle(ev{t: evRune, r: 'i'})
	if p.axql.ed.mode != axqlModeInsert || p.axql.ed.cursor != lineCaret {
		t.Fatalf("'i' from NORMAL failed: mode=%v cursor=%d (want %d)", p.axql.ed.mode, p.axql.ed.cursor, lineCaret)
	}
	p.handle(ev{t: evEsc}) // NORMAL
	p.handle(ev{t: evRune, r: 'g'})
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'G'})
	p.handle(ev{t: evRune, r: '$'})
	driveAXQLEvs(t, p, ev{t: evShiftEnter})
	if !p.axqlResultsActive() || p.axql.focused {
		t.Fatalf("Shift+Enter selection-run failed: results=%v focused=%v err=%q", p.axqlResultsActive(), p.axql.focused, p.axql.errText)
	}
	if resp, ok := p.axql.currentResp(); !ok || len(resp.Rows) != 1 || resp.Rows[0][0] != "s2" {
		t.Fatalf("unexpected selection-run rows: ok=%v rows=%v", ok, resp.Rows)
	}

	// 7. Re-enter editor ('i'), Esc -> NORMAL shows "results (Esc)"; Esc from NORMAL returns focus to results keeping editor open.
	p.handle(ev{t: evRune, r: 'i'})
	p.handle(ev{t: evEsc})
	if p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("expected NORMAL mode, got %v", p.axql.ed.mode)
	}
	if plain := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(plain, "results (Esc)") {
		t.Fatalf("NORMAL hint with active results missing 'results (Esc)':\n%s", plain)
	}
	p.handle(ev{t: evEsc})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() {
		t.Fatalf("Esc from NORMAL with results active should return focus to results keeping editor open: open=%v focused=%v results=%v", p.axql.open, p.axql.focused, p.axqlResultsActive())
	}

	// 8. 'q' from AXQL results backs out to native Sessions picker; then Esc from NORMAL with no results closes editor; 'q' from native picker quits!
	if quit := p.handle(ev{t: evRune, r: 'q'}); quit {
		t.Fatal("'q' from AXQL results should dismiss results, not quit picker")
	}
	if p.axqlResultsActive() || p.axql.open {
		t.Fatalf("'q' did not dismiss AXQL results/editor: results=%v open=%v", p.axqlResultsActive(), p.axql.open)
	}
	p.handle(ev{t: evRune, r: ';'})
	p.handle(ev{t: evEsc}) // NORMAL
	if quit := p.handle(ev{t: evEsc}); quit {
		t.Fatal("Esc from NORMAL should close editor, not quit picker")
	}
	if p.axql.open {
		t.Fatal("Esc from NORMAL with no selection and no results did not close editor")
	}
	if quit := p.handle(ev{t: evRune, r: 'q'}); !quit {
		t.Fatal("'q' from native picker did not quit")
	}
}

func TestAXQLNormalMotionAndEmptyVisualRun(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	p.handle(ev{t: evRune, r: ';'})
	if err := p.axql.ed.setText("SELECT id\n\nFROM sessions"); err != nil {
		t.Fatal(err)
	}
	p.handle(ev{t: evEsc})
	for _, r := range "gjV" {
		p.handle(ev{t: evRune, r: r})
	}
	p.handle(ev{t: evCtrl, r: 'r'})
	if !strings.Contains(p.axql.errText, "Selection contains no executable") || p.axql.inFlight {
		t.Fatalf("blank line must not execute the surrounding query: %q", p.axql.errText)
	}
	if err := p.axql.ed.setText("SELECT id\nFROM\nsessions"); err != nil {
		t.Fatal(err)
	}
	p.handle(ev{t: evEsc})
	for _, r := range "g$jx" {
		p.handle(ev{t: evRune, r: r})
	}
	if got := p.axql.ed.text; got != "SELECT id\nFRO\nsessions" {
		t.Fatalf("Normal delete after vertical motion joined lines: %q", got)
	}
}

func TestAXQLDraftPersistZeroPerKeyIOAndEmptyClear(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	sharedRoot := t.TempDir()
	stateDir := filepath.Join(sharedRoot, "state")
	configDir := filepath.Join(sharedRoot, "config")

	newPickerInSharedEnv := func() (*picker, *int) {
		t.Helper()
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("XDG_CONFIG_HOME", configDir)
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		fx := newAXQLFixture(t, sessions, nil)
		// newAXQLFixture creates its own temp root; override back to shared env for reopen testing.
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("XDG_CONFIG_HOME", configDir)
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		var execCalls int
		orig := fx.picker.AXQL
		fx.picker.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
			execCalls++
			return orig(ctx, req, allowWrite)
		}
		return fx.picker, &execCalls
	}

	draftFile := filepath.Join(stateDir, "ax", axqlDraftFilename)

	// 1. Open AXQL and type a multiline draft key-by-key -> ZERO per-key disk I/O!
	p1, exec1 := newPickerInSharedEnv()
	p1.handle(ev{t: evRune, r: ';'})
	draft1 := "SELECT id, name\nFROM sessions\n-- multiline draft\nLIMIT 5"
	for _, r := range draft1 {
		if r == '\n' {
			p1.handle(ev{t: evEnter})
		} else {
			p1.handle(ev{t: evRune, r: r})
		}
		if _, err := os.Stat(draftFile); !os.IsNotExist(err) {
			t.Fatalf("draft file was written during per-keystroke typing (rune %q)", r)
		}
	}
	// Move cursor into the middle before closing so we verify cursor persistence too.
	p1.handle(ev{t: evLeft})
	p1.handle(ev{t: evLeft})
	wantCursor := p1.axql.ed.cursor

	// Quit picker (via finish) -> flushes draft to private state dir, NEVER config or queries!
	p1.finish()
	if *exec1 != 0 {
		t.Fatalf("typing/quitting unexpectedly executed AXQL %d times", *exec1)
	}
	if _, err := os.Stat(draftFile); err != nil {
		t.Fatalf("draft file missing after quit: %v", err)
	}
	if _, err := os.Stat(filepath.Join(configDir, "ax", "queries")); !os.IsNotExist(err) {
		t.Fatalf("draft leaked into reusable config/queries directory")
	}

	// 2. Reopen brand new picker -> AXQL restores exact multiline draft & cursor WITHOUT execution!
	p2, exec2 := newPickerInSharedEnv()
	p2.handle(ev{t: evRune, r: ';'})
	if p2.axql.ed.text != draft1 {
		t.Fatalf("reopened draft = %q, want %q", p2.axql.ed.text, draft1)
	}
	if p2.axql.ed.cursor != wantCursor {
		t.Fatalf("reopened cursor = %d, want %d", p2.axql.ed.cursor, wantCursor)
	}
	if p2.axql.ed.mode != axqlModeInsert {
		t.Fatalf("reopened mode = %v, want INSERT", p2.axql.ed.mode)
	}
	if *exec2 != 0 || p2.axqlResultsActive() {
		t.Fatalf("reopening AXQL unexpectedly executed query: calls=%d results=%v", *exec2, p2.axqlResultsActive())
	}

	p2.handle(ev{t: evLeft})
	p2.finish()
	p2, _ = newPickerInSharedEnv()
	p2.handle(ev{t: evRune, r: ';'})
	if p2.axql.ed.cursor != wantCursor-1 || p2.axql.ed.text != draft1 {
		t.Fatalf("cursor-only change not restored: %d, %q", p2.axql.ed.cursor, p2.axql.ed.text)
	}

	// Typing more in p2 must NOT touch disk until close/exit.
	fiBefore, err := os.Stat(draftFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range " -- extra" {
		p2.handle(ev{t: evRune, r: r})
	}
	fiDuring, err := os.Stat(draftFile)
	if err != nil {
		t.Fatal(err)
	}
	if fiDuring.Size() != fiBefore.Size() || !fiDuring.ModTime().Equal(fiBefore.ModTime()) {
		t.Fatalf("draft file changed on disk during keystroke typing: before=(%d,%v) during=(%d,%v)", fiBefore.Size(), fiBefore.ModTime(), fiDuring.Size(), fiDuring.ModTime())
	}

	// 3. Intentional empty clear persists across reopen!
	p2.handle(ev{t: evEsc})
	p2.handle(ev{t: evRune, r: 'g'})
	p2.handle(ev{t: evRune, r: 'V'})
	p2.handle(ev{t: evRune, r: 'G'})
	p2.handle(ev{t: evRune, r: 'd'})
	if p2.axql.ed.text != "" {
		t.Fatalf("expected empty buffer after V+G+d, got %q", p2.axql.ed.text)
	}
	p2.handle(ev{t: evEsc}) // close editor -> persists empty clear
	p2.finish()

	p3, exec3 := newPickerInSharedEnv()
	p3.handle(ev{t: evRune, r: ';'})
	if p3.axql.ed.text != "" {
		t.Fatalf("intentional empty clear did not persist on reopen: got %q, want empty", p3.axql.ed.text)
	}
	if *exec3 != 0 {
		t.Fatalf("empty reopen executed AXQL %d times", *exec3)
	}
}

func TestAXQLDraftRobustAcrossExitPathsAndNamedViews(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	sharedRoot := t.TempDir()
	stateDir := filepath.Join(sharedRoot, "state")

	makePicker := func() *picker {
		t.Helper()
		fx := newAXQLFixture(t, sessions, nil)
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(sharedRoot, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		return fx.picker
	}
	assertRestores := func(want string) {
		t.Helper()
		p := makePicker()
		p.handle(ev{t: evRune, r: ';'})
		if p.axql.ed.text != want {
			t.Fatalf("reopened draft = %q, want %q", p.axql.ed.text, want)
		}
	}

	// Path A: Edit in AXQL -> hide AXQL -> visit Session via Enter!
	pA := makePicker()
	pA.handle(ev{t: evRune, r: ';'})
	for _, r := range "SELECT id\nFROM sessions -- hidden-visit" {
		if r == '\n' {
			pA.handle(ev{t: evEnter})
		} else {
			pA.handle(ev{t: evRune, r: r})
		}
	}
	pA.handle(ev{t: evEsc})          // NORMAL
	pA.handle(ev{t: evRune, r: ';'}) // hide AXQL
	if pA.axql.open {
		t.Fatal("AXQL did not hide editor")
	}
	if done := pA.handle(ev{t: evEnter}); !done {
		t.Fatal("Enter on native session did not trigger visit")
	}
	chA := pA.finish()
	if len(chA.Picked) != 1 || chA.Picked[0].ID != "s1" {
		t.Fatalf("visited session = %+v, want s1", chA.Picked)
	}
	assertRestores("SELECT id\nFROM sessions -- hidden-visit")

	// Path B: Edit in AXQL -> Ctrl-C from INSERT -> draft persists!
	pB := makePicker()
	pB.handle(ev{t: evRune, r: ';'})
	pB.handle(ev{t: evRune, r: ' '})
	for _, r := range "-- ctrlc" {
		pB.handle(ev{t: evRune, r: r})
	}
	pB.handle(ev{t: evCtrlC})
	if pB.axql.open {
		t.Fatal("Ctrl-C did not close editor")
	}
	assertRestores("SELECT id\nFROM sessions -- hidden-visit -- ctrlc")

	// Path C: Edit in AXQL -> run Shift+Enter -> open Session directly from AXQL results!
	pC := makePicker()
	pC.handle(ev{t: evRune, r: ';'})
	pC.handle(ev{t: evEsc})
	pC.handle(ev{t: evRune, r: 'g'})
	pC.handle(ev{t: evRune, r: 'V'})
	pC.handle(ev{t: evRune, r: 'G'})
	pC.handle(ev{t: evRune, r: 'c'})
	for _, r := range "SELECT id, name FROM sessions WHERE id = 's2'" {
		pC.handle(ev{t: evRune, r: r})
	}
	driveAXQLEvs(t, pC, ev{t: evShiftEnter})
	if !pC.axqlResultsActive() {
		t.Fatalf("expected AXQL results, err=%q", pC.axql.errText)
	}
	if done := pC.handle(ev{t: evEnter}); !done {
		t.Fatal("Enter on AXQL session result did not open session")
	}
	chC := pC.finish()
	if len(chC.Picked) != 1 || chC.Picked[0].ID != "s2" {
		t.Fatalf("opened AXQL session = %+v, want s2", chC.Picked)
	}
	assertRestores("SELECT id, name FROM sessions WHERE id = 's2'")

	// Path D: Named view apply MUST NOT clobber the user's AXQL worksheet draft!
	pD := makePicker()
	pD.axql.results = []axqlResultSet{{
		stmtIndex: 0,
		stmtTotal: 1,
		stmt:      axql.StatementSlice{Text: "SELECT id FROM sessions WHERE harness = 'claude'"},
		sources:   []string{"sessions"},
		named:     &namedViewMeta{viewID: "claude_only", label: "Claude Only", entity: "sessions"},
		pages: []service.AXQLResponse{{
			Columns:     []string{"id"},
			Rows:        [][]any{{"s1"}},
			SessionKeys: []string{session.Key(sessions[0])},
		}},
	}}
	pD.finishApplyAXQLFilter(pD.axql.activeResult(), []string{session.Key(sessions[0])})
	pD.finish()
	assertRestores("SELECT id, name FROM sessions WHERE id = 's2'")
}

func TestAXQLDraftConcurrencyNoClobber(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	sharedRoot := t.TempDir()
	stateDir := filepath.Join(sharedRoot, "state")

	makePicker := func() *picker {
		t.Helper()
		fx := newAXQLFixture(t, sessions, nil)
		t.Setenv("HOME", sharedRoot)
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(sharedRoot, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(sharedRoot, "data"))
		return fx.picker
	}
	readDiskQuery := func() string {
		t.Helper()
		st, ok, err := loadAXQLDraftFile()
		if err != nil || !ok {
			t.Fatalf("loadAXQLDraftFile() = (%+v, %v, %v)", st, ok, err)
		}
		return st.Query
	}

	// Seed initial draft Rev 1.
	seed := makePicker()
	seed.handle(ev{t: evRune, r: ';'})
	for _, r := range "SELECT 'initial'" {
		seed.handle(ev{t: evRune, r: r})
	}
	seed.finish()
	if got := readDiskQuery(); got != "SELECT 'initial'" {
		t.Fatalf("seeded draft = %q", got)
	}

	// Case 1: Untouched simultaneous picker A opens AXQL (reads Rev 1), picker B edits & saves Rev 2,
	// picker A closes AXQL and quits without editing -> MUST NOT clobber Rev 2!
	pA := makePicker()
	pB := makePicker()
	pA.handle(ev{t: evRune, r: ';'})
	pB.handle(ev{t: evRune, r: ';'})
	pB.handle(ev{t: evCtrl, r: 'u'})
	for _, r := range "SELECT 'from-B-newer'" {
		pB.handle(ev{t: evRune, r: r})
	}
	pB.finish()
	if got := readDiskQuery(); got != "SELECT 'from-B-newer'" {
		t.Fatalf("after pB save = %q", got)
	}
	// pA never edited (only navigated/closed) -> must not overwrite pB!
	pA.handle(ev{t: evEsc})
	pA.handle(ev{t: evRune, r: 'h'})
	pA.handle(ev{t: evEsc})
	pA.finish()
	if got := readDiskQuery(); got != "SELECT 'from-B-newer'" {
		t.Fatalf("untouched picker A clobbered picker B draft: got %q", got)
	}

	// Case 2: Older simultaneous picker C edits at T1 (unflushed), picker D edits at T2 > T1 and saves,
	// then picker C exits -> picker C's older edit MUST NOT clobber picker D's newer draft!
	pC := makePicker()
	pD := makePicker()
	pC.handle(ev{t: evRune, r: ';'})
	pD.handle(ev{t: evRune, r: ';'})
	pC.handle(ev{t: evCtrl, r: 'u'})
	for _, r := range "SELECT 'stale-C'" {
		pC.handle(ev{t: evRune, r: r})
	}
	// Advance time strictly so D's edit timestamp is newer than C's.
	time.Sleep(2 * time.Millisecond)
	pD.handle(ev{t: evCtrl, r: 'u'})
	for _, r := range "SELECT 'newer-D'" {
		pD.handle(ev{t: evRune, r: r})
	}
	pD.finish()
	if got := readDiskQuery(); got != "SELECT 'newer-D'" {
		t.Fatalf("after pD save = %q", got)
	}
	pC.finish()
	if got := readDiskQuery(); got != "SELECT 'newer-D'" {
		t.Fatalf("older simultaneous picker C clobbered newer picker D draft: got %q", got)
	}

	// Case 3: Genuinely newer edit from already-open picker E wins cleanly!
	pE := makePicker()
	pE.handle(ev{t: evRune, r: ';'})
	time.Sleep(2 * time.Millisecond)
	pE.handle(ev{t: evCtrl, r: 'u'})
	for _, r := range "SELECT 'newest-E'" {
		pE.handle(ev{t: evRune, r: r})
	}
	pE.finish()
	if got := readDiskQuery(); got != "SELECT 'newest-E'" {
		t.Fatalf("genuinely newer edit from pE did not win: got %q", got)
	}
}

func TestAXQLDraftMalformedMissingOversizeAndUnwritable(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}

	// 1. Missing draft file -> opens empty cleanly.
	fxMissing := newAXQLFixture(t, sessions, nil)
	fxMissing.picker.handle(ev{t: evRune, r: ';'})
	if fxMissing.picker.axql.ed.text != "" {
		t.Fatalf("missing draft should open empty, got %q", fxMissing.picker.axql.ed.text)
	}

	// 2. Malformed / wrong version / invalid UTF-8 / oversize file / oversize query -> safely ignored, then healed on edit.
	oversizeQuery, _ := json.Marshal(axqlDraftState{
		Version:  axqlDraftSchemaVersion,
		Query:    strings.Repeat("a", axql.DefaultLimits().MaxQueryBytes+100),
		Revision: 1,
	})
	cases := []struct {
		name string
		data []byte
	}{
		{name: "empty", data: []byte{}},
		{name: "broken_json", data: []byte("{not-json")},
		{name: "invalid_utf8", data: []byte{0xff, 0xfe, 0x00}},
		{name: "wrong_version", data: []byte(`{"version":99,"query":"SELECT 1","revision":1}`)},
		{name: "oversize_file", data: []byte(strings.Repeat(" ", axqlDraftMaxFileBytes+32))},
		{name: "oversize_query", data: oversizeQuery},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "state")
			axStateDir := filepath.Join(stateDir, "ax")
			if err := os.MkdirAll(axStateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			draftPath := filepath.Join(axStateDir, axqlDraftFilename)
			if err := os.WriteFile(draftPath, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			fx := newAXQLFixture(t, sessions, nil)
			t.Setenv("XDG_STATE_HOME", stateDir)
			p := fx.picker
			p.handle(ev{t: evRune, r: ';'})
			if p.axql.ed.text != "" {
				t.Fatalf("%s: expected empty buffer on corrupt draft, got %q", tc.name, p.axql.ed.text)
			}
			// Editing and exiting heals the corrupt file cleanly.
			for _, r := range "SELECT id FROM sessions" {
				p.handle(ev{t: evRune, r: r})
			}
			p.finish()
			st, ok, err := loadAXQLDraftFile()
			if err != nil || !ok || st.Query != "SELECT id FROM sessions" {
				t.Fatalf("%s: healed draft = (%+v, %v, %v)", tc.name, st, ok, err)
			}
		})
	}

	// 3. Unwritable state path (regular file blocking $XDG_STATE_HOME/ax) -> never crashes or blocks exit!
	t.Run("blocked_state_dir", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "ax"), []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		fx := newAXQLFixture(t, sessions, nil)
		t.Setenv("XDG_STATE_HOME", stateDir)
		p := fx.picker
		p.handle(ev{t: evRune, r: ';'})
		for _, r := range "SELECT 1" {
			p.handle(ev{t: evRune, r: r})
		}
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evEsc})
		p.finish()
		if p.axqlLastQuery != "SELECT 1" {
			t.Fatalf("in-memory draft lost when disk unwritable: %q", p.axqlLastQuery)
		}
	})
}

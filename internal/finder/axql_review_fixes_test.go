package finder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLBusyEOFNoSpinOrRedrawFlood(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	var canceled atomic.Bool
	p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		<-ctx.Done()
		canceled.Store(true)
		// Hold briefly after cancel to expose any closed-channel busy-spin/redraw flood.
		time.Sleep(60 * time.Millisecond)
		return service.AXQLResponse{}, ctx.Err()
	})
	p.axqlBusyDelay = 10 * time.Millisecond
	openInlineAXQL(p, "SELECT role, content FROM messages")
	p.sc.events = make(chan ev, 16)
	pw := attachPipeWatcher(t, p)

	done := make(chan error, 1)
	go func() {
		done <- p.runEventLoop(nil, func(Choice) error { return nil })
	}()

	p.sc.events <- ev{t: evShiftEnter}
	pw.waitContains(t, "Loading transcripts…", 2*time.Second)

	pw.mu.Lock()
	beforeBytes := pw.buf.Len()
	pw.mu.Unlock()

	close(p.sc.events)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runEventLoop returned error on EOF: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runEventLoop hung on closed events channel during busy AXQL query")
	}
	if !canceled.Load() {
		t.Fatal("closed events channel did not cancel in-flight AXQL query")
	}
	pw.mu.Lock()
	deltaBytes := pw.buf.Len() - beforeBytes
	pw.mu.Unlock()
	if deltaBytes > 64*1024 {
		t.Fatalf("closed events channel triggered redraw flood during unwind: %d bytes written", deltaBytes)
	}
}

func TestAXQLUnfocusedPasteAndSubdialogSafety(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live}},
	})
	p := fx.picker
	p.sc.cols, p.sc.rows = 110, 30

	locA := historyLocation("work", "api")
	inv := mux.Inventory{
		Scope: "tmux:paste-safety",
		Windows: map[string]mux.LocationRecord{
			locA.Key(): {Location: locA},
		},
		LiveSessions: map[string]mux.Pane{
			"s1": {Location: locA},
		},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.recompute()

	// 1. Switch to AX, enter native filter ('i'), paste text.
	openInlineAXQL(p, "SELECT id FROM sessions")
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: ';'})
	p.handle(ev{t: evRune, r: 'i'})
	if p.mode != mFilter || p.axql.focused {
		t.Fatalf("expected native filter mode with unfocused editor: mode=%d focused=%v", p.mode, p.axql.focused)
	}
	for _, e := range append(append([]ev{{t: evPasteStart}}, typeRunes("alpha\r")...), ev{t: evPasteEnd}) {
		p.handle(e)
	}
	if p.axql.focused || p.axql.ed.text != "SELECT id FROM sessions" {
		t.Fatalf("unfocused paste hijacked AXQL editor: focused=%v text=%q", p.axql.focused, p.axql.ed.text)
	}
	if p.query != "alpha" || p.mode != mFilter {
		t.Fatalf("native filter paste corrupted query/mode: query=%q mode=%d", p.query, p.mode)
	}

	// Ctrl-C in native mFilter with unfocused open editor must not close AXQL leaving mFilter stuck.
	if quit := p.handle(ev{t: evCtrlC}); !quit {
		t.Fatalf("expected Ctrl-C in native filter mode to exit rather than leaving mFilter stuck: open=%v mode=%d", p.axql.open, p.mode)
	}
	p.enter(mNormal)

	// 2. Locations filter typing while AXQL editor is open & unfocused receives paste safely.
	p.handle(ev{t: evRune, r: ';'})
	p.focusLocations()
	p.handle(ev{t: evRune, r: '/'})
	for _, e := range append(append([]ev{{t: evPasteStart}}, typeRunes("api\r")...), ev{t: evPasteEnd}) {
		p.handle(e)
	}
	if p.locations.query != "api" || p.axql.ed.text != "SELECT id FROM sessions" || p.axql.focused {
		t.Fatalf("Locations paste misrouted: locQuery=%q sql=%q axqlFocused=%v", p.locations.query, p.axql.ed.text, p.axql.focused)
	}
	p.locations.query, p.locations.typing, p.locations.focused = "", false, false

	// 3. Pending UPDATE in Results: stray paste in Results and inside '?' help must never fire 'y'/'q'.
	var confirmed atomic.Bool
	p.confirmFn = func(string) bool {
		confirmed.Store(true)
		return true
	}
	p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:            string(axql.StmtUpdate),
			Entity:          axql.EntitySessions,
			Columns:         []string{"id"},
			Rows:            [][]any{{"s2"}},
			Keys:            []string{"s2"},
			Total:           1,
			RequiresConfirm: true,
			Confirm:         "tok-paste",
			Preview:         "Archive 1 session",
		}, nil
	}
	openInlineAXQL(p, "UPDATE sessions SET status = 'archived' WHERE id = 's2'")
	p.handle(ev{t: evShiftEnter})
	if !p.axqlResultsActive() || p.axql.focused {
		t.Fatalf("expected UPDATE results focused: active=%v focused=%v", p.axqlResultsActive(), p.axql.focused)
	}
	for _, e := range []ev{{t: evPasteStart}, {t: evRune, r: 'y'}, {t: evRune, r: 'q'}, {t: evEnter}, {t: evPasteEnd}} {
		p.handle(e)
	}
	if confirmed.Load() || !p.axqlResultsActive() {
		t.Fatalf("paste in Results triggered confirm or dismissed results: confirmed=%v active=%v", confirmed.Load(), p.axqlResultsActive())
	}

	// Paste inside '?' help must not close help and leak 'y'/'q' into Results.
	p.sc.events = make(chan ev, 16)
	p.sc.events <- ev{t: evPasteStart}
	p.sc.events <- ev{t: evRune, r: 'y'}
	p.sc.events <- ev{t: evRune, r: 'q'}
	p.sc.events <- ev{t: evPasteEnd}
	p.sc.events <- ev{t: evEsc} // close help cleanly
	p.handle(ev{t: evRune, r: '?'})
	if confirmed.Load() || !p.axqlResultsActive() || len(p.sc.events) != 0 {
		t.Fatalf("paste inside help leaked into Results: confirmed=%v active=%v remEvs=%d", confirmed.Load(), p.axqlResultsActive(), len(p.sc.events))
	}

	// 4. Help opened from results suspends and restores editor modes.
	p.dismissAXQLResults()
	outPath := filepath.Join(t.TempDir(), "modes.out")
	outFile, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { outFile.Close() })
	p.sc.out = outFile
	p.handle(ev{t: evRune, r: ';'}) // push 1
	p.handle(ev{t: evShiftEnter})
	p.sc.events = make(chan ev, 4)
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: '?'})
	if !p.sc.editorKeys || !p.sc.paste {
		t.Fatalf("editor modes were not restored after native popup: editorKeys=%v paste=%v", p.sc.editorKeys, p.sc.paste)
	}
	p.closeAXQLEditor()
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	seq := string(raw)
	if pushes, pops := strings.Count(seq, kittyKeyboardPush), strings.Count(seq, kittyKeyboardPop); pushes != 2 || pops != 2 {
		t.Fatalf("unbalanced kitty push/pop around native popup: push=%d pop=%d", pushes, pops)
	}
}

func TestAXQLPendingEvsFIFOAndHoldTimerGating(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "pi", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
	}
	resp := service.AXQLResponse{
		Kind:        string(axql.StmtSelect),
		Entity:      axql.EntityMessages,
		Columns:     []string{"role", "content"},
		Rows:        [][]any{{"user", "one"}, {"user", "two"}, {"user", "three"}},
		Keys:        []string{"m1", "m2", "m3"},
		SessionKeys: []string{"s1", "s2", "s3"},
		Total:       3,
		PageSize:    25,
	}

	release := make(chan struct{})
	p := newIsolatedMessagePicker(t, sessions, func(ctx context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		select {
		case <-release:
			return resp, nil
		case <-ctx.Done():
			return service.AXQLResponse{}, ctx.Err()
		}
	})
	p.axqlBusyDelay = 10 * time.Millisecond
	openInlineAXQL(p, "SELECT role, content FROM messages")
	p.sc.events = make(chan ev, 16)
	p.sc.tsp = true
	// Arm a synthetic TSP hold before launch to verify startAXQLAsync cancels it.
	p.holdKey = 'j'
	p.holdUntil = time.Now().Add(time.Second)
	p.holdTimer = time.NewTimer(5 * time.Millisecond)
	t.Cleanup(func() { p.stopHold() })

	pw := attachPipeWatcher(t, p)
	done := make(chan Choice, 1)
	go func() {
		var chosen Choice
		_ = p.runEventLoop(nil, func(c Choice) error { chosen = c; return nil })
		done <- chosen
	}()

	p.sc.events <- ev{t: evShiftEnter}
	pw.waitContains(t, "Loading transcripts…", 2*time.Second)
	// Queue [j, Enter] while busy -> both land in pendingEvs.
	p.sc.events <- ev{t: evRune, r: 'j'}
	p.sc.events <- ev{t: evEnter}
	// Give busy loop a brief moment to read [j, Enter] into pendingEvs, then
	// release and immediately push a trailing 'k' onto sc.events.
	time.Sleep(25 * time.Millisecond)
	close(release)
	p.sc.events <- ev{t: evRune, r: 'k'}

	select {
	case chosen := <-done:
		// Strict FIFO: [j, Enter] from pendingEvs opens s2 BEFORE trailing 'k' on sc.events.
		if len(chosen.Picked) != 1 || session.Key(chosen.Picked[0]) != "s2" {
			t.Fatalf("pendingEvs reordered ahead of sc.events: picked=%+v, want s2", chosen.Picked)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pendingEvs FIFO replay")
	}
	if p.holdKey != 0 {
		t.Fatalf("in-flight AXQL did not stop TSP hold: holdKey=%q", p.holdKey)
	}
}

func TestAXQLPreviewRestoreNoStaleFlashAndExplicitLayoutReflow(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live}},
	})
	p := fx.picker
	p.sc.cols, p.sc.rows = 120, 32
	p.previewReady = make(chan previewResult, 4)

	// Pre-populate native preview cache for s1 so interactive mode has a hot cache hit.
	cachedS1 := previewResult{
		previewID: previewID{key: "s1"},
		rev:       previewRevisionFor(sessions[0]),
		lines:     []string{"native s1 transcript line"},
	}
	cachedS1.rev.identity = previewSource(p.View, sessions[0])
	p.cachePreview(cachedS1)
	p.usePreview(cachedS1)

	locA := historyLocation("work", "api")
	inv := mux.Inventory{
		Scope:        "tmux:reflow",
		Windows:      map[string]mux.LocationRecord{locA.Key(): {Location: locA}},
		LiveSessions: map[string]mux.Pane{"s1": {Location: locA}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.recompute()

	longVal := strings.Repeat("wordwrap ", 12)
	p.AXQL = func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "title"},
			Rows:        [][]any{{"s1", longVal}, {"s2", "short"}},
			Keys:        []string{"s1", "s2"},
			SessionKeys: []string{"s1", "s2"},
			Total:       2,
		}, nil
	}

	openInlineAXQL(p, "SELECT id, title FROM sessions")
	p.handle(ev{t: evShiftEnter})
	if !strings.Contains(view.StripANSI(strings.Join(p.preview, "\n")), "sessions · row 1/2") {
		t.Fatalf("expected AXQL detail preview, got %v", p.preview)
	}

	assertPreviewWrappedWithin := func(label string) {
		t.Helper()
		w := p.axqlPreviewWidth()
		for i, ln := range p.preview {
			if got := view.Width(ln); got > w {
				t.Fatalf("%s: preview line %d width %d > preview width %d: %q", label, i, got, w, view.StripANSI(ln))
			}
		}
	}

	// Layout toggle ('|'): side-by-side narrows preview and resets rs.tableLeft.
	p.axql.activeResult().tableLeft = 12
	p.handle(ev{t: evRune, r: '|'})
	if p.axql.activeResult().tableLeft != 0 {
		t.Fatalf("toggleLayout did not reset AXQL tableLeft: %d", p.axql.activeResult().tableLeft)
	}
	assertPreviewWrappedWithin("side-by-side toggle")

	// Divider drag in side-by-side narrows preview further and reflows immediately.
	g := p.geometry()
	p.resizeDivider(g.divider.x+10, g.divider.y)
	assertPreviewWrappedWithin("side-by-side resizeDivider")

	// Sidebar width change, fit toggle, and sidebar toggle all reflow AXQL preview.
	p.setSidebarWidth(g.header.x + 8)
	assertPreviewWrappedWithin("setSidebarWidth")
	p.toggleLocationsFit()
	assertPreviewWrappedWithin("toggleLocationsFit on")
	p.toggleLocationsFit()
	assertPreviewWrappedWithin("toggleLocationsFit off")
	p.handle(ev{t: evRune, r: 'B'})
	assertPreviewWrappedWithin("toggleLocations hide")
	p.handle(ev{t: evRune, r: 'B'})
	assertPreviewWrappedWithin("toggleLocations show")

	// 1. Esc dismiss in interactive mode (previewReady != nil) must restore cached native preview immediately.
	p.handle(ev{t: evEsc})
	joined := view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(joined, "native s1 transcript line") || strings.Contains(joined, "sessions · row 1/2") {
		t.Fatalf("Esc dismiss left stale AXQL preview instead of restoring cached native preview:\n%s", joined)
	}

	// 2. Apply ('a') must also restore native preview immediately without stale AXQL lines.
	openInlineAXQL(p, "SELECT id, title FROM sessions")
	p.handle(ev{t: evShiftEnter})
	p.handle(ev{t: evRune, r: 'a'})
	joined = view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(joined, "native s1 transcript line") || strings.Contains(joined, "sessions · row 1/2") {
		t.Fatalf("apply ('a') left stale AXQL preview:\n%s", joined)
	}
	p.clearAXQLFilter()

	// 3. Uncached Session dismiss must show loading placeholder, never stale AXQL lines.
	p.previewCache = map[previewID]previewResult{}
	p.previewLRU = nil
	p.previewElems = nil
	openInlineAXQL(p, "SELECT id, title FROM sessions")
	p.handle(ev{t: evShiftEnter})
	p.handle(ev{t: evEsc})
	joined = view.StripANSI(strings.Join(p.preview, "\n"))
	if strings.Contains(joined, "sessions · row 1/2") || !strings.Contains(joined, "loading preview") {
		t.Fatalf("uncached Esc dismiss left stale AXQL preview:\n%s", joined)
	}

	// 4. Loading a saved query (Ctrl-O) clears AXQL results and restores native preview immediately.
	if err := queryfile.Save("saved_reflow", "SELECT id FROM sessions", true); err != nil {
		t.Fatal(err)
	}
	p.cachePreview(cachedS1)
	openInlineAXQL(p, "SELECT id, title FROM sessions")
	p.handle(ev{t: evShiftEnter})
	p.sc.events = make(chan ev, 4)
	p.sc.events <- ev{t: evEnter}
	p.loadSavedAXQLQuery()
	joined = view.StripANSI(strings.Join(p.preview, "\n"))
	if !strings.Contains(joined, "native s1 transcript line") || strings.Contains(joined, "sessions · row 1/2") {
		t.Fatalf("loadSavedAXQLQuery left stale AXQL preview:\n%s", joined)
	}
}

func TestAXQLHiddenEditorErrorsVisibleOnNarrowSidebarToolbar(t *testing.T) {
	now := time.Now().UTC()
	var sessions []session.Session
	for i := 1; i <= 10; i++ {
		sessions = append(sessions, session.Session{
			Details: session.Details{ID: fmt.Sprintf("s%d", i), Name: fmt.Sprintf("sess-%d", i), Harness: "claude", Dir: "/src", Last: now},
		})
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{"s1": {Runtime: state.Runtime{State: state.Live}}})
	p := fx.picker
	p.sc.cols, p.sc.rows = 80, 24

	locA := historyLocation("workspace-alpha", "window-one")
	inv := mux.Inventory{
		Scope:        "tmux:narrow-err",
		Windows:      map[string]mux.LocationRecord{locA.Key(): {Location: locA}},
		LiveSessions: map[string]mux.Pane{"s1": {Location: locA}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.locations.hidden = false
	p.recompute()

	openInlineAXQL(p, "SELECT id, name, harness, dir FROM sessions")
	p.handle(ev{t: evShiftEnter})
	p.handle(ev{t: evRune, r: 'e'}) // hide editor while keeping full results
	if p.axql.open || !p.axqlResultsActive() {
		t.Fatalf("expected hidden editor with active results: open=%v active=%v", p.axql.open, p.axqlResultsActive())
	}

	// Simulate an error while editor is hidden on an 80-col terminal with sidebar.
	p.setAXQLError(errors.New("Session s99 is no longer available"))
	frame := p.frameLines()
	g := p.geometry()
	toolbarPlain := view.StripANSI(frame[g.toolbar.y])
	if !strings.Contains(toolbarPlain, "Error:") || !strings.Contains(toolbarPlain, "Session s99") {
		t.Fatalf("hidden-editor error vanished from narrow toolbar: %q", toolbarPlain)
	}
	for i, ln := range frame {
		if w := view.Width(ln); w > p.sc.cols {
			t.Fatalf("narrow error frame line %d width %d > %d", i, w, p.sc.cols)
		}
	}

	// Also check notice visibility when no error is set.
	p.axql.errText = ""
	p.axql.notice = "Already on the last page"
	frame = p.frameLines()
	toolbarPlain = view.StripANSI(frame[g.toolbar.y])
	if !strings.Contains(toolbarPlain, "Already on") {
		t.Fatalf("hidden-editor notice vanished from narrow toolbar: %q", toolbarPlain)
	}
}

func TestAXQLMouseVisualWheelSuggestionClickAndSidebarFocus(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, map[string]view.RowMeta{
		"s1": {Runtime: state.Runtime{State: state.Live}},
		"s2": {Runtime: state.Runtime{State: state.Live}},
	})
	p := fx.picker
	p.sc.cols, p.sc.rows = 120, 34

	locA := historyLocation("work", "api")
	locB := historyLocation("work", "jobs")
	inv := mux.Inventory{
		Scope: "tmux:mouse-fixes",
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

	// 1. Wheel in editor VISUAL mode with intentional selection does not corrupt selection or step completions.
	openInlineAXQL(p, "SELECT id\nFROM sessions\nORDER BY id")
	p.handle(ev{t: evEsc}) // VISUAL
	p.handle(ev{t: evRune, r: 'V'})
	selLo, selHi, ok := p.axql.ed.selectionRange()
	if !ok {
		t.Fatal("expected intentional visual selection")
	}
	compBefore := p.axql.ed.compIdx
	g := p.geometry()
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 4, y: g.editor.y + 1, button: 0, action: mouseWheel}})
	gotLo, gotHi, _ := p.axql.ed.selectionRange()
	if gotLo != selLo || gotHi != selHi || p.axql.ed.compIdx != compBefore {
		t.Fatalf("VISUAL wheel mutated selection/completions: [%d,%d)->[%d,%d) comp %d->%d", selLo, selHi, gotLo, gotHi, compBefore, p.axql.ed.compIdx)
	}

	// Clearing selection and wheeling moves line cleanly without creating a ghost selection.
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 4, y: g.editor.y + 1, button: 0, action: mouseWheel}})
	if p.axql.ed.hasIntentionalSelection() || p.axql.ed.visualAnchor != p.axql.ed.cursor {
		t.Fatalf("unselected VISUAL wheel created ghost selection: anchor=%d cursor=%d sel=%v", p.axql.ed.visualAnchor, p.axql.ed.cursor, p.axql.ed.hasIntentionalSelection())
	}

	// 2. The empty AXQL grid cannot activate native filtering. The heading
	// still focuses the editor and enters INSERT.
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 2, y: g.list.y, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.list.x + 2, y: g.list.y, button: 0, action: mouseUp}})
	if p.mode != mNormal || !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
		t.Fatal("empty grid click changed focus")
	}
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 3, y: g.editor.y, button: 0, action: mouseDown}})
	if p.mode != mNormal || !p.axql.focused || p.axql.ed.mode != axqlModeInsert {
		t.Fatalf("editor heading click did not clear native filter / enter INSERT: mode=%d focused=%v edMode=%v", p.mode, p.axql.focused, p.axql.ed.mode)
	}

	// 3. Clicking a visible completion suggestion accepts it.
	if err := p.axql.ed.setText("SEL"); err != nil {
		t.Fatal(err)
	}
	_ = p.frameLines()
	g = p.geometry()
	canvasH, auxH := axqlEditorPaneSplits(g.editor.h)
	if auxH < 2 || len(p.axql.ed.comp.Candidates) == 0 {
		t.Fatalf("expected completion list in aux section: auxH=%d cands=%d", auxH, len(p.axql.ed.comp.Candidates))
	}
	// Row 0 of aux is "Suggestions" header; row 1 is first candidate ("SELECT").
	suggY := g.editor.y + 1 + canvasH + 1
	p.handle(ev{t: evMouse, m: mouseEvent{x: g.editor.x + 4, y: suggY, button: 0, action: mouseDown}})
	if !strings.HasPrefix(p.axql.ed.text, "SELECT") {
		t.Fatalf("clicking completion row did not accept SELECT: text=%q", p.axql.ed.text)
	}

	// 4. AXQL from Locations while editor is already open closes editor without stealing Locations focus.
	if err := p.axql.ed.setText("SELECT id, name FROM sessions"); err != nil {
		t.Fatal(err)
	}
	p.handle(ev{t: evShiftEnter})
	p.handle(ev{t: evRune, r: 'H'})
	if !p.locations.focused || !p.axql.open {
		t.Fatalf("expected Locations focused with open editor: loc=%v open=%v", p.locations.focused, p.axql.open)
	}
	p.handle(ev{t: evRune, r: ';'})
	if p.inAXQL() {
		t.Fatal("Locations shortcut failed to switch to AX")
	}
	p.handle(ev{t: evRune, r: ';'})
	if !p.locations.focused {
		t.Fatal("return to AXQL lost Locations focus")
	}

	// 5. Clicking a Location row in the sidebar during AXQL results dismisses AXQL results and shows its Sessions.
	p.handle(ev{t: evEsc}) // return to Results
	if !p.axqlResultsActive() {
		t.Fatal("expected AXQL results active")
	}
	apiIdx := -1
	for i, r := range p.locations.visible {
		if r.WindowID == locA.WindowID {
			apiIdx = i
			break
		}
	}
	if apiIdx < 0 {
		t.Fatalf("api location not found in sidebar: %+v", p.locations.visible)
	}
	clickY := p.locations.firstRowY() + (apiIdx - p.locations.top)
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: clickY, button: 0, action: mouseDown}})
	p.handle(ev{t: evMouse, m: mouseEvent{x: 2, y: clickY, button: 0, action: mouseUp}})
	if p.axqlResultsActive() || !p.locations.focused {
		t.Fatalf("clicking Location row did not dismiss AXQL results keeping sidebar focus: active=%v loc=%v", p.axqlResultsActive(), p.locations.focused)
	}
	if got := testMatchIDs(p); len(got) != 1 || got[0] != "s1" {
		t.Fatalf("clicking api Location did not filter native Sessions to s1: %v", got)
	}
}

func TestAXQLResultsSuppressesHiddenSessionSpinnerRedraws(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}
	p := newIsolatedMessagePicker(t, sessions, func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "name"},
			Rows:        [][]any{{"s1", "alpha"}},
			Keys:        []string{"s1"},
			SessionKeys: []string{"s1"},
			Total:       1,
		}, nil
	})
	p.Meta = map[string]view.RowMeta{"s1": {Runtime: state.Runtime{State: state.Live, Activity: state.Working}}}
	p.recompute()
	if !p.working {
		t.Fatal("expected background working native Session")
	}
	openInlineAXQL(p, "SELECT id, name FROM sessions")
	p.sc.events = make(chan ev, 16)
	pw := attachPipeWatcher(t, p)

	done := make(chan error, 1)
	go func() {
		done <- p.runEventLoop(nil, func(Choice) error { return nil })
	}()

	p.sc.events <- ev{t: evShiftEnter}
	pw.waitContains(t, "[RESULTS]", 2*time.Second)
	p.sc.events <- ev{t: evRune, r: 'e'} // hide editor; static AXQL results only
	time.Sleep(30 * time.Millisecond)

	pw.mu.Lock()
	startBytes := pw.buf.Len()
	pw.mu.Unlock()
	// Wait across >3 normal 80ms spinner ticks.
	time.Sleep(260 * time.Millisecond)
	pw.mu.Lock()
	afterBytes := pw.buf.Len()
	pw.mu.Unlock()

	p.sc.events <- ev{t: evEOF}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runEventLoop error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runEventLoop did not exit on EOF")
	}
	if afterBytes != startBytes {
		t.Fatalf("hidden native Session spinner caused %d bytes of idle AXQL redraws", afterBytes-startBytes)
	}
}

func TestAXQLResultsControlsQBackoutCtrlDPreviewAndShiftEnterVisible(t *testing.T) {
	now := time.Now().UTC()
	var sessions []session.Session
	var rows [][]any
	var keysList []string
	longBody := strings.Repeat("preview line content text\n", 40)
	for i := 1; i <= 20; i++ {
		id := fmt.Sprintf("s%02d", i)
		sessions = append(sessions, session.Session{
			Details: session.Details{ID: id, Name: "sess-" + id, Harness: "claude", Dir: "/src/" + id, Last: now},
		})
		rows = append(rows, []any{id, longBody})
		keysList = append(keysList, id)
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 100, 28
	p.AXQL = func(_ context.Context, _ service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		return service.AXQLResponse{
			Kind:        string(axql.StmtSelect),
			Entity:      axql.EntitySessions,
			Columns:     []string{"id", "title"},
			Rows:        rows,
			Keys:        keysList,
			SessionKeys: keysList,
			Total:       len(rows),
		}, nil
	}

	// Shift+Enter intentionally keeps BOTH inline editor and results visible.
	openInlineAXQL(p, "SELECT id, title FROM sessions")
	p.handle(ev{t: evShiftEnter})
	if !p.axql.open || p.axql.focused || !p.axqlResultsActive() {
		t.Fatalf("Shift+Enter should keep both results and editor visible: open=%v focused=%v active=%v", p.axql.open, p.axql.focused, p.axqlResultsActive())
	}
	_ = p.frameLines()

	// Ctrl-D / Ctrl-U honors native preview half-page scroll without moving grid cursor.
	p.handle(ev{t: evCtrl, r: 'd'})
	if p.previewTop <= 0 || p.axql.activeResult().rowCursor != 0 {
		t.Fatalf("Ctrl-D did not scroll preview without moving grid cursor: previewTop=%d rowCursor=%d", p.previewTop, p.axql.activeResult().rowCursor)
	}
	p.handle(ev{t: evCtrl, r: 'u'})
	if p.previewTop != 0 || p.axql.activeResult().rowCursor != 0 {
		t.Fatalf("Ctrl-U did not scroll preview back up: previewTop=%d rowCursor=%d", p.previewTop, p.axql.activeResult().rowCursor)
	}

	// d / u scrolls the AXQL grid half a page.
	p.handle(ev{t: evRune, r: 'd'})
	if p.axql.activeResult().rowCursor <= 0 {
		t.Fatalf("d did not scroll AXQL grid down: rowCursor=%d", p.axql.activeResult().rowCursor)
	}
	p.handle(ev{t: evRune, r: 'u'})
	if p.axql.activeResult().rowCursor != 0 {
		t.Fatalf("u did not scroll AXQL grid back up: rowCursor=%d", p.axql.activeResult().rowCursor)
	}

	// q in AXQL results backs out like Esc (does not quit picker).
	if quit := p.handle(ev{t: evRune, r: 'q'}); quit {
		t.Fatal("q in AXQL results unexpectedly quit picker instead of backing out")
	}
	if p.axqlResultsActive() || p.axql.open {
		t.Fatalf("q did not back out of AXQL results: active=%v open=%v", p.axqlResultsActive(), p.axql.open)
	}

	// Pressing q again in native Sessions quits the picker normally.
	if quit := p.handle(ev{t: evRune, r: 'q'}); !quit {
		t.Fatal("q in native Sessions after AXQL backout did not quit picker")
	}
}

//go:build unix

package finder

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type fakeClipboard struct {
	outFile string
	logFile string
}

// installFakeClipboard isolates clipboard.Copy to a temp PATH containing fake
// clipboard commands so tests never touch the real system clipboard.
func installFakeClipboard(t *testing.T, fail bool) *fakeClipboard {
	t.Helper()
	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	fc := &fakeClipboard{
		outFile: filepath.Join(dir, "clipboard.txt"),
		logFile: filepath.Join(dir, "calls.log"),
	}
	script := "#!/bin/sh\n/bin/cat > \"$AX_TEST_CLIP_OUT\"\nprintf 'x\\n' >> \"$AX_TEST_CLIP_LOG\"\n"
	if fail {
		script = "#!/bin/sh\nprintf 'fail\\n' >> \"$AX_TEST_CLIP_LOG\"\nexit 1\n"
	}
	for _, name := range []string{"pbcopy", "wl-copy", "xclip", "xsel"} {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	t.Setenv("AX_TEST_CLIP_OUT", fc.outFile)
	t.Setenv("AX_TEST_CLIP_LOG", fc.logFile)
	return fc
}

func (fc *fakeClipboard) writeInitial(t *testing.T, s string) {
	t.Helper()
	if err := os.WriteFile(fc.outFile, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}

func (fc *fakeClipboard) resetCalls(t *testing.T) {
	t.Helper()
	_ = os.Remove(fc.logFile)
}

func (fc *fakeClipboard) read(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(fc.outFile)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func (fc *fakeClipboard) calls(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(fc.logFile)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	s := strings.TrimSpace(string(data))
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "\n"))
}

func TestAXQLVisualEscClearsSelectionThenClosesPreservingDraftAndCursor(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	p.sc.cols, p.sc.rows = 120, 36

	execCount := 0
	baseAXQL := p.AXQL
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
		execCount++
		return baseAXQL(ctx, req, allowWrite)
	}

	draft := "SELECT id, name\nFROM sessions\nWHERE id = 's1';\nSELECT id FROM sessions WHERE id = 's2'"
	openInlineAXQL(p, draft)

	// 1. Active character selection (reverse): Esc enters NORMAL, v enters VISUAL,
	// first Esc clears selection and returns to NORMAL in one key (retaining text & caret);
	// second Esc closes editor preserving cursor.
	p.axql.ed.cursor = len(draft)
	p.handle(ev{t: evEsc}) // INSERT -> NORMAL (no selection)
	if p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("INSERT->Esc did not enter NORMAL without selection: mode=%v sel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}
	plainNoSel := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plainNoSel, "[NORMAL]") || !strings.Contains(plainNoSel, "close (Esc)") || strings.Contains(plainNoSel, "[VISUAL]") {
		t.Fatalf("NORMAL mode badge/footer mismatch:\n%s", plainNoSel)
	}

	// Press 'v' to enter VISUAL, move left 3 times to select "'s2'" (reverse selection).
	p.handle(ev{t: evRune, r: 'v'})
	for range 3 {
		p.handle(ev{t: evRune, r: 'h'})
	}
	if p.axql.ed.mode != axqlModeVisual || !p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("expected VISUAL intentional selection after v+hhh: mode=%v sel=%v", p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}
	movedCursor := p.axql.ed.cursor
	plainWithSel := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(plainWithSel, "[VISUAL]") || !strings.Contains(plainWithSel, "normal (Esc)") || strings.Contains(plainWithSel, "close (Esc)") || !strings.Contains(plainWithSel, "4 sel") {
		t.Fatalf("VISUAL with selection controls/badge mismatch:\n%s", plainWithSel)
	}

	// First Esc clears selection AND returns to actual NORMAL mode in one key.
	p.handle(ev{t: evEsc})
	if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
		t.Fatalf("Esc clearing selection did not return to NORMAL: open=%v focused=%v mode=%v", p.axql.open, p.axql.focused, p.axql.ed.mode)
	}
	if p.axql.ed.hasIntentionalSelection() {
		t.Fatal("Esc did not clear active character selection")
	}
	if p.axql.ed.text != draft || p.axql.ed.cursor != movedCursor || p.axql.ed.savedInsertCursor() != movedCursor {
		t.Fatalf("Esc did not preserve draft/cursor: textMatch=%v cursor=%d saved=%d want=%d",
			p.axql.ed.text == draft, p.axql.ed.cursor, p.axql.ed.savedInsertCursor(), movedCursor)
	}
	if execCount != 0 || p.axqlResultsActive() || p.axql.errText != "" {
		t.Fatalf("Esc cancel unexpectedly executed or errored: exec=%d results=%v err=%q", execCount, p.axqlResultsActive(), p.axql.errText)
	}

	// Second Esc (now no range) closes editor without running anything.
	p.handle(ev{t: evEsc})
	if p.axql.open || p.axql.focused {
		t.Fatalf("second Esc with no active range did not close editor: open=%v focused=%v", p.axql.open, p.axql.focused)
	}
	if execCount != 0 || p.axqlLastQuery != draft || p.axqlLastCursor != movedCursor {
		t.Fatalf("close after cleared selection altered state: exec=%d cursor=%d want=%d", execCount, p.axqlLastCursor, movedCursor)
	}

	// 2. Active line selection (V single-line, V on 1-char line, and V+k multiline reverse):
	// first Esc clears selection and stays open, next Esc closes.
	for _, tc := range []struct {
		name  string
		text  string
		pos   int
		moves []ev
	}{
		{"single line V", draft, strings.Index(draft, "FROM sessions") + 2, []ev{{t: evRune, r: 'V'}}},
		{"single-char line V", "x\ny", 0, []ev{{t: evRune, r: 'V'}}},
		{"multiline V+j", draft, 0, []ev{{t: evRune, r: 'V'}, {t: evRune, r: 'j'}}},
		{"multiline V+k reverse", draft, strings.Index(draft, "FROM sessions") + 3, []ev{{t: evRune, r: 'V'}, {t: evRune, r: 'k'}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execCount = 0
			openInlineAXQL(p, tc.text)
			p.axql.ed.cursor = tc.pos
			p.handle(ev{t: evEsc})
			for _, mv := range tc.moves {
				p.handle(mv)
			}
			if !p.axql.ed.hasIntentionalSelection() {
				t.Fatalf("%s: expected active selection", tc.name)
			}
			curBeforeEsc := p.axql.ed.cursor
			p.handle(ev{t: evEsc})
			if !p.axql.open || !p.axql.focused {
				t.Fatalf("%s: first Esc unexpectedly closed editor", tc.name)
			}
			if p.axql.ed.hasIntentionalSelection() || p.axql.ed.visualLine {
				t.Fatalf("%s: first Esc did not clear line selection", tc.name)
			}
			if p.axql.ed.text != tc.text || p.axql.ed.cursor != curBeforeEsc || p.axql.ed.savedInsertCursor() != curBeforeEsc {
				t.Fatalf("%s: draft/cursor lost on Esc: cursor=%d saved=%d want=%d", tc.name, p.axql.ed.cursor, p.axql.ed.savedInsertCursor(), curBeforeEsc)
			}
			if execCount != 0 {
				t.Fatalf("%s: Esc executed %d queries", tc.name, execCount)
			}
			p.handle(ev{t: evEsc})
			if p.axql.open {
				t.Fatalf("%s: second Esc did not close editor", tc.name)
			}
			if execCount != 0 {
				t.Fatalf("%s: second Esc executed %d queries", tc.name, execCount)
			}
		})
	}

	// 3. Preserve INSERT->VISUAL without intentional selection + Tab/Shift-Enter/Ctrl-R semantics.
	execCount = 0
	openInlineAXQL(p, draft)
	p.axql.ed.cursor = strings.Index(draft, "WHERE id = 's1'") + 2
	p.handle(ev{t: evEsc}) // INSERT -> VISUAL (no selection)
	p.handle(ev{t: evShiftEnter})
	if p.axql.focused || !p.axqlResultsActive() || execCount != 1 {
		t.Fatalf("INSERT->Esc->Shift-Enter did not run statement at cursor: focused=%v active=%v exec=%d err=%q", p.axql.focused, p.axqlResultsActive(), execCount, p.axql.errText)
	}
	if resp, ok := p.axql.currentResp(); !ok || !slices.Equal(resp.Keys, []string{"s1"}) {
		t.Fatalf("statement at cursor ran wrong statement: ok=%v keys=%v", ok, resp.Keys)
	}
	// Return to editor, enter VISUAL, press Tab -> switches focus to Results!
	p.handle(ev{t: evRune, r: 'i'})
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evTab})
	if p.axql.focused || !p.axqlResultsActive() {
		t.Fatal("VISUAL Tab with results did not switch focus to Results")
	}
	// Return to editor, move to stmt 2, select partial invalid SQL with v+w, Esc clears to NORMAL (does NOT run!),
	// then explicit Ctrl-R runs statement 2 at cursor.
	p.handle(ev{t: evRune, r: 'i'})
	p.axql.ed.cursor = strings.Index(draft, "WHERE id = 's2'") + 5
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'w'})
	p.handle(ev{t: evEsc})
	if !p.axql.focused || p.axql.ed.mode != axqlModeNormal || execCount != 1 {
		t.Fatalf("Esc after partial selection ran or left NORMAL: focused=%v mode=%v exec=%d", p.axql.focused, p.axql.ed.mode, execCount)
	}
	p.handle(ev{t: evCtrl, r: 'r'})
	if resp, ok := p.axql.currentResp(); !ok || execCount != 2 || !slices.Equal(resp.Keys, []string{"s2"}) {
		t.Fatalf("Ctrl-R after clearing selection did not run stmt 2: ok=%v exec=%d keys=%v err=%q", ok, execCount, resp.Keys, p.axql.errText)
	}

	// 4. Mouse click on "normal (Esc)" ('X') clears selection to NORMAL without closing.
	p.openAXQLEditor(true)
	p.axql.ed.cursor = 6
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: 'v'})
	p.handle(ev{t: evRune, r: 'h'})
	if !p.axql.ed.hasIntentionalSelection() {
		t.Fatal("expected selection before clicking normal (Esc)")
	}
	if p.dispatchAXQLControl('X') || !p.axql.focused || p.axql.ed.mode != axqlModeNormal || p.axql.ed.hasIntentionalSelection() {
		t.Fatalf("dispatchAXQLControl('X') failed: focused=%v mode=%v hasSel=%v", p.axql.focused, p.axql.ed.mode, p.axql.ed.hasIntentionalSelection())
	}

	// 5. Full AXQL inline round-trip: INSERT -> Esc (NORMAL) -> v+hh (VISUAL) -> Esc (NORMAL, stays open) -> i -> X -> Esc -> Esc (closes).
	p.dismissAXQLResults()
	p.axql = axqlWorkspace{}
	p.axqlLastQuery = draft
	p.axqlHasCursor = false
	driveAXQLEvs(t, p,
		ev{t: evRune, r: ';'},
		ev{t: evEsc},          // INSERT -> NORMAL (lands on closing '\'')
		ev{t: evRune, r: 'v'}, // NORMAL -> VISUAL
		ev{t: evRune, r: 'h'}, // onto '2'
		ev{t: evRune, r: 'h'}, // onto 's'
		ev{t: evEsc},          // clears selection, returns to NORMAL on 's'!
		ev{t: evRune, r: 'i'}, // proves editor stayed open by entering INSERT before 's'
		ev{t: evRune, r: 'X'}, // inserts X at preserved cursor -> 'Xs2'
		ev{t: evEsc},          // INSERT -> NORMAL
		ev{t: evEsc},          // closes cleanly
	)
	if !strings.Contains(p.axqlLastQuery, "'Xs2'") {
		t.Fatalf("inline editor closed early or lost cursor before 'i' + 'X': got %q", p.axqlLastQuery)
	}
}

func TestAXQLVisualYankExactClipboardFeedbackAndNoEmptyClobber(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}

	t.Run("forward reverse line multiline unicode and feedback", func(t *testing.T) {
		fc := installFakeClipboard(t, false)
		fx := newAXQLFixture(t, sessions, nil)
		p := fx.picker
		p.sc.cols, p.sc.rows = 100, 28

		draft := "  SELECT 'café界𠮷𐍈'  \n  FROM sessions  \nWHERE name = 'alpha'  "
		openInlineAXQL(p, draft)

		checkYank := func(label, wantText, wantNoticeSub string) {
			t.Helper()
			fc.resetCalls(t)
			beforeDraft := p.axql.ed.text
			beforeCursor := p.axql.ed.cursor
			if closed := p.handle(ev{t: evRune, r: 'y'}); closed {
				t.Fatalf("%s: visual y unexpectedly closed picker", label)
			}
			if !p.axql.open || !p.axql.focused || p.axql.ed.mode != axqlModeNormal {
				t.Fatalf("%s: visual y did not return to NORMAL: open=%v focused=%v mode=%v", label, p.axql.open, p.axql.focused, p.axql.ed.mode)
			}
			if p.axql.ed.text != beforeDraft || p.axql.ed.cursor != beforeCursor {
				t.Fatalf("%s: visual y mutated draft or cursor: cursor=%d want=%d", label, p.axql.ed.cursor, beforeCursor)
			}
			if p.axql.ed.hasIntentionalSelection() {
				t.Fatalf("%s: visual y left selection active after success", label)
			}
			if fc.calls(t) != 1 {
				t.Fatalf("%s: clipboard tool calls = %d, want 1", label, fc.calls(t))
			}
			if got := fc.read(t); got != wantText {
				t.Fatalf("%s: clipboard = %q, want %q", label, got, wantText)
			}
			if !strings.Contains(p.axql.notice, wantNoticeSub) {
				t.Fatalf("%s: notice = %q, want substring %q", label, p.axql.notice, wantNoticeSub)
			}
			plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
			if !strings.Contains(plain, wantNoticeSub) {
				t.Fatalf("%s: rendered frame missing feedback %q:\n%s", label, wantNoticeSub, plain)
			}
		}

		// 1. Forward char selection preserving leading/trailing spaces & 4-byte Unicode (20 runes).
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = 0
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'v'})
		p.axql.ed.moveVisual(p.axql.ed.moveEndVisual)
		checkYank("forward unicode+spaces", "  SELECT 'café界𠮷𐍈'  ", "Yanked 20 chars to clipboard")

		// 2. Reverse char selection across Unicode runes (anchor after cursor, 9 runes).
		p.axql.ed.enterInsert()
		uIdx := strings.Index(draft, "'café界𠮷𐍈'")
		p.axql.ed.cursor = uIdx + len("'café界𠮷𐍈'") - 1 // closing '\''
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'v'})
		for range 8 { // move left across 𐍈, 𠮷, 界, é, f, a, c, '
			p.handle(ev{t: evRune, r: 'h'})
		}
		checkYank("reverse unicode", "'café界𠮷𐍈'", "Yanked 9 chars to clipboard")

		// 3. Single-line V selection (preserves leading/trailing spaces, NO prefixed line numbers).
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = strings.Index(draft, "FROM")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		checkYank("line V", "  FROM sessions  ", "Yanked 17 chars to clipboard")

		// 4. Multiline line selection V + j (forward, 20 + 1 + 17 = 38 runes).
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = 2
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		p.handle(ev{t: evRune, r: 'j'})
		checkYank("multiline V+j", "  SELECT 'café界𠮷𐍈'  \n  FROM sessions  ", "Yanked 2 lines (38 chars) to clipboard")

		// 4b. Single-char line V reports singular "1 char".
		openInlineAXQL(p, "x")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		fc.resetCalls(t)
		p.handle(ev{t: evRune, r: 'y'})
		if fc.calls(t) != 1 || fc.read(t) != "x" || p.axql.notice != "Yanked 1 char to clipboard" {
			t.Fatalf("single-char V yank got calls=%d text=%q notice=%q", fc.calls(t), fc.read(t), p.axql.notice)
		}

		// 5. Multiline reverse line selection V + k + k (all 3 lines in document order!).
		openInlineAXQL(p, draft)
		p.axql.ed.cursor = len(draft) - 1
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		p.handle(ev{t: evRune, r: 'k'})
		p.handle(ev{t: evRune, r: 'k'})
		checkYank("multiline reverse V+kk", draft, "Yanked 3 lines")

		// 6. Multiline char selection (mid-line 1 to mid-line 2, no line numbers).
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = strings.Index(draft, "SELECT")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'v'})
		p.handle(ev{t: evRune, r: 'j'})
		wantMid := "SELECT 'café界𠮷𐍈'  \n  F"
		checkYank("multiline char", wantMid, "Yanked 2 lines")

		// 7. Mouse control click ('Y') yanks selection cleanly; INSERT 'y' still types literal 'y'.
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = strings.Index(draft, "WHERE")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		fc.resetCalls(t)
		if closed := p.dispatchAXQLControl('Y'); closed {
			t.Fatal("dispatchAXQLControl('Y') unexpectedly closed picker")
		}
		if fc.calls(t) != 1 || fc.read(t) != "WHERE name = 'alpha'  " {
			t.Fatalf("mouse yank control got calls=%d text=%q", fc.calls(t), fc.read(t))
		}
		p.axql.ed.enterInsert()
		p.axql.ed.cursor = len(p.axql.ed.text)
		fc.resetCalls(t)
		p.handle(ev{t: evRune, r: 'y'})
		if fc.calls(t) != 0 || !strings.HasSuffix(p.axql.ed.text, "y") {
			t.Fatalf("INSERT 'y' invoked clipboard or failed to insert: calls=%d text=%q", fc.calls(t), p.axql.ed.text)
		}
	})

	t.Run("empty selection avoids clipboard clobbering", func(t *testing.T) {
		fc := installFakeClipboard(t, false)
		fx := newAXQLFixture(t, sessions, nil)
		p := fx.picker
		p.sc.cols, p.sc.rows = 80, 24

		const sentinel = "KEEP-EXISTING-CLIPBOARD"
		fc.writeInitial(t, sentinel)

		assertNoClobber := func(label string) {
			t.Helper()
			fc.resetCalls(t)
			beforeOut, _ := os.ReadFile(p.sc.out.Name())
			beforeText := p.axql.ed.text
			if closed := p.handle(ev{t: evRune, r: 'y'}); closed {
				t.Fatalf("%s: y closed picker", label)
			}
			if fc.calls(t) != 0 || fc.read(t) != sentinel {
				t.Fatalf("%s: empty yank clobbered clipboard: calls=%d content=%q", label, fc.calls(t), fc.read(t))
			}
			afterOut, _ := os.ReadFile(p.sc.out.Name())
			if strings.Contains(string(afterOut[len(beforeOut):]), "\x1b]52;") {
				t.Fatalf("%s: empty yank emitted OSC 52", label)
			}
			if p.axql.ed.text != beforeText || !strings.Contains(p.axql.notice, "Nothing selected to yank") {
				t.Fatalf("%s: unexpected state: draftMatch=%v notice=%q", label, p.axql.ed.text == beforeText, p.axql.notice)
			}
		}

		// Case A: INSERT -> Esc (no intentional selection) -> y
		openInlineAXQL(p, "SELECT id FROM sessions")
		p.handle(ev{t: evEsc})
		assertNoClobber("just-Esc no selection")

		// Case B: select (v+h) -> Esc (back to NORMAL, clears selection) -> y
		p.handle(ev{t: evRune, r: 'v'})
		p.handle(ev{t: evRune, r: 'h'})
		p.handle(ev{t: evEsc})
		assertNoClobber("after Esc cleared selection")

		// Case C: empty buffer -> Esc -> y
		openInlineAXQL(p, "")
		p.handle(ev{t: evEsc})
		assertNoClobber("empty buffer")

		// Case D: V on empty middle line -> y
		openInlineAXQL(p, "SELECT id\n\nFROM sessions")
		p.axql.ed.cursor = len("SELECT id\n")
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})
		assertNoClobber("V on empty line")
	})

	t.Run("clipboard failure reports error leaves editor open and preserves selection", func(t *testing.T) {
		fc := installFakeClipboard(t, true)
		fx := newAXQLFixture(t, sessions, nil)
		p := fx.picker
		p.sc.cols, p.sc.rows = 80, 24
		// Close terminal output so OSC 52 fallback also returns an error.
		if err := p.sc.out.Close(); err != nil {
			t.Fatal(err)
		}

		draft := "SELECT id, name FROM sessions"
		openInlineAXQL(p, draft)
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evRune, r: 'V'})

		if closed := p.handle(ev{t: evRune, r: 'y'}); closed {
			t.Fatal("failed yank unexpectedly closed picker")
		}
		if fc.calls(t) == 0 {
			t.Fatal("expected fake clipboard tool to be attempted")
		}
		if !p.axql.open || !p.axql.focused || p.axql.ed.text != draft || !p.axql.ed.hasIntentionalSelection() {
			t.Fatalf("failed yank altered state or lost selection: open=%v focused=%v draftMatch=%v hasSel=%v",
				p.axql.open, p.axql.focused, p.axql.ed.text == draft, p.axql.ed.hasIntentionalSelection())
		}
		if !strings.Contains(p.axql.errText, "Copy failed:") {
			t.Fatalf("failed yank missing helpful error: err=%q notice=%q", p.axql.errText, p.axql.notice)
		}
		plain := view.StripANSI(strings.Join(p.frameLines(), "\n"))
		if !strings.Contains(plain, "Error: Copy failed:") {
			t.Fatalf("rendered frame missing clipboard error:\n%s", plain)
		}

		// Also verify nil terminal output never panics when clipboard command fails.
		p.sc.out = nil
		if closed := p.handle(ev{t: evRune, r: 'y'}); closed || !strings.Contains(p.axql.errText, "Copy failed:") {
			t.Fatalf("nil terminal output yank failure mishandled: closed=%v err=%q", closed, p.axql.errText)
		}
	})
}

func TestAXQLEditorAreaStabilityScrollAndResponsiveSizes(t *testing.T) {
	now := time.Now().UTC()
	var sessions []session.Session
	for i := range 30 {
		sessions = append(sessions, session.Session{
			Details: session.Details{
				ID:      fmt.Sprintf("s%02d", i+1),
				Name:    fmt.Sprintf("session-%02d", i+1),
				Harness: "claude",
				Dir:     fmt.Sprintf("/src/p%02d", i+1),
				Last:    now.Add(-time.Duration(i) * time.Minute),
			},
		})
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker

	// 1. Inline editor uses one monotone ~1/3 viewport height formula (no fixed
	// upper cap like 14, min 6 when room allows, clamped to grid room),
	// depending ONLY on terminal geometry, NOT query length.
	openInlineAXQL(p, "")
	for _, tc := range []struct {
		cols, rows int
		wantEdH    int
	}{
		{40, 12, 6},
		{60, 16, 6},
		{80, 24, 8},
		{120, 36, 12},
		{160, 48, 16},
		{160, 60, 20},
	} {
		p.sc.cols, p.sc.rows = tc.cols, tc.rows
		g := p.geometry()
		if g.editor.h != tc.wantEdH || g.list.h < 2 {
			t.Fatalf("%dx%d: geometry editor.h=%d (want %d) list.h=%d", tc.cols, tc.rows, g.editor.h, tc.wantEdH, g.list.h)
		}
	}

	measure := func(cols, rows int) (paneGeometry, []string) {
		p.sc.cols, p.sc.rows = cols, rows
		g := p.geometry()
		frame := p.frameLines()
		if len(frame) > rows {
			t.Fatalf("%dx%d: frame height %d > rows %d", cols, rows, len(frame), rows)
		}
		for i, ln := range frame {
			if w := view.Width(ln); w > cols {
				t.Fatalf("%dx%d: line %d width %d > cols %d: %q", cols, rows, i, w, cols, view.StripANSI(ln))
			}
			assertNoColorEmoji(t, ln)
		}
		return g, frame
	}

	// 2. Zero jumping or shifting of inline editor/table geometry across typing, deleting,
	// newlines, suggestion count changes (2 -> 75 -> 0), VISUAL mode, yank notice, and errors!
	_ = installFakeClipboard(t, false)
	for _, sz := range [][2]int{{40, 12}, {52, 14}, {60, 16}, {80, 24}, {100, 28}, {120, 36}, {140, 40}, {160, 48}} {
		cols, rows := sz[0], sz[1]
		openInlineAXQL(p, "")
		base, _ := measure(cols, rows)

		assertStable := func(step string) {
			t.Helper()
			got, _ := measure(cols, rows)
			if got != base {
				t.Fatalf("%dx%d [%s]: layout shifted! got=%+v want=%+v", cols, rows, step, got, base)
			}
		}

		// Many suggestions (75).
		if err := p.axql.ed.setText("SELECT * FROM sessions WHERE "); err != nil {
			t.Fatal(err)
		}
		assertStable("75 suggestions")

		// Zero suggestions (complete query).
		if err := p.axql.ed.setText("SELECT id FROM sessions;"); err != nil {
			t.Fatal(err)
		}
		assertStable("0 suggestions")

		// Add 30 newlines (far beyond editor canvas height -> scrolls internally).
		for range 30 {
			p.handle(ev{t: evEnter})
		}
		assertStable("30 newlines added")

		// Delete back to short query.
		if err := p.axql.ed.setText("SELECT id, name FROM sessions"); err != nil {
			t.Fatal(err)
		}
		assertStable("deleted back to 1 line")

		// Switch to VISUAL + select + yank status notice.
		p.handle(ev{t: evEsc})
		assertStable("VISUAL no sel")
		p.handle(ev{t: evRune, r: 'V'})
		assertStable("VISUAL line sel")
		p.handle(ev{t: evRune, r: 'y'})
		assertStable("yank success notice")
		p.handle(ev{t: evRune, r: 'y'})
		assertStable("yank empty notice")

		// Trigger wrapped error.
		p.axql.ed.enterInsert()
		if err := p.axql.ed.setText("SELECT completely_unknown_column_name_for_wrap_check FROM sessions"); err != nil {
			t.Fatal(err)
		}
		p.runAXQLQuery()
		assertStable("wrapped error")
	}

	// 3. Multiline scrolling + responsive resize keeps cursor ALWAYS visible and clamps scrollY on grow.
	var manyLines []string
	for i := range 35 {
		manyLines = append(manyLines, fmt.Sprintf("-- line %02d SELECT id FROM sessions", i+1))
	}
	openInlineAXQL(p, strings.Join(manyLines, "\n"))
	p.axql.ed.cursor = len(p.axql.ed.text) // on line 35

	for _, sz := range [][2]int{{140, 40}, {40, 12}, {60, 16}, {120, 18}, {50, 36}, {180, 50}, {80, 24}} {
		cols, rows := sz[0], sz[1]
		g, frame := measure(cols, rows)
		raw := strings.Join(frame, "\n")
		plain := view.StripANSI(raw)
		if !strings.Contains(plain, "line 35") {
			t.Fatalf("%dx%d: cursor line 35 moved out of view:\n%s", cols, rows, plain)
		}
		if !strings.Contains(raw, view.ANSI("7", " ")) && !strings.Contains(raw, view.ANSI("1;7", "s")) {
			t.Fatalf("%dx%d: cursor caret not visible in frame:\n%s", cols, rows, plain)
		}
		canvasH, _ := axqlEditorPaneSplits(g.editor.h)
		if len(manyLines) > canvasH && !strings.Contains(plain, "L35/35 ↕") && cols >= 60 {
			t.Fatalf("%dx%d: missing scroll position indicator L35/35 ↕:\n%s", cols, rows, plain)
		}
	}
	// After shrinking to 40x12 and growing to 140x40, scrollY clamps back with no dead gap.
	measure(40, 12)
	gBig, _ := measure(140, 40)
	canvasBig, _ := axqlEditorPaneSplits(gBig.editor.h)
	if wantMax := 35 - canvasBig; p.axql.ed.scrollY > wantMax {
		t.Fatalf("resize grow left stale scrollY=%d > max %d", p.axql.ed.scrollY, wantMax)
	}

	// 4. Inline results view stays height-stable across paging & notices, and AXQL hides editor for full table room.
	p.axqlPageSize = 25
	openInlineAXQL(p, "SELECT id, name, harness, status FROM sessions ORDER BY id ASC")
	p.runAXQLQuery()
	if p.axql.focused || !p.axqlResultsActive() || !p.axql.open {
		t.Fatalf("results query failed: focused=%v active=%v open=%v err=%q", p.axql.focused, p.axqlResultsActive(), p.axql.open, p.axql.errText)
	}
	g1, _ := measure(120, 36)
	p.handle(ev{t: evRune, r: '['}) // "Already on page 1" notice
	g1Notice, _ := measure(120, 36)
	p.handle(ev{t: evRune, r: ']'}) // page 2 (5 rows)
	g2, _ := measure(120, 36)
	if g1 != g1Notice || g1 != g2 {
		t.Fatalf("120x36 inline results geometry jumped across notice/paging: p1=%+v notice=%+v p2=%+v", g1, g1Notice, g2)
	}
	// On tiny 40x12 and short 80x16, results still render rows within bounds with editor visible.
	for _, sz := range [][2]int{{40, 12}, {80, 16}} {
		_, frame := measure(sz[0], sz[1])
		if !strings.Contains(view.StripANSI(strings.Join(frame, "\n")), "s26") {
			t.Fatalf("%dx%d results missing page 2 row s26:\n%s", sz[0], sz[1], view.StripANSI(strings.Join(frame, "\n")))
		}
	}
}

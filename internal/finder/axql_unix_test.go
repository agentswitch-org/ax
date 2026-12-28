//go:build unix

package finder

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

type axqlPTYHarness struct {
	t      *testing.T
	master *os.File
	slave  *os.File
	picker *picker
}

func startAXQLPrivatePTY(t *testing.T, p *picker, cols, rows int) *axqlPTYHarness {
	t.Helper()
	p.sc.cols, p.sc.rows = cols, rows
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		master.Close()
		slave.Close()
	})
	_ = pty.Setsize(master, &pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)})
	old, err := makeRawInput(slave)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restoreInput(slave, old) })

	stop, done := make(chan struct{}), make(chan struct{})
	cancel, err := startInputReader(slave, p.sc.events, stop, done)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { close(stop); cancel() })

	return &axqlPTYHarness{t: t, master: master, slave: slave, picker: p}
}

func (h *axqlPTYHarness) write(s string) {
	h.t.Helper()
	if _, err := h.master.WriteString(s); err != nil {
		h.t.Fatal(err)
	}
}

func (h *axqlPTYHarness) output() string {
	h.t.Helper()
	data, err := os.ReadFile(h.picker.sc.out.Name())
	if err != nil {
		h.t.Fatal(err)
	}
	return string(data)
}

func (h *axqlPTYHarness) waitForOutput(offset int, substr string) string {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out := h.output()
		if len(out) > offset && strings.Contains(view.StripANSI(out[offset:]), substr) {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	out := h.output()
	tail := out
	if len(out) > offset {
		tail = out[offset:]
	}
	h.t.Fatalf("timed out waiting for PTY output containing %q; tail:\n%s", substr, view.StripANSI(tail))
	return ""
}

func (h *axqlPTYHarness) runInline(drive func(startOff int)) {
	h.t.Helper()
	startOff := len(h.output())
	loopDone := make(chan struct{})
	go func() {
		defer close(loopDone)
		_ = h.picker.runEventLoop(nil, func(Choice) error { return nil })
	}()

	h.write(";")
	deadline := time.Now().Add(2 * time.Second)
	for !bracketedPasteMode.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !bracketedPasteMode.Load() {
		h.t.Fatal("inline AXQL workspace did not enable bracketed paste mode")
	}

	drive(startOff)

	deadline = time.Now().Add(3 * time.Second)
	for bracketedPasteMode.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bracketedPasteMode.Load() {
		h.t.Fatal("inline AXQL workspace left bracketed paste mode enabled after close")
	}
	h.write("q")
	select {
	case <-loopDone:
	case <-time.After(3 * time.Second):
		h.t.Fatal("picker event loop did not finish on private PTY")
	}
}

func TestAXQLPrivatePTYRemoteCreateConfirmation(t *testing.T) {
	p := newAXQLFixture(t, nil, nil).picker
	var calls []service.AXQLRequest
	p.AXQL = func(_ context.Context, req service.AXQLRequest, _ bool) (service.AXQLResponse, error) {
		calls = append(calls, req)
		return remoteCreatePreview(), nil
	}
	h := startAXQLPrivatePTY(t, p, 110, 26)
	h.runInline(func(start int) {
		h.waitForOutput(start, "Host: All")
		h.write("\x1b[200~" + remoteCreateSQL + "\x1b[201~\x12")
		preview := h.waitForOutput(start, `Host: "devbox" · CREATE locations`)
		h.write("y")
		prompt := h.waitForOutput(len(preview), `Host: "devbox" · Confirm AXQL CREATE: create Location "release"`)
		h.write("n")
		h.waitForOutput(len(prompt), "CREATE cancelled")
		h.write("\x1b")
	})
	if len(calls) != 1 || calls[0].Query != remoteCreateSQL || calls[0].Confirm != "" || p.axql.mutated {
		t.Fatalf("declined remote CREATE: %+v", calls)
	}
}

func TestAXQLPrivatePTYWithInspectOnly(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "s1", Name: "alpha", Harness: "pi"}}}, nil).picker
	h := startAXQLPrivatePTY(t, p, 120, 28)
	h.runInline(func(start int) {
		h.waitForOutput(start, "[INSERT]")
		h.write("\x1b[200~WITH x AS (SELECT id FROM sessions)\nSELECT id AS session_key, 'not-an-owner' AS name FROM x\x1b[201~\x12")
		res := h.waitForOutput(start, "query (inspect only)")
		if !strings.Contains(view.StripANSI(res[start:]), "not-an-owner") {
			t.Fatal("generic projection not rendered")
		}
		h.write("\ra")
		h.waitForOutput(len(res), "no verified AX identities")
		h.write("\x1b")
	})
	if len(p.choice.Picked) != 0 || p.hasQueryScope() {
		t.Fatal("generic SQL changed AX selection or scope")
	}
}

func TestAXQLModalPrivatePTYMultilinePasteAndApply(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
		{Details: session.Details{ID: "s3", Name: "charlie", Harness: "claude", Dir: "/src/c", Last: now.Add(-2 * time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	h := startAXQLPrivatePTY(t, p, 110, 24)

	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		off := len(h.output())
		// Send real bracketed multiline paste containing \r and \r\n, then Shift-Enter (CSI-u) to run, then 'a' to apply!
		h.write("\x1b[200~SELECT name\rFROM sessions\r\nWHERE harness = 'claude'\x1b[201~")
		h.write("\x1b[13;2u")
		resOut := h.waitForOutput(off, "[RESULTS]")
		plain := view.StripANSI(resOut[off:])
		if !strings.Contains(plain, "alpha") || !strings.Contains(plain, "charlie") {
			t.Fatalf("PTY rendered results missing expected rows:\n%s", plain)
		}
		h.write("a")
	})

	wantQuery := "SELECT name\nFROM sessions\nWHERE harness = 'claude'"
	if p.axqlLastQuery != wantQuery {
		t.Fatalf("PTY pasted query = %q, want %q", p.axqlLastQuery, wantQuery)
	}
	if !p.axqlFilter.active {
		t.Fatal("PTY apply ('a') did not activate AXQL Session filter")
	}
	got := testMatchIDs(p)
	slices.Sort(got)
	if !slices.Equal(got, []string{"s1", "s3"}) {
		t.Fatalf("PTY applied matches = %v, want [s1 s3]", got)
	}

	// Pressing Esc via real PTY restores the unfiltered picker state.
	h.write("\x1b")
	p.handle(recvEv(t, p.sc.events))
	if p.axqlFilter.active {
		t.Fatal("Esc over PTY did not clear AXQL filter")
	}
	if len(testMatchIDs(p)) != 3 {
		t.Fatalf("restored picker matches = %v, want all 3 sessions", testMatchIDs(p))
	}
}

func TestAXQLPrivatePTYScreenshotQueriesAndHostScope(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "old1", Name: "stale-one", Harness: "claude", Dir: "/src/old1", Last: now.Add(-5 * 24 * time.Hour)}},
		{Details: session.Details{ID: "old2", Name: "stale-two", Harness: "codex", Dir: "/src/old2", Last: now.Add(-8 * 24 * time.Hour)}},
		{Details: session.Details{ID: "new1", Name: "fresh-one", Harness: "claude", Dir: "/src/new1", Last: now.Add(-2 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	h := startAXQLPrivatePTY(t, p, 100, 26)

	// 1. Screenshot query 1: uppercase CURRENT_DATE()-3, Shift+Enter (CSI-u) to run, Host: All.
	q1 := "select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;"
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		out := h.waitForOutput(startOff, "Host: All")
		assertNoColorEmoji(t, out[startOff:])
		off := len(out)
		h.write(q1)
		h.write("\x1b[13;2u")
		resOut := h.waitForOutput(off, "[RESULTS]")
		plain := view.StripANSI(resOut[off:])
		for _, want := range []string{"rows 1-2 of 2", "stale-one", "stale-two", "apply (a)"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("screenshot query 1 PTY results missing %q:\n%s", want, plain)
			}
		}
		h.write("\x1b") // Esc from Results closes
	})
	if p.axqlLastQuery != q1 {
		t.Fatalf("saved draft after screenshot query 1 = %q, want %q", p.axqlLastQuery, q1)
	}

	// 2. Screenshot query 2: lowercase with spaces around '-', Ctrl-R to run, Host: local, apply filter.
	p.hostFilter = "local"
	p.axqlLastQuery = ""
	q2 := "select * from sessions where updated_timestamp < current_date() - 3 limit 10;"
	h.runInline(func(startOff int) {
		out := h.waitForOutput(startOff, "Host: local")
		off := len(out)
		h.write(q2)
		h.write("\x12") // Ctrl-R runs
		resOut := h.waitForOutput(off, "[RESULTS]")
		plain := view.StripANSI(resOut[off:])
		for _, want := range []string{"rows 1-2 of 2", "stale-one", "stale-two"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("screenshot query 2 PTY results missing %q:\n%s", want, plain)
			}
		}
		h.write("a") // apply matching sessions to picker
	})
	if p.axqlLastQuery != q2 {
		t.Fatalf("saved draft after screenshot query 2 = %q, want %q", p.axqlLastQuery, q2)
	}
	if !p.axqlFilter.active {
		t.Fatal("apply ('a') did not activate AXQL filter")
	}
	got := testMatchIDs(p)
	slices.Sort(got)
	if !slices.Equal(got, []string{"old1", "old2"}) {
		t.Fatalf("screenshot query 2 applied matches = %v, want [old1 old2]", got)
	}
}

func TestAXQLPrivatePTYEscOrderVisualEditAndCancel(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "old1", Name: "stale-one", Harness: "claude", Dir: "/src/old1", Last: now.Add(-5 * 24 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	h := startAXQLPrivatePTY(t, p, 96, 24)

	// 1. Esc order: INSERT -> Esc -> NORMAL (does not close/lose text) -> v -> VISUAL move/select/edit -> i -> INSERT -> Esc -> NORMAL -> Esc closes!
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		h.write("select * from sessions limit 10")
		off := len(h.output())
		h.write("\x1b") // 1st Esc -> NORMAL
		normOut := h.waitForOutput(off, "[NORMAL]")
		if !strings.Contains(view.StripANSI(normOut[off:]), "limit 10") {
			t.Fatalf("1st Esc lost text:\n%s", view.StripANSI(normOut[off:]))
		}

		// Enter VISUAL ('v'), move left with h (selects "10"), verify visible inverse selection highlight (color & NO_COLOR), change with 'c' to "25;".
		off = len(h.output())
		h.write("vh")
		selOut := h.waitForOutput(off, "2 sel")
		assertVisualSelectionVisible(t, selOut[off:], "1", "0")
		off = len(h.output())
		h.write("c") // deletes "10" and enters INSERT
		h.waitForOutput(off, "[INSERT]")
		h.write("25;")

		// Esc -> NORMAL, 'o' opens a new line below in INSERT, then Esc -> NORMAL -> 'i' back to INSERT, then Esc -> NORMAL -> Esc closes.
		off = len(h.output())
		h.write("\x1b")
		h.waitForOutput(off, "[NORMAL]")
		off = len(h.output())
		h.write("o")
		h.waitForOutput(off, "[INSERT]")
		h.write("-- note")
		off = len(h.output())
		h.write("\x1b")
		h.waitForOutput(off, "[NORMAL]")
		// Move up with Up arrow, then back to INSERT with 'i', then Esc -> NORMAL -> Esc closes!
		h.write("\x1b[A")
		off = len(h.output())
		h.write("i")
		h.waitForOutput(off, "[INSERT]")
		off = len(h.output())
		h.write("\x1b")
		h.waitForOutput(off, "[NORMAL]")
		h.write("\x1b") // 2nd Esc from NORMAL closes!
	})
	want := "select * from sessions limit 25;\n-- note"
	if p.axqlLastQuery != want {
		t.Fatalf("PTY visual-edited query = %q, want %q", p.axqlLastQuery, want)
	}

	// 2. Ctrl-C cancels directly from INSERT while preserving draft.
	p.axqlLastQuery = "SELECT id FROM sessions"
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		off := len(h.output())
		h.write(" LIMIT 5")
		h.waitForOutput(off, "LIMIT 5")
		h.write("\x03") // Ctrl-C cancels
	})
	if p.axqlLastQuery != "SELECT id FROM sessions LIMIT 5" {
		t.Fatalf("Ctrl-C did not preserve draft: %q", p.axqlLastQuery)
	}
}

func TestAXQLPrivatePTYMultilineCompletionAndNarrowSizes(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "old1", Name: "stale-one", Harness: "claude", Dir: "/src/old1", Last: now.Add(-5 * 24 * time.Hour)}},
		{Details: session.Details{ID: "new1", Name: "fresh-one", Harness: "claude", Dir: "/src/new1", Last: now.Add(-2 * time.Hour)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	h := startAXQLPrivatePTY(t, p, 44, 12)

	// 1. Narrow 44x12: Tab completion + Ctrl-N/P + Ctrl-J multiline newline + Enter run.
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		h.write("SELECT ")
		h.write("upd")
		off := len(h.output())
		h.write("\x0e\x10\t") // Ctrl-N, Ctrl-P, Tab -> updated_timestamp
		h.waitForOutput(off, "updated_timestamp")
		h.write("\n") // Ctrl-J visible multiline newline
		h.write("FROM sessions\n")
		h.write("WHERE updated_timestamp < CURRENT_DATE()-3")
		off = len(h.output())
		h.write("\x1b[27;2;13~") // modifyOtherKeys Shift+Enter runs!
		resOut := h.waitForOutput(off, "[RESULTS]")
		plain := view.StripANSI(resOut[off:])
		if !strings.Contains(plain, "rows 1-1 of 1") {
			t.Fatalf("narrow PTY multiline run missing expected count:\n%s", plain)
		}
		h.write("\x1b")
	})
	wantMulti := "SELECT updated_timestamp\nFROM sessions\nWHERE updated_timestamp < CURRENT_DATE()-3"
	if p.axqlLastQuery != wantMulti {
		t.Fatalf("narrow PTY multiline+completion query = %q, want %q", p.axqlLastQuery, wantMulti)
	}
	if len(p.sc.lastFrame) > 12 {
		t.Fatalf("narrow 44x12 frame height %d > 12", len(p.sc.lastFrame))
	}
	for i, ln := range p.sc.lastFrame {
		if w := view.Width(ln); w > 44 {
			t.Fatalf("narrow 44x12 line %d width %d > 44: %q", i, w, view.StripANSI(ln))
		}
	}

	// 2. Narrow 40x12 wrapped error over real PTY (never clipped), closed with Esc -> Esc.
	p.sc.cols, p.sc.rows = 40, 12
	_ = pty.Setsize(h.master, &pty.Winsize{Rows: 12, Cols: 40})
	p.axqlLastQuery = ""
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")
		off := len(h.output())
		h.write("SELECT missing_column_wrap_pty FROM sessions\x1b[13;2u")
		errOut := h.waitForOutput(off, "Error:")
		plain := view.StripANSI(errOut[off:])
		noSpaces := strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(plain, "│", ""), " ", ""), "\n", "")
		if !strings.Contains(noSpaces, "missing_column_wrap_pty") {
			t.Fatalf("narrow 40x12 PTY error was clipped:\n%s", plain)
		}
		off = len(h.output())
		h.write("\x1b")
		h.waitForOutput(off, "[NORMAL]")
		h.write("\x1b")
	})
	if len(p.sc.lastFrame) > 12 {
		t.Fatalf("narrow 40x12 frame height %d > 12", len(p.sc.lastFrame))
	}
	for i, ln := range p.sc.lastFrame {
		if w := view.Width(ln); w > 40 {
			t.Fatalf("narrow 40x12 line %d width %d > 40: %q", i, w, view.StripANSI(ln))
		}
	}
}

func TestAXQLPrivatePTYWorksheetShiftEnterVisualBatchAndModeRestore(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	fx := newAXQLFixture(t, sessions, nil)
	p := fx.picker
	h := startAXQLPrivatePTY(t, p, 100, 26)

	var fullOut string
	h.runInline(func(startOff int) {
		h.waitForOutput(startOff, "[INSERT]")

		// Verify ordinary CR (\r) and LF (\n) insert newlines and never execute.
		h.write("SELECT id, name\rFROM sessions\nWHERE id = 's1';\rSELECT id, name FROM sessions WHERE id = 's2';")
		h.waitForOutput(startOff, "WHERE id = 's2';")

		// Repeat (:2) and release (:3) of Shift+Enter must NOT accidentally execute!
		h.write("\x1b[13;2:2u\x1b[13;2:3u\x1b[27;2:2;13~\x1b[27;2:3;13~")
		// Bracketed paste containing 4-byte Unicode + spoofed Shift+Enter must NOT execute or inject a newline!
		h.write("\x1b[200~ -- 𠮷𐍈\x1b[13;2u\x1b[201~")
		h.waitForOutput(startOff, "-- 𠮷𐍈")

		// Move cursor up to line 1 (statement 1), press CSI-u Shift+Enter -> executes ONLY statement 1 (alpha)!
		h.write("\x1b[A\x1b[A\x1b[A")
		off := len(h.output())
		h.write("\x1b[13;2u")
		res1 := h.waitForOutput(off, "[RESULTS]")
		plain1 := view.StripANSI(res1[off:])
		if !strings.Contains(plain1, "alpha") || !strings.Contains(plain1, "rows 1-1 of 1") {
			t.Fatalf("PTY statement-at-cursor run unexpected:\n%s", plain1)
		}

		// Return to editor ('i') -> Kitty flag-1 Esc (\x1b[27u) -> NORMAL -> Shift+Enter runs statement at cursor!
		off = len(h.output())
		h.write("i")
		h.waitForOutput(off, "[INSERT]")
		off = len(h.output())
		h.write("\x1b[27u") // Kitty CSI-u Esc
		h.waitForOutput(off, "[NORMAL]")
		off = len(h.output())
		h.write("\x1b[13;2u")
		h.waitForOutput(off, "[RESULTS]")

		// Return to editor ('i'), select entire buffer in VISUAL (Esc -> g -> v -> G -> $), run via modifyOtherKeys Shift+Enter!
		off = len(h.output())
		h.write("i")
		h.waitForOutput(off, "[INSERT]")
		off = len(h.output())
		h.write("\x1b[27u")
		h.waitForOutput(off, "[NORMAL]")
		h.write("g")
		off = len(h.output())
		h.write("v") // anchor at start of statement 1 in VISUAL
		h.waitForOutput(off, "[VISUAL]")
		h.write("G$")
		off = len(h.output())
		h.write("\x1b[27;2;13~") // modifyOtherKeys Shift+Enter
		batchOut := h.waitForOutput(off, "Result 1/2")
		if !strings.Contains(view.StripANSI(batchOut[off:]), "alpha") {
			t.Fatalf("PTY batch Result 1/2 missing alpha:\n%s", view.StripANSI(batchOut[off:]))
		}

		// Navigate ordered results with '}' and '{'.
		off = len(h.output())
		h.write("}")
		res2Out := h.waitForOutput(off, "Result 2/2")
		if !strings.Contains(view.StripANSI(res2Out[off:]), "bravo") {
			t.Fatalf("PTY batch Result 2/2 missing bravo:\n%s", view.StripANSI(res2Out[off:]))
		}
		off = len(h.output())
		h.write("{")
		h.waitForOutput(off, "Result 1/2")

		// Close cleanly via Kitty CSI-u Esc.
		h.write("\x1b[27u")
	})

	fullOut = h.output()
	// Verify balanced terminal mode negotiation & restoration on PTY output.
	if strings.Count(fullOut, kittyKeyboardPush) != 1 || strings.Count(fullOut, kittyKeyboardPop) != 1 {
		t.Fatalf("PTY kitty keyboard push/pop unbalanced: push=%d pop=%d", strings.Count(fullOut, kittyKeyboardPush), strings.Count(fullOut, kittyKeyboardPop))
	}
	if strings.Count(fullOut, modifyOtherKeysOn) != 1 || strings.Count(fullOut, modifyOtherKeysOff) != 1 {
		t.Fatalf("PTY modifyOtherKeys on/off unbalanced: on=%d off=%d", strings.Count(fullOut, modifyOtherKeysOn), strings.Count(fullOut, modifyOtherKeysOff))
	}
	if !strings.Contains(p.axqlLastQuery, "WHERE id = 's1';") || !strings.Contains(p.axqlLastQuery, "WHERE id = 's2'; -- 𠮷𐍈") || strings.HasSuffix(p.axqlLastQuery, "\n") {
		t.Fatalf("entire multi-statement draft (with 4-byte Unicode paste and no spoofed newline) was not preserved on close: %q", p.axqlLastQuery)
	}
}

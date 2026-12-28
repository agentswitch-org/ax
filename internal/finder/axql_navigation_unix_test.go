//go:build unix

package finder

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/pickerview"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLNavigationPrivatePTY(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := newAXQLFixture(t, axqlNavSessions(5), nil).picker
	p.axqlPageSize = 2
	h := startAXQLPrivatePTY(t, p, 100, 28)
	h.runInline(func(off int) {
		h.waitForOutput(off, "[INSERT]")
		h.write("\x1b[200~SELECT id, name FROM sessions ORDER BY id\x1b[201~\x1b[27u")
		out := h.waitForOutput(off, "[NORMAL]")
		h.write("\x12")
		out = h.waitForOutput(len(out), "[RESULTS]")
		h.write("lV")
		out = h.waitForOutput(len(out), "COLUMNS · all 5 rows")
		h.write("y")
		out = h.waitForOutput(len(out), "Yanked 5 lines")
		if got := fc.read(t); got != "value-00\nvalue-01\nvalue-02\nvalue-03\nvalue-04" {
			t.Fatalf("private clipboard: %q", got)
		}
		h.write("\x1b[106;2uV")
		out = h.waitForOutput(len(out), "LINES · y copy")
		h.write("y")
		out = h.waitForOutput(len(out), "Yanked ")
		if got := fc.read(t); !strings.Contains(got, "sessions") || strings.Contains(got, "\x1b") {
			t.Fatalf("detail line: %q", got)
		}
		h.write("\x1b[107;2uK")
		out = h.waitForOutput(len(out), "[NORMAL]")
		h.write("J")
		h.waitForOutput(len(out), "[RESULTS]")
		h.write("\x1b")
	})
	if fc.calls(t) != 2 || len(p.choice.Picked) != 0 {
		t.Fatal("unexpected side effect from PTY navigation")
	}
}

func TestAXQLNavigationColumnAllPages(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := axqlNavPicker(t, 9, 2)
	axqlNavKeys(t, p, "]][")
	rs := p.axql.activeResult()
	if rs.pageIdx != 1 || len(rs.pages) != 3 {
		t.Fatalf("priming cached pages failed: %s", p.axql.errText)
	}
	run := p.AXQL
	calls := 0
	p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
		if write || req.Confirm != "" || req.Cursor == "" || req.Query != rs.stmt.Text || calls == 0 && req.Cursor != rs.pages[2].NextCursor {
			t.Fatalf("not a read-only continuation: %+v", req)
		}
		calls++
		return run(ctx, req, write)
	}
	axqlNavKeys(t, p, "G$vg0y")
	if calls != 0 || fc.read(t) != "s02\tvalue-02\ns03\tvalue-03" {
		t.Fatalf("rectangle crossed page or included labels: %q", fc.read(t))
	}
	axqlNavKeys(t, p, "lVhy")
	var want []string
	for i := range 9 {
		want = append(want, fmt.Sprintf("s%02d\tvalue-%02d", i, i))
	}
	if calls != 2 || fc.calls(t) != 2 || fc.read(t) != strings.Join(want, "\n") || rs.pageIdx != 1 || p.axqlSelecting() {
		t.Fatalf("full columns: calls=%d text=%q err=%s", calls, fc.read(t), p.axql.errText)
	}
}

func TestAXQLNavigationColumnFailures(t *testing.T) {
	for _, tc := range []string{"stale", "partial", "repeat", "duplicate", "error", "oversize", "timeout", "width", "mutation"} {
		t.Run(tc, func(t *testing.T) {
			fc := installFakeClipboard(t, false)
			fc.writeInitial(t, "previous")
			p := axqlNavPicker(t, 6, 2)
			run := p.AXQL
			p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
				if write || req.Cursor == "" {
					t.Fatal("unexpected write or replay")
				}
				if tc == "timeout" {
					<-ctx.Done()
					return service.AXQLResponse{}, ctx.Err()
				}
				pg, err := run(ctx, req, write)
				if err != nil {
					t.Fatal(err)
				}
				switch tc {
				case "stale":
					pg.SnapshotAt = pg.SnapshotAt.Add(time.Second)
				case "partial":
					pg.NextCursor, pg.HasMore = "", false
				case "repeat":
					pg.NextCursor = req.Cursor
				case "duplicate":
					pg.Keys[0] = p.axql.activeResult().pages[0].Keys[0]
				case "error":
					return pg, errors.New("unavailable")
				case "oversize":
					pg.Rows[0][0] = strings.Repeat("x", maxAXQLYankBytes+1)
				case "width":
					pg.Rows[0] = nil
				case "mutation":
					pg.RequiresConfirm = true
				}
				return pg, nil
			}
			if tc == "timeout" {
				p.axqlBatchTimeout = time.Millisecond
			}
			axqlNavKeys(t, p, "Vy")
			if fc.calls(t) != 0 || fc.read(t) != "previous" || !p.axqlSelecting() || !strings.Contains(p.axql.errText, "Copy failed") {
				t.Fatalf("partial clipboard or missing failure: calls=%d err=%q", fc.calls(t), p.axql.errText)
			}
		})
	}
}

func TestAXQLNavigationColumnLateResponse(t *testing.T) {
	for _, action := range []string{"cancel", "switch", "edit"} {
		t.Run(action, func(t *testing.T) {
			fc := installFakeClipboard(t, false)
			p := axqlNavPicker(t, 4, 2)
			p.axqlExecReady = make(chan axqlExecMsg, 1)
			axqlNavKeys(t, p, "Vy")
			var msg axqlExecMsg
			select {
			case msg = <-p.axqlExecReady:
			case <-time.After(3 * time.Second):
				t.Fatal("collection hung")
			}
			if msg.err != nil {
				t.Fatal(msg.err)
			}
			switch action {
			case "cancel":
				p.cancelAXQLInFlight()
			case "switch":
				p.axql.results = append(p.axql.results, axqlResultSet{})
				p.nextAXQLResult()
			case "edit":
				p.setAXQLFocus(true)
			}
			p.handleAXQLExecMsg(msg)
			if fc.calls(t) != 0 || p.axql.inFlight {
				t.Fatal("late response wrote clipboard or left busy state")
			}
		})
	}
}

func TestAXQLNavigationGroupedAndWide(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := newGroupedMouseTestPicker(t, 24)
	if !p.activateNamedViewWithControls(pickerview.ViewSessionsLive, namedViewControls{groupID: "host_harness"}, true, true) {
		t.Fatal(p.axql.errText)
	}
	p.sc.cols, p.sc.rows = 40, 12
	rs := p.axql.activeResult()
	resp, _ := p.axql.currentResp()
	var want []string
	for _, row := range resp.Rows {
		want = append(want, formatAXQLValue(row[0]))
	}
	axqlNavKeys(t, p, "GVy")
	if fc.read(t) != strings.Join(want, "\n") || rs.rowTop == 0 {
		t.Fatalf("grouped selection missed offscreen rows or included headers: %q %s", fc.read(t), p.axql.errText)
	}
	p = axqlNavPicker(t, 1, 1)
	rs = p.axql.activeResult()
	pg := &rs.pages[0]
	long := strings.Repeat("界", 40) + "-end"
	pg.Rows[0] = []any{long, long, long}
	pg.Columns = []string{"first", "second", "third"}
	p.sc.cols, p.sc.rows = 40, 12
	axqlNavKeys(t, p, "$y")
	for _, width := range []int{40, 80, 140, 40} {
		p.sc.cols = width
		frame := p.frameLines()
		g := p.geometry()
		if !strings.Contains(view.StripANSI(frame[g.header.y]), "third") || !strings.Contains(frame[g.list.y], "\x1b[1;4;7m") || view.Width(frame[g.list.y]) > width {
			t.Fatalf("cursor not visible at %d: %q", width, frame[g.list.y])
		}
	}
	if fc.read(t) != long {
		t.Fatalf("clipped cell: %q", fc.read(t))
	}
}

func TestAXQLNavigationDetailGraphemes(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := axqlNavPicker(t, 2, 2)
	p.sc.cols = 45
	p.preview = []string{view.ANSI("36", "A界e\u0301B"), "", strings.Repeat("界", 50) + "Z", "last"}
	for range 20 {
		p.preview = append(p.preview, "tail")
	}
	axqlNavKeys(t, p, "Jlvly")
	if got := fc.read(t); got != "界e\u0301" {
		t.Fatalf("split wide/grapheme: %q", got)
	}
	axqlNavKeys(t, p, "jj$")
	if p.previewLeft == 0 || !strings.Contains(view.StripANSI(strings.Join(p.frameLines(), "\n")), "Z") {
		t.Fatal("wide detail caret offscreen")
	}
	axqlNavKeys(t, p, "Vgy")
	if got := fc.read(t); got != "A界e\u0301B\n\n"+p.preview[2] {
		t.Fatalf("reverse lines: %q", got)
	}
	axqlNavKeys(t, p, "vG")
	if p.previewTop == 0 || p.axql.detail.row != len(p.preview)-1 {
		t.Fatal("G did not extend beyond viewport")
	}
	p.handle(ev{t: evEsc})
	if !p.previewFocused || p.axqlSelecting() {
		t.Fatal("first Esc left detail")
	}
	p.handle(ev{t: evCtrl, r: 'u'})
	if p.previewTop >= p.previewMaxTop() {
		t.Fatal("Ctrl-U did not scroll")
	}
	p.handle(ev{t: evCtrl, r: 'd'})
	if p.previewTop != p.previewMaxTop() {
		t.Fatal("Ctrl-D did not scroll")
	}
	axqlNavKeys(t, p, "V")
	p.preview = []string{"different preview"}
	axqlNavKeys(t, p, "y")
	if fc.calls(t) != 2 {
		t.Fatal("copied text after replacement")
	}
}

func TestAXQLNavigationSlowYankInput(t *testing.T) {
	for _, tc := range []struct {
		name              string
		input             []ev
		startCol, wantCol int
	}{
		{"paste", []ev{{t: evPasteStart}, {t: evRune, r: 'q'}, {t: evPasteEnd}}, 0, 0},
		{"enter", []ev{{t: evEnter}}, 0, 0},
		{"home", []ev{{t: evHome}}, 1, 0},
		{"end", []ev{{t: evEnd}}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := installFakeClipboard(t, false)
			p := newAXQLFixture(t, axqlNavSessions(4), nil).picker
			p.axqlPageSize = 2
			openInlineAXQL(p, "SELECT id, name FROM sessions ORDER BY id;\nUPDATE sessions SET group = 'backend' WHERE harness = 'pi';\nSELECT name FROM sessions;")
			p.handle(ev{t: evEsc})
			axqlNavKeys(t, p, "gVG")
			p.handle(ev{t: evShiftEnter})
			if len(p.axql.results) != 2 || p.axql.activeResult().pendingToken == "" || !p.axql.hasQueuedStatements() {
				t.Fatalf("expected paused batch: %s", p.axql.errText)
			}
			p.prevAXQLResult()
			p.axql.activeResult().colCursor = tc.startCol
			// Hold a valid continuation until the picker has received the input.
			// An unbuffered channel orders the input before the worker reply.
			p.sc.events = make(chan ev)
			started, release := make(chan struct{}), make(chan struct{})
			run := p.AXQL
			p.AXQL = func(ctx context.Context, req service.AXQLRequest, write bool) (service.AXQLResponse, error) {
				if write || req.Cursor == "" {
					return service.AXQLResponse{}, errors.New("unexpected mutation or replay")
				}
				pg, err := run(ctx, req, false)
				close(started)
				select {
				case <-release:
				case <-time.After(3 * time.Second):
					return pg, errors.New("test did not release continuation")
				}
				return pg, err
			}
			opened := false
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.runEventLoop(nil, func(Choice) error { opened = true; return nil })
			}()
			defer func() {
				select {
				case <-done:
					return
				case p.sc.events <- ev{t: evEOF}:
				}
				<-done
			}()
			send := func(e ev) {
				t.Helper()
				select {
				case p.sc.events <- e:
				case <-time.After(3 * time.Second):
					t.Fatal("picker did not receive input")
				}
			}
			send(ev{t: evRune, r: 'V'})
			send(ev{t: evRune, r: 'y'})
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("no SELECT continuation")
			}
			for _, e := range tc.input {
				send(e)
			}
			close(release)
			h := &axqlPTYHarness{t: t, picker: p}
			want := "Copy canceled"
			if tc.name == "paste" {
				want = "Yanked 4 lines"
			}
			h.waitForOutput(0, want)
			send(ev{t: evEOF})
			<-done
			if opened || len(p.choice.Picked) != 0 || len(p.axql.results) != 2 || p.axql.results[1].pendingToken == "" || p.axql.resultIdx != 0 || p.inNonEditorPaste {
				t.Fatal("input escaped Visual mode or dismissed paused batch")
			}
			if tc.name == "paste" {
				if got := fc.read(t); got != "s00\ns01\ns02\ns03" {
					t.Fatalf("pasted q interrupted copy: %q", got)
				}
			} else if fc.calls(t) != 0 || !p.axqlSelecting() || p.axql.activeResult().colCursor != tc.wantCol {
				t.Fatalf("old range copied or wrong motion: clipboard=%q col=%d", fc.read(t), p.axql.activeResult().colCursor)
			}
		})
	}
}

func TestAXQLNavigationCanceledYankPasteDrain(t *testing.T) {
	p := axqlNavPicker(t, 4, 2)
	axqlNavKeys(t, p, "V")
	p.axqlExecReady = make(chan axqlExecMsg, 1)
	p.axql.inFlight = true
	p.axql.inFlightOp = axqlOpYank
	p.cancelAXQLInFlight()
	p.sc.events <- ev{t: evPasteStart}
	p.sc.events <- ev{t: evCtrlC}
	p.sc.events <- ev{t: evRune, r: 'q'}
	p.handleAXQLExecMsg(axqlExecMsg{op: axqlOpYank})
	if len(p.axql.pendingEvs) != 0 || !p.inNonEditorPaste {
		t.Fatal("paste escaped cancellation drain")
	}
	p.handle(ev{t: evCtrlC})
	axqlNavKeys(t, p, "q")
	p.handle(ev{t: evPasteEnd})
	axqlNavKeys(t, p, "l")
	if !p.axqlSelecting() || p.axql.activeResult().colCursor != 1 || p.inNonEditorPaste {
		t.Fatal("split paste escaped or swallowed following motion")
	}
}

func TestAXQLNavigationHorizontalDetailWheel(t *testing.T) {
	p := axqlNavPicker(t, 1, 1)
	p.sc.cols = 40
	p.preview = []string{view.ANSI("36", strings.Repeat("界", 40)+"tail")}
	axqlNavKeys(t, p, "Jv")
	g := p.geometry()
	wheel := func(button int) {
		p.handle(ev{t: evMouse, m: mouseEvent{x: g.preview.x + 2, y: g.preview.y, action: mouseWheel, button: button, mods: 4}})
		frame := p.frameLines()
		if !strings.Contains(frame[g.preview.y], "\x1b[1;4;7m") || view.Width(frame[g.preview.y]) > g.preview.w {
			t.Fatalf("hidden or clipped cursor: %q", frame[g.preview.y])
		}
	}
	wheel(1)
	if p.previewLeft != 9 || p.axql.detail.col != 10 || !p.axqlSelecting() {
		t.Fatalf("right pan snapped back: left=%d cursor=%d", p.previewLeft, p.axql.detail.col)
	}
	axqlNavKeys(t, p, "$")
	wheel(0)
	if p.previewLeft != 36 || p.axql.detail.col != 72 {
		t.Fatalf("left pan snapped back: left=%d cursor=%d", p.previewLeft, p.axql.detail.col)
	}
}

func TestAXQLNavigationWheelAcrossShortHeading(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := axqlNavPicker(t, 1, 1)
	p.sc.cols = 40
	p.preview = []string{"Title", view.ANSI("36", strings.Repeat("界", 30)+"tail")}
	axqlNavKeys(t, p, "Jvl")
	g := p.geometry()
	wheel := ev{t: evMouse, m: mouseEvent{x: g.preview.x + 3, y: g.preview.y + 1, action: mouseWheel, button: 1, mods: 4}}
	for _, want := range []int{9, 18, 25, 25} {
		p.handle(wheel)
		frame := p.frameLines()
		if p.previewLeft != want || view.Width(frame[g.preview.y+1]) > g.preview.w {
			t.Fatalf("pan over transcript: left=%d want=%d line=%q", p.previewLeft, want, frame[g.preview.y+1])
		}
	}
	if !strings.Contains(view.StripANSI(p.frameLines()[g.preview.y+1]), "tail") {
		t.Fatal("right edge of visible transcript not reachable")
	}
	axqlNavKeys(t, p, "y")
	if got := fc.read(t); got != "Ti" {
		t.Fatalf("horizontal wheel moved selection off heading: %q", got)
	}
	axqlNavKeys(t, p, "h")
	if p.previewLeft != 0 || !strings.Contains(p.frameLines()[g.preview.y], "\x1b[1;4;7mT") {
		t.Fatal("keyboard motion did not reveal the heading cursor")
	}
}

func TestAXQLNavigationApprovalIsolation(t *testing.T) {
	fc := installFakeClipboard(t, false)
	p := newAXQLFixture(t, axqlNavSessions(2), nil).picker
	openInlineAXQL(p, "UPDATE sessions SET group = 'backend' WHERE harness = 'pi';")
	p.handle(ev{t: evShiftEnter})
	rs := p.axql.activeResult()
	if rs == nil || rs.pendingToken == "" {
		t.Fatalf("missing pending token: %q", p.axql.errText)
	}
	prompts := 0
	p.confirmFn = func(string) bool { prompts++; return false }
	p.AXQL = func(context.Context, service.AXQLRequest, bool) (service.AXQLResponse, error) {
		t.Fatal("replayed mutation")
		return service.AXQLResponse{}, nil
	}
	axqlNavKeys(t, p, "VyJVyK")
	if prompts != 0 || fc.calls(t) != 2 || rs.pendingToken == "" {
		t.Fatalf("selection consumed approval: prompts=%d calls=%d", prompts, fc.calls(t))
	}
	axqlNavKeys(t, p, "y")
	if prompts != 1 || fc.calls(t) != 2 {
		t.Fatal("plain grid y no longer asks for approval")
	}
	p.axql.invalidatePendingOnEdit()
	axqlNavKeys(t, p, "y")
	if prompts != 1 || fc.calls(t) != 2 {
		t.Fatal("stale approval retained")
	}
}

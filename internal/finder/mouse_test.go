package finder

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func mousePicker(t *testing.T, layout string) *picker {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })
	p := loadingPicker()
	p.loading = false
	p.Config = config.Config{Layout: layout, Columns: []string{"harness", "opened", "title"}}
	p.sc = &screen{out: out, cols: 120, rows: 40, events: make(chan ev, 16)}
	for i := 0; i < 40; i++ {
		p.Sessions = append(p.Sessions, session.Session{Details: session.Details{ID: fmt.Sprint(i), Title: fmt.Sprintf("session %02d", i)}})
		p.matches = append(p.matches, i)
	}
	for i := 0; i < 100; i++ {
		p.preview = append(p.preview, fmt.Sprintf("transcript %03d", i))
	}
	p.previewStick = true
	p.placePreview()
	return p
}

func pointer(p *picker, action mouseAction, x, y int) bool {
	return p.handle(ev{t: evMouse, m: mouseEvent{x: x, y: y, action: action}})
}

func click(p *picker, x, y int) bool {
	pointer(p, mouseDown, x, y)
	return pointer(p, mouseUp, x, y)
}

func TestNavbarClicksCycleAndPersistGrouping(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 120
	p.hostMux = "tmux"
	p.locations = locationSidebar{scope: "composite:fixture", muxNames: []string{"herdr", "tmux"}}
	p.locations.rebuild()
	p.Hosts = []view.HostStatus{{Name: "local"}, {Name: "worker-a"}}
	p.scope, p.archive = stateChoices[0].scope, stateChoices[0].archive
	g := p.geometry()
	findNavControl := func(name string) int {
		t.Helper()
		for x := 0; x < p.sc.cols; x++ {
			if p.navControlAt(x) == name {
				return x + 2
			}
		}
		t.Fatalf("missing %s nav control in %q", name, view.StripANSI(p.frameLines()[0]))
		return -1
	}
	findToolbarControl := func(name string) int {
		t.Helper()
		for x := g.toolbar.x; x < g.toolbar.x+g.toolbar.w; x++ {
			if p.toolbarControlAt(x, g) == name {
				return x + 2
			}
		}
		t.Fatalf("missing %s toolbar control in %q", name, view.StripANSI(p.frameLines()[g.toolbar.y]))
		return -1
	}
	// Global scope bar (row 0): Host then Mux.
	xh, xm := findNavControl("host"), findNavControl("mux")
	if !(xh < xm) {
		t.Fatalf("global scope controls out of order: host=%d mux=%d (%q)", xh, xm, view.StripANSI(p.frameLines()[0]))
	}
	// Sessions pane toolbar (row 1): State then Group.
	xs, xg := findToolbarControl("state"), findToolbarControl("group")
	if !(xs < xg) {
		t.Fatalf("sessions toolbar controls out of order: state=%d group=%d (%q)", xs, xg, view.StripANSI(p.frameLines()[g.toolbar.y]))
	}
	for i := 1; i <= len(stateChoices); i++ {
		p.sc.events <- ev{t: evEsc}
		click(p, findToolbarControl("state"), g.toolbar.y)
		if want := stateChoices[i%len(stateChoices)].label; p.stateLabel() != want {
			t.Fatalf("state=%s, want %s", p.stateLabel(), want)
		}
	}
	dims := p.groupByDims()
	for i := 1; i <= len(dims); i++ {
		want := dims[i%len(dims)]
		p.sc.events <- ev{t: evEsc}
		click(p, findToolbarControl("group"), g.toolbar.y)
		if p.groupBy != want || loadPrefs().groupBy() != want {
			t.Fatalf("group=%s, saved=%s, want %s", p.groupBy, loadPrefs().groupBy(), want)
		}
	}
	p.sc.events <- ev{t: evEnter}
	click(p, findNavControl("host"), 0)
	if p.hostFilter == "" {
		t.Fatal("clicking host control did not cycle host filter")
	}
	x := findToolbarControl("group")
	pointer(p, mouseDown, x, g.toolbar.y)
	pointer(p, mouseUp, x, g.list.y+2)
	if p.groupBy != "" {
		t.Fatal("releasing outside a control activated it")
	}
}

func TestClippedMuxControlClicks(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.hostMux = "tmux"
	p.locations = locationSidebar{scope: "composite:fixture", muxNames: []string{"herdr", "tmux"}}
	p.locations.rebuild()
	// Single-host mode: Mux is leftmost in statusSegment; verify partial clipping of Mux on very narrow screens.
	brand := view.StripANSI(view.NavbarBrand()) + "  "
	for _, prefix := range []string{"C", "Cl", "Cli", "Clie", "Clien", "Client", "Client:", "Client: ↻", "Client: ↻ ", "Client: ↻ t", "Client: ↻ tm", "Client: ↻ tmux", "Client: ↻ tmux +"} {
		p.sc.cols = view.Width(brand) + view.Width(prefix)
		line := view.StripANSI(p.frameLines()[0])
		if !strings.HasSuffix(line, prefix) || line != brand+prefix {
			t.Fatalf("expected clipped prefix %q: %q", prefix, line)
		}
		left := p.sc.cols - view.Width(prefix)
		if p.navControlAt(left-1) == "mux" || p.navControlAt(p.sc.cols) == "mux" {
			t.Errorf("mux hit extends past %q", prefix)
		}
		for x := left; x < p.sc.cols; x++ {
			if p.navControlAt(x) != "mux" {
				t.Errorf("mux miss at cell %d of %q", x, line)
				break
			}
		}
	}
	p.sc.events <- ev{t: evEsc}
	click(p, p.sc.cols-1, 0)
	if p.locations.muxFilter != "herdr" {
		t.Fatalf("click did not cycle the mux filter: %q", p.locations.muxFilter)
	}
	// Multi-host with wide CJK host name: verify both Host and clipped Mux hit-test accurately.
	p.locations.muxFilter = ""
	p.hostFilter = "界"
	muxPrefix := "Host: ↻ 界  Client: ↻ t"
	p.sc.cols = view.Width(brand) + view.Width(muxPrefix)
	if got := p.navControlAt(p.sc.cols - 1); got != "mux" {
		t.Fatalf("clipped mux after CJK host: got %q, want mux (%q)", got, view.StripANSI(p.frameLines()[0]))
	}
	if got := p.navControlAt(view.Width(brand)); got != "host" {
		t.Fatalf("CJK host control miss: got %q, want host", got)
	}
	// Verify Target origin suffix is never treated as a clickable control.
	p.locations.origin = mux.Location{SessionID: "s", Session: "dev", WindowID: "w", Window: "Client: ↻ herdr"}
	p.sc.cols = 90
	body, suffix := p.navbarParts()
	if !strings.Contains(view.StripANSI(suffix), "Client: ↻ herdr") {
		t.Fatalf("expected Target suffix beside navbar: %q", view.StripANSI(body+suffix))
	}
	for x := view.Width(body); x < p.sc.cols; x++ {
		if p.navControlAt(x) != "" {
			t.Fatalf("Target suffix was treated as a control at cell %d", x)
		}
	}
}

func TestDragColumnPreviewsAndSavesOnRelease(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p := mousePicker(t, layout)
			p.Config.Columns = []string{"harness", "model"}
			p.sortCol = 1
			g := p.geometry()
			width := view.ColumnWidth(p.Config, 0)
			x := 2 + width
			before := loadPrefs()
			pointer(p, mouseDown, x, g.header.y)
			pointer(p, mouseDrag, x+8, g.header.y)
			if view.ColumnWidth(p.Config, 0) != width+8 || len(loadPrefs().Columns) != len(before.Columns) || p.sortCol != 1 {
				t.Fatal("drag did not preview, saved too early, or changed sort")
			}
			pointer(p, mouseUp, x+8, g.header.y)
			if len(loadPrefs().Columns) == 0 || loadPrefs().Columns[0].Width != width+8 {
				t.Fatal("released width did not persist")
			}
			click(p, 4, g.header.y)
			if p.sortCol != 0 {
				t.Fatal("header click no longer sorts")
			}
			p.listLeft = 5
			x = 2 - p.listLeft + width + 8 + 1 + view.ColumnWidth(p.Config, 1)
			last := view.ColumnWidth(p.Config, 1)
			pointer(p, mouseDown, x, g.header.y)
			pointer(p, mouseDrag, x-4, g.header.y)
			pointer(p, mouseUp, x-4, g.header.y)
			if view.ColumnWidth(p.Config, 1) != last-4 {
				t.Fatal("last-column resizing ignored horizontal scroll")
			}
		})
	}
}

func TestColumnDragSurvivesRefresh(t *testing.T) {
	p := mousePicker(t, "stacked")
	hy := p.geometry().header.y
	width := view.ColumnWidth(p.Config, 0)
	x := 2 + width
	pointer(p, mouseDown, x, hy)
	pointer(p, mouseDrag, x+5, hy)
	p.applyReindex(HostUpdate{Config: p.Config, Sessions: p.Sessions})
	if view.ColumnWidth(p.Config, 0) != width+5 || p.gesture.target != "" || loadPrefs().Columns[0].Width != width+5 {
		t.Fatal("refresh reset an in-progress width or retained a stale drag")
	}
}

func TestDoubleClickColumnEdgeAutoFits(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Columns = []string{"title", "harness"}
	p.selCol = 0
	p.resizeColumn(-60) // narrow saved width from default 80 -> 20
	longTitle := "a very long session title that exceeds twenty cells cleanly"
	p.Sessions[0].Title = longTitle
	hy := p.geometry().header.y
	origW := view.ColumnWidth(p.Config, 0)
	if origW != 20 {
		t.Fatalf("origW=%d want 20", origW)
	}
	edge := 2 + origW
	click(p, edge, hy)
	if view.ColumnWidth(p.Config, 0) != origW {
		t.Fatal("single click on column boundary resized immediately")
	}
	click(p, edge, hy)
	expandedW := view.ColumnWidth(p.Config, 0)
	if expandedW != len(longTitle) {
		t.Fatalf("double-click on column edge did not auto-fit: before=%d after=%d want=%d", origW, expandedW, len(longTitle))
	}
	// Second double-click on the new edge restores the saved width.
	edge2 := 2 + expandedW
	click(p, edge2, hy)
	click(p, edge2, hy)
	if got := view.ColumnWidth(p.Config, 0); got != origW {
		t.Fatalf("second double-click did not restore original width: got %d want %d", got, origW)
	}
}

func TestLayoutShortcutInputAndHint(t *testing.T) {
	p := mousePicker(t, "stacked")
	for _, input := range []string{"|"} {
		for _, e := range decodeString(t, input) {
			p.handle(e)
		}
		if p.layoutMode() != "side-by-side" || !p.geometry().sideBySide {
			t.Fatalf("%q did not switch layout", input)
		}
		for _, e := range decodeString(t, input) {
			p.handle(e)
		}
		if p.layoutMode() != "stacked" || p.geometry().sideBySide {
			t.Fatalf("%q did not switch back", input)
		}
	}
	p.sc.cols = 200
	if !strings.Contains(view.StripANSI(p.hintLine()), "| layout") {
		t.Fatal("layout shortcut missing from footer")
	}
	p.km = keys.Build(map[string][]string{"layout": {"ctrl-y"}})
	if !strings.Contains(view.StripANSI(p.hintLine()), "ctrl-y layout") {
		t.Fatal("footer did not follow key override")
	}
}

func TestMouseSelectOpenAndDrag(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p := mousePicker(t, layout)
			g := p.geometry()
			if click(p, 4, g.list.y+2) || p.cursor != 2 {
				t.Fatal("single click must select without opening")
			}
			// Tolerate slight horizontal pointer drift on the same row during double-click.
			pointer(p, mouseDown, 4, g.list.y+2)
			if !pointer(p, mouseUp, 6, g.list.y+2) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "2" {
				t.Fatal("double click with minor horizontal drift did not open selected session")
			}
			// Clicking an already-selected row should open it even after the double-click window expires.
			p = mousePicker(t, layout)
			if click(p, 4, g.list.y+2) || p.cursor != 2 {
				t.Fatal("first click on unselected row must only select")
			}
			p.lastClickTime = time.Now().Add(-5 * time.Second)
			if !click(p, 4, g.list.y+2) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "2" {
				t.Fatal("clicking an already-selected row did not open it")
			}
			p = mousePicker(t, layout)
			pointer(p, mouseDown, 4, g.list.y+1)
			pointer(p, mouseDrag, 4, g.list.y+4)
			if pointer(p, mouseUp, 4, g.list.y+4) {
				t.Fatal("drag opened a session")
			}
			if len(p.marks) != 4 || p.visual != -1 {
				t.Fatalf("drag marks=%v visual=%d", p.marks, p.visual)
			}
			p.handleMouse(mouseEvent{x: 4, y: g.list.y + 2, mods: 16, action: mouseDown})
			if p.marks[session.Key(p.Sessions[2])] || p.cursor != 2 {
				t.Fatal("ctrl click should toggle only its row")
			}
		})
	}
}

func TestMouseRoutesScrollAndFocus(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		p := mousePicker(t, layout)
		g := p.geometry()
		before := p.previewTop
		p.handleMouse(mouseEvent{x: g.preview.x + 2, y: g.preview.y + 2, action: mouseWheel})
		if p.cursor != 0 || p.previewTop != before-3 || p.previewStick {
			t.Fatal("preview wheel moved wrong pane or remained pinned")
		}
		p.handle(ev{t: evUp})
		if p.previewTop != before-4 {
			t.Fatal("focused preview did not receive arrow")
		}
		p.handleMouse(mouseEvent{x: 3, y: g.list.y, button: 1, action: mouseWheel})
		if p.cursor != 3 || p.previewTop != before-4 || p.previewFocused {
			t.Fatal("list wheel moved wrong pane")
		}
		click(p, g.preview.x+2, g.preview.y+2)
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evUp})
		if p.cursor != 2 {
			t.Fatal("escape did not restore list focus")
		}
	}
}

func TestMouseResizeBothLayoutsAndPersist(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		p := mousePicker(t, layout)
		g := p.geometry()
		pointer(p, mouseDown, g.divider.x, g.divider.y)
		x, y := g.divider.x, g.divider.y
		if g.sideBySide {
			x -= 10
		} else {
			y -= 5
		}
		pointer(p, mouseDrag, x, y)
		pointer(p, mouseUp, x, y)
		got := p.geometry()
		if got.preview == g.preview {
			t.Fatal("divider did not resize")
		}
		if g.sideBySide && got.divider.x != x {
			t.Fatalf("divider x=%d want %d", got.divider.x, x)
		}
		if !g.sideBySide && got.divider.y != y {
			t.Fatalf("divider y=%d want %d", got.divider.y, y)
		}
		prefs := loadPrefs()
		if prefs.StackedPreviewPercent != p.stackedPreviewPercent || prefs.SidePreviewPercent != p.sidePreviewPercent {
			t.Fatal("divider preference not saved")
		}
		if p.previewTop != p.previewMaxTop() {
			t.Fatal("resize lost preview bottom pin")
		}
		p.dispatch(keys.Layout)
		if p.layoutMode() == layout {
			t.Fatal("layout action did not toggle")
		}
		p.dispatch(keys.Layout)
		if p.geometry() != got {
			t.Fatal("layout toggle lost divider size")
		}
	}
}

func TestMouseCancelStaleGestures(t *testing.T) {
	p := mousePicker(t, "side-by-side")
	g := p.geometry()
	pointer(p, mouseDown, 4, g.list.y+1)
	p.matches[1], p.matches[2] = p.matches[2], p.matches[1]
	if pointer(p, mouseUp, 4, g.list.y+1) || p.lastClickKey != "" {
		t.Fatal("stale row gesture survived reorder")
	}
	pointer(p, mouseDown, g.divider.x, g.divider.y)
	p.sc.cols = 70
	pointer(p, mouseDrag, 10, 10)
	if p.gesture.target != "" || p.stackedPreviewPercent != 0 {
		t.Fatal("old horizontal gesture resized new vertical layout")
	}
	falseValue := false
	p.Config.Mouse = &falseValue
	old := p.cursor
	click(p, 4, g.list.y+4)
	if p.cursor != old {
		t.Fatal("mouse=false still accepted clicks")
	}
}

func TestMouseColumnSortAndHorizontalScroll(t *testing.T) {
	p := mousePicker(t, "side-by-side")
	p.Config.Columns = []string{"title", "opened", "harness"}
	p.sortCol, p.selCol = 2, 2
	click(p, 3, p.geometry().header.y)
	if p.sortCol != 0 || p.selCol != 0 {
		t.Fatal("header did not select/sort clicked column")
	}
	p.selCol = 2
	p.revealColumn()
	if p.listLeft == 0 {
		t.Fatal("offscreen column was not revealed")
	}
	g := p.geometry()
	p.handleMouse(mouseEvent{x: g.list.x + 2, y: g.list.y, button: 0, mods: 4, action: mouseWheel})
	if p.listLeft < 0 {
		t.Fatal("negative horizontal position")
	}
}

func TestSelectedModelWrapsWithoutHidingLatestMessage(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		p := mousePicker(t, layout)
		p.sc.cols = 90
		p.Sessions[0].ModelProvider = "example"
		p.Sessions[0].Model = "family/claude-example-long-identifier-20261219-instruct-extended"
		rect := p.geometry().preview
		frame := p.frameLines()
		var content strings.Builder
		for _, row := range frame[rect.y : rect.y+rect.h] {
			line := view.CellWindow(view.StripANSI(row), rect.x, rect.w)
			content.WriteString(strings.TrimSpace(line))
		}
		if got := content.String(); !strings.Contains(got, p.Sessions[0].Model) || !strings.Contains(got, "transcript 099") {
			t.Fatalf("%s: missing model or newest turn: %q", layout, got)
		}
	}
}

func TestPaneFramesStayInsideTerminal(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		p := mousePicker(t, layout)
		p.Sessions[0].Title = strings.Repeat("界", 100)
		for _, width := range []int{1, 20, 60, 80, 81, 100, 160} {
			for _, height := range []int{1, 5, 8, 24, 40} {
				p.sc.cols, p.sc.rows = width, height
				for _, percent := range []int{-1000, 1, 55, 99, 1000} {
					p.stackedPreviewPercent, p.sidePreviewPercent = percent, percent
					lines := p.frameLines()
					if len(lines) != height {
						t.Fatalf("%s %dx%d: %d rows", layout, width, height, len(lines))
					}
					for i, line := range lines {
						if view.Width(line) > width {
							t.Fatalf("%s %dx%d row %d width=%d", layout, width, height, i, view.Width(line))
						}
					}
				}
			}
		}
	}
}

func TestCellWindowPreservesColumns(t *testing.T) {
	for _, tc := range []struct {
		s             string
		offset, width int
		want          string
	}{
		{"ab界de", 2, 3, "界d"}, {"ab界de", 3, 3, " de"}, {"\x1b[31mabcdef\x1b[0m", 2, 3, "cde"},
		{"a\U0001f469\u200d\U0001f4bbbc", 1, 3, "\U0001f469\u200d\U0001f4bbb"}, {"a\U0001f469\u200d\U0001f4bbbc", 2, 3, " bc"}, {"e\u0301xyz", 1, 2, "xy"},
	} {
		if got := view.StripANSI(view.CellWindow(tc.s, tc.offset, tc.width)); got != tc.want {
			t.Fatalf("got %q want %q", got, tc.want)
		}
	}
}

func TestMouseReportingLifecycle(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	s := &screen{out: out}
	s.setMouse(true)
	s.setMouse(false)
	data, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != mouseReporting+mouseReportingOff {
		t.Fatalf("unexpected mouse modes %q", data)
	}
}

func TestEveryDisplayedHintHasAnAction(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 240
	for _, mode := range []int{mNormal, mFilter, mContent} {
		p.mode = mode
		line := view.StripANSI(p.hintLine())
		for _, part := range strings.Split(strings.TrimSpace(line), "  ") {
			if part == "" {
				continue
			}
			at := strings.Index(line, part)
			x := view.Width(line[:at])
			_, got, ok := p.hintBar(x)
			want, valid := hintEvent(part, 0)
			if !ok || !valid || got != want {
				t.Fatalf("unusable hint %q: %v %v", part, got, ok)
			}
		}
	}
}

func TestDisabledBindingsDoNotRenderInertHints(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.km = keys.Build(map[string][]string{"help": {}, "quit": {}})
	line := view.StripANSI(p.hintLine())
	if strings.Contains(line, "help") || strings.Contains(line, "quit") {
		t.Fatalf("disabled actions remained clickable-looking hints: %q", line)
	}
}

func TestHintClicksUseBothKeysAndRespectRelease(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 240
	press := func(text string, offset int) bool {
		t.Helper()
		line := view.StripANSI(p.hintLine())
		at := strings.Index(line, text)
		if at < 0 {
			t.Fatalf("missing %q in %q", text, line)
		}
		return click(p, view.Width(line[:at])+offset, p.geometry().promptY)
	}
	press("j/k", 0)
	if p.cursor != 1 {
		t.Fatal("down hint did not move")
	}
	press("j/k", 2)
	if p.cursor != 0 {
		t.Fatal("up hint did not move")
	}
	p.selCol = 0
	press("h/l", 2)
	if p.selCol != 1 {
		t.Fatal("right hint did not select next column")
	}
	press("h/l", 0)
	if p.selCol != 0 {
		t.Fatal("left hint did not select previous column")
	}
	press("| layout", 0)
	if !p.geometry().sideBySide {
		t.Fatal("layout hint did not toggle")
	}
	press("v select", 0)
	press("esc clear selection", 0)
	if p.visual >= 0 {
		t.Fatal("clear selection hint failed")
	}
	line := view.StripANSI(p.hintLine())
	at := strings.Index(line, "| layout")
	x := view.Width(line[:at])
	pointer(p, mouseDown, x, p.geometry().promptY)
	if pointer(p, mouseUp, 0, 0) {
		t.Fatal("release outside the hint activated it")
	}
	p.enterAllFilter()
	if !click(p, view.Width(view.StripANSI(p.hintLine()))-4, p.geometry().promptY+1) {
		t.Fatal("quit hint typed into the search instead of quitting")
	}
}

func TestHintClickFollowsRemappedKey(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 240
	p.km = keys.Build(map[string][]string{"layout": {"ctrl-y"}, "down": {"ctrl-j"}, "up": {"ctrl-k"}})
	line := view.StripANSI(p.hintLine())
	for _, label := range []string{"ctrl-j", "ctrl-y"} {
		at := strings.Index(line, label)
		click(p, view.Width(line[:at]), p.geometry().promptY)
	}
	if p.cursor != 1 || !p.geometry().sideBySide {
		t.Fatal("mouse hints ignored remapped bindings")
	}
}

func TestDragShowsGuideAndLiveWidth(t *testing.T) {
	p := mousePicker(t, "stacked")
	g := p.geometry()
	x := 2 + view.ColumnWidth(p.Config, 0)
	pointer(p, mouseDown, x, g.header.y)
	pointer(p, mouseDrag, x+6, g.header.y)
	frame := p.frameLines()
	for _, y := range []int{g.header.y, g.list.y, g.list.y + g.list.h - 1} {
		if got := view.StripANSI(view.CellWindow(frame[y], x+6, 1)); got != "│" {
			t.Fatalf("missing guide at row %d: %q", y, got)
		}
	}
	if !strings.Contains(view.StripANSI(p.footerLine()), "Harness width 17") {
		t.Fatal("drag has no live width")
	}
	pointer(p, mouseUp, x+6, g.header.y)
	if strings.Contains(view.StripANSI(p.frameLines()[g.list.y]), "│") {
		t.Fatal("guide remained after release")
	}
}

package finder

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func mousePicker(t *testing.T, layout string) *picker {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := loadingPicker()
	p.loading = false
	p.Config = config.Config{Layout: layout, Columns: []string{"harness", "opened", "title"}}
	p.sc = &screen{cols: 120, rows: 40}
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

func TestLayoutShortcutInputAndHint(t *testing.T) {
	p := mousePicker(t, "stacked")
	for _, input := range []string{"\\", "\x0c"} {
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
	if !strings.Contains(view.StripANSI(p.hintLine()), "\\ layout") {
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
			if !click(p, 4, g.list.y+2) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "2" {
				t.Fatal("double click did not open selected session")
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
	click(p, 3, 1)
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
		{"a👩‍💻bc", 1, 3, "👩‍💻b"}, {"a👩‍💻bc", 2, 3, " bc"}, {"éxyz", 1, 2, "xy"},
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

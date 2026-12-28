package finder

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/view"
)

func popupPointer(action mouseAction, x, y int) ev {
	return ev{t: evMouse, m: mouseEvent{action: action, x: x, y: y}}
}

func TestMenuMouseGestures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []ev
		cursor int
		accept bool
	}{
		{"click", []ev{popupPointer(mouseDown, 12, 6), popupPointer(mouseUp, 12, 6)}, 1, true},
		{"release only", []ev{popupPointer(mouseUp, 12, 6)}, 0, false},
		{"drag away", []ev{popupPointer(mouseDown, 12, 6), popupPointer(mouseDrag, 12, 7), popupPointer(mouseUp, 12, 7)}, 1, false},
		{"outside release", []ev{popupPointer(mouseDown, 12, 6), popupPointer(mouseUp, 0, 0)}, 1, false},
		{"wheel", []ev{{t: evMouse, m: mouseEvent{action: mouseWheel, x: 12, y: 5, button: 1}}}, 3, false},
		{"outside wheel", []ev{{t: evMouse, m: mouseEvent{action: mouseWheel, x: 0, y: 0, button: 1}}}, 0, false},
		{"keyboard cancels click", []ev{popupPointer(mouseDown, 12, 6), {t: evDown}, popupPointer(mouseUp, 12, 6)}, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			menu := &menuState{area: paneRect{10, 5, 20, 4}}
			accepted := false
			for _, event := range tc.events {
				e, handled := menu.input(event, 10, false, ev{t: evEnter})
				accepted = accepted || !handled && e.t == evEnter
			}
			if menu.cursor != tc.cursor || accepted != tc.accept {
				t.Fatalf("cursor=%d accepted=%t", menu.cursor, accepted)
			}
		})
	}
}

func TestPopupFilterClickAndEscape(t *testing.T) {
	sc := &screen{rows: 24, cols: 100, events: make(chan ev, 3)}
	m := &menuState{filter: filterNormal, cursor: 1}
	box := chooseBox(sc, "Move to Location", "", "lab", []string{"lab one", "lab two"}, nil, m)
	bounds := centeredBox(box, sc.rows, sc.cols)
	row := slices.IndexFunc(box, func(line string) bool { return strings.Contains(view.StripANSI(line), "❯ lab") })
	if row < 0 {
		t.Fatal("filter not rendered")
	}
	sc.events <- popupPointer(mouseDown, bounds.x+3, bounds.y+row)
	sc.events <- popupPointer(mouseUp, bounds.x+3, bounds.y+row)
	sc.events <- ev{t: evEsc}
	for _, want := range []filterMode{filterInsert, filterInsert, filterNormal} {
		if _, handled := m.nextFiltered(sc, 2, ev{t: evEnter}); !handled || m.filter != want || m.cursor != 1 {
			t.Fatalf("filter=%v cursor=%d handled=%v", m.filter, m.cursor, handled)
		}
	}
}

func TestMenuEmptyBodyDoesNotActivateControls(t *testing.T) {
	menu := &menuState{
		area: paneRect{10, 5, 20, 1}, controlArea: paneRect{10, 8, 20, 1},
		controls: []menuControl{{"Apply", ev{t: evEnter}}},
	}
	for _, e := range []ev{popupPointer(mouseDown, 12, 5), popupPointer(mouseUp, 12, 5)} {
		if _, handled := menu.input(e, 0, false, ev{t: evEnter}); !handled {
			t.Fatal("empty placeholder activated a control")
		}
	}
	menu.input(popupPointer(mouseDown, 12, 8), 0, false, ev{})
	if e, handled := menu.input(popupPointer(mouseUp, 12, 8), 0, false, ev{}); handled || e.t != evEnter {
		t.Fatal("control click did not activate")
	}
}

func TestStatePopupMouseSelection(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p := newTestPicker(nil, nil)
	p.sc = &screen{out: out, rows: 24, cols: 80, events: make(chan ev, 3)}
	menu := &menuState{filter: filterInsert}
	var labels []string
	for _, choice := range stateChoices {
		labels = append(labels, choice.label)
	}
	chooseBox(p.sc, "State", "", "", labels, nil, menu)
	for _, action := range []mouseAction{mouseDown, mouseUp} {
		p.sc.events <- popupPointer(action, menu.area.x+2, menu.area.y+2)
	}
	p.sc.events <- ev{t: evEsc}
	p.chooseState()
	if p.stateLabel() != "Needs you" {
		t.Fatalf("state=%s", p.stateLabel())
	}
}

func TestColumnPopupMouseToggleAndApply(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := newTestPicker(nil, nil)
	p.Config = view.WithDefaultColumns(config.Config{})
	want := append([]string(nil), p.Config.Columns[1:]...)
	runColumnKeys(t, p)
	var clicks []ev
	for _, label := range []string{"[x] Harness", "Enter apply"} {
		found := false
		for y, line := range p.sc.lastFrame {
			if x := strings.Index(view.StripANSI(line), label); x >= 0 {
				clicks = append(clicks, popupPointer(mouseDown, x, y), popupPointer(mouseUp, x, y))
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("column menu lacks %q", label)
		}
	}
	runColumnKeys(t, p, clicks...)
	if !reflect.DeepEqual(p.Config.Columns, want) {
		t.Fatalf("mouse edit=%v, want %v", p.Config.Columns, want)
	}
	if len(loadPrefs().Columns) == 0 {
		t.Fatal("mouse apply was not saved")
	}
}

func TestConfirmPopupMouseButtons(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	for _, yes := range []bool{false, true} {
		p := newTestPicker(nil, nil)
		p.sc = &screen{out: out, rows: 24, cols: 80, events: make(chan ev, 3)}
		menu := &menuState{}
		p.confirmBox("Stop session?", false, menu)
		x := menu.controlArea.x + 1
		if yes {
			x += 9
		}
		for _, action := range []mouseAction{mouseDown, mouseUp} {
			p.sc.events <- popupPointer(action, x, menu.controlArea.y)
		}
		p.sc.events <- ev{t: evEsc}
		if got := p.confirm("Stop session?"); got != yes {
			t.Fatalf("accepted=%t, want %t", got, yes)
		}
	}
}

func TestColumnPopupAllFooterHintsRespond(t *testing.T) {
	p := newTestPicker(nil, nil)
	p.Config = view.WithDefaultColumns(config.Config{})
	p.sc = &screen{rows: 30, cols: 120}
	menu := &menuState{}
	rows := p.currentColRows()
	menu.viewport(len(rows), p.colBodyRows())
	p.colBox(rows, colMatches(rows, ""), menu, "", "")
	for _, hint := range menu.hints {
		menu.cursor = 1
		at := strings.Index(menu.hintLine, hint.text)
		x := menu.hintArea.x + view.Width(menu.hintLine[:at])
		y := menu.hintArea.y
		menu.input(popupPointer(mouseDown, x, y), len(rows), false, ev{t: evEnter})
		got, handled := menu.input(popupPointer(mouseUp, x, y), len(rows), false, ev{t: evEnter})
		if hint.event.t == evUp || hint.event.t == evDown {
			want := 0
			if hint.event.t == evDown {
				want = 2
			}
			if !handled || menu.cursor != want {
				t.Fatalf("hint %q did not move to %d", hint.text, want)
			}
		} else if handled || got != hint.event {
			t.Fatalf("hint %q returned %v, handled=%t", hint.text, got, handled)
		}
	}
}

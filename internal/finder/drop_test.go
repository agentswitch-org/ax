package finder

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func sessionDropPicker(t *testing.T, layout string) (*picker, *shellTargetMux, mux.Location) {
	t.Helper()
	p := mousePicker(t, layout)
	p.Config.DefaultLocation = "all"
	dst := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	mx := &shellTargetMux{inv: mux.Inventory{Scope: "tmux:drop", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}}}
	p.mx = mx
	p.applyLocations(&mx.inv, nil)
	p.recompute()
	p.OnPlace = func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
		t.Fatal("unexpected placement")
		return mux.Location{}, nil
	}
	return p, mx, dst
}

func TestSessionDropPreviewsWithoutFiltering(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p, _, dst := sessionDropPicker(t, layout)
			g := p.geometry()
			calls := 0
			p.OnPlace = func(_ config.Config, picked, _ []session.Session, got mux.Location) (mux.Location, map[string]error) {
				calls++
				if got != dst || !slices.Equal(ids(picked), []string{"1"}) {
					t.Fatalf("moved %v to %+v", ids(picked), got)
				}
				return got, nil
			}
			p.marks["7"] = true                 // starting outside a selection moves just the pressed row
			dstY := p.locations.firstRowY() + 3 // All(0), Live(1), work(2), api(3)
			pointer(p, mouseDown, g.list.x+8, g.list.y+1)
			pointer(p, mouseDrag, g.list.x+2, g.list.y+5)
			pointer(p, mouseDrag, 4, dstY)
			if calls != 0 || p.locations.focused || p.locations.selected != (locationRow{}) || len(p.matches) != 40 || p.visual >= 0 || p.cursor != 1 {
				t.Fatal("drag committed early, filtered the list, or kept a diagonal range")
			}
			if frame := p.frameLines(); !strings.HasPrefix(view.StripANSI(frame[dstY]), "→ ") || !strings.Contains(view.StripANSI(p.footerLine()), "Move 1 → work / api") {
				t.Fatal("missing destination preview")
			}
			if pointer(p, mouseUp, 4, dstY) || calls != 1 || p.locations.selected.Location != dst || p.gesture.target != "" || len(p.marks) != 0 || p.lastClickKey != "" {
				t.Fatalf("drop did not finish in the destination: %d calls, %q", calls, p.notice)
			}
		})
	}
}

func TestSessionDragKeepsMarkedRowsUntilRelease(t *testing.T) {
	p, _, dst := sessionDropPicker(t, "side-by-side")
	g := p.geometry()
	x, y := g.list.x+2, g.list.y
	pointer(p, mouseDown, x, y+1)
	pointer(p, mouseDrag, x, y+2)
	pointer(p, mouseUp, x, y+2)
	p.handleMouse(mouseEvent{action: mouseDown, x: x, y: y + 5, mods: 16})
	pointer(p, mouseUp, x, y+5)
	dstY := p.locations.firstRowY() + 3
	pointer(p, mouseDown, x, y+2)
	pointer(p, mouseDrag, 4, dstY)
	p.handle(ev{t: evEsc})
	pointer(p, mouseUp, 4, dstY)
	if !slices.Equal(ids(p.selection()), []string{"1", "2", "5"}) || p.locations.focused {
		t.Fatalf("Esc lost the selection: %v", p.marks)
	}
	p.OnPlace = func(_ config.Config, picked, _ []session.Session, got mux.Location) (mux.Location, map[string]error) {
		if got != dst || !slices.Equal(ids(picked), []string{"1", "2", "5"}) {
			t.Fatalf("moved %v to %+v", ids(picked), got)
		}
		return dst, nil
	}
	// A terminal can coalesce all intermediate motion before the release.
	pointer(p, mouseDown, x, y+5)
	pointer(p, mouseUp, 4, dstY)
	if p.locations.selected.Location != dst || len(p.marks) != 0 {
		t.Fatal("marked drop failed:", p.notice)
	}
}

func TestSessionDropSelectionAndPartialFailure(t *testing.T) {
	p, _, parent := sessionDropPicker(t, "stacked")
	parent.WindowID, parent.Window = "", ""
	g := p.geometry()
	p.marks["1"] = true
	p.cursor, p.visual, p.visualKey = 5, 3, "3"
	p.OnPlace = func(_ config.Config, picked, _ []session.Session, got mux.Location) (mux.Location, map[string]error) {
		if got != parent || !slices.Equal(ids(picked), []string{"1", "3", "4", "5"}) {
			t.Fatalf("moved %v to %+v", ids(picked), got)
		}
		return parent, map[string]error{"4": errors.New("cannot move")}
	}
	parentY := p.locations.firstRowY() + 2
	pointer(p, mouseDown, g.list.x+6, g.list.y+4)
	pointer(p, mouseDrag, g.list.x+1, g.list.y)
	pointer(p, mouseDrag, 3, parentY)
	if !strings.Contains(view.StripANSI(p.footerLine()), "separate windows in work") {
		t.Fatalf("missing separate child Location hint: %q", view.StripANSI(p.footerLine()))
	}
	p.sc.events <- ev{t: evCtrlC}
	pointer(p, mouseUp, 3, parentY)
	frame := view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	if !strings.Contains(frame, "cannot move") || !strings.Contains(frame, "Session: 4") || len(p.marks) != 1 || !p.marks["4"] || p.visual >= 0 {
		t.Fatalf("failed Session not retained: %v\n%s", p.marks, frame)
	}
}

func TestSessionDropScrollFilteredLocations(t *testing.T) {
	p, mx, dst := sessionDropPicker(t, "stacked")
	p.sc.rows = 10
	for i := range 10 {
		row := dst
		row.WindowID, row.Window = fmt.Sprintf("@%d", 10+i), fmt.Sprintf("slot %02d", i)
		mx.inv.Windows[row.Key()] = mux.LocationRecord{Location: row, Agents: []string{"1"}}
	}
	p.locations.query = "slot"
	p.applyLocations(&mx.inv, nil)
	p.recompute()
	selected := p.locations.selected
	g := p.geometry()
	pointer(p, mouseDown, g.list.x+4, g.list.y)
	pointer(p, mouseDrag, 5, 9)
	p.handleMouse(mouseEvent{action: mouseWheel, button: 1, x: 5, y: 9})
	line := view.StripANSI(p.frameLines()[9])
	if !strings.HasPrefix(line, "→ ") || !strings.Contains(line, "slot 08") || p.locations.selected != selected {
		t.Fatal("scroll filtered Sessions or highlighted the wrong row:", line)
	}
	p.OnPlace = func(_ config.Config, picked, _ []session.Session, got mux.Location) (mux.Location, map[string]error) {
		if got.WindowID != "@18" || !slices.Equal(ids(picked), []string{"1"}) {
			t.Fatalf("moved %v to %+v", ids(picked), got)
		}
		return got, nil
	}
	pointer(p, mouseUp, 5, 9)
	if p.locations.selected.WindowID != "@18" {
		t.Fatal("missed scrolled destination:", p.notice)
	}
}

func TestSessionDropRejectsInvalidOrChangedLocations(t *testing.T) {
	for _, scenario := range []string{"all", "live", "unlocated", "blank", "divider", "outside", "escape", "closed", "unavailable", "unsupported", "replaced", "reordered", "stale source", "group"} {
		t.Run(scenario, func(t *testing.T) {
			p, mx, dst := sessionDropPicker(t, "stacked")
			g := p.geometry()
			first := p.locations.firstRowY()
			x, y := 4, first+3
			switch scenario {
			case "all":
				y = first
			case "live":
				y = first + 1
			case "unlocated":
				y = first + 4
			case "blank":
				y = first + 5
			case "closed":
				delete(mx.inv.Windows, dst.Key())
				p.applyLocations(&mx.inv, nil)
			case "unavailable":
				p.applyLocations(&mx.inv, errors.New("disconnected"))
			case "unsupported":
				p.OnPlace = nil
			case "group":
				p.groupBy = "dir"
				p.recompute()
			}
			pointer(p, mouseDown, g.list.x+4, g.list.y)
			pointer(p, mouseDrag, x, y)
			switch scenario {
			case "escape":
				p.handle(ev{t: evEsc})
			case "outside":
				x = g.list.x + 2
			case "divider":
				x = g.list.x - 1
			case "replaced", "reordered":
				delete(mx.inv.Windows, dst.Key())
				dst.WindowID = "@2" // same name, different Target
				mx.inv.Windows[dst.Key()] = mux.LocationRecord{Location: dst}
				if scenario == "reordered" {
					p.applyLocations(&mx.inv, nil)
				}
			case "stale source":
				p.matches[0], p.matches[1] = p.matches[1], p.matches[0]
			}
			if pointer(p, mouseUp, x, y) || p.gesture.target != "" || p.visual >= 0 || len(p.marks) != 0 || p.locations.focused || p.locations.selected != (locationRow{}) {
				t.Fatal("invalid drop acted on the picker")
			}
			if scenario == "unsupported" && p.notice != moveUnsupported {
				t.Fatal("unsupported gesture not reported")
			}
		})
	}
}

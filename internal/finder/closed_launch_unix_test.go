//go:build unix

package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestClosedLaunchPickerPTY(t *testing.T) {
	p := mousePicker(t, "stacked")
	saved := mux.Location{Instance: "rex:server", SessionID: "old", Session: "Orchard", WindowID: "gone", Window: "review"}
	parent := saved
	parent.WindowID, parent.Window = "", ""
	live := mux.Location{Instance: saved.Instance, SessionID: "live", Session: "Elsewhere", WindowID: "0", Window: "main"}
	inv := mux.Inventory{Scope: "rex:fixture", Complete: true, Windows: map[string]mux.LocationRecord{live.Key(): {Location: live}}}
	p.applyLocationsWithRecords(&inv, nil, map[string]mux.LocationRecord{live.Key(): {Location: live}, saved.Key(): {Location: saved, Agents: []string{"stopped-omp"}}}, nil)
	p.locations.focused = true
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	old, err := makeRawInput(slave)
	if err != nil {
		t.Fatal(err)
	}
	defer restoreInput(slave, old)
	stop, done := make(chan struct{}), make(chan struct{})
	cancel, err := startInputReader(slave, p.sc.events, stop, done)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { close(stop); cancel() }()
	press := func(keys string) bool {
		t.Helper()
		p.choice = Choice{}
		if _, err := master.WriteString(keys); err != nil {
			t.Fatal(err)
		}
		return p.handle(recvEv(t, p.sc.events))
	}
	for _, row := range p.locations.visible {
		if row.Location == parent || row.Location == saved {
			p.chooseLocation(row)
			for _, key := range []string{"c", "C"} {
				// A regression to the destination popup must cancel, not stall.
				if !press(key+"\x03") || p.choice.New != (key == "c") || p.choice.NewArgs != (key == "C") || p.choice.ClosedLaunch == nil || p.choice.ClosedLaunch.Child() != row.Window || p.choice.NewLocation != (mux.Location{Instance: saved.Instance, Session: saved.Session}) || len(p.choice.Picked) != 0 {
					t.Fatalf("%s at %v: %+v, %s", key, row, p.choice, p.notice)
				}
				if recvEv(t, p.sc.events).t != evCtrlC {
					t.Fatal("unexpected dialog consumed cancel")
				}
			}
		}
	}
	if p.choice.ClosedLaunch == nil || p.choice.ClosedLaunch.Child() != saved.Window {
		t.Fatal("did not exercise the closed child")
	}
	p.chooseLocation(locationRow{liveOnly: true})
	p.locations.hideClosed = true
	p.locations.rebuild()
	before := p.locations.selected
	if press("c\x03") || !p.locations.focused || p.locations.selected != before || !p.locations.hideClosed || p.choice.New {
		t.Fatal("cancel changed selection or visibility")
	}
	frame := view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	if !strings.Contains(frame, "Orchard / review · closed") || !strings.Contains(frame, "Orchard · closed") || !strings.Contains(frame, "Elsewhere / main") || !strings.Contains(frame, NewTargetLabel) {
		t.Fatal(frame)
	}
	t.Log("destination popup:", frame)
	if !press("Creview\r") || !p.choice.NewArgs || p.choice.ClosedLaunch == nil || p.choice.ClosedLaunch.Child() != "review" {
		t.Fatalf("hidden history choice: %+v, %s", p.choice, p.notice)
	}
	p.locations.selected = locationRow{Location: saved, host: "peer", closed: true}
	if press("c\x03") || !strings.Contains(p.notice, "local") {
		t.Fatal("peer row reached a local launch")
	}
	recvEv(t, p.sc.events)
	p.locations.selected.host = ""
	inv.Complete = false
	if press("C\x03") || !strings.Contains(p.notice, "complete") {
		t.Fatal("partial inventory reached a local launch")
	}
}

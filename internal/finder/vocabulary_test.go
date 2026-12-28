package finder

import (
	"os"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestLocationVocabularyActiveControlsTitlesAndNativeLevels(t *testing.T) {
	// 1. Session column header uses Location while preserving column key "win".
	p := mousePicker(t, "stacked")
	p.sc.cols = 220
	p.Config.Columns = []string{"name", "win"}
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	if !strings.Contains(frame, "Location") || strings.Contains(frame, "Target") {
		t.Fatalf("picker columns leaked legacy Target header:\n%s", frame)
	}

	// 2. Unmanaged Move to Location popup title and native parent vs child labels.
	parentLoc := mux.Location{Instance: "tmux:test", SessionID: "$1", Session: "work"}
	winLoc := mux.Location{Instance: "tmux:test", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	inv := mux.Inventory{
		Scope:    "tmux:test",
		Complete: true,
		Windows:  map[string]mux.LocationRecord{winLoc.Key(): {Location: winLoc}},
	}
	p.mx = &shellTargetMux{inv: inv}
	p.applyLocations(&inv, nil)
	p.OnPlace = func(_ config.Config, _ []session.Session, _ []session.Session, dest mux.Location) (mux.Location, map[string]error) {
		return dest, nil
	}
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "M move to location") || strings.Contains(hint, "target") {
		t.Fatalf("unmanaged hint line = %q", hint)
	}

	out, err := os.CreateTemp(t.TempDir(), "move-screen")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close() })
	p.sc.out = out
	p.sc.events = make(chan ev, 32)
	for _, r := range "fresh" {
		p.sc.events <- ev{t: evRune, r: r}
	}
	p.sc.events <- ev{t: evCtrlC}
	p.moveSelected()
	rawMove, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	moveScreen := view.StripANSI(string(rawMove))
	for _, want := range []string{"Move to Location", "New Location", "Separate window in work", "New window in new tmux session"} {
		if !strings.Contains(moveScreen, want) {
			t.Fatalf("Move to Location modal missing %q:\n%s", want, moveScreen)
		}
	}
	if strings.Contains(moveScreen, "Target") || strings.Contains(moveScreen, "target") {
		t.Fatalf("Move to Location modal leaked legacy Target wording:\n%s", moveScreen)
	}

	// 3. Managed session: Prefer Location hint, managedMoveTargets, noAttachedTarget, and Preferred Location flash.
	pManaged := mousePicker(t, "stacked")
	pManaged.sc.cols = 220
	attached := mux.Location{SessionID: "$1", Session: "review", WindowID: "@2", Window: "desk"}
	run := &broker.Info{
		ID:      "m1",
		Harness: "claude",
		RunID:   "run-1",
		Clients: []int{201},
	}
	pManaged.Sessions = []session.Session{{
		Details:      session.Details{ID: "m1", Name: "managed-one", Harness: "claude"},
		Managed:      true,
		ManagedRunID: "run-1",
		ManagedRun:   run,
	}}
	pManaged.Meta = map[string]view.RowMeta{"m1": {Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-1"}}}
	mInv := mux.Inventory{
		Scope:    "tmux:test",
		Complete: true,
		Windows:  map[string]mux.LocationRecord{attached.Key(): {Location: attached}},
		Panes:    []mux.Pane{{ID: "%2", Locator: "%2", Location: attached, SessionID: "m1", Agent: "claude", Managed: true, SessionVerified: true, PID: 201, Cmd: "ax"}},
	}
	pManaged.Inventory = &mInv
	pManaged.applyLocations(&mInv, nil)
	pManaged.recompute()
	pManaged.OnPlace = func(_ config.Config, _ []session.Session, _ []session.Session, dest mux.Location) (mux.Location, map[string]error) {
		return dest, nil
	}
	if hint := view.StripANSI(pManaged.hintLine()); !strings.Contains(hint, "M prefer location") || strings.Contains(hint, "target") {
		t.Fatalf("managed hint line = %q", hint)
	}
	if targets, problem := pManaged.managedMoveTargets(pManaged.Sessions); problem != "" || targets[attached.Key()] != 1 {
		t.Fatalf("managedMoveTargets = (%v, %q)", targets, problem)
	}
	// Managed session without OnPlace reports Location-based guidance.
	pManaged.OnPlace = nil
	pManaged.moveSelected()
	if !strings.Contains(pManaged.notice, "No shared attached Location") || strings.Contains(pManaged.notice, "Target") {
		t.Fatalf("noAttachedTarget notice = %q", pManaged.notice)
	}
	// Mixed managed + unmanaged batch reports Location wording.
	if _, problem := pManaged.managedMoveTargets([]session.Session{pManaged.Sessions[0], {Details: session.Details{ID: "u1", Harness: "claude"}}}); !strings.Contains(problem, "preferred Location") || strings.Contains(problem, "Target") {
		t.Fatalf("mixed managed batch error = %q", problem)
	}
	// Confirming placement on managed session flashes Preferred Location.
	pManaged.OnPlace = func(_ config.Config, _ []session.Session, _ []session.Session, dest mux.Location) (mux.Location, map[string]error) {
		return dest, nil
	}
	pManaged.placeSessions(pManaged.Sessions, attached)
	if !strings.Contains(pManaged.flashText, "Preferred Location:") || strings.Contains(pManaged.flashText, "Target") {
		t.Fatalf("Preferred Location flash = %q", pManaged.flashText)
	}

	// 4. Go to Location notices preserve go_to_target binding without legacy wording.
	pEmpty := mousePicker(t, "stacked")
	pEmpty.matches = nil
	pEmpty.dispatch(keys.GoToTarget)
	if pEmpty.notice != "Highlight a Session to go to its Location" {
		t.Fatalf("empty Go to Location notice = %q", pEmpty.notice)
	}
	pEmpty.recompute()
	pEmpty.dispatch(keys.GoToTarget)
	if pEmpty.notice != "No unique live Location for this Session in the current view" {
		t.Fatalf("missing live Location notice = %q", pEmpty.notice)
	}

	// 5. Composite controls fallback never exposes "Target".
	if got := locationChildLabel(mux.Controls("composite")); got != "child Location" {
		t.Fatalf("composite locationChildLabel = %q, want child Location", got)
	}
	_ = parentLoc
}

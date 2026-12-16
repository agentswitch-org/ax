package finder

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestPickerRestoreBannerAndKeyDispatch(t *testing.T) {
	restoredCalled := false
	p := newTestPicker(
		[]session.Session{{Details: session.Details{ID: "s1", Harness: "claude", Title: "Demo"}}},
		map[string]view.RowMeta{"s1": {}},
	)
	p.RestorePlan = RestoreSummary{
		Items: []RestoreItem{
			{SessionID: "s1", Harness: "claude", Title: "Demo", Target: "work / ax", PaneIndex: 0, InPlace: true, Yolo: true},
			{SessionID: "s2", Harness: "codex", Title: "API", Target: "work / api", PaneIndex: 0, InPlace: false},
		},
	}
	p.OnRestore = func() (int, int, error) {
		restoredCalled = true
		return 2, 0, nil
	}

	alert := view.StripANSI(p.toolbarAlert())
	if !strings.Contains(alert, "Restore 2 sessions? (r)") {
		t.Fatalf("toolbarAlert = %q, want restore banner", alert)
	}
	hints := view.StripANSI(p.hintLine())
	if !strings.Contains(hints, "r restore 2") {
		t.Fatalf("hintLine = %q, want restore hint", hints)
	}

	// Render modal box directly and verify content (monochrome, includes target + YOLO).
	p.sc = &screen{rows: 30, cols: 100}
	top := 0
	menu := &menuState{}
	box := strings.Join(p.restoreModalBox(p.RestorePlan.Items, 0, &top, menu), "\n")
	p.sc = nil
	plain := view.StripANSI(box)
	for _, want := range []string{"Restore 2 dead sessions?", "work / ax [pane 0]", "Demo (claude, YOLO)", "work / api [new target]", "restore", "dismiss", "cancel"} {
		if !strings.Contains(plain, want) {
			t.Fatalf("restore modal missing %q:\n%s", want, plain)
		}
	}

	// Dispatching keys.Restore in headless test picker triggers executeRestore cleanly.
	if p.km.Lookup("r") != keys.Restore {
		t.Fatalf("expected 'r' to map to keys.Restore, got %q", p.km.Lookup("r"))
	}
	p.dispatch(keys.Restore)
	if !restoredCalled {
		t.Fatal("expected OnRestore callback to run")
	}
	if p.restoreCount() != 0 {
		t.Fatalf("expected RestorePlan cleared after restore, got %d", p.restoreCount())
	}
	if !strings.Contains(view.StripANSI(p.flashText), "Restored 2 sessions") {
		t.Fatalf("unexpected flashText = %q", view.StripANSI(p.flashText))
	}
}

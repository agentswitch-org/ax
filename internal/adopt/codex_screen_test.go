package adopt

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

const codexReady = "› Ask anything\n\n  GPT-6.3-Astra xhigh · ~/work · Review findings\n  ← for agents · ? for shortcuts      ⚠ 1 warning · f2 to view"
const codexApproval = "› 1. Yes, proceed (y)\n  2. No, and tell Codex what to do differently (esc)\n\n  Press enter to confirm or esc to cancel"
const codexBusy = "• Working (1m 32s • esc to interrupt)\n  └ Tip: Try a shortcut\n\n\n" + codexReady

func TestCodexThreadIDComesFromStatusItem(t *testing.T) {
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	screen := "› prompt\n\n──────────────\n  " + id + " · fixture-model default"
	for _, bad := range []string{id + "\n" + codexReady, screen + "\n" + codexApproval, "› " + id + "\n? for shortcuts", screen + " · " + id} {
		if got := codexScreen(bad).threadID; got != "" {
			t.Fatalf("guessed %s from %q", got, bad)
		}
	}
	p := mux.Pane{Agent: "codex", ID: "%4", Locator: "work:1.0", Location: mux.Location{SessionID: "$0", WindowID: "@1"}}
	m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
	s := session.Session{Details: session.Details{ID: id, Harness: "codex"}}
	rows, _, inv, err := Discover(m, []session.Session{s}, map[string]bool{"codex": true})
	if err != nil || len(rows) != 1 || inv.LiveSessions[id].ID != "%4" {
		t.Fatal(rows, inv, err)
	}
}

func TestCodexWorkingControl(t *testing.T) {
	for _, tc := range []struct {
		screen  string
		working bool
	}{
		{codexBusy, true},
		{"◦ Working (2s • esc to interrupt)\n\n" + codexReady, true},
		{"• Waiting for background terminal (1h 02m 03s • esc to interrupt)\n\n› draft\n\n  tab to queue message", true},
		{codexReady, false},
		{codexApproval, false},
		{"• Working (2s • esc to interrupt)\noutput\n" + codexReady, false},
		{"example: • Working (2s • esc to interrupt)\n\n" + codexReady, false},
		{"• Working (2s • esc to interrupt)", false},
		{codexBusy + "\n" + codexApproval, false},
	} {
		p := mux.Pane{Cmd: "codex", ID: "%1", Locator: "work:1.0", Location: mux.Location{SessionID: "s", WindowID: "w"}}
		m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Panes: []mux.Pane{p}}}, screen: tc.screen}
		rows, _, inv, err := Discover(m, nil, map[string]bool{"codex": true})
		if err != nil || len(rows) != 1 || !inv.LiveSessions[rows[0].ID].ScreenWorkingAt.IsZero() != tc.working {
			t.Errorf("screen %q: want working=%t, got %v, %v", tc.screen, tc.working, inv, err)
		}
	}
}

func TestCodexVisibleControls(t *testing.T) {
	for _, tc := range []struct {
		screen, model string
		input         bool
	}{
		{codexReady, "gpt-6.3-astra", false}, {codexApproval, "", true},
		{"the last model was GPT-6.3-Astra xhigh", "", false},
		{codexReady + "\nordinary output", "", false},
		{codexApproval + "\n\n" + codexReady, "gpt-6.3-astra", false},
		{"1. Yes, proceed (y)\nPress enter to confirm or esc to cancel", "", false},
		{"GPT-6.3-Astra xhigh · ~/work\n? for shortcuts", "", false},
	} {
		if got := codexScreen(tc.screen); got.model != tc.model || got.input != tc.input {
			t.Fatalf("%q: model=%q, input=%v", tc.screen, got.model, got.input)
		}
	}
}

func TestNativeEventInvalidatesOlderScreen(t *testing.T) {
	p := mux.Pane{Agent: "codex", ID: "%3", SessionID: "chat", Locator: "example:0.0", Location: mux.Location{SessionID: "s", WindowID: "w"}}
	m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Panes: []mux.Pane{p}}}, screen: codexApproval}
	s := session.Session{Details: session.Details{ID: "chat", Harness: "codex"}}
	read := func() mux.Pane {
		t.Helper()
		_, _, inv, err := Discover(m, []session.Session{s}, map[string]bool{"codex": true})
		if err != nil {
			t.Fatal(err)
		}
		return inv.LiveSessions[s.ID]
	}
	if !read().ScreenInput {
		t.Fatal("approval missing")
	}
	s.TurnState, s.TurnAt = "stop", time.Now()
	m.screen = codexReady
	if pane := read(); pane.ScreenInput || pane.ScreenModel != "gpt-6.3-astra" {
		t.Fatal("cached approval survived a stop", pane)
	}
}

func TestHostReportUsesVerifiedCodexScreen(t *testing.T) {
	p := mux.Pane{Agent: "ssh", ID: "%7", PID: 123, Cmd: "bash", SessionID: "lab/id", Tag: "lab/id", Locator: "lab:1.0", Location: mux.Location{SessionID: "$0", WindowID: "@3"}}
	m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Panes: []mux.Pane{p}}}, screen: codexBusy}
	names := map[string]bool{"codex": true}
	rows, _, inv, _ := Discover(m, nil, names)
	if len(rows) != 1 || rows[0].Model != "" || m.read != "%7" {
		t.Fatal("unidentified transport", rows)
	}
	host := session.Session{Host: "lab", Details: session.Details{ID: "id", Harness: "codex", Model: "old"}}
	rows, _, inv = ReconcileHostRows(append(rows, host), names, *inv)
	if len(rows) != 1 || rows[0].ID != "id" || rows[0].Model != "gpt-6.3-astra" || m.calls != 1 {
		t.Fatal("host update lost live model", rows)
	}
	if inv.LiveSessions["lab/id"].ScreenWorkingAt.IsZero() {
		t.Fatal("host update lost the Codex working control")
	}
	// Simulate the next uncached observation. A missing footer falls back to
	// the host report, not an old sample, and the actual approval is surfaced.
	m.inventoryMux.inv.Panes[0].PID++
	m.screen = codexApproval
	rows, _, inv, _ = Discover(m, []session.Session{host}, names)
	if len(rows) != 1 || rows[0].Model != "old" || !inv.LiveSessions["lab/id"].ScreenInput {
		t.Fatal(rows, inv.LiveSessions)
	}
	m.inventoryMux.inv.Panes[0].SessionID = "" // a stale tag is not proof
	rows, _, inv, _ = Discover(m, []session.Session{host}, names)
	if m.calls != 2 || inv.LiveSessions["lab/id"].ScreenInput {
		t.Fatal("stale transport read or associated", rows)
	}
}

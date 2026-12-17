package adopt

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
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
		{"Update available! 0.1.0 -> 0.2.0\n\n› 1. Update now\n  2. Skip\n  3. Skip until next version\n\nPress enter to continue", "", true},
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
	first := read()
	if !first.ScreenInput {
		t.Fatal("approval missing")
	}
	for !time.Now().After(first.ScreenAt) {
		time.Sleep(time.Millisecond)
	}
	s.TurnState, s.TurnAt = "stop", time.Now()
	for !time.Now().After(s.TurnAt) {
		time.Sleep(time.Millisecond)
	}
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

func TestCodexSharedDaemonLinksByUniqueFooterTitle(t *testing.T) {
	const idA = "01a268ed-1e67-7941-a666-6b71533ed6e1"
	const idB = "01a26890-1de5-7dc2-9a42-dc4a40ea315a"
	cwd := t.TempDir()
	oldFn := codexLoadedThreadsFn
	t.Cleanup(func() { codexLoadedThreadsFn = oldFn })
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idA, Name: "Fix AX session picker spinners", Cwd: cwd},
			{ID: idB, Name: "Review findings and validate fixes", Cwd: cwd},
		}
	}
	screen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Fix AX session picker spinners\n  ← for agents · ? for shortcuts      ⚠ 1 warning · f2 to view"
	if got := codexScreen(screen).threadTitle; got != "Fix AX session picker spinners" {
		t.Fatalf("threadTitle = %q", got)
	}
	p := mux.Pane{Agent: "codex", ID: "%35", Cwd: cwd, Locator: "codex:1.1", Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
	sessions := []session.Session{
		{Details: session.Details{ID: idA, Harness: "codex", Dir: cwd}},
		{Details: session.Details{ID: idB, Harness: "codex", Dir: cwd}},
	}
	rows, loc, inv, err := Discover(m, sessions, map[string]bool{"codex": true})
	if err != nil || len(rows) != 2 || loc[idA] != "codex:1.1" || inv.LiveSessions[idA].ID != "%35" {
		t.Fatalf("failed to link shared-daemon Codex pane: rows=%+v loc=%v inv=%+v err=%v", rows, loc, inv, err)
	}

	// Truncated footer title matches when unique.
	m.screen = "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Review findings…\n  ← for agents · ? for shortcuts"
	m.inventoryMux.inv.Panes[0].PID++
	rows, loc, inv, err = Discover(m, sessions, map[string]bool{"codex": true})
	if err != nil || len(rows) != 2 || loc[idB] != "codex:1.1" || inv.LiveSessions[idB].ID != "%35" {
		t.Fatalf("failed to match truncated Codex title: rows=%+v loc=%v err=%v", rows, loc, err)
	}

	// Ambiguous duplicate loaded titles in the same cwd must not guess.
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idA, Name: "Same title", Cwd: cwd},
			{ID: idB, Name: "Same title", Cwd: cwd},
		}
	}
	m.screen = "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Same title\n  ← for agents · ? for shortcuts"
	m.inventoryMux.inv.Panes[0].PID++
	m.inventoryMux.inv.Panes[0].SessionID = ""
	rows, loc, _, err = Discover(m, sessions, map[string]bool{"codex": true})
	if err != nil || loc[idA] != "" || loc[idB] != "" || len(rows) != 3 {
		t.Fatalf("ambiguous title should stay unlinked: loc=%v rows=%d err=%v", loc, len(rows), err)
	}

	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{{ID: idA, Name: "Shared Title", Cwd: cwd}}
	}
	m.screen = "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Shared Title\n  ← for agents · ? for shortcuts"
	m.inventoryMux.inv.Panes[0].PID++
	m.inventoryMux.inv.Panes[0].SessionID = idB
	m.inventoryMux.inv.Panes[0].SessionVerified = true
	rows, loc, inv, err = Discover(m, sessions, map[string]bool{"codex": true})
	if err != nil || loc[idB] != "codex:1.1" || loc[idA] != "" || inv.LiveSessions[idB].ID != "%35" {
		t.Fatalf("expected FD-verified standalone Codex thread B not hijacked by daemon title A: loc=%v inv=%+v err=%v", loc, inv.LiveSessions, err)
	}
	if err := VerifyPaneSession(m, m.inventoryMux.inv.Panes[0], idA, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected VerifyPaneSession to reject daemon title A for FD-verified standalone thread B")
	}
	if err := VerifyPaneSession(m, m.inventoryMux.inv.Panes[0], idB, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected VerifyPaneSession to accept FD-verified standalone thread B: %v", err)
	}

	piPane := mux.Pane{ID: "%9", Cmd: "pi", Agent: "pi", PID: 412, SessionID: "unindexed-pi-1", Tag: "unindexed-pi-1", Location: mux.Location{Instance: "100:1", SessionID: "$0", WindowID: "@1"}}
	if err := VerifyNativePane(m, piPane, "", piPane, map[string]bool{"pi": true}); err != nil {
		t.Fatalf("expected unchanged native Pi pane with unindexed SessionID to pass VerifyNativePane: %v", err)
	}

	relabeledCodex := mux.Pane{ID: "%35", Cmd: "codex", Agent: "custom-ext", SessionID: idB, Tag: idB, Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	m.screen = "› prompt\n\n──────────────\n  " + idA + " · fixture-model default"
	if err := VerifyPaneSession(m, relabeledCodex, idB, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected relabeled Agent on Cmd=codex pane still to enforce Codex screen verification")
	}

	unindexedUUID := "019cc111-2222-7333-8444-555555555555"
	nativeCodex := mux.Pane{ID: "%35", Cmd: "codex", Agent: "codex", PID: 901, Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	m.screen = "› prompt\n\n──────────────\n  " + unindexedUUID + " · fixture-model default"
	origScreenID, err := CodexScreenThreadID(m, nativeCodex, map[string]bool{"codex": true})
	if err != nil || origScreenID != unindexedUUID {
		t.Fatalf("CodexScreenThreadID = %q, %v; want %q", origScreenID, err, unindexedUUID)
	}
	if err := VerifyNativePane(m, nativeCodex, origScreenID, nativeCodex, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected unchanged unindexed native Codex thread to pass VerifyNativePane: %v", err)
	}
	m.screen = "Approve command? [y/n]"
	if err := VerifyNativePane(m, nativeCodex, origScreenID, nativeCodex, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected unindexed native Codex approval prompt without FD verification to fail VerifyNativePane")
	}
}

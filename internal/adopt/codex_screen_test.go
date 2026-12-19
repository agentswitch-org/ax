package adopt

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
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

	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", cfgPath)
	if err := os.WriteFile(cfgPath, []byte("[[harness]]\nname = \"cx\"\nformat = \"codex\"\nlaunch = \"cx\"\nresume = \"cx resume {id}\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cxPane := mux.Pane{ID: "%41", Cmd: "cx", Agent: "cx", PID: 910, SessionID: idB, Tag: idB, Locator: "codex:2.0", Location: mux.Location{SessionID: "$1", WindowID: "@2"}}
	cxMux := &modelScreenMux{
		inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{cxPane}}},
		screen:       "› prompt\n\n──────────────\n  " + idA + " · gpt-5.4 high · " + cwd,
	}
	cxSessions := []session.Session{
		{Details: session.Details{ID: idA, Harness: "cx", Dir: cwd}, Format: "codex"},
		{Details: session.Details{ID: idB, Harness: "cx", Dir: cwd}, Format: "codex"},
	}
	_, cxLoc, cxInv, err := Discover(cxMux, cxSessions, map[string]bool{"cx": true, "codex": true})
	if err != nil || cxLoc[idA] != "codex:2.0" || cxLoc[idB] != "" || cxInv.LiveSessions[idA].ID != "%41" {
		t.Fatalf("expected cx alias discovery to resolve A and clear stale B: loc=%v inv=%+v err=%v", cxLoc, cxInv.LiveSessions, err)
	}
	if err := VerifyPaneSession(cxMux, cxPane, idB, map[string]bool{"cx": true, "codex": true}); err == nil {
		t.Fatal("expected VerifyPaneSession to reject stale B on cx alias while screen displays A")
	}
	if err := VerifyPaneSession(cxMux, cxPane, idA, map[string]bool{"cx": true, "codex": true}); err != nil {
		t.Fatalf("expected VerifyPaneSession to accept A on cx alias: %v", err)
	}

	relabelPane := mux.Pane{ID: "%42", Cmd: "codex", Agent: "custom-ext", PID: 911, SessionID: idB, Tag: idB, Locator: "codex:3.0", Location: mux.Location{SessionID: "$1", WindowID: "@3"}}
	relabelMux := &modelScreenMux{
		inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{relabelPane}}},
		screen:       "› prompt\n\n──────────────\n  " + idA + " · gpt-5.4 high · " + cwd,
	}
	_, relLoc, relInv, err := Discover(relabelMux, sessions, map[string]bool{"codex": true})
	if err != nil || relLoc[idA] != "codex:3.0" || relLoc[idB] != "" || relInv.LiveSessions[idA].ID != "%42" {
		t.Fatalf("expected relabeled Cmd=codex discovery to resolve live pane for A and clear stale B: loc=%v inv=%+v err=%v", relLoc, relInv.LiveSessions, err)
	}
	if err := VerifyPaneSession(relabelMux, relabelPane, idA, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected VerifyPaneSession to accept A on relabeled Cmd=codex pane: %v", err)
	}

	fdUnindexed := "019dd111-2222-7333-8444-555555555555"
	fdPane := mux.Pane{ID: "%43", Cmd: "codex", Agent: "codex", PID: 912, SessionID: fdUnindexed, SessionVerified: true, Locator: "codex:4.0", Location: mux.Location{SessionID: "$1", WindowID: "@4"}}
	fdMux := &modelScreenMux{
		inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{fdPane}}},
		screen:       "› prompt\n\n──────────────\n  " + fdUnindexed + " · gpt-5.4 high · " + cwd,
	}
	fdRows, _, fdInv, err := Discover(fdMux, sessions, map[string]bool{"codex": true})
	if err != nil {
		t.Fatal(err)
	}
	nativeKey := ""
	for _, r := range fdRows {
		if IsNativeID(r.ID) {
			nativeKey = r.ID
			break
		}
	}
	if nativeKey == "" {
		t.Fatalf("expected native row for unindexed FD-verified Codex thread, rows=%+v", fdRows)
	}
	origFD := fdInv.LiveSessions[nativeKey]
	if origFD.SessionID != fdUnindexed || !origFD.SessionVerified || !origFD.ScreenObserved || origFD.ScreenThreadID != fdUnindexed {
		t.Fatalf("expected FD-verified unindexed native pane to retain SessionID/SessionVerified/ScreenThreadID, got %+v", origFD)
	}
	if err := VerifyNativePane(fdMux, origFD, origFD.ScreenThreadID, fdPane, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected unchanged FD-verified native Codex thread to pass VerifyNativePane: %v", err)
	}
}

func TestCodexScreenPreservesDoubleSpacedTitle(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	const idShort = "01a268ed-1e67-7941-a666-6b71533ed6e1"
	const idLong = "01a26890-1de5-7dc2-9a42-dc4a40ea315a"
	cwd := t.TempDir()
	oldFn := codexLoadedThreadsFn
	t.Cleanup(func() { codexLoadedThreadsFn = oldFn })
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idShort, Name: "Review", Cwd: cwd},
			{ID: idLong, Name: "Review  warning handling", Cwd: cwd},
		}
	}
	screens := []string{
		"› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Review  warning handling     ⚠ 1 warning · f2 to view\n  ← for agents · ? for shortcuts",
		"› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Review  warning handling\n  ← for agents · ? for shortcuts",
	}
	sessions := []session.Session{
		{Details: session.Details{ID: idShort, Harness: "codex", Dir: cwd, Title: "Review"}},
		{Details: session.Details{ID: idLong, Harness: "codex", Dir: cwd, Title: "Review  warning handling"}},
	}
	for _, screen := range screens {
		if got := codexScreen(screen).threadTitle; got != "Review  warning handling" {
			t.Fatalf("threadTitle = %q, want %q", got, "Review  warning handling")
		}
		p := mux.Pane{Agent: "codex", ID: "%35", Cwd: cwd, Locator: "codex:1.1", Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
		m := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
		_, loc, inv, err := Discover(m, sessions, map[string]bool{"codex": true})
		if err != nil {
			t.Fatal(err)
		}
		if loc[idLong] != "codex:1.1" || loc[idShort] != "" || inv.LiveSessions[idLong].ID != "%35" {
			t.Fatalf("expected double-spaced title to resolve %s instead of %s: loc=%v inv=%+v", idLong, idShort, loc, inv.LiveSessions)
		}
		if err := VerifyPaneSession(m, p, idShort, map[string]bool{"codex": true}); err == nil {
			t.Fatal("expected VerifyPaneSession to reject shorter thread Review while Review  warning handling is active")
		}
		if err := VerifyPaneSession(m, p, idLong, map[string]bool{"codex": true}); err != nil {
			t.Fatalf("expected VerifyPaneSession to accept Review  warning handling: %v", err)
		}
	}
}

func TestCodexScreenBadgeShapedTitleFailsClosed(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	const idShort = "01a268ed-1e67-7941-a666-6b71533ed6e1"
	const idLong = "01a26890-1de5-7dc2-9a42-dc4a40ea315a"
	cwd := t.TempDir()
	oldFn := codexLoadedThreadsFn
	t.Cleanup(func() { codexLoadedThreadsFn = oldFn })
	screen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Migration  50% left\n  ← for agents · ? for shortcuts"
	sessions := []session.Session{
		{Details: session.Details{ID: idShort, Harness: "codex", Dir: cwd, Title: "Migration"}},
		{Details: session.Details{ID: idLong, Harness: "codex", Dir: cwd, Title: "Migration  50% left"}},
	}
	p := mux.Pane{Agent: "codex", ID: "%36", Cwd: cwd, Locator: "codex:1.2", Location: mux.Location{SessionID: "$1", WindowID: "@1"}}

	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idShort, Name: "Migration", Cwd: cwd},
			{ID: idLong, Name: "Migration  50% left", Cwd: cwd},
		}
	}
	mBoth := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
	_, locBoth, _, err := Discover(mBoth, sessions, map[string]bool{"codex": true})
	if err != nil {
		t.Fatal(err)
	}
	if locBoth[idShort] != "" || locBoth[idLong] != "" {
		t.Fatalf("expected ambiguous badge-shaped title not to bind Migration or Migration  50%% left, got loc=%v", locBoth)
	}
	if err := VerifyPaneSession(mBoth, p, idShort, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected VerifyPaneSession to reject Migration when Migration  50% left is also loaded")
	}

	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{{ID: idShort, Name: "Migration", Cwd: cwd}}
	}
	mShort := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
	if err := VerifyPaneSession(mShort, p, idShort, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected unambiguous Migration with real 50%% left badge to pass: %v", err)
	}

	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{{ID: idLong, Name: "Migration  50% left", Cwd: cwd}}
	}
	mLong := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: screen}
	if err := VerifyPaneSession(mLong, p, idLong, map[string]bool{"codex": true}); err != nil {
		t.Fatalf("expected unambiguous Migration  50%% left to pass: %v", err)
	}

	const idLit = "01a268ed-1e67-7941-a666-6b71533ed6e2"
	const idTrunc = "01a26890-1de5-7dc2-9a42-dc4a40ea315b"
	truncScreen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Migration…  50% left\n  ← for agents · ? for shortcuts"
	truncSessions := []session.Session{
		{Details: session.Details{ID: idLit, Harness: "codex", Dir: cwd, Title: "Migration…  50% left"}},
		{Details: session.Details{ID: idTrunc, Harness: "codex", Dir: cwd, Title: "Migration of the database"}},
	}
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idLit, Name: "Migration…  50% left", Cwd: cwd},
			{ID: idTrunc, Name: "Migration of the database", Cwd: cwd},
		}
	}
	mCompete := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: truncScreen}
	_, locCompete, _, err := Discover(mCompete, truncSessions, map[string]bool{"codex": true})
	if err != nil {
		t.Fatal(err)
	}
	if locCompete[idLit] != "" || locCompete[idTrunc] != "" {
		t.Fatalf("expected competing exact vs truncated badge-shaped titles to fail closed, got loc=%v", locCompete)
	}
	if err := VerifyPaneSession(mCompete, p, idLit, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected VerifyPaneSession to reject literal Migration…  50% left when Migration of the database is also loaded")
	}

	const idPlanLit = "01a268ed-1e67-7941-a666-6b71533ed6e3"
	const idPlanMig = "01a26890-1de5-7dc2-9a42-dc4a40ea315c"
	shortTruncScreen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/src/ax · Plan…  50% left\n  ← for agents · ? for shortcuts"
	shortTruncSessions := []session.Session{
		{Details: session.Details{ID: idPlanLit, Harness: "codex", Dir: cwd, Title: "Plan…  50% left"}},
		{Details: session.Details{ID: idPlanMig, Harness: "codex", Dir: cwd, Title: "Plan migration"}},
	}
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{
			{ID: idPlanLit, Name: "Plan…  50% left", Cwd: cwd},
			{ID: idPlanMig, Name: "Plan migration", Cwd: cwd},
		}
	}
	mShortCompete := &modelScreenMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}}, screen: shortTruncScreen}
	_, locShortCompete, _, err := Discover(mShortCompete, shortTruncSessions, map[string]bool{"codex": true})
	if err != nil {
		t.Fatal(err)
	}
	if locShortCompete[idPlanLit] != "" || locShortCompete[idPlanMig] != "" {
		t.Fatalf("expected short competing truncated title Plan… to veto literal Plan…  50%% left, got loc=%v", locShortCompete)
	}
	if err := VerifyPaneSession(mShortCompete, p, idPlanLit, map[string]bool{"codex": true}); err == nil {
		t.Fatal("expected VerifyPaneSession to reject Plan…  50% left when Plan migration is also loaded")
	}
}

func TestCodexRoundFortyFourVerifyCodexScreenTextBypassesLoadedThreadCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket")
	}
	const (
		idA = "01a268ed-1e67-7941-a666-6b71533ed6a1"
		idB = "01a26890-1de5-7dc2-9a42-dc4a40ea31b2"
	)
	tmpRoot, err := os.MkdirTemp("/tmp", "axc44")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpRoot)
	sockDir := filepath.Join(tmpRoot, "app-server-control")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(sockDir, "app-server-control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	var mu sync.Mutex
	loadedIDs := []string{idA}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			var q struct {
				ID     int
				Method string
				Params map[string]any
			}
			if ws.ReadJSON(&q) != nil {
				return
			}
			switch q.Method {
			case "initialized":
				continue
			case "initialize":
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{}})
			case "thread/loaded/list":
				mu.Lock()
				ids := append([]string(nil), loadedIDs...)
				mu.Unlock()
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{"data": ids}})
			case "thread/read":
				tid, _ := q.Params["threadId"].(string)
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{
					"thread": map[string]any{"id": tid, "name": "Shared Title", "cwd": cwd},
				}})
			}
		}
	})}
	go srv.Serve(l)
	defer srv.Close()

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("[[harness]]\nname = \"codex\"\nformat = \"codex\"\nglob = %q\n", filepath.Join(tmpRoot, "sessions", "*", "*", "*", "rollout-*.jsonl"))), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	oldFn := codexLoadedThreadsFn
	codexLoadedThreadsFn = nil
	t.Cleanup(func() { codexLoadedThreadsFn = oldFn })

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	primed := live.CodexLoadedThreads(cfg.Harnesses)
	if len(primed) != 1 || primed[0].ID != idA {
		t.Fatalf("expected primed cache to hold only idA, got %+v", primed)
	}
	screen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/work · Shared Title\n  ← for agents · ? for shortcuts"
	if !VerifyCodexScreenText(screen, cwd, idA) {
		t.Fatal("expected VerifyCodexScreenText to accept unique idA before idB becomes active")
	}
	mu.Lock()
	loadedIDs = []string{idA, idB}
	mu.Unlock()
	if cached := live.CodexLoadedThreads(cfg.Harnesses); len(cached) != 1 {
		t.Fatalf("expected cached CodexLoadedThreads to still hold stale 1-thread entry within TTL, got %+v", cached)
	}
	if VerifyCodexScreenText(screen, cwd, idA) {
		t.Fatal("expected VerifyCodexScreenText to bypass 2s cache and reject ambiguous Shared Title once idB is loaded")
	}
}

func TestCodexRoundFortyFivePartialDaemonReplyFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket")
	}
	const (
		idA = "01a268ed-1e67-7941-a666-6b71533ed6b1"
		idB = "01a26890-1de5-7dc2-9a42-dc4a40ea31b2"
	)
	tmpRoot, err := os.MkdirTemp("/tmp", "axc45")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpRoot)
	sockDir := filepath.Join(tmpRoot, "app-server-control")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(sockDir, "app-server-control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			var q struct {
				ID     int
				Method string
				Params map[string]any
			}
			if ws.ReadJSON(&q) != nil {
				return
			}
			switch q.Method {
			case "initialized":
				continue
			case "initialize":
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{}})
			case "thread/loaded/list":
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{"data": []string{idA, idB}}})
			case "thread/read":
				tid, _ := q.Params["threadId"].(string)
				if tid == idA {
					_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{
						"thread": map[string]any{"id": tid, "name": "Shared Title", "cwd": cwd},
					}})
				} else {
					_ = ws.WriteJSON(map[string]any{"id": q.ID, "error": map[string]any{"code": -32000, "message": "transient error"}})
				}
			case "thread/list":
				_ = ws.WriteJSON(map[string]any{"id": q.ID, "error": map[string]any{"code": -32000, "message": "list failed"}})
			}
		}
	})}
	go srv.Serve(l)
	defer srv.Close()

	if threads, err := live.ReadCodexLoadedThreads(sock); err == nil {
		t.Fatalf("expected ReadCodexLoadedThreads to fail closed on partial metadata reply, got %+v", threads)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte(fmt.Sprintf("[[harness]]\nname = \"codex\"\nformat = \"codex\"\nglob = %q\n", filepath.Join(tmpRoot, "sessions", "*", "*", "*", "rollout-*.jsonl"))), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	oldFn := codexLoadedThreadsFn
	codexLoadedThreadsFn = nil
	t.Cleanup(func() { codexLoadedThreadsFn = oldFn })

	screen := "› Ask Codex to do anything\n\n  GPT-6.3-Astra xhigh · ~/work · Shared Title\n  ← for agents · ? for shortcuts"
	if VerifyCodexScreenText(screen, cwd, idA) {
		t.Fatal("expected VerifyCodexScreenText to fail closed when daemon omits metadata for another loaded thread")
	}
}

func TestCodexRoundFortySixLinkedWindowsAndSocketDiscoveryErrors(t *testing.T) {
	t.Run("linked-tmux-window-propagates-codex-screen-mismatch", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		const idA = "01a268ed-1e67-7941-a666-6b71533ed6c1"
		const idUnindexedB = "01a26890-1de5-7dc2-9a42-dc4a40ea31c2"
		loc1 := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "w"}
		loc2 := mux.Location{Instance: "100:1", SessionID: "$1", Session: "other", WindowID: "@1", Window: "w"}
		p1 := mux.Pane{ID: "%5", Cmd: "codex", Agent: "codex", PID: 701, Cwd: repo, Tag: idA, SessionID: idA, Locator: "work:1.0", Location: loc1}
		p2 := mux.Pane{ID: "%5", Cmd: "codex", Agent: "codex", PID: 701, Cwd: repo, Tag: idA, SessionID: idA, Locator: "other:1.0", Location: loc2}
		inv := mux.Inventory{
			Scope: t.TempDir(),
			Windows: map[string]mux.LocationRecord{
				loc1.Key(): {Location: loc1},
				loc2.Key(): {Location: loc2},
			},
			Panes: []mux.Pane{p1, p2},
		}
		screen := "› prompt\n\n──────────────\n  " + idUnindexedB + " · fixture-model default"
		m := &modelScreenMux{inventoryMux: inventoryMux{inv: inv}, screen: screen}
		sessions := []session.Session{{Details: session.Details{ID: idA, Harness: "codex", Dir: repo}}}
		_, _, gotInv, err := Discover(m, sessions, map[string]bool{"codex": true})
		if err != nil {
			t.Fatal(err)
		}
		if got, ok := mux.SessionPane(gotInv.Panes, idA); ok {
			t.Fatalf("expected linked-window copy of %%5 displaying unindexed B not to match idA, got %+v", got)
		}
	})

	t.Run("socket-discovery-error-fails-closed-for-cached-and-fresh", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix control socket")
		}
		const idA = "01a268ed-1e67-7941-a666-6b71533ed6d1"
		tmpGood, err := os.MkdirTemp("/tmp", "ax46g")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(tmpGood)
		goodDir := filepath.Join(tmpGood, "app-server-control")
		if err := os.MkdirAll(goodDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(goodDir, "app-server-control.sock")
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		cwd := t.TempDir()
		srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				var q struct {
					ID     int
					Method string
					Params map[string]any
				}
				if ws.ReadJSON(&q) != nil {
					return
				}
				switch q.Method {
				case "initialized":
					continue
				case "initialize":
					_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{}})
				case "thread/loaded/list":
					_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{"data": []string{idA}}})
				case "thread/read":
					_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{
						"thread": map[string]any{"id": idA, "name": "Shared Title", "cwd": cwd},
					}})
				}
			}
		})}
		go srv.Serve(l)
		defer srv.Close()

		tmpBad := t.TempDir()
		badDir := filepath.Join(tmpBad, "app-server-control")
		if err := os.MkdirAll(badDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badDir, "app-server-control.sock"), []byte("not-a-socket"), 0o600); err != nil {
			t.Fatal(err)
		}
		harnesses := []config.Harness{{
			Name:   "codex",
			Format: "codex",
			Stores: []config.Store{
				{Glob: filepath.Join(tmpGood, "sessions", "*", "*", "*.jsonl")},
				{Glob: filepath.Join(tmpBad, "sessions", "*", "*", "*.jsonl")},
			},
		}}
		if got := live.CodexLoadedThreads(harnesses); len(got) != 0 {
			t.Fatalf("expected cached CodexLoadedThreads to fail closed on second store socket error, got %+v", got)
		}
		if got := live.CodexLoadedThreadsFresh(harnesses); len(got) != 0 {
			t.Fatalf("expected fresh CodexLoadedThreadsFresh to fail closed on second store socket error, got %+v", got)
		}
	})
}

type codexTwoTerminals struct {
	inventoryMux
	screens map[string]string
}

func (m *codexTwoTerminals) ReadScreen(target string) (string, error) {
	return m.screens[target], nil
}

func TestLockedResumeLeavesOriginalCodexSessionReachable(t *testing.T) {
	const id = "00000000-0000-4000-8000-000000000011"
	cwd := t.TempDir()
	previous := codexLoadedThreadsFn
	t.Cleanup(func() { codexLoadedThreadsFn = previous })
	codexLoadedThreadsFn = func() []live.CodexLoadedThread {
		return []live.CodexLoadedThread{{ID: id, Name: "Example thread", Cwd: cwd}}
	}
	original := mux.Pane{Agent: "codex", Cwd: cwd, ID: "%1", Locator: "original", Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	resumed := mux.Pane{Agent: "codex", ID: "%2", Locator: "resumed", Tag: id, SessionID: id, Location: mux.Location{SessionID: "$2", WindowID: "@2"}}
	for _, panes := range [][]mux.Pane{{original, resumed}, {resumed, original}} {
		m := &codexTwoTerminals{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: panes}}, screens: map[string]string{
			original.ID: "› Ask a question\n\n──────────────\n  GPT-6.2-Astra xhigh · ~/example · Example thread",
			resumed.ID:  "This conversation is open in another app\nClose it there and press R to continue here.\n\nr retry   f fork   ←/esc command center   ⌃c/q exit",
		}}
		s := session.Session{Details: session.Details{ID: id, Harness: "codex"}}
		rows, loc, inv, err := Discover(m, []session.Session{s}, map[string]bool{"codex": true})
		if err != nil || len(rows) != 1 || loc[id] != original.Locator || inv.LiveSessions[id].ID != original.ID {
			t.Fatalf("session locations %v, rows %d, error %v", loc, len(rows), err)
		}
	}
}

func TestReadOnlyCodexFooterWraps(t *testing.T) {
	screen := "This conversation is open in another\napp\nClose it there and press R to continue\nhere.\n\nr retry  f fork  ←/esc command\ncenter  ⌃c/q exit  ⌃t transcript"
	m := &codexTwoTerminals{screens: map[string]string{"%2": screen}}
	p := mux.Pane{Agent: "codex", ID: "%2"}
	if _, err := CodexScreenThreadID(m, p, map[string]bool{"codex": true}); !errors.Is(err, mux.ErrSessionInUse) {
		t.Fatalf("wrapped lock result = %v", err)
	}
	if codexScreen(screen + "\n" + codexReady).lockedElsewhere {
		t.Fatal("earlier lock message hid active composer")
	}
}

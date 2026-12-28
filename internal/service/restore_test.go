package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
)

func onlineEmptyPeerFetcher(_ context.Context, h config.Host) (wire.Report, error) {
	return wire.Report{
		SchemaVersion: wire.SchemaVersion,
		Hostname:      h.Name,
		Sessions: []wire.Session{
			{Details: session.Details{ID: "rem-9", Harness: "codex"}},
			{Details: session.Details{ID: "rem-1", Harness: "codex"}},
			{Details: session.Details{ID: "first-1", Harness: "codex"}},
			{Details: session.Details{ID: "second-2", Harness: "codex"}},
		},
	}, nil
}

type restoreTestMux struct {
	fakeMux
	scrollbacks     map[string]string
	paneCalls       []restorePaneCall
	placeCalls      []restorePlaceCall
	winCalls        []restoreWinCall
	onRestoreWindow func(mux.Location, mux.AgentPlacement, bool) error
	onInventory     func() (mux.Inventory, error)
}

func (m *restoreTestMux) Inventory() (mux.Inventory, error) {
	if m.onInventory != nil {
		return m.onInventory()
	}
	return m.fakeMux.Inventory()
}

type restorePlaceCall struct {
	dst mux.Location
	req mux.AgentPlacement
}

type restorePaneCall struct {
	dst         mux.Location
	paneID      string
	expectedPID int
	req         mux.AgentPlacement
}

type restoreWinCall struct {
	saved mux.Location
	req   mux.AgentPlacement
	focus bool
}

func (m *restoreTestMux) RestorePane(dst mux.Location, paneID string, expectedPID int, a mux.AgentPlacement) error {
	m.paneCalls = append(m.paneCalls, restorePaneCall{dst: dst, paneID: paneID, expectedPID: expectedPID, req: a})
	return nil
}

func (m *restoreTestMux) RestoreSplit(dst mux.Location, a mux.AgentPlacement) error {
	m.placeCalls = append(m.placeCalls, restorePlaceCall{dst: dst, req: a})
	return nil
}

func (m *restoreTestMux) RestoreWindow(saved mux.Location, a mux.AgentPlacement, focus bool) error {
	m.winCalls = append(m.winCalls, restoreWinCall{saved: saved, req: a, focus: focus})
	if m.onRestoreWindow != nil {
		return m.onRestoreWindow(saved, a, focus)
	}
	return nil
}

func (m *restoreTestMux) ReadScrollback(target string, lines int) (string, error) {
	if text, ok := m.scrollbacks[target]; ok {
		return text, nil
	}
	return "", nil
}

func testRestoreConfig(t *testing.T) config.Config {
	t.Helper()
	return config.Config{
		Mux: "tmux",
		Harnesses: []config.Harness{
			{
				Name:            "claude",
				Format:          "claude",
				ResumeArgv:      []string{"claude", "--resume", "{id}"},
				SkipPermissions: "--dangerously-skip-permissions",
			},
			{
				Name:            "codex",
				Format:          "codex",
				ResumeArgv:      []string{"codex", "resume", "{id}"},
				SkipPermissions: "--dangerously-bypass-approvals-and-sandbox",
			},
		},
		Hosts: []config.Host{
			{
				Name:      "devbox",
				Transport: "ssh devbox",
				Shell:     "posix",
			},
		},
	}
}

func TestRestoreFullPostResurrectAndIdempotency(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repoA := t.TempDir()
	repoB := t.TempDir()
	scope := "tmux:/tmp/restore-test.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	// Prior crashed tmux server Instance 100 had:
	// - work / ax (winIdx 1): pane 0 = sess-1 (claude, YOLO), pane 1 = sess-2 (codex, safe), pane 2 = devbox/rem-9 (SSH)
	// - work / api (winIdx 2): pane 0 = sess-3 (claude, safe) -> NOT resurrected (missing target)
	oldW1 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	oldW2 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "api"}

	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repoA, Title: "claude"}, "sess-1", "claude", true, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW1, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repoA, Title: "codex"}, "sess-2", "codex", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW1, WindowIndex: 1, PaneIndex: 2, ID: "%3", Cwd: repoA, Title: "ssh"}, "devbox/rem-9", "ssh", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW2, WindowIndex: 2, PaneIndex: 0, ID: "%4", Cwd: repoB, Title: "api"}, "sess-3", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatalf("seed prior history: %v", err)
	}

	// Resurrected new tmux server Instance 200:
	// - work / zsh (automatic-rename changed "ax" -> "zsh", still WindowIndex 1!)
	//   - pane 0: idle zsh in repoA (should restore sess-1 in-place with YOLO)
	//   - pane 1: busy vim in repoA (must NOT overwrite -> skipped!)
	//   - pane 2: idle zsh in repoA (should restore devbox/rem-9 in-place)
	// - work / api was NOT resurrected -> should recreate via RestoreWindow!
	newW1 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@0", Window: "zsh"}
	livePanes := []mux.Pane{
		{Location: newW1, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@0", Locator: "work:1.1", Cmd: "vim", Cwd: repoA, PID: 5002},
	}
	deadPanes := []mux.Pane{
		{Location: newW1, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@0", Locator: "work:1.0", Cmd: "zsh", Cwd: repoA, PID: 5001, Dead: true},
		{Location: newW1, WindowIndex: 1, PaneIndex: 2, ID: "%12", Window: "@0", Locator: "work:1.2", Cmd: "zsh", Cwd: repoA, PID: 5003, Dead: true},
	}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW1,
				Windows: map[string]mux.LocationRecord{
					newW1.Key(): {Location: newW1, WindowIndex: 1, Dirs: []string{repoA}},
				},
				Panes:     livePanes,
				DeadPanes: deadPanes,
			},
		},
	}

	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-1", Harness: "claude", Dir: repoA, Title: "Fix parser"}},
		{Details: session.Details{ID: "sess-2", Harness: "codex", Dir: repoA, Title: "Busy slot session"}},
		{Details: session.Details{ID: "sess-3", Harness: "claude", Dir: repoB, Title: "API migration"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if plan.PriorInstance != oldW1.Instance {
		t.Fatalf("PriorInstance = %q, want %q", plan.PriorInstance, oldW1.Instance)
	}
	if len(plan.Restorable) != 3 {
		t.Fatalf("Restorable len = %d (%+v), want 3 (sess-1, devbox/rem-9, sess-3)", len(plan.Restorable), plan.Restorable)
	}
	// Verify busy pane (sess-2) was skipped cleanly rather than overwritten.
	if len(plan.Skipped) != 1 || plan.Skipped[0].SessionID != "sess-2" || !strings.Contains(plan.Skipped[0].Reason, "busy") {
		t.Fatalf("Skipped = %+v, want sess-2 skipped as busy", plan.Skipped)
	}

	// Execute full restore.
	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Restored != 3 || res.Failed != 0 {
		t.Fatalf("Restore result = %+v, want 3 restored, 0 failed", res)
	}
	if len(rm.paneCalls) != 2 {
		t.Fatalf("RestorePane calls = %d, want 2", len(rm.paneCalls))
	}
	if len(rm.winCalls) != 1 {
		t.Fatalf("RestoreWindow calls = %d, want 1", len(rm.winCalls))
	}

	// Verify sess-1 restored in-place into %10 WITH YOLO preserved.
	var foundSess1, foundRemote bool
	for _, c := range rm.paneCalls {
		switch c.req.Agent {
		case "sess-1":
			foundSess1 = true
			if c.paneID != "%10" || c.expectedPID != 5001 || !c.req.Yolo {
				t.Fatalf("unexpected sess-1 pane restore call: %+v", c)
			}
			if !strings.Contains(c.req.Command, "--dangerously-skip-permissions") || !strings.Contains(c.req.Command, "sess-1") {
				t.Fatalf("sess-1 command missing YOLO or resume id: %q", c.req.Command)
			}
		case "devbox/rem-9":
			foundRemote = true
			if c.paneID != "%12" || !strings.Contains(c.req.Command, "ssh") || !strings.Contains(c.req.Command, "devbox") || !strings.Contains(c.req.Command, "rem-9") {
				t.Fatalf("unexpected remote restore call: %+v", c)
			}
		}
	}
	if !foundSess1 || !foundRemote {
		t.Fatalf("missing expected pane restore calls: sess1=%v remote=%v", foundSess1, foundRemote)
	}
	if rm.winCalls[0].req.Agent != "sess-3" || rm.winCalls[0].saved.Window != "api" || rm.winCalls[0].focus {
		t.Fatalf("unexpected RestoreWindow call: %+v", rm.winCalls[0])
	}

	// Idempotency: restored pane records were cleared from prior instance,
	// so re-planning immediately should not re-schedule sess-1, sess-3, or devbox/rem-9.
	plan2, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("second PlanRestore: %v", err)
	}
	if len(plan2.Restorable) != 0 {
		t.Fatalf("expected 0 restorable after restore completed, got %+v", plan2.Restorable)
	}
}

func TestRestoreScrollbackInferenceAndJSONGuard(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/sb-test.sock"
	claudeID := "11111111-2222-3333-4444-555555555555"
	codexID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	jsonNoiseID := "99999999-8888-7777-6666-555555555555"

	win := mux.Location{Instance: "300:1700000900", SessionID: "$0", Session: "dev", WindowID: "@1", Window: "code"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Windows:  map[string]mux.LocationRecord{win.Key(): {Location: win, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: win, WindowIndex: 1, PaneIndex: 0, ID: "%1", Window: "@1", Locator: "dev:1.0", Cmd: "zsh", Cwd: repo, PID: 101, Dead: true},
					{Location: win, WindowIndex: 1, PaneIndex: 1, ID: "%2", Window: "@1", Locator: "dev:1.1", Cmd: "zsh", Cwd: repo, PID: 102, Dead: true},
					{Location: win, WindowIndex: 1, PaneIndex: 2, ID: "%3", Window: "@1", Locator: "dev:1.2", Cmd: "zsh", Cwd: repo, PID: 103, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{
			"%1": "Done! Resume this session with:\nclaude --resume " + claudeID + "\nuser@host % ",
			"%2": "› refactor restore planner\n──────────────────────\ngpt-5.4 high · " + repo + " · Refactor restore planner\nuser@host % ",
			// Pane 2 ran `ax list --json` which printed jsonNoiseID — must NOT trigger false restore!
			"%3": "{\n  \"id\": \"" + jsonNoiseID + "\",\n  \"harness\": \"claude\"\n}\nuser@host % ",
		},
	}

	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: claudeID, Harness: "claude", Dir: repo, Title: "Claude task"}},
		{Details: session.Details{ID: codexID, Harness: "codex", Dir: repo, Title: "Refactor restore planner"}},
		{Details: session.Details{ID: jsonNoiseID, Harness: "claude", Dir: repo, Title: "Unrelated JSON row"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 2 {
		t.Fatalf("Restorable = %+v, want 2 (claudeID + codexID, NOT jsonNoiseID)", plan.Restorable)
	}
	if plan.Restorable[0].SessionID != claudeID || plan.Restorable[0].Confidence != RestoreInferred || plan.Restorable[0].PaneID != "%1" {
		t.Fatalf("unexpected first inferred entry: %+v", plan.Restorable[0])
	}
	if plan.Restorable[1].SessionID != codexID || plan.Restorable[1].Confidence != RestoreInferred || plan.Restorable[1].PaneID != "%2" {
		t.Fatalf("unexpected second inferred entry: %+v", plan.Restorable[1])
	}
}

func TestRestoreLegacyLatestFallbackAndDismiss(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repoA := t.TempDir()
	repoB := t.TempDir()
	scope := "tmux:/tmp/legacy-test.sock"

	// Legacy LocationRecord with NO Panes (simulating history saved before upgrade).
	oldA := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "solo"}
	oldB := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "ambig"}
	if _, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
		records[oldA.Key()] = mux.LocationRecord{Location: oldA, Agents: []string{"s-solo"}, Latest: []string{"s-solo"}, Dirs: []string{repoA}}
		records[oldB.Key()] = mux.LocationRecord{Location: oldB, Agents: []string{"s-amb1", "s-amb2"}, Latest: []string{"s-amb1", "s-amb2"}, Dirs: []string{repoB}}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	newA := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@1", Window: "solo"}
	newB := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@2", Window: "ambig"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					newA.Key(): {Location: newA, WindowIndex: 1, Dirs: []string{repoA}},
					newB.Key(): {Location: newB, WindowIndex: 2, Dirs: []string{repoB}},
				},
				DeadPanes: []mux.Pane{
					{Location: newA, WindowIndex: 1, PaneIndex: 0, ID: "%1", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repoA, PID: 201, Dead: true},
					{Location: newB, WindowIndex: 2, PaneIndex: 0, ID: "%2", Window: "@2", Locator: "work:2.0", Cmd: "zsh", Cwd: repoB, PID: 202, Dead: true},
				},
			},
		},
	}

	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "s-solo", Harness: "claude", Dir: repoA, Title: "Solo"}},
		{Details: session.Details{ID: "s-amb1", Harness: "claude", Dir: repoB, Title: "Ambig 1"}},
		{Details: session.Details{ID: "s-amb2", Harness: "claude", Dir: repoB, Title: "Ambig 2"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "s-solo" || plan.Restorable[0].Confidence != RestoreInferred {
		t.Fatalf("Restorable = %+v, want strictly 1 inferred entry for s-solo", plan.Restorable)
	}
	if len(plan.Skipped) != 1 || !strings.Contains(plan.Skipped[0].Reason, "multiple prior sessions") {
		t.Fatalf("Skipped = %+v, want ambiguous window reported in Skipped", plan.Skipped)
	}

	// Verify DismissRestore clears prior PaneRecords while keeping Agents/Latest history.
	oldWithPane := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@9", Window: "extra"}
	if _, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
		records[oldWithPane.Key()] = mux.LocationRecord{
			Location: oldWithPane,
			Agents:   []string{"s-solo"},
			Latest:   []string{"s-solo"},
			Panes:    []mux.PaneRecord{{PaneIndex: 0, SessionID: "s-solo", Harness: "claude", Cwd: repoA}},
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.DismissRestore(context.Background()); err != nil {
		t.Fatalf("DismissRestore: %v", err)
	}
	disk, err := mux.EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(disk[oldWithPane.Key()].Panes) != 0 {
		t.Fatalf("expected Panes cleared after DismissRestore, got %+v", disk[oldWithPane.Key()].Panes)
	}
	if len(disk[oldWithPane.Key()].Agents) != 1 {
		t.Fatalf("expected Agents history preserved after DismissRestore, got %+v", disk[oldWithPane.Key()].Agents)
	}

	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	_ = os.RemoveAll(missingDir)
}

func TestRestoreConfirmationBindsIDsTargetsAndYolo(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-confirm.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-safe", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "sess-yolo", "claude", true, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "ax"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 1001, Dead: true},
					{Location: newW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@10", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 1002, Dead: true},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-safe", Harness: "claude", Dir: repo, Title: "Safe"}},
		{Details: session.Details{ID: "sess-yolo", Harness: "claude", Dir: repo, Title: "Yolo"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil || len(plan.Restorable) != 2 {
		t.Fatalf("PlanRestore = %+v, err=%v", plan, err)
	}
	var safeEntry, yoloEntry RestoreEntry
	for _, e := range plan.Restorable {
		if e.SessionID == "sess-safe" {
			safeEntry = e
		} else {
			yoloEntry = e
		}
	}

	res, err := svc.Restore(context.Background(), RestoreOptions{
		StaggerMS: -1,
		Confirmed: []RestoreConfirmation{
			{
				SessionID:     safeEntry.SessionID,
				Action:        safeEntry.Action,
				Target:        safeEntry.Target,
				PaneID:        safeEntry.PaneID,
				PaneIndex:     safeEntry.PaneIndex,
				Yolo:          false,
				PriorInstance: safeEntry.PriorInstance,
			},
			{
				SessionID:     yoloEntry.SessionID,
				Action:        yoloEntry.Action,
				Target:        yoloEntry.Target,
				PaneID:        yoloEntry.PaneID,
				PaneIndex:     yoloEntry.PaneIndex,
				Yolo:          false,
				PriorInstance: yoloEntry.PriorInstance,
			},
		},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Restored != 1 || res.Skipped != 1 || len(rm.paneCalls) != 1 || rm.paneCalls[0].req.Agent != "sess-safe" {
		t.Fatalf("unexpected confirmed restore result=%+v calls=%+v", res, rm.paneCalls)
	}
}

func TestRestoreHereMatchesExactTargetKeyAndRejectsUnknownScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repoA := t.TempDir()
	repoB := t.TempDir()
	scope := "tmux:/tmp/restore-here.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldW1 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "zsh"}
	oldW2 := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "zsh"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repoA}, "sess-a", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW2, WindowIndex: 2, PaneIndex: 0, ID: "%2", Cwd: repoB}, "sess-b", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW1 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "zsh"}
	newW2 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@11", Window: "zsh"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW1,
				Windows: map[string]mux.LocationRecord{
					newW1.Key(): {Location: newW1, WindowIndex: 1, Dirs: []string{repoA}},
					newW2.Key(): {Location: newW2, WindowIndex: 2, Dirs: []string{repoB}},
				},
				DeadPanes: []mux.Pane{
					{Location: newW1, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repoA, PID: 1001, Dead: true},
					{Location: newW2, WindowIndex: 2, PaneIndex: 0, ID: "%11", Window: "@11", Locator: "work:2.0", Cmd: "zsh", Cwd: repoB, PID: 1002, Dead: true},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repoA, Title: "A"}},
		{Details: session.Details{ID: "sess-b", Harness: "claude", Dir: repoB, Title: "B"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{Scope: "here", StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore here: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "sess-a" || plan.Restorable[0].Target.WindowID != "@10" {
		t.Fatalf("PlanRestore here = %+v, want only sess-a in @10", plan.Restorable)
	}
	if _, err := svc.PlanRestore(context.Background(), RestoreOptions{Scope: "bogus"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("PlanRestore bogus scope err = %v, want ErrInvalidInput", err)
	}
}

func TestRestoreConfirmationRejectsRepointedSSHEndpoint(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-ssh-ep.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/rem-9", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "rem"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 1001, Dead: true},
				},
			},
		},
	}

	curCfg := testRestoreConfig(t)
	curCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh old-box", Shell: "posix"}}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return curCfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil || len(plan.Restorable) != 1 || plan.Restorable[0].RemoteEndpoint == "" {
		t.Fatalf("PlanRestore = %+v, err=%v", plan, err)
	}
	e := plan.Restorable[0]

	curCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh new-box", Shell: "posix"}}

	res, err := svc.Restore(context.Background(), RestoreOptions{
		StaggerMS: -1,
		Confirmed: []RestoreConfirmation{{
			SessionID:      e.SessionID,
			Action:         e.Action,
			Target:         e.Target,
			PaneID:         e.PaneID,
			PaneIndex:      e.PaneIndex,
			Yolo:           e.Yolo,
			PriorInstance:  e.PriorInstance,
			RemoteEndpoint: e.RemoteEndpoint,
		}},
	})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Restored != 0 || res.Skipped != 1 || len(rm.paneCalls) != 0 {
		t.Fatalf("expected repointed SSH endpoint to be skipped, got res=%+v calls=%+v", res, rm.paneCalls)
	}

	if _, _, _, err := buildRestoreEntryCommand(t.Context(), curCfg, nil, map[string]config.Host{"devbox": curCfg.Hosts[0]}, nil, e); !errors.Is(err, ErrNotFound) {
		t.Fatalf("buildRestoreEntryCommand repointed err = %v, want ErrNotFound", err)
	}
}

func TestRestorePreservesLiveShellPanesViaNonDestructiveSplit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-live-shell.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-live-shell", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "ax"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				Panes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "bash", Cwd: repo, PID: 1001},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-live-shell", Harness: "claude", Dir: repo, Title: "Keep shell safe"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	noCreatePlan, err := svc.PlanRestore(context.Background(), RestoreOptions{CreateMissing: BoolPtr(false), StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore noCreate: %v", err)
	}
	if len(noCreatePlan.Restorable) != 0 || len(noCreatePlan.Skipped) != 1 {
		t.Fatalf("expected live shell preserved and skipped when createMissing=false, got %+v", noCreatePlan)
	}

	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Restored != 1 || len(rm.paneCalls) != 0 || len(rm.winCalls) != 0 || len(rm.placeCalls) != 1 || rm.placeCalls[0].dst.Key() != newW.Key() || rm.placeCalls[0].req.Agent != "sess-live-shell" {
		t.Fatalf("expected strict PlaceAgent split on confirmed live Location, got res=%+v paneCalls=%+v placeCalls=%+v winCalls=%+v", res, rm.paneCalls, rm.placeCalls, rm.winCalls)
	}
}

func TestRestoreScrollbackSkipsCleanExitOnCurrentServer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-clean-exit.sock"
	exitedID := "11111111-2222-3333-4444-555555555555"

	win := mux.Location{Instance: "300:1700000900", SessionID: "$0", Session: "dev", WindowID: "@1", Window: "code"}
	if _, err := mux.RememberLocations(mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			win.Key(): {Location: win, WindowIndex: 1, Dirs: []string{repo}, Agents: []string{exitedID}, Latest: []string{exitedID}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   win,
				Windows:  map[string]mux.LocationRecord{win.Key(): {Location: win, WindowIndex: 1, Dirs: []string{repo}}},
				Panes: []mux.Pane{
					{Location: win, WindowIndex: 1, PaneIndex: 0, ID: "%1", Window: "@1", Locator: "dev:1.0", Cmd: "zsh", Cwd: repo, PID: 101},
				},
			},
		},
		scrollbacks: map[string]string{
			"%1": "Done! Resume this session with:\nclaude --resume " + exitedID + "\nuser@host % ",
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: exitedID, Harness: "claude", Dir: repo, Title: "Cleanly exited"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 0 {
		t.Fatalf("expected cleanly exited current-instance session not to be relaunched from scrollback, got %+v", plan.Restorable)
	}
}

func TestRestoreCodexFooterAmbiguityIncludesSeenCurrent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-codex-ambig.sock"

	win := mux.Location{Instance: "300:1700000900", SessionID: "$0", Session: "dev", WindowID: "@1", Window: "code"}
	if _, err := mux.RememberLocations(mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			win.Key(): {Location: win, WindowIndex: 1, Dirs: []string{repo}, Agents: []string{"codex-a"}, Latest: []string{"codex-a"}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   win,
				Windows:  map[string]mux.LocationRecord{win.Key(): {Location: win, WindowIndex: 1, Dirs: []string{repo}}},
				Panes: []mux.Pane{
					{Location: win, WindowIndex: 1, PaneIndex: 0, ID: "%1", Window: "@1", Locator: "dev:1.0", Cmd: "zsh", Cwd: repo, PID: 101},
				},
			},
		},
		scrollbacks: map[string]string{
			"%1": "──────────────────────\ngpt-5.4 high · " + repo + " · Shared thread title\nuser@host % ",
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "codex-a", Harness: "codex", Dir: repo, Title: "Shared thread title"}},
		{Details: session.Details{ID: "codex-b", Harness: "codex", Dir: repo, Title: "Shared thread title"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 0 {
		t.Fatalf("expected ambiguous Codex footer with seenCurrent session A not to resume B, got %+v", plan.Restorable)
	}
}

type agentPlacerOnlyMux struct {
	fakeMux
	placed []restorePlaceCall
}

func (m *agentPlacerOnlyMux) PlaceAgent(dst mux.Location, a mux.AgentPlacement) (mux.Location, error) {
	m.placed = append(m.placed, restorePlaceCall{dst: dst, req: a})
	return dst, nil
}

func TestRestoreSplitTargetFallsBackToAgentPlacerForNonTmuxMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "herdr:/tmp/herdr.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "tab"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-herdr", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "tab"}
	hm := &agentPlacerOnlyMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				Panes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 1001},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-herdr", Harness: "claude", Dir: repo, Title: "Herdr split"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           hm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if res.Restored != 1 || len(hm.placed) != 1 || hm.placed[0].dst.Key() != newW.Key() || hm.placed[0].req.Agent != "sess-herdr" {
		t.Fatalf("expected AgentPlacer fallback for Herdr split_target, got res=%+v placed=%+v", res, hm.placed)
	}

	hm.inv.LiveSessions = map[string]mux.Pane{"sess-herdr": {ID: "%99", SessionID: "sess-herdr"}}
	if err := mux.RestoreSplitWithAgentPlacer(hm, newW, mux.AgentPlacement{Agent: "sess-herdr", Command: "claude"}); !errors.Is(err, mux.ErrAlreadyLive) {
		t.Fatalf("RestoreSplitWithAgentPlacer already live err = %v, want ErrAlreadyLive", err)
	}
	if len(hm.placed) != 1 {
		t.Fatalf("expected live Herdr session not to be duplicated or relocated, got placed=%+v", hm.placed)
	}
}

func TestPartialRestoreMissingTargetOffersSplitForUncheckedSibling(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/partial-missing.sock"
	now := time.Date(2026, 12, 16, 19, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-a", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "B"}, "sess-b", "codex", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	otherW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   otherW,
				Windows: map[string]mux.LocationRecord{
					otherW.Key(): {Location: otherW, WindowIndex: 0, Dirs: []string{repo}},
				},
				Panes: []mux.Pane{
					{Location: otherW, WindowIndex: 0, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:0.0", Cmd: "zsh", Cwd: repo, PID: 4000},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}},
		{Details: session.Details{ID: "sess-b", Harness: "codex", Dir: repo, Title: "Session B"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	firstPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("first PlanRestore: %v", err)
	}
	if len(firstPlan.Restorable) != 2 {
		t.Fatalf("first Restorable = %+v, want 2", firstPlan.Restorable)
	}
	var entryB RestoreEntry
	for _, e := range firstPlan.Restorable {
		if e.SessionID == "sess-b" {
			entryB = e
		}
	}
	res, err := svc.Restore(context.Background(), RestoreOptions{
		StaggerMS: -1,
		Confirmed: []RestoreConfirmation{{
			SessionID:     entryB.SessionID,
			Action:        entryB.Action,
			Target:        entryB.Target,
			PaneID:        entryB.PaneID,
			PaneIndex:     entryB.PaneIndex,
			Yolo:          entryB.Yolo,
			PriorInstance: entryB.PriorInstance,
		}},
	})
	if err != nil || res.Restored != 1 {
		t.Fatalf("partial Restore B failed: res=%+v err=%v", res, err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "api"}
	rm.inv.Windows[newW.Key()] = mux.LocationRecord{Location: newW, WindowIndex: 1, Dirs: []string{repo}, Agents: []string{"sess-b"}}
	rm.inv.Panes = append(rm.inv.Panes, mux.Pane{
		Location:    newW,
		WindowIndex: 1,
		PaneIndex:   0,
		ID:          "%10",
		Window:      "@10",
		Locator:     "work:1.0",
		SessionID:   "sess-b",
		Tag:         "sess-b",
		Cmd:         "codex",
		Cwd:         repo,
		PID:         4010,
	})

	secondPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("second PlanRestore: %v", err)
	}
	if len(secondPlan.Restorable) != 1 || secondPlan.Restorable[0].SessionID != "sess-a" || secondPlan.Restorable[0].Action != RestoreSplitTarget {
		t.Fatalf("expected sess-a offered as split_target after restoring sibling sess-b, got restorable=%+v skipped=%+v", secondPlan.Restorable, secondPlan.Skipped)
	}

	rm.inv.Panes[1].SessionID = ""
	rm.inv.Panes[1].Cmd = "tmux"
	rm.inv.Panes[1].Start = `/bin/sh -c "exec codex" ` + mux.RestoreWrapperMarker("sess-b") + "123.sh"
	wrapperPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("wrapper PlanRestore: %v", err)
	}
	if len(wrapperPlan.Restorable) != 1 || wrapperPlan.Restorable[0].SessionID != "sess-a" || wrapperPlan.Restorable[0].Action != RestoreSplitTarget {
		t.Fatalf("expected verified startup wrapper for restored sibling sess-b to offer split_target for sess-a, got restorable=%+v skipped=%+v", wrapperPlan.Restorable, wrapperPlan.Skipped)
	}
	rm.inv.Panes[1].Start = ""

	rm.inv.Panes[1].SessionID = "sess-c"
	rm.inv.Panes[1].Cmd = "opencode"
	rm.inv.Panes[1].Tag = "sess-b"
	switchedPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("switched PlanRestore: %v", err)
	}
	if len(switchedPlan.Restorable) != 0 || len(switchedPlan.Skipped) != 1 || switchedPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected stale tag on pane running sess-c to skip sess-a as busy, got restorable=%+v skipped=%+v", switchedPlan.Restorable, switchedPlan.Skipped)
	}

	rm.inv.Panes[1].SessionID = ""
	rm.inv.Panes[1].Cmd = "claude"
	rm.inv.Panes[1].Agent = ""
	rm.inv.Panes[1].Tag = "sess-b"
	rm.inv.Panes[1].Start = ""
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	wrongHarnessPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("wrong-harness PlanRestore: %v", err)
	}
	if len(wrongHarnessPlan.Restorable) != 0 || len(wrongHarnessPlan.Skipped) != 1 || wrongHarnessPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected claude foreground with stale codex tag to skip sess-a as busy, got restorable=%+v skipped=%+v", wrongHarnessPlan.Restorable, wrongHarnessPlan.Skipped)
	}

	rm.inv.Panes[1].SessionID = ""
	rm.inv.Panes[1].Cmd = "vim"
	rm.inv.Panes[1].Agent = ""
	rm.inv.Panes[1].Tag = "sess-b"
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	vimPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("vim PlanRestore: %v", err)
	}
	if len(vimPlan.Restorable) != 0 || len(vimPlan.Skipped) != 1 || vimPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected finalized vim pane with stale tag to skip sess-a as busy, got restorable=%+v skipped=%+v", vimPlan.Restorable, vimPlan.Skipped)
	}
}

func TestHistoricalExitedSiblingDoesNotBypassBusyPaneCheck(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/historical-sibling.sock"
	now := time.Date(2026, 12, 16, 19, 30, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.Associate(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-b")
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-a", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "api"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows: map[string]mux.LocationRecord{
					newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}, Agents: []string{"sess-b"}},
				},
				Panes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", SessionID: "sess-b", Tag: "sess-b", Cmd: "codex", Cwd: repo, PID: 4010},
				},
				LiveSessions: map[string]mux.Pane{"sess-b": {ID: "%10", SessionID: "sess-b"}},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}},
		{Details: session.Details{ID: "sess-b", Harness: "codex", Dir: repo, Title: "Session B"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 0 || len(plan.Skipped) != 1 || plan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected historical exited sibling sess-b not to bypass busy check for sess-a, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
	}
}

func TestRestorePersistsMarkerBeforeStaggerCancelAndScopesTargetAndSkipsAlreadyLive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/restore-markers.sock"
	now := time.Date(2026, 12, 16, 20, 0, 0, 0, time.UTC)

	oldWork := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	oldLinked := mux.Location{Instance: "100:1700000100", SessionID: "$1", Session: "z", WindowID: "@1", Window: "api"}
	oldOther := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "web"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldWork, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-a", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldWork, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "B"}, "sess-b", "codex", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldLinked, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "B"}, "sess-b", "codex", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldOther, WindowIndex: 2, PaneIndex: 0, ID: "%3", Cwd: repo, Title: "C"}, "sess-c", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	shellW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	ctx, cancel := context.WithCancel(context.Background())
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   shellW,
				Windows: map[string]mux.LocationRecord{
					shellW.Key(): {Location: shellW, WindowIndex: 0, Dirs: []string{repo}},
				},
				Panes: []mux.Pane{
					{Location: shellW, WindowIndex: 0, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:0.0", Cmd: "zsh", Cwd: repo, PID: 4000},
				},
			},
		},
		onRestoreWindow: func(_ mux.Location, a mux.AgentPlacement, _ bool) error {
			if a.Agent == "sess-b" {
				cancel()
			}
			return nil
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}},
		{Details: session.Details{ID: "sess-b", Harness: "codex", Dir: repo, Title: "Session B"}},
		{Details: session.Details{ID: "sess-c", Harness: "claude", Dir: repo, Title: "Session C"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	var confirm []RestoreConfirmation
	for _, e := range plan.Restorable {
		if e.SessionID == "sess-b" || e.SessionID == "sess-c" {
			confirm = append(confirm, RestoreConfirmation{
				SessionID:     e.SessionID,
				Action:        e.Action,
				Target:        e.Target,
				PaneID:        e.PaneID,
				PaneIndex:     e.PaneIndex,
				Yolo:          e.Yolo,
				PriorInstance: e.PriorInstance,
			})
		}
	}
	res, err := svc.Restore(ctx, RestoreOptions{StaggerMS: 200, Confirmed: confirm})
	if !errors.Is(err, context.Canceled) || res.Restored != 1 {
		t.Fatalf("expected cancel after first launch with Restored=1, got res=%+v err=%v", res, err)
	}
	recs, err := mux.EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := recs[oldWork.Key()].RestoredPanes; len(got) != 1 || got[0] != "sess-b" {
		t.Fatalf("expected oldWork RestoredPanes=[sess-b] persisted before cancel, got %v", got)
	}
	if got := recs[oldLinked.Key()].RestoredPanes; len(got) != 0 {
		t.Fatalf("expected linked target z/api RestoredPanes empty, got %v", got)
	}

	rm.onRestoreWindow = func(_ mux.Location, a mux.AgentPlacement, _ bool) error {
		if a.Agent == "sess-c" {
			return mux.ErrAlreadyLive
		}
		return nil
	}
	res2, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1, SessionIDs: []string{"sess-c"}})
	if err != nil {
		t.Fatalf("Restore already-live: %v", err)
	}
	if res2.Restored != 0 || res2.Skipped == 0 {
		t.Fatalf("expected already-live no-op not counted as restored, got %+v", res2)
	}
	recs2, err := mux.EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := recs2[oldOther.Key()].RestoredPanes; len(got) != 0 {
		t.Fatalf("expected already-live no-op not to record RestoredPanes, got %v", got)
	}

	rm.onRestoreWindow = nil
	invCalls := 0
	rm.onInventory = func() (mux.Inventory, error) {
		invCalls++
		if invCalls == 2 {
			return mux.Inventory{}, errors.New("mux inventory temporarily unavailable")
		}
		return rm.fakeMux.Inventory()
	}
	beforeWins := len(rm.winCalls)
	res3, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1, SessionIDs: []string{"sess-c"}})
	if err == nil || !strings.Contains(err.Error(), "temporarily unavailable") || res3.Restored != 0 || len(rm.winCalls) != beforeWins {
		t.Fatalf("expected execution-time inventory failure to abort before launching, got res=%+v err=%v wins=%d->%d", res3, err, beforeWins, len(rm.winCalls))
	}
}

func TestPartialRestoreNonSSHTransportOffersSplitAndRejectsUnrelatedTransport(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/non-ssh-restore.sock"
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-a", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "Pod"}, "podbox/rem-1", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	shellW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   shellW,
				Windows: map[string]mux.LocationRecord{
					shellW.Key(): {Location: shellW, WindowIndex: 0, Dirs: []string{repo}},
				},
				Panes: []mux.Pane{
					{Location: shellW, WindowIndex: 0, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:0.0", Cmd: "zsh", Cwd: repo, PID: 4000},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	cfg.Hosts = append(cfg.Hosts, config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true})
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
		FetchPeer:     onlineEmptyPeerFetcher,
	})

	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1, SessionIDs: []string{"podbox/rem-1"}})
	if err != nil || res.Restored != 1 {
		t.Fatalf("partial Restore podbox/rem-1 failed: res=%+v err=%v", res, err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "k8s"}
	rm.inv.Windows[newW.Key()] = mux.LocationRecord{Location: newW, WindowIndex: 1, Dirs: []string{repo}}
	rm.inv.Panes = append(rm.inv.Panes, mux.Pane{
		Location:    newW,
		WindowIndex: 1,
		PaneIndex:   0,
		ID:          "%10",
		Window:      "@10",
		Locator:     "work:1.0",
		Tag:         "podbox/rem-1",
		SessionID:   "podbox/rem-1",
		Cmd:         "kubectl",
		Start:       `/bin/sh -c "exec 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`,
		Cwd:         repo,
		PID:         4010,
	})
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore kubectl sibling: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "sess-a" || plan.Restorable[0].Action != RestoreSplitTarget {
		t.Fatalf("expected sess-a offered as split_target alongside kubectl sibling, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
	}

	rm.inv.Panes[1].SessionID = "podbox/rem-1"
	rm.inv.Panes[1].Start = "kubectl logs pod"
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	logsPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore kubectl logs: %v", err)
	}
	if len(logsPlan.Restorable) != 0 || len(logsPlan.Skipped) != 1 || logsPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected unrelated kubectl logs pane to skip sess-a as busy, got restorable=%+v skipped=%+v", logsPlan.Restorable, logsPlan.Skipped)
	}

	rm.inv.Panes[1].SessionID = "podbox/rem-1"
	rm.inv.Panes[1].Start = `kubectl exec -it pod -- ax attach rem-1; exec kubectl logs pod`
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	chainedPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore chained kubectl logs: %v", err)
	}
	if len(chainedPlan.Restorable) != 0 || len(chainedPlan.Skipped) != 1 || chainedPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected chained command ending in kubectl logs to skip sess-a as busy, got restorable=%+v skipped=%+v", chainedPlan.Restorable, chainedPlan.Skipped)
	}

	cfg.Hosts[len(cfg.Hosts)-1] = config.Host{Name: "podbox", Transport: "env AX_REVIEW=1 kubectl exec -it pod --", RawArgv: true}
	rm.inv.Panes[1].SessionID = "podbox/rem-1"
	rm.inv.Panes[1].Start = `/bin/sh -c "exec 'env' 'AX_REVIEW=1' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	envPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore env-wrapped kubectl: %v", err)
	}
	if len(envPlan.Restorable) != 1 || envPlan.Restorable[0].SessionID != "sess-a" || envPlan.Restorable[0].Action != RestoreSplitTarget {
		t.Fatalf("expected env-wrapped kubectl sibling to offer split_target for sess-a, got restorable=%+v skipped=%+v", envPlan.Restorable, envPlan.Skipped)
	}

	cfg.Hosts[len(cfg.Hosts)-1] = config.Host{Name: "podbox", Transport: "env KUBECONFIG=/cluster-b kubectl exec -it pod --", RawArgv: true}
	rm.inv.Panes[1].SessionID = "podbox/rem-1"
	rm.inv.Panes[1].Start = `/bin/sh -c "exec 'env' 'KUBECONFIG=/cluster-a' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`
	rm.inv.Finalize(rm.inv.Panes, cfg.HarnessNames(), cfg.Harnesses)
	kubeChangedPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore changed KUBECONFIG: %v", err)
	}
	if len(kubeChangedPlan.Restorable) != 0 || len(kubeChangedPlan.Skipped) != 1 || kubeChangedPlan.Skipped[0].SessionID != "sess-a" {
		t.Fatalf("expected changed KUBECONFIG not to validate cluster-a sibling, got restorable=%+v skipped=%+v", kubeChangedPlan.Restorable, kubeChangedPlan.Skipped)
	}
}

func TestRestoreRejectsScopeChangeBetweenPlanAndExecute(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scopeA := "tmux:/tmp/scope-a.sock"
	scopeB := "tmux:/tmp/scope-b.sock"
	now := time.Date(2026, 12, 16, 20, 45, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	oldInv := mux.Inventory{Scope: scopeA, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-a", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}
	shellW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	calls := 0
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scopeA,
				Complete: true,
				Origin:   shellW,
				Windows:  map[string]mux.LocationRecord{shellW.Key(): {Location: shellW, WindowIndex: 0, Dirs: []string{repo}}},
				Panes:    []mux.Pane{{Location: shellW, WindowIndex: 0, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:0.0", Cmd: "zsh", Cwd: repo, PID: 4000}},
			},
		},
	}
	rm.onInventory = func() (mux.Inventory, error) {
		calls++
		inv, err := rm.fakeMux.Inventory()
		if calls >= 2 {
			inv.Scope = scopeB
		}
		return inv, err
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}}}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err == nil || !strings.Contains(err.Error(), "scope changed") || res.Restored != 0 || len(rm.winCalls) != 0 {
		t.Fatalf("expected scope change between plan and execute to abort before launch, got res=%+v err=%v wins=%d", res, err, len(rm.winCalls))
	}
}

func TestRestoreSubagentsOptInAndSelectiveConfirmation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/subagent-restore.sock"
	now := time.Date(2026, 12, 16, 21, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "Main"}, "sess-main", "claude", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "Child"}, "sess-sub", "codex", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}
	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 5001, Dead: true},
					{Location: newW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@10", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 5002, Dead: true},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-main", Harness: "claude", Dir: repo, Title: "Main Session"}},
		{Details: session.Details{ID: "sess-sub", Harness: "codex", Dir: repo, Title: "Subagent Worker", Subagent: true, Parent: "sess-main"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	defaultPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("default PlanRestore: %v", err)
	}
	if len(defaultPlan.Restorable) != 1 || defaultPlan.Restorable[0].SessionID != "sess-main" || defaultPlan.Restorable[0].Subagent {
		t.Fatalf("expected default PlanRestore to exclude subagent, got %+v", defaultPlan.Restorable)
	}
	if len(defaultPlan.Skipped) != 1 || defaultPlan.Skipped[0].SessionID != "sess-sub" || defaultPlan.Skipped[0].Reason != "subagent excluded" {
		t.Fatalf("expected subagent reported in Skipped as excluded, got %+v", defaultPlan.Skipped)
	}

	fullPlan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1, IncludeSubagents: BoolPtr(true)})
	if err != nil {
		t.Fatalf("IncludeSubagents PlanRestore: %v", err)
	}
	if len(fullPlan.Restorable) != 2 || !fullPlan.Restorable[1].Subagent || fullPlan.Restorable[1].Parent != "sess-main" {
		t.Fatalf("expected IncludeSubagents plan to include tagged subagent, got %+v", fullPlan.Restorable)
	}

	var confirmSub RestoreConfirmation
	for _, e := range fullPlan.Restorable {
		if e.Subagent {
			confirmSub = RestoreConfirmation{
				SessionID:     e.SessionID,
				Action:        e.Action,
				Target:        e.Target,
				PaneID:        e.PaneID,
				PaneIndex:     e.PaneIndex,
				Yolo:          e.Yolo,
				Subagent:      e.Subagent,
				PriorInstance: e.PriorInstance,
			}
		}
	}
	res, err := svc.Restore(context.Background(), RestoreOptions{
		StaggerMS:        -1,
		IncludeSubagents: BoolPtr(true),
		Confirmed:        []RestoreConfirmation{confirmSub},
	})
	if err != nil || res.Restored != 1 || len(rm.paneCalls) != 1 || rm.paneCalls[0].req.Agent != "sess-sub" {
		t.Fatalf("expected confirmed subagent restore to launch sess-sub only, got res=%+v calls=%+v err=%v", res, rm.paneCalls, err)
	}

	reclassCalls := 0
	svcReclass := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			reclassCalls++
			isSub := reclassCalls >= 2
			return []session.Session{
				{Details: session.Details{ID: "sess-main", Harness: "claude", Dir: repo, Title: "Main Session", Subagent: isSub}},
			}
		},
	})
	var confirmMain RestoreConfirmation
	for _, e := range fullPlan.Restorable {
		if !e.Subagent {
			confirmMain = RestoreConfirmation{
				SessionID:     e.SessionID,
				Action:        e.Action,
				Target:        e.Target,
				PaneID:        e.PaneID,
				PaneIndex:     e.PaneIndex,
				Yolo:          e.Yolo,
				Subagent:      false,
				PriorInstance: e.PriorInstance,
			}
		}
	}
	resReclass, err := svcReclass.Restore(context.Background(), RestoreOptions{
		StaggerMS:        -1,
		IncludeSubagents: BoolPtr(true),
		Confirmed:        []RestoreConfirmation{confirmMain},
	})
	if err != nil || resReclass.Restored != 0 || resReclass.Failed != 1 {
		t.Fatalf("expected reclassified regular->subagent session to fail before launch, got res=%+v err=%v", resReclass, err)
	}
}

func TestRestoreDefaultExcludesKnownRemoteSubagentAndKeepsAmbiguityWithSubagents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/remote-sub-ambig.sock"
	now := time.Date(2026, 12, 16, 21, 15, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	oldLegacy := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "legacy"}
	oldInv := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			oldLegacy.Key(): {Location: oldLegacy, WindowIndex: 2, Dirs: []string{repo}, Agents: []string{"reg-1", "sub-1"}, Latest: []string{"reg-1", "sub-1"}},
		},
	}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "Remote Child"}, "devbox/child-9", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "rem"}
	newLegacy := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@11", Window: "legacy"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows: map[string]mux.LocationRecord{
					newW.Key():      {Location: newW, WindowIndex: 1, Dirs: []string{repo}},
					newLegacy.Key(): {Location: newLegacy, WindowIndex: 2, Dirs: []string{repo}},
				},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 5001, Dead: true},
					{Location: newLegacy, WindowIndex: 2, PaneIndex: 0, ID: "%11", Window: "@11", Locator: "work:2.0", Cmd: "zsh", Cwd: repo, PID: 5002, Dead: true},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "reg-1", Harness: "codex", Dir: repo, Title: "Shared Title"}},
		{Details: session.Details{ID: "sub-1", Harness: "codex", Dir: repo, Title: "Shared Title", Subagent: true, Parent: "reg-1"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	svc.peers.entries["devbox"] = &peerSnapshot{
		status:      "online",
		lastFetched: time.Now(),
		nextRefresh: time.Now().Add(time.Minute),
		sessions: []session.Session{
			{Host: "devbox", Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "root-1"}},
		},
	}

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 0 {
		t.Fatalf("expected remote child excluded and shared-title legacy pane ambiguous, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
	}
}

func TestRestoreFreshServiceAndBetweenEntriesRemoteSubagentChecks(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/remote-sub-fresh.sock"
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "Child"}, "devbox/child-9", "ssh", false, now)
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "Main"}, "devbox/main-1", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "rem"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 5001, Dead: true},
					{Location: newW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@11", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 5002, Dead: true},
				},
			},
		},
	}
	cfg := testRestoreConfig(t)

	offlineSvc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{}, errors.New("offline")
		},
	})
	offPlan, err := offlineSvc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore offline: %v", err)
	}
	if len(offPlan.Restorable) != 0 {
		t.Fatalf("expected offline remote host to fail closed, got %+v", offPlan.Restorable)
	}

	freshSvc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Hostname:      h.Name,
				Sessions: []wire.Session{
					{Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "main-1"}},
					{Details: session.Details{ID: "main-1", Harness: "codex"}},
				},
			}, nil
		},
	})
	planDefault, err := freshSvc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore fresh default: %v", err)
	}
	if len(planDefault.Restorable) != 1 || planDefault.Restorable[0].SessionID != "devbox/main-1" {
		t.Fatalf("expected fresh service default restore to exclude remote child, got %+v", planDefault.Restorable)
	}

	planWithSub, err := freshSvc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1, IncludeSubagents: BoolPtr(true)})
	if err != nil {
		t.Fatalf("PlanRestore fresh with subagents: %v", err)
	}
	var childEntry RestoreEntry
	for _, e := range planWithSub.Restorable {
		if e.SessionID == "devbox/child-9" {
			childEntry = e
		}
	}
	if !childEntry.Subagent {
		t.Fatalf("expected devbox/child-9 to be classified Subagent=true, got %+v", childEntry)
	}
	confirmedSvc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Hostname:      h.Name,
				Sessions: []wire.Session{
					{Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "main-1"}},
					{Details: session.Details{ID: "main-1", Harness: "codex"}},
				},
			}, nil
		},
	})
	resConfirmed, err := confirmedSvc.Restore(context.Background(), RestoreOptions{
		StaggerMS:        -1,
		IncludeSubagents: BoolPtr(true),
		Confirmed: []RestoreConfirmation{{
			SessionID:      childEntry.SessionID,
			Action:         childEntry.Action,
			Target:         childEntry.Target,
			PaneID:         childEntry.PaneID,
			PaneIndex:      childEntry.PaneIndex,
			Yolo:           childEntry.Yolo,
			Subagent:       true,
			PriorInstance:  childEntry.PriorInstance,
			RemoteEndpoint: childEntry.RemoteEndpoint,
		}},
	})
	if err != nil || resConfirmed.Restored != 1 {
		t.Fatalf("expected fresh service to restore confirmed remote child, res=%+v err=%v", resConfirmed, err)
	}

	scope2 := "tmux:/tmp/remote-sub-midbatch.sock"
	oldInv2 := mux.Inventory{Scope: scope2, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv2.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "First"}, "devbox/first-1", "ssh", false, now)
	oldInv2.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo, Title: "Second"}, "devbox/second-2", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv2); err != nil {
		t.Fatal(err)
	}
	var midSvc *Service
	shellW2 := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@99", Window: "shell"}
	rm2 := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope2,
				Complete: true,
				Origin:   shellW2,
				Windows:  map[string]mux.LocationRecord{shellW2.Key(): {Location: shellW2, WindowIndex: 9, Dirs: []string{repo}}},
			},
		},
	}
	rm2.onRestoreWindow = func(_ mux.Location, a mux.AgentPlacement, _ bool) error {
		if a.Agent == "devbox/first-1" {
			midSvc.peers.mu.Lock()
			midSvc.peers.entries["devbox"] = &peerSnapshot{
				status:      "online",
				lastFetched: time.Now(),
				nextRefresh: time.Now().Add(time.Minute),
				sessions: []session.Session{
					{Host: "devbox", Details: session.Details{ID: "first-1", Harness: "codex"}},
					{Host: "devbox", Details: session.Details{ID: "second-2", Harness: "codex", Subagent: true, Parent: "first-1"}},
				},
			}
			midSvc.peers.mu.Unlock()
		}
		return nil
	}
	midSvc = New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm2,
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer:     onlineEmptyPeerFetcher,
	})
	midRes, err := midSvc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("mid-batch Restore: %v", err)
	}
	if midRes.Restored != 1 || midRes.Failed != 1 || len(rm2.winCalls) != 1 || rm2.winCalls[0].req.Agent != "devbox/first-1" {
		t.Fatalf("expected peer update between entries to abort second-2, res=%+v calls=%+v", midRes, rm2.winCalls)
	}
}

func TestRestoreTier2ExcludedScrollbackSubagentDoesNotFallThroughToLegacyLatest(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/tier2-subagent-scrollback.sock"
	now := time.Date(2026, 12, 16, 22, 10, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
	oldInv := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]mux.LocationRecord{
			oldW.Key(): {
				Location:    oldW,
				WindowIndex: 1,
				LastSeen:    now,
				Dirs:        []string{repo},
				Agents:      []string{"019aa000-0000-7000-8000-000000000001"},
				Latest:      []string{"019aa000-0000-7000-8000-000000000001"},
			},
		},
	}
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Origin:   newW,
				Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 6001, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{
			"%10": "$ claude --resume 019aa000-0000-7000-8000-000000000002\n",
		},
	}
	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "019aa000-0000-7000-8000-000000000001", Harness: "claude", Dir: repo, Title: "Older Regular"}},
		{Details: session.Details{ID: "019aa000-0000-7000-8000-000000000002", Harness: "claude", Dir: repo, Title: "Child Subagent", Subagent: true, Parent: "019aa000-0000-7000-8000-000000000001"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           rm,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})

	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 0 {
		t.Fatalf("expected excluded subagent scrollback match not to fall through to older legacy session, got %+v", plan.Restorable)
	}
}

func TestRestoreCompositeWritesToCapturedSocketNotGloballyReRegisteredSocket(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	now := time.Date(2026, 12, 16, 22, 20, 0, 0, time.UTC)

	sockA := filepath.Join(repo, "ax-comp-sock-a.sock")
	sockB := filepath.Join(repo, "ax-comp-sock-b.sock")
	oldRaw := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
	oldInv := mux.Inventory{Scope: "tmux:" + sockA, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldRaw, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "A"}, "sess-comp-a", "claude", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	curA := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	memberA := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:" + sockA,
				Complete: true,
				Origin:   curA,
				Windows:  map[string]mux.LocationRecord{curA.Key(): {Location: curA, WindowIndex: 0, Dirs: []string{repo}}},
				Panes:    []mux.Pane{{Location: curA, WindowIndex: 0, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:0.0", Cmd: "zsh", Cwd: repo, PID: 7001}},
			},
		},
	}
	memberB := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:" + sockB,
				Complete: true,
				Origin:   curA,
				Windows:  map[string]mux.LocationRecord{curA.Key(): {Location: curA, WindowIndex: 0, Dirs: []string{repo}}},
			},
		},
	}
	otherMember := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "herdr:/tmp/ax-comp-herdr.sock",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}
	var currentPrimary mux.Multiplexer = memberA
	mux.RegisterFactory("comp-primary-test", func() mux.Multiplexer { return currentPrimary })
	mux.RegisterFactory("comp-other-test", func() mux.Multiplexer { return otherMember })
	compA := mux.NewComposite([]string{"comp-primary-test", "comp-other-test"})
	currentPrimary = memberB
	compB := mux.NewComposite([]string{"comp-primary-test", "comp-other-test"})
	memberA.onRestoreWindow = func(mux.Location, mux.AgentPlacement, bool) error {
		_, _ = compB.(mux.Inspector).Inventory()
		return nil
	}

	cfg := testRestoreConfig(t)
	sessions := []session.Session{
		{Details: session.Details{ID: "sess-comp-a", Harness: "claude", Dir: repo, Title: "Comp A"}},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           compA,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil || res.Restored != 1 {
		t.Fatalf("composite Restore failed: res=%+v err=%v", res, err)
	}

	recsA, err := mux.EditLocationHistory("tmux:"+sockA, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := recsA[oldRaw.Key()]
	if len(rec.Panes) != 0 || len(rec.RestoredPanes) != 1 || rec.RestoredPanes[0] != "sess-comp-a" {
		t.Fatalf("expected socket A history updated with cleared Panes and RestoredPanes=[sess-comp-a], got %+v", rec)
	}
}

func TestDismissRestorePreservesOfflineCompositeMemberHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	now := time.Date(2026, 12, 16, 22, 30, 0, 0, time.UTC)

	tmuxScope := "tmux:/tmp/dismiss-comp-tmux.sock"
	herdrSock := filepath.Join(repo, "dismiss-comp-herdr.sock")
	herdrScope := "herdr:" + herdrSock
	oldTmux := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
	oldHerdr := mux.Location{Instance: herdrSock, SessionID: "w1", Session: "work", WindowID: "t1", Window: "api"}
	invT := mux.Inventory{Scope: tmuxScope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	invT.RecordPaneBinding(mux.Pane{Location: oldTmux, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "T"}, "sess-t", "claude", false, now)
	if _, err := mux.RememberLocations(invT); err != nil {
		t.Fatal(err)
	}
	invH := mux.Inventory{Scope: herdrScope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	invH.RecordPaneBinding(mux.Pane{Location: oldHerdr, WindowIndex: 1, PaneIndex: 0, ID: "p1", Cwd: repo, Title: "H"}, "sess-h", "claude", false, now)
	if _, err := mux.RememberLocations(invH); err != nil {
		t.Fatal(err)
	}

	curT := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	mTmux := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    tmuxScope,
				Complete: true,
				Origin:   curT,
				Windows:  map[string]mux.LocationRecord{curT.Key(): {Location: curT, WindowIndex: 0, Dirs: []string{repo}}},
			},
		},
	}
	mHerdr := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    herdrScope,
				Complete: true,
				Windows:  map[string]mux.LocationRecord{},
			},
		},
	}
	mux.RegisterFactory("dismiss-tmux-test", func() mux.Multiplexer { return mTmux })
	mux.RegisterFactory("dismiss-herdr-test", func() mux.Multiplexer { return mHerdr })
	comp := mux.NewComposite([]string{"dismiss-tmux-test", "dismiss-herdr-test"})
	_, _ = comp.(mux.Inspector).Inventory()

	mHerdr.active = false
	cfg := testRestoreConfig(t)
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           comp,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	if err := svc.DismissRestore(context.Background()); err != nil {
		t.Fatalf("DismissRestore: %v", err)
	}
	recsT, err := mux.EditLocationHistory(tmuxScope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsT[oldTmux.Key()].Panes) != 0 {
		t.Fatalf("expected online tmux pending pane cleared, got %+v", recsT[oldTmux.Key()].Panes)
	}
	recsH, err := mux.EditLocationHistory(herdrScope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsH[oldHerdr.Key()].Panes) != 1 || recsH[oldHerdr.Key()].Panes[0].SessionID != "sess-h" {
		t.Fatalf("expected offline herdr pending pane preserved, got %+v", recsH[oldHerdr.Key()].Panes)
	}
}

func TestRestoreRemoteValidationGuards(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	now := time.Date(2026, 12, 16, 22, 40, 0, 0, time.UTC)

	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}

	t.Run("observed-remote-owner", func(t *testing.T) {
		scope := "tmux:/tmp/rem-observed.sock"
		report := journalReport()
		key := "devbox/" + report.Sessions[0].ID
		old := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		old.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, ID: "%1", Cwd: repo}, key, "ssh", false, now)
		if _, err := mux.RememberLocations(old); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, Dirs: []string{repo}}}}}}
		cfg := testRestoreConfig(t)
		svc := New(Options{Mux: rm, LoadConfig: func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     func(context.Context, config.Host) (wire.Report, error) { return report, nil },
		})
		plan, err := svc.PlanRestore(t.Context(), RestoreOptions{StaggerMS: -1})
		if err != nil || len(plan.Restorable) != 0 || !slices.ContainsFunc(plan.Skipped, func(skip RestoreSkipped) bool {
			return skip.SessionID == key && strings.Contains(skip.Reason, "journal")
		}) {
			t.Fatalf("expected journal veto, got %+v %v", plan, err)
		}
	})

	t.Run("missing-and-claude-subagent-rejected", func(t *testing.T) {
		scope := "tmux:/tmp/rem-val-1.sock"
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/missing-1", "ssh", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "devbox/claude-sub", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		cfg := testRestoreConfig(t)
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Hostname:      h.Name,
					Sessions: []wire.Session{
						{Details: session.Details{ID: "claude-sub", Harness: "claude", Subagent: true, Parent: "root-1"}},
					},
				}, nil
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1, IncludeSubagents: BoolPtr(true)})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected missing remote session and Claude subagent excluded, got %+v", plan.Restorable)
		}
	})

	t.Run("repoint-clears-aliases-and-relay-does-not-authorize-ssh", func(t *testing.T) {
		scope := "tmux:/tmp/rem-val-2.sock"
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/rem-9", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		cfg := testRestoreConfig(t)
		cfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh host-b", Shell: "posix"}}
		sshFetched := false
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				sshFetched = true
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "rem-9", Harness: "codex"}}}}, nil
			},
		})
		svc.peers.entries["devbox"] = &peerSnapshot{
			status:        "online",
			ownerKind:     "ssh",
			ownerTarget:   sshTargetKey(config.Host{Name: "devbox", Transport: "ssh host-a", Shell: "posix"}),
			launchAliases: map[string]launchAlias{"launch-1": {realID: "old-real", expiresAt: time.Now().Add(time.Hour)}},
		}
		if _, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1}); err != nil {
			t.Fatal(err)
		}
		if !sshFetched {
			t.Fatal("expected repointed SSH host to fetch host-b")
		}
		if len(svc.peers.entries["devbox"].launchAliases) != 0 {
			t.Fatalf("expected repointed SSH host to clear stale launchAliases, got %+v", svc.peers.entries["devbox"].launchAliases)
		}

		sshFetched = false
		svc.peers.entries["devbox"] = &peerSnapshot{
			status:    "online",
			ownerKind: "relay",
			sessions:  []session.Session{{Host: "devbox", Details: session.Details{ID: "rem-9", Harness: "codex"}}},
		}
		if _, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1}); err != nil {
			t.Fatal(err)
		}
		if !sshFetched {
			t.Fatal("expected relay snapshot NOT to authorize SSH restore without fetching SSH host")
		}
	})

	t.Run("recorded-endpoint-change-and-midbatch-repoint", func(t *testing.T) {
		scope := "tmux:/tmp/rem-val-3.sock"
		hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/b kubectl exec -it pod --", RawArgv: true}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Endpoint: mux.RemoteEndpointTag(hostA)}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		cfg := testRestoreConfig(t)
		cfg.Hosts = []config.Host{hostB}
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected recorded cluster-A endpoint rejected when KUBECONFIG changed to B, got %+v", plan.Restorable)
		}

		scope2 := "tmux:/tmp/rem-val-4.sock"
		oldInv2 := mux.Inventory{Scope: scope2, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv2.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/first-1", "ssh", false, now)
		oldInv2.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "devbox/second-2", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv2); err != nil {
			t.Fatal(err)
		}
		curCfg := testRestoreConfig(t)
		curCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh host-a", Shell: "posix"}}
		rm2 := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope2, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		rm2.onRestoreWindow = func(_ mux.Location, req mux.AgentPlacement, _ bool) error {
			if req.Agent == "devbox/first-1" {
				curCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh host-b", Shell: "posix"}}
			}
			return nil
		}
		svc2 := New(Options{
			LoadConfig:    func() (config.Config, error) { return curCfg, nil },
			Mux:           rm2,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		res2, err := svc2.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if res2.Restored != 1 || res2.Failed != 1 {
			t.Fatalf("expected mid-batch host repoint to fail second-2, got %+v", res2)
		}
	})

	t.Run("archived-scrollback-and-unselected-peer-skipped", func(t *testing.T) {
		scope := "tmux:/tmp/rem-val-5.sock"
		oldLegacy := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dev"}
		oldRem := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "other", WindowID: "@3", Window: "rem"}
		oldInv := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				oldLegacy.Key(): {
					Location:    oldLegacy,
					WindowIndex: 1,
					LastSeen:    now,
					Dirs:        []string{repo},
					Agents:      []string{"019bb000-0000-7000-8000-000000000001"},
					Latest:      []string{"019bb000-0000-7000-8000-000000000001"},
				},
			},
		}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldRem, WindowIndex: 1, PaneIndex: 0, ID: "%3", Cwd: repo}, "devbox/rem-9", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		newDev := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   newDev,
					Windows:  map[string]mux.LocationRecord{newDev.Key(): {Location: newDev, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: newDev, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 8001, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "$ claude --resume 019bb000-0000-7000-8000-000000000002\n",
			},
		}
		cfg := testRestoreConfig(t)
		sessions := []session.Session{
			{Details: session.Details{ID: "019bb000-0000-7000-8000-000000000001", Harness: "claude", Dir: repo, Title: "Older"}},
			{Details: session.Details{ID: "019bb000-0000-7000-8000-000000000002", Harness: "claude", Dir: repo, Title: "Archived", Archived: true}},
		}
		peerCalled := false
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return sessions },
			FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				peerCalled = true
				return wire.Report{}, errors.New("should not be called for local scope")
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1, Scope: "session", SessionName: "work"})
		if err != nil {
			t.Fatal(err)
		}
		if peerCalled {
			t.Fatal("expected unselected out-of-scope peer NOT to be refreshed")
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected archived exact scrollback ID not to fall through to legacy Latest, got %+v", plan.Restorable)
		}
	})
}

func TestUpdateMetaSupportsLiveNativePaneArchiveAndUnarchive(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{Instance: "herdr-app", SessionID: "s1", Session: "AgentSwitch", WindowID: "t76", Window: "ax:ax·pi"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope: "herdr-app:default",
			Windows: map[string]mux.LocationRecord{
				loc.Key(): {Location: loc},
			},
			Panes: []mux.Pane{
				{Location: loc, ID: "t76", Window: "t76", Locator: "herdr-app:t76", Agent: "pi", Cwd: t.TempDir()},
			},
		},
	}
	cfg := config.Default()
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	snap, err := svc.Snapshot(context.Background(), ListOptions{IncludeArchived: true})
	if err != nil || len(snap.Sessions) != 1 {
		t.Fatalf("Snapshot = %+v, err=%v", snap.Sessions, err)
	}
	nativeID := snap.Sessions[0].ID
	if !strings.HasPrefix(nativeID, "pane-") {
		t.Fatalf("expected native pane ID, got %q", nativeID)
	}
	tr, fl := true, false
	if err := svc.UpdateMeta(context.Background(), nativeID, MetaPatch{Archived: &tr}); err != nil {
		t.Fatalf("UpdateMeta archive native pane: %v", err)
	}
	snapActive, err := svc.Snapshot(context.Background(), ListOptions{IncludeArchived: false})
	if err != nil || len(snapActive.Sessions) != 0 {
		t.Fatalf("expected archived native pane hidden from active Snapshot, got %+v err=%v", snapActive.Sessions, err)
	}
	fm.inv.Panes = nil
	if err := svc.UpdateMeta(context.Background(), nativeID, MetaPatch{Archived: &fl}); err != nil {
		t.Fatalf("UpdateMeta unarchive closed native pane: %v", err)
	}
}

func TestRestoreRound3EdgeCases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	now := time.Date(2026, 12, 16, 23, 0, 0, 0, time.UTC)

	t.Run("confirming-second-remote-preserves-fallback-pane", func(t *testing.T) {
		scope := "tmux:/tmp/r3-confirm-pane.sock"
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/first-1", "ssh", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "devbox/second-2", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		newW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "rem"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   newW,
					Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: newW, WindowIndex: 1, PaneIndex: 2, ID: "%10", Window: "@10", Locator: "work:1.2", Cmd: "zsh", Cwd: repo, PID: 100, Dead: true},
						{Location: newW, WindowIndex: 1, PaneIndex: 3, ID: "%11", Window: "@10", Locator: "work:1.3", Cmd: "zsh", Cwd: repo, PID: 101, Dead: true},
					},
				},
			},
		}
		cfg := testRestoreConfig(t)
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil || len(plan.Restorable) != 2 {
			t.Fatalf("PlanRestore = %+v, err=%v", plan, err)
		}
		var second RestoreEntry
		for _, e := range plan.Restorable {
			if e.SessionID == "devbox/second-2" {
				second = e
			}
		}
		if second.PaneID != "%11" {
			t.Fatalf("expected second-2 planned at %%11, got %+v", second)
		}
		res, err := svc.Restore(context.Background(), RestoreOptions{
			StaggerMS: -1,
			Confirmed: []RestoreConfirmation{{
				SessionID:      second.SessionID,
				Action:         second.Action,
				Target:         second.Target,
				PaneID:         second.PaneID,
				PaneIndex:      second.PaneIndex,
				Yolo:           second.Yolo,
				Subagent:       second.Subagent,
				PriorInstance:  second.PriorInstance,
				RemoteEndpoint: second.RemoteEndpoint,
			}},
		})
		if err != nil || res.Restored != 1 || len(rm.paneCalls) != 1 || rm.paneCalls[0].paneID != "%11" {
			t.Fatalf("expected confirmed second-2 restored into %%11, res=%+v calls=%+v err=%v", res, rm.paneCalls, err)
		}
	})

	t.Run("expired-ssh-cache-and-remote-alias-subagent", func(t *testing.T) {
		scope := "tmux:/tmp/r3-expired-alias.sock"
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "devbox/rem-9", "ssh", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "devbox/alias-sub-1", "ssh", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 2, ID: "%3", Cwd: repo}, "devbox/alias-sub-2", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		cfg := testRestoreConfig(t)
		refreshed := false
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				refreshed = true
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Hostname:      h.Name,
					Sessions: []wire.Session{
						{Details: session.Details{ID: "rem-9", Harness: "codex", Archived: true}},
						{Details: session.Details{ID: "alias-sub-1", Harness: "work-claude", Subagent: true, Parent: "root"}, Format: "claude"},
						{Details: session.Details{ID: "alias-sub-2", Harness: "unknown-peer-alias", Subagent: true, Parent: "root"}},
					},
				}, nil
			},
		})
		svc.peers.entries["devbox"] = &peerSnapshot{
			status:      "online",
			ownerKind:   "ssh",
			ownerTarget: sshTargetKey(cfg.Hosts[0]),
			lastFetched: time.Now().Add(-time.Hour),
			nextRefresh: time.Now().Add(-59 * time.Minute),
			sessions:    []session.Session{{Host: "devbox", Details: session.Details{ID: "rem-9", Harness: "codex"}}},
		}
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1, IncludeSubagents: BoolPtr(true)})
		if err != nil {
			t.Fatal(err)
		}
		if !refreshed || len(plan.Restorable) != 0 {
			t.Fatalf("expected expired cache refreshed and archived/alias subagents rejected, refreshed=%v restorable=%+v", refreshed, plan.Restorable)
		}
	})

	t.Run("midbatch-local-archive-and-seencurrent-scrollback", func(t *testing.T) {
		scope := "tmux:/tmp/r3-local-midarch.sock"
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "local-1", "claude", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: repo}, "local-2", "claude", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: mux.Inventory{Scope: scope, Complete: true, Origin: curW, Windows: map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}}}}}
		archivedSecond := false
		rm.onRestoreWindow = func(_ mux.Location, req mux.AgentPlacement, _ bool) error {
			if req.Agent == "local-1" {
				archivedSecond = true
			}
			return nil
		}
		cfg := testRestoreConfig(t)
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "local-1", Harness: "claude", Dir: repo}},
					{Details: session.Details{ID: "local-2", Harness: "claude", Dir: repo, Archived: archivedSecond}},
				}
			},
		})
		res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if res.Restored != 1 || res.Failed != 1 {
			t.Fatalf("expected mid-batch archived local-2 to abort, got %+v", res)
		}

		scope2 := "tmux:/tmp/r3-seen-scrollback.sock"
		oldLegacy := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "code"}
		curCode := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "code"}
		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope2,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				oldLegacy.Key(): {Location: oldLegacy, WindowIndex: 1, LastSeen: now, Dirs: []string{repo}, Agents: []string{"019cc000-0000-7000-8000-000000000001"}, Latest: []string{"019cc000-0000-7000-8000-000000000001"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope2,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				curCode.Key(): {Location: curCode, WindowIndex: 1, LastSeen: now.Add(time.Minute), Dirs: []string{repo}, Agents: []string{"019cc000-0000-7000-8000-000000000002"}, Latest: []string{"019cc000-0000-7000-8000-000000000002"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		rm2 := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope2,
					Complete: true,
					Origin:   curCode,
					Windows:  map[string]mux.LocationRecord{curCode.Key(): {Location: curCode, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curCode, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9001, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{"%10": "$ claude --resume 019cc000-0000-7000-8000-000000000002\n"},
		}
		svc2 := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm2,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "019cc000-0000-7000-8000-000000000001", Harness: "claude", Dir: repo}},
					{Details: session.Details{ID: "019cc000-0000-7000-8000-000000000002", Harness: "claude", Dir: repo, Archived: true}},
				}
			},
		})
		plan2, err := svc2.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan2.Restorable) != 0 {
			t.Fatalf("expected archived+seenCurrent exact scrollback ID not to fall through to legacy Latest, got %+v", plan2.Restorable)
		}
	})
}

func TestRestoreRoundFourHardening(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	now := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
	cfg := testRestoreConfig(t)

	t.Run("partial-confirm-inferred-preserves-tier1-reservation-and-offline-sibling", func(t *testing.T) {
		scope := "tmux:/tmp/r4-partial-local.sock"
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "019dd000-0000-7000-8000-000000000001", "claude", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 1001, Dead: true},
						{Location: curW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@10", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 1002, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "$ claude --resume 019dd000-0000-7000-8000-000000000002\n",
				"%11": "$ claude --resume 019dd000-0000-7000-8000-000000000002\n",
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "019dd000-0000-7000-8000-000000000001", Harness: "claude", Dir: repo}},
					{Details: session.Details{ID: "019dd000-0000-7000-8000-000000000002", Harness: "claude", Dir: repo}},
				}
			},
		})
		preview, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		var confB []RestoreConfirmation
		for _, e := range preview.Restorable {
			if e.SessionID == "019dd000-0000-7000-8000-000000000002" {
				if e.PaneID != "%11" {
					t.Fatalf("expected inferred B at %%11 in preview, got %+v", e)
				}
				confB = append(confB, RestoreConfirmation{
					SessionID:     e.SessionID,
					Action:        e.Action,
					Target:        e.Target,
					PaneID:        e.PaneID,
					PaneIndex:     e.PaneIndex,
					Yolo:          e.Yolo,
					Subagent:      e.Subagent,
					PriorInstance: e.PriorInstance,
				})
			}
		}
		if len(confB) != 1 {
			t.Fatalf("expected B in preview, got %+v", preview.Restorable)
		}
		res, err := svc.Restore(context.Background(), RestoreOptions{
			StaggerMS:  -1,
			SessionIDs: []string{"019dd000-0000-7000-8000-000000000002"},
			Confirmed:  confB,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Restored != 1 || len(rm.paneCalls) != 1 || rm.paneCalls[0].paneID != "%11" {
			t.Fatalf("expected confirmed B restored into %%11, got res=%+v calls=%+v", res, rm.paneCalls)
		}

		scopeRem := "tmux:/tmp/r4-partial-remote.sock"
		remCfg := testRestoreConfig(t)
		remCfg.Hosts = []config.Host{
			{Name: "hosta", Transport: "ssh host-a", Shell: "posix"},
			{Name: "hostb", Transport: "ssh host-b", Shell: "posix"},
		}
		oldRem := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
		curRem := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "rem"}
		oldRemInv := mux.Inventory{Scope: scopeRem, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldRemInv.RecordPaneBinding(mux.Pane{Location: oldRem, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "hosta/sess-1", "ssh", false, now)
		oldRemInv.RecordPaneBinding(mux.Pane{Location: oldRem, WindowIndex: 1, PaneIndex: 2, ID: "%2", Cwd: repo}, "hostb/sess-2", "ssh", false, now)
		if _, err := mux.RememberLocations(oldRemInv); err != nil {
			t.Fatal(err)
		}
		rmRem := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scopeRem,
					Complete: true,
					Origin:   curRem,
					Windows:  map[string]mux.LocationRecord{curRem.Key(): {Location: curRem, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curRem, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 2001, Dead: true},
						{Location: curRem, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@10", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 2002, Dead: true},
					},
				},
			},
		}
		var hostAOffline atomic.Bool
		var hostAExecCalls atomic.Int32
		svcRem := New(Options{
			LoadConfig:    func() (config.Config, error) { return remCfg, nil },
			Mux:           rmRem,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				if h.Name == "hosta" {
					if hostAOffline.Load() {
						hostAExecCalls.Add(1)
						return wire.Report{}, errors.New("hosta offline")
					}
					return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: "hosta", Sessions: []wire.Session{{Details: session.Details{ID: "sess-1", Harness: "codex"}}}}, nil
				}
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: "hostb", Sessions: []wire.Session{{Details: session.Details{ID: "sess-2", Harness: "codex"}}}}, nil
			},
		})
		remPreview, err := svcRem.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		var confRem []RestoreConfirmation
		for _, e := range remPreview.Restorable {
			if e.SessionID == "hostb/sess-2" {
				if e.PaneID != "%11" {
					t.Fatalf("expected hostb/sess-2 at %%11 in preview, got %+v", e)
				}
				confRem = append(confRem, RestoreConfirmation{
					SessionID:      e.SessionID,
					Action:         e.Action,
					Target:         e.Target,
					PaneID:         e.PaneID,
					PaneIndex:      e.PaneIndex,
					Yolo:           e.Yolo,
					Subagent:       e.Subagent,
					PriorInstance:  e.PriorInstance,
					RemoteEndpoint: e.RemoteEndpoint,
				})
			}
		}
		hostAOffline.Store(true)
		svcRem.peers.mu.Lock()
		delete(svcRem.peers.entries, "hosta")
		svcRem.peers.mu.Unlock()
		resRem, err := svcRem.Restore(context.Background(), RestoreOptions{
			StaggerMS:  -1,
			SessionIDs: []string{"hostb/sess-2"},
			Confirmed:  confRem,
		})
		if err != nil {
			t.Fatal(err)
		}
		if resRem.Restored != 1 || len(rmRem.paneCalls) != 1 || rmRem.paneCalls[0].paneID != "%11" || hostAExecCalls.Load() != 0 {
			t.Fatalf("expected hostb/sess-2 restored into %%11 without fetching offline hosta, res=%+v calls=%+v hostAFetches=%d", resRem, rmRem.paneCalls, hostAExecCalls.Load())
		}
	})

	t.Run("unique-codex-footer-seen-current-stops-legacy-fallback", func(t *testing.T) {
		scope := "tmux:/tmp/r4-codex-seen.sock"
		oldLegacy := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "codex"}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "codex"}
		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				oldLegacy.Key(): {Location: oldLegacy, WindowIndex: 1, LastSeen: now, Dirs: []string{repo}, Agents: []string{"codex-older"}, Latest: []string{"codex-older"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				curW.Key(): {Location: curW, WindowIndex: 1, LastSeen: now.Add(time.Minute), Dirs: []string{repo}, Agents: []string{"codex-seen"}, Latest: []string{"codex-seen"}},
			},
		}); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 3001, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "──────────────────────\ngpt-5.4 high · " + repo + " · Unique Seen Thread\nuser@host % ",
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "codex-older", Harness: "codex", Dir: repo, Title: "Older Thread"}},
					{Details: session.Details{ID: "codex-seen", Harness: "codex", Dir: repo, Title: "Unique Seen Thread"}},
				}
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected seenCurrent unique Codex footer not to fall back to older legacy session, got %+v", plan.Restorable)
		}
	})

	t.Run("concurrent-ssh-refresh-monotonic-and-zero-timestamp-stub-rejected", func(t *testing.T) {
		remCfg := testRestoreConfig(t)
		remCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}}
		call1Started := make(chan struct{})
		releaseCall1 := make(chan struct{})
		var calls atomic.Int32
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return remCfg, nil },
			Mux:           &fakeMux{active: true},
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				n := calls.Add(1)
				if n == 1 {
					close(call1Started)
					<-releaseCall1
					return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "rem-9", Harness: "codex", Archived: false}}}}, nil
				}
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "rem-9", Harness: "codex", Archived: true}}}}, nil
			},
		})
		svc.peers.entries["devbox"] = &peerSnapshot{
			status:      "online",
			ownerKind:   "ssh",
			ownerTarget: sshTargetKey(remCfg.Hosts[0]),
			lastFetched: time.Now().Add(-time.Hour),
			nextRefresh: time.Now().Add(-59 * time.Minute),
		}
		hostByName := map[string]config.Host{"devbox": remCfg.Hosts[0]}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", true)
		}()
		<-call1Started
		ss2, ok2 := svc.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", true)
		if !ok2 || len(ss2) != 1 || !ss2[0].Archived {
			t.Fatalf("expected caller 2 to observe archived report, got ok=%v ss=%+v", ok2, ss2)
		}
		close(releaseCall1)
		wg.Wait()
		svc.peers.mu.Lock()
		finalSessions := slices.Clone(svc.peers.entries["devbox"].sessions)
		svc.peers.mu.Unlock()
		if len(finalSessions) != 1 || !finalSessions[0].Archived {
			t.Fatalf("older SSH refresh rolled back archived decision: %+v", finalSessions)
		}

		stubFetched := false
		svcStub := New(Options{
			LoadConfig:    func() (config.Config, error) { return remCfg, nil },
			Mux:           &fakeMux{active: true},
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				stubFetched = true
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "rem-9", Harness: "codex"}}}}, nil
			},
		})
		svcStub.peers.entries["devbox"] = &peerSnapshot{
			status:      "online",
			ownerKind:   "ssh",
			ownerTarget: sshTargetKey(remCfg.Hosts[0]),
		}
		ssStub, okStub := svcStub.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", true)
		if !stubFetched || !okStub || len(ssStub) != 1 {
			t.Fatalf("expected alias-only zero-timestamp cache entry to trigger fetch, fetched=%v ok=%v ss=%+v", stubFetched, okStub, ssStub)
		}
	})

	t.Run("legacy-peer-shared-alias-fails-closed-for-subagent", func(t *testing.T) {
		aliasCfg := testRestoreConfig(t)
		aliasCfg.Harnesses = append(aliasCfg.Harnesses, config.Harness{Name: "work", Format: "codex"})
		harnessByName := map[string]config.Harness{"work": {Name: "work", Format: "codex"}}
		remSub := session.Session{
			Host:    "devbox",
			Details: session.Details{ID: "sub-1", Harness: "work", Subagent: true},
		}
		if err := remoteSessionResumeSupported(aliasCfg, harnessByName, remSub); err == nil {
			t.Fatal("expected legacy remote subagent with custom alias and omitted Format to fail closed even when alias exists locally as codex")
		}
		localSub := session.Session{
			Details: session.Details{ID: "sub-local", Harness: "work", Subagent: true},
		}
		if err := remoteSessionResumeSupported(aliasCfg, harnessByName, localSub); err != nil {
			t.Fatalf("expected local subagent with local codex alias to remain supported: %v", err)
		}
	})

	t.Run("first-local-entry-archived-during-inventory-aborts", func(t *testing.T) {
		scope := "tmux:/tmp/r4-first-local.sock"
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		curShell := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "local-first", "claude", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		var invCount atomic.Int32
		var archived atomic.Bool
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curShell,
					Windows:  map[string]mux.LocationRecord{curShell.Key(): {Location: curShell, WindowIndex: 9, Dirs: []string{repo}}},
				},
			},
		}
		rm.onInventory = func() (mux.Inventory, error) {
			if invCount.Add(1) == 2 {
				archived.Store(true)
			}
			return rm.fakeMux.Inventory()
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "local-first", Harness: "claude", Dir: repo, Archived: archived.Load()}},
				}
			},
		})
		res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if res.Restored != 0 || res.Failed != 1 || len(rm.winCalls) != 0 {
			t.Fatalf("expected first local entry archived during execution inventory to abort, res=%+v wins=%d", res, len(rm.winCalls))
		}
	})

	t.Run("confirmed-split-preserved-when-remote-sibling-unchecked", func(t *testing.T) {
		scope := "tmux:/tmp/r5-split-preserve.sock"
		splitCfg := testRestoreConfig(t)
		splitCfg.Hosts = []config.Host{{Name: "hosta", Transport: "ssh host-a", Shell: "posix"}}
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 2, ID: "%1", Cwd: repo}, "hosta/sess-1", "ssh", false, now)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 3, ID: "%2", Cwd: repo}, "local-split", "claude", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 4001, Dead: true},
					},
				},
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return splitCfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "local-split", Harness: "claude", Dir: repo}}}
			},
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "sess-1", Harness: "codex"}}}}, nil
			},
		})
		preview, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		var confSplit []RestoreConfirmation
		for _, e := range preview.Restorable {
			if e.SessionID == "local-split" {
				if e.Action != RestoreSplitTarget {
					t.Fatalf("expected local-split offered as split_target in preview, got %+v", e)
				}
				confSplit = append(confSplit, RestoreConfirmation{
					SessionID:     e.SessionID,
					Action:        e.Action,
					Target:        e.Target,
					PaneID:        e.PaneID,
					PaneIndex:     e.PaneIndex,
					Yolo:          e.Yolo,
					Subagent:      e.Subagent,
					PriorInstance: e.PriorInstance,
				})
			}
		}
		if len(confSplit) != 1 {
			t.Fatalf("expected local-split in preview, got %+v", preview.Restorable)
		}
		res, err := svc.Restore(context.Background(), RestoreOptions{
			StaggerMS:  -1,
			SessionIDs: []string{"local-split"},
			Confirmed:  confSplit,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Restored != 1 || len(rm.placeCalls) != 1 || len(rm.paneCalls) != 0 {
			t.Fatalf("expected confirmed local-split restored as split_target, res=%+v splits=%d panes=%d", res, len(rm.placeCalls), len(rm.paneCalls))
		}
	})

	t.Run("newer-codex-footer-overrides-older-resume-command", func(t *testing.T) {
		scope := "tmux:/tmp/r5-scrollback-order.sock"
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "codex"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 5001, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "$ codex resume 019ee000-0000-7000-8000-000000000001\nold output\n──────────────────────\ngpt-5.4 high · " + repo + " · Archived Newer Thread\nuser@host % ",
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "019ee000-0000-7000-8000-000000000001", Harness: "codex", Dir: repo, Title: "Older Thread"}},
					{Details: session.Details{ID: "019ee000-0000-7000-8000-000000000002", Harness: "codex", Dir: repo, Title: "Archived Newer Thread", Archived: true}},
				}
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected newer archived Codex footer to override older codex resume A, got %+v", plan.Restorable)
		}
	})

	t.Run("older-ssh-success-cannot-override-newer-failed-refresh", func(t *testing.T) {
		remCfg := testRestoreConfig(t)
		remCfg.Hosts = []config.Host{{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}}
		call1Started := make(chan struct{})
		releaseCall1 := make(chan struct{})
		var calls atomic.Int32
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return remCfg, nil },
			Mux:           &fakeMux{active: true},
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				n := calls.Add(1)
				if n == 1 {
					close(call1Started)
					<-releaseCall1
					return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "rem-9", Harness: "codex"}}}}, nil
				}
				return wire.Report{}, errors.New("ssh offline")
			},
		})
		svc.peers.entries["devbox"] = &peerSnapshot{
			status:      "online",
			ownerKind:   "ssh",
			ownerTarget: sshTargetKey(remCfg.Hosts[0]),
			lastFetched: time.Now().Add(-time.Hour),
			nextRefresh: time.Now().Add(-59 * time.Minute),
		}
		hostByName := map[string]config.Host{"devbox": remCfg.Hosts[0]}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			svc.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", true)
		}()
		<-call1Started
		if _, ok2 := svc.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", true); ok2 {
			t.Fatal("expected newer failing SSH refresh to return unverified")
		}
		close(releaseCall1)
		wg.Wait()
		if _, okCached := svc.ensureRemotePeerHostForRestore(context.Background(), remCfg, hostByName, "devbox", false); okCached {
			t.Fatal("older SSH success overrode newer failed refresh")
		}
	})

	t.Run("confirmed-inferred-split-preserved-when-remote-sibling-frees-dead-pane", func(t *testing.T) {
		scope := "tmux:/tmp/r6-inferred-split.sock"
		remCfg := testRestoreConfig(t)
		remCfg.Hosts = []config.Host{{Name: "hosta", Transport: "ssh host-a", Shell: "posix"}}
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 2, ID: "%1", Cwd: repo}, "hosta/sess-1", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 6001, Dead: true},
					},
					Panes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@10", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 6002},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "$ claude --resume 019ff000-0000-7000-8000-000000000002\n",
				"%11": "$ claude --resume 019ff000-0000-7000-8000-000000000002\n",
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return remCfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "019ff000-0000-7000-8000-000000000002", Harness: "claude", Dir: repo}}}
			},
			FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
				return wire.Report{SchemaVersion: wire.SchemaVersion, Hostname: h.Name, Sessions: []wire.Session{{Details: session.Details{ID: "sess-1", Harness: "codex"}}}}, nil
			},
		})
		preview, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		var confB []RestoreConfirmation
		for _, e := range preview.Restorable {
			if e.SessionID == "019ff000-0000-7000-8000-000000000002" {
				if e.Action != RestoreSplitTarget {
					t.Fatalf("expected inferred B offered as split_target in preview, got %+v", e)
				}
				confB = append(confB, RestoreConfirmation{
					SessionID:     e.SessionID,
					Action:        e.Action,
					Target:        e.Target,
					PaneID:        e.PaneID,
					PaneIndex:     e.PaneIndex,
					Yolo:          e.Yolo,
					Subagent:      e.Subagent,
					PriorInstance: e.PriorInstance,
				})
			}
		}
		res, err := svc.Restore(context.Background(), RestoreOptions{
			StaggerMS:  -1,
			SessionIDs: []string{"019ff000-0000-7000-8000-000000000002"},
			Confirmed:  confB,
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Restored != 1 || len(rm.placeCalls) != 1 || len(rm.paneCalls) != 0 {
			t.Fatalf("expected confirmed inferred split restored without dead-pane hijack, res=%+v splits=%d panes=%d", res, len(rm.placeCalls), len(rm.paneCalls))
		}
	})

	t.Run("newer-unindexed-codex-footer-stops-older-footer-restore", func(t *testing.T) {
		scope := "tmux:/tmp/r6-unindexed-codex-footer.sock"
		curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@10", Window: "codex"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@10", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 7001, Dead: true},
					},
				},
			},
			scrollbacks: map[string]string{
				"%10": "gpt-5.4 high · " + repo + " · Older Indexed Thread\nmore text\ngpt-5.4 high · " + repo + " · Brand New Unindexed Thread\nuser@host % ",
			},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "codex-older", Harness: "codex", Dir: repo, Title: "Older Indexed Thread"}},
				}
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(plan.Restorable) != 0 {
			t.Fatalf("expected newer unindexed Codex footer to stop restore of older thread, got %+v", plan.Restorable)
		}

		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Older Indexed Thread\nmore text\n019ff999-1111-7222-8333-444444444444 · gpt-5.4 high\nuser@host % "
		planUUID, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planUUID.Restorable) != 0 {
			t.Fatalf("expected newer unindexed UUID-only Codex footer to stop restore of older thread, got %+v", planUUID.Restorable)
		}

		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Older Indexed Thread\nmore text\n019ff999-1111-7222-8333-444444444444 · gpt-5.4\nuser@host % "
		planNoEffort, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planNoEffort.Restorable) != 0 {
			t.Fatalf("expected newer unindexed UUID+model footer without effort to stop restore of older thread, got %+v", planNoEffort.Restorable)
		}

		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Older Indexed Thread\nmore text\ngpt-5.4 · 019ff999-1111-7222-8333-444444444444\nuser@host % "
		planTrailing, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planTrailing.Restorable) != 0 {
			t.Fatalf("expected newer unindexed trailing UUID footer without effort to stop restore of older thread, got %+v", planTrailing.Restorable)
		}

		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Older Indexed Thread\n────────────────────\n019ff999-1111-7222-8333-444444444444\n? for shortcuts\nuser@host % "
		planBare, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planBare.Restorable) != 0 {
			t.Fatalf("expected bare thread-id footer to stop restore of older thread, got %+v", planBare.Restorable)
		}

		indexedUUID := "019ee111-2222-7333-8444-555555555555"
		svcProse := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: indexedUUID, Harness: "codex", Dir: repo, Title: "Indexed UUID"}},
				}
			},
		})
		rm.scrollbacks["%10"] = "Related session · " + indexedUUID + "\nuser@host % "
		planProse, err := svcProse.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planProse.Restorable) != 0 {
			t.Fatalf("expected ordinary prose Related session · UUID not to restore session, got %+v", planProse.Restorable)
		}

		rm.scrollbacks["%10"] = "Related session · " + indexedUUID + " used gpt-5.4\nuser@host % "
		planProseModel, err := svcProse.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planProseModel.Restorable) != 0 {
			t.Fatalf("expected prose Related session · UUID used gpt-5.4 not to restore session, got %+v", planProseModel.Restorable)
		}

		otherDir := t.TempDir()
		olderID := "019aa111-2222-7333-8444-555555555555"
		newerOtherDirID := "019bb111-2222-7333-8444-555555555555"
		svcOtherDir := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: olderID, Harness: "codex", Dir: repo, Title: "Older Repo Thread"}},
					{Details: session.Details{ID: newerOtherDirID, Harness: "codex", Dir: otherDir, Title: "Newer Other Dir Thread"}},
				}
			},
		})
		rm.scrollbacks["%10"] = olderID + " · gpt-5.4 high\n────────────────────\n" + newerOtherDirID + "\n? for shortcuts\nuser@host % "
		planOtherDir, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planOtherDir.Restorable) != 0 {
			t.Fatalf("expected recognized newer bare-UUID footer with mismatched dir to stop restore of older thread, got %+v", planOtherDir.Restorable)
		}

		rm.scrollbacks["%10"] = "› Compare runs · " + olderID + " · gpt-5.4\nuser@host % "
		planComposer, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planComposer.Restorable) != 0 {
			t.Fatalf("expected composer line with UUID and model not to restore session, got %+v", planComposer.Restorable)
		}

		rm.scrollbacks["%10"] = olderID + " · gpt-5.4 high\n────────────────────\n" + newerOtherDirID + " · ~/Client  Files\nuser@host % "
		planDoubleSpace, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planDoubleSpace.Restorable) != 0 {
			t.Fatalf("expected genuine newer footer with double-spaced path to stop fallback to older thread, got %+v", planDoubleSpace.Restorable)
		}

		rm.scrollbacks["%10"] = "› Please do not resume " + olderID + "\nuser@host % "
		planComposerResume, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planComposerResume.Restorable) != 0 {
			t.Fatalf("expected composer text with resume UUID not to restore session, got %+v", planComposerResume.Restorable)
		}

		rm.scrollbacks["%10"] = repo + " $ echo related run · " + olderID + "\nuser@host % "
		planShellPrompt, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planShellPrompt.Restorable) != 0 {
			t.Fatalf("expected shell prompt line with path and UUID not to restore session, got %+v", planShellPrompt.Restorable)
		}

		revShort := "019cc111-2222-7333-8444-555555555555"
		revDouble := "019cc222-2222-7333-8444-555555555555"
		svcTitles := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: revShort, Harness: "codex", Dir: repo, Title: "Review"}},
					{Details: session.Details{ID: revDouble, Harness: "codex", Dir: repo, Title: "Review  API"}},
				}
			},
		})
		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Review  API\nuser@host % "
		planTitleSpace, err := svcTitles.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planTitleSpace.Restorable) != 1 || planTitleSpace.Restorable[0].SessionID != revDouble {
			t.Fatalf("expected double-spaced title footer to match Review  API (%s), got %+v", revDouble, planTitleSpace.Restorable)
		}

		revWarn := "019cc333-2222-7333-8444-555555555555"
		svcWarn := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: revShort, Harness: "codex", Dir: repo, Title: "Review"}},
					{Details: session.Details{ID: revWarn, Harness: "codex", Dir: repo, Title: "Review  warning handling"}},
				}
			},
		})
		rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Review  warning handling\nuser@host % "
		planWarnTitle, err := svcWarn.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planWarnTitle.Restorable) != 1 || planWarnTitle.Restorable[0].SessionID != revWarn {
			t.Fatalf("expected Review  warning handling not to be cut to Review, got %+v", planWarnTitle.Restorable)
		}

		rm.scrollbacks["%10"] = "$ echo codex resume " + olderID + "\nuser@host % "
		planEcho, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planEcho.Restorable) != 0 {
			t.Fatalf("expected echo codex resume not to restore session, got %+v", planEcho.Restorable)
		}

		rm.scrollbacks["%10"] = "$ /usr/local/bin/codex resume " + olderID + "\nuser@host % "
		planAbsCmd, err := svcOtherDir.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planAbsCmd.Restorable) != 1 || planAbsCmd.Restorable[0].SessionID != olderID {
			t.Fatalf("expected /usr/local/bin/codex resume to restore %s, got %+v", olderID, planAbsCmd.Restorable)
		}

		rdDir := filepath.Join(t.TempDir(), "R&D")
		if err := os.MkdirAll(rdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		rm.inv.Windows[curW.Key()] = mux.LocationRecord{Location: curW, WindowIndex: 1, Dirs: []string{rdDir}}
		rm.inv.DeadPanes[0].Cwd = rdDir
		svcRD := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: olderID, Harness: "codex", Dir: rdDir, Title: "Older R&D"}},
				}
			},
		})
		rm.scrollbacks["%10"] = "gpt-5.4 high · " + rdDir + " · Older R&D\nmore text\ngpt-5.4 high · " + rdDir + " · New unindexed thread\nuser@host % "
		planRD, err := svcRD.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planRD.Restorable) != 0 {
			t.Fatalf("expected valid directory name R&D on newest unindexed footer to stop restore of older thread, got %+v", planRD.Restorable)
		}
	})

	t.Run("duplicate-saved-panes-for-same-session-do-not-strand-other-session", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		scope := "tmux:/tmp/dup-saved-panes-unmatched.sock"
		oldW := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
		curW := mux.Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
		t1 := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
		oldInv := mux.Inventory{Scope: scope, Complete: false, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 5, ID: "%1", Cwd: repo}, "sess-a", "claude", false, t1)
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 6, ID: "%2", Cwd: repo}, "sess-a", "claude", false, t1.Add(time.Second))
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 7, ID: "%3", Cwd: repo}, "sess-b", "claude", false, t1.Add(2*time.Second))
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Origin:   curW,
					Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{
						{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 8001, Dead: true},
						{Location: curW, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@1", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 8002, Dead: true},
					},
				},
			},
		}
		cfg := config.Default()
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "sess-a", Harness: "claude", Dir: repo, Title: "Session A"}},
					{Details: session.Details{ID: "sess-b", Harness: "claude", Dir: repo, Title: "Session B"}},
				}
			},
		})
		createMissing := false
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{CreateMissing: &createMissing, StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		gotIDs := map[string]int{}
		for _, e := range plan.Restorable {
			gotIDs[e.SessionID]++
		}
		if len(plan.Restorable) != 2 || gotIDs["sess-a"] != 1 || gotIDs["sess-b"] != 1 {
			t.Fatalf("expected 1 restore for sess-a and 1 for sess-b without stranding sess-b, got %+v (skipped=%+v)", plan.Restorable, plan.Skipped)
		}
	})
}

type nativeCodexSendMux struct {
	fakeMux
	mu          sync.Mutex
	screen      string
	screenErr   error
	failFirst   bool
	screenReads int
	sent        []string
}

func (m *nativeCodexSendMux) ReadScreen(string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.screenReads++
	if m.failFirst && m.screenReads == 1 {
		return "", errors.New("screen temporarily unavailable")
	}
	if m.screenErr != nil {
		return "", m.screenErr
	}
	return m.screen, nil
}

func (m *nativeCodexSendMux) InterruptChecked(id, expectedSessionID string, verify mux.PaneVerifier) error {
	inv, err := m.Inventory()
	if err != nil {
		return err
	}
	p, ok := mux.SessionPane(inv.Panes, id)
	if !ok {
		return fmt.Errorf("pane %q not found", id)
	}
	if verify != nil {
		return verify(p)
	}
	return nil
}

func (m *nativeCodexSendMux) SendChecked(id, expectedSessionID, text string, enter bool, verify mux.PaneVerifier) error {
	inv, err := m.Inventory()
	if err != nil {
		return err
	}
	p, ok := mux.SessionPane(inv.Panes, id)
	if !ok {
		return fmt.Errorf("pane %q not found", id)
	}
	if verify != nil {
		if err := verify(p); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.sent = append(m.sent, text)
	m.mu.Unlock()
	return nil
}

func TestServiceSendNativeCodexCachedSwitchAndFDVerifiedUnindexed(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	unindexedA := "019aa000-1111-7222-8333-444444444444"
	indexedB := "019bb000-1111-7222-8333-444444444444"
	loc := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "codex"}

	cfg := config.Default()
	sessions := []session.Session{
		{Details: session.Details{ID: indexedB, Harness: "codex", Dir: repo, Title: "Indexed B"}, Format: "codex"},
	}

	paneA := mux.Pane{Location: loc, ID: "%51", Window: "@1", Locator: "work:1.0", Cmd: "codex", Agent: "codex", Cwd: repo, PID: 1201}
	m := &nativeCodexSendMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   "tmux:/tmp/native-codex-cache-switch.sock",
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{paneA},
			},
		},
		screen: "› prompt\n\n──────────────\n  " + unindexedA + " · gpt-5.4 high · " + repo,
	}
	rows, _, _, err := adopt.Discover(m, sessions, cfg.HarnessNames())
	if err != nil {
		t.Fatal(err)
	}
	nativeA := ""
	for _, r := range rows {
		if adopt.IsNativeID(r.ID) {
			nativeA = r.ID
			break
		}
	}
	if nativeA == "" {
		t.Fatalf("expected native row for unindexed A, got %+v", rows)
	}
	m.mu.Lock()
	m.screen = "› prompt\n\n──────────────\n  " + indexedB + " · gpt-5.4 high · " + repo
	m.mu.Unlock()

	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           m,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	if err := svc.Send(context.Background(), SendOptions{ID: nativeA, Text: "must not reach B", Enter: true}); err == nil {
		t.Fatal("expected native-A send to fail after pane switched to indexed B even with cached discovery")
	}
	if len(m.sent) != 0 {
		t.Fatalf("expected zero sends to switched pane, got %v", m.sent)
	}

	paneFD := mux.Pane{Location: loc, ID: "%52", Window: "@1", Locator: "work:1.1", Cmd: "codex", Agent: "codex", Cwd: repo, PID: 1202, SessionID: unindexedA, SessionVerified: true}
	mFD := &nativeCodexSendMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   "tmux:/tmp/native-codex-fd-unchanged.sock",
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{paneFD},
			},
		},
		screen: "› prompt\n\n──────────────\n  " + unindexedA + " · gpt-5.4 high · " + repo,
	}
	fdRows, _, _, err := adopt.Discover(mFD, sessions, cfg.HarnessNames())
	if err != nil {
		t.Fatal(err)
	}
	nativeFD := ""
	for _, r := range fdRows {
		if adopt.IsNativeID(r.ID) {
			nativeFD = r.ID
			break
		}
	}
	if nativeFD == "" {
		t.Fatalf("expected native row for FD-verified unindexed A, got %+v", fdRows)
	}
	svcFD := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           mFD,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	if err := svcFD.Send(context.Background(), SendOptions{ID: nativeFD, Text: "deliver to unchanged FD-verified thread", Enter: true}); err != nil {
		t.Fatalf("expected unchanged FD-verified native Codex send to succeed: %v", err)
	}
	if len(mFD.sent) != 1 || mFD.sent[0] != "deliver to unchanged FD-verified thread" {
		t.Fatalf("expected 1 delivered send, got %v", mFD.sent)
	}

	paneUnreadable := mux.Pane{Location: loc, ID: "%53", Window: "@1", Locator: "work:1.2", Cmd: "codex", Agent: "codex", Cwd: repo, PID: 1203}
	mUnreadable := &nativeCodexSendMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   "tmux:/tmp/native-codex-unreadable-discover.sock",
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{paneUnreadable},
			},
		},
		screen:    "› prompt\n\n──────────────\n  " + indexedB + " · gpt-5.4 high · " + repo,
		failFirst: true,
	}
	unreadableRows, _, _, err := adopt.Discover(mUnreadable, sessions, cfg.HarnessNames())
	if err != nil {
		t.Fatal(err)
	}
	nativeUnreadable := ""
	for _, r := range unreadableRows {
		if adopt.IsNativeID(r.ID) {
			nativeUnreadable = r.ID
			break
		}
	}
	if nativeUnreadable == "" {
		t.Fatalf("expected native row when discovery screen read failed, got %+v", unreadableRows)
	}
	svcUnreadable := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           mUnreadable,
		IndexSessions: func(config.Config) []session.Session { return sessions },
	})
	if err := svcUnreadable.Send(context.Background(), SendOptions{ID: nativeUnreadable, Text: "must not adopt switched B", Enter: true}); err == nil {
		t.Fatal("expected native Codex send after failed discovery ReadScreen to fail closed instead of adopting B")
	}
	if len(mUnreadable.sent) != 0 {
		t.Fatalf("expected zero sends when discovery screen read failed, got %v", mUnreadable.sent)
	}
}

func TestCodexRoundSeventeenHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa111-1111-7222-8333-444444444441"
	idB := "019bb111-1111-7222-8333-444444444442"
	idUnindexed := "019cc111-1111-7222-8333-444444444443"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round17-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9001, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Session A"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Session B"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "$ echo codex resume " + idB + "\ncodex resume " + idB + "\n$ "
	planEchoOnly, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planEchoOnly.Restorable) != 0 {
		t.Fatalf("expected full echo transcript including echoed output line not to select B, got %+v", planEchoOnly.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ echo codex resume " + idB + "\ncodex resume " + idB + "\n$ "
	planEchoAfterA, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planEchoAfterA.Restorable) != 1 || planEchoAfterA.Restorable[0].SessionID != idA {
		t.Fatalf("expected full echo transcript after real resume A to select A, got %+v", planEchoAfterA.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + " || codex resume " + idB + "\n$ "
	planOr, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planOr.Restorable) != 0 {
		t.Fatalf("expected ambiguous codex resume A || codex resume B not to select B or A, got %+v", planOr.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\nuser@host:~/repo$ /usr/local/bin/codex resume " + idB + "\n"
	planBashPrompt, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planBashPrompt.Restorable) != 1 || planBashPrompt.Restorable[0].SessionID != idB {
		t.Fatalf("expected attached Bash prompt user@host:~/repo$ /usr/local/bin/codex resume B to select B over older A, got %+v", planBashPrompt.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\nuser@host:~/repo$ /usr/local/bin/codex resume " + idUnindexed + "\n"
	planBashUnindexed, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planBashUnindexed.Restorable) != 0 {
		t.Fatalf("expected newer unindexed resume at attached Bash prompt to stop fallback to older A, got %+v", planBashUnindexed.Restorable)
	}

	rm.scrollbacks["%10"] = "100% codex resume " + idB + "\n$ "
	planPct, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planPct.Restorable) != 0 {
		t.Fatalf("expected progress output 100%% not to be stripped as a zsh prompt, got %+v", planPct.Restorable)
	}
}

func TestCodexRoundEighteenHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa222-1111-7222-8333-444444444441"
	idB := "019bb222-1111-7222-8333-444444444442"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round18-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9101, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Migration"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Migration  50% left"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "$ sh -c 'false && codex resume " + idB + "'\n$ "
	planNestedUnsafe, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planNestedUnsafe.Restorable) != 0 {
		t.Fatalf("expected nested sh -c false && codex resume B not to select B, got %+v", planNestedUnsafe.Restorable)
	}

	rm.scrollbacks["%10"] = "$ sh -c 'cd " + repo + " && codex resume " + idB + "'\n$ "
	planNestedSafe, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planNestedSafe.Restorable) != 1 || planNestedSafe.Restorable[0].SessionID != idB {
		t.Fatalf("expected nested sh -c cd && codex resume B to select B, got %+v", planNestedSafe.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\nExample: $ codex resume " + idB + "\nRun $ codex resume " + idB + "\n$ "
	planExample, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planExample.Restorable) != 1 || planExample.Restorable[0].SessionID != idA {
		t.Fatalf("expected printed examples not to override real resume A, got %+v", planExample.Restorable)
	}

	rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Migration  50% left\nuser@host % "
	planBadgeTitle, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planBadgeTitle.Restorable) != 0 {
		t.Fatalf("expected ambiguous badge-shaped title footer in scrollback not to restore Migration, got %+v", planBadgeTitle.Restorable)
	}

	savedW := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@5", Window: "claude-win"}
	oldInv := mux.Inventory{Scope: rm.inv.Scope, Complete: false, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: savedW, WindowIndex: 5, PaneIndex: 0, ID: "%5", Cwd: repo}, "claude-open-1", "claude", false, time.Now())
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}
	var gotPlacement mux.AgentPlacement
	rm.onRestoreWindow = func(_ mux.Location, a mux.AgentPlacement, _ bool) error {
		gotPlacement = a
		return nil
	}
	svcOpen := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "claude-open-1", Harness: "claude", Dir: repo}}}
		},
	})
	if err := svcOpen.Resume(context.Background(), ResumeOptions{ID: "claude-open-1", RestoreTarget: true}); err != nil {
		t.Fatalf("Service.Resume RestoreTarget: %v", err)
	}
	if gotPlacement.Harness != "claude" {
		t.Fatalf("expected Service.Resume RestoreWindow placement to include Harness=claude, got %+v", gotPlacement)
	}
}

func TestCodexRoundNineteenHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa333-1111-7222-8333-444444444441"
	idB := "019bb333-1111-7222-8333-444444444442"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round19-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9201, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Migration…  50% left"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Migration of the database"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Migration…  50% left\nuser@host % "
	planCompete, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planCompete.Restorable) != 0 {
		t.Fatalf("expected competing exact vs truncated scrollback title footer to fail closed, got %+v", planCompete.Restorable)
	}

	for _, prompt := range []string{"bash-5.2$ ", "workstation% "} {
		rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n" + prompt + "codex resume " + idB + "\n"
		planStock, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planStock.Restorable) != 1 || planStock.Restorable[0].SessionID != idB {
			t.Fatalf("prompt=%q: expected stock shell prompt to select newer B over older A, got %+v", prompt, planStock.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n[INFO] $ codex resume " + idB + "\n[INFO]$ codex resume " + idB + "\n"
	planLog, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planLog.Restorable) != 1 || planLog.Restorable[0].SessionID != idA {
		t.Fatalf("expected [INFO] log output not to override real resume A, got %+v", planLog.Restorable)
	}

	for _, cmd := range []string{
		"$ sh -n -c 'codex resume " + idB + "'\n$ ",
		"$ sh -nc 'codex resume " + idB + "'\n$ ",
		"$ sh -o noexec -c 'codex resume " + idB + "'\n$ ",
		"$ bash --noexec -c 'codex resume " + idB + "'\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planNoexec, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planNoexec.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected shell noexec syntax check not to select B, got %+v", cmd, planNoexec.Restorable)
		}
	}
}

func TestCodexRoundTwentyHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa444-1111-7222-8333-444444444441"
	idB := "019bb444-1111-7222-8333-444444444442"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round20-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9301, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Plan…  50% left"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Plan migration"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Plan…  50% left\nuser@host % "
	planShortCompete, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planShortCompete.Restorable) != 0 {
		t.Fatalf("expected short competing prefix Plan… in scrollback to veto literal Plan…  50%% left, got %+v", planShortCompete.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n[build/test] $ codex resume " + idB + "\n"
	planBracketSlash, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planBracketSlash.Restorable) != 1 || planBracketSlash.Restorable[0].SessionID != idA {
		t.Fatalf("expected [build/test] $ log prefix not to override real resume A, got %+v", planBracketSlash.Restorable)
	}

	for _, cmd := range []string{
		"$ sh -c 'set -n; codex resume " + idB + "'\n$ ",
		"$ sh -c 'set -o noexec; codex resume " + idB + "'\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planSetN, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planSetN.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected set -n inside sh -c not to select B, got %+v", cmd, planSetN.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ bash -n +n -c 'codex resume " + idB + "'\n$ "
	planPlusN, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planPlusN.Restorable) != 1 || planPlusN.Restorable[0].SessionID != idB {
		t.Fatalf("expected bash -n +n -c to clear noexec and select newer B over older A, got %+v", planPlusN.Restorable)
	}
}

func TestCodexRoundTwentyOneHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa555-1111-7222-8333-444444444441"
	idB := "019bb555-1111-7222-8333-444444444442"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round21-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9401, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Migration", Name: "Work"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Migration"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Migration\nuser@host % "
	planRenamed, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planRenamed.Restorable) != 0 {
		t.Fatalf("expected AX rename of A not to hide A's native title Migration from ambiguity check, got %+v", planRenamed.Restorable)
	}

	for _, prompt := range []string{"[/work]$ ", "[~/repo]$ "} {
		rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n" + prompt + "codex resume " + idB + "\n"
		planBracketDir, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planBracketDir.Restorable) != 1 || planBracketDir.Restorable[0].SessionID != idB {
			t.Fatalf("prompt=%q: expected bracketed working-directory prompt to select newer B, got %+v", prompt, planBracketDir.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n[INFO] /tmp $ codex resume " + idB + "\n"
	planInfoPath, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planInfoPath.Restorable) != 1 || planInfoPath.Restorable[0].SessionID != idA {
		t.Fatalf("expected [INFO] /tmp $ log line not to override real resume A, got %+v", planInfoPath.Restorable)
	}

	for _, cmd := range []string{
		"$ sh -c 'command set -n; codex resume " + idB + "'\n$ ",
		"$ sh -c 'command -p set -n; codex resume " + idB + "'\n$ ",
		"$ sh -c '{ set -n; }; codex resume " + idB + "'\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planNoexec, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planNoexec.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected command/block set -n not to select B, got %+v", cmd, planNoexec.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ sh -c '(set -n); codex resume " + idB + "'\n$ "
	planSubshell, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planSubshell.Restorable) != 1 || planSubshell.Restorable[0].SessionID != idB {
		t.Fatalf("expected subshell (set -n) not to hide parent codex resume B, got %+v", planSubshell.Restorable)
	}
}

func TestCodexRoundTwentyTwoHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	cfg := config.Default()
	idA := "019aa666-1111-7222-8333-444444444441"
	idB := "019bb666-1111-7222-8333-444444444442"
	curW := mux.Location{Instance: "200:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	rm := &restoreTestMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/round22-scrollback.sock",
				Complete: true,
				Origin:   curW,
				Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 1, Dirs: []string{repo}}},
				DeadPanes: []mux.Pane{
					{Location: curW, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 9501, Dead: true},
				},
			},
		},
		scrollbacks: map[string]string{},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "Deploy", Name: "Migration"}},
				{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "Other"}},
			}
		},
	})

	rm.scrollbacks["%10"] = "gpt-5.4 high · " + repo + " · Migration\nuser@host % "
	planRenameOnly, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planRenameOnly.Restorable) != 0 {
		t.Fatalf("expected AX-only rename Migration on Deploy not to positively match footer Migration, got %+v", planRenameOnly.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n[build job] /tmp $ codex resume " + idB + "\n"
	planMultiBracket, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planMultiBracket.Restorable) != 1 || planMultiBracket.Restorable[0].SessionID != idA {
		t.Fatalf("expected multiword [build job] /tmp $ log prefix not to override real resume A, got %+v", planMultiBracket.Restorable)
	}

	for _, cmd := range []string{
		"$ codex resume " + idA + "\n$ sh -c 'if true; then set -n; fi; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ sh -c 'exit 0; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ if true; then codex resume " + idB + "; fi\n$ ",
		"$ codex resume " + idA + "\n$ for x in 1; do codex resume " + idB + "; done\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planCtrl, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planCtrl.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected unhandled control flow / exit to stop inference and restore neither B nor older A, got %+v", cmd, planCtrl.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ time codex resume " + idB + "\n$ "
	planTime, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planTime.Restorable) != 1 || planTime.Restorable[0].SessionID != idB {
		t.Fatalf("expected time codex resume B to select newer B over older A, got %+v", planTime.Restorable)
	}

	for _, cmd := range []string{
		"$ codex resume " + idA + "\n$ sh -c 'command exit 0; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ eval 'codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ command eval 'codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ next='codex resume " + idB + "'; eval \"$next\"\n$ ",
		"$ codex resume " + idA + "\n$ sh -c 'next=\"codex resume " + idB + "\"; eval \"$next\"'\n$ ",
		"$ codex resume " + idA + "\n$ source ./run-b.sh\n$ ",
		"$ codex resume " + idA + "\n$ sh -c \"$next\"\n$ ",
		"$ codex resume " + idA + "\n$ id=" + idB + "; codex resume \"$id\"\n$ ",
		"$ sh -c 'exec /bin/true; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ sh -c 'exec /bin/true; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ sh -c 'command exec /bin/true; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ sh -c 'false && set -n; codex resume " + idB + "'\n$ ",
		"$ codex resume " + idA + "\n$ x=$(codex resume " + idB + ")\n$ ",
		"$ codex resume " + idA + "\n$ env FOO=1 \"$next\"\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planWrap, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planWrap.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected opaque/exec/wrapped control flow to stop inference and restore neither B nor older A, got %+v", cmd, planWrap.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ ls -la | grep foo\n$ "
	planPipe, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planPipe.Restorable) != 1 || planPipe.Restorable[0].SessionID != idA {
		t.Fatalf("expected non-agent pipeline after codex resume A to still restore A, got %+v", planPipe.Restorable)
	}

	rm.scrollbacks["%10"] = "$ sh -c 'cd " + repo + " && exec codex resume " + idB + "'\n$ "
	planExecSafe, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planExecSafe.Restorable) != 1 || planExecSafe.Restorable[0].SessionID != idB {
		t.Fatalf("expected terminal cd && exec codex resume B to restore B, got %+v", planExecSafe.Restorable)
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ ax codex resume " + idB + "\n$ "
	planAxNative, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planAxNative.Restorable) != 1 || planAxNative.Restorable[0].SessionID != idB {
		t.Fatalf("expected ax codex resume B to select newer B over older A, got %+v", planAxNative.Restorable)
	}

	for _, cmd := range []string{
		"$ codex resume " + idA + "\n$ ax codex\n$ ",
		"$ codex resume " + idA + "\n$ ax status\n$ ",
		"$ codex resume " + idA + "\n$ ax resume " + idB + "\n$ ",
		"$ ax resume " + idB + "\n$ ",
		"$ codex resume " + idA + "\n$ ax custom-harness resume " + idB + "\n$ ",
		"$ codex resume " + idA + "\n$ ax \"fix the bug\"\n$ ",
		"$ sh -ec 'false; exec codex resume " + idB + "'\n$ ",
		"$ sh -c 'set -e; false; exec codex resume " + idB + "'\n$ ",
		"$ sh -uc 'echo \"$MISSING\"; codex resume " + idB + "'\n$ ",
		"$ sh -uc 'exec codex resume " + idB + " \"$MISSING\"'\n$ ",
		"$ sh -uc 'FOO=\"$MISSING\" codex resume " + idB + "'\n$ ",
		"$ sh -c 'set -u; codex resume " + idB + " \"$MISSING\"'\n$ ",
		"$ bash -uc '< \"$MISSING\"; codex resume " + idB + "'\n$ ",
		"$ bash -ec '< /nonexistent; codex resume " + idB + "'\n$ ",
		"$ sh -c 'set -e; (false); codex resume " + idB + "'\n$ ",
		"$ ax send " + idA + " explain --resume " + idB + "\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planStop, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planStop.Restorable) != 0 {
			t.Fatalf("cmd=%q: expected ax native launch / errexit / nounset / ax send not to restore wrong session, got %+v", cmd, planStop.Restorable)
		}
	}

	rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ ax attach " + idB + " --args '-d'\n$ "
	planAttachArgs, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(planAttachArgs.Restorable) != 0 {
		t.Fatalf("expected ax attach B --args '-d' not to be treated as detached or restore B, got %+v", planAttachArgs.Restorable)
	}

	for _, cmd := range []string{
		"$ codex resume " + idA + "\n$ ax list\n$ ",
		"$ codex resume " + idA + "\n$ ax send " + idA + " explain --resume " + idB + "\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planAxRO, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planAxRO.Restorable) != 1 || planAxRO.Restorable[0].SessionID != idA {
			t.Fatalf("cmd=%q: expected non-launching ax verb after codex resume A to still restore A, got %+v", cmd, planAxRO.Restorable)
		}
	}

	for _, cmd := range []string{
		"$ sh -ec 'cd " + repo + " && exec codex resume " + idB + "'\n$ ",
		"$ sh -ec 'set +e; false; codex resume " + idB + "'\n$ ",
	} {
		rm.scrollbacks["%10"] = cmd
		planSafe, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatal(err)
		}
		if len(planSafe.Restorable) != 1 || planSafe.Restorable[0].SessionID != idB {
			t.Fatalf("cmd=%q: expected reachable errexit-safe resume to restore B, got %+v", cmd, planSafe.Restorable)
		}
	}

	relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
	_, gotDir, gotEP, err := buildRestoreEntryCommand(t.Context(),
		config.Config{Hosts: []config.Host{relHost}},
		nil,
		map[string]config.Host{"podbox": relHost},
		nil,
		RestoreEntry{SessionID: "podbox/rem-1", Host: "podbox"},
	)
	if err != nil {
		t.Fatal(err)
	}
	wantWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if gotDir != wantWD {
		t.Fatalf("expected relative remote restore to pass AX cwd %q as placement dir, got %q", wantWD, gotDir)
	}
	if wantEP := mux.RemoteEndpointTagInDir(relHost, gotDir); gotEP != wantEP {
		t.Fatalf("expected relative remote restore endpoint %q, got %q", wantEP, gotEP)
	}
}

func TestCodexRoundTwentyEightHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("HOME", t.TempDir())

	t.Run("cb09c5d-kubectl-exec-i-t-record-restores-after-upgrade", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "kubectl exec -i -t pod --", RawArgv: true}
		oldWD := "/clusters/legacy-wd"
		fields, _, err := kHost.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		legacySum := sha256.Sum256([]byte(strings.Join(fields, "\x00") + "\x01ax\x01\x01wd=" + filepath.Clean(oldWD)))
		legacyEP := hex.EncodeToString(legacySum[:8])

		scope := "tmux:/tmp/r28-upgrade.sock"
		now := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: oldWD, Endpoint: legacyEP}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}

		newW := mux.Location{Instance: "200:1700000200", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1}},
					DeadPanes: []mux.Pane{{
						Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", PID: 5001, Cmd: "zsh", Cwd: oldWD, Dead: true,
					}},
				},
			},
		}
		cfg := config.Default()
		cfg.Hosts = []config.Host{kHost}
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("PlanRestore: %v", err)
		}
		if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "podbox/rem-1" {
			t.Fatalf("expected cb09c5d kubectl exec -i -t record to restore, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
		}

		cfgChanged := config.Default()
		cfgChanged.Hosts = []config.Host{{Name: "podbox", Transport: "kubectl exec -i -t other-pod --", RawArgv: true}}
		svcChanged := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfgChanged, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		planChanged, err := svcChanged.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("PlanRestore changed: %v", err)
		}
		if len(planChanged.Restorable) != 0 || len(planChanged.Skipped) != 1 || planChanged.Skipped[0].Reason != "remote host endpoint changed" {
			t.Fatalf("expected changed pod transport to skip as endpoint changed, got restorable=%+v skipped=%+v", planChanged.Restorable, planChanged.Skipped)
		}
	})

	t.Run("relative-binary-attached-ssh-and-pinned-placement-endpoint", func(t *testing.T) {
		dirA := t.TempDir()
		dirB := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		hosts := []config.Host{
			{Name: "relbin", Transport: "./transport exec -it pod --", RawArgv: true},
			{Name: "sshcfg", Transport: "ssh -Fconfig peer"},
		}
		for _, h := range hosts {
			if err := os.Chdir(dirA); err != nil {
				t.Fatal(err)
			}
			fpA := remoteEndpointFingerprint(h)
			_, gotDirA, gotEPA, err := buildRestoreEntryCommand(t.Context(),
				config.Config{Hosts: []config.Host{h}},
				nil,
				map[string]config.Host{h.Name: h},
				nil,
				RestoreEntry{SessionID: h.Name + "/rem-1", Host: h.Name},
			)
			if err != nil {
				t.Fatalf("%s buildRestoreEntryCommand: %v", h.Name, err)
			}
			if !sameCleanPath(gotDirA, dirA) {
				t.Fatalf("%s expected placement dir %q, got %q", h.Name, dirA, gotDirA)
			}
			if wantEPA := mux.RemoteEndpointTagInDir(h, gotDirA); gotEPA != wantEPA {
				t.Fatalf("%s expected endpoint %q, got %q", h.Name, wantEPA, gotEPA)
			}
			if err := os.Chdir(dirB); err != nil {
				t.Fatal(err)
			}
			fpB := remoteEndpointFingerprint(h)
			if fpA == fpB {
				t.Fatalf("%s expected confirmation fingerprint to differ across working directories, got %q", h.Name, fpA)
			}
		}

		if err := os.Chdir(origWD); err != nil {
			t.Fatal(err)
		}
		hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		scope := "tmux:/tmp/r28-pin-ep.sock"
		now := time.Date(2026, 12, 17, 11, 5, 0, 0, time.UTC)
		oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: mux.RemoteEndpointTag(hostA)}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(oldInv); err != nil {
			t.Fatal(err)
		}
		newW := mux.Location{Instance: "200:1700000200", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1}},
					DeadPanes: []mux.Pane{{
						Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", PID: 5002, Cmd: "zsh", Dead: true,
					}},
				},
			},
		}
		cfg := config.Default()
		cfg.Hosts = []config.Host{hostA}
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return nil },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		if res.Restored != 1 || len(rm.paneCalls) != 1 {
			t.Fatalf("expected 1 restored remote pane, got res=%+v calls=%+v", res, rm.paneCalls)
		}
		if wantEP := mux.RemoteEndpointTag(hostA); rm.paneCalls[0].req.Endpoint != wantEP {
			t.Fatalf("expected Restore to pin placement.Endpoint=%q, got %q", wantEP, rm.paneCalls[0].req.Endpoint)
		}
	})

	t.Run("scrollback-rejects-invalid-ax-attach-flags-and-redirections", func(t *testing.T) {
		repo := t.TempDir()
		idA := "019dd000-1111-7222-8333-444444444444"
		idB := "019dd000-1111-7222-8333-555555555555"
		cfg := config.Default()
		newW := mux.Location{Instance: "300:1700000300", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    "tmux:/tmp/r28-scrollback.sock",
					Complete: true,
					Windows:  map[string]mux.LocationRecord{newW.Key(): {Location: newW, WindowIndex: 1, Dirs: []string{repo}}},
					DeadPanes: []mux.Pane{{
						Location: newW, WindowIndex: 1, PaneIndex: 0, ID: "%10", PID: 6001, Cmd: "zsh", Cwd: repo, Dead: true,
					}},
				},
			},
			scrollbacks: map[string]string{},
		}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "older valid session"}},
					{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "never executed session"}},
				}
			},
		})

		for _, sb := range []string{
			"$ ax attach " + idB + "\n$ ",
			"$ ax attach " + idB + " --yolo\n$ ",
			"$ ax attach --args '--model foo' " + idB + "\n$ ",
			"$ codex resume " + idA + "\n$ ax attach " + idB + "\n$ ",
			"$ codex resume " + idA + "\n$ ax attach " + idB + " -d\n$ ",
			"$ codex resume " + idA + "\n$ ax attach " + idB + " --restore-target\n$ ",
			"$ codex resume " + idA + "\n$ ax attach " + idB + " --args\n$ ",
			"$ mode=--detach; ax attach " + idB + " \"$mode\"\n$ ",
			"$ codex resume " + idA + "\n$ mode=--detach; ax attach " + idB + " \"$mode\"\n$ ",
			"$ codex resume " + idA + "\n$ flag=--args; ax attach $flag --detach " + idB + "\n$ ",
			"$ codex resume " + idA + "\n$ flag=--help; codex resume " + idB + " \"$flag\"\n$ ",
			"$ codex resume " + idA + "\n$ bash -ec 'codex resume " + idB + " < /dev/null/input'\n$ ",
			"$ codex resume " + idA + "\n$ codex resume " + idB + " < /dev/null/input\n$ ",
			"$ codex resume " + idA + "\n$ bash -c 'codex resume " + idB + "' < /dev/null/input\n$ ",
		} {
			rm.scrollbacks["%10"] = sb
			plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
			if err != nil {
				t.Fatalf("sb=%q PlanRestore: %v", sb, err)
			}
			if len(plan.Restorable) != 0 {
				t.Fatalf("sb=%q: expected ambiguous/non-local command not to restore any session, got %+v", sb, plan.Restorable)
			}
		}

		rm.scrollbacks["%10"] = "$ codex resume " + idA + "\n$ ax attach --detach " + idB + "\n$ "
		planDetached, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("detached ax attach PlanRestore: %v", err)
		}
		if len(planDetached.Restorable) != 1 || planDetached.Restorable[0].SessionID != idA {
			t.Fatalf("expected static ax attach --detach B after codex resume A to restore A, got %+v", planDetached.Restorable)
		}
	})
}

func TestCodexRoundTwentyNineHardeningService(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	emptyPathHost := config.Host{Name: "p", Transport: "env PATH=:/usr/bin transport exec -it pod --", RawArgv: true}
	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}
	fpA := remoteEndpointFingerprint(emptyPathHost)
	if err := os.Chdir(dirB); err != nil {
		t.Fatal(err)
	}
	fpB := remoteEndpointFingerprint(emptyPathHost)
	if fpA == fpB {
		t.Fatalf("expected empty PATH component to produce distinct restore fingerprints across dirs, got %q", fpA)
	}

	chdirHost := config.Host{Name: "p", Transport: "env --chdir=cluster KUBECONFIG=config kubectl exec -it pod --", RawArgv: true}
	if err := os.Chdir(dirA); err != nil {
		t.Fatal(err)
	}
	fpChdirA := remoteEndpointFingerprint(chdirHost)
	_, gotDir, gotEP, err := buildRestoreEntryCommand(t.Context(),
		config.Config{Hosts: []config.Host{chdirHost}},
		nil,
		map[string]config.Host{"p": chdirHost},
		nil,
		RestoreEntry{SessionID: "p/rem-1", Host: "p"},
	)
	if err != nil {
		t.Fatalf("buildRestoreEntryCommand --chdir: %v", err)
	}
	if !sameCleanPath(gotDir, dirA) {
		t.Fatalf("expected --chdir placement dir %q, got %q", dirA, gotDir)
	}
	if wantEP := mux.RemoteEndpointTagInDir(chdirHost, gotDir); gotEP != wantEP {
		t.Fatalf("expected --chdir pinned endpoint %q, got %q", wantEP, gotEP)
	}
	if err := os.Chdir(dirB); err != nil {
		t.Fatal(err)
	}
	fpChdirB := remoteEndpointFingerprint(chdirHost)
	if fpChdirA == fpChdirB {
		t.Fatalf("expected env --chdir=cluster to produce distinct restore fingerprints across dirs, got %q", fpChdirA)
	}

	for _, h := range []config.Host{
		{Name: "p", Transport: "env -S " + testcmd.Arg("kubectl --kubeconfig") + " config exec -it pod --", RawArgv: true},
		{Name: "p", Transport: "env --default-signal ./transport exec -it pod --", RawArgv: true},
	} {
		if err := os.Chdir(dirA); err != nil {
			t.Fatal(err)
		}
		fA := remoteEndpointFingerprint(h)
		if err := os.Chdir(dirB); err != nil {
			t.Fatal(err)
		}
		fB := remoteEndpointFingerprint(h)
		if fA == fB {
			t.Fatalf("expected %q to produce distinct restore fingerprints across dirs, got %q", h.Transport, fA)
		}
	}
}

func TestCodexRoundThirtyTwoHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	dynHost := config.Host{Name: "p", Transport: "env -S " + testcmd.Arg("kubectl --context=${CTX} exec -it pod --"), RawArgv: true}
	t.Setenv("CTX", "cluster-a")
	fpA := remoteEndpointFingerprint(dynHost)
	t.Setenv("CTX", "cluster-b")
	fpB := remoteEndpointFingerprint(dynHost)
	if fpA == fpB {
		t.Fatalf("expected env -S ${CTX} change to alter remoteEndpointFingerprint, got %q", fpA)
	}

	kubeDynHost := config.Host{Name: "p", Transport: "env -S " + testcmd.Arg("KUBECONFIG=${KCFG} kubectl exec -it pod --"), RawArgv: true}
	t.Setenv("KCFG", "/etc/kube-a.yaml")
	cmd, _, ep, err := buildRestoreEntryCommand(t.Context(),
		config.Config{Hosts: []config.Host{kubeDynHost}},
		nil,
		map[string]config.Host{"p": kubeDynHost},
		nil,
		RestoreEntry{SessionID: "p/rem-1", Host: "p", RemoteEndpoint: remoteEndpointFingerprint(kubeDynHost)},
	)
	if err != nil {
		t.Fatalf("buildRestoreEntryCommand dynamic env -S: %v", err)
	}
	if strings.Contains(cmd, "-S") || strings.Contains(cmd, "${KCFG}") || !strings.Contains(cmd, "KUBECONFIG=/etc/kube-a.yaml") {
		t.Fatalf("expected buildRestoreEntryCommand to bake resolved env -S into launch command, got %q", cmd)
	}
	if wantEP := mux.RemoteEndpointTag(kubeDynHost); ep != wantEP {
		t.Fatalf("expected pinned endpoint %q, got %q", wantEP, ep)
	}
}

func TestCodexRoundThirtyFiveHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
	hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
	epA := mux.RemoteEndpointTag(hostA)
	epB := mux.RemoteEndpointTag(hostB)

	scope := "tmux:/tmp/r35-dual-clear.sock"
	priorLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
	now := time.Date(2026, 12, 17, 13, 20, 0, 0, time.UTC)

	seed := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	seed.RecordPaneBinding(mux.Pane{Location: priorLoc, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
	seed.RecordPaneBinding(mux.Pane{Location: priorLoc, WindowIndex: 1, PaneIndex: 1, ID: "%2", Endpoint: epB, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
	if _, err := mux.RememberLocations(seed); err != nil {
		t.Fatal(err)
	}

	if err := clearRestoredPriorPane(scope, nil, "100:1", priorLoc.Key(), "podbox/rem-1", epA, hostA, true); err != nil {
		t.Fatalf("clearRestoredPriorPane: %v", err)
	}
	records, err := mux.EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatal(err)
	}
	if panes := records[priorLoc.Key()].Panes; len(panes) != 1 || panes[0].PaneID != "%2" || panes[0].Endpoint != epB {
		t.Fatalf("expected clearing endpoint A to preserve endpoint B prior record, got %+v", panes)
	}

	curLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "work", WindowID: "@9", Window: "k8s"}
	curSeed := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	curSeed.RecordPaneBinding(mux.Pane{Location: curLoc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Minute))
	if _, err := mux.RememberLocations(curSeed); err != nil {
		t.Fatal(err)
	}

	cfg := testRestoreConfig(t)
	cfg.Hosts = append(cfg.Hosts, hostB)
	liveInv := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Origin:   curLoc,
		Windows:  map[string]mux.LocationRecord{curLoc.Key(): {Location: curLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
		Panes: []mux.Pane{
			{Location: curLoc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:1.0", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA, Cwd: "/tmp", PID: 5100},
			{Location: curLoc, WindowIndex: 1, PaneIndex: 1, ID: "%10", Window: "@9", Locator: "work:1.1", Cmd: "zsh", Cwd: "/tmp", PID: 5101},
		},
	}
	liveInv.Finalize(liveInv.Panes, cfg.HarnessNames(), cfg.Harnesses)

	rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: liveInv}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions:      []wire.Session{{Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp", Title: "Remote B"}}},
			}, nil
		},
	})
	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore with foreign epA open under epB config: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "podbox/rem-1" {
		t.Fatalf("expected endpoint B prior record to remain restorable while foreign endpoint A pane is open, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
	}

	uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
	if id, _, _ := matchSessionFromScrollback("$ genv --help codex resume "+uuid, "/tmp", map[string]session.Session{
		uuid: {Details: session.Details{ID: uuid, Harness: "codex", Dir: "/tmp"}},
	}); id != "" {
		t.Fatalf("expected genv --help scrollback line not to match session, got %q", id)
	}
}

func TestCodexRoundThirtySixHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
	hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
	epA := mux.RemoteEndpointTag(hostA)
	epB := mux.RemoteEndpointTag(hostB)
	now := time.Date(2026, 12, 17, 13, 45, 0, 0, time.UTC)

	t.Run("clean-exit-on-endpoint-a-does-not-suppress-restore-on-endpoint-b", func(t *testing.T) {
		scope := "tmux:/tmp/r36-clean-exit.sock"
		priorLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		seedPrior := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		seedPrior.RecordPaneBinding(mux.Pane{Location: priorLoc, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: epB, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(seedPrior); err != nil {
			t.Fatal(err)
		}

		curClosedLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "other", WindowID: "@8", Window: "tmp"}
		curKeepLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "work", WindowID: "@9", Window: "k8s"}
		seedCur := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}},
			},
		}
		seedCur.RecordPaneBinding(mux.Pane{Location: curClosedLoc, WindowIndex: 2, PaneIndex: 0, ID: "%8", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Minute))
		if _, err := mux.RememberLocations(seedCur); err != nil {
			t.Fatal(err)
		}

		afterClose := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Origin:   curKeepLoc,
			Windows: map[string]mux.LocationRecord{
				curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}},
			},
			Panes: []mux.Pane{{Location: curKeepLoc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:1.0", Cmd: "zsh", Cwd: "/tmp", PID: 5201}},
		}
		if _, err := mux.RememberLocations(afterClose); err != nil {
			t.Fatal(err)
		}

		cfg := testRestoreConfig(t)
		cfg.Hosts = append(cfg.Hosts, hostB)
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: afterClose}}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Sessions:      []wire.Session{{Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp", Title: "Remote B"}}},
				}, nil
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("PlanRestore: %v", err)
		}
		if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "podbox/rem-1" {
			t.Fatalf("expected endpoint B prior record restorable after endpoint A clean exit, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
		}
	})

	t.Run("restoring-pinned-a-preserves-unpinned-record-in-other-target", func(t *testing.T) {
		scope := "tmux:/tmp/r36-unpinned-other.sock"
		locA := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "win-a"}
		locB := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "win-b"}
		seed := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		seed.RecordPaneBinding(mux.Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		seed.RecordPaneBinding(mux.Pane{Location: locB, WindowIndex: 2, PaneIndex: 0, ID: "%2", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(seed); err != nil {
			t.Fatal(err)
		}
		if err := clearRestoredPriorPane(scope, nil, "100:1", locA.Key(), "podbox/rem-1", epA, hostA, true); err != nil {
			t.Fatalf("clearRestoredPriorPane: %v", err)
		}
		records, err := mux.EditLocationHistory(scope, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(records[locA.Key()].Panes) != 0 {
			t.Fatalf("expected pinned A record in locA cleared, got %+v", records[locA.Key()].Panes)
		}
		if panes := records[locB.Key()].Panes; len(panes) != 1 || panes[0].PaneID != "%2" || panes[0].Endpoint != "" {
			t.Fatalf("expected unpinned record in locB preserved, got %+v", panes)
		}
	})

	t.Run("scrollback-genv-null-and-split-string-inference", func(t *testing.T) {
		uuidA := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		uuidB := "019ff8ea-876e-7941-8aa3-1316b0cd0018"
		sessions := map[string]session.Session{
			uuidA: {Details: session.Details{ID: uuidA, Harness: "codex", Dir: "/tmp"}},
			uuidB: {Details: session.Details{ID: uuidB, Harness: "codex", Dir: "/tmp"}},
		}
		if id, _, _ := matchSessionFromScrollback("$ genv -0 codex resume "+uuidB, "/tmp", sessions); id != "" {
			t.Fatalf("expected genv -0 scrollback line not to match session, got %q", id)
		}
		if id, _, _ := matchSessionFromScrollback("$ codex resume "+uuidA+"\n$ genv -S 'codex resume "+uuidB+"'", "/tmp", sessions); id != "" {
			t.Fatalf("expected opaque genv -S line to block falling back to older session A, got %q", id)
		}
	})
}

func TestCodexRoundThirtySevenHardeningService(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
	hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
	epA := mux.RemoteEndpointTag(hostA)
	epB := mux.RemoteEndpointTag(hostB)
	now := time.Date(2026, 12, 17, 14, 15, 0, 0, time.UTC)

	t.Run("unpinned-to-epA-upgrade-then-close-still-restores-epB", func(t *testing.T) {
		scope := "tmux:/tmp/r37-ep-upgrade.sock"
		priorLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		seedPrior := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
		seedPrior.RecordPaneBinding(mux.Pane{Location: priorLoc, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: epB, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := mux.RememberLocations(seedPrior); err != nil {
			t.Fatal(err)
		}

		curClosedLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "other", WindowID: "@8", Window: "tmp"}
		curKeepLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "work", WindowID: "@9", Window: "k8s"}
		seedUnpinned := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
		}
		seedUnpinned.RecordPaneBinding(mux.Pane{Location: curClosedLoc, WindowIndex: 2, PaneIndex: 0, ID: "%8", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Minute))
		if _, err := mux.RememberLocations(seedUnpinned); err != nil {
			t.Fatal(err)
		}
		seedUpgraded := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
		}
		seedUpgraded.RecordPaneBinding(mux.Pane{Location: curClosedLoc, WindowIndex: 2, PaneIndex: 0, ID: "%8", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Minute))
		if _, err := mux.RememberLocations(seedUpgraded); err != nil {
			t.Fatal(err)
		}
		afterClose := mux.Inventory{
			Scope:    scope,
			Complete: true,
			Origin:   curKeepLoc,
			Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
			Panes:    []mux.Pane{{Location: curKeepLoc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:1.0", Cmd: "zsh", Cwd: "/tmp", PID: 5301}},
		}
		if _, err := mux.RememberLocations(afterClose); err != nil {
			t.Fatal(err)
		}

		cfg := testRestoreConfig(t)
		cfg.Hosts = append(cfg.Hosts, hostB)
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: afterClose}}
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Sessions:      []wire.Session{{Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp", Title: "Remote B"}}},
				}, nil
			},
		})
		plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("PlanRestore: %v", err)
		}
		if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "podbox/rem-1" {
			t.Fatalf("expected endpoint B prior record restorable after unpinned->epA pane closed, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
		}
	})

	t.Run("scrollback-genv-dash-P-ignored", func(t *testing.T) {
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0019"
		if id, _, _ := matchSessionFromScrollback("$ genv -P /bin codex resume "+uuid, "/tmp", map[string]session.Session{
			uuid: {Details: session.Details{ID: uuid, Harness: "codex", Dir: "/tmp"}},
		}); id != "" {
			t.Fatalf("expected genv -P scrollback line not to match session, got %q", id)
		}
	})
}

func TestCodexRoundThirtyNineSuccessiveMoveUpgradeRestoresB(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
	hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
	epA := mux.RemoteEndpointTag(hostA)
	epB := mux.RemoteEndpointTag(hostB)
	now := time.Date(2026, 12, 17, 14, 30, 0, 0, time.UTC)

	scope := "tmux:/tmp/r39-move-upgrade-b.sock"
	priorLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
	seedPrior := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	seedPrior.RecordPaneBinding(mux.Pane{Location: priorLoc, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: epB, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
	if _, err := mux.RememberLocations(seedPrior); err != nil {
		t.Fatal(err)
	}

	locX := mux.Location{Instance: "200:2", SessionID: "$0", Session: "other", WindowID: "@7", Window: "x"}
	locY := mux.Location{Instance: "200:2", SessionID: "$0", Session: "other", WindowID: "@8", Window: "y"}
	curKeepLoc := mux.Location{Instance: "200:2", SessionID: "$0", Session: "work", WindowID: "@9", Window: "k8s"}

	snap1 := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
	}
	snap1.RecordPaneBinding(mux.Pane{Location: locX, WindowIndex: 2, PaneIndex: 0, ID: "%8", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Minute))
	if _, err := mux.RememberLocations(snap1); err != nil {
		t.Fatal(err)
	}

	snap2 := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
	}
	snap2.RecordPaneBinding(mux.Pane{Location: locY, WindowIndex: 3, PaneIndex: 0, ID: "%8", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Minute))
	if _, err := mux.RememberLocations(snap2); err != nil {
		t.Fatal(err)
	}

	snap3 := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
	}
	snap3.RecordPaneBinding(mux.Pane{Location: locY, WindowIndex: 3, PaneIndex: 0, ID: "%8", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(3*time.Minute))
	if _, err := mux.RememberLocations(snap3); err != nil {
		t.Fatal(err)
	}

	afterClose := mux.Inventory{
		Scope:    scope,
		Complete: true,
		Origin:   curKeepLoc,
		Windows:  map[string]mux.LocationRecord{curKeepLoc.Key(): {Location: curKeepLoc, WindowIndex: 1, Dirs: []string{"/tmp"}}},
		Panes:    []mux.Pane{{Location: curKeepLoc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Window: "@9", Locator: "work:1.0", Cmd: "zsh", Cwd: "/tmp", PID: 5401}},
	}
	if _, err := mux.RememberLocations(afterClose); err != nil {
		t.Fatal(err)
	}

	cfg := testRestoreConfig(t)
	cfg.Hosts = append(cfg.Hosts, hostB)
	rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: afterClose}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        rm,
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				Sessions:      []wire.Session{{Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp", Title: "Remote B"}}},
			}, nil
		},
	})
	plan, err := svc.PlanRestore(context.Background(), RestoreOptions{StaggerMS: -1})
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "podbox/rem-1" {
		t.Fatalf("expected endpoint B prior record restorable after successive move+upgrade+close of %%8 on epA, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
	}
}

func TestCodexRoundFortyOneDynamicPathEnvPStopsScrollbackFallback(t *testing.T) {
	if runtime.GOOS == "linux" {
		t.Skip("Linux env always rejects -P deterministically")
	}
	uuidA := "019ff8ea-876e-7941-8aa3-1316b0cd0041"
	uuidB := "019ff8ea-876e-7941-8aa3-1316b0cd0042"
	sessions := map[string]session.Session{
		uuidA: {Details: session.Details{ID: uuidA, Harness: "codex", Dir: "/tmp"}},
		uuidB: {Details: session.Details{ID: uuidB, Harness: "codex", Dir: "/tmp"}},
	}
	scrollback := "$ codex resume " + uuidA + "\n$ PATH=/usr/bin:$PATH env -P /opt/bin codex resume " + uuidB
	if id, _, _ := matchSessionFromScrollback(scrollback, "/tmp", sessions); id != "" {
		t.Fatalf("expected indeterminate dynamic PATH env -P to stop inference instead of falling back to older session A, got %q", id)
	}

	if runtime.GOOS == "darwin" {
		rootSessions := map[string]session.Session{
			uuidA: {Details: session.Details{ID: uuidA, Harness: "codex", Dir: "/"}},
			uuidB: {Details: session.Details{ID: uuidB, Harness: "codex", Dir: "/"}},
		}
		relScrollback := "$ codex resume " + uuidA + "\n$ PATH=usr/bin env -P /opt/bin codex resume " + uuidB
		if id, _, _ := matchSessionFromScrollback(relScrollback, "/", rootSessions); id != uuidB {
			t.Fatalf("expected relative PATH=usr/bin from pane cwd / to resolve BSD /usr/bin/env and select newer B, got %q", id)
		}
		if id, _, _ := matchSessionFromScrollback(relScrollback, "", rootSessions); id != "" {
			t.Fatalf("expected relative PATH=usr/bin with unknown pane cwd to stop inference instead of falling back to older A, got %q", id)
		}
		usrSessions := map[string]session.Session{
			uuidA: {Details: session.Details{ID: uuidA, Harness: "codex", Dir: "/usr"}},
			uuidB: {Details: session.Details{ID: uuidB, Harness: "codex", Dir: "/usr"}},
		}
		relCdScrollback := "$ codex resume " + uuidA + "\n$ cd usr && PATH=bin env -P /opt/bin codex resume " + uuidB
		if id, _, _ := matchSessionFromScrollback(relCdScrollback, "/usr", usrSessions); id != "" {
			t.Fatalf("expected relative cd usr not to be double-applied against final cwd /usr or fall back to older A, got %q", id)
		}
		absCdScrollback := "$ codex resume " + uuidA + "\n$ cd /usr && PATH=bin env -P /opt/bin codex resume " + uuidB
		if id, _, _ := matchSessionFromScrollback(absCdScrollback, "/usr", usrSessions); id != uuidB {
			t.Fatalf("expected absolute cd /usr && PATH=bin env -P to resolve BSD /usr/bin/env and select newer B, got %q", id)
		}
		laterCdScrollback := "$ codex resume " + uuidA + "\n$ PATH=usr/bin env -P /opt/bin codex resume " + uuidB + "\n$ cd /tmp"
		if id, _, _ := matchSessionFromScrollback(laterCdScrollback, "/tmp", sessions); id != "" {
			t.Fatalf("expected lower cd /tmp line to invalidate pane cwd for earlier relative PATH line instead of falling back to A, got %q", id)
		}
	}
}

func TestCodexRoundFortyFiveServiceMoveAndScrollbackFooterCwd(t *testing.T) {
	t.Run("move-session-blocks-on-expired-pi-heartbeat", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		const launchID = "12345678-1234-4321-9876-000000000045"
		const sessID = "12345678-1234-4321-9876-000000000046"
		if err := live.StartDirect(launchID, pid, "pi --extension /state/ax/pi-tui/route.ts --session-id "+launchID); err != nil {
			t.Fatal(err)
		}
		piDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		routeFile := filepath.Join(piDir, strconv.Itoa(pid))
		if err := os.WriteFile(routeFile, []byte(launchID+"\t"+sessID), 0o600); err != nil {
			t.Fatal(err)
		}
		expired := time.Now().Add(-time.Minute)
		if err := os.Chtimes(routeFile, expired, expired); err != nil {
			t.Fatal(err)
		}
		src := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
		dst := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		inv := mux.Inventory{
			Scope:    "tmux:/tmp/r45-move-pi.sock",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				src.Key(): {Location: src, WindowIndex: 1},
				dst.Key(): {Location: dst, WindowIndex: 2},
			},
			Panes: []mux.Pane{{Location: src, ID: "%1", Window: "@1", Locator: "work:1.0", Cmd: "pi", Agent: "pi", PID: pid, Cwd: repo}},
		}
		inv.Finalize(inv.Panes, config.Default().HarnessNames(), config.Default().Harnesses)
		fm := &fakeMux{active: true, inv: inv}
		sess := session.Session{Details: session.Details{ID: sessID, Harness: "pi", Dir: repo, Title: "Pi Work"}}
		cfg := config.Default()
		svc := New(Options{
			Mux:           fm,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
		})
		if _, err := svc.MoveSession(t.Context(), sessID, dst); err == nil {
			t.Fatalf("expected MoveSession to fail closed when Pi heartbeat is expired instead of duplicating, placed=%+v", fm.placed)
		}
		if len(fm.placed) != 0 {
			t.Fatalf("expected MoveSession not to launch duplicate Pi session, got placed=%+v", fm.placed)
		}
	})

	t.Run("scrollback-codex-footer-checks-footer-path-and-effective-cwd", func(t *testing.T) {
		root := t.TempDir()
		repoA := filepath.Join(root, "repo-a")
		repoB := filepath.Join(root, "repo-b")
		if err := os.MkdirAll(repoA, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(repoB, 0o755); err != nil {
			t.Fatal(err)
		}
		sessions := map[string]session.Session{
			"codex-a": {Details: session.Details{ID: "codex-a", Harness: "codex", Dir: repoA, Title: "Review"}},
			"codex-b": {Details: session.Details{ID: "codex-b", Harness: "codex", Dir: repoB, Title: "Review"}},
		}
		afterCd := "gpt-5.4 high · " + repoA + " · Review\n$ cd " + repoB
		if id, _, _ := matchSessionFromScrollback(afterCd, repoB, sessions); id != "" {
			t.Fatalf("expected older footer above cd %s not to restore %s Review session, got %q", repoB, repoB, id)
		}
		mismatchedFooter := "gpt-5.4 high · " + repoA + " · Review"
		if id, _, _ := matchSessionFromScrollback(mismatchedFooter, repoB, sessions); id != "" {
			t.Fatalf("expected footer path %s not to restore %s Review session, got %q", repoA, repoB, id)
		}
		matchedFooter := "gpt-5.4 high · " + repoB + " · Review"
		if id, _, _ := matchSessionFromScrollback(matchedFooter, repoB, sessions); id != "codex-b" {
			t.Fatalf("expected matching footer path %s to restore codex-b, got %q", repoB, id)
		}
		const uuidB = "019bb999-1111-7222-8333-444444444462"
		uuidSessions := map[string]session.Session{
			uuidB: {Details: session.Details{ID: uuidB, Harness: "codex", Dir: repoB, Title: "Review"}},
		}
		if id, _, _ := matchSessionFromScrollback("gpt-5.4 high · "+repoA+" · "+uuidB, repoB, uuidSessions); id != "" {
			t.Fatalf("expected UUID footer naming %s not to restore %s session, got %q", repoA, repoB, id)
		}
		if id, _, _ := matchSessionFromScrollback(uuidB+" · gpt-5.4 high\n$ cd "+repoB, repoB, uuidSessions); id != "" {
			t.Fatalf("expected UUID footer above cd %s not to restore after effectiveCwd invalidation, got %q", repoB, id)
		}
		if id, _, _ := matchSessionFromScrollback("gpt-5.4 high · "+repoB+" · "+uuidB, repoB, uuidSessions); id != uuidB {
			t.Fatalf("expected UUID footer matching %s to restore %s, got %q", repoB, uuidB, id)
		}
	})

	t.Run("service-kill-verifies-live-codex-screen-before-closing", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		const idA = "019aa999-1111-7222-8333-444444444471"
		const idB = "019bb999-1111-7222-8333-444444444472"
		loc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "codex"}
		fm := &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/r46-kill-codex.sock",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
				Panes:    []mux.Pane{{Location: loc, ID: "%5", Window: "@1", Locator: "work:1.0", Cmd: "codex", Agent: "codex", Cwd: repo, PID: 888, Tag: idA, SessionID: idA}},
			},
			screens: map[string]string{
				"%5": "› prompt\n\n──────────────\n  " + idA + " · fixture-model default",
			},
		}
		readCount := 0
		sm := &switchingScreenFakeMux{
			fakeMux: fm,
			onRead: func(target string) (string, error) {
				readCount++
				if readCount >= 2 {
					return "› prompt\n\n──────────────\n  " + idB + " · fixture-model default", nil
				}
				return fm.screens[target], nil
			},
		}
		cfg := config.Default()
		sessA := session.Session{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "A"}}
		svc := New(Options{
			Mux:           sm,
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{sessA} },
		})
		if err := svc.Kill(t.Context(), idA); err == nil {
			t.Fatalf("expected Service.Kill to abort when live Codex screen switched from A to B before CloseWindow, closed=%+v", fm.closed)
		}
		if len(fm.closed) != 0 {
			t.Fatalf("expected CloseWindow not to be called after Codex screen switched, got %+v", fm.closed)
		}
	})
}

type switchingScreenFakeMux struct {
	*fakeMux
	onRead func(string) (string, error)
}

func (m *switchingScreenFakeMux) ReadScreen(target string) (string, error) {
	return m.onRead(target)
}

func TestPlanRestoreFromAndRestoreSafetyEdgeCases(t *testing.T) {
	t.Run("prior-instance-restored-while-current-instance-exited-not-reoffered-and-no-duplicate-claim", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		repo := t.TempDir()
		scope := "tmux:/tmp/restore-edge-safety.sock"
		now := time.Now().UTC()
		priorLoc := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
		curLoc := mux.Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
		curExitedLoc := mux.Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@2", Window: "closed"}

		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				priorLoc.Key(): {
					Location: priorLoc, WindowIndex: 1, LastSeen: now.Add(-time.Hour),
					Agents: []string{"s-restore"}, Latest: []string{"s-restore"},
					Panes: []mux.PaneRecord{
						{PaneIndex: 0, PaneID: "%1", SessionID: "s-restore", Harness: "claude", Cwd: repo, Title: "Restore Me"},
						{PaneIndex: 1, PaneID: "%2", SessionID: "s-restore", Harness: "claude", Cwd: repo, Title: "Duplicate Slot"},
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				curExitedLoc.Key(): {
					Location: curExitedLoc, WindowIndex: 2, LastSeen: now.Add(-time.Minute),
					Agents: []string{"s-exited"}, Latest: []string{"s-exited"},
					Panes: []mux.PaneRecord{
						{PaneIndex: 0, PaneID: "%9", SessionID: "s-exited", Harness: "claude", Cwd: repo, Title: "Exited On Current"},
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		inv := &mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				curLoc.Key(): {Location: curLoc, WindowIndex: 1, Dirs: []string{repo}},
			},
			DeadPanes: []mux.Pane{
				{Location: curLoc, WindowIndex: 1, PaneIndex: 0, ID: "%10", Window: "@1", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 4001, Dead: true},
				{Location: curLoc, WindowIndex: 1, PaneIndex: 1, ID: "%11", Window: "@1", Locator: "work:1.1", Cmd: "zsh", Cwd: repo, PID: 4002, Dead: true},
			},
		}
		cfg := testRestoreConfig(t)
		sessions := []session.Session{
			{Details: session.Details{ID: "s-restore", Harness: "claude", Dir: repo, Title: "Restore Me"}},
			{Details: session.Details{ID: "s-exited", Harness: "claude", Dir: repo, Title: "Exited On Current"}},
		}
		rm := &restoreTestMux{fakeMux: fakeMux{active: true, inv: *inv}}
		svc := New(Options{
			LoadConfig:    func() (config.Config, error) { return cfg, nil },
			Mux:           rm,
			IndexSessions: func(config.Config) []session.Session { return sessions },
			FetchPeer:     onlineEmptyPeerFetcher,
		})
		plan, err := svc.PlanRestoreFrom(context.Background(), cfg, rm, sessions, map[string]string{}, inv, RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("PlanRestoreFrom: %v", err)
		}
		if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "s-restore" || plan.Restorable[0].Action != RestoreInPlace || plan.Restorable[0].PaneID != "%10" || plan.Restorable[0].PanePID != 4001 {
			t.Fatalf("expected exactly one deduplicated in-place restore entry on %%10, got restorable=%+v skipped=%+v", plan.Restorable, plan.Skipped)
		}
		for _, r := range plan.Restorable {
			if r.SessionID == "s-exited" {
				t.Fatalf("current-instance exited session must never be re-offered: %+v", plan.Restorable)
			}
		}
	})

	t.Run("restore-skips-already-live-and-blocks-archived-before-exec", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		repo := t.TempDir()
		scope := "tmux:/tmp/restore-exec-edge.sock"
		now := time.Now().UTC()
		priorLoc1 := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "one"}
		priorLoc2 := mux.Location{Instance: "100:1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "two"}
		curLoc := mux.Location{Instance: "200:2", SessionID: "$1", Session: "work", WindowID: "@9", Window: "shell"}

		if _, err := mux.RememberLocations(mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				priorLoc1.Key(): {
					Location: priorLoc1, WindowIndex: 1, LastSeen: now.Add(-time.Hour),
					Agents: []string{"s-live-race"}, Latest: []string{"s-live-race"},
					Panes: []mux.PaneRecord{{PaneIndex: 0, PaneID: "%1", SessionID: "s-live-race", Harness: "claude", Cwd: repo}},
				},
				priorLoc2.Key(): {
					Location: priorLoc2, WindowIndex: 2, LastSeen: now.Add(-time.Hour),
					Agents: []string{"s-archived"}, Latest: []string{"s-archived"},
					Panes: []mux.PaneRecord{{PaneIndex: 0, PaneID: "%2", SessionID: "s-archived", Harness: "claude", Cwd: repo}},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		cfg := testRestoreConfig(t)
		rm := &restoreTestMux{
			fakeMux: fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    scope,
					Complete: true,
					Windows:  map[string]mux.LocationRecord{curLoc.Key(): {Location: curLoc, WindowIndex: 9}},
					Panes:    []mux.Pane{{Location: curLoc, WindowIndex: 9, PaneIndex: 0, ID: "%10", Window: "@9", Locator: "work:9.0", Cmd: "zsh", Cwd: repo}},
				},
			},
			onRestoreWindow: func(_ mux.Location, a mux.AgentPlacement, _ bool) error {
				if a.Agent == "s-live-race" {
					return mux.ErrAlreadyLive
				}
				return nil
			},
		}
		var indexCalls atomic.Int32
		svc := New(Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			Mux:        rm,
			IndexSessions: func(config.Config) []session.Session {
				// First call plans both; subsequent pre-exec verification sees s-archived flipped to Archived=true.
				archived := indexCalls.Add(1) > 1
				return []session.Session{
					{Details: session.Details{ID: "s-live-race", Harness: "claude", Dir: repo}},
					{Details: session.Details{ID: "s-archived", Harness: "claude", Dir: repo, Archived: archived}},
				}
			},
			FetchPeer: onlineEmptyPeerFetcher,
		})
		res, err := svc.Restore(context.Background(), RestoreOptions{StaggerMS: -1})
		if err != nil {
			t.Fatalf("Restore: %v", err)
		}
		if res.Skipped != 1 || res.Failed != 1 || res.Restored != 0 {
			t.Fatalf("expected 1 skipped (already live) + 1 failed (archived mid-restore), got %+v", res)
		}
		byID := map[string]RestoreOutcome{}
		for _, o := range res.Outcomes {
			byID[o.Entry.SessionID] = o
		}
		if byID["s-live-race"].Status != "skipped" {
			t.Fatalf("expected s-live-race skipped, got %+v", byID["s-live-race"])
		}
		if byID["s-archived"].Status != "error" || !strings.Contains(byID["s-archived"].Error, "archived") {
			t.Fatalf("expected s-archived blocked before exec as archived, got %+v", byID["s-archived"])
		}
	})
}

func TestRestoreAndMoveSSHPeerPolicyMarking(t *testing.T) {
	posixHost := config.Host{Name: "devbox", Transport: "ssh devbox", Shell: "posix"}
	envSSHHost := config.Host{Name: "envbox", Transport: "env FOO=1 ssh envbox", Shell: "posix"}
	pwshHost := config.Host{Name: "winbox", Transport: "ssh winbox", Shell: "pwsh"}
	rawHost := config.Host{Name: "pod", Transport: "kubectl exec -it pod --", RawArgv: true}
	customHost := config.Host{Name: "bridge", Transport: "bridge box", Shell: "posix"}

	hasArgPrefix := func(t *testing.T, cmd, prefix string) bool {
		t.Helper()
		argv := finalShellArgv(cmd)
		if len(argv) == 0 {
			t.Fatalf("failed to parse rendered command %q", cmd)
		}
		for _, a := range argv {
			if strings.HasPrefix(a, prefix) {
				return true
			}
		}
		return false
	}

	for _, tc := range []struct {
		name       string
		host       config.Host
		wantMarker string
		wantMarked bool
	}{
		{"posix ssh", posixHost, "env AX_ORIGIN_CLIENT=ssh:peer ", true},
		{"env wrapped ssh", envSSHHost, "env AX_ORIGIN_CLIENT=ssh:peer ", true},
		{"pwsh ssh", pwshHost, "$env:AX_ORIGIN_CLIENT='ssh:peer'; ", true},
		{"raw_argv kubectl", rawHost, "AX_ORIGIN_CLIENT", false},
		{"custom non-ssh", customHost, "AX_ORIGIN_CLIENT", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{Hosts: []config.Host{tc.host}}
			hostByName := map[string]config.Host{tc.host.Name: tc.host}
			key := tc.host.Name + "/rem-1"
			sess := session.Session{
				Host:    tc.host.Name,
				Details: session.Details{ID: "rem-1", Harness: "codex"},
			}
			entry := RestoreEntry{
				Host:           tc.host.Name,
				SessionID:      key,
				Harness:        "codex",
				RemoteEndpoint: remoteEndpointFingerprint(tc.host),
			}

			// Restore buildRestoreEntryCommand (plain and --yolo) + stability.
			restoreCmd1, _, _, err := buildRestoreEntryCommand(t.Context(), cfg, nil, hostByName, map[string]session.Session{key: sess}, entry)
			if err != nil {
				t.Fatalf("buildRestoreEntryCommand: %v", err)
			}
			restoreCmd2, _, _, err := buildRestoreEntryCommand(t.Context(), cfg, nil, hostByName, map[string]session.Session{key: sess}, entry)
			if err != nil {
				t.Fatalf("buildRestoreEntryCommand repeat: %v", err)
			}
			if restoreCmd1 != restoreCmd2 {
				t.Fatalf("restore command unstable:\n1: %s\n2: %s", restoreCmd1, restoreCmd2)
			}
			if got := hasArgPrefix(t, restoreCmd1, tc.wantMarker); got != tc.wantMarked {
				t.Fatalf("restore cmd = %q, hasArgPrefix(%q)=%v want %v", restoreCmd1, tc.wantMarker, got, tc.wantMarked)
			}

			yoloEntry := entry
			yoloEntry.Yolo = true
			yoloCmd, _, _, err := buildRestoreEntryCommand(t.Context(), cfg, nil, hostByName, map[string]session.Session{key: sess}, yoloEntry)
			if err != nil {
				t.Fatalf("buildRestoreEntryCommand yolo: %v", err)
			}
			if !strings.Contains(yoloCmd, "--yolo") || hasArgPrefix(t, yoloCmd, tc.wantMarker) != tc.wantMarked {
				t.Fatalf("restore yolo cmd = %q", yoloCmd)
			}

			// Move peerMoveCommand + stability.
			moveCmd1, _, _, err := peerMoveCommand(tc.host, sess)
			if err != nil {
				t.Fatalf("peerMoveCommand: %v", err)
			}
			moveCmd2, _, _, err := peerMoveCommand(tc.host, sess)
			if err != nil {
				t.Fatalf("peerMoveCommand repeat: %v", err)
			}
			if moveCmd1 != moveCmd2 {
				t.Fatalf("move command unstable:\n1: %s\n2: %s", moveCmd1, moveCmd2)
			}
			if got := hasArgPrefix(t, moveCmd1, tc.wantMarker); got != tc.wantMarked {
				t.Fatalf("move cmd = %q, hasArgPrefix(%q)=%v want %v", moveCmd1, tc.wantMarker, got, tc.wantMarked)
			}

			// paneRunningSessionProcess matches newly generated commands AND legacy unmarked commands.
			fields, _, err := tc.host.TransportFields(true)
			if err != nil {
				t.Fatalf("TransportFields: %v", err)
			}
			execFields := mux.UnwrapEnvFields(fields)
			ep := mux.RemoteEndpointTag(tc.host)
			legacyStart := renderExecArgv(append(slices.Clone(fields), tc.host.AXWords("attach", "rem-1", "--args", "")...))

			for _, startCase := range []struct {
				label string
				start string
			}{
				{"restore", restoreCmd1},
				{"move", moveCmd1},
				{"legacy", legacyStart},
			} {
				lp := mux.Pane{
					ID:       "%1",
					Cmd:      execFields[0],
					Start:    startCase.start,
					Endpoint: ep,
				}
				if !paneRunningSessionProcess(lp, key, nil, nil, nil, hostByName) {
					t.Errorf("paneRunningSessionProcess missed %s command: %s", startCase.label, startCase.start)
				}
			}

			// Spoofed env marker or wrong session ID must not match.
			if tc.wantMarked {
				spoof := renderExecArgv(append(slices.Clone(fields), "env FOO=1 'ax'", "'attach'", "'rem-1'"))
				lp := mux.Pane{ID: "%2", Cmd: execFields[0], Start: spoof, Endpoint: ep}
				if paneRunningSessionProcess(lp, key, nil, nil, nil, hostByName) {
					t.Errorf("paneRunningSessionProcess matched spoofed env: %s", spoof)
				}
			}
			wrongLP := mux.Pane{ID: "%3", Cmd: execFields[0], Start: restoreCmd1, Endpoint: ep}
			if paneRunningSessionProcess(wrongLP, tc.host.Name+"/rem-2", nil, nil, nil, hostByName) {
				t.Errorf("paneRunningSessionProcess matched wrong session ID")
			}
		})
	}
}

package service

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestParseAndAssembleTmuxTargetLayout(t *testing.T) {
	raw := strings.Join([]string{
		"%10\t0\t0\t100\t50\t201\t50\t0\t1\tclaude\t/work/ax\tClaude\tsess-1\t0",
		"%11\t101\t0\t100\t50\t201\t50\t0\t0\tzsh\t/work/ax\tzsh\t\t0",
	}, "\n")
	parsed := parseTmuxWindowPanes(raw)
	if len(parsed) != 2 {
		t.Fatalf("parsed %d panes, want 2", len(parsed))
	}
	if parsed[0].PaneID != "%10" || parsed[0].Width != 100 || !parsed[0].Active || parsed[1].Left != 101 {
		t.Fatalf("unexpected parsed panes: %+v", parsed)
	}

	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "main", WindowID: "@5", Window: "ax"}
	snap := Snapshot{
		Mux: "tmux",
		Sessions: []SessionView{{
			Details: session.Details{ID: "sess-1", Harness: "claude", Title: "Refactor mux"},
			PaneID:  "%10",
		}},
	}
	layout := assembleTmuxTargetLayout(config.Default(), snap, loc, "main / ax", nil, parsed, "")
	if !layout.Controllable || layout.WindowWidth != 201 || layout.WindowHeight != 50 {
		t.Fatalf("unexpected layout envelope: %+v", layout)
	}
	if layout.ActivePaneID != "%10" || len(layout.Panes) != 2 {
		t.Fatalf("unexpected layout panes: %+v", layout.Panes)
	}
	if layout.Panes[0].Kind != "agent" || layout.Panes[0].SessionID != "sess-1" || layout.Panes[0].Harness != "claude" {
		t.Fatalf("pane 0 should resolve to agent sess-1: %+v", layout.Panes[0])
	}
	if layout.Panes[1].Kind != "shell" || layout.Panes[1].Cmd != "zsh" {
		t.Fatalf("pane 1 should resolve to shell: %+v", layout.Panes[1])
	}
}

func TestTargetActionDispatchAndDormantFallback(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origRunner := tmuxQueryRunner
	origLookPath := tmuxLookPath
	defer func() {
		tmuxQueryRunner = origRunner
		tmuxLookPath = origLookPath
	}()
	tmuxLookPath = func(string) (string, error) { return "/usr/bin/tmux", nil }

	var calls [][]string
	paneList := "%10\t0\t0\t200\t50\t200\t50\t0\t1\tclaude\t/tmp\tClaude\tsess-1\t0\n"
	targetList := "$1\t@5\t%10\n"
	tmuxQueryRunner = func(_ context.Context, _ string, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		if len(args) >= 2 && args[1] == "list-panes" {
			if slices.Contains(args, "#{session_id}\t#{window_id}\t#{pane_id}") {
				return []byte(targetList), nil
			}
			return []byte(paneList), nil
		}
		if len(args) >= 1 && args[0] == "split-window" {
			paneList = "%10\t0\t0\t99\t50\t200\t50\t0\t0\tclaude\t/tmp\tClaude\tsess-1\t0\n%11\t100\t0\t100\t50\t200\t50\t0\t1\tzsh\t/tmp\tzsh\t\t0\n"
			targetList = "$1\t@5\t%10\n$1\t@5\t%11\n"
			return []byte("%11\n"), nil
		}
		if len(args) >= 1 && args[0] == "kill-pane" {
			paneList = ""
			targetList = ""
			return nil, nil
		}
		return nil, nil
	}

	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "main", WindowID: "@5", Window: "ax"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:" + filepath.Join(t.TempDir(), "mux"),
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:    []mux.Pane{{ID: "%10", SessionID: "sess-1", Locator: "main:5.0", Location: loc, Cmd: "claude"}},
		},
	}
	now := time.Now().UTC()
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "sess-1", Harness: "claude", Title: "Live", Last: now}},
				{Details: session.Details{ID: "sess-dormant", Harness: "codex", Title: "Dormant", Last: now.Add(-time.Hour)}},
			}
		},
	})

	ctx := context.Background()

	// Dormant session resolves cleanly to a single-pane Target surface.
	dormant, err := svc.SessionTargetLayout(ctx, "sess-dormant")
	if err != nil {
		t.Fatalf("SessionTargetLayout(dormant): %v", err)
	}
	if dormant.Live || len(dormant.Panes) != 1 || dormant.Panes[0].Kind != "agent" || dormant.Panes[0].SessionID != "sess-dormant" {
		t.Fatalf("unexpected dormant target layout: %+v", dormant)
	}

	// Split side-by-side dispatches real tmux split-window -h and returns 2 panes.
	afterSplit, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   "%10",
		Action:   "split_h",
	})
	if err != nil {
		t.Fatalf("TargetAction(split_h): %v", err)
	}
	if len(afterSplit.Panes) != 2 || afterSplit.ActivePaneID != "%11" {
		t.Fatalf("expected 2 panes with %%11 active after split_h, got %+v", afterSplit)
	}

	fm.inv.Panes = append(fm.inv.Panes, mux.Pane{ID: "%11", Location: loc, Cmd: "zsh"})
	// Resize dispatches resize-pane -R 5.
	if _, err := svc.TargetAction(ctx, TargetActionOptions{
		Location:  toTargetLocation(loc),
		PaneID:    "%10",
		Action:    "resize_pane",
		Direction: "right",
		Amount:    5,
	}); err != nil {
		t.Fatalf("TargetAction(resize_pane): %v", err)
	}

	// Close last pane reports Closed: true cleanly.
	afterClose, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   "%11",
		Action:   "close_pane",
	})
	if err != nil {
		t.Fatalf("TargetAction(close_pane): %v", err)
	}
	if !afterClose.Closed {
		t.Fatalf("expected Closed=true when last pane killed, got %+v", afterClose)
	}

	sawSplit := false
	sawResize := false
	for _, argv := range calls {
		if len(argv) >= 2 && argv[0] == "split-window" && argv[1] == "-h" {
			sawSplit = true
		}
		if len(argv) >= 5 && argv[0] == "resize-pane" && argv[3] == "-R" && argv[4] == "5" {
			sawResize = true
		}
	}
	if !sawSplit || !sawResize {
		t.Fatalf("expected split-window -h and resize-pane -R 5 in calls: %v", calls)
	}
}

func TestResolvePaneStreamAndClosePaneRejectInvalidOrForeignPanes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origRun, origLook := tmuxQueryRunner, tmuxLookPath
	t.Cleanup(func() {
		tmuxQueryRunner = origRun
		tmuxLookPath = origLook
	})
	tmuxLookPath = func(string) (string, error) { return "/usr/bin/tmux", nil }
	killed := false
	tmuxQueryRunner = func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
		if len(args) >= 2 && args[0] == "-u" && args[1] == "list-panes" {
			if slices.Contains(args, "#{session_id}\t#{window_id}\t#{pane_id}") {
				return []byte("$1\t@5\t%10\n"), nil
			}
			return []byte("%10\t0\t0\t120\t40\t120\t40\t0\t1\tclaude\t/repo\tLive\tsess-1\t0\n"), nil
		}
		if len(args) > 0 && args[0] == "kill-pane" {
			killed = true
		}
		return []byte(""), nil
	}

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "main", WindowID: "@5", Window: "dev"}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:" + filepath.Join(t.TempDir(), "mux"),
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, Panes: []mux.Pane{{ID: "%10", Location: loc}}}},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	ctx := context.Background()

	// Control-mode command injection payloads must be rejected.
	for _, badPane := range []string{"%10\nrun-shell id", "%10; kill-server", "not-a-pane", "%"} {
		if _, err := svc.ResolvePaneStream(ctx, loc, badPane); err == nil {
			t.Fatalf("ResolvePaneStream accepted unsafe pane_id %q", badPane)
		}
	}
	// Valid syntax %99 that does not belong to window @5 must be rejected.
	if _, err := svc.ResolvePaneStream(ctx, loc, "%99"); err == nil {
		t.Fatalf("ResolvePaneStream accepted pane %%99 not in window @5")
	}
	// Valid member %10 succeeds.
	cfg, err := svc.ResolvePaneStream(ctx, loc, "%10")
	if err != nil || cfg.PaneID != "%10" {
		t.Fatalf("ResolvePaneStream(%%10) = %+v, %v", cfg, err)
	}
	// close_pane on foreign pane %99 must fail without executing kill-pane.
	if _, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   "%99",
		Action:   "close_pane",
	}); err == nil {
		t.Fatalf("TargetAction(close_pane) accepted foreign pane %%99")
	}
	if killed {
		t.Fatalf("kill-pane executed for unverified foreign pane")
	}
}

func TestStaleTmuxOwnershipRejectedBeforeQuery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TMUX", "/foreign,1,0")
	oldRun, oldLook := tmuxQueryRunner, tmuxLookPath
	t.Cleanup(func() { tmuxQueryRunner, tmuxLookPath = oldRun, oldLook })
	tmuxLookPath = func(string) (string, error) { return "tmux", nil }
	tmuxQueryRunner = func(context.Context, string, string, ...string) ([]byte, error) {
		t.Fatal("unverified tmux query")
		return nil, nil
	}
	loc := mux.Location{SessionID: "$1", WindowID: "@1", Instance: "42:100"}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:/verified", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return config.Default(), nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	ctx := t.Context()
	for _, inst := range []string{"", "42:99", "tmux::42:100", "/foreign", "herdr::42:100", "/verified"} {
		stale := loc
		stale.Instance = inst
		if _, err := svc.TargetLayout(ctx, stale); err == nil {
			t.Fatal("layout accepted", inst)
		}
		if _, err := svc.ResolvePaneStream(ctx, stale, "%4"); err == nil {
			t.Fatal("stream accepted", inst)
		}
		if _, err := svc.PlanLocationTerminal(ctx, stale); err == nil {
			t.Fatal("PTY accepted", inst)
		}
		for _, action := range []string{"split_h", "close_pane", "resize_pane", "zoom_pane", "focus_pane", "swap_pane", "next_layout", "new_target"} {
			if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(stale), Action: action, Direction: "right", PaneID: "%4"}); err == nil {
				t.Fatal(action, inst)
			}
		}
	}
	if _, err := svc.ResolvePaneStream(ctx, loc, "other::%4"); err == nil {
		t.Fatal("foreign pane owner")
	}
	delete(fm.inv.Windows, loc.Key())
	if _, err := svc.TargetLayout(ctx, loc); err == nil {
		t.Fatal("closed target")
	}
	if _, err := svc.FinalizeSessionTerminal(ctx, TerminalPlan{location: loc, paneID: "%4"}); err == nil {
		t.Fatal("closed during upgrade")
	}
}

func TestNonControllableMultiSessionTargetLayoutPreservesRequestedSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tab := mux.Location{SessionID: "dev", Session: "dev", WindowID: "1", Window: "main"}
	now := time.Now().UTC().Truncate(time.Second)
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "zellij:",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				tab.Key(): {Location: tab, Agents: []string{"sess-a", "sess-b"}},
			},
			Panes: []mux.Pane{
				{ID: "dev/terminal_1", Locator: "dev:main.1", Location: tab, SessionID: "sess-a", Tag: "sess-a", Cmd: "claude"},
				{ID: "dev/terminal_2", Locator: "dev:main.2", Location: tab, SessionID: "sess-b", Tag: "sess-b", Cmd: "claude"},
			},
			LiveSessions: map[string]mux.Pane{
				"sess-a": {ID: "dev/terminal_1", Locator: "dev:main.1", Location: tab, SessionID: "sess-a", Tag: "sess-a", Cmd: "claude"},
				"sess-b": {ID: "dev/terminal_2", Locator: "dev:main.2", Location: tab, SessionID: "sess-b", Tag: "sess-b", Cmd: "claude"},
			},
		},
	}
	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "sess-a", Harness: "claude", Title: "Alpha", Last: now}},
				{Details: session.Details{ID: "sess-b", Harness: "claude", Title: "Beta", Last: now}},
			}
		},
	})
	layout, err := svc.SessionTargetLayout(t.Context(), "sess-b")
	if err != nil {
		t.Fatalf("SessionTargetLayout(sess-b): %v", err)
	}
	if layout.Controllable {
		t.Fatalf("expected non-controllable layout for zellij tab")
	}
	if layout.ActivePaneID != "dev/terminal_2" || len(layout.Panes) != 1 || layout.Panes[0].SessionID != "sess-b" {
		t.Fatalf("SessionTargetLayout(sess-b) switched session: %+v", layout)
	}
}

func TestSnapshotExposesHookEventTimestampsAndUnread(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	t1 := t0.Add(30 * time.Second)
	tab := mux.Location{SessionID: "dev", Session: "dev", WindowID: "1", Window: "main"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "zellij:",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				tab.Key(): {Location: tab, Agents: []string{"sess-hook"}},
			},
			Panes: []mux.Pane{
				{ID: "dev/terminal_1", Locator: "dev:main.1", Location: tab, SessionID: "sess-hook", Tag: "sess-hook", Cmd: "claude"},
			},
			LiveSessions: map[string]mux.Pane{
				"sess-hook": {ID: "dev/terminal_1", Locator: "dev:main.1", Location: tab, SessionID: "sess-hook", Tag: "sess-hook", Cmd: "claude"},
			},
		},
	}
	if err := state.WriteHook("sess-hook", "blocked"); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details:    session.Details{ID: "sess-hook", Harness: "claude", Title: "Needs input", Last: t0},
				LastOpened: t1,
			}}
		},
	})
	snap, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Sessions) != 1 {
		t.Fatalf("got %d sessions, want 1", len(snap.Sessions))
	}
	sv := snap.Sessions[0]
	if !sv.Unread || sv.Waiting != "input" || sv.StoppedAt.IsZero() || !sv.StoppedAt.After(sv.LastOpened) {
		t.Fatalf("expected unread waiting=input with stopped_at > last_opened, got %+v", sv)
	}
}

func TestTargetActionBatchesTmuxAndRechecksOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	origRunner, origLook, origBatch := tmuxQueryRunner, tmuxLookPath, forceTmuxBatch
	t.Cleanup(func() {
		tmuxQueryRunner = origRunner
		tmuxLookPath = origLook
		forceTmuxBatch = origBatch
	})
	tmuxLookPath = func(string) (string, error) { return "/usr/bin/tmux", nil }
	forceTmuxBatch = true

	var calls [][]string
	panePresent := true
	paneRow := "%10\t0\t0\t120\t40\t120\t40\t1\t1\tclaude\t/tmp\tClaude\tsess-1\t0\n"
	tmuxQueryRunner = func(_ context.Context, _, _ string, args ...string) ([]byte, error) {
		calls = append(calls, slices.Clone(args))
		if slices.Contains(args, "#{session_id}\t#{window_id}\t#{pane_id}") {
			if !panePresent {
				return []byte("$1\t@5\t%20\n"), nil
			}
			return []byte("$1\t@5\t%10\n"), nil
		}
		return []byte(paneRow), nil
	}

	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "main", WindowID: "@5", Window: "ax"}
	cm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:" + filepath.Join(t.TempDir(), "mux"),
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:    []mux.Pane{{ID: "%10", SessionID: "sess-1", Locator: "main:5.0", Location: loc, Cmd: "claude"}},
		},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
		Mux:           cm,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	ctx := context.Background()
	if _, err := svc.Snapshot(ctx, ListOptions{IncludeArchived: true}); err != nil {
		t.Fatal(err)
	}

	lay1, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "zoom_pane"})
	if err != nil || !lay1.Zoomed {
		t.Fatalf("first zoom_pane: %+v %v", lay1, err)
	}
	callsAfterFirst := len(calls)

	lay2, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "resize_pane", Direction: "right", Amount: 4})
	if err != nil || len(lay2.Panes) != 1 {
		t.Fatalf("second resize_pane: %+v %v", lay2, err)
	}
	if len(calls)-callsAfterFirst != 2 {
		t.Fatalf("expected live verify + 1 batched tmux invocation for resize_pane, got %d: %v", len(calls)-callsAfterFirst, calls[callsAfterFirst:])
	}
	batched := calls[callsAfterFirst+1]
	if !slices.Contains(batched, ";") || !slices.Contains(batched, "resize-pane") || !slices.Contains(batched, "list-panes") {
		t.Fatalf("expected batched resize-pane ; list-panes, got %v", batched)
	}
	cm.inv.Panes[0].Managed = true
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "zoom_pane"}); err == nil {
		t.Fatal("reused stale permission after shell attached to AX")
	}
	cm.inv.Panes[0].Managed = false
	panePresent = false
	beforeMoved := len(calls)
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%10", Action: "resize_pane", Direction: "right", Amount: 2}); err == nil {
		t.Fatalf("expected moved pane %%10 to be rejected immediately")
	}
	for _, c := range calls[beforeMoved:] {
		if slices.Contains(c, "resize-pane") {
			t.Fatalf("moved pane must never receive resize-pane: %v", c)
		}
	}
	if _, err := svc.TargetAction(ctx, TargetActionOptions{Location: toTargetLocation(loc), PaneID: "%99", Action: "zoom_pane"}); err == nil {
		t.Fatalf("expected foreign pane %%99 to be rejected")
	}
}

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

type fakeMux struct {
	mu       sync.Mutex
	active   bool
	inv      mux.Inventory
	screens  map[string]string
	focused  []string
	opened   []string
	sent     []string
	closed   []string
	closeErr error
	placed   []mux.Location
	interrup []string
}

func (f *fakeMux) Active() bool     { return f.active }
func (f *fakeMux) HasWindows() bool { return f.active }
func (f *fakeMux) Panes() []mux.Pane {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.inv.Panes)
}
func (f *fakeMux) Inventory() (mux.Inventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.inv, nil
}
func (f *fakeMux) Focus(w string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.focused = append(f.focused, w)
	return nil
}
func (f *fakeMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opened = append(f.opened, sessionID+":"+cmd)
	return nil
}
func (f *fakeMux) Send(sessionID, text string, enter bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sessionID+":"+text)
	return nil
}
func (f *fakeMux) Interrupt(sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrup = append(f.interrup, sessionID)
	return nil
}
func (f *fakeMux) PaneTail(string, int) string     { return "" }
func (f *fakeMux) MoveWindow(string, string) error { return nil }
func (f *fakeMux) ReadScreen(target string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.screens[target], nil
}
func (f *fakeMux) CloseWindow(sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = append(f.closed, sessionID)
	return f.closeErr
}
func (f *fakeMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.placed = append(f.placed, dst)
	return dst, nil
}

func TestServiceSnapshotSearchActionsAndEvents(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	transcriptPath := filepath.Join(workDir, "sess-1.jsonl")
	if err := os.WriteFile(transcriptPath, []byte(`{"type":"user","message":{"role":"user","content":"fix adapter timeout bug"},"timestamp":"2026-12-13T10:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	var mu sync.Mutex
	curSessions := []session.Session{
		{
			Details: session.Details{
				ID:      "sess-1",
				Harness: "claude",
				Title:   "Fix adapter timeout",
				Dir:     workDir,
				Model:   "claude-sonnet-4",
				Last:    now,
			},
			Format:    "claude",
			File:      transcriptPath,
			TurnState: "working",
			TurnAt:    now,
		},
		{
			Details: session.Details{
				ID:      "sess-2",
				Harness: "codex",
				Title:   "Write docs",
				Dir:     workDir,
				Last:    now.Add(-time.Hour),
			},
			Format: "codex",
		},
	}

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:test-service",
			Complete: true,
			Origin:   loc,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"sess-1"}}},
			Panes:    []mux.Pane{{ID: "%1", SessionID: "sess-1", Locator: "work:1.0", Location: loc, Cmd: "claude"}},
			LiveSessions: map[string]mux.Pane{
				"sess-1": {ID: "%1", SessionID: "sess-1", Locator: "work:1.0", Location: loc, Cmd: "claude"},
			},
		},
	}

	var permCalls []string
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(curSessions)
		},
		SetPermissions: func(_ context.Context, _ config.Config, _ mux.Multiplexer, s session.Session, mode string) error {
			permCalls = append(permCalls, s.ID+":"+mode)
			return nil
		},
		PollInterval: 30 * time.Millisecond,
	})

	ctx := context.Background()
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Sessions) != 2 || snap.Sessions[0].ID != "sess-1" || snap.Sessions[0].State != state.Live {
		t.Fatalf("unexpected snapshot sessions: %+v", snap.Sessions)
	}
	if len(snap.Locations) != 1 || !snap.Locations[0].Live || !snap.Locations[0].Origin {
		t.Fatalf("unexpected snapshot locations: %+v", snap.Locations)
	}

	// Search by transcript phrase.
	hits, err := svc.Search(ctx, "adapter timeout", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "sess-1" {
		t.Fatalf("Search: hits=%+v err=%v", hits, err)
	}

	// Focus, Send, Permissions, UpdateMeta, Launch, Resume, Kill.
	if err := svc.Focus(ctx, "sess-1"); err != nil || len(fm.focused) != 1 {
		t.Fatalf("Focus: err=%v focused=%v", err, fm.focused)
	}
	if err := svc.Send(ctx, SendOptions{ID: "sess-1", Text: "proceed", Enter: true}); err != nil || len(fm.sent) != 1 {
		t.Fatalf("Send: err=%v sent=%v", err, fm.sent)
	}
	if err := svc.SetPermissions(ctx, "sess-1", "on"); err != nil || !slices.Equal(permCalls, []string{"sess-1:on"}) {
		t.Fatalf("SetPermissions: err=%v calls=%v", err, permCalls)
	}
	newName := "Renamed"
	if err := svc.UpdateMeta(ctx, "sess-2", MetaPatch{Name: &newName, AddLabels: []string{"env=dev"}}); err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}
	launched, err := svc.Launch(ctx, LaunchOptions{Harness: "claude", Dir: workDir, Yolo: true})
	if err != nil || launched.ID == "" || !strings.Contains(fm.opened[len(fm.opened)-1], "--dangerously-skip-permissions") {
		t.Fatalf("Launch: res=%+v opened=%v err=%v", launched, fm.opened, err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: "sess-2", Yolo: true}); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if err := svc.Kill(ctx, "sess-1"); err != nil || len(fm.closed) != 1 {
		t.Fatalf("Kill: err=%v closed=%v", err, fm.closed)
	}

	// EventHub: initial snapshot + live transition to needs_input.
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, unsub := svc.Subscribe(subCtx)
	defer unsub()

	select {
	case ev := <-ch:
		if ev.Type != EventSnapshot || ev.Snapshot == nil {
			t.Fatalf("expected initial snapshot event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial snapshot event")
	}

	mu.Lock()
	curSessions[0].TurnState = "blocked"
	curSessions[0].TurnAt = time.Now().UTC().Add(time.Second)
	mu.Unlock()
	svc.NotifyRefresh()

	select {
	case ev := <-ch:
		if ev.Type != EventSessionNeedsInput || ev.SessionID != "sess-1" {
			t.Fatalf("expected session.needs_input event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session.needs_input event")
	}
}

func TestServiceTurnsAndSendUnlinkedNativePane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	loc := mux.Location{SessionID: "$1", Session: "main", WindowID: "@9", Window: "agy"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope: "tmux:test",
			Panes: []mux.Pane{{
				ID:       "%9",
				Window:   "@9",
				Locator:  "main:9.0",
				Cmd:      "agy",
				Cwd:      t.TempDir(),
				Location: loc,
			}},
			Windows: map[string]mux.LocationRecord{
				loc.Key(): {Location: loc},
			},
			Complete: true,
		},
		screens: map[string]string{
			"%9": "──────────────\nHello from agy\n\n\n──────────────\nReady for input\n",
		},
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Harnesses: []config.Harness{{Name: "agy", Format: "antigravity"}},
			}, nil
		},
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	ctx := context.Background()
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Sessions) != 1 || !strings.HasPrefix(snap.Sessions[0].ID, "pane-") {
		t.Fatalf("expected one native pane session, got %+v", snap.Sessions)
	}
	nativeID := snap.Sessions[0].ID

	turns, err := svc.Turns(ctx, nativeID, 20, true)
	if err != nil {
		t.Fatalf("Turns(native): %v", err)
	}
	if len(turns) != 1 || turns[0].Role != "screen" || turns[0].Text != "Hello from agy\n\nReady for input" {
		t.Fatalf("unexpected cleaned turns: %+v", turns)
	}

	if err := svc.Send(ctx, SendOptions{ID: nativeID, Text: "status?", Enter: true}); err != nil {
		t.Fatalf("Send(native): %v", err)
	}
	if !slices.Equal(fm.sent, []string{"%9:status?"}) {
		t.Fatalf("sent = %v, want [%%9:status?]", fm.sent)
	}
}

func TestResolveColumnLayoutHonorsColumnDefaultsAndUIPrefs(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("TMUX", "")
	t.Setenv("ZELLIJ", "")

	// 1. [[column]] presets in config.toml should enable status & yolo and apply widths.
	yes := true
	no := false
	cfg := config.Config{
		ColumnDefaults: []config.ColumnDefault{
			{Key: "status", Visible: &yes, Width: 12},
			{Key: "yolo", Visible: &yes, Width: 4},
			{Key: "dir", Visible: &no},
		},
	}
	cols, widths := resolveColumnLayout(cfg)
	if !slices.Contains(cols, "status") || !slices.Contains(cols, "yolo") {
		t.Fatalf("ColumnDefaults missing status/yolo: %v", cols)
	}
	if slices.Contains(cols, "dir") {
		t.Fatalf("ColumnDefaults failed to hide dir: %v", cols)
	}
	if widths["status"] != 12 || widths["yolo"] != 4 {
		t.Fatalf("ColumnDefaults widths not applied: %v", widths)
	}

	// 2. Saved ui.json column preferences take precedence over config defaults.
	uiPath := filepath.Join(stateDir, "ax", "ui.json")
	if err := os.MkdirAll(filepath.Dir(uiPath), 0o700); err != nil {
		t.Fatal(err)
	}
	uiJSON := `{"columns":[{"key":"status","visible":true,"width":14},{"key":"yolo","visible":true,"width":3},{"key":"harness","visible":true,"width":10},{"key":"name","visible":true,"width":32},{"key":"dir","visible":false,"width":20}]}`
	if err := os.WriteFile(uiPath, []byte(uiJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cols2, widths2 := resolveColumnLayout(config.Config{})
	wantPrefix := []string{"status", "yolo", "harness", "name"}
	if len(cols2) < len(wantPrefix) || !slices.Equal(cols2[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("ui.json order not preserved: got %v, want prefix %v", cols2, wantPrefix)
	}
	if slices.Contains(cols2, "dir") {
		t.Fatalf("ui.json failed to hide dir: %v", cols2)
	}
	if widths2["status"] != 14 || widths2["name"] != 32 {
		t.Fatalf("ui.json widths not preserved: %v", widths2)
	}
}

func TestServiceKillPropagatesMuxErrorAndPreservesHook(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Now().UTC()
	fm := &fakeMux{active: true, closeErr: errors.New("tmux kill-window refused")}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s-kill", Harness: "claude", Last: now}}}
		},
	})
	if err := state.WriteHook("s-kill", "working"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Kill(context.Background(), "s-kill"); err == nil {
		t.Fatalf("Kill succeeded even though mux.CloseWindow failed")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ax", "hookstate", "s-kill")); err != nil {
		t.Fatalf("failed Kill removed live hook state: %v", err)
	}
}

func TestServiceLaunchPlacesExactChildTargetAndQuotesArgs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	fm := &fakeMux{active: true}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	childLoc := TargetLocation{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@7", Window: "api"}
	res, err := svc.Launch(context.Background(), LaunchOptions{
		Harness:  "claude",
		Dir:      dir,
		Model:    "opus-4",
		Location: &childLoc,
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fm.placed) != 1 || fm.placed[0].WindowID != "@7" || fm.placed[0].SessionID != "$1" {
		t.Fatalf("Launch did not place into exact child Target @7: placed=%+v opened=%v", fm.placed, fm.opened)
	}
	if res.Location == nil || res.Location.WindowID != "@7" {
		t.Fatalf("Launch result location = %+v, want @7", res.Location)
	}

	// Verify buildLaunchCommand passes --model and quotes extra args safely.
	cfg := config.Default()
	cmd, err := buildLaunchCommand(cfg, config.Harness{Name: "custom", Launch: "tool --dir {dir} {args}"}, dir, "nid", "gpt-5", false, []string{"$(whoami)", "a b"})
	if err != nil {
		t.Fatalf("buildLaunchCommand: %v", err)
	}
	if !strings.Contains(cmd, "--model") || !strings.Contains(cmd, "'$(whoami)'") || !strings.Contains(cmd, "'a b'") {
		t.Fatalf("unsafe or missing model/quoting in launch command: %s", cmd)
	}
}

func TestServiceLockSessionSerializesSameIDAndCleansUp(t *testing.T) {
	svc := New(Options{})
	var active atomic.Int32
	var maxActive atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := svc.lockSession("sess-shared")
			defer unlock()
			cur := active.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			active.Add(-1)
		}()
	}
	wg.Wait()
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("max concurrent holders for same session = %d, want 1", got)
	}
	svc.sessLockMu.Lock()
	remaining := len(svc.sessLocks)
	svc.sessLockMu.Unlock()
	if remaining != 0 {
		t.Fatalf("lock map leaked %d entries after unlock", remaining)
	}
}

func TestCanonicalSessionMutationsAndVisits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	ctx := t.Context()
	const id = "shared"
	local := session.Session{Details: session.Details{ID: id, Harness: "claude", Last: time.Now().Add(-time.Minute)}}
	peer := local
	peer.Host = "peer"
	peer.Title = "remote"
	fm := &fakeMux{active: true}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { cfg := config.Default(); cfg.Mux = "tmux"; return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			local.LastOpened = meta.OpenedAt(id)
			return []session.Session{peer, local}
		},
		SetPermissions: func(_ context.Context, _ config.Config, _ mux.Multiplexer, s session.Session, _ string) error {
			if s.Host != "" {
				t.Fatal("bare ID resolved to peer")
			}
			return nil
		},
	})
	if err := svc.SetPermissions(ctx, id, "on"); err != nil {
		t.Fatal(err)
	}
	key := session.Key(peer)
	_, moveErr := svc.MoveSession(ctx, key, mux.Location{SessionID: "$1"})
	_, convertErr := svc.Convert(ctx, ConvertOptions{ID: key, To: "codex"})
	_, termErr := svc.PlanSessionTerminal(ctx, key, TerminalOptions{})
	for name, err := range map[string]error{
		"kill": svc.Kill(ctx, key), "focus": svc.Focus(ctx, key), "send": svc.Send(ctx, SendOptions{ID: key, Text: "bad"}),
		"permissions": svc.SetPermissions(ctx, key, "on"), "update": svc.UpdateMeta(ctx, key, MetaPatch{}),
		"resume": svc.Resume(ctx, ResumeOptions{ID: key}), "visit": svc.Touch(ctx, key),
		"convert": convertErr, "terminal": termErr, "move": moveErr,
	} {
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(fm.closed)+len(fm.placed)+len(fm.opened)+len(fm.sent) != 0 || !meta.OpenedAt(id).IsZero() {
		t.Fatal("mutated local Session")
	}
	layout, err := svc.SessionTargetLayout(ctx, key)
	if err != nil || layout.Controllable || layout.Panes[0].SessionID != key || layout.Label != "remote" {
		t.Fatal(layout, err)
	}
	if err := state.WriteHook(id, "blocked"); err != nil {
		t.Fatal(err)
	}
	if err := svc.Touch(ctx, id); err != nil {
		t.Fatal(err)
	}
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil || len(snap.Sessions) != 2 || !state.Blocked(id) || snap.MuxControls["tmux"] != mux.Controls("tmux") {
		t.Fatal(snap, err)
	}
	for _, sv := range snap.Sessions {
		if sv.Host == "" && (sv.Key != id || sv.Unread || sv.LastOpened.IsZero()) || sv.Host != "" && (sv.Key != key || !sv.Unread) {
			t.Fatal(sv)
		}
	}
}

func TestUnreadEventPrecedence(t *testing.T) {
	now := time.Now()
	sess := session.Session{Details: session.Details{Last: now.Add(-time.Minute)}, LastOpened: now}
	for _, tc := range []struct {
		rt   state.Runtime
		want bool
	}{
		{state.Runtime{TerminalAt: now.Add(time.Second), Done: true}, true},
		{state.Runtime{StoppedAt: now.Add(time.Second), Waiting: "input"}, true},
		{state.Runtime{TerminalAt: now, StoppedAt: now.Add(time.Second)}, false},
		{state.Runtime{Activity: state.Working, TerminalAt: now.Add(time.Second)}, false},
		{state.Runtime{Activity: state.Working, Failed: true, TerminalAt: now.Add(time.Second)}, true},
	} {
		if sessionUnread(sess, tc.rt) != tc.want {
			t.Fatal(tc)
		}
	}
}

func TestMoveSessionRequiresUnownedWriter(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	fm := &fakeMux{active: true}
	sess := session.Session{Details: session.Details{ID: "saved", Harness: "claude", Subagent: true}}
	root := t.TempDir()
	t.Setenv("GROK_HOME", root)
	cfg := config.Default()
	config.ResolveStores(&cfg, nil)
	svc := New(Options{
		Mux:           fm,
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{sess} },
	})
	dst := mux.Location{SessionID: "$1", WindowID: "@1"}
	reject := func() {
		t.Helper()
		if _, err := svc.MoveSession(t.Context(), sess.ID, dst); err == nil || len(fm.placed) > 0 {
			t.Fatal("placed a duplicate", err)
		}
	}
	reject()
	sess.Subagent = false
	fm.inv.Panes = []mux.Pane{{SessionID: sess.ID, Locator: "work:0.0"}}
	reject()
	fm.inv.Panes = nil
	if err := live.StartDirect(sess.ID, os.Getpid(), "test"); err != nil {
		t.Fatal(err)
	}
	reject()
	sess.ID, sess.Harness = "11111111-2222-4333-8444-555555555555", "grok"
	pid := os.Getpid()
	owner := fmt.Sprintf(`[{"session_id":%q,"pid":%d,"pid_start":%d}]`, sess.ID, pid, live.ProcessStartedAt(pid).UnixMicro())
	path := filepath.Join(root, "active_sessions.json")
	if err := os.WriteFile(path, []byte(owner), 0600); err != nil {
		t.Fatal(err)
	}
	reject()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MoveSession(t.Context(), sess.ID, dst); err != nil || len(fm.placed) != 1 {
		t.Fatal("unowned Session was not placed", err)
	}
}

func TestSendUsesCodexFooterPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	loc := mux.Location{SessionID: "$0", WindowID: "@1"}
	p := mux.Pane{ID: "tmux::%4", Agent: "codex", Locator: "tmux:work:1.0", Location: loc}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}, Panes: []mux.Pane{p}}, screens: map[string]string{p.ID: "› prompt\n\n──────────────\n  " + id + " · fixture-model default"}}
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return config.Default(), nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "codex"}}}
	}})
	if err := svc.Send(t.Context(), SendOptions{ID: id, Text: "status", Interrupt: true}); err != nil || !slices.Equal(fm.interrup, []string{p.ID}) || !slices.Equal(fm.sent, []string{p.ID + ":status"}) {
		t.Fatal(err, fm.interrup, fm.sent)
	}
}

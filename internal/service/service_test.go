package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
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
	inv := f.inv
	inv.Panes = slices.Clone(inv.Panes)
	inv.Windows = maps.Clone(inv.Windows)
	for k, rec := range inv.Windows {
		rec.Agents = slices.Clone(rec.Agents)
		rec.Latest = slices.Clone(rec.Latest)
		inv.Windows[k] = rec
	}
	return inv, nil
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

func TestNativePiReadsSavedMarkdownAndKeepsOriginalTarget(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	loc := mux.Location{SessionID: "$1", WindowID: "@9", Window: "pi"}
	pane := mux.Pane{ID: "%9", Locator: "work:9.0", Cmd: "pi", Agent: "pi", Cwd: dir, Location: loc}
	fm := &fakeMux{active: true, inv: mux.Inventory{
		Scope: "tmux:test", Complete: true, Panes: []mux.Pane{pane},
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
	}}
	saved := session.Session{Details: session.Details{ID: "10000000-0000-4000-8000-000000000004", Harness: "pi", Dir: dir}, File: filepath.Join(dir, "pi.jsonl")}
	const first = "The first full paragraph explains how the new layout keeps the original reading position."
	const second = "The second paragraph shows the latest estimates with the original measurements intact."
	markdown := strings.Replace(first, "full paragraph", "**full paragraph**", 1) + "\n\n" + strings.Replace(second, "latest estimates", "**latest estimates**", 1)
	data := fmt.Sprintf(`{"type":"message","message":{"role":"user","content":"Explain this report"}}
{"type":"message","message":{"role":"assistant","content":[{"type":"text","text":%q}]}}`, markdown)
	if err := os.WriteFile(saved.File, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Harnesses: []config.Harness{{Name: "pi", Format: "pi"}}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        fm, IndexSessions: func(config.Config) []session.Session { return []session.Session{saved} },
	})
	fm.screens = map[string]string{"%9": first + "\n" + second}
	snap, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var nativeID string
	for _, row := range snap.Sessions {
		if strings.HasPrefix(row.ID, "pane-") {
			nativeID = row.ID
		}
	}
	if nativeID == "" {
		t.Fatal("missing native Pi pane")
	}
	turns, err := svc.Turns(t.Context(), nativeID, 20, true)
	if err != nil || len(turns) != 2 || turns[1].Role != "assistant" || turns[1].Text != markdown || svc.CanonicalSessionKey(nativeID) != nativeID {
		t.Fatalf("expected saved Pi messages without routing changes, got %v, %v", turns, err)
	}
	fm.inv.Panes[0].SessionVerified = true
	fm.inv.Panes[0].SessionID = saved.ID
	fm.screens = nil
	turns, err = svc.Turns(t.Context(), nativeID, 1, false)
	if err != nil || len(turns) != 1 || turns[0].Text != markdown {
		t.Fatalf("verified identity should work without a screen, got %v, %v", turns, err)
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

func TestOMPKillRejectsReplacedPane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "10000000-0000-4000-8000-000000000001"
	for _, saved := range []bool{false, true} {
		var rows []session.Session
		if saved {
			rows = []session.Session{{Details: session.Details{ID: id, Harness: "omp"}}}
		}
		for _, binding := range []string{"", id} {
			m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Complete: true, Panes: []mux.Pane{{
				ID: "%1", Locator: "test:1.0", Cmd: "cat", Tag: id, SessionID: binding,
				Location: mux.Location{SessionID: "$1", WindowID: "@1"},
			}}}}
			svc := New(Options{
				LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
				Mux:           m,
				IndexSessions: func(config.Config) []session.Session { return rows },
			})
			if err := svc.Kill(t.Context(), id); !errors.Is(err, ErrNotFound) || len(m.closed) != 0 {
				t.Fatalf("saved=%t binding=%q: err=%v closed=%v", saved, binding, err, m.closed)
			}
		}
	}
}

func TestServiceKillPropagatesMuxErrorAndPreservesHook(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	now := time.Now().UTC()
	fm := &fakeMux{active: true, closeErr: errors.New("tmux kill-window refused"), inv: mux.Inventory{Panes: []mux.Pane{{
		ID: "%1", SessionID: "s-kill", Cmd: "claude", Locator: "work:1.0", Location: mux.Location{SessionID: "$1", WindowID: "@1"},
	}}}}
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
	if err := svc.Kill(context.Background(), "s-kill"); !errors.Is(err, fm.closeErr) {
		t.Fatalf("Kill did not return mux.CloseWindow error: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "ax", "hookstate", "s-kill")); err != nil {
		t.Fatalf("failed Kill removed live hook state: %v", err)
	}
}

func TestDelegateSessionRequiresVerifiedLaunchIdentity(t *testing.T) {
	launch := LaunchResult{ID: "019b01de-801a-7654-a241-06f3456789ab", Harness: "codex", Dir: t.TempDir()}
	pane := mux.Pane{
		ID: "%3", Agent: "codex", Tag: launch.ID, Cwd: launch.Dir, Title: "worker",
		SessionID: "019b01de-801a-7654-a241-06f3456789ac", SessionVerified: true,
		Location: mux.Location{Instance: "1", SessionID: "$1", WindowID: "@2"},
	}
	unverified, other, synthetic, conflicting := pane, pane, pane, pane
	unverified.SessionVerified = false
	other.Tag = "another-launch"
	synthetic.SessionID = "pane-00112233445566778899aabb"
	conflicting.ID, conflicting.SessionID = "%4", "019b01de-801a-7654-a241-06f3456789ad"
	for _, panes := range [][]mux.Pane{{unverified, other, synthetic}, {pane, conflicting}} {
		fm := &fakeMux{active: true, inv: mux.Inventory{Panes: panes}}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, err := waitForDelegateSession(ctx, fm, config.Default(), launch); err == nil || got.SessionID != "" {
			t.Fatalf("resolved unverifiable worker: %+v, %v", got, err)
		}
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
		t.Fatalf("Launch did not place into exact child Location @7: placed=%+v opened=%v", fm.placed, fm.opened)
	}
	if res.Location == nil || res.Location.WindowID != "@7" {
		t.Fatalf("Launch result location = %+v, want @7", res.Location)
	}

	// Verify buildLaunchCommand passes --model and quotes extra args safely.
	cfg := config.Default()
	launch, err := buildLaunchCommand(t.Context(), cfg, config.Harness{Name: "custom", Launch: "tool --dir {dir} {args}"}, harness.LaunchPlanOptions{
		Dir: dir, NewID: "nid", Model: "gpt-5", Args: []string{"$(whoami)", "a b"},
	}, false)
	if err != nil {
		t.Fatalf("buildLaunchCommand: %v", err)
	}
	cmd := launch.command
	if strings.Contains(cmd, "__ax_run") {
		commands, err := shell.Commands(cmd)
		if err != nil || len(commands) == 0 {
			t.Fatalf("invalid managed invocation: %v", err)
		}
		argv := commands[len(commands)-1]
		cmd = argv[len(argv)-1]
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
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) {
		cfg := config.Default()
		cfg.Mux = "tmux"
		cfg.Hosts = []config.Host{{Name: peer.Host}}
		return cfg, nil
	},
		IndexSessions: func(config.Config) []session.Session {
			local.LastOpened = meta.OpenedAt(id)
			return []session.Session{local}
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
	svc.peers.entries[peer.Host] = &peerSnapshot{
		sessions: []session.Session{peer}, runtimes: map[string]state.Runtime{key: {Waiting: "input"}},
		nextRefresh: time.Now().Add(time.Hour),
	}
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
		{state.Runtime{Activity: state.Working, Failed: true, TerminalAt: now.Add(time.Second)}, false},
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

func TestServiceGroupPlacement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Mux = "tmux"
	row := session.Session{Details: session.Details{
		ID: "11111111-2222-4333-8444-555555555555", Harness: "claude", Dir: dir,
		Labels: []string{"team=review", "project=widgets", "off=disabled"},
	}}
	for _, tc := range []struct {
		key, target, resume, launch string
	}{
		{"", "", "", ""},
		{"off", "", "", ""},
		{"team", "", "review", ""},
		{"missing", "", "", ""},
		{"project", "", "widgets", filepath.Base(dir)},
		{"project", "manual", "manual", "manual"},
	} {
		cfg.MuxGroup = tc.key
		m := &forkTestMux{}
		svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
		if err := svc.Resume(t.Context(), ResumeOptions{ID: row.ID, Target: tc.target, NoFocus: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Launch(t.Context(), LaunchOptions{Harness: "claude", Dir: dir, Target: tc.target}); err != nil {
			t.Fatal(err)
		}
		if len(m.opened) != 2 || m.opened[0].target != tc.resume || m.opened[1].target != tc.launch || m.opened[0].focus || m.opened[1].focus {
			t.Fatalf("placement %+v: %+v", tc, m.opened)
		}
	}
}

func TestRecentResumeRequiresConfirmedOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "11111111-2222-4333-8444-555555555555"
	row := session.Session{Details: session.Details{ID: id, Dir: t.TempDir(), Harness: "claude"}}
	m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Complete: true, Windows: map[string]mux.LocationRecord{}}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{row} }})
	resume := func(background bool) error {
		return svc.Resume(t.Context(), ResumeOptions{ID: id, NoFocus: background})
	}
	if err := resume(false); err != nil || len(m.opened) != 1 {
		t.Fatalf("initial open: %v, %v", m.opened, err)
	}
	owner := mux.Pane{ID: "%1", Locator: "work:1.0", Cmd: "claude", SessionID: id, Tag: id, SessionVerified: true, Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	tag, shell, dead, rejected, switched, unverified, other := owner, owner, owner, owner, owner, owner, owner
	tag.SessionID, tag.SessionVerified = "", false
	shell.Cmd, dead.Dead = "zsh", true
	rejected.Cmd, rejected.SessionVerified = "cat", false
	switched.SessionID = "22222222-2222-4333-8444-555555555555"
	unverified.SessionVerified = false
	other.ID, other.Locator = "%2", "work:2.0"
	for _, panes := range [][]mux.Pane{nil, {tag}, {shell}, {dead}, {rejected}, {switched}, {unverified}, {owner, other}} {
		m.inv.Panes = panes
		if err := resume(false); err == nil || len(m.opened) != 1 || len(m.focused) != 0 {
			t.Fatalf("unconfirmed %v: err=%v opened=%v focused=%v", panes, err, m.opened, m.focused)
		}
		if err := resume(true); err != nil || len(m.opened) != 1 || len(m.focused) != 0 {
			t.Fatalf("background duplicate: err=%v opened=%v focused=%v", err, m.opened, m.focused)
		}
	}
	m.inv.Panes = []mux.Pane{switched, other}
	if err := resume(false); err != nil || len(m.opened) != 1 || !slices.Equal(m.focused, []string{other.ID}) {
		t.Fatalf("fresh owner: err=%v opened=%v focused=%v", err, m.opened, m.focused)
	}
}

func TestConcurrentWebMessagesResumeOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	transcript := filepath.Join(t.TempDir(), "fixture.jsonl")
	const id = "10000000-0000-4000-8000-000000000001"
	p := mux.Pane{ID: "%1", Locator: "work:1.0", Agent: "pi", Cmd: "pi", Tag: id, SessionID: id, SessionVerified: true, Location: mux.Location{SessionID: "$1", WindowID: "@1"}}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: t.TempDir(), Windows: map[string]mux.LocationRecord{}}}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "herdr", nil
	svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "pi"}, File: transcript}}
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	want := []SendOptions{
		{ID: id, RequestID: "10000000-0000-4000-8000-000000000002", Text: "first", Enter: true, ResumeIfStopped: true},
		{ID: id, RequestID: "10000000-0000-4000-8000-000000000003", Text: "second", Enter: true, ResumeIfStopped: true},
	}
	done := make(chan error, 3)
	for _, opt := range []SendOptions{want[0], want[1], want[0]} {
		go func() { done <- svc.Send(ctx, opt) }()
	}
	for {
		fm.mu.Lock()
		if len(fm.opened) > 0 {
			fm.inv.Panes = []mux.Pane{p}
			fm.mu.Unlock()
			break
		}
		fm.mu.Unlock()
		select {
		case err := <-done:
			t.Fatalf("send finished before opening a pane: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	for range 3 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(fm.sent)
	if len(fm.opened) != 1 || !slices.Equal(fm.sent, []string{"%1:first", "%1:second"}) || len(fm.focused) != 0 {
		t.Fatal(fm.opened, fm.sent, fm.focused)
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

func TestCodexSessionOperationsRespectReconciledOwner(t *testing.T) {
	const oldID = "01900000-0000-7000-8000-000000000001"
	const currentID = "01900000-0000-7000-8000-000000000002"
	originalRun, originalLook := tmuxQueryRunner, tmuxLookPath
	t.Cleanup(func() { tmuxQueryRunner, tmuxLookPath = originalRun, originalLook })
	tmuxLookPath = func(string) (string, error) { return "tmux", nil }
	tmuxQueryRunner = func(context.Context, string, string, ...string) ([]byte, error) {
		return []byte("$1\t@4\t%7\n"), nil
	}
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%t", indexed), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			loc := mux.Location{Instance: "test", SessionID: "$1", WindowID: "@4"}
			p := mux.Pane{ID: "%7", Locator: "work:4.0", Agent: "codex", SessionID: oldID, Tag: oldID, Location: loc}
			fm := &fakeMux{active: true, inv: mux.Inventory{
				Scope: "tmux:" + filepath.Join(t.TempDir(), "mux"), Panes: []mux.Pane{p},
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{oldID}}},
			}, screens: map[string]string{p.ID: "startup"}}
			rows := []session.Session{{Details: session.Details{ID: oldID, Harness: "codex"}}}
			if indexed {
				rows = append(rows, session.Session{Details: session.Details{ID: currentID, Harness: "codex"}})
			}
			svc := New(Options{Mux: fm, LoadConfig: func() (config.Config, error) {
				return config.Config{Mux: "tmux", Harnesses: []config.Harness{{Name: "codex", Format: "codex"}}}, nil
			}, IndexSessions: func(config.Config) []session.Session { return rows }})
			ctx := t.Context()
			plan, err := svc.PlanSessionTerminal(ctx, oldID, TerminalOptions{})
			if err != nil || plan.paneID != p.ID {
				t.Fatal(plan, err)
			}
			fm.inv.Panes[0].StatusAt = time.Now().Add(time.Second)
			fm.screens[p.ID] = "› prompt\n\n──────────────\n  " + currentID + " · fixture-model default"
			if _, err := svc.FinalizeSessionTerminal(ctx, plan); err == nil {
				t.Error("attached stale plan after thread switch")
			}
			if stale, err := svc.PlanSessionTerminal(ctx, oldID, TerminalOptions{}); err == nil && !stale.NeedsTmuxResume {
				t.Error("attached stale Session")
			}
			if err := svc.Send(ctx, SendOptions{ID: oldID, Text: "status", Interrupt: true}); !errors.Is(err, ErrNotFound) {
				t.Errorf("stale send: %v", err)
			}
			if err := svc.Kill(ctx, oldID); !errors.Is(err, ErrNotFound) {
				t.Errorf("stale kill: %v", err)
			}
			if len(fm.closed)+len(fm.interrup)+len(fm.sent) != 0 {
				t.Error("acted on stale pane")
			}
			if indexed {
				if plan, err := svc.PlanSessionTerminal(ctx, currentID, TerminalOptions{}); err != nil || plan.paneID != p.ID {
					t.Fatal(plan, err)
				}
				if err := svc.Kill(ctx, currentID); err != nil || !slices.Equal(fm.closed, []string{p.ID}) {
					t.Fatal(err, fm.closed)
				}
			}
		})
	}
}

func TestRememberedTargetPrefersSurvivingLatest(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	latest := mux.Location{Instance: "test", SessionID: "$1", WindowID: "@2"}
	old := latest
	old.WindowID = "@1"
	inv := mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{latest.Key(): {Location: latest}}}
	_, err := mux.EditLocationHistory(inv.Scope, func(records map[string]mux.LocationRecord) bool {
		records[old.Key()] = mux.LocationRecord{Location: old, Agents: []string{"id"}}
		records[latest.Key()] = mux.LocationRecord{Location: latest, Agents: []string{"id"}, Latest: []string{"id"}}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rememberedTarget(&inv, "id"); err != nil || got != latest {
		t.Fatal(got, err)
	}
}

func TestSessionUnreadRequiresEvent(t *testing.T) {
	sess := session.Session{Details: session.Details{Last: time.Now()}}
	for _, rt := range []state.Runtime{{}, {State: state.Live}, {Done: true}, {Failed: true}, {StoppedAt: sess.Last}, {Waiting: "other"}} {
		if sessionUnread(sess, rt) {
			t.Errorf("unexpected unread: %+v", rt)
		}
	}
	for _, rt := range []state.Runtime{{Waiting: "input"}, {Waiting: "auth", Activity: state.Working}, {State: state.Live, StoppedAt: sess.Last}, {Failed: true, TerminalAt: sess.Last}} {
		if !sessionUnread(sess, rt) {
			t.Errorf("missing unread: %+v", rt)
		}
	}
	data, err := json.Marshal(SessionView{})
	if err != nil || !strings.Contains(string(data), `"unread":false`) {
		t.Fatal(string(data), err)
	}
}

func TestSessionEventFields(t *testing.T) {
	for _, changed := range []SessionView{
		{Details: session.Details{Model: "new"}}, {Effort: "high"}, {Details: session.Details{Cost: 1}}, {Details: session.Details{HasCost: true}}, {Unread: true},
	} {
		events := diffSnapshots(&Snapshot{Sessions: []SessionView{{}}}, &Snapshot{Sessions: []SessionView{changed}})
		if len(events) != 1 || events[0].Type != EventSessionUpdated {
			t.Errorf("missed change: %+v", changed)
		}
	}
}

func TestRegisteredPeerEnablesHostColumn(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := hostreg.Register(hostreg.Record{Name: "fixture"}); err != nil {
		t.Fatal(err)
	}
	cols, _ := resolveColumnLayout(config.Config{})
	if !slices.Contains(cols, "host") {
		t.Fatal(cols)
	}
}

func TestServiceAdapterDirHelper(t *testing.T) {
	dir := os.Getenv("AX_TEST_ADAPTER_DIR")
	if dir == "" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	for {
		var req struct {
			ID     int64
			Method string
		}
		if err := in.Decode(&req); err != nil {
			return
		}
		var result any
		switch req.Method {
		case adapter.MethodDescribe:
			result = adapter.DescribeResponse{ProtocolVersion: adapter.ProtocolVersion, Capabilities: []adapter.Capability{adapter.CapLaunch, adapter.CapResume}}
		case adapter.MethodHarnessPlanLaunch, adapter.MethodHarnessPlanResume:
			result = adapter.LaunchPlan{Argv: []string{"fixture", req.Method}, Dir: dir}
		default:
			t.Fatalf("unexpected adapter request %s", req.Method)
		}
		if err := out.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Fatal(err)
		}
	}
}

type placementMux struct {
	*fakeMux
	dirs []string
}

func (m *placementMux) Open(dir, title, cmd, id, target string, focus bool) error {
	m.dirs = append(m.dirs, dir)
	m.inv.Panes = []mux.Pane{{ID: "%1", Tag: id, Cmd: "fixture", Location: mux.Location{SessionID: "$1", WindowID: "@1"}}}
	return nil
}

func (m *placementMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	m.dirs = append(m.dirs, req.Dir)
	return dst, nil
}

func (m *placementMux) RestoreWindow(dst mux.Location, req mux.AgentPlacement, focus bool) error {
	m.dirs = append(m.dirs, req.Dir)
	return nil
}

func TestServiceHonorsExternalAdapterDirectory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(adapter.CloseAll)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, custom := t.TempDir(), t.TempDir()
	cfg := config.Config{Harnesses: []config.Harness{{Name: "fixture", Format: "adapter:fixture"}}, Adapters: []config.Adapter{{
		Name: "fixture", Kind: adapter.KindHarness, Exec: []string{exe, "-test.run=^TestServiceAdapterDirHelper$"},
		Env: map[string]string{"AX_TEST_ADAPTER_DIR": custom}, TimeoutMS: 5000,
	}}}
	m := &placementMux{fakeMux: &fakeMux{active: true, inv: mux.Inventory{Scope: "fixture"}}}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{
			{Details: session.Details{ID: "resume", Harness: "fixture", Dir: dir}},
			{Details: session.Details{ID: "move", Harness: "fixture", Dir: dir}},
			{Details: session.Details{ID: "restore", Harness: "fixture", Dir: dir}},
		}
	}})
	ctx := t.Context()
	res, err := svc.Launch(ctx, LaunchOptions{Harness: "fixture", Dir: dir})
	if err != nil || res.Dir != custom {
		t.Fatal(res, err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: "resume"}); err != nil {
		t.Fatal(err)
	}
	dst := mux.Location{SessionID: "$1", WindowID: "@1"}
	if _, err := svc.MoveSession(ctx, "move", dst); err != nil {
		t.Fatal(err)
	}
	_, err = mux.EditLocationHistory(m.inv.Scope, func(records map[string]mux.LocationRecord) bool {
		records[dst.Key()] = mux.LocationRecord{Location: dst, Agents: []string{"restore"}, Latest: []string{"restore"}}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: "restore", RestoreTarget: true}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.dirs, []string{custom, custom, custom, custom}) {
		t.Fatal(m.dirs)
	}
}

func TestListSessionsResolvesAntigravityContextWindowAndCost(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{Harnesses: []config.Harness{{Name: "agy", Format: "antigravity"}}}
	svc := New(Options{
		Mux:        &fakeMux{active: false},
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{
					Details: session.Details{
						ID:         "agy-1",
						Harness:    "agy",
						Model:      "gemini-4-neon-xhigh",
						InTok:      100000,
						OutTok:     10000,
						CacheReadT: 400000,
						CtxTok:     500000,
					},
					Effort: "xhigh",
				},
			}
		},
	})
	resp, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Sessions) != 1 {
		t.Fatalf("sessions = %+v", resp.Sessions)
	}
	sv := resp.Sessions[0]
	if !sv.HasCtx || sv.CtxPct != 48 || sv.CtxWindow != 1048576 {
		t.Fatalf("agy context = (has_ctx=%v pct=%d win=%d), want (true, 48, 1048576)", sv.HasCtx, sv.CtxPct, sv.CtxWindow)
	}
	if !sv.HasCost || sv.Cost <= 0 {
		t.Fatalf("agy cost = (has_cost=%v cost=%v), want > 0", sv.HasCost, sv.Cost)
	}
	if sv.Effort != "xhigh" {
		t.Fatalf("agy effort = %q, want xhigh", sv.Effort)
	}
}

type checkedSendFakeMux struct {
	fakeMux
	screenErr error
	onSend    func()
}

func (m *checkedSendFakeMux) ReadScreen(target string) (string, error) {
	if m.screenErr != nil {
		return "", m.screenErr
	}
	return m.fakeMux.ReadScreen(target)
}

func (m *checkedSendFakeMux) SendChecked(target, expectedSessionID, text string, enter bool, verify mux.PaneVerifier) error {
	if m.onSend != nil {
		m.onSend()
	}
	p, ok := mux.SessionPane(m.inv.Panes, target)
	if !ok {
		return fmt.Errorf("pane %q not found", target)
	}
	if verify != nil {
		if err := verify(p); err != nil {
			return err
		}
	}
	return m.fakeMux.Send(target, text, enter)
}

func (m *checkedSendFakeMux) InterruptChecked(target, expectedSessionID string, verify mux.PaneVerifier) error {
	if m.onSend != nil {
		m.onSend()
	}
	p, ok := mux.SessionPane(m.inv.Panes, target)
	if !ok {
		return fmt.Errorf("pane %q not found", target)
	}
	if verify != nil {
		if err := verify(p); err != nil {
			return err
		}
	}
	return m.fakeMux.Interrupt(target)
}

func TestSendSwitchedCodexThreadSucceedsThroughCheckedSender(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const oldID = "01900000-0000-7000-8000-000000000101"
	const curID = "01900000-0000-7000-8000-000000000102"
	loc := mux.Location{Instance: "100:1", SessionID: "$0", WindowID: "@1"}
	p := mux.Pane{ID: "%7", Cmd: "codex", Agent: "codex", SessionID: oldID, Tag: oldID, Locator: "work:1.0", Location: loc}
	cm := &checkedSendFakeMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   t.TempDir(),
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{p},
			},
			screens: map[string]string{
				p.ID: "› prompt\n\n──────────────\n  " + curID + " · fixture-model default",
			},
		},
	}
	svc := New(Options{
		Mux:        cm,
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: oldID, Harness: "codex"}},
				{Details: session.Details{ID: curID, Harness: "codex"}},
			}
		},
	})
	if err := svc.Send(t.Context(), SendOptions{ID: curID, Text: "status", Enter: true, Interrupt: true}); err != nil {
		t.Fatalf("expected send to switched Codex thread %s to succeed: %v", curID, err)
	}
	if !slices.Equal(cm.interrup, []string{"%7"}) || !slices.Equal(cm.sent, []string{"%7:status"}) {
		t.Fatalf("unexpected delivery: interrup=%v sent=%v", cm.interrup, cm.sent)
	}
	if err := svc.Send(t.Context(), SendOptions{ID: oldID, Text: "stale", Enter: true}); err == nil {
		t.Fatal("expected send to old thread after Codex thread switch to fail")
	}

	cm.sent = nil
	cm.screens[p.ID] = "Approve command? [y/n]"
	if err := svc.Send(t.Context(), SendOptions{ID: oldID, Text: "y", Enter: true}); err == nil || len(cm.sent) != 0 {
		t.Fatalf("expected Codex approval prompt without footer to reject old thread send, err=%v sent=%v", err, cm.sent)
	}
	cm.screens[p.ID] = "Welcome to Codex"
	if err := svc.Send(t.Context(), SendOptions{ID: oldID, Text: "hi", Enter: true}); err == nil || len(cm.sent) != 0 {
		t.Fatalf("expected Codex home screen without footer to reject old thread send, err=%v sent=%v", err, cm.sent)
	}
	cm.screenErr = errors.New("capture-pane failed")
	if err := svc.Send(t.Context(), SendOptions{ID: oldID, Text: "hi", Enter: true}); err == nil || len(cm.sent) != 0 {
		t.Fatalf("expected Codex ReadScreen failure to reject send, err=%v sent=%v", err, cm.sent)
	}
	cm.screenErr = nil
	cm.inv.Panes[0].SessionVerified = true
	cm.inv.Panes[0].SessionID = curID
	cm.screens[p.ID] = "Approve command? [y/n]"
	if err := svc.Send(t.Context(), SendOptions{ID: curID, Text: "y", Enter: true}); err != nil || !slices.Equal(cm.sent, []string{"%7:y"}) {
		t.Fatalf("expected FD-verified standalone Codex approval prompt to succeed for active thread, err=%v sent=%v", err, cm.sent)
	}
	cm.sent = nil
	cm.screenErr = errors.New("capture-pane failed")
	if err := svc.Send(t.Context(), SendOptions{ID: curID, Text: "y", Enter: true}); err == nil || len(cm.sent) != 0 {
		t.Fatalf("expected ReadScreen failure to reject even FD-verified Codex pane, err=%v sent=%v", err, cm.sent)
	}

	nativeLoc := mux.Location{Instance: "100:1", SessionID: "$0", WindowID: "@2"}
	piPane := mux.Pane{ID: "%9", Cmd: "pi", Agent: "pi", PID: 500, Locator: "work:2.0", Location: nativeLoc}
	nativeMux := &checkedSendFakeMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   t.TempDir(),
				Windows: map[string]mux.LocationRecord{nativeLoc.Key(): {Location: nativeLoc}},
				Panes:   []mux.Pane{piPane},
			},
			screens: map[string]string{"%9": "pi ready"},
		},
	}
	nativeSvc := New(Options{
		Mux:           nativeMux,
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	snap, err := nativeSvc.Snapshot(t.Context(), ListOptions{})
	if err != nil || len(snap.Sessions) != 1 || !strings.HasPrefix(snap.Sessions[0].ID, "pane-") {
		t.Fatalf("expected one native Pi session, snap=%+v err=%v", snap.Sessions, err)
	}
	nativeID := snap.Sessions[0].ID
	nativeMux.onSend = func() {
		nativeMux.inv.Panes[0].Cmd = "claude"
		nativeMux.inv.Panes[0].Agent = "claude"
		nativeMux.inv.Panes[0].PID = 600
		nativeMux.inv.Panes[0].SessionID = "claude-replacement"
		nativeMux.inv.Panes[0].Tag = "claude-replacement"
	}
	if err := nativeSvc.Send(t.Context(), SendOptions{ID: nativeID, Text: "do not hit claude", Enter: true}); err == nil || len(nativeMux.sent) != 0 {
		t.Fatalf("expected native Pi send to reject replacement Claude process, err=%v sent=%v", err, nativeMux.sent)
	}

	codexNativeLoc := mux.Location{Instance: "100:1", SessionID: "$0", WindowID: "@3"}
	codexNativePane := mux.Pane{ID: "%11", Cmd: "codex", Agent: "codex", PID: 700, Locator: "work:3.0", Location: codexNativeLoc}
	codexNativeMux := &checkedSendFakeMux{
		fakeMux: fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:   t.TempDir(),
				Windows: map[string]mux.LocationRecord{codexNativeLoc.Key(): {Location: codexNativeLoc}},
				Panes:   []mux.Pane{codexNativePane},
			},
			screens: map[string]string{"%11": "Welcome to Codex"},
		},
	}
	codexNativeSvc := New(Options{
		Mux:        codexNativeMux,
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: curID, Harness: "codex"}}}
		},
	})
	snapCodex, err := codexNativeSvc.Snapshot(t.Context(), ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var nativeCodexID string
	for _, s := range snapCodex.Sessions {
		if strings.HasPrefix(s.ID, "pane-") {
			nativeCodexID = s.ID
		}
	}
	if nativeCodexID == "" {
		t.Fatalf("expected native codex pane- session, got %+v", snapCodex.Sessions)
	}
	codexNativeMux.onSend = func() {
		codexNativeMux.screens["%11"] = "› prompt\n\n──────────────\n  " + curID + " · fixture-model default"
	}
	if err := codexNativeSvc.Send(t.Context(), SendOptions{ID: nativeCodexID, Text: "do not cross into thread B", Enter: true}); err == nil || len(codexNativeMux.sent) != 0 {
		t.Fatalf("expected native Codex send to reject thread switch into %s, err=%v sent=%v", curID, err, codexNativeMux.sent)
	}
}

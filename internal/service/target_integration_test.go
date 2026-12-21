//go:build !windows

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func startEphemeralTmux(t *testing.T) (socket string, run func(args ...string) string) {
	t.Helper()
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	dir, err := os.MkdirTemp("/tmp", "ax-svc-it-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket = filepath.Join(dir, "tmux.sock")

	run = func(args ...string) string {
		t.Helper()
		full := append([]string{"-S", socket, "-f", "/dev/null"}, args...)
		cmd := exec.Command(tmuxBin, full...)
		cmd.Env = filteredEnv(os.Environ(), "TMUX", "TMUX_PANE")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	// Start server in an isolated socket; skip cleanly if sandbox blocks Unix sockets.
	initCmd := exec.Command(tmuxBin, "-S", socket, "-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "main", "-x", "120", "-y", "40", "/bin/sh")
	initCmd.Env = filteredEnv(os.Environ(), "TMUX", "TMUX_PANE")
	if out, err := initCmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "operation not permitted") || strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("tmux socket blocked in sandbox: %s", strings.TrimSpace(string(out)))
		}
		t.Fatalf("start ephemeral tmux: %v\n%s", err, string(out))
	}
	t.Cleanup(func() {
		killCmd := exec.Command(tmuxBin, "-S", socket, "kill-server")
		killCmd.Env = filteredEnv(os.Environ(), "TMUX", "TMUX_PANE")
		_ = killCmd.Run()
	})

	t.Setenv("TMUX", socket+",1,0")
	t.Setenv("TMUX_PANE", run("list-panes", "-t", "work:main", "-F", "#{pane_id}"))
	return socket, run
}

func filteredEnv(env []string, drop ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		skip := false
		for _, k := range drop {
			if strings.HasPrefix(kv, k+"=") {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

func TestRealTmuxTargetLayoutAndActions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, run := startEphemeralTmux(t)

	metaOut := run("list-panes", "-t", "work:main", "-F", "#{session_id}\t#{window_id}\t#{pane_id}\t#{pid}:#{start_time}")
	parts := strings.Split(metaOut, "\t")
	if len(parts) != 4 {
		t.Fatalf("unexpected tmux pane metadata: %q", metaOut)
	}
	sid, wid, pid := parts[0], parts[1], parts[2]

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux:           mux.New("tmux"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	loc := mux.Location{Instance: parts[3], SessionID: sid, Session: "work", WindowID: wid, Window: "main"}
	ctx := context.Background()

	// 1. Initial single-pane layout
	layout, err := svc.TargetLayout(ctx, loc)
	if err != nil {
		t.Fatalf("TargetLayout: %v", err)
	}
	if !layout.Controllable || len(layout.Panes) != 1 || layout.Panes[0].PaneID != pid {
		t.Fatalf("unexpected initial layout: %+v", layout)
	}

	snapshot := func(n int) Snapshot {
		t.Helper()
		snap, err := svc.Snapshot(ctx, ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, lv := range snap.Locations {
			if lv.Key == loc.Key() && lv.PaneCount == n && lv.WindowLayout != "" {
				return snap
			}
		}
		t.Fatalf("missing layout with %d panes: %+v", n, snap.Locations)
		return Snapshot{}
	}
	before := snapshot(1)

	// 2. Split side-by-side (split_h) -> 2 real panes
	afterSplit, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   pid,
		Action:   "split_h",
	})
	if err != nil {
		t.Fatalf("TargetAction(split_h): %v", err)
	}
	if len(afterSplit.Panes) != 2 {
		t.Fatalf("panes after split_h = %d, want 2", len(afterSplit.Panes))
	}

	split := snapshot(2)
	if events := diffSnapshots(&before, &split); len(events) != 1 || events[0].Type != EventLocationUpdated {
		t.Fatal(events)
	}

	// 3. Zoom and unzoom active pane
	zoomed, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   afterSplit.ActivePaneID,
		Action:   "zoom_pane",
	})
	if err != nil || !zoomed.Zoomed {
		t.Fatalf("TargetAction(zoom_pane): zoomed=%v err=%v", zoomed.Zoomed, err)
	}
	zoom := snapshot(2)
	if events := diffSnapshots(&split, &zoom); len(events) != 1 || events[0].Type != EventLocationUpdated {
		t.Fatal(events)
	}
	unzoomed, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   afterSplit.ActivePaneID,
		Action:   "zoom_pane",
	})
	if err != nil || unzoomed.Zoomed {
		t.Fatalf("TargetAction(unzoom): zoomed=%v err=%v", unzoomed.Zoomed, err)
	}

	// 4. Close the split pane -> back to 1 real pane
	afterClose, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		PaneID:   afterSplit.ActivePaneID,
		Action:   "close_pane",
	})
	if err != nil {
		t.Fatalf("TargetAction(close_pane): %v", err)
	}
	if len(afterClose.Panes) != 1 {
		t.Fatalf("panes after close_pane = %d, want 1", len(afterClose.Panes))
	}

	// 5. Create new sibling Target (new_target) -> 2 windows in session work
	newTgt, err := svc.TargetAction(ctx, TargetActionOptions{
		Location: toTargetLocation(loc),
		Action:   "new_target",
	})
	if err != nil {
		t.Fatalf("TargetAction(new_target): %v", err)
	}
	if len(newTgt.Siblings) < 2 {
		t.Fatalf("siblings after new_target = %d, want >= 2", len(newTgt.Siblings))
	}
}

func TestRealTmuxConcurrentResumeDoesNotDuplicateWindow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, run := startEphemeralTmux(t)

	sessDir := t.TempDir()
	const sessID = "11111111-2222-4333-8444-555555555555"
	cfg := config.Default()
	cfg.Mux = "tmux"
	cfg.Harnesses = []config.Harness{
		{
			Name:       "sleep",
			Format:     "custom",
			ResumeArgv: []string{"sleep", "30"},
		},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("tmux"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: sessID, Harness: "sleep", Dir: sessDir, Name: "Concurrent"}},
			}
		},
	})

	beforeWins := len(strings.Split(run("list-windows", "-a", "-F", "#{window_id}"), "\n"))

	var wg sync.WaitGroup
	errs := make([]error, 3)
	for i := range 3 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = svc.Resume(context.Background(), ResumeOptions{ID: sessID, NoFocus: true})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Resume goroutine %d failed: %v", i, err)
		}
	}

	// Wait briefly for panes to settle and assert ONLY ONE new window was opened.
	time.Sleep(150 * time.Millisecond)
	afterWins := len(strings.Split(run("list-windows", "-a", "-F", "#{window_id}"), "\n"))
	if afterWins != beforeWins+1 {
		t.Fatalf("concurrent Resume opened %d windows (before=%d after=%d), want exactly 1", afterWins-beforeWins, beforeWins, afterWins)
	}
}

func TestRealTmuxAllDormantBrowserResume(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("ZELLIJ", "")
	socket, run := startEphemeralTmux(t)
	cfg := config.Default()
	cfg.Mux = "all"
	cfg.Harnesses = []config.Harness{{Name: "sleep", Format: "custom", ResumeArgv: []string{"sleep", "30"}}}
	dir := t.TempDir()
	const id = "11331111-2222-4333-8444-555555555555"
	svc := New(Options{Mux: mux.NewComposite([]string{"tmux", "zellij"}), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "sleep", Dir: dir}}}
		}})
	plan, err := svc.PlanSessionTerminal(t.Context(), id, TerminalOptions{})
	if err != nil || !plan.NeedsTmuxResume {
		t.Fatal(plan, err)
	}
	ready, err := svc.FinalizeSessionTerminal(t.Context(), plan)
	if err != nil || ready.NeedsTmuxResume || ready.Mode != "tmux-viewer" || len(ready.Argv) < 3 || ready.Argv[2] != socket {
		t.Fatal(ready, err)
	}
	if got := run("list-panes", "-a", "-F", "#{@ax_session}"); strings.Count(got, id) != 1 {
		t.Fatal("wrong Session count", got)
	}
	if _, err := svc.TargetLayout(t.Context(), ready.location); err != nil {
		t.Fatal(err)
	}
	stale := ready.location
	stale.Instance = "tmux::1:1"
	if _, err := svc.TargetAction(t.Context(), TargetActionOptions{Location: toTargetLocation(stale), Action: "close_pane", PaneID: ready.paneID}); err == nil {
		t.Fatal("stale instance accepted")
	}
	if err := svc.ChangeLocation(t.Context(), "", stale, "rename", "stale", mux.Location{}); err == nil {
		t.Fatal("stale rename accepted")
	}
	if got := run("list-panes", "-a", "-F", "#{@ax_session}"); strings.Count(got, id) != 1 {
		t.Fatal("stale action closed the Session")
	}
}

func TestHeadlessDiscoveryPreservesLocationOwner(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "absent.toml"))
	for _, k := range []string{"TMUX", "TMUX_PANE", "ZELLIJ", "ZELLIJ_SESSION_NAME", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET", "TERM_PROGRAM", "TERN_PANE", "TERN_PANE_SOCKET"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", root)
	for name, script := range map[string]string{
		"tmux": `#!/bin/sh
case "$*" in
  list-sessions*|"-u list-panes"*) exit 0 ;;
  *) exit 1 ;;
esac
`,
		"zellij": `#!/bin/sh
case "$*" in
  list-sessions*) echo 'fixture [Created 1m ago]' ;;
  "--session fixture action new-tab"*) echo 3 ;;
  "--session fixture action list-panes"*) echo '[{"id":1,"tab_id":3,"tab_name":"work","pane_command":"sh"}]' ;;
  *) exit 1 ;;
esac
`,
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	svc := New(Options{LoadConfig: func() (config.Config, error) { return config.Config{}, nil }, IndexSessions: func(config.Config) []session.Session { return nil }})
	snap, err := svc.Snapshot(t.Context(), ListOptions{})
	if err != nil || snap.Mux != "composite" || snap.Controls != mux.Controls("composite") || snap.MuxControls["zellij"] != mux.Controls("zellij") {
		t.Fatal(snap.Mux, snap.Controls, snap.ActiveMuxes, err)
	}
	got, err := svc.CreateLocation(t.Context(), mux.Location{Instance: "zellij::", SessionID: "fixture", Session: "fixture"}, "work")
	if err != nil || got.WindowID != "3" || !strings.HasPrefix(got.Instance, "zellij::") {
		t.Fatal(got, err)
	}
}

func TestLaunchRejectsPeerTargetAndCompositeZellijParentWorks(t *testing.T) {
	root := t.TempDir()
	workDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(root, "zellij.log")
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("AX_CONFIG", filepath.Join(root, "absent.toml"))
	t.Setenv("ZELLIJ", "0")
	t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
	t.Setenv("ZELLIJ_PANE_ID", "terminal_1")
	for _, k := range []string{"TMUX", "TMUX_PANE", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HC_SOCKET", "HC_TERMINAL_ID", "HC_TERMINAL_SOCKET"} {
		t.Setenv(k, "")
	}
	t.Setenv("PATH", root+":"+os.Getenv("PATH"))
	zellijScript := `#!/bin/sh
printf '%s\n' "$*" >> "` + logFile + `"
case "$*" in
  "action new-pane --help") echo "--pane-id --no-focus --tab-id --close-on-exit" ;;
  list-sessions*) echo 'fixture [Created 1m ago]' ;;
  "--session fixture action new-tab"*) echo 4 ;;
  "--session fixture action new-pane"*) echo terminal_9 ;;
  "--session fixture action list-panes"*) echo '[{"id":1,"tab_id":3,"tab_name":"work","pane_command":"sh","pane_cwd":"` + workDir + `","is_focused":true},{"id":8,"tab_id":4,"tab_name":"feat","pane_command":"sh","pane_cwd":"` + workDir + `","is_focused":true}]' ;;
  "--session fixture action focus-pane-id"*) exit 0 ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "zellij"), []byte(zellijScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tmux"), []byte("#!/bin/sh\ncase \"$*\" in\n  list-sessions*|\"-u list-panes\"*) exit 0 ;;\n  *) exit 1 ;;\nesac\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Single-mux Zellij must reject a peer Target before issuing any local zellij command.
	singleCfg := config.Default()
	singleCfg.Mux = "zellij"
	singleCfg.Hosts = []config.Host{{Name: "peer", Transport: "ssh peer"}}
	svcSingle := New(Options{
		LoadConfig:    func() (config.Config, error) { return singleCfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	_, err := svcSingle.Launch(t.Context(), LaunchOptions{
		Harness: "codex",
		Dir:     workDir,
		Location: &TargetLocation{
			Instance:  "peer::mux",
			SessionID: "fixture",
			Session:   "fixture",
			WindowID:  "3",
			Window:    "work",
		},
	})
	if !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Launch into peer Target = %v, want ErrInvalidInput", err)
	}
	if raw, _ := os.ReadFile(logFile); strings.Contains(string(raw), "new-pane") || strings.Contains(string(raw), "focus-pane") {
		t.Fatalf("peer Target Launch ran local zellij mutations:\n%s", string(raw))
	}

	// 2. Composite ["tmux", "zellij"] must launch a named new tab under a live Zellij parent.
	compCfg := config.Default()
	compCfg.Muxes = []string{"tmux", "zellij"}
	svcComp := New(Options{
		LoadConfig:    func() (config.Config, error) { return compCfg, nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	if _, err := svcComp.Launch(t.Context(), LaunchOptions{
		Harness: "codex",
		Dir:     workDir,
		Location: &TargetLocation{
			Instance:  "zellij::",
			SessionID: "fixture",
			Session:   "fixture",
			Window:    "feat",
		},
	}); err != nil {
		t.Fatalf("composite Zellij parent Launch failed: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "--session fixture action new-tab --no-focus --name feat") {
		t.Fatalf("expected zellij new-tab for named child under parent, got:\n%s", string(raw))
	}
}

func TestLaunchShellIntoAgentTargetReturnsNewPaneWithoutTaggingSession(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, run := startEphemeralTmux(t)

	metaOut := run("list-panes", "-t", "work:main", "-F", "#{session_id}\t#{window_id}\t#{pane_id}\t#{pid}:#{start_time}")
	parts := strings.Split(metaOut, "\t")
	if len(parts) != 4 {
		t.Fatalf("unexpected tmux pane metadata: %q", metaOut)
	}
	sid, wid, agentPane, inst := parts[0], parts[1], parts[2], parts[3]
	run("set-option", "-p", "-t", agentPane, "@ax_session", "agent-0")

	cfg := config.Default()
	cfg.Mux = "tmux"
	cfg.Shell = "/bin/sh"
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "agent-0", Harness: "codex", Title: "Existing agent"}}}
		},
	})
	workDir := t.TempDir()
	res, err := svc.Launch(t.Context(), LaunchOptions{
		Harness: "shell",
		Dir:     workDir,
		Location: &TargetLocation{
			Instance:  inst,
			SessionID: sid,
			Session:   "work",
			WindowID:  wid,
			Window:    "main",
		},
	})
	if err != nil {
		t.Fatalf("Launch(shell) failed: %v", err)
	}
	if res.PaneID == "" || res.PaneID == agentPane {
		t.Fatalf("Launch(shell) PaneID = %q, want new pane distinct from %q", res.PaneID, agentPane)
	}
	if res.Location == nil || res.Location.WindowID != wid {
		t.Fatalf("Launch(shell) Location = %+v, want window %q", res.Location, wid)
	}
	// The new shell pane must not be tagged with @ax_session (a shell is not a Session).
	tag := run("display-message", "-p", "-t", res.PaneID, "#{@ax_session}")
	if tag != "" {
		t.Fatalf("shell pane %s was tagged with @ax_session=%q", res.PaneID, tag)
	}
	// TargetLayout must include the new shell pane as kind=shell with empty session_id.
	layout, err := svc.TargetLayout(t.Context(), mux.Location{Instance: inst, SessionID: sid, Session: "work", WindowID: wid, Window: "main"})
	if err != nil {
		t.Fatalf("TargetLayout: %v", err)
	}
	foundShell := false
	for _, p := range layout.Panes {
		if p.PaneID == res.PaneID {
			foundShell = true
			if p.Kind != "shell" || p.SessionID != "" {
				t.Fatalf("new shell pane misclassified: %+v", p)
			}
		}
	}
	if !foundShell {
		t.Fatalf("new shell pane %s missing from TargetLayout: %+v", res.PaneID, layout.Panes)
	}
}

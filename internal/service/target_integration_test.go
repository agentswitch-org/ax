//go:build !windows

package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

func startEphemeralTmux(t *testing.T) (socket string, run func(args ...string) string) {
	t.Helper()
	testcmd.OwnSupervisors(t)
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
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, tmuxBin, full...)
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

	t.Setenv("TMUX", run("display-message", "-p", "-t", "work:main", "#{socket_path},#{pid},0"))
	t.Setenv("TMUX_PANE", run("list-panes", "-t", "work:main", "-F", "#{pane_id}"))
	t.Setenv("AX_ORIGIN_TMUX_PANE", os.Getenv("TMUX_PANE"))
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

func initialTmuxPane(t *testing.T, run func(...string) string) (mux.Location, string) {
	t.Helper()
	// tmux 3.8 expands tabs in format output. These IDs never contain spaces.
	metaOut := run("list-panes", "-t", "work:main", "-F", "#{session_id} #{window_id} #{pane_id} #{pid}:#{start_time}")
	parts := strings.Fields(metaOut)
	if len(parts) != 4 {
		t.Fatalf("unexpected tmux pane metadata: %q", metaOut)
	}
	return mux.Location{Instance: parts[3], SessionID: parts[0], Session: "work", WindowID: parts[1], Window: "main"}, parts[2]
}

func TestRealTmuxTargetLayoutAndActions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, run := startEphemeralTmux(t)
	loc, pid := initialTmuxPane(t, run)

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		Mux:           mux.New("tmux"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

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
	socket, run := startEphemeralTmux(t)

	sessDir := t.TempDir()
	const sessID = "11111111-2222-4333-8444-555555555555"
	cfg := config.Default()
	cfg.Mux = "tmux"
	cfg.Harnesses = []config.Harness{
		{
			Name:       "fixture",
			Format:     "custom",
			ResumeArgv: []string{"/bin/sh", "-c", `tmux -S "$1" wait-for -S started && exec /bin/cat`, "fixture", socket},
		},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("tmux"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: sessID, Harness: "fixture", Dir: sessDir, Name: "Concurrent"}},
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

	run("wait-for", "started")
	afterWins := len(strings.Split(run("list-windows", "-a", "-F", "#{window_id}"), "\n"))
	if afterWins != beforeWins+1 {
		t.Fatalf("concurrent Resume opened %d windows (before=%d after=%d), want exactly 1", afterWins-beforeWins, beforeWins, afterWins)
	}
}

func TestRealTmuxResumeDuringViewerRegistration(t *testing.T) {
	if !broker.Available() {
		t.Skip("managed terminals unavailable")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	socket, run := startEphemeralTmux(t)
	run("set-environment", "-g", "AX_TEST_LAUNCH_GATE", socket)
	ctx := t.Context()
	const id = "12341111-2222-4333-8444-555555555555"
	dir := t.TempDir()
	cfg := config.Default()
	cfg.Mux = "tmux"
	cfg.Harnesses = []config.Harness{{Name: "fixture", Format: "custom", ResumeArgv: []string{"/bin/cat"}}}
	svc := New(Options{Mux: mux.New("tmux"), LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "fixture", Dir: dir}}}
		}})
	opts := ResumeOptions{ID: id, NoFocus: true}
	if err := svc.Resume(ctx, opts); err != nil {
		t.Fatal(err)
	}
	run("wait-for", "launcher")
	pid, err := strconv.Atoi(run("display-message", "-p", "-t", "work:1", "#{pane_pid}"))
	if err != nil {
		t.Fatal(err)
	}
	argv := live.ProcessArgv(pid)
	if len(argv) < 7 || argv[1] != "__ax_run" || argv[3] != id {
		t.Fatalf("unexpected launcher: %q", argv)
	}
	if err := svc.Resume(ctx, opts); err != nil {
		t.Fatalf("before owner startup: %v", err)
	}

	// Publish the exact launch while its real tmux client is still gated.
	// The handshake can complete only via input from that viewer.
	info, err := broker.Start(ctx, broker.Spec{ID: id, LaunchKey: argv[2], Harness: argv[4], Format: argv[5],
		Dir: dir, Env: os.Environ(), Argv: []string{"/bin/sh", "-c", `read -r line && tmux -S "$1" wait-for -S attached; exec /bin/cat`, "fixture", socket}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), id, info.RunID)
	if err := svc.Resume(ctx, opts); err != nil {
		t.Fatalf("before viewer registration: %v", err)
	}
	if now, ok := broker.Lookup(id); !ok || now.RunID != info.RunID || len(now.Clients) != 0 {
		t.Fatalf("opened another viewer before join: %+v", now)
	}
	run("wait-for", "-S", "join")
	run("send-keys", "-t", "work:1", "Enter")
	run("wait-for", "attached")
	if err := svc.Resume(ctx, opts); err != nil {
		t.Fatalf("after viewer registration: %v", err)
	}
	// A background ensure never focuses a client or relies on its tmux server.
	t.Setenv("TMUX", socket+","+strconv.Itoa(os.Getpid())+",0")
	if err := svc.Resume(ctx, opts); err != nil {
		t.Fatalf("background resume depended on the caller's tmux server: %v", err)
	}
	if now, ok := broker.Lookup(id); !ok || now.RunID != info.RunID || len(now.Clients) != 1 || now.Clients[0] != pid {
		t.Fatalf("expected only original viewer %d: %+v", pid, now)
	}
	if got := run("list-windows", "-a", "-F", "#{window_id}"); len(strings.Fields(got)) != 2 {
		t.Fatalf("expected only main and original launch: %s", got)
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
	m := mux.NewComposite([]string{"tmux", "zellij"})
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "sleep", Dir: dir}}}
		}})
	plan, err := svc.PlanSessionTerminal(t.Context(), id, TerminalOptions{})
	if err != nil || !plan.NeedsTmuxResume {
		t.Fatal(plan, err)
	}
	ready, err := svc.FinalizeSessionTerminal(t.Context(), plan)
	if err != nil || ready.NeedsTmuxResume {
		t.Fatal(ready, err)
	}
	loc, paneID := ready.location, ready.paneID
	if broker.Available() {
		if ready.Mode != ManagedTerminalMode || ready.RunID == "" || ready.SessionID != id {
			t.Fatalf("browser captured a viewer instead of the resumed owner: %+v", ready)
		}
		deadline := time.Now().Add(3 * time.Second)
		for !loc.IsTarget() && time.Now().Before(deadline) {
			for _, p := range m.Panes() {
				if p.Managed && p.SessionVerified && p.SessionID == id {
					loc, paneID = p.Location, p.ID
					break
				}
			}
			if !loc.IsTarget() {
				time.Sleep(25 * time.Millisecond)
			}
		}
	} else if ready.Mode != "tmux-viewer" || len(ready.Argv) < 3 || ready.Argv[2] != socket {
		t.Fatal(ready)
	}
	if got := run("list-panes", "-a", "-F", "#{@ax_session}"); strings.Count(got, id) != 1 {
		t.Fatal("wrong Session count", got)
	}
	if _, err := svc.TargetLayout(t.Context(), loc); err != nil {
		t.Fatal(err)
	}
	stale := loc
	stale.Instance = "tmux::1:1"
	if _, err := svc.TargetAction(t.Context(), TargetActionOptions{Location: toTargetLocation(stale), Action: "close_pane", PaneID: paneID}); err == nil {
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
  "-N list-sessions"*|"-u list-panes"*) exit 0 ;;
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
		t.Fatalf("Launch into peer Location = %v, want ErrInvalidInput", err)
	}
	if raw, _ := os.ReadFile(logFile); strings.Contains(string(raw), "new-pane") || strings.Contains(string(raw), "focus-pane") {
		t.Fatalf("peer Location Launch ran local zellij mutations:\n%s", string(raw))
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

	loc, agentPane := initialTmuxPane(t, run)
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
	target := toTargetLocation(loc)
	res, err := svc.Launch(t.Context(), LaunchOptions{
		Harness:  "shell",
		Dir:      workDir,
		Location: &target,
	})
	if err != nil {
		t.Fatalf("Launch(shell) failed: %v", err)
	}
	if res.PaneID == "" || res.PaneID == agentPane {
		t.Fatalf("Launch(shell) PaneID = %q, want new pane distinct from %q", res.PaneID, agentPane)
	}
	if res.Location == nil || res.Location.WindowID != loc.WindowID {
		t.Fatalf("Launch(shell) Location = %+v, want window %q", res.Location, loc.WindowID)
	}
	// The new shell pane must not be tagged with @ax_session (a shell is not a Session).
	tag := run("display-message", "-p", "-t", res.PaneID, "#{@ax_session}")
	if tag != "" {
		t.Fatalf("shell pane %s was tagged with @ax_session=%q", res.PaneID, tag)
	}
	// TargetLayout must include the new shell pane as kind=shell with empty session_id.
	layout, err := svc.TargetLayout(t.Context(), loc)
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

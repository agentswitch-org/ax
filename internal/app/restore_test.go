package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/view"
)

type appRestoreTestMux struct {
	inv       mux.Inventory
	screens   map[string]string
	winCalls  []mux.AgentPlacement
	openCalls []struct {
		dir      string
		cmd      string
		session  string
		endpoint string
	}
}

func (m *appRestoreTestMux) Active() bool                      { return true }
func (m *appRestoreTestMux) HasWindows() bool                  { return true }
func (m *appRestoreTestMux) Panes() []mux.Pane                 { return m.inv.Panes }
func (m *appRestoreTestMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *appRestoreTestMux) Focus(string) error                { return nil }
func (m *appRestoreTestMux) Send(string, string, bool) error   { return nil }
func (m *appRestoreTestMux) Interrupt(string) error            { return nil }
func (m *appRestoreTestMux) PaneTail(string, int) string       { return "" }
func (m *appRestoreTestMux) MoveWindow(string, string) error   { return nil }
func (m *appRestoreTestMux) CloseWindow(string) error          { return nil }
func (m *appRestoreTestMux) Open(dir, _, cmd, sessionID, _ string, _ bool) error {
	m.openCalls = append(m.openCalls, struct {
		dir      string
		cmd      string
		session  string
		endpoint string
	}{dir: dir, cmd: cmd, session: sessionID})
	return nil
}
func (m *appRestoreTestMux) OpenWithEndpoint(dir, _, cmd, sessionID, _, endpoint string, _ bool) error {
	m.openCalls = append(m.openCalls, struct {
		dir      string
		cmd      string
		session  string
		endpoint string
	}{dir: dir, cmd: cmd, session: sessionID, endpoint: endpoint})
	return nil
}
func (m *appRestoreTestMux) RestoreWindow(_ mux.Location, req mux.AgentPlacement, _ bool) error {
	m.winCalls = append(m.winCalls, req)
	return nil
}
func (m *appRestoreTestMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	m.winCalls = append(m.winCalls, req)
	return dst, nil
}
func (m *appRestoreTestMux) ReadScreen(target string) (string, error) {
	return m.screens[target], nil
}

func TestAppRunPickerRestoreRestoresConfirmedRemoteSubagent(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "ax.toml")
	if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)

	repo := t.TempDir()
	scope := "tmux:/tmp/app-restore-remote-sub.sock"
	now := time.Date(2026, 12, 16, 22, 30, 0, 0, time.UTC)
	oldW := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldW, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo, Title: "Remote Child"}, "devbox/child-9", "ssh", false, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	curW := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@9", Window: "shell"}
	rm := &appRestoreTestMux{
		inv: mux.Inventory{
			Scope:    scope,
			Complete: true,
			Origin:   curW,
			Windows:  map[string]mux.LocationRecord{curW.Key(): {Location: curW, WindowIndex: 0, Dirs: []string{repo}}},
		},
	}

	origFetch := fetchHostFn
	t.Cleanup(func() { fetchHostFn = origFetch })
	fetchHostFn = func(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
		return []session.Session{
			{Host: h.Name, Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "main-1"}},
		}, nil, view.HostOnline
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	fed := newFederation(cfg.Hosts)
	fed.record("devbox", hostResult{
		sessions: []session.Session{{Host: "devbox", Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "main-1"}}},
		state:    view.HostOnline,
	})
	a := App{mux: rm}
	summary := a.restoreSummaryFromFed(fed, cfg, []session.Session{
		{Host: "devbox", Details: session.Details{ID: "child-9", Harness: "codex", Subagent: true, Parent: "main-1"}},
	}, nil, &rm.inv)
	if len(summary.Items) != 1 || !summary.Items[0].Subagent {
		t.Fatalf("expected summary item marked Subagent=true, got %+v", summary)
	}

	restored, failed, err := a.runPickerRestore(summary.Items)
	if err != nil || restored != 1 || failed != 0 || len(rm.winCalls) != 1 || rm.winCalls[0].Agent != "devbox/child-9" {
		t.Fatalf("expected runPickerRestore to launch confirmed remote subagent, got restored=%d failed=%d err=%v calls=%+v", restored, failed, err, rm.winCalls)
	}
}

func TestCodexRoundThirtyTwoPickerEndpointPinning(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=./cluster-b.yaml kubectl exec -it pod --\"\nraw_argv = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./cluster-a.yaml kubectl exec -it pod --", RawArgv: true}
	wantEP := mux.RemoteEndpointTagInDir(hostA, wd)
	sess := session.Session{Host: "podbox", Details: session.Details{ID: "rem-1", Harness: "claude"}}
	rm := &appRestoreTestMux{}
	a := App{mux: rm}
	cfg := config.Config{Hosts: []config.Host{hostA}}

	loc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
	if err := a.openSessionWindow(cfg, config.Harness{}, hostA, sess, "podbox/rem-1", nil, true, loc); err != nil {
		t.Fatalf("openSessionWindow RestoreWindow: %v", err)
	}
	if len(rm.winCalls) != 1 || rm.winCalls[0].Dir != wd || rm.winCalls[0].Endpoint != wantEP {
		t.Fatalf("expected RestoreWindow to pin dir=%q endpoint=%q, got %+v", wd, wantEP, rm.winCalls)
	}

	if err := a.openSessionWindow(cfg, config.Harness{}, hostA, sess, "podbox/rem-1", nil, true, mux.Location{}); err != nil {
		t.Fatalf("openSessionWindow OpenWithEndpoint: %v", err)
	}
	if len(rm.openCalls) != 1 || rm.openCalls[0].dir != wd || rm.openCalls[0].endpoint != wantEP {
		t.Fatalf("expected OpenWithEndpoint to pin dir=%q endpoint=%q, got %+v", wd, wantEP, rm.openCalls)
	}

	t.Setenv("KCFG", "/etc/kube-a.yaml")
	dynHost := config.Host{Name: "podbox", Transport: "env -S " + testcmd.Arg("KUBECONFIG=${KCFG} kubectl exec -it pod --"), RawArgv: true}
	wantDynEP := mux.RemoteEndpointTag(dynHost)
	rmDyn := &appRestoreTestMux{}
	aDyn := App{mux: rmDyn}
	if err := aDyn.openSessionWindow(config.Config{Hosts: []config.Host{dynHost}}, config.Harness{}, dynHost, sess, "podbox/rem-1", nil, true, loc); err != nil {
		t.Fatalf("openSessionWindow dynamic env -S: %v", err)
	}
	if len(rmDyn.winCalls) != 1 || rmDyn.winCalls[0].Endpoint != wantDynEP || strings.Contains(rmDyn.winCalls[0].Command, "-S") || strings.Contains(rmDyn.winCalls[0].Command, "${KCFG}") || !strings.Contains(rmDyn.winCalls[0].Command, "KUBECONFIG=/etc/kube-a.yaml") {
		t.Fatalf("expected openSessionWindow to bake resolved env -S command and pin endpoint=%q, got %+v", wantDynEP, rmDyn.winCalls)
	}

	staleMux := &appRestoreTestMux{
		inv: mux.Inventory{
			Panes: []mux.Pane{{ID: "%5", Locator: "work:1.0", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: wantEP}},
		},
	}
	batch := service.OpenBatch{Config: config.Config{Hosts: []config.Host{dynHost}}, Mux: staleMux, Sessions: []session.Session{sess}}
	if gotWin, err := batch.Target(sess, ""); err != nil {
		t.Fatalf("sessionWindows: %v", err)
	} else if gotWin != "" {
		t.Fatalf("expected repointed remote tag pane not to match sessionWindows, got %q", gotWin)
	}

	t.Setenv("AX_R34_SECRET", "super-secret-token-value")
	secretHost := config.Host{Name: "sec", Transport: "env -S " + testcmd.Arg("API_TOKEN=${AX_R34_SECRET} transport"), RawArgv: true}
	printedCmd, err := remoteInteractiveCommand(secretHost, "attach", "rem-1")
	if err != nil {
		t.Fatalf("remoteInteractiveCommand: %v", err)
	}
	if strings.Contains(printedCmd, "super-secret-token-value") || !strings.Contains(printedCmd, "${AX_R34_SECRET}") {
		t.Fatalf("expected outside-mux remoteInteractiveCommand not to leak expanded secret to stdout, got %q", printedCmd)
	}
}

func TestCodexRoundThirtySixUnverifiedZellijBlocksDuplicateOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell shim test")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"relbox\"\ntransport = \"./bin/ssh -t relbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
	t.Setenv("ZELLIJ_PANE_ID", "1")
	logPath := filepath.Join(dir, "zellij.log")
	panesPath := filepath.Join(dir, "panes.json")
	t.Setenv("AX_ZELLIJ_LOG", logPath)
	t.Setenv("AX_ZELLIJ_PANES", panesPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_ZELLIJ_LOG"
printf '\n' >> "$AX_ZELLIJ_LOG"
if [ "$1" = --session ]; then shift 2; fi
case "$1:$2" in
 list-sessions:*) printf 'fixture [Created 1s ago]\n' ;;
 action:list-panes) cat "$AX_ZELLIJ_PANES" ;;
 action:new-pane) printf '%s\n' '--pane-id --no-focus' ;;
 action:new-tab) printf '3\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "zellij"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	panesJSON := `[{"id":7,"tab_id":3,"tab_name":"rel","title":"ax-session:relbox/rem-1","pane_command":"","terminal_command":"/bin/sh -c './bin/ssh' '-t' 'relbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''","pane_cwd":""}]`
	if err := os.WriteFile(panesPath, []byte(panesJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{Hosts: []config.Host{{Name: "relbox", Transport: "./bin/ssh -t relbox", Shell: "posix"}}}
	sess := session.Session{Host: "relbox", Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp"}}
	a := App{mux: mux.New("zellij")}
	opened, err := a.openWindows(cfg, []session.Session{sess}, []session.Session{sess}, nil)
	if err == nil || opened != 0 {
		t.Fatalf("expected openWindows to fail and open 0 windows when Zellij pane is unverified, got opened=%d err=%v", opened, err)
	}
	logged, _ := os.ReadFile(logPath)
	if strings.Contains(string(logged), "new-tab") {
		t.Fatalf("expected openWindows not to create a duplicate Zellij tab, log=%s", logged)
	}
}

func TestCodexRoundThirtySevenUnverifiedPiBlocksPickerOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell shim test")
	}
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("TMUX", filepath.Join(dir, "tmux.sock")+",1234,0")
	t.Setenv("TMUX_PANE", "%9")
	logPath := filepath.Join(dir, "tmux.log")
	t.Setenv("AX_TMUX_LOG", logPath)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tmuxScript := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_TMUX_LOG"
printf '\n' >> "$AX_TMUX_LOG"
if [ "$1" = -u ]; then shift; fi
if [ "$1" = list-panes ]; then
  printf '100:1\t$0\tpi\t%%1\twork\t1\t0\t@1\tpi-sess-a\tnode\t%s\t1234\t0\t/dev/tty-broken\tpi --session-id pi-sess-a\t0\t%s\tlayout:0:1\t1\tpi\t0\t\n' "$PWD" "$PWD/tmux.sock"
  exit 0
fi
exit 0
`
	psScript := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(tmuxScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(psScript), 0o700); err != nil {
		t.Fatal(err)
	}

	piA := session.Session{Details: session.Details{ID: "pi-sess-a", Harness: "pi", Dir: dir}}
	piB := session.Session{Details: session.Details{ID: "pi-sess-b", Harness: "pi", Dir: dir}}
	cfg := config.Default()
	a := App{mux: mux.New("tmux")}
	opened, err := a.openWindows(cfg, []session.Session{piB}, []session.Session{piA, piB}, nil)
	if err == nil || opened != 0 || !strings.Contains(err.Error(), "Pi session") {
		t.Fatalf("expected openWindows to block duplicate Pi session when unverifiedPi is set, got opened=%d err=%v", opened, err)
	}
	logged, _ := os.ReadFile(logPath)
	if strings.Contains(string(logged), "new-window") {
		t.Fatalf("expected openWindows not to create a duplicate tmux window for unverified Pi session, log=%s", logged)
	}
}

func TestCodexRoundThirtyEightAppGuards(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell shim test")
	}
	t.Run("picker-refuses-stale-pi-tag-focus-when-unverified", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
		t.Setenv("TMUX", filepath.Join(dir, "tmux.sock")+",1234,0")
		t.Setenv("TMUX_PANE", "%9")
		logPath := filepath.Join(dir, "tmux.log")
		t.Setenv("AX_TMUX_LOG", logPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		tmuxScript := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_TMUX_LOG"
printf '\n' >> "$AX_TMUX_LOG"
if [ "$1" = -u ]; then shift; fi
if [ "$1" = list-panes ]; then
  printf '100:1\t$0\tpi\t%%1\twork\t1\t0\t@1\tpi-sess-a\tnode\t%s\t1234\t0\t/dev/tty-broken\tpi --session-id pi-sess-a\t0\t%s\tlayout:0:1\t1\tpi\t0\t\n' "$PWD" "$PWD/tmux.sock"
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(tmuxScript), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		piA := session.Session{Details: session.Details{ID: "pi-sess-a", Harness: "pi", Dir: dir}}
		cfg := config.Default()
		a := App{mux: mux.New("tmux")}
		opened, err := a.openWindows(cfg, []session.Session{piA}, []session.Session{piA}, nil)
		if err == nil || opened != 0 {
			t.Fatalf("expected openWindows to fail for stale unverified pi-sess-a instead of matching stale tag, got opened=%d err=%v", opened, err)
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "switch-client") || strings.Contains(string(logged), "new-window") {
			t.Fatalf("expected neither focus nor new-window for unverified pi-sess-a, log=%s", logged)
		}
	})

	t.Run("picker-refuses-zellij-focus-after-host-repointed", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		cfgPath := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t host-b\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		t.Setenv("ZELLIJ", "1")
		t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
		t.Setenv("ZELLIJ_PANE_ID", "1")
		logPath := filepath.Join(dir, "zellij.log")
		panesPath := filepath.Join(dir, "panes.json")
		t.Setenv("AX_ZELLIJ_LOG", logPath)
		t.Setenv("AX_ZELLIJ_PANES", panesPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_ZELLIJ_LOG"
printf '\n' >> "$AX_ZELLIJ_LOG"
if [ "$1" = --session ]; then shift 2; fi
case "$1:$2" in
 list-sessions:*) printf 'fixture [Created 1s ago]\n' ;;
 action:list-panes) cat "$AX_ZELLIJ_PANES" ;;
 action:focus-pane-id) exit 0 ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "zellij"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		panesJSON := `[{"id":7,"tab_id":3,"tab_name":"b","title":"ax-session:devbox/rem-1","pane_command":"","terminal_command":"/bin/sh -c 'ssh' '-t' 'host-b' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''","pane_cwd":""}]`
		if err := os.WriteFile(panesPath, []byte(panesJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		choiceCfg := config.Config{Hosts: []config.Host{{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}}}
		sess := session.Session{Host: "devbox", Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp"}}
		a := App{mux: mux.New("zellij")}
		if _, err := a.openWindows(choiceCfg, []session.Session{sess}, []session.Session{sess}, nil); err == nil {
			t.Fatal("expected openWindows to fail closed when host repointed from A to B")
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "focus-pane-id") || strings.Contains(string(logged), "new-tab") {
			t.Fatalf("expected neither focus nor new-tab when host repointed, log=%s", logged)
		}
	})

	t.Run("ssh-tmux-route-blocks-unverified-pi-session", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
		t.Setenv("TMUX", filepath.Join(dir, "tmux.sock")+",1234,0")
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		tmuxScript := `#!/bin/sh
if [ "$1" = -u ]; then shift; fi
if [ "$1" = list-panes ]; then
  printf '100:1\t$0\tpi\t%%1\twork\t1\t0\t@1\tpi-sess-a\tnode\t%s\t1234\t0\t/dev/tty-broken\tpi --session-id pi-sess-a\t0\t%s\tlayout:0:1\t1\tpi\t0\t\n' "$PWD" "$PWD/tmux.sock"
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(tmuxScript), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		inv, err := mux.New("tmux").(mux.Inspector).Inventory()
		if err != nil {
			t.Fatalf("tmux Inventory: %v", err)
		}
		cfg := config.Default()
		var piHarness config.Harness
		for _, h := range cfg.Harnesses {
			if h.Name == "pi" {
				piHarness = h
				break
			}
		}
		piB := session.Session{Details: session.Details{ID: "pi-sess-b", Harness: "pi", Dir: dir}}
		if argv, err := sshTmuxRouteWithInventory("tmux", true, inv, 0, cfg.Harnesses, piHarness, piB, nil); err == nil {
			t.Fatalf("expected sshTmuxRouteWithInventory to block duplicate Pi launch when unverifiedPi is set, got argv=%q", argv)
		}
	})
}

func TestCodexRoundThirtyNineAppGuards(t *testing.T) {
	t.Run("removed-host-from-config-fails-closed-on-focus-and-open", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		cfgPath := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		hostA := config.Host{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}
		epA := mux.RemoteEndpointTag(hostA)
		sess := session.Session{Host: "devbox", Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp"}}
		rm := &appRestoreTestMux{
			inv: mux.Inventory{
				Panes: []mux.Pane{{ID: "%5", Locator: "work:1.0", Cmd: "ssh", Tag: "devbox/rem-1", Endpoint: epA}},
			},
		}
		a := App{mux: rm}
		choiceCfg := config.Config{Hosts: []config.Host{hostA}}
		if opened, err := a.openWindows(choiceCfg, []session.Session{sess}, []session.Session{sess}, nil); err == nil || opened != 0 {
			t.Fatalf("expected openWindows to fail closed when host removed from config, got opened=%d err=%v", opened, err)
		}
		if len(rm.openCalls) != 0 || len(rm.winCalls) != 0 {
			t.Fatalf("expected no window opens after removed host failure, got open=%+v win=%+v", rm.openCalls, rm.winCalls)
		}
	})

	t.Run("place-sessions-fails-closed-when-host-repointed", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		cfgPath := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t host-b\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		hostA := config.Host{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}
		hostB := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		epB := mux.RemoteEndpointTag(hostB)
		sess := session.Session{Host: "devbox", Details: session.Details{ID: "rem-1", Harness: "claude", Dir: "/tmp"}}
		dst := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		rm := &appRestoreTestMux{
			inv: mux.Inventory{
				Complete: true,
				Panes:    []mux.Pane{{ID: "%7", Locator: "work:1.0", Cmd: "ssh", Tag: "devbox/rem-1", Endpoint: epB, Cwd: "/tmp"}},
			},
		}
		a := App{mux: rm}
		choiceCfg := config.Config{Hosts: []config.Host{hostA}}
		_, failed := a.placeSessions(choiceCfg, []session.Session{sess}, []session.Session{sess}, dst)
		if failed["devbox/rem-1"] == nil {
			t.Fatal("expected placeSessions to fail closed when host repointed from A to B")
		}
		if len(rm.winCalls) != 0 {
			t.Fatalf("expected placeSessions not to call PlaceAgent on repointed host, got %+v", rm.winCalls)
		}
	})

	t.Run("ssh-tmux-route-blocks-pid-fallback-when-unverified-pi", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell shim test")
		}
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
		t.Setenv("TMUX", filepath.Join(dir, "tmux.sock")+",1234,0")
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		tmuxScript := `#!/bin/sh
if [ "$1" = -u ]; then shift; fi
if [ "$1" = list-panes ]; then
  printf '100:1\t$0\tpi\t%%1\twork\t1\t0\t@1\t\tnode\t%s\t4242\t0\t/dev/tty-broken\tpi\t0\t%s\tlayout:0:1\t1\tpi\t0\t\n' "$PWD" "$PWD/tmux.sock"
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(tmuxScript), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		inv, err := mux.New("tmux").(mux.Inspector).Inventory()
		if err != nil {
			t.Fatalf("tmux Inventory: %v", err)
		}
		cfg := config.Default()
		var piHarness config.Harness
		for _, h := range cfg.Harnesses {
			if h.Name == "pi" {
				piHarness = h
				break
			}
		}
		piB := session.Session{Details: session.Details{ID: "pi-sess-b", Harness: "pi", Dir: dir}}
		if argv, err := sshTmuxRouteWithInventory("tmux", true, inv, 4242, cfg.Harnesses, piHarness, piB, nil); err == nil {
			t.Fatalf("expected sshTmuxRouteWithInventory to block PID-only match when unverifiedPi is set, got argv=%q", argv)
		}
	})
}

func TestCodexRoundFortyThreePlaceSessionsUsesDiscoverAndVerifyScreen(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	repo := t.TempDir()
	idA := "019aa999-1111-7222-8333-444444444441"
	idB := "019bb999-1111-7222-8333-444444444442"
	srcLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
	dstLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
	rm := &appRestoreTestMux{
		inv: mux.Inventory{
			Scope:    "tmux:/tmp/r43-place-discover.sock",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				srcLoc.Key(): {Location: srcLoc, WindowIndex: 1},
				dstLoc.Key(): {Location: dstLoc, WindowIndex: 2},
			},
			Panes: []mux.Pane{{
				Location: srcLoc, ID: "%5", Window: "@1", Locator: "work:1.0",
				Cmd: "codex", Agent: "codex", Cwd: repo, PID: 7777,
				Tag: idA, SessionID: idA, SessionVerified: false,
			}},
		},
		screens: map[string]string{
			"%5": "› \n  gpt-5.4 high · " + repo + " · " + idB + "\n  ? for shortcuts\n",
		},
	}
	sessA := session.Session{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "A"}}
	sessB := session.Session{Details: session.Details{ID: idB, Harness: "codex", Dir: repo, Title: "B"}}
	a := App{mux: rm}
	cfg := config.Default()
	_, failed := a.placeSessions(cfg, []session.Session{sessB}, []session.Session{sessA, sessB}, dstLoc)
	if len(failed) != 0 {
		t.Fatalf("placeSessions failed: %+v", failed)
	}
	if len(rm.winCalls) != 1 || rm.winCalls[0].Pane != "%5" || rm.winCalls[0].Command != "" {
		t.Fatalf("expected placeSessions to move live screen-switched Codex pane %%5 instead of launching duplicate, got %+v", rm.winCalls)
	}
	if rm.winCalls[0].VerifyScreen == nil || !rm.winCalls[0].VerifyScreen(rm.screens["%5"], repo) {
		t.Fatal("expected VerifyScreen callback to verify live screen displaying idB")
	}
	if rm.winCalls[0].VerifyScreen("› \n  gpt-5.4 high · "+repo+" · 019cc999-1111-7222-8333-444444444443\n  ? for shortcuts\n", repo) {
		t.Fatal("expected VerifyScreen callback to reject screen switched to idC")
	}
}

func writeClaudeRegistration(t *testing.T, home, id string, pid int, started time.Time) {
	t.Helper()
	regPath := filepath.Join(home, ".claude", "sessions", strconv.Itoa(pid)+".json")
	if err := os.MkdirAll(filepath.Dir(regPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(regPath, []byte(fmt.Sprintf(`{"pid":%d,"startedAt":%d,"sessionId":%q}`, pid, started.UnixMilli(), id)), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCodexRoundFortyFourPlaceSessionsRejectsInferredAndMismatchedHarness(t *testing.T) {
	setupUntaggedClaude := func(t *testing.T) (config.Config, string, string, int, time.Time, mux.Location, *appRestoreTestMux, session.Session) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		for _, k := range config.StoreEnvironmentKeys() {
			t.Setenv(k, "")
		}
		cfgPath := filepath.Join(home, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("auto_stores=false\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		pid := os.Getpid()
		started := live.ProcessStartedAt(pid)
		if started.IsZero() {
			t.Skip("cannot read process start time")
		}
		srcLoc := mux.Location{Instance: "herdr-1", SessionID: "w1", Session: "work", WindowID: "t1", Window: "src"}
		dstLoc := mux.Location{Instance: "herdr-1", SessionID: "w1", Session: "work", WindowID: "t2", Window: "dst"}
		rm := &appRestoreTestMux{
			inv: mux.Inventory{
				Scope:    "herdr:/tmp/r44-inferred.sock",
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					srcLoc.Key(): {Location: srcLoc, WindowIndex: 1},
					dstLoc.Key(): {Location: dstLoc, WindowIndex: 2},
				},
				Panes: []mux.Pane{{
					Location: srcLoc, ID: "p-untagged", Window: "t1", Locator: "work:1.0",
					Cmd: "claude", Cwd: repo, PID: pid,
				}},
			},
		}
		const id = "cfe738ab-4f68-43bb-98a1-10e590446bfe"
		sess := session.Session{
			Details: session.Details{ID: id, Harness: "claude", Dir: repo, Title: "C"},
			Format:  "claude",
			Created: started.Add(time.Second),
		}
		return cfg, home, id, pid, started, dstLoc, rm, sess
	}

	t.Run("untagged-claude-pane-not-moved-when-owner-absent", func(t *testing.T) {
		cfg, _, id, _, _, dstLoc, rm, sess := setupUntaggedClaude(t)
		rows, locs, inv, err := adopt.Discover(rm, []session.Session{sess}, cfg.HarnessNames())
		if err != nil {
			t.Fatal(err)
		}
		if locs[id] != "" || inv.LiveSessions[id].ID != "" {
			t.Fatalf("untagged cwd+timestamp pane must not claim saved Session: locs=%v live=%+v", locs, inv.LiveSessions)
		}
		foundNative := false
		for _, r := range rows {
			if adopt.IsNativeID(r.ID) && r.LivePane == "p-untagged" && r.Harness == "claude" {
				foundNative = true
				break
			}
		}
		if !foundNative {
			t.Fatalf("expected untagged claude pane as explicit native row, got %+v", rows)
		}
		a := App{mux: rm}
		_, failed := a.placeSessions(cfg, []session.Session{sess}, []session.Session{sess}, dstLoc)
		if len(failed) != 0 {
			t.Fatalf("expected absent saved Session to cold-resume cleanly instead of failing: %+v", failed)
		}
		if len(rm.winCalls) != 1 || rm.winCalls[0].Pane != "" || rm.winCalls[0].Command == "" || rm.winCalls[0].Agent != id {
			t.Fatalf("expected cold resume without moving untagged pane p-untagged, got %+v", rm.winCalls)
		}
	})

	t.Run("untagged-claude-pane-not-moved-and-active-owner-blocks-duplicate", func(t *testing.T) {
		cfg, home, id, pid, started, dstLoc, rm, sess := setupUntaggedClaude(t)
		writeClaudeRegistration(t, home, id, pid, started)
		a := App{mux: rm}
		_, failed := a.placeSessions(cfg, []session.Session{sess}, []session.Session{sess}, dstLoc)
		if failed[id] == nil {
			t.Fatalf("expected confirmed native Claude owner to block duplicate launch, winCalls=%+v", rm.winCalls)
		}
		if len(rm.winCalls) != 0 {
			t.Fatalf("expected PlaceAgent neither to move untagged pane nor launch duplicate, got %+v", rm.winCalls)
		}
	})

	t.Run("stale-claude-tag-running-codex-and-reexec-pid-rejected", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("claude-reexec-1", pid, "/usr/bin/claude"); err != nil {
			t.Fatal(err)
		}
		srcLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
		dstLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		rm := &appRestoreTestMux{
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/r44-stale-harness.sock",
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					srcLoc.Key(): {Location: srcLoc, WindowIndex: 1},
					dstLoc.Key(): {Location: dstLoc, WindowIndex: 2},
				},
				Panes: []mux.Pane{{
					Location: srcLoc, ID: "%9", Window: "@1", Locator: "work:1.0",
					Cmd: "codex", Agent: "codex", Cwd: repo, PID: pid,
					Tag: "claude-reexec-1", SessionID: "",
				}},
			},
		}
		sess := session.Session{Details: session.Details{ID: "claude-reexec-1", Harness: "claude", Dir: repo, Title: "C"}}
		a := App{mux: rm}
		_, failed := a.placeSessions(config.Default(), []session.Session{sess}, []session.Session{sess}, dstLoc)
		if failed["claude-reexec-1"] == nil {
			t.Fatalf("expected placeSessions to refuse moving bare codex pane tagged as claude even with registered PID, winCalls=%+v", rm.winCalls)
		}
		if len(rm.winCalls) != 0 {
			t.Fatalf("expected PlaceAgent not to be called for mismatched harness/re-exec PID, got %+v", rm.winCalls)
		}
	})

	t.Run("codex-pane-showing-unindexed-thread-b-not-moved-as-a", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		repo := t.TempDir()
		idA := "019aa999-1111-7222-8333-444444444451"
		idUnindexedB := "019bb999-1111-7222-8333-444444444452"
		srcLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
		dstLoc := mux.Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		rm := &appRestoreTestMux{
			inv: mux.Inventory{
				Scope:    "tmux:/tmp/r45-unindexed-codex.sock",
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					srcLoc.Key(): {Location: srcLoc, WindowIndex: 1},
					dstLoc.Key(): {Location: dstLoc, WindowIndex: 2},
				},
				Panes: []mux.Pane{{
					Location: srcLoc, ID: "%5", Window: "@1", Locator: "work:1.0",
					Cmd: "codex", Agent: "codex", Cwd: repo, PID: 7788,
					Tag: idA, SessionID: idA, SessionVerified: false,
				}},
			},
			screens: map[string]string{
				"%5": "› \n  gpt-5.4 high · " + repo + " · " + idUnindexedB + "\n  ? for shortcuts\n",
			},
		}
		sessA := session.Session{Details: session.Details{ID: idA, Harness: "codex", Dir: repo, Title: "A"}}
		a := App{mux: rm}
		_, _ = a.placeSessions(config.Default(), []session.Session{sessA}, []session.Session{sessA}, dstLoc)
		for _, call := range rm.winCalls {
			if call.Pane == "%5" {
				t.Fatalf("expected placeSessions not to move Codex pane %%5 displaying unindexed thread B under A's identity, got %+v", call)
			}
			if call.Pane == "" && (call.VerifyScreen == nil || call.VerifyScreen(rm.screens["%5"], repo)) {
				t.Fatalf("expected cold Codex placement to attach VerifyScreen rejecting thread B screen, got %+v", call)
			}
		}
	})
}

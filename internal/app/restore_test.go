package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

type appRestoreTestMux struct {
	inv       mux.Inventory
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
	dynHost := config.Host{Name: "podbox", Transport: "env -S 'KUBECONFIG=${KCFG} kubectl exec -it pod --'", RawArgv: true}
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
	winFor, err := (App{mux: staleMux}).sessionWindows(config.Config{Hosts: []config.Host{dynHost}}, []session.Session{sess})
	if err != nil {
		t.Fatalf("sessionWindows: %v", err)
	}
	if gotWin := winFor(sess, ""); gotWin != "" {
		t.Fatalf("expected repointed remote tag pane not to match sessionWindows, got %q", gotWin)
	}

	t.Setenv("AX_R34_SECRET", "super-secret-token-value")
	secretHost := config.Host{Name: "sec", Transport: "env -S 'API_TOKEN=${AX_R34_SECRET} transport'", RawArgv: true}
	printedCmd, err := remoteInteractiveCommand(secretHost, "attach", "rem-1")
	if err != nil {
		t.Fatalf("remoteInteractiveCommand: %v", err)
	}
	if strings.Contains(printedCmd, "super-secret-token-value") || !strings.Contains(printedCmd, "${AX_R34_SECRET}") {
		t.Fatalf("expected outside-mux remoteInteractiveCommand not to leak expanded secret to stdout, got %q", printedCmd)
	}
}

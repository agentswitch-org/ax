package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

type appRestoreTestMux struct {
	inv      mux.Inventory
	winCalls []mux.AgentPlacement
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
func (m *appRestoreTestMux) Open(string, string, string, string, string, bool) error {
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

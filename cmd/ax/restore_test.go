package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type cliRestoreMux struct {
	inv       mux.Inventory
	paneCalls []string
}

func (m *cliRestoreMux) Active() bool                                            { return true }
func (m *cliRestoreMux) HasWindows() bool                                        { return true }
func (m *cliRestoreMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *cliRestoreMux) Panes() []mux.Pane                                       { return m.inv.Panes }
func (m *cliRestoreMux) Focus(string) error                                      { return nil }
func (m *cliRestoreMux) Send(string, string, bool) error                         { return nil }
func (m *cliRestoreMux) Interrupt(string) error                                  { return nil }
func (m *cliRestoreMux) PaneTail(string, int) string                             { return "" }
func (m *cliRestoreMux) MoveWindow(string, string) error                         { return nil }
func (m *cliRestoreMux) CloseWindow(string) error                                { return nil }
func (m *cliRestoreMux) Inventory() (mux.Inventory, error)                       { return m.inv, nil }
func (m *cliRestoreMux) IdleShells(panes []mux.Pane) map[string]bool {
	out := make(map[string]bool, len(panes))
	for _, p := range panes {
		if k := p.Target(); k != "" && p.Shell() && p.SessionID == "" && p.Agent == "" {
			out[k] = true
		}
	}
	return out
}
func (m *cliRestoreMux) RestorePane(_ mux.Location, paneID string, _ int, a mux.AgentPlacement) error {
	m.paneCalls = append(m.paneCalls, paneID+"="+a.Agent)
	return nil
}

func TestClassifyCmd_RestoreVerb(t *testing.T) {
	action, name, args := classifyCmd([]string{"restore", "--dry-run"}, cfgWithDefault("claude"))
	if action != actionVerb || name != "restore" || len(args) != 1 || args[0] != "--dry-run" {
		t.Fatalf("classify restore = %v/%q/%v, want verb/restore/[--dry-run]", action, name, args)
	}
}

func TestRunRestoreCommandDryRunAndExecute(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/cli-restore.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldWin := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldWin, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-cli", "claude", true, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	newWin := mux.Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@0", Window: "ax"}
	cm := &cliRestoreMux{
		inv: mux.Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]mux.LocationRecord{newWin.Key(): {Location: newWin, WindowIndex: 1, Dirs: []string{repo}}},
			Panes:    []mux.Pane{{Location: newWin, WindowIndex: 1, PaneIndex: 0, ID: "%9", Window: "@0", Locator: "work:1.0", Cmd: "zsh", Cwd: repo, PID: 1234}},
		},
	}
	cfg := config.Config{
		Mux: "tmux",
		Harnesses: []config.Harness{{
			Name:            "claude",
			Format:          "claude",
			ResumeArgv:      []string{"claude", "--resume", "{id}"},
			SkipPermissions: "--dangerously-skip-permissions",
		}},
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        cm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-cli", Harness: "claude", Dir: repo, Title: "CLI restore test"}}}
		},
	})

	// 1. --dry-run --json
	var out, errBuf bytes.Buffer
	code := runRestoreCommandWithService(svc, cfg, cm, []string{"--dry-run", "--json"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("dry-run exit %d stderr=%q", code, errBuf.String())
	}
	var plan service.RestorePlan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
		t.Fatalf("decode plan JSON: %v (%s)", err, out.String())
	}
	if len(plan.Restorable) != 1 || plan.Restorable[0].SessionID != "sess-cli" || !plan.Restorable[0].Yolo {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if len(cm.paneCalls) != 0 {
		t.Fatalf("dry-run modified panes: %v", cm.paneCalls)
	}

	// 2. Full execute
	out.Reset()
	errBuf.Reset()
	code = runRestoreCommandWithService(svc, cfg, cm, []string{"--stagger", "0"}, &out, &errBuf)
	if code != 0 {
		t.Fatalf("restore exit %d stderr=%q", code, errBuf.String())
	}
	if len(cm.paneCalls) != 1 || cm.paneCalls[0] != "%9=sess-cli" {
		t.Fatalf("paneCalls = %v, want [%%9=sess-cli]", cm.paneCalls)
	}
	if !strings.Contains(out.String(), "1 restored") {
		t.Fatalf("expected summary in stdout, got %q", out.String())
	}
}

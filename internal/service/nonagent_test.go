package service

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestSnapshotExposesNonAgentPanesAndEnforcesGuards(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("TERN_PANE", "")
	t.Setenv("TERN_PANE_SOCKET", "")
	now := time.Now().UTC().Truncate(time.Second)

	locTmux := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	locTern := mux.Location{Instance: "tern::tern:abc-123", SessionID: "1", Session: "lab", WindowID: "2", Window: "shell"}
	ternPaneID := locTern.Instance + "-7"

	agentPane := mux.Pane{ID: "tmux::%1", Locator: "work:1.0", Location: locTmux, Cmd: "claude", SessionID: "sess-1", Cwd: t.TempDir(), PID: 201}
	nvimPane := mux.Pane{ID: "tmux::%2", Locator: "work:1.1", Location: locTmux, Cmd: "nvim", Title: "server.go - NVIM", Cwd: t.TempDir(), PID: 202, OutputAt: now}
	ternShell := mux.Pane{ID: ternPaneID, Locator: ternPaneID, Location: locTern, Cmd: "-zsh", Cwd: t.TempDir(), PID: 203, OutputAt: now}
	deadPane := mux.Pane{ID: "tmux::%3", Locator: "work:1.2", Location: locTmux, Cmd: "zsh", PID: 204, Dead: true}
	pickerPane := mux.Pane{ID: "tmux::%4", Locator: "work:1.3", Location: locTmux, Cmd: "ax", Start: "ax pick", PID: 205}

	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "composite:tmux+tern",
			Complete: true,
			Windows: map[string]mux.LocationRecord{
				locTmux.Key(): {Location: locTmux, Agents: []string{"sess-1"}},
				locTern.Key(): {Location: locTern},
			},
			Panes: []mux.Pane{agentPane, nvimPane, ternShell, deadPane, pickerPane},
		},
		screens: map[string]string{
			"tmux::%2": "package service\n",
			ternPaneID: "$ uptime\n12:00 up 3 days\n",
		},
	}

	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "all"
			return cfg, nil
		},
		Mux: fm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "sess-1", Harness: "claude", Dir: agentPane.Cwd, Title: "Build API", Last: now},
				Format:  "claude",
			}}
		},
	})

	ctx := t.Context()
	snap, err := svc.Snapshot(ctx, ListOptions{})
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(snap.Sessions) != 3 {
		t.Fatalf("expected 1 agent + 2 non-agent rows, got %d: %+v", len(snap.Sessions), snap.Sessions)
	}

	var agentSV, nvimSV, ternSV *SessionView
	for i := range snap.Sessions {
		sv := &snap.Sessions[i]
		switch {
		case sv.ID == "sess-1":
			agentSV = sv
		case sv.NonAgent && sv.Cmd == "nvim":
			nvimSV = sv
		case sv.NonAgent && sv.Cmd == "zsh":
			ternSV = sv
		}
	}
	if agentSV == nil || nvimSV == nil || ternSV == nil {
		t.Fatalf("missing expected rows: agent=%+v nvim=%+v tern=%+v", agentSV, nvimSV, ternSV)
	}
	if !adopt.IsNonAgentID(nvimSV.Key) || nvimSV.Kind != "pane" || nvimSV.Mux != "tmux" || nvimSV.LocationKey != locTmux.Key() || nvimSV.LocationPath != "work / dev" {
		t.Fatalf("unexpected tmux non-agent SessionView: %+v", nvimSV)
	}
	if nvimSV.State != state.Live || nvimSV.Activity != "" || nvimSV.Waiting != "" || nvimSV.Unread || nvimSV.Harness != "" {
		t.Fatalf("non-agent row polluted agent runtime state: %+v", nvimSV)
	}
	if !adopt.IsNonAgentID(ternSV.Key) || ternSV.Kind != "pane" || ternSV.Mux != "tern" || ternSV.LocationKey != locTern.Key() || ternSV.LocationPath != "lab / shell" {
		t.Fatalf("unexpected Tern non-agent SessionView: %+v", ternSV)
	}

	// ExcludeNonAgent (used by MCP ax_list_sessions) hides non-agent panes.
	mcpSnap, err := svc.Snapshot(ctx, ListOptions{ExcludeNonAgent: true})
	if err != nil || len(mcpSnap.Sessions) != 1 || mcpSnap.Sessions[0].ID != "sess-1" {
		t.Fatalf("ExcludeNonAgent failed: %+v, err=%v", mcpSnap.Sessions, err)
	}

	// Working/Waiting state filters never return non-agent panes.
	for _, st := range []string{"working", "waiting", "dormant"} {
		filtered, err := svc.Snapshot(ctx, ListOptions{State: st})
		if err != nil {
			t.Fatalf("Snapshot(state=%s): %v", st, err)
		}
		for _, sv := range filtered.Sessions {
			if sv.NonAgent {
				t.Fatalf("state=%s included non-agent pane: %+v", st, sv)
			}
		}
	}

	// Relay report (BuildLocalReport) never exports non-agent panes.
	rep, err := svc.BuildLocalReport(ctx)
	if err != nil {
		t.Fatalf("BuildLocalReport: %v", err)
	}
	for _, ws := range rep.Sessions {
		if adopt.IsNonAgentID(ws.ID) {
			t.Fatalf("BuildLocalReport leaked non-agent pane: %+v", ws)
		}
	}

	// Turns emits explicit "screen" role for non-agent panes.
	turns, err := svc.Turns(ctx, ternSV.Key, 20, true)
	if err != nil || len(turns) != 1 || turns[0].Role != "screen" || !strings.Contains(turns[0].Text, "uptime") {
		t.Fatalf("Turns(non-agent) = %+v, err=%v", turns, err)
	}

	// Tern non-agent SessionTargetLayout returns single-pane non-controllable layout;
	// PlanSessionTerminal returns errTernTerminal (never falls through to tmux resume!).
	layout, err := svc.SessionTargetLayout(ctx, ternSV.Key)
	if err != nil || layout.Mux != "tern" || layout.Controllable || len(layout.Panes) != 1 || layout.Panes[0].Kind != "shell" {
		t.Fatalf("Tern SessionTargetLayout(non-agent) = %+v, err=%v", layout, err)
	}
	if _, err := svc.PlanSessionTerminal(ctx, ternSV.Key, TerminalOptions{}); !errors.Is(err, errTernTerminal) {
		t.Fatalf("PlanSessionTerminal(Tern non-agent) = %v, want errTernTerminal", err)
	}

	// Focus focuses the exact non-agent pane.
	if err := svc.Focus(ctx, nvimSV.Key); err != nil {
		t.Fatalf("Focus(non-agent): %v", err)
	}
	if !slices.Equal(fm.focused, []string{"tmux::%2"}) {
		t.Fatalf("focused = %v, want [tmux::%%2]", fm.focused)
	}

	// Agent-only mutations reject non-agent panes with ErrInvalidInput.
	if err := svc.Send(ctx, SendOptions{ID: nvimSV.Key, Text: "echo hi", Enter: true}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Send(non-agent) = %v, want ErrInvalidInput", err)
	}
	if err := svc.Resume(ctx, ResumeOptions{ID: nvimSV.Key}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Resume(non-agent) = %v, want ErrInvalidInput", err)
	}
	if err := svc.SetPermissions(ctx, nvimSV.Key, "on"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("SetPermissions(non-agent) = %v, want ErrInvalidInput", err)
	}
	name := "nope"
	if err := svc.UpdateMeta(ctx, nvimSV.Key, MetaPatch{Name: &name}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("UpdateMeta(non-agent) = %v, want ErrInvalidInput", err)
	}
	if err := svc.Kill(ctx, nvimSV.Key); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Kill(non-agent) = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.MoveSession(ctx, nvimSV.Key, locTern); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("MoveSession(non-agent) = %v, want ErrInvalidInput", err)
	}
	if _, err := svc.Convert(ctx, ConvertOptions{ID: nvimSV.Key, To: "codex"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("Convert(non-agent) = %v, want ErrInvalidInput", err)
	}
}

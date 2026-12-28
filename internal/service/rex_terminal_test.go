package service

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type rexTerminalTestMux struct{ *fakeMux }

func (rexTerminalTestMux) ActiveMembers() []string { return []string{"tmux", "rex"} }

func TestRexTerminalPinsAndDeferredResume(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "01000000-0000-4000-8000-000000000001"
	const block = "block:01000000-0000-4000-8000-000000000002"
	loc := mux.Location{Instance: "rex::rex:local", SessionID: "session:s", WindowID: "window:w", Session: "dev", Window: "shell"}
	p := mux.Pane{ID: "rex::" + block, Location: loc, Locator: "rex:" + block, Cmd: "claude", PID: 54321, Agent: "claude", SessionID: id, Tag: id}
	m := rexTerminalTestMux{&fakeMux{active: true, inv: mux.Inventory{Scope: "composite", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}}}
	cfg := config.Default()
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "claude"}}}
	}})
	ctx := t.Context()
	pending, err := svc.PlanSessionTerminal(ctx, id, TerminalOptions{})
	if err != nil || !pending.NeedsTmuxResume {
		t.Fatal(pending, err)
	}
	pins := TerminalOptions{Location: loc, PaneID: block}
	if _, err := svc.PlanSessionTerminal(ctx, id, pins); err == nil {
		t.Fatal("stale Rex pin allowed tmux resume")
	}
	m.inv.Panes = []mux.Pane{p}
	if _, err := svc.FinalizeSessionTerminal(ctx, pending); err == nil || len(m.opened) != 0 {
		t.Fatalf("resumed live Rex Session: %v %v", m.opened, err)
	}
	plan, err := svc.PlanSessionTerminal(ctx, id, pins)
	if err != nil || plan.Mode != RexTerminalMode || plan.NeedsTmuxResume || plan.paneID != block {
		t.Fatal(plan, err)
	}
	if _, err := svc.PlanLocationTerminalWithOptions(ctx, loc, block, TerminalOptions{}); err == nil {
		t.Fatal("agent accepted as shell")
	}
	for _, bad := range []TerminalOptions{{Yolo: true}, {Args: "--other"}, {Location: loc}, {Location: loc, PaneID: "tmux::" + block}, {Location: loc, PaneID: "block:elsewhere"}} {
		if _, err := svc.PlanSessionTerminal(ctx, id, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	for _, field := range []string{"instance", "session", "window", "foreground"} {
		changed := p
		switch field {
		case "instance":
			changed.Location.Instance += "2"
		case "session":
			changed.Location.SessionID += "2"
		case "window":
			changed.Location.WindowID += "2"
		case "foreground":
			changed.PID++
		}
		m.inv.Panes[0] = changed
		if _, err := svc.FinalizeSessionTerminal(ctx, plan); err == nil {
			t.Fatalf("accepted changed %s", field)
		}
	}
	p.Agent, p.SessionID, p.Tag, p.Cmd = "", "", "", "zsh"
	m.inv.Panes[0] = p
	shell, err := svc.PlanLocationTerminalWithOptions(ctx, loc, block, TerminalOptions{})
	if err != nil || shell.Mode != RexTerminalMode {
		t.Fatal(shell, err)
	}
	m.inv.Panes[0].PID++
	if _, err := svc.FinalizeSessionTerminal(ctx, shell); err == nil {
		t.Fatal("attached a replacement shell")
	}
}

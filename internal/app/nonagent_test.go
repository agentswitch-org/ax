package app

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
)

type nonAgentAppMux struct {
	inv     mux.Inventory
	focused []string
}

func (m *nonAgentAppMux) Active() bool                                            { return true }
func (m *nonAgentAppMux) HasWindows() bool                                        { return true }
func (m *nonAgentAppMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *nonAgentAppMux) Panes() []mux.Pane                                       { return slices.Clone(m.inv.Panes) }
func (m *nonAgentAppMux) Focus(target string) error {
	m.focused = append(m.focused, target)
	return nil
}
func (m *nonAgentAppMux) Send(string, string, bool) error   { return nil }
func (m *nonAgentAppMux) Interrupt(string) error            { return nil }
func (m *nonAgentAppMux) PaneTail(string, int) string       { return "" }
func (m *nonAgentAppMux) MoveWindow(string, string) error   { return nil }
func (m *nonAgentAppMux) CloseWindow(string) error          { return nil }
func (m *nonAgentAppMux) Inventory() (mux.Inventory, error) { return m.inv, nil }

func TestAppListExcludesNonAgentAndPickFocusesPane(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	t.Setenv("AX_CONFIG", home+"/nonexistent-config.toml")

	loc := mux.Location{Instance: "1:100", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	shellPane := mux.Pane{ID: "%5", Locator: "work:1.0", Location: loc, Cmd: "zsh", Cwd: home, PID: 401, OutputAt: time.Now()}
	mx := &nonAgentAppMux{
		inv: mux.Inventory{
			Scope:   "tmux:/tmp/test.sock",
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:   []mux.Pane{shellPane},
		},
	}

	a := New(Deps{Mux: mx})

	// CLI `ax list` (listView) MUST remain free of non-agent panes.
	lv := a.listView("", retention.ActiveOnly, false)
	for _, s := range lv.Sessions {
		if s.NonAgent || adopt.IsNonAgentID(s.ID) {
			t.Fatalf("listView leaked non-agent pane: %+v", s)
		}
	}

	// Interactive picker (loadPickView) surfaces the live non-agent pane.
	pv := a.loadPickView()
	if len(pv.Sessions) != 1 || !pv.Sessions[0].NonAgent || pv.Sessions[0].Process != "zsh" {
		t.Fatalf("loadPickView did not surface non-agent pane: %+v", pv.Sessions)
	}
	paneSess := pv.Sessions[0]

	// act(Enter) focuses the exact live pane without recording opened metadata.
	if err := a.act(finder.Choice{Config: config.Default(), Picked: []session.Session{paneSess}}); err != nil {
		t.Fatalf("act(focus non-agent): %v", err)
	}
	if !slices.Equal(mx.focused, []string{"%5"}) {
		t.Fatalf("focused = %v, want [%%5]", mx.focused)
	}

	// act rejects agent-only Fork / Permissions choices on non-agent panes.
	if err := a.act(finder.Choice{Config: config.Default(), Picked: []session.Session{paneSess}, Fork: true}); err == nil || !strings.Contains(err.Error(), "non-agent") {
		t.Fatalf("expected fork rejection on non-agent pane, got %v", err)
	}
	if err := a.act(finder.Choice{Config: config.Default(), Picked: []session.Session{paneSess}, Permissions: "on"}); err == nil || !strings.Contains(err.Error(), "non-agent") {
		t.Fatalf("expected permissions rejection on non-agent pane, got %v", err)
	}
}

package finder

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/view"
)

type nonAgentPickerMux struct {
	inv     mux.Inventory
	screens map[string]string
	focused []string
}

func (m *nonAgentPickerMux) Active() bool                                            { return true }
func (m *nonAgentPickerMux) HasWindows() bool                                        { return true }
func (m *nonAgentPickerMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *nonAgentPickerMux) Panes() []mux.Pane                                       { return slices.Clone(m.inv.Panes) }
func (m *nonAgentPickerMux) Focus(w string) error {
	m.focused = append(m.focused, w)
	return nil
}
func (m *nonAgentPickerMux) Send(string, string, bool) error   { return nil }
func (m *nonAgentPickerMux) Interrupt(string) error            { return nil }
func (m *nonAgentPickerMux) PaneTail(string, int) string       { return "" }
func (m *nonAgentPickerMux) MoveWindow(string, string) error   { return nil }
func (m *nonAgentPickerMux) CloseWindow(string) error          { return nil }
func (m *nonAgentPickerMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *nonAgentPickerMux) ReadScreen(target string) (string, error) {
	return m.screens[target], nil
}

func newNonAgentTestPicker(t *testing.T) (*picker, session.Session, session.Session, mux.Location, mux.Location) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now().UTC().Truncate(time.Second)

	locShared := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	locShellOnly := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@2", Window: "shell"}

	agentPane := mux.Pane{ID: "tmux::%1", Locator: "work:1.0", Location: locShared, Cmd: "claude", SessionID: "agent-1", Cwd: "/work/repo", PID: 101}
	nvimPane := mux.Pane{ID: "tmux::%2", Locator: "work:1.1", Location: locShared, Cmd: "nvim", Title: "app.go - NVIM", Cwd: "/work/repo", PID: 102, OutputAt: now}
	shellPane := mux.Pane{ID: "tmux::%3", Locator: "work:2.0", Location: locShellOnly, Cmd: "zsh", Cwd: "/work/shell", PID: 103, OutputAt: now.Add(-time.Minute)}

	inv := &mux.Inventory{
		Scope: "tmux:/tmp/test.sock",
		Windows: map[string]mux.LocationRecord{
			locShared.Key():    {Location: locShared, Agents: []string{"agent-1"}},
			locShellOnly.Key(): {Location: locShellOnly},
		},
		Panes:        []mux.Pane{agentPane, nvimPane, shellPane},
		LiveSessions: map[string]mux.Pane{"agent-1": agentPane},
	}

	agentSess := session.Session{
		Details: session.Details{ID: "agent-1", Harness: "claude", Dir: "/work/repo", Title: "Fix tests", Last: now},
	}
	cfg := config.Default()
	cfg.Columns = []string{"harness", "name", "dir", "win"}
	cfg.Binds = []config.Bind{{Key: "g", Run: "echo hi"}}

	sessions := []session.Session{agentSess}
	loc := map[string]string{"agent-1": agentPane.Locator}
	c := service.Catalog{Sessions: sessions, Inventory: inv, Locators: loc}
	sessions, meta := c.Project(cfg.HarnessNames(), nil, true).Rows()

	mx := &nonAgentPickerMux{
		inv:     *inv,
		screens: map[string]string{"tmux::%2": "func main() {}\n-- NORMAL --\n"},
	}
	p := &picker{
		View: View{
			Config:    cfg,
			Sessions:  sessions,
			Meta:      meta,
			Inventory: inv,
			OnPlace: func(config.Config, []session.Session, []session.Session, mux.Location) (mux.Location, map[string]error) {
				return mux.Location{}, nil
			},
			OnKill:    func([]session.Session) error { return nil },
			OnArchive: func([]ArchiveChange) map[string]error { return nil },
		},
		mx:        mx,
		km:        keys.Build[[]string](nil),
		collapsed: map[string]bool{},
		marks:     map[string]bool{},
		visual:    -1,
		scope:     scopeMain,
		archive:   retention.ActiveOnly,
	}
	p.applyLocations(inv, nil)
	p.recompute()

	var nvimRow session.Session
	for _, s := range sessions {
		if s.NonAgent && s.Process == "nvim" {
			nvimRow = s
			break
		}
	}
	if !nvimRow.NonAgent {
		t.Fatalf("expected discovered nvim non-agent row in %+v", sessions)
	}
	return p, agentSess, nvimRow, locShared, locShellOnly
}

func TestNonAgentTogglePersistsAndFiltersCleanly(t *testing.T) {
	p, _, nvimRow, _, _ := newNonAgentTestPicker(t)

	// Visible by default: 1 agent + 2 non-agent panes.
	if len(p.matches) != 3 {
		t.Fatalf("initial matches = %d, want 3", len(p.matches))
	}
	if p.summary.Sessions != 1 || p.summary.Total != 1 || p.summary.Live != 1 || p.summary.Panes != 2 {
		t.Fatalf("summary polluted by non-agent panes: %+v", p.summary)
	}

	// Pressing 'p' hides non-agent panes and persists in uistate.Prefs.
	p.handle(ev{t: evRune, r: 'p'})
	if !p.hideNonAgentPanes {
		t.Fatal("expected hideNonAgentPanes=true after pressing p")
	}
	if len(p.matches) != 1 || p.summary.Panes != 0 {
		t.Fatalf("expected only agent session visible, matches=%d summary=%+v", len(p.matches), p.summary)
	}
	if saved := uistate.Load(); !saved.HideNonAgentPanes {
		t.Fatalf("HideNonAgentPanes was not persisted: %+v", saved)
	}

	// Pressing 'p' again restores visibility and persists false.
	p.handle(ev{t: evRune, r: 'p'})
	if p.hideNonAgentPanes || len(p.matches) != 3 {
		t.Fatalf("expected non-agent panes shown again: hide=%v matches=%d", p.hideNonAgentPanes, len(p.matches))
	}
	if saved := uistate.Load(); saved.HideNonAgentPanes {
		t.Fatalf("HideNonAgentPanes=false was not persisted: %+v", saved)
	}

	// Panes belong in both All and Live variants, never in child-only or activity views.
	for _, tc := range []struct {
		name  string
		scope scopeMode
		arch  retention.ArchiveFilter
		want  bool
	}{
		{"All", scopeMain, retention.ActiveOnly, true},
		{"Live", scopeLive, retention.ActiveOnly, true},
		{"All+sub", scopeAll, retention.ActiveOnly, true},
		{"Live+sub", scopeLiveAll, retention.ActiveOnly, true},
		{"Subagents", scopeSubagents, retention.ActiveOnly, false},
		{"NeedsYou", scopeNeedsYou, retention.ActiveOnly, false},
		{"Working", scopeWorking, retention.ActiveOnly, false},
		{"Idle", scopeIdle, retention.ActiveOnly, false},
		{"Archived", scopeAll, retention.ArchivedOnly, false},
	} {
		p.scope, p.archive = tc.scope, tc.arch
		p.recompute()
		found := p.matchIndexOf(session.Key(nvimRow)) >= 0
		if found != tc.want {
			t.Fatalf("scope %s: nvim visible=%v, want %v", tc.name, found, tc.want)
		}
	}
}

func TestNonAgentTargetGroupingAndShellOnlyLocationEnter(t *testing.T) {
	p, agentSess, nvimRow, locShared, locShellOnly := newNonAgentTestPicker(t)

	// Group by Target ("location"): agent-1 and nvim share work / dev!
	p.groupBy = "location"
	p.recompute()
	if len(p.groupRows) != 2 {
		t.Fatalf("expected 2 Target groups (work/dev and work/shell), got %+v", p.groupRows)
	}
	byKey := map[string]groupRow{}
	for _, g := range p.groupRows {
		byKey[g.key] = g
	}
	shared := byKey[locShared.Key()]
	if shared.label != "work / dev" || len(shared.members) != 2 || shared.live != 1 || shared.panes != 1 {
		t.Fatalf("unexpected shared Target group: %+v", shared)
	}
	hdr := view.StripANSI(p.headerLine(shared, -1, 120))
	if !strings.Contains(hdr, "work / dev") || !strings.Contains(hdr, "1 session · 1 pane") {
		t.Fatalf("unexpected shared Target header: %q", hdr)
	}
	shellOnly := byKey[locShellOnly.Key()]
	if shellOnly.label != "work / shell" || len(shellOnly.members) != 1 || shellOnly.live != 0 || shellOnly.panes != 1 {
		t.Fatalf("unexpected shell-only Target group: %+v", shellOnly)
	}
	shellHdr := view.StripANSI(p.headerLine(shellOnly, -1, 120))
	if !strings.Contains(shellHdr, "1 pane") || strings.Contains(shellHdr, "session") {
		t.Fatalf("unexpected shell-only Target header: %q", shellHdr)
	}

	// Verify agent-1 and nvim are both in shared group and nvim row uses subdued styling.
	if p.matchIndexOf(session.Key(agentSess)) < 0 || p.matchIndexOf(session.Key(nvimRow)) < 0 {
		t.Fatalf("expected both agent and nvim visible under Target grouping")
	}
	nvimIdx := p.matchIndexOf(session.Key(nvimRow))
	p.cursor = 0 // move cursor away so nvim row renders unhighlighted
	rowANSI := p.rowLine(nvimIdx, 120)
	if !strings.Contains(rowANSI, "38;5;240") && !strings.Contains(rowANSI, "38;5;245") {
		t.Fatalf("expected subdued non-agent ANSI styling on rowLine: %q", rowANSI)
	}

	// In Locations sidebar, selecting the shell-only Target STILL uses enterFocus (AGENTS.md).
	p.chooseLocation(locationRow{Location: locShellOnly})
	if got := p.locationEnterAction(); got != enterFocus {
		t.Fatalf("shell-only Target locationEnterAction = %q, want %q", got, enterFocus)
	}
}

func TestNonAgentEnterPreviewAndActionGuards(t *testing.T) {
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("TERN_PANE", "")
	t.Setenv("TERN_PANE_SOCKET", "")
	p, _, nvimRow, _, _ := newNonAgentTestPicker(t)
	nvimIdx := p.matchIndexOf(session.Key(nvimRow))
	if nvimIdx < 0 {
		t.Fatal("nvim row missing")
	}
	p.cursor = nvimIdx

	// Preview reads read-only screen capture via ScreenReader.
	res := previewLines(p.View, p.mx, p.Inventory, nvimRow, "")
	if !strings.Contains(strings.Join(res.lines, "\n"), "func main()") {
		t.Fatalf("expected live screen preview for non-agent pane, got %+v", res.lines)
	}
	if hint := p.enterHint(); hint != "focus pane" {
		t.Fatalf("enterHint() = %q, want %q", hint, "focus pane")
	}

	// Guard every agent-only action cleanly with "Not an agent Session" flash.
	guarded := []keys.Action{
		keys.Fork, keys.Label, keys.Rename,
		keys.OpenArgs, keys.Bind, keys.Permissions,
		keys.Move, keys.OpenWin, keys.Yank,
	}
	for _, action := range guarded {
		p.flashText, p.notice, p.choice = "", "", Choice{}
		done := p.dispatch(action)
		if done {
			t.Fatalf("action %q unexpectedly closed picker on non-agent pane", action)
		}
		if !strings.Contains(view.StripANSI(p.flashText), "Not an agent Session") {
			t.Fatalf("action %q did not flash 'Not an agent Session': flash=%q notice=%q", action, view.StripANSI(p.flashText), p.notice)
		}
	}

	p.OnKill = func([]session.Session) error { t.Fatal("stopped editor"); return nil }
	p.OnArchive = func([]ArchiveChange) map[string]error { t.Fatal("archived editor"); return nil }
	p.confirmFn = func(msg string) bool { return strings.Contains(msg, "Hide") }
	for _, action := range []keys.Action{keys.Kill, keys.ToggleArchived} {
		p.dispatch(action)
		if p.matchIndexOf(session.Key(nvimRow)) >= 0 {
			t.Fatalf("editor still visible after %s", action)
		}
		p.resetView()
		p.cursor = p.matchIndexOf(session.Key(nvimRow))
	}

	// Enter selects the non-agent pane cleanly for focus handoff.
	p.flashText, p.choice = "", Choice{}
	if !p.handle(ev{t: evEnter}) {
		t.Fatal("Enter on non-agent pane should finish picker with focus choice")
	}
	if len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != nvimRow.ID || !p.choice.Picked[0].NonAgent {
		t.Fatalf("unexpected Enter choice: %+v", p.choice)
	}

	// Focusing via adopt.FocusNonAgent focuses the exact mux pane.
	if err := adopt.FocusNonAgent(p.mx, p.choice.Picked[0].ID, p.Config.HarnessNames()); err != nil {
		t.Fatalf("FocusNonAgent: %v", err)
	}
	mx := p.mx.(*nonAgentPickerMux)
	if !slices.Equal(mx.focused, []string{"tmux::%2"}) {
		t.Fatalf("focused = %v, want [tmux::%%2]", mx.focused)
	}
}

package adopt

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type nonAgentTestMux struct {
	inv     mux.Inventory
	focused []string
	screens map[string]string
}

func (m *nonAgentTestMux) Active() bool                                            { return true }
func (m *nonAgentTestMux) HasWindows() bool                                        { return true }
func (m *nonAgentTestMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *nonAgentTestMux) Panes() []mux.Pane                                       { return slices.Clone(m.inv.Panes) }
func (m *nonAgentTestMux) Focus(target string) error {
	m.focused = append(m.focused, target)
	return nil
}
func (m *nonAgentTestMux) Send(string, string, bool) error   { return nil }
func (m *nonAgentTestMux) Interrupt(string) error            { return nil }
func (m *nonAgentTestMux) PaneTail(string, int) string       { return "" }
func (m *nonAgentTestMux) MoveWindow(string, string) error   { return nil }
func (m *nonAgentTestMux) CloseWindow(string) error          { return nil }
func (m *nonAgentTestMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *nonAgentTestMux) ReadScreen(target string) (string, error) {
	return m.screens[target], nil
}

func TestDiscoverNonAgentPanesExclusionsAndIdentity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("TERM_PROGRAM", "")
	t.Setenv("TERN_PANE", "")
	t.Setenv("TERN_PANE_SOCKET", "")
	now := time.Now().UTC().Truncate(time.Second)

	locDev := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	locOps := mux.Location{Instance: "tmux::1:100", SessionID: "$1", Session: "work", WindowID: "@2", Window: "ops"}
	locTern := mux.Location{Instance: "tern::tern:w1", SessionID: "1", Session: "lab", WindowID: "2", Window: "notes"}
	locViewer := mux.Location{Instance: "tmux::1:100", SessionID: "$9", Session: "ax-tern-deadbeef", WindowID: "@9", Window: "dev"}

	saved := session.Session{
		Details: session.Details{ID: "sess-saved-1", Harness: "claude", Dir: "/work/repo", Title: "Refactor auth", Last: now},
	}

	inv := &mux.Inventory{
		Scope: "composite:tmux+tern",
		Windows: map[string]mux.LocationRecord{
			locDev.Key():  {Location: locDev},
			locOps.Key():  {Location: locOps},
			locTern.Key(): {Location: locTern},
		},
		Panes: []mux.Pane{
			// 1. Saved agent pane -> must be excluded from non-agent rows
			{ID: "tmux::%1", Locator: "work:1.0", Location: locDev, Cmd: "claude", SessionID: "sess-saved-1", Cwd: "/work/repo", PID: 101},
			// 2. Native agent pane (unlinked harness) -> must be excluded from non-agent rows
			{ID: "tmux::%2", Locator: "work:1.1", Location: locDev, Cmd: "agy", Cwd: "/work/repo", PID: 102},
			// 3. Live non-agent shell sharing locDev -> INCLUDE
			{ID: "tmux::%3", Locator: "work:1.2", Location: locDev, Cmd: "-zsh", Cwd: "/work/repo", PID: 103, OutputAt: now},
			// 4. Live non-agent editor in locOps -> INCLUDE
			{ID: "tmux::%4", Locator: "work:2.0", Location: locOps, Cmd: "/usr/local/bin/nvim", Title: "main.go - NVIM", Cwd: "/work/repo", PID: 104, OutputAt: now},
			// 5. Dead pane -> EXCLUDE
			{ID: "tmux::%5", Locator: "work:2.1", Location: locOps, Cmd: "zsh", Cwd: "/work/repo", PID: 105, Dead: true},
			// 6. AX picker popup / command panes -> EXCLUDE
			{ID: "tmux::%6", Locator: "work:2.2", Location: locOps, Cmd: "ax", Start: "ax pick", Cwd: "/work/repo", PID: 106},
			{ID: "tmux::%7", Locator: "work:2.3", Location: locOps, Cmd: "ax", Start: "", Cwd: "/work/repo", PID: 107},
			{ID: "tmux::%8", Locator: "work:2.4", Location: locOps, Cmd: "sh", Start: `exec env AX_ORIGIN_TMUX_PANE=%3 ax pick`, Cwd: "/work/repo", PID: 108},
			// 7. @ax_viewer panes (session prefix or start command) -> EXCLUDE
			{ID: "tmux::%9", Locator: "ax-tern-deadbeef:1.0", Location: locViewer, Cmd: "zsh", Cwd: "/work/repo", PID: 109},
			{ID: "tern::tern:w1-9", Locator: "tern:w1-9", Location: locTern, Cmd: "tmux", Start: "tmux set-option @ax_viewer 1", Cwd: "/work/repo", PID: 110},
			// 8. Linked duplicate of %3 -> EXCLUDE duplicate physical pane
			{ID: "tmux::%3", Locator: "linked:1.2", Location: locOps, Cmd: "-zsh", Cwd: "/work/repo", PID: 103},
			// 9. Live Tern non-agent htop pane -> INCLUDE
			{ID: "tern::tern:w1-5", Locator: "tern:w1-5", Location: locTern, Cmd: "htop", Title: "htop", Cwd: "/work/notes", PID: 111, OutputAt: now},
			// 10. Stale @ax_session tag on a pane that exited back to zsh -> INCLUDE
			{ID: "tmux::%10", Locator: "work:2.5", Location: locOps, Cmd: "zsh", Tag: "old-exited-uuid", Cwd: "/work/ops", PID: 112},
		},
	}

	names := map[string]bool{"claude": true, "agy": true, "codex": true}
	mx := &nonAgentTestMux{
		inv: *inv,
		screens: map[string]string{
			"tmux::%3":        "$ ls -la\nREADME.md\n",
			"tern::tern:w1-5": "CPU  [||| 12%]\n",
		},
	}

	// Verify adopt.Discover stays completely unchanged (agent Sessions only).
	discovered, _, gotInv, err := Discover(mx, []session.Session{saved}, names)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(discovered) != 2 {
		t.Fatalf("Discover returned %d sessions, want 2 (1 saved + 1 native agy): %+v", len(discovered), discovered)
	}
	for _, s := range discovered {
		if s.NonAgent || IsNonAgentID(s.ID) {
			t.Fatalf("Discover leaked non-agent row: %+v", s)
		}
	}

	// Verify DiscoverNonAgentPanes returns only the 4 live non-agent panes.
	nonAgents, paneMap := NonAgentPanes(gotInv, discovered, names)
	if len(nonAgents) != 4 {
		t.Fatalf("NonAgentPanes returned %d rows, want 4: %+v", len(nonAgents), nonAgents)
	}

	byTarget := map[string]session.Session{}
	for _, s := range nonAgents {
		if !s.NonAgent || !s.IsNonAgent() {
			t.Fatalf("row missing NonAgent flag: %+v", s)
		}
		if !IsNonAgentID(s.ID) || IsNativeID(s.ID) {
			t.Fatalf("expected proc-<24hex> ID distinct from pane-*, got %q", s.ID)
		}
		if s.Harness != "" {
			t.Fatalf("non-agent row must not claim an agent harness: %+v", s)
		}
		byTarget[s.LivePane] = s
	}

	zshRow, ok := byTarget["tmux::%3"]
	if !ok || zshRow.Process != "zsh" || zshRow.Mux != "tmux" || zshRow.Dir != "/work/repo" {
		t.Fatalf("unexpected zsh row: %+v", zshRow)
	}
	nvimRow, ok := byTarget["tmux::%4"]
	if !ok || nvimRow.Process != "nvim" || nvimRow.Mux != "tmux" || !strings.Contains(nvimRow.Title, "main.go - NVIM") {
		t.Fatalf("unexpected nvim row: %+v", nvimRow)
	}
	htopRow, ok := byTarget["tern::tern:w1-5"]
	if !ok || htopRow.Process != "htop" || htopRow.Mux != "tern" || htopRow.Title != "lab / notes" {
		t.Fatalf("unexpected htop row: %+v", htopRow)
	}
	staleTagShell, ok := byTarget["tmux::%10"]
	if !ok || staleTagShell.Process != "zsh" {
		t.Fatalf("expected shell with stale tag to be discovered as non-agent pane: %+v", staleTagShell)
	}
	if _, ok := paneMap[zshRow.ID]; !ok {
		t.Fatalf("paneMap missing zsh row %q", zshRow.ID)
	}

	// FocusNonAgent focuses the exact verified pane.
	if err := FocusNonAgent(mx, zshRow.ID, names); err != nil {
		t.Fatalf("FocusNonAgent: %v", err)
	}
	if !slices.Equal(mx.focused, []string{"tmux::%3"}) {
		t.Fatalf("focused = %v, want [tmux::%%3]", mx.focused)
	}

	// ReadNonAgentScreen captures read-only pane output.
	_, screen, err := ReadNonAgentScreen(mx, gotInv, htopRow.ID, names)
	if err != nil || !strings.Contains(screen, "CPU") {
		t.Fatalf("ReadNonAgentScreen: screen=%q err=%v", screen, err)
	}
}

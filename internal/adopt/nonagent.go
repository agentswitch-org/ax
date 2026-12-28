package adopt

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func nonAgentID(scope string, p mux.Pane, cmd string) string {
	return paneSyntheticID("proc-", scope, p, cmd)
}

// IsNonAgentID reports whether key is a synthetic non-agent pane identifier
// (proc-<24hex>), distinct from native agent pane handles (pane-<24hex>).
func IsNonAgentID(key string) bool { return isSyntheticID(key, "proc-") }

func skipCmdPrefixes(argv []string) []string {
	for len(argv) > 0 && (argv[0] == "exec" || argv[0] == "env" || strings.Contains(argv[0], "=")) {
		argv = argv[1:]
	}
	return argv
}

// NormalizeProcessName extracts a clean foreground process label (e.g. zsh,
// nvim, htop, python3) from a mux Pane's Cmd or Start command.
func NormalizeProcessName(p mux.Pane) string {
	raw := strings.TrimSpace(p.Cmd)
	if raw == "" && strings.TrimSpace(p.Start) != "" {
		if cmds, err := shell.Commands(p.Start); err == nil && len(cmds) > 0 {
			if rest := skipCmdPrefixes(cmds[0]); len(rest) > 0 {
				raw = rest[0]
			}
		}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "pane"
	}
	raw = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(raw), "-"), ".exe"))
	if raw == "" {
		return "pane"
	}
	return raw
}

func isViewerPane(p mux.Pane) bool {
	return strings.HasPrefix(p.Location.Session, "ax-tern-") || strings.HasPrefix(p.Location.Session, "ax-web-") ||
		strings.Contains(p.Start, "@ax_viewer") || strings.Contains(p.Start, "ax-tern-") || strings.Contains(p.Start, "ax-web-")
}

func startRunsAXPicker(start string) bool {
	if strings.TrimSpace(start) == "" {
		return false
	}
	cmds, err := shell.Commands(start)
	return err == nil && commandsRunAXPicker(cmds, 0)
}

func commandsRunAXPicker(cmds [][]string, depth int) bool {
	if depth > 3 {
		return false
	}
	for _, argv := range cmds {
		argv = skipCmdPrefixes(argv)
		if len(argv) == 0 {
			continue
		}
		base := strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(filepath.Base(argv[0]), "-")), ".exe")
		rest := argv[1:]
		if base == "ax" {
			sub := ""
			for _, arg := range rest {
				if !strings.HasPrefix(arg, "-") {
					sub = arg
					break
				}
			}
			if sub == "" || sub == "pick" {
				return true
			}
			continue
		}
		if mux.IsInteractiveShell(base) {
			for j := 0; j+1 < len(rest); j++ {
				if rest[j] == "-c" || rest[j] == "-lc" {
					if nested, err := shell.Commands(rest[j+1]); err == nil && commandsRunAXPicker(nested, depth+1) {
						return true
					}
					break
				}
			}
		}
	}
	return false
}

func isAXPickerPane(p mux.Pane) bool {
	if strings.Contains(p.Start, "AX_ORIGIN_TMUX_PANE=") || strings.Contains(p.Start, "AX_ORIGIN_TERN_PANE=") {
		return true
	}
	cmd := strings.ToLower(NormalizeProcessName(p))
	if cmd == "ax" && strings.TrimSpace(p.Start) == "" {
		return true
	}
	return (cmd == "ax" || cmd == "env" || mux.IsInteractiveShell(cmd)) && startRunsAXPicker(p.Start)
}

func paneMuxName(scope string, loc mux.Location) string {
	if strings.HasPrefix(loc.Instance, "rex:") {
		return "rex"
	}
	if strings.HasPrefix(loc.Instance, "tern:") {
		return "tern"
	}
	if owner, _, ok := mux.UnwrapValue(loc.Instance); ok && owner != "" {
		return owner
	}
	backend, _, _ := strings.Cut(scope, ":")
	if backend == "" || backend == "none" || backend == "composite" {
		return ""
	}
	return backend
}

func replaceControlSpaces(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

func sanitizePaneText(s string) string { return strings.TrimSpace(replaceControlSpaces(s)) }

func nonAgentTitle(p mux.Pane, cmd string) string {
	cleanTitle := sanitizePaneText(p.Title)
	cleanWin := sanitizePaneText(p.Location.Window)
	targetLabel := sanitizePaneText(p.Location.DisplayPath())
	if targetLabel == "" && p.Locator != "" && p.Locator != p.ID {
		targetLabel = sanitizePaneText(p.Locator)
	}
	if cleanTitle != "" && !strings.EqualFold(cleanTitle, cmd) && cleanTitle != cleanWin && cleanTitle != targetLabel {
		if targetLabel != "" && !strings.Contains(cleanTitle, targetLabel) {
			return cleanTitle + " · " + targetLabel
		}
		return cleanTitle
	}
	if targetLabel != "" {
		return targetLabel
	}
	return cmp.Or(cleanWin, cmd)
}

func isEligibleNonAgentPane(p mux.Pane, names map[string]bool, harnesses []config.Harness) bool {
	return !p.Managed && !p.Dead && !p.CodexOpenElsewhere &&
		p.Target() != "" && p.Location.WindowID != "" &&
		p.SessionID == "" && p.Agent == "" &&
		!isViewerPane(p) && !isAXPickerPane(p) &&
		p.HarnessForConfig(names, harnesses) == "" && !mux.IsCodexPaneForConfig(p, names, harnesses)
}

// DiscoverNonAgentPanes builds read-only non-agent Session rows for live mux
// panes running non-agent processes (shells, editors, tools), excluding dead
// panes, AX picker/popup panes, @ax_viewer panes, and panes owned by any
// discovered agent Session.
func DiscoverNonAgentPanes(inv *mux.Inventory, sessions []session.Session, names map[string]bool) []session.Session {
	rows, _ := NonAgentPanes(inv, sessions, names)
	return rows
}

// NonAgentPanes returns non-agent picker rows alongside their backing mux.Pane
// indexed by synthetic proc-* ID.
func NonAgentPanes(inv *mux.Inventory, sessions []session.Session, names map[string]bool) ([]session.Session, map[string]mux.Pane) {
	if inv == nil || len(inv.Panes) == 0 {
		return nil, nil
	}
	harnesses := inv.Harnesses()
	claimedID, claimedLocator := map[string]bool{}, map[string]bool{}
	claimID := func(id string) {
		if id == "" {
			return
		}
		claimedID[id] = true
		if _, raw, ok := mux.UnwrapValue(id); ok && raw != "" {
			claimedID[raw] = true
		}
	}
	for _, p := range inv.LiveSessions {
		claimID(p.ID)
		claimID(p.Target())
		if p.Locator != "" {
			claimedLocator[p.Locator] = true
		}
	}
	for _, s := range sessions {
		if !s.NonAgent {
			claimID(s.LivePane)
		}
	}

	var rows []session.Session
	panesByKey := map[string]mux.Pane{}
	seenPaneID := map[string]bool{}
	for _, p := range inv.Panes {
		if !isEligibleNonAgentPane(p, names, harnesses) {
			continue
		}
		if p.ID != "" && (claimedID[p.ID] || seenPaneID[p.ID]) {
			continue
		}
		if _, raw, ok := mux.UnwrapValue(p.ID); ok && raw != "" && claimedID[raw] {
			continue
		}
		if t := p.Target(); t != "" && claimedID[t] {
			continue
		}
		if p.Locator != "" && claimedLocator[p.Locator] {
			continue
		}

		cmd := NormalizeProcessName(p)
		key := nonAgentID(inv.Scope, p, cmd)
		if _, dup := panesByKey[key]; dup {
			continue
		}
		if p.ID != "" {
			seenPaneID[p.ID] = true
		}
		lastAt := cmp.Or(p.OutputAt, p.StatusAt)
		row := session.Session{
			Details: session.Details{
				ID:    key,
				Dir:   p.Cwd,
				Title: nonAgentTitle(p, cmd),
				Last:  lastAt,
			},
			LivePane: p.Target(),
			NonAgent: true,
			Process:  cmd,
			Mux:      paneMuxName(inv.Scope, p.Location),
		}
		rows = append(rows, row)
		panesByKey[key] = p
	}
	return rows, panesByKey
}

// NonAgentPane resolves a live non-agent pane from an inventory by its proc-* ID.
func NonAgentPane(inv *mux.Inventory, key string, names map[string]bool) (mux.Pane, error) {
	if inv != nil && IsNonAgentID(key) {
		harnesses := inv.Harnesses()
		for _, p := range inv.Panes {
			if !isEligibleNonAgentPane(p, names, harnesses) {
				continue
			}
			cmd := NormalizeProcessName(p)
			if nonAgentID(inv.Scope, p, cmd) == key {
				return p, nil
			}
		}
	}
	return mux.Pane{}, fmt.Errorf("pane is no longer running at this Location")
}

func resolveNonAgentPane(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, *mux.Inventory, error) {
	return resolvePaneFromInventory(mx, inventory, "pane requires an active Client", func(inv *mux.Inventory) (mux.Pane, error) {
		return NonAgentPane(inv, key, names)
	})
}

// FocusNonAgent verifies the live non-agent pane against fresh mux inventory
// and focuses that exact pane/Target through the native mux (or verified Tern
// viewer when visiting a tmux Target from Tern).
func FocusNonAgent(mx mux.Multiplexer, key string, names map[string]bool) error {
	p, inv, err := resolveNonAgentPane(mx, nil, key, names)
	if err != nil {
		return err
	}
	return mux.FocusPane(mx, inv, p)
}

// ReadNonAgentScreen captures a read-only live screen snapshot of a non-agent pane.
func ReadNonAgentScreen(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, string, error) {
	reader, ok := mx.(mux.ScreenReader)
	if !ok {
		return mux.Pane{}, "", fmt.Errorf("this adapter cannot read a pane screen")
	}
	p, _, err := resolveNonAgentPane(mx, inventory, key, names)
	if err != nil {
		return mux.Pane{}, "", err
	}
	text, err := reader.ReadScreen(p.Target())
	return p, text, err
}

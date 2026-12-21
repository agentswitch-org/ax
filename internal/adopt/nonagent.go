package adopt

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func nonAgentID(scope string, p mux.Pane, cmd string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", scope, p.Location.Instance, p.Target(), cmd, p.PID)))
	return fmt.Sprintf("proc-%x", digest[:12])
}

// IsNonAgentID reports whether key is a synthetic non-agent pane identifier
// (proc-<24hex>), distinct from native agent pane handles (pane-<24hex>).
func IsNonAgentID(key string) bool {
	value, ok := strings.CutPrefix(key, "proc-")
	if !ok || len(value) != 24 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// NormalizeProcessName extracts a clean foreground process label (e.g. zsh,
// nvim, htop, python3) from a mux Pane's Cmd or Start command.
func NormalizeProcessName(p mux.Pane) string {
	raw := strings.TrimSpace(p.Cmd)
	if raw == "" && strings.TrimSpace(p.Start) != "" {
		if cmds, err := shell.Commands(p.Start); err == nil && len(cmds) > 0 {
			for _, tok := range cmds[0] {
				if tok == "exec" || tok == "env" || strings.Contains(tok, "=") {
					continue
				}
				raw = tok
				break
			}
		}
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "pane"
	}
	raw = filepath.Base(raw)
	raw = strings.TrimPrefix(raw, "-")
	raw = strings.TrimSuffix(raw, ".exe")
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "pane"
	}
	return raw
}

func isViewerPane(p mux.Pane) bool {
	if strings.HasPrefix(p.Location.Session, "ax-tern-") || strings.HasPrefix(p.Location.Session, "ax-web-") {
		return true
	}
	if strings.Contains(p.Start, "@ax_viewer") || strings.Contains(p.Start, "ax-tern-") || strings.Contains(p.Start, "ax-web-") {
		return true
	}
	return false
}

func startRunsAXPicker(start string) bool {
	if strings.TrimSpace(start) == "" {
		return false
	}
	cmds, err := shell.Commands(start)
	if err != nil {
		return false
	}
	return commandsRunAXPicker(cmds, 0)
}

func commandsRunAXPicker(cmds [][]string, depth int) bool {
	if depth > 3 {
		return false
	}
	for _, argv := range cmds {
		i := 0
		for i < len(argv) {
			tok := argv[i]
			if tok == "exec" || tok == "env" || strings.Contains(tok, "=") {
				i++
				continue
			}
			break
		}
		if i >= len(argv) {
			continue
		}
		base := strings.TrimSuffix(strings.ToLower(strings.TrimPrefix(filepath.Base(argv[i]), "-")), ".exe")
		rest := argv[i+1:]
		if base == "ax" {
			sub := ""
			for _, arg := range rest {
				if strings.HasPrefix(arg, "-") {
					continue
				}
				sub = arg
				break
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
	if cmd == "ax" {
		if strings.TrimSpace(p.Start) == "" {
			return true
		}
		if startRunsAXPicker(p.Start) {
			return true
		}
	}
	if (cmd == "ax" || cmd == "env" || mux.IsInteractiveShell(cmd)) && startRunsAXPicker(p.Start) {
		return true
	}
	return false
}

func paneMuxName(scope string, loc mux.Location) string {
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

func sanitizePaneText(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s))
}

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

func isEligibleNonAgentPane(p mux.Pane, names map[string]bool) bool {
	if p.Dead || p.CodexOpenElsewhere {
		return false
	}
	if p.Target() == "" || p.Location.WindowID == "" {
		return false
	}
	if p.SessionID != "" || p.Agent != "" {
		return false
	}
	if isViewerPane(p) || isAXPickerPane(p) {
		return false
	}
	if p.Harness(names) != "" || isCodexPane(p, names) {
		return false
	}
	return true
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
	claimedID := map[string]bool{}
	claimedLocator := map[string]bool{}
	markClaimed := func(p mux.Pane) {
		if p.ID != "" {
			claimedID[p.ID] = true
			if _, raw, ok := mux.UnwrapValue(p.ID); ok && raw != "" {
				claimedID[raw] = true
			}
		}
		if t := p.Target(); t != "" {
			claimedID[t] = true
		}
		if p.Locator != "" {
			claimedLocator[p.Locator] = true
		}
	}
	for _, p := range inv.LiveSessions {
		markClaimed(p)
	}
	for _, s := range sessions {
		if !s.NonAgent && s.LivePane != "" {
			claimedID[s.LivePane] = true
			if _, raw, ok := mux.UnwrapValue(s.LivePane); ok && raw != "" {
				claimedID[raw] = true
			}
		}
	}

	var rows []session.Session
	panesByKey := map[string]mux.Pane{}
	seenPaneID := map[string]bool{}
	for _, p := range inv.Panes {
		if !isEligibleNonAgentPane(p, names) {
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
		for _, p := range inv.Panes {
			if !isEligibleNonAgentPane(p, names) {
				continue
			}
			cmd := NormalizeProcessName(p)
			if nonAgentID(inv.Scope, p, cmd) == key {
				return p, nil
			}
		}
	}
	return mux.Pane{}, fmt.Errorf("pane is no longer running at this Target")
}

func resolveNonAgentPane(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, *mux.Inventory, error) {
	if inventory == nil {
		inspector, ok := mx.(mux.Inspector)
		if !ok || !mx.Active() {
			return mux.Pane{}, nil, fmt.Errorf("pane requires an active multiplexer")
		}
		inv, err := inspector.Inventory()
		if err != nil {
			return mux.Pane{}, nil, err
		}
		inventory = &inv
	}
	p, err := NonAgentPane(inventory, key, names)
	return p, inventory, err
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

package harness

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
)

// SupportedUpgradeFormat reports whether format is a built-in harness format
// with verified resumable history, argv preservation, and cold-resume checks.
func SupportedUpgradeFormat(format string) bool {
	switch format {
	case "claude", "codex", "opencode", "grok", "antigravity", "omp", "pi":
		return true
	default:
		return false
	}
}

// UpgradeArgResult describes verified options extracted from a live supervised
// harness argv (excluding argv[0]) for a same-Session cold resume.
type UpgradeArgResult struct {
	Extra    []string // safe flags and permission/approval modes to preserve
	Isolated bool     // true when OpenCode was running with --standalone
}

// FilterUpgradeArgs strictly validates a running supervised harness's arguments
// (excluding argv[0]), verifies any embedded session/transcript selector matches
// sessionID or sessionFile, strips only AX-managed selectors/injected routes,
// and preserves verified permission modes and safe interactive options.
// Any unknown, restrictive, non-interactive, positional, or mismatched argument
// causes ok=false (fail closed).
func FilterUpgradeArgs(format, sessionID, sessionFile string, args []string) (UpgradeArgResult, bool) {
	switch format {
	case "omp":
		return filterOMPUpgradeArgs(sessionID, sessionFile, args)
	case "pi":
		return filterPiUpgradeArgs(sessionID, sessionFile, args)
	case "claude":
		return filterClaudeUpgradeArgs(sessionID, sessionFile, args)
	case "codex":
		return filterCodexUpgradeArgs(sessionID, args)
	case "opencode":
		return filterOpenCodeUpgradeArgs(sessionID, args)
	case "grok":
		return filterGrokUpgradeArgs(sessionID, args)
	case "antigravity":
		return filterAntigravityUpgradeArgs(sessionID, args)
	default:
		return UpgradeArgResult{}, false
	}
}

func samePathOrEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b || filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	fiA, errA := os.Stat(a)
	fiB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fiA, fiB)
}

// Never replay a possible second selector as an option's separate operand.
// A native parser may interpret e.g. "--model --continue" as two flags.
func upgradeFlagValue(args []string, i int, names ...string) (string, int, bool) {
	v, next, ok := matchFlagValue(args, i, names...)
	return v, next, ok && (next != i+2 || !strings.HasPrefix(v, "-"))
}

func matchesCommonSafeValueFlag(args []string, i int) (int, bool) {
	_, next, ok := upgradeFlagValue(args, i,
		"--model", "-m", "--effort", "--reasoning-effort", "--agent",
		"--add-dir", "--tools", "--allowedTools", "--allowed-tools", "--allow", "--project",
	)
	return next, ok
}

func isCommonSafeBoolFlag(arg string) bool {
	switch arg {
	case "--no-memory", "--no-subagents", "--disable-web-search", "--no-plan",
		"--no-tools", "--search", "--no-alt-screen", "--no-daemon", "--worktree", "--debug", "--verbose":
		return true
	}
	return false
}

func filterClaudeUpgradeArgs(sessionID, sessionFile string, args []string) (UpgradeArgResult, bool) {
	var res UpgradeArgResult
	selected := false
	for i := 0; i < len(args); {
		if v, next, ok := upgradeFlagValue(args, i, "--session-id"); ok {
			if selected || v != sessionID {
				return UpgradeArgResult{}, false
			}
			selected = true
			i = next
			continue
		}
		if v, next, ok := upgradeFlagValue(args, i, "--resume", "-r"); ok {
			if selected || v != sessionID && !samePathOrEqual(v, sessionFile) {
				return UpgradeArgResult{}, false
			}
			selected = true
			i = next
			continue
		}
		if _, next, ok := upgradeFlagValue(args, i, "--permission-mode"); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if args[i] == "--dangerously-skip-permissions" || args[i] == "--allow-dangerously-skip-permissions" {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		if next, ok := matchesCommonSafeValueFlag(args, i); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if isCommonSafeBoolFlag(args[i]) {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterCodexUpgradeArgs(sessionID string, args []string) (UpgradeArgResult, bool) {
	var res UpgradeArgResult
	i := 0
	if len(args) > 0 && args[0] == "resume" {
		if len(args) < 2 || strings.HasPrefix(args[1], "-") || args[1] != sessionID {
			return UpgradeArgResult{}, false
		}
		i = 2
	}
	for i < len(args) {
		if v, next, ok := matchFlagValue(args, i, "-c", "--config"); ok {
			if strings.HasPrefix(v, "tui.status_line=") || strings.HasPrefix(v, "check_for_update_on_startup=") {
				i = next
				continue
			}
			return UpgradeArgResult{}, false
		}
		if _, next, ok := upgradeFlagValue(args, i, "--sandbox", "-s", "--ask-for-approval", "-a"); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		switch args[i] {
		case "--dangerously-bypass-approvals-and-sandbox", "--approve-for-me", "--full-auto":
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		if next, ok := matchesCommonSafeValueFlag(args, i); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if isCommonSafeBoolFlag(args[i]) {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterOpenCodeUpgradeArgs(sessionID string, args []string) (UpgradeArgResult, bool) {
	var res UpgradeArgResult
	selected := false
	for i := 0; i < len(args); {
		if v, next, ok := upgradeFlagValue(args, i, "--session", "-s"); ok {
			if selected || v != sessionID {
				return UpgradeArgResult{}, false
			}
			selected = true
			i = next
			continue
		}
		switch args[i] {
		case "--standalone":
			res.Isolated = true
			i++
			continue
		case "--auto", "--auto=true", "--auto=false":
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		if next, ok := matchesCommonSafeValueFlag(args, i); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if isCommonSafeBoolFlag(args[i]) {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterGrokUpgradeArgs(sessionID string, args []string) (UpgradeArgResult, bool) {
	var res UpgradeArgResult
	selected := false
	for i := 0; i < len(args); {
		if v, next, ok := upgradeFlagValue(args, i, "--session-id", "-s", "--resume", "-r"); ok {
			if selected || v != sessionID {
				return UpgradeArgResult{}, false
			}
			selected = true
			i = next
			continue
		}
		if _, next, ok := upgradeFlagValue(args, i, "--permission-mode", "--sandbox"); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if args[i] == "--always-approve" {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		if next, ok := matchesCommonSafeValueFlag(args, i); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if isCommonSafeBoolFlag(args[i]) {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterAntigravityUpgradeArgs(sessionID string, args []string) (UpgradeArgResult, bool) {
	var res UpgradeArgResult
	selected := false
	for i := 0; i < len(args); {
		if v, next, ok := upgradeFlagValue(args, i, "--conversation", "--resume", "-r"); ok {
			if selected || v != sessionID {
				return UpgradeArgResult{}, false
			}
			selected = true
			i = next
			continue
		}
		if _, next, ok := upgradeFlagValue(args, i, "--mode"); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		switch args[i] {
		case "--dangerously-skip-permissions", "--dangerously-skip-permissions=true", "--dangerously-skip-permissions=false", "--sandbox":
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		if next, ok := matchesCommonSafeValueFlag(args, i); ok {
			res.Extra = append(res.Extra, args[i:next]...)
			i = next
			continue
		}
		if isCommonSafeBoolFlag(args[i]) {
			res.Extra = append(res.Extra, args[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterOMPUpgradeArgs(sessionID, sessionFile string, args []string) (UpgradeArgResult, bool) {
	routePath, err := filepath.Abs(axdir.StatePath("omp-tui", "route.ts"))
	if err != nil || len(args) < 4 || args[2] != "--extension" || !samePathOrEqual(args[3], routePath) ||
		!(args[0] == "--session-id" && args[1] == sessionID || args[0] == "--resume" && samePathOrEqual(args[1], sessionFile)) {
		return UpgradeArgResult{}, false
	}
	var res UpgradeArgResult
	rest := args[4:]
	for len(rest) > 0 {
		name, value, n := live.OMPOption(rest)
		if n == 0 || n == 2 && strings.HasPrefix(value, "-") && validateOMPArgs(rest[1:2]) != nil {
			return UpgradeArgResult{}, false
		}
		switch name {
		case "--session-id", "--resume", "-r", "--restore", "--session-dir", "--profile", "--cwd",
			"--goal", "--plan-yolo", "--api-key", "--print", "-p":
			return UpgradeArgResult{}, false
		case "--mode":
			if value != "text" {
				return UpgradeArgResult{}, false
			}
		}
		res.Extra = append(res.Extra, rest[:n]...)
		rest = rest[n:]
	}
	if len(res.Extra) > 0 && live.OMPUtility(res.Extra[0]) {
		return UpgradeArgResult{}, false
	}
	return res, true
}

func filterPiUpgradeArgs(sessionID, sessionFile string, args []string) (UpgradeArgResult, bool) {
	if len(args) < 2 ||
		!(args[0] == "--session-id" && args[1] == sessionID || args[0] == "--session" && samePathOrEqual(args[1], sessionFile)) {
		return UpgradeArgResult{}, false
	}
	rest := args[2:]
	if routePath, err := filepath.Abs(axdir.StatePath("pi-tui", "route.ts")); err == nil &&
		len(rest) >= 2 && rest[0] == "--extension" && samePathOrEqual(rest[1], routePath) {
		rest = rest[2:]
	}
	var res UpgradeArgResult
	for i := 0; i < len(rest); {
		if v, next, ok := matchFlagValue(rest, i, "--mode"); ok {
			if v != "text" {
				return UpgradeArgResult{}, false
			}
			res.Extra = append(res.Extra, rest[i:next]...)
			i = next
			continue
		}
		if _, next, ok := upgradeFlagValue(rest, i,
			"--model", "-m", "--provider", "--thinking", "--effort", "--reasoning-effort",
			"--tools", "--add-dir", "--system-prompt", "--append-system-prompt",
		); ok {
			res.Extra = append(res.Extra, rest[i:next]...)
			i = next
			continue
		}
		if slices.Contains([]string{
			"--offline", "--no-skills", "--no-rules", "--no-memory", "--no-subagents",
			"--no-tools", "--no-mcp", "--no-approve", "--disable-web-search", "--no-plan",
			"--no-alt-screen", "--verbose", "--debug",
		}, rest[i]) {
			res.Extra = append(res.Extra, rest[i])
			i++
			continue
		}
		return UpgradeArgResult{}, false
	}
	if !PiRouteAllowed(res.Extra) {
		return UpgradeArgResult{}, false
	}
	return res, true
}

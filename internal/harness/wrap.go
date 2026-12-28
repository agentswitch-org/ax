package harness

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
)

// ShellRoute is for bare commands only. Explicit ax launches still reject
// native selectors rather than interpreting them as attach requests.
type ShellRoute struct {
	Format   string
	Args     []string
	Native   bool
	Selector string
	Continue bool
	Prefix   bool
}

func ClassifyShell(argv []string, terminal bool) (ShellRoute, error) {
	if len(argv) == 0 {
		return ShellRoute{}, errors.New("usage: ax --wrap <harness> [args...]")
	}
	r := ShellRoute{Format: argv[0], Args: argv[1:]}
	switch argv[0] {
	case "claude", "codex", "omp", "pi", "grok", "opencode":
	case "agy":
		r.Format = "antigravity"
	default:
		return r, fmt.Errorf("unsupported shell command %q", argv[0])
	}
	if !terminal || shellUtility(r.Format, r.Args) || !InteractiveCommand(config.Harness{Format: r.Format}, argv) {
		r.Native = true
		return r, nil
	}
	if r.Format == "codex" {
		return r, r.codexSelector()
	}
	return r, r.flagSelector()
}

var shellUtilityWords = map[string][]string{
	"claude": {"accept-program", "auto-mode", "gateway", "import", "logs", "purge", "respawn", "rm", "stop", "kill", "ultrareview"},
	"omp": {
		"agents", "anonymize", "auth-broker", "auth-gateway", "bash", "bench", "browser-relay",
		"cleanse", "clip", "collab", "commit", "completions", "compress", "debug", "dry-balance",
		"find", "gallery", "gc", "git", "grep", "grievances", "if-bench", "images", "join", "mv",
		"play", "predict", "ps", "read", "render", "render-system", "say", "search", "secrets",
		"sh", "share", "shell", "size-bench", "skill", "spot", "ssh", "stream", "tiny-models",
		"token", "toks", "ttsr", "usage", "wm-bench", "worktree", "zsh",
	},
	"pi": {"uninstall", "auth", "mcp"},
	"antigravity": {
		"acp", "agent", "agents", "agentview", "changelog", "conversations", "help", "install", "login",
		"logout", "mcp", "mic-serve", "models", "plugin", "plugins", "remote-control", "server", "update", "usage",
	},
	"grok": {
		"agent", "clone", "completions", "dashboard", "doctor", "du", "disk-usage", "export", "help",
		"inspect", "leader", "login", "logout", "mcp", "memory", "models", "plugin", "sessions",
		"setup", "trace", "update", "usage", "v", "version", "worker", "worktree", "wrap",
	},
	"opencode": {"api", "plugin", "service", "reload", "machine", "pair"},
}

// Additional bare CLI helpers not covered by the managed-plan classifier.
// A word in a prompt, option value or after -- is not a subcommand.
func shellUtility(format string, args []string) bool {
	if end := slices.Index(args, "--"); end >= 0 {
		args = args[:end]
	}
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "-v":
			return true
		case "--hub":
			return format == "antigravity"
		case "--alias":
			return format == "omp"
		case "--completions":
			return format == "opencode"
		case "--background", "--bg", "--desktop":
			return format == "claude"
		}
	}
	for len(args) > 0 {
		_, next, ok := matchFlagValue(args, 0, "--model", "-m", "--profile", "--provider", "--agent", "--agent-dir", "--log-level", "--cwd", "--effort")
		if !ok {
			break
		}
		args = args[next:]
	}
	return len(args) > 0 && !strings.HasPrefix(args[0], "-") && slices.Contains(shellUtilityWords[format], args[0])
}

var errShellSelector = errors.New("cannot verify this history selection; check ax list --all --json and use ax attach ID with the full local Session ID")

func (r *ShellRoute) codexSelector() error {
	i := codexCommandIndex(r.Args)
	if i < 0 {
		return nil
	}
	switch r.Args[i] {
	case "fork":
		return errShellSelector
	case "resume":
		args := r.Args[i+1:]
		j := codexCommandIndex(args)
		for k, arg := range args {
			if arg == "--" {
				break
			}
			if arg == "--last" {
				if j >= 0 || r.Continue {
					return errShellSelector
				}
				r.Continue, j = true, k
			}
		}
		if j < 0 || args[j] == "" {
			return errShellSelector
		}
		if !r.Continue {
			r.Selector = args[j]
		}
		r.Args = slices.Concat(r.Args[:i], args[:j], args[j+1:])
	}
	return nil
}

func (r *ShellRoute) flagSelector() error {
	start, end := -1, -1
	for i, arg := range r.Args {
		if arg == "--" {
			break
		}
		flag, value, inline := strings.Cut(arg, "=")
		if (i == 0 && arg == "attach" && (r.Format == "claude" || r.Format == "opencode")) ||
			slices.Contains([]string{"--fork", "--fork-session", "--from-pr", "--teleport", "--no-session"}, flag) ||
			strings.HasPrefix(flag, "--from-") {
			return errShellSelector
		}
		if len(flag) > 2 && (strings.HasPrefix(flag, "-r") || strings.HasPrefix(flag, "-c") ||
			strings.HasPrefix(flag, "-s") && (r.Format == "opencode" || r.Format == "grok")) {
			return errShellSelector // compact selectors are ambiguous with short option clusters
		}
		switch flag {
		case "--continue", "-c":
			if inline || start >= 0 {
				return errShellSelector
			}
			r.Continue, start, end = true, i, i+1
			continue
		case "--session-id":
			if r.Format != "omp" && r.Format != "pi" {
				return errShellSelector // Claude and Grok allocate a new ID, not a resume.
			}
		case "--session":
			if r.Format != "pi" && r.Format != "opencode" {
				return errShellSelector
			}
		case "-s":
			if r.Format != "opencode" {
				return errShellSelector
			}
		case "--conversation":
			if r.Format != "antigravity" {
				return errShellSelector
			}
		case "--resume", "-r":
			if r.Format == "pi" || r.Format == "opencode" {
				return errShellSelector
			}
		case "--restore":
			if r.Format != "omp" {
				return errShellSelector
			}
		default:
			continue
		}
		if start >= 0 {
			return errShellSelector
		}
		start, end = i, i+1
		if !inline && end < len(r.Args) {
			value, end = r.Args[end], end+1
		}
		if value == "" || strings.HasPrefix(value, "-") {
			return errShellSelector
		}
		r.Selector, r.Prefix = value, flag != "--session-id" && (r.Format == "omp" || r.Format == "pi")
	}
	if start >= 0 {
		r.Args = slices.Concat(r.Args[:start], r.Args[end:])
	}
	return nil
}

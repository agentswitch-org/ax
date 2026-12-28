package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// Ask a new, ordinary interactive Codex client to report its current native
// thread ID. This follows /new and /resume in the same process. No global
// config edit, daemon launch, project config override, or command into a TUI.
func prepareCodexIdentity(h config.Harness, p *nativeCommand) {
	if os.Getenv("TMUX") != "" || os.Getenv("HC_TERMINAL_ID") != "" || os.Getenv("ZELLIJ") != "" {
		prepareManagedCodexIdentity(h, p)
	}
}

// The supervised child owns its PTY even with no mux or attached viewer.
func prepareManagedCodexIdentity(h config.Harness, p *nativeCommand) {
	if h.Format != "codex" || len(p.Argv) == 0 || !strings.EqualFold(strings.TrimSuffix(filepath.Base(p.Argv[0]), ".exe"), "codex") {
		return
	}
	if !isCodexInteractiveBaseArgv(p.Argv) {
		return
	}
	root := os.Getenv("CODEX_HOME")
	if slices.Contains(p.UnsetEnv, "CODEX_HOME") {
		root = ""
	}
	for _, kv := range p.Env {
		if v, ok := strings.CutPrefix(kv, "CODEX_HOME="); ok {
			root = v
		}
	}
	if root != "" {
		root = config.ExpandHome(root)
		if !filepath.IsAbs(root) {
			if !filepath.IsAbs(p.Dir) {
				return
			}
			root = filepath.Join(p.Dir, root)
		}
	} else {
		home, e := os.UserHomeDir()
		if e != nil {
			return
		}
		root = filepath.Join(home, ".codex")
	}
	configPath := filepath.Join(root, "config.toml")
	global, _ := os.Stat(configPath)
	for dir := filepath.Clean(p.Dir); filepath.IsAbs(dir); dir = filepath.Dir(dir) {
		candidate := filepath.Join(dir, ".codex", "config.toml")
		if info, err := os.Stat(candidate); !errors.Is(err, os.ErrNotExist) && (err != nil || global == nil || !os.SameFile(info, global)) {
			return
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	var settings struct {
		Profile string
		TUI     struct {
			Line     []string `toml:"status_line"`
			Provider any      `toml:"status_line_provider"`
		}
	}
	_, err := toml.DecodeFile(configPath, &settings)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if settings.Profile != "" || settings.TUI.Provider != nil || settings.TUI.Line != nil && len(settings.TUI.Line) == 0 {
		return
	}
	items := settings.TUI.Line
	// Never reorder a user's line. A UUID later in the footer is not
	// distinguishable from a title. Pin even an already suitable line so
	// the running client, not a later config read, identifies its first item.
	if slices.Index(items, "thread-id") > 0 {
		return
	}
	if items == nil {
		items = []string{"model-with-reasoning", "current-dir"}
	}
	if !slices.Contains(items, "thread-id") {
		items = append([]string{"thread-id"}, items...)
	}
	if !slices.Contains(items, "provider") {
		items = append(items, "provider")
	}
	b, _ := json.Marshal(items)
	p.Argv = append(p.Argv, "-c", "tui.status_line="+string(b))
}

func isCodexInteractiveBaseArgv(argv []string) bool {
	line, ok := live.CodexIdentityArgs(argv)
	return ok && line == ""
}

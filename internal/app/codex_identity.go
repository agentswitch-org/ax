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
	"github.com/google/uuid"
)

// Ask a new, ordinary interactive Codex client to report its current native
// thread ID. This follows /new and /resume in the same process. No global
// config edit, daemon launch, project config override, or command into a TUI.
func prepareCodexIdentity(h config.Harness, p *nativeCommand) {
	if h.Format != "codex" || len(p.Argv) == 0 || !strings.EqualFold(strings.TrimSuffix(filepath.Base(p.Argv[0]), ".exe"), "codex") || (os.Getenv("TMUX") == "" && os.Getenv("HC_TERMINAL_ID") == "" && os.Getenv("ZELLIJ") == "") {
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
	if slices.Contains(items, "thread-id") && slices.Contains(items, "provider") {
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
	if len(argv) == 0 {
		return false
	}
	var stripped []string
	stripped = append(stripped, argv[0])
	for i := 1; i < len(argv); i++ {
		if (argv[i] == "-c" || argv[i] == "--config") && i+1 < len(argv) && argv[i+1] == "check_for_update_on_startup=false" {
			i++
			continue
		}
		if argv[i] == "-c=check_for_update_on_startup=false" || argv[i] == "--config=check_for_update_on_startup=false" {
			continue
		}
		stripped = append(stripped, argv[i])
	}
	return len(stripped) == 1 || (len(stripped) == 3 && stripped[1] == "resume" && uuid.Validate(stripped[2]) == nil)
}

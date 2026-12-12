package app

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
)

//go:embed opencode/tui.ts
var openCodePlugin []byte

const openCodeCLIEnv = "OPENCODE_CLI_CONFIG_CONTENT"

func openCodeConfigDir() string {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "opencode")
	}
	return config.ExpandHome("~/.config/opencode")
}

func openCodeHookPath() string {
	return filepath.Join(openCodeConfigDir(), "plugins", "agentswitch-ax", "tui.ts")
}

func installOpenCodeHook() error {
	path := openCodeHookPath()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return axdir.WriteFileExclusive(path, openCodePlugin, 0600)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(data, openCodePlugin) {
		return fmt.Errorf("not overwriting an existing plugin at %s", path)
	}
	return nil
}

// Mux hotkeys may run with a PATH that predates OpenCode's installer.
// Respect an existing executable, absolute paths and custom harness wrappers.
func openCodeArgv(h config.Harness, argv []string) []string {
	if h.Format != "opencode" || runtime.GOOS == "windows" || len(argv) == 0 || argv[0] != "opencode" {
		return argv
	}
	if _, err := exec.LookPath("opencode"); !errors.Is(err, exec.ErrNotFound) {
		return argv
	}
	path := config.ExpandHome("~/.opencode/bin/opencode")
	if filepath.IsAbs(path) {
		if _, err := exec.LookPath(path); err == nil {
			argv = slices.Clone(argv)
			argv[0] = path
		}
	}
	return argv
}

// The CLI inline plugin array replaces the user's array. Never shadow their
// CLI plugins or rewrite their settings; offer the global hook for that case.
func prepareOpenCode(h config.Harness, plan *nativeCommand) {
	if h.Format != "opencode" || os.Getenv(openCodeCLIEnv) != "" {
		return
	}
	if _, err := os.Stat(openCodeHookPath()); !os.IsNotExist(err) {
		return
	}
	for _, name := range []string{"cli.json", "tui.json", "tui.jsonc"} {
		data, err := os.ReadFile(filepath.Join(openCodeConfigDir(), name))
		if !os.IsNotExist(err) && (err != nil || bytes.Contains(data, []byte(`"plugin`))) {
			return
		}
	}
	dir := axdir.State("opencode-tui", "plugin")
	path := filepath.Join(dir, "tui.ts")
	if data, _ := os.ReadFile(path); !bytes.Equal(data, openCodePlugin) {
		if err := axdir.WriteFileAtomic(path, openCodePlugin, 0600); err != nil {
			axlog.Printf("OpenCode TUI plugin: %v", err)
			return
		}
	}
	content, _ := json.Marshal(map[string][]string{"plugins": {dir}})
	plan.Env = append(plan.Env, openCodeCLIEnv+"="+string(content))
}

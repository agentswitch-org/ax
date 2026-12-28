package app

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
)

//go:embed opencode/tui.ts
var openCodeSource []byte

var openCodePlugin = withFeed(openCodeSource)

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

// The CLI inline plugin array replaces the user's array. Never shadow their
// CLI plugins or rewrite their settings; offer the global hook for that case.
func prepareOpenCode(h config.Harness, plan *nativeCommand) {
	if h.Format != "opencode" || !harness.InteractiveCommand(h, plan.Argv) {
		return
	}
	for _, key := range []string{openCodeCLIEnv, "OPENCODE_CONFIG_DIR", "OPENCODE_CLI_CONFIG", "OPENCODE_TUI_CONFIG"} {
		if os.Getenv(key) != "" {
			return
		}
	}
	for _, kv := range plan.Env {
		key, value, _ := strings.Cut(kv, "=")
		switch key {
		case openCodeCLIEnv, "OPENCODE_CONFIG_DIR", "OPENCODE_CLI_CONFIG", "OPENCODE_TUI_CONFIG":
			return
		case "HOME", "XDG_CONFIG_HOME":
			if value != os.Getenv(key) {
				return // Cannot inspect the child's settings using our paths.
			}
		}
	}
	if _, err := os.Lstat(openCodeHookPath()); !os.IsNotExist(err) {
		return
	}
	if openCodePluginSettings(openCodeConfigDir()) {
		return
	}
	for dir := filepath.Clean(plan.Dir); filepath.IsAbs(dir); dir = filepath.Dir(dir) {
		if openCodePluginSettings(filepath.Join(dir, ".opencode")) {
			return
		}
		if dir == filepath.Dir(dir) {
			break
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

func openCodePluginSettings(dir string) bool {
	for _, name := range []string{"cli.json", "cli.jsonc", "tui.json", "tui.jsonc"} {
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return true
		}
		data, err := os.ReadFile(path)
		// JSONC can contain comments and escaped property names. If a
		// plugin key cannot be ruled out, leave the array to OpenCode.
		if err != nil || bytes.Contains(data, []byte(`"plugin`)) || bytes.Contains(data, []byte(`\u`)) {
			return true
		}
	}
	return false
}

package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
)

func TestOpenCodeInlinePluginAndGlobalHook(t *testing.T) {
	root := isolate(t)
	t.Setenv(openCodeCLIEnv, "")
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state with ' quotes"))
	h := harnessByName(config.Default().Harnesses)["opencode"]
	plan := nativeCommand{Env: []string{"OPENCODE_DB=test"}}
	prepareOpenCode(h, &plan)
	if len(plan.Env) != 2 || plan.Env[0] != "OPENCODE_DB=test" || !strings.HasPrefix(plan.Env[1], openCodeCLIEnv+"=") {
		t.Fatalf("plugin replaced the selected store: %v", plan.Env)
	}
	var cli struct{ Plugins []string }
	if err := json.Unmarshal([]byte(strings.TrimPrefix(plan.Env[1], openCodeCLIEnv+"=")), &cli); err != nil || len(cli.Plugins) != 1 {
		t.Fatalf("CLI plugin config: %v, %v", cli, err)
	}
	if plugin, err := os.ReadFile(filepath.Join(cli.Plugins[0], "tui.ts")); err != nil || !bytes.Equal(plugin, openCodePlugin) {
		t.Fatalf("missing scoped plugin: %v", err)
	}
	if _, err := os.Stat(openCodeConfigDir()); !os.IsNotExist(err) {
		t.Fatal("launch modified global config")
	}
	unchanged := func() {
		t.Helper()
		p := nativeCommand{}
		prepareOpenCode(h, &p)
		if len(p.Env) > 0 {
			t.Fatalf("shadowed existing CLI settings with %q", p.Env)
		}
	}
	t.Setenv(openCodeCLIEnv, `{"theme":"dark"}`)
	unchanged()
	t.Setenv(openCodeCLIEnv, "")
	if err := os.MkdirAll(openCodeConfigDir(), 0700); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(openCodeConfigDir(), "cli.json")
	if err := os.WriteFile(settings, []byte(`{"plugins":["keep"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	unchanged()
	for range 2 {
		if err := installOpenCodeHook(); err != nil {
			t.Fatal(err)
		}
	}
	if data, err := os.ReadFile(settings); err != nil || string(data) != `{"plugins":["keep"]}` {
		t.Fatalf("installer rewrote CLI config: %q, %v", data, err)
	}
	if err := os.WriteFile(openCodeHookPath(), []byte("custom"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := installOpenCodeHook(); err == nil {
		t.Fatal("installer overwrote a user plugin")
	}
}

func TestOpenCodeInstallerPathForMuxHotkeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix installer")
	}
	home := isolate(t)
	t.Setenv("PATH", t.TempDir())
	binary := filepath.Join(home, ".opencode", "bin", "opencode")
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h := harnessByName(config.Default().Harnesses)["opencode"]
	plan, err := launchPlan(h, home, "", "")
	if err != nil || plan.Argv[0] != binary || h.LaunchArgv[0] != "opencode" {
		t.Fatalf("installer lookup: %v %v", plan.Argv, err)
	}
	t.Setenv("PATH", filepath.Dir(binary))
	if got := harness.ResolveOpenCodeArgv(h, h.LaunchArgv)[0]; got != "opencode" {
		t.Fatalf("PATH command overridden with %q", got)
	}
}

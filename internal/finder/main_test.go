package finder

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "__ax_supervise" {
		if err := testcmd.RunOwned(broker.Serve); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	root, err := os.MkdirTemp("", "ax-finder-tests-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := func() int {
		defer os.RemoveAll(root)
		for name, value := range map[string]string{
			"HOME": root, "USERPROFILE": root,
			"XDG_STATE_HOME":  filepath.Join(root, "state"),
			"XDG_CONFIG_HOME": filepath.Join(root, "config"),
			"XDG_DATA_HOME":   filepath.Join(root, "data"),
			"XDG_CACHE_HOME":  filepath.Join(root, "cache"),
			"AX_CONFIG":       filepath.Join(root, "config.toml"),
			"AX_OFFLINE":      "1", "CLAUDE_CONFIG_DIR": "", "CODEX_HOME": "", "PI_CODING_AGENT_DIR": "",
		} {
			if err := os.Setenv(name, value); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte("auto_stores=false\noffline=true\n"), 0600); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return m.Run()
	}()
	os.Exit(code)
}

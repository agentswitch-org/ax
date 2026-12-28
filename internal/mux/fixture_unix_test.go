//go:build unix

package mux

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/agentswitch-org/ax/internal/testcmd"
)

// Supply the pin in the harness command itself: private mux servers often
// have deliberately minimal environments and can outlive their launchers.
func ownedHarness(t *testing.T, argv ...string) []string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return append([]string{"/usr/bin/env", testcmd.OwnSupervisors(t), exe, "__ax_fixture"}, argv...)
}

func fixtureArgv(t *testing.T, argv ...string) string {
	t.Helper()
	// A JSON string array is also a TOML array of basic strings.
	data, err := json.Marshal(ownedHarness(t, argv...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func popupFixtureRun(t *testing.T) []string {
	t.Helper()
	return append([]string{"__ax_run", "00000000-0000-4000-8000-000000000001", "fixture", "fixture", "fixture"},
		ownedHarness(t, "/bin/sh", "-c", "echo POPUP-READY; exec /bin/cat")...)
}

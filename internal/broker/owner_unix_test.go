//go:build darwin || linux

package broker

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/testcmd"
)

func TestSupervisorFixtureLifetime(t *testing.T) {
	// The launcher borrows the outer test's pin. The aborting test instead
	// owns its own pin and exits without running any defers or cleanups.
	if mode := os.Getenv("AX_TEST_LIFETIME_HELPER"); mode != "" {
		if mode == "abort" {
			testcmd.OwnSupervisors(t)
		}
		info, err := Start(t.Context(), Spec{ID: "fixture", Harness: "fixture", Argv: []string{"/bin/sleep", "20"}})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("launched.json", data, 0600); err != nil {
			t.Fatal(err)
		}
		if mode == "abort" {
			os.Exit(23)
		}
		return
	}
	for _, mode := range []string{"direct", "launcher", "abort"} {
		t.Run(mode, func(t *testing.T) {
			var info Info
			assertExited := func() {
				t.Helper()
				eventually(t, func() bool {
					return live.ProcessStartedAt(info.PID).IsZero() && live.ProcessStartedAt(info.SupervisorPID).IsZero()
				})
			}
			// Registered before isolate so the owning test has already released
			// its pin when we check both processes, not just the socket.
			t.Cleanup(func() {
				if info.SupervisorPID > 1 {
					assertExited()
				}
			})
			spec := isolate(t)
			if mode == "direct" {
				spec.Argv = []string{"/bin/sleep", "20"}
				var err error
				info, err = Start(t.Context(), spec)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				exe, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				spec.Argv = []string{exe, "-test.run=^TestSupervisorFixtureLifetime$"}
				spec.Env = append(spec.Env, "AX_TEST_LIFETIME_HELPER="+mode, "TMPDIR=.")
				if mode == "abort" {
					cmd := exec.CommandContext(t.Context(), exe, spec.Argv[1:]...)
					cmd.Dir, cmd.Env = spec.Dir, spec.Env
					if out, err := cmd.CombinedOutput(); cmd.ProcessState.ExitCode() != 23 {
						t.Fatalf("aborting owner: %v: %s", err, out)
					}
				} else {
					// Re-exec through a managed child. Neither its exit nor
					// the end of its own supervisor owns the nested run.
					launcher := start(t, spec)
					eventually(t, func() bool { return live.ProcessStartedAt(launcher.SupervisorPID).IsZero() })
				}
				data, err := os.ReadFile(filepath.Join(spec.Dir, "launched.json"))
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &info); err != nil {
					t.Fatal(err)
				}
			}
			if info.PID <= 1 || info.SupervisorPID <= 1 {
				t.Fatalf("missing process identities: %+v", info)
			}
			if mode == "abort" {
				assertExited() // outer test is still alive
				return
			}
			if current, ok := Lookup(info.ID); !ok || current.RunID != info.RunID {
				t.Fatalf("lost run after launch: %+v", info)
			}
			dir, err := runtimeDir(false)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(dir, info.RunID+".sock")); err != nil {
				t.Fatal(err)
			}
			if _, ok := Lookup(info.ID); ok || len(List()) != 0 {
				t.Fatal("run still discoverable after removing the control socket")
			}
		})
	}
}

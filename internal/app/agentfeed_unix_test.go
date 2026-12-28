//go:build darwin || linux

package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

func init() {
	if len(os.Args) == 3 && os.Args[1] == "hookstate" && os.Getenv("AX_TEST_HOOK_BIN") == os.Args[0] {
		App{}.HookState(os.Args[2:])
		os.Exit(0)
	}
}

func TestManagedAgentFeedOptOutAcrossStaleMux(t *testing.T) {
	for _, format := range []string{"omp", "pi"} {
		t.Run(format, func(t *testing.T) {
			home := isolate(t)
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			t.Setenv("AX_AGENT_FEED", "0")
			bin := filepath.Join(home, format)
			const script = `#!/bin/sh
set -eu
test "$AX_AGENT_FEED" = 0
test -z "${AX_MANAGED_RUN_ID-}${AX_AGENT_FEED_SOCKET-}${AX_AGENT_FEED_SOURCE-}${AX_AGENT_FEED_PID-}"
test "$3" = "--extension" && test -f "$4"
echo READY
read -r line
`
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			h, _ := harness.LookupConfig(config.Default().Harnesses, format)
			plan, err := harness.ManagedPlan(h, id, nativeCommand{Argv: []string{bin, "--session-id", id}})
			if err != nil {
				t.Fatal(err)
			}
			command := harness.RenderShellCommand(plan, id)
			// A mux server started before the user's explicit opt-out.
			t.Setenv("AX_AGENT_FEED", "1")
			t.Setenv("AX_MANAGED_RUN_ID", "stale")
			t.Setenv("AX_AGENT_FEED_SOCKET", "stale")
			info := runManagedViewer(t, command, home, id)
			defer broker.Stop(t.Context(), info.ID, info.RunID)
			if _, ok := agentfeed.Read(info.ID, info.RunID); ok {
				t.Fatal("managed opt-out left a readable feed")
			}
		})
	}
}

func TestManagedAgentFeed(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil || exec.Command(node, "--experimental-strip-types", "--version").Run() != nil {
		t.Skip("Node with TypeScript stripping required")
	}
	fixture, err := filepath.Abs("testdata/agentfeed.mjs")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"pi", "omp", "claude"} {
		t.Run(name, func(t *testing.T) {
			home := isolate(t)
			t.Setenv("AX_AGENT_FEED", "")
			t.Setenv("AX_TEST_HOOK_BIN", os.Args[0])
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			bin := filepath.Join(home, name)
			script := fmt.Sprintf("#!/bin/sh\nexec %s --experimental-strip-types %s %s \"$@\"\n", shell.Quote(node), shell.Quote(fixture), name)
			if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			id := uuid.NewString()
			h, _ := harness.LookupConfig(config.Default().Harnesses, name)
			start := time.Now()
			i, err := harness.StartDetached(t.Context(), h, id, home, nativeCommand{Argv: []string{bin, "--session-id", id}})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				for _, info := range broker.List() {
					if info.RunID == i.RunID {
						_ = broker.Stop(context.Background(), info.ID, i.RunID)
					}
				}
			}()
			send := func(line string) {
				t.Helper()
				if err := broker.Send(t.Context(), id, i.RunID, line, true, false); err != nil {
					t.Fatal(err)
				}
			}
			var revision string
			expect := func(phase, text, tool string) agentfeed.Snapshot {
				t.Helper()
				var last agentfeed.Snapshot
				for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
					s, ok := agentfeed.Read(id, i.RunID)
					if ok {
						last = s
						if s.SessionID != id || s.RunID != i.RunID || s.Revision == "" || s.Time.IsZero() || strings.Contains(s.Error+s.Text+s.Tool, "private") {
							t.Fatalf("unsafe snapshot: %+v", s)
						}
						if s.Revision != revision && s.Phase == phase && s.Text == text && s.Tool == tool {
							revision = s.Revision
							return s
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Fatalf("missing %s, last phase=%s text=%.80q tool=%q; live=%v", phase, last.Phase, last.Text, last.Tool, broker.List())
				return agentfeed.Snapshot{}
			}
			if name == "claude" {
				expect("working", "", "")
				send("wait")
				expect("waiting", "", "")
				send("stop")
				expect("idle", "", "")
				return
			}
			expect("working", "first", "")
			t.Logf("managed launch to first partial via agentfeed.Read: %s", time.Since(start))
			if _, ok := agentfeed.Read(id, strings.Repeat("0", 32)); ok {
				t.Fatal("read a different generation")
			}
			send("partial")
			expect("working", "first\nsecond", "")
			send("tool")
			expect("tool", "", "bash")
			start = time.Now()
			send("fail")
			failure := expect("error", "", "")
			if !strings.Contains(failure.Error, "rate limit") {
				t.Fatalf("lost provider failure: %+v", failure)
			}
			t.Logf("provider failure through broker: %s in %s", failure.Error, time.Since(start))
			old, next := id, uuid.NewString()
			send("switch " + next)
			id = next
			expect("working", strings.Repeat("界", 16384/3), "")
			if _, ok := agentfeed.Read(old, i.RunID); ok {
				t.Fatal("read through stale launch identity after /new")
			}
			send("done")
			expect("idle", "", "")
		})
	}
}

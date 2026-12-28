package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
)

func TestCensusAntigravityCommands(t *testing.T) {
	cfg := config.Default()
	panes := []mux.Pane{
		{Cmd: "agy", Start: "agy --prompt 'one shot'"},
		{Cmd: "agy", Start: "agy -p 'one shot'"},
		{Cmd: "agy", Start: "agy --prompt-interactive 'hello'"},
	}
	mux.IdentifyPanesForConfig(panes, cfg)
	for i, want := range []string{"", "", "agy"} {
		if got := panes[i].Harness(cfg.HarnessNames()); got != want {
			t.Errorf("%q: got harness %q, want %q", panes[i].Start, got, want)
		}
	}
}

func TestDirectPiRoute(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const launch = "12345678-1234-4321-9876-000000000001"
	const next = "12345678-1234-4321-9876-000000000002"
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires a verifiable process birth token")
	}
	path := filepath.Join(axdir.State("pi-tui"), strconv.Itoa(pid))
	write := func(id string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(launch+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	pi := mux.Pane{ID: "%5", PID: pid, Cmd: "node", Agent: "pi", Start: "ax pi", Locator: "test:1.0"}
	check := func(p mux.Pane, want string) {
		t.Helper()
		panes := []mux.Pane{p}
		identifyPiPanes(panes)
		if got := panes[0].SessionID; got != want {
			t.Fatalf("Pi route = %q, want %q", got, want)
		}
	}
	write(launch)
	check(pi, "") // no independent AX owner
	if err := live.StartDirect(launch, pid, "pi --session-id "+launch+" --extension /state/ax/pi-tui/route.ts"); err != nil {
		t.Fatal(err)
	}
	check(pi, launch)
	// The full adapter chain must keep the verification even when Pi's
	// process title no longer contains the original --session-id argument.
	tagged := []mux.Pane{pi}
	tagged[0].Tag = launch
	mux.IdentifyPanes(tagged, config.Default().Harnesses)
	if p := tagged[0]; !p.SessionVerified || p.SessionID != launch {
		t.Fatalf("lost verified Pi route: %+v", p)
	}
	notPi := pi
	notPi.Agent = ""
	check(notPi, "")
	conflict := pi
	conflict.Tag, conflict.SessionID = next, next
	check(conflict, "")
	write(next)
	check(pi, next)
	if _, ok := live.Snapshot()[launch]; ok {
		t.Fatal("old Session is still live after a switch")
	}
	other := mux.Pane{ID: "%6", SessionID: next, Tag: next}
	panes := []mux.Pane{other, pi}
	identifyPiPanes(panes)
	if _, ok := mux.SessionPane(panes, next); ok {
		t.Fatal("routed to one of two different panes")
	}
	panes = []mux.Pane{pi, pi}
	identifyPiPanes(panes)
	if _, ok := mux.SessionPane(panes, next); !ok {
		t.Fatal("rejected a linked window with one physical pane")
	}
	for _, id := range []string{"", "host/" + next, next + "x", "bad"} {
		write(id)
		check(pi, "")
	}
	write(launch)
	expired := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, expired, expired); err != nil {
		t.Fatal(err)
	}
	check(pi, "")
	write(launch)
	record := axdir.StatePath("live", launch)
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(record, []byte(strings.Replace(string(data), "direct:", "direct:reused-", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	check(pi, "")
}

func TestGrokActiveSessionPaneIdentification(t *testing.T) {
	root := t.TempDir()
	harnesses := []config.Harness{{Format: "grok", Glob: config.StringList{filepath.Join(root, "sessions", "*", "*", "summary.json")}}}
	pid := os.Getpid()
	start := live.ProcessStartedAt(pid).UnixMicro()
	if start <= 0 {
		t.Skip("no process birth token")
	}
	const a = "11111111-2222-4333-8444-555555555555"
	const b = "21111111-2222-4333-8444-555555555555"
	entry := func(id string, stamp int64) string {
		return fmt.Sprintf(`{"session_id":%q,"pid":%d,"pid_start":%d}`, id, pid, stamp)
	}
	for _, tc := range []struct {
		rows, id string
		running  bool
	}{{entry(a, start), a, true}, {entry(b, start), b, false}, {entry(a, start-1), "", false}, {entry(a, start) + "," + entry(b, start), "", true}, {"", "", false}} {
		if err := os.WriteFile(filepath.Join(root, "active_sessions.json"), []byte("["+tc.rows+"]"), 0600); err != nil {
			t.Fatal(err)
		}
		ps := []mux.Pane{{Agent: "grok", PID: pid, ID: "%3", Locator: "owner:1.0", SessionID: a, Tag: a}}
		mux.IdentifyPanes(ps, harnesses)
		if ps[0].SessionID != tc.id || live.ReadGrokOwners(harnesses).Running(a) != tc.running {
			t.Fatal(tc, ps)
		}
		if tc.id != "" {
			p, ok := mux.SessionPane(ps, tc.id)
			if !ok || p.ID != "%3" {
				t.Fatal(p, ok)
			}
		}
	}
}

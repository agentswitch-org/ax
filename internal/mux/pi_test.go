package mux

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
)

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
	pi := Pane{ID: "%5", PID: pid, Cmd: "node", Agent: "pi", Start: "ax pi", Locator: "test:1.0"}
	check := func(p Pane, want string) {
		t.Helper()
		panes := []Pane{p}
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
	other := Pane{ID: "%6", SessionID: next, Tag: next}
	panes := []Pane{other, pi}
	identifyPiPanes(panes)
	if _, ok := SessionPane(panes, next); ok {
		t.Fatal("routed to one of two different panes")
	}
	panes = []Pane{pi, pi}
	identifyPiPanes(panes)
	if _, ok := SessionPane(panes, next); !ok {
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

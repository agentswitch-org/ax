package state

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestCensusRegistryCannotDuplicateUnlinkedWriter(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "10000000-0000-4000-8000-000000000041"
	pid := os.Getpid()
	if live.ProcessStartedAt(pid).IsZero() {
		t.Skip("requires a verifiable process birth token")
	}
	if err := live.StartOMP(id, pid); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(axdir.StatePath("omp-tui", strconv.Itoa(pid)), []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	omp := session.Session{Details: session.Details{ID: id, Harness: "omp"}}
	pi := session.Session{Details: session.Details{ID: id, Harness: "pi"}}
	if ComputeAll([]session.Session{omp}, nil)[id].State != Live {
		t.Fatal("lost detached OMP writer")
	}
	for _, saved := range [][]session.Session{{pi}, {pi, omp}, {omp, pi}} {
		if ComputeAll(saved, nil)[id].State == Live {
			t.Fatal("OMP registration marked conflicting Pi history live")
		}
	}
	pane := session.Session{Details: session.Details{ID: "pane-writer", Harness: "omp"}, LivePane: "%1"}
	rt := ComputeWithOwners([]session.Session{omp, pane}, map[string]string{pane.ID: "work:1.0"}, map[string]int{pane.ID: pid})
	if rt[id].State == Live || rt[pane.ID].State != Live {
		t.Fatalf("unlinked writer duplicated under saved ID: %+v", rt)
	}

	if err := live.StartDirect(id, pid, "pi --session-id "+id+" --extension /state/ax/pi-tui/route.ts"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(axdir.State("pi-tui"), strconv.Itoa(pid)), []byte(id+"\t"+id), 0600); err != nil {
		t.Fatal(err)
	}
	if ComputeAll([]session.Session{pi}, nil)[id].State != Live || ComputeAll([]session.Session{omp}, nil)[id].State == Live {
		t.Fatal("direct Pi registration did not stay with Pi")
	}
}

func TestManagedChildOwnsRuntimeWithAndWithoutViewers(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Now().Add(-time.Minute)
	old := start.Add(-time.Hour)
	run := &broker.Info{ID: "owner", Harness: "codex", RunID: "generation", PID: os.Getpid(), Started: start}
	s := session.Session{Details: session.Details{ID: run.ID, Harness: run.Harness, Last: old}, Managed: true, ManagedRun: run, TurnAt: old, TurnState: "blocked", BypassAt: old, Bypass: true}
	if err := WriteHook(s.ID, "done"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(hookStateDir(), s.ID), old, old); err != nil {
		t.Fatal(err)
	}
	for _, locator := range []string{"", "viewer"} {
		r := ComputeWithOwners([]session.Session{s}, map[string]string{s.ID: locator}, map[string]int{s.ID: 123456789})[s.ID]
		if r.State != Live || r.ManagedRunID != run.RunID || !r.OwnerStartedAt.Equal(start) || r.Activity != Idle || r.Waiting != "" || r.Done || r.Yolo || !r.SignalAt.IsZero() {
			t.Fatalf("locator %q inherited another generation: %+v", locator, r)
		}
	}
	s.TurnAt = start.Add(time.Second)
	if r := ComputeAll([]session.Session{s}, nil)[s.ID]; r.Waiting != "input" || !r.StoppedAt.Equal(s.TurnAt) {
		t.Fatalf("detached child lost fresh question: %+v", r)
	}
	s.Host = "other"
	if got := ComputeAll([]session.Session{s}, nil); len(got) != 0 {
		t.Fatalf("peer became a local owner: %+v", got)
	}
}

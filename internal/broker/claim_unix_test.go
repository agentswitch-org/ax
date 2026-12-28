//go:build darwin || linux

package broker

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestIdentityVerifiedSwitchClaimConflict(t *testing.T) {
	spec := isolate(t)
	spec.Harness, spec.ID = "omp", identityA
	i := start(t, spec)
	if err := live.StartOMP(i.ID, i.PID); err != nil {
		t.Fatal(err)
	}
	report := func(id string) {
		t.Helper()
		if err := axdir.WriteFileAtomic(routePath(i.PID), []byte(i.ID+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
	}
	defer report(identityA) // allow the fixture to stop even after a failed assertion
	refuse := func(id string) {
		t.Helper()
		if _, ok := LookupRouted(id); ok {
			t.Fatalf("published a route for unowned %s", id)
		}
		if err := Send(t.Context(), id, i.RunID, "stale", true, false); !errors.Is(err, errStale) {
			t.Fatalf("send to unowned %s: %v", id, err)
		}
		if err := Stop(t.Context(), id, i.RunID); err == nil || err.Error() != errStale.Error() {
			t.Fatalf("stop of unowned %s: %v", id, err)
		}
		if c, err := Open(t.Context(), id, i.RunID, 80, 24); err == nil {
			c.Close()
			t.Fatalf("attached to unowned %s", id)
		}
	}
	report(identityA)
	if _, ok := Lookup(identityA); !ok {
		t.Fatal("missing initial owner")
	}
	report("")
	refuse(identityA)
	report(identityA)
	remote := open(t, i)
	until(t, remote, "ready")
	func() {
		// A competing claim alone doesn't invalidate this PID's native
		// evidence. A second native writer would veto it before Claim.
		releaseB, err := live.Claim(identityB)
		if err != nil {
			t.Fatal(err)
		}
		defer releaseB()
		report(identityB)
		checkIdentity(t, spec, i.PID, identityB, true)
		if runs := Census(); len(runs) != 1 || runs[0].RunID != i.RunID || runs[0].ID != "" {
			t.Fatalf("expected only an unaddressable generation: %+v", runs)
		}
		refuse(identityA)
		refuse(identityB)
		_ = remote.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		if data, err := io.ReadAll(remote); err != nil || len(data) != 0 {
			t.Fatalf("old viewer did not disconnect cleanly: %q, %v", data, err)
		}
		releaseA, err := live.Claim(identityA)
		if err != nil {
			t.Fatalf("proven switch retained A: %v", err)
		}
		defer releaseA()
		// Returning to A must not reuse the name of the released lock.
		report(identityA)
		checkIdentity(t, spec, i.PID, identityA, true)
		refuse(identityA)
		report(identityB)
		refuse(identityB)
	}()
	for _, id := range []string{identityB, identityA} {
		report(id)
		got, ok := Lookup(id)
		if !ok || got.RunID != i.RunID || got.PID != i.PID {
			t.Fatalf("did not recover exact owner of %s: %+v", id, got)
		}
		requireClaimHeld(t, id)
	}
	fresh := open(t, i)
	if err := Send(t.Context(), i.ID, i.RunID, "fresh", true, false); err != nil {
		t.Fatal(err)
	}
	if got := until(t, fresh, "<fresh>"); strings.Contains(got, "stale") {
		t.Fatalf("unowned input reached the PTY: %q", got)
	}
}

func requireClaimHeld(t *testing.T, id string) {
	t.Helper()
	release, err := live.Claim(id)
	if err == nil {
		release()
	}
	if !errors.Is(err, axdir.ErrLocked) {
		t.Fatalf("expected claim contention for %s, got %v", id, err)
	}
}

func TestIdentityGapRevokesQueuedViewerInput(t *testing.T) {
	spec := isolatedIdentity(t, "omp")
	pid := os.Getpid()
	if err := live.StartOMP(spec.ID, pid); err != nil {
		t.Fatal(err)
	}
	release, err := live.ClaimOMP(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := &supervisor{spec: spec, dir: t.TempDir(), display: newDisplay(80, 24), claimed: spec.ID, currentRelease: release,
		info: Info{LaunchID: spec.ID, PID: pid, RunID: strings.Repeat("a", 32)}}
	defer s.release()
	defer s.display.vt.Close()
	s.master, err = os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer s.master.Close()
	server, peer := net.Pipe()
	_ = peer.SetDeadline(time.Now().Add(3 * time.Second))
	v := &viewer{id: spec.ID, conn: server, out: newViewerQueue(), done: make(chan struct{})}
	s.display.viewers = []*viewer{v}
	observe := func(active string) {
		t.Helper()
		identityFile(t, routePath(pid), spec.ID+"\t"+active)
		info, err := s.observe()
		if info.ID != active || (active == "") != errors.Is(err, errStale) {
			t.Fatalf("report %q: %+v, %v", active, info, err)
		}
	}
	observe(spec.ID)
	s.control.Lock()
	left := make(chan struct{})
	go func() {
		s.view(v)
		s.display.leave(v, s.master)
		close(left)
	}()
	defer func() {
		peer.Close()
		s.control.Unlock()
		<-left
		<-v.done
		if data, err := os.ReadFile(s.master.Name()); err != nil || len(data) != 0 || s.inputSeq != 0 {
			t.Errorf("revoked write reached the PTY: %q, seq=%d, err=%v", data, s.inputSeq, err)
		}
	}()
	// net.Pipe completes the write only once the server has read the
	// entire frame. Hold control until the original ID has returned.
	if err := writeMessage(peer, request{Op: "write", Data: []byte("stale")}); err != nil {
		t.Fatal(err)
	}
	observe("")
	requireClaimHeld(t, spec.ID)
	s.display.output([]byte("unverified output"))
	if data, err := readFrame(peer); !errors.Is(err, io.EOF) {
		t.Fatalf("viewer survived the gap: %q, %v", data, err)
	}
	observe(spec.ID)
}

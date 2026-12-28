package app

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestFederationRosterPendingThenResolved(t *testing.T) {
	fed := newFederation([]config.Host{{Name: "one"}, {Name: "two"}})

	_, _, r := fed.snapshot(3)
	if len(r) != 3 || r[0].Name != "local" || r[0].State != view.HostLocal || r[0].Sessions != 3 {
		t.Fatalf("roster should lead with local, got %+v", r)
	}
	if r[1].State != view.HostPending || r[2].State != view.HostPending {
		t.Fatalf("unfetched hosts should be pending, got %+v", r)
	}

	fed.record("two", hostResult{sessions: []session.Session{{Details: session.Details{ID: "x"}, Host: "two"}}, state: view.HostOnline})
	_, _, r = fed.snapshot(3)
	if r[1].Name != "one" || r[1].State != view.HostPending {
		t.Fatalf("one should still be pending, got %+v", r[1])
	}
	if r[2].Name != "two" || r[2].State != view.HostOnline || r[2].Sessions != 1 {
		t.Fatalf("two should be online with 1 session, got %+v", r[2])
	}

	fed.record("one", hostResult{state: view.HostOffline})
	_, _, r = fed.snapshot(3)
	if r[1].State != view.HostOffline {
		t.Fatalf("one should flip to offline, got %+v", r[1])
	}
}

func TestFederationDoesNotReassignRowsAfterHostChange(t *testing.T) {
	old := config.Host{Name: "peer", Transport: "ssh old"}
	next := config.Host{Name: "peer", Transport: "ssh new"}
	fed := newFederation([]config.Host{old})
	report := hostResult{source: old, state: view.HostOnline, sessions: []session.Session{{Details: session.Details{ID: "old"}, Host: old.Name}}}
	fed.record(old.Name, report)
	fed.updateHosts([]config.Host{next})
	if rows, _, _ := fed.snapshot(0); len(rows) != 0 {
		t.Fatal("rows survived a change of endpoint")
	}
	fed.record(next.Name, hostResult{source: next, state: view.HostOnline, sessions: []session.Session{{Details: session.Details{ID: "new"}, Host: next.Name}}})
	fed.record(old.Name, report)
	if rows, _, _ := fed.snapshot(0); len(rows) != 1 || rows[0].ID != "new" {
		t.Fatalf("late report replaced new endpoint rows: %+v", rows)
	}
}

func TestFederationMergedSkipsPendingAndOffline(t *testing.T) {
	fed := newFederation([]config.Host{{Name: "one"}, {Name: "two"}, {Name: "dead"}})

	fed.record("two", hostResult{
		sessions: []session.Session{{Details: session.Details{ID: "b"}, Host: "two"}},
		rt:       map[string]state.Runtime{"two/b": {State: state.Live}},
		state:    view.HostOnline,
	})
	ss, rt, _ := fed.snapshot(0)
	if len(ss) != 1 || ss[0].ID != "b" {
		t.Fatalf("only two's sessions should merge while one is pending, got %+v", ss)
	}
	if rt["two/b"].State != state.Live {
		t.Fatalf("two's runtime state should merge, got %+v", rt)
	}

	fed.record("one", hostResult{
		sessions: []session.Session{{Details: session.Details{ID: "a"}, Host: "one"}},
		state:    view.HostOnline,
	})
	fed.record("dead", hostResult{state: view.HostOffline})
	ss, _, _ = fed.snapshot(0)
	if len(ss) != 2 || ss[0].ID != "a" || ss[1].ID != "b" {
		t.Fatalf("merged sessions should follow config order (one then two), got %+v", ss)
	}
}

func TestPickerRejectsInvalidInitialAndReloadedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", path)
	if err := os.WriteFile(path, []byte("layout='invalid'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if v := (App{}).loadPickView(); v.Err == nil {
		t.Fatal("initial invalid config was ignored")
	}
	if v := (App{}).fedSnapshot(nil); v.Err == nil {
		t.Fatal("invalid reload was ignored")
	}
}

func TestFederationRefreshRetainsRowsWithoutOverlappingRequests(t *testing.T) {
	fed := newFederation([]config.Host{{Name: "remote"}})
	old := session.Session{Details: session.Details{ID: "old"}, Host: "remote"}
	fed.record("remote", hostResult{sessions: []session.Session{old}, state: view.HostOnline})
	entered := make(chan struct{}, 4)
	replies := make(chan hostResult, 4)
	var calls atomic.Int32
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		calls.Add(1)
		entered <- struct{}{}
		r := <-replies
		return r.sessions, r.rt, r.state
	})
	now := time.Now()
	fed.refresh(now, nil).Wait()
	if calls.Load() != 0 {
		t.Fatal("refetched before the cooldown elapsed")
	}
	pending := fed.refresh(now.Add(2*remoteRefreshInterval), nil)
	defer pending.Wait()
	defer close(replies)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("due refresh did not start")
	}
	fed.refresh(now.Add(3*remoteRefreshInterval), nil).Wait()
	if calls.Load() != 1 {
		t.Fatalf("overlapping host fetches: %d", calls.Load())
	}
	ss, _, roster := fed.snapshot(2)
	if len(ss) != 1 || ss[0].ID != "old" || roster[1].State != view.HostOnline {
		t.Fatalf("refresh erased the existing snapshot: %+v / %+v", ss, roster)
	}
	next := session.Session{Details: session.Details{ID: "new"}, Host: "remote"}
	replies <- hostResult{sessions: []session.Session{next}, rt: map[string]state.Runtime{"remote/new": {State: state.Live}}, state: view.HostOnline}
	pending.Wait()
	ss, rt, roster := fed.snapshot(2)
	if len(ss) != 1 || ss[0].ID != "new" || rt["remote/new"].State != state.Live || roster[1].Sessions != 1 {
		t.Fatalf("completed refresh was not applied: %+v / %+v / %+v", ss, rt, roster)
	}
	replies <- hostResult{state: view.HostOffline}
	fed.refresh(time.Now().Add(2*remoteRefreshInterval), nil).Wait()
	ss, rt, roster = fed.snapshot(2)
	if len(ss) != 0 || len(rt) != 0 || roster[1].State != view.HostOffline {
		t.Fatalf("failed refresh reported stale rows as online: %+v / %+v / %+v", ss, rt, roster)
	}
	replies <- hostResult{sessions: []session.Session{next}, state: view.HostOnline}
	fed.refresh(time.Now().Add(2*remoteRefreshInterval), nil).Wait()
	ss, _, roster = fed.snapshot(2)
	if len(ss) != 1 || roster[1].State != view.HostOnline {
		t.Fatalf("offline host did not recover: %+v / %+v", ss, roster)
	}
}

func TestPickerReindexStartsRemoteRefreshWithoutWaitingForTransport(t *testing.T) {
	localID := isolatedIndex(t, "remote")
	fed := newFederation([]config.Host{{Name: "remote"}})
	entered, release := make(chan struct{}), make(chan struct{})
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		close(entered)
		<-release
		return nil, nil, view.HostOnline
	})
	defer close(release)
	result := make(chan bool, 1)
	go func() {
		snapshot := (App{}).fedSnapshot(fed)
		result <- len(snapshot.Sessions) == 1 && snapshot.Sessions[0].ID == localID
	}()
	select {
	case ok := <-result:
		if !ok {
			t.Fatal("reindex lost the local session")
		}
	case <-time.After(time.Second):
		t.Fatal("reindex waited for the blocked remote transport")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("picker reindex never requested fresh remote sessions")
	}
}

func TestPickerFilteringPreservesFederationAndLocalSnapshots(t *testing.T) {
	local := []session.Session{{Details: session.Details{ID: "recipe", Mode: "recipe"}}, {Details: session.Details{ID: "local", Harness: "custom"}}}
	remote := []session.Session{{Details: session.Details{ID: "recipe", Harness: "recipe"}, Host: "remote"}, {Details: session.Details{ID: "remote", Harness: "custom"}, Host: "remote"}}
	fed := newFederation([]config.Host{{Name: "remote"}})
	fed.record("remote", hostResult{sessions: remote, state: view.HostOnline})
	for range 2 {
		got := pickSnapshot(config.Config{}, local, fed).Sessions
		if len(got) != 2 || got[0].ID != "local" || got[1].ID != "remote" {
			t.Fatalf("picker sessions = %+v", got)
		}
	}
	stored, _, _ := fed.snapshot(len(local))
	if len(local) != 2 || local[0].ID != "recipe" || len(stored) != 2 || stored[0].ID != "recipe" {
		t.Fatal("picker filtering mutated its source snapshot")
	}
	for _, input := range [][]session.Session{nil, {}, {{Details: session.Details{ID: "recipe", Mode: "recipe"}}}} {
		got := pickSnapshot(config.Config{}, input, nil).Sessions
		if got == nil || len(got) != 0 {
			t.Fatalf("empty picker snapshot must be present and empty: %+v", got)
		}
	}
}

func TestFederationOfflineExponentialBackoffAndReset(t *testing.T) {
	fed := newFederation([]config.Host{{Name: "remote"}})
	var calls atomic.Int32
	stateToReturn := view.HostOffline
	stubFetchHost(t, func(config.Host) ([]session.Session, map[string]state.Runtime, string) {
		calls.Add(1)
		return nil, nil, stateToReturn
	})

	// 1st failure -> backoff 2*remoteRefreshInterval (10s).
	fed.record("remote", hostResult{state: view.HostOffline})
	fed.refresh(time.Now().Add(remoteRefreshInterval), nil).Wait()
	if calls.Load() != 0 {
		t.Fatalf("retried offline host too early after 1st failure: calls=%d", calls.Load())
	}

	// 2nd failure -> backoff 4*remoteRefreshInterval (20s).
	fed.refresh(time.Now().Add(2*remoteRefreshInterval+time.Second), nil).Wait()
	if calls.Load() != 1 {
		t.Fatalf("expected 1 retry after 2x interval, got %d", calls.Load())
	}
	fed.refresh(time.Now().Add(3*remoteRefreshInterval), nil).Wait()
	if calls.Load() != 1 {
		t.Fatalf("retried offline host too early after 2nd failure: calls=%d", calls.Load())
	}

	// Recovery resets backoff back to remoteRefreshInterval (5s).
	stateToReturn = view.HostOnline
	fed.refresh(time.Now().Add(4*remoteRefreshInterval+time.Second), nil).Wait()
	if calls.Load() != 2 {
		t.Fatalf("expected recovery fetch, got calls=%d", calls.Load())
	}
	fed.refresh(time.Now().Add(remoteRefreshInterval+time.Second), nil).Wait()
	if calls.Load() != 3 {
		t.Fatalf("online host did not reset to normal refresh interval: calls=%d", calls.Load())
	}
}

func TestFederationPropagatesRemoteLocations(t *testing.T) {
	locs := remoteLocationsFromWire("worker-a", []wire.Location{
		{
			Mux:       "tmux",
			Instance:  "tmux",
			SessionID: "$0",
			Session:   "work",
			WindowID:  "@1",
			Window:    "api",
			Agents:    []string{"s1", "other/forwarded"},
		},
		{
			Instance: "tmux",
			Session:  "named-only",
		},
		{},
	})
	if len(locs) != 2 {
		t.Fatalf("remoteLocationsFromWire len = %d, want 2: %+v", len(locs), locs)
	}
	if locs[0].Host != "worker-a" || locs[0].Mux != "tmux" || locs[0].Instance != "worker-a::tmux" || len(locs[0].Agents) != 1 || locs[0].Agents[0] != "worker-a/s1" {
		t.Fatalf("unexpected converted remote location: %+v", locs[0])
	}
	if locs[1].SessionID != "named-only" {
		t.Fatalf("expected fallback SessionID from Session name: %+v", locs[1])
	}

	fed := newFederation([]config.Host{{Name: "worker-a"}})
	fed.record("worker-a", hostResult{
		sessions:  []session.Session{{Details: session.Details{ID: "s1", Harness: "codex"}, Host: "worker-a"}},
		locations: locs,
		state:     view.HostOnline,
	})
	snap := pickSnapshot(config.Config{}, nil, fed)
	if len(snap.RemoteLocations) != 2 || snap.RemoteLocations[0].Host != "worker-a" {
		t.Fatalf("pickSnapshot RemoteLocations = %+v", snap.RemoteLocations)
	}
}

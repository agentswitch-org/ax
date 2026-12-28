package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestFederationPeerReportFetcherReusesCacheAndInFlightRefresh(t *testing.T) {
	host := config.Host{Name: "worker-a", Transport: "ssh worker-a"}
	fed := newFederation([]config.Host{host})

	var fetchCalls atomic.Int32
	gate := make(chan struct{})
	prevFetch := fetchHostFn
	t.Cleanup(func() { fetchHostFn = prevFetch })
	fetchHostFn = func(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
		fetchCalls.Add(1)
		<-gate
		rows := []session.Session{
			{Host: h.Name, Details: session.Details{ID: "r1", Name: "remote-one", Harness: "codex"}},
		}
		runtimes := map[string]state.Runtime{
			h.Name + "/r1": {State: state.Live},
		}
		return rows, runtimes, view.HostOnline
	}

	// Start one picker federation refresh; peerReportFetcher must wait on it rather than launching a second fetch.
	wg := fed.refresh(time.Now(), nil)
	fetcher := fed.peerReportFetcher()
	gotCh := make(chan wire.Report, 1)
	errCh := make(chan error, 1)
	go func() {
		rep, err := fetcher(context.Background(), host)
		if err != nil {
			errCh <- err
			return
		}
		gotCh <- rep
	}()

	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()

	select {
	case err := <-errCh:
		t.Fatalf("peerReportFetcher failed while waiting on in-flight refresh: %v", err)
	case rep := <-gotCh:
		if len(rep.Sessions) != 1 || rep.Sessions[0].ID != "r1" {
			t.Fatalf("unexpected report sessions: %+v", rep.Sessions)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("peerReportFetcher did not unblock after in-flight refresh completed")
	}

	// Second call must serve cached report (including archived updates) with zero extra peer fetches.
	fed.setArchived(host.Name, "r1", true)
	rep, err := fetcher(context.Background(), host)
	if err != nil {
		t.Fatalf("cached peerReportFetcher error: %v", err)
	}
	if len(rep.Sessions) != 1 || !rep.Sessions[0].Archived {
		t.Fatalf("cached report did not reflect setArchived: %+v", rep.Sessions)
	}
	if n := fetchCalls.Load(); n != 1 {
		t.Fatalf("fetchHostFn called %d times, want 1 (zero duplicate peer requests)", n)
	}

	// Preserved wire.Report (including NodeID and Locations) is returned verbatim when recorded via fetchHostResult.
	fed.record(host.Name, hostResult{
		source: host,
		nodeID: "node-worker-a",
		report: wire.Report{
			SchemaVersion: wire.SchemaVersion,
			Hostname:      host.Name,
			NodeID:        "node-worker-a",
			Locations:     []wire.Location{{Mux: "tmux", Instance: "tmux::1", SessionID: "$1", Session: "lab", WindowID: "@1", Window: "dev"}},
		},
		state: view.HostOnline,
	})
	rep, err = fetcher(context.Background(), host)
	if err != nil {
		t.Fatalf("recorded wire report error: %v", err)
	}
	if rep.NodeID != "node-worker-a" || len(rep.Locations) != 1 || rep.Locations[0].Window != "dev" {
		t.Fatalf("peerReportFetcher lost NodeID or Locations: %+v", rep)
	}
}

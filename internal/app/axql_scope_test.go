package app

import (
	"slices"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestAXQLPickerFederationScopeAndDisconnect(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	hosts := []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}
	fed := newFederation(hosts)
	var east, west atomic.Int32
	stubFetchHost(t, func(h config.Host) ([]session.Session, map[string]state.Runtime, string) {
		if h.Name == "west" {
			west.Add(1)
			return nil, nil, view.HostStale
		}
		east.Add(1)
		return []session.Session{{Host: h.Name, Details: session.Details{ID: "away", Harness: "codex"}}}, nil, view.HostOnline
	})
	svc := service.New(service.Options{Mux: mux.New("none"), FetchPeer: fed.peerReportFetcher(), PeerCacheManaged: true,
		LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "here", Mux: "none", Hosts: hosts}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "one", Harness: "claude"}}}
		},
	})
	req := service.AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id", LocalOnly: true}
	if got, err := svc.AXQL(t.Context(), req, false); err != nil || !slices.Equal(got.Keys, []string{"one"}) || east.Load()+west.Load() != 0 {
		t.Fatalf("local: %+v %v", got, err)
	}
	req.LocalOnly, req.Peer = false, "east"
	if got, err := svc.AXQL(t.Context(), req, false); err != nil || !slices.Equal(got.Keys, []string{"east/away"}) || east.Load() != 1 || west.Load() != 0 {
		t.Fatalf("named: %+v %v", got, err)
	}
	req.Peer = ""
	if got, err := svc.AXQL(t.Context(), req, false); err != nil || !slices.Equal(got.Keys, []string{"east/away", "one"}) {
		t.Fatalf("mixed: %+v %v", got, err)
	}
	fed.record("east", hostResult{source: hosts[0], state: view.HostStale})
	if got, err := svc.AXQL(t.Context(), req, false); err != nil || !slices.Equal(got.Keys, []string{"one"}) || east.Load() != 1 || west.Load() != 1 {
		t.Fatalf("stale: %+v %v", got, err)
	}
}

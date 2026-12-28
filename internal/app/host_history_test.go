package app

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestFederationHostHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	h := config.Host{Name: "worker", Transport: "ssh private"}
	f := newFederation([]config.Host{h})
	accept := func(source config.Host, node string) {
		f.record(source.Name, hostResult{source: source, nodeID: node, state: view.HostOnline, report: wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: node}})
	}
	accept(config.Host{Name: h.Name, Transport: "ssh replaced"}, "stale")
	accept(h, "good")
	_, _, roster := f.snapshot(0)
	if len(roster) != 2 || roster[1].AXQLKey == "" || roster[1].AXQLKey != service.VerifiedAXQLHostKey("good") {
		t.Fatalf("verified peer missing from picker roster: %+v", roster)
	}
	accept(h, "unexpected")
	f.record(h.Name, hostResult{source: h, state: view.HostOffline})
	_, _, roster = f.snapshot(0)
	if len(roster) != 2 || roster[1].AXQLKey != "" {
		t.Fatalf("disconnected peer retained picker authority: %+v", roster)
	}
	s := service.New(service.Options{LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "here", Mux: "none"}, nil }})
	resp, err := s.AXQL(t.Context(), service.AXQLRequest{OwnerHistory: true, Query: "SELECT name,status FROM hosts WHERE configured=false"}, false)
	if err != nil || resp.Total != 1 || resp.Rows[0][0] != "worker" || resp.Rows[0][1] != "disconnected" {
		t.Fatalf("non-query federation history: %+v %v", resp, err)
	}
}

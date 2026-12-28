//go:build darwin || linux

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

func TestInspectClientRegistry(t *testing.T) {
	cfg, root := managedFixture(t)
	cfg.Mux = "none"
	id := uuid.NewString()
	ctx := broker.WithClientOrigin(t.Context(), broker.ClientOrigin{Kind: "rpc", ID: "source", Location: "private-launcher"})
	info, err := broker.Start(ctx, broker.Spec{ID: id, Harness: "fixture", Dir: root, Argv: []string{"/bin/cat"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
	c, err := broker.Open(broker.WithClientOrigin(ctx, broker.ClientOrigin{Kind: "ssh", ID: "viewer", Location: "private-terminal"}), id, info.RunID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("unsent")); err != nil {
		t.Fatal(err)
	}
	inspect := func() SessionInspection {
		t.Helper()
		svc := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: id, Harness: "fixture"}}}
		}})
		out, err := svc.Inspect(ctx, id, InspectOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(out)
		var got struct {
			Registry *broker.ClientRegistry `json:"client_registry"`
		}
		if err != nil || json.Unmarshal(data, &got) != nil || got.Registry == nil || got.Registry.ClientCount != 2 ||
			got.Registry.Creator == nil || got.Registry.Creator.Kind != "rpc" || got.Registry.LastVisit == nil ||
			got.Registry.LastVisit.Kind != "ssh" || got.Registry.LastInteraction == nil || got.Registry.LastInteraction.ID != got.Registry.LastVisit.ID ||
			got.Registry.LastVisit.ID == "" || got.Registry.LastVisit.RunID != info.RunID || out.Capabilities.Send {
			t.Fatalf("inspection: %s (%v)", data, err)
		}
		if bytes.Contains(data, []byte(`"pid":`)) || bytes.Contains(data, []byte(`"location":`)) {
			t.Fatalf("inspection exposed a client route: %s", data)
		}
		return out
	}
	if v := inspect(); !v.Managed || v.Viewers == nil || *v.Viewers != 0 || v.ClientRegistry.ConnectedCount != 1 {
		t.Fatalf("viewer and client counts conflated: %+v", v)
	}
	if err := broker.Stop(ctx, id, info.RunID); err != nil {
		t.Fatal(err)
	}
	if v := inspect(); v.Managed || v.Viewers != nil || v.ClientRegistry.ConnectedCount != 0 {
		t.Fatalf("stale live clients: %+v", v)
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestQueryCLIHosts(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{NodeID: "here", Mux: "none", Hosts: []config.Host{{Name: "new", Transport: "ssh private-command"}}}
	if err := service.RecordHostReport(cfg, config.Host{Name: "retired"}, wire.Report{NodeID: "not-public", SchemaVersion: wire.SchemaVersion}, time.Unix(1700000000, 0)); err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Options{LoadConfig: func() (config.Config, error) { return cfg, nil }, FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
		if h.Name != "new" {
			t.Errorf("contacted history %s", h.Name)
		}
		return wire.Report{}, errors.New("offline")
	}})
	run := func(args ...string) string {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := runQueryCommandWithService(svc, cfg, args, nil, &out, &stderr); code != 0 || stderr.Len() != 0 {
			t.Fatalf("%d: %s %s", code, &stderr, &out)
		}
		return out.String()
	}
	for _, query := range []string{"SELECT * FROM hosts;", "SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC;"} {
		table := run(query, "--page-size", "1", "--all-pages")
		for _, want := range []string{"name", "status", "first_seen", "last_seen", "retired", "disconnected", "local", "new", "never_seen", "2023-11-14"} {
			if !strings.Contains(table, want) {
				t.Fatalf("missing %q: %s", want, table)
			}
		}
		if strings.Contains(table, "private-command") || strings.Contains(table, "not-public") {
			t.Fatal(table)
		}
		local := run(query, "--local", "--json")
		if !strings.Contains(local, "local") || strings.Contains(local, "new") || strings.Contains(local, "retired") {
			t.Fatal(local)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestQueryCLIScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	cfg := config.Config{Mux: "none", NodeID: "here", Hosts: []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}}
	old := time.Unix(1700000000, 0)
	for _, tc := range []struct {
		name   string
		online bool
		local  bool
		want   []string
	}{
		{"offline", false, false, []string{"one", "two"}}, {"mixed", true, false, []string{"east/remote", "one", "two"}}, {"local", true, true, []string{"one", "two"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			svc := service.New(service.Options{
				LoadConfig: func() (config.Config, error) { return cfg, nil },
				IndexSessions: func(config.Config) []session.Session {
					return []session.Session{{Details: session.Details{ID: "one", Harness: "claude", Last: old}}, {Details: session.Details{ID: "two", Harness: "codex", Last: old}}}
				},
				FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
					calls.Add(1)
					if !tc.online || h.Name != "east" {
						return wire.Report{}, errors.New("offline")
					}
					return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "east", Sessions: []wire.Session{{Details: session.Details{ID: "remote", Harness: "claude", Last: old}}}}, nil
				},
			})
			run := func(args ...string) service.AXQLResponse {
				t.Helper()
				if tc.local {
					args = append(args, "--local")
				}
				var out, stderr bytes.Buffer
				if code := runQueryCommandWithService(svc, cfg, append(args, "--json"), nil, &out, &stderr); code != 0 || stderr.Len() != 0 {
					t.Fatalf("%v: exit=%d stderr=%s", args, code, &stderr)
				}
				var resp service.AXQLResponse
				if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
					t.Fatal(err)
				}
				return resp
			}
			for _, query := range []string{"select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;", "select * from sessions where updated_timestamp < current_date() - 3 limit 10;"} {
				got := run(query, "--page-size", "1", "--all-pages")
				slices.Sort(got.Keys)
				if !slices.Equal(got.Keys, tc.want) || len(got.Rows) != len(tc.want) {
					t.Fatalf("%s: keys=%v", query, got.Keys)
				}
			}
			if tc.local {
				const update = "UPDATE sessions SET status = 'archived' WHERE id = 'one'"
				preview := run(update)
				if preview.Confirm == "" || meta.Load("one").Archived {
					t.Fatal("expected preview only")
				}
				if got := run(update, "--confirm", preview.Confirm); got.Applied != 1 || !meta.Load("one").Archived {
					t.Fatalf("confirm: %+v", got)
				}
				if calls.Load() != 0 {
					t.Fatal("--local contacted a peer")
				}
			} else if calls.Load() != 2 {
				t.Fatalf("peer calls: %d", calls.Load())
			}
		})
	}
}

func TestQueryCLIScopeFlags(t *testing.T) {
	for _, args := range [][]string{{"--local=false"}, {"--local=1"}, {"--local", "--local"}, {"--list", "--local"}, {"--local", "--edit", "file"}} {
		var out, stderr bytes.Buffer
		if _, code, done := parseQueryArgs(args, &out, &stderr); !done || code != 2 || !strings.Contains(stderr.String(), "--local") {
			t.Errorf("%v: code=%d stderr=%s", args, code, &stderr)
		}
	}
	var out bytes.Buffer
	if opts, code, done := parseQueryArgs(nil, &out, &out); done || code != 0 || opts.localOnly {
		t.Fatalf("nil flags: %+v", opts)
	}
	if _, code, done := parseQueryArgs([]string{"--help"}, &out, &out); !done || code != 0 || !strings.Contains(out.String(), "--local") {
		t.Fatalf("help: %s", &out)
	}
}

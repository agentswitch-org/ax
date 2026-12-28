package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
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

func TestAXQLHTTPScope(t *testing.T) {
	const token = "axql-scope-test-token-0123456789abcdef"
	for _, tc := range []struct {
		name               string
		online, restricted bool
	}{{"offline", false, false}, {"mixed", true, false}, {"restricted", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
			old := time.Unix(1700000000, 0)
			var calls atomic.Int32
			svc := service.New(service.Options{LocalOnly: tc.restricted,
				LoadConfig: func() (config.Config, error) {
					return config.Config{Mux: "none", NodeID: "here", Hosts: []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}}, nil
				},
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
			srv, err := New(Options{Token: token, Service: svc, ReadOnly: tc.restricted})
			if err != nil {
				t.Fatal(err)
			}
			post := func(body string, auth bool, status int) service.AXQLResponse {
				t.Helper()
				r := httptest.NewRequest("POST", "http://127.0.0.1:7742/api/v1/query", strings.NewReader(body))
				if auth {
					r.Header.Set("Authorization", "Bearer "+token)
				}
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				if w.Code != status || strings.Contains(w.Body.String(), "axql_peer_unavailable") {
					t.Fatalf("%s: %d %s", body, w.Code, w.Body)
				}
				var resp service.AXQLResponse
				if status == 200 {
					if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
						t.Fatal(err)
					}
				}
				return resp
			}
			post(`{"query":"SELECT id FROM sessions","local_only":true}`, false, 401)
			for _, value := range []string{`null`, `"true"`, `0`, `[]`, `true,"local_only":false`} {
				post(`{"query":"SELECT id FROM sessions","local_only":`+value+`}`, true, 400)
			}
			post(`{"query":"SELECT id FROM sessions","peer":"east"}`, true, 400)
			post(`{"query":"SELECT badfield FROM sessions","local_only":true}`, true, 400)
			first := post(`{"query":"SELECT id FROM sessions ORDER BY id","page_size":1,"local_only":true}`, true, 200)
			if first.NextCursor == "" || !slices.Equal(first.Keys, []string{"one"}) {
				t.Fatalf("local first: %+v", first)
			}
			post(fmt.Sprintf(`{"query":"SELECT id FROM sessions ORDER BY id","cursor":%q}`, first.NextCursor), true, 409)
			second := post(fmt.Sprintf(`{"query":"SELECT id FROM sessions ORDER BY id","cursor":%q,"local_only":true}`, first.NextCursor), true, 200)
			if !slices.Equal(second.Keys, []string{"two"}) {
				t.Fatalf("local second: %+v", second)
			}
			const update = "UPDATE sessions SET status = 'archived' WHERE id = 'one'"
			if tc.restricted {
				post(fmt.Sprintf(`{"query":%q,"local_only":true}`, update), true, 403)
			} else {
				preview := post(fmt.Sprintf(`{"query":%q,"local_only":true}`, update), true, 200)
				if preview.Confirm == "" || meta.Load("one").Archived {
					t.Fatal("preview was not read-only")
				}
				post(fmt.Sprintf(`{"query":%q,"confirm":%q}`, update, preview.Confirm), true, 409)
				applied := post(fmt.Sprintf(`{"query":%q,"confirm":%q,"local_only":true}`, update, preview.Confirm), true, 200)
				if applied.Applied != 1 || !meta.Load("one").Archived {
					t.Fatalf("local confirm: %+v", applied)
				}
			}
			if calls.Load() != 0 {
				t.Fatal("local or rejected request contacted peers")
			}
			for _, flag := range []string{`,"local_only":true`, ``, `,"local_only":false`} {
				want := []string{"one", "two"}
				if flag != `,"local_only":true` && tc.online && !tc.restricted {
					want = []string{"east/remote", "one", "two"}
				}
				for _, q := range []string{"select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;", "select * from sessions where updated_timestamp < current_date() - 3 limit 10;"} {
					resp := post(fmt.Sprintf(`{"query":%q%s}`, q, flag), true, 200)
					slices.Sort(resp.Keys)
					if !slices.Equal(resp.Keys, want) || len(resp.Rows) != len(want) {
						t.Fatalf("%s %s: %v", q, flag, resp.Keys)
					}
				}
			}
			if tc.online && !tc.restricted {
				const sql = `WITH inventory AS (SELECT id FROM sessions) SELECT id FROM inventory`
				page := post(fmt.Sprintf(`{"query":%q,"host":"east"}`, sql), true, 200)
				if page.Host != "east" || page.Entity != "query" || page.SessionKeys != nil ||
					len(page.Rows) != 1 || !slices.Equal(page.Rows[0], []any{"east/remote"}) {
					t.Fatalf("peer-scoped CTE: %+v", page)
				}
				post(fmt.Sprintf(`{"query":%q,"host":"east","local_only":true}`, sql), true, 400)
			}
			if tc.restricted && calls.Load() != 0 {
				t.Fatal("local_only:false bypassed server policy")
			}
		})
	}
}

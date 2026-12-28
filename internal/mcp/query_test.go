package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestMCPQueryDiscoveryAndRefusals(t *testing.T) {
	// Read-only and non-batch-write MCP servers MUST stay strictly SELECT-only with zero inventory scans.
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"read_only", Options{ReadOnly: true}},
		{"metadata_without_batch", Options{Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			var scans atomic.Int32
			svc := service.New(service.Options{
				Mux:        mux.New("none"),
				LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
				IndexSessions: func(config.Config) []session.Session {
					scans.Add(1)
					return nil
				},
				FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
					scans.Add(1)
					return wire.Report{}, nil
				},
			})
			opts := tc.opts
			opts.Service = svc
			srv, err := New(opts)
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			in := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ax_query_schema"}}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ax_query","arguments":{"query":"UPDATE sessions SET status = 'archived' WHERE id = 'one'"}}}`
			if err := srv.Serve(t.Context(), strings.NewReader(in), &out); err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(&out)
			var list struct{ Result struct{ Tools []toolDef } }
			if err := dec.Decode(&list); err != nil {
				t.Fatal(err)
			}
			for name, fields := range map[string][]string{"ax_query_schema": {}, "ax_query": {"query", "host", "local_only", "page_size", "cursor"}} {
				i := slices.IndexFunc(list.Result.Tools, func(d toolDef) bool { return d.Name == name })
				if i < 0 {
					t.Fatalf("missing %s", name)
				}
				schema := list.Result.Tools[i].InputSchema
				props := schema["properties"].(map[string]any)
				if schema["additionalProperties"] != false || len(props) != len(fields) || name == "ax_query" && !reflect.DeepEqual(schema["required"], []any{"query"}) {
					t.Fatalf("bad %s schema: %+v", name, schema)
				}
				for _, field := range fields {
					if props[field] == nil {
						t.Errorf("missing %s", field)
					}
				}
				desc := list.Result.Tools[i].Description
				if name == "ax_query" {
					for _, want := range []string{"SQLite SELECT", "WITH", "session_locations", "location_occupancy", "host_summary", "aggregated:true", "entity:query", "session_keys"} {
						if !strings.Contains(desc, want) {
							t.Errorf("read-only ax_query description missing %q: %s", want, desc)
						}
					}
					for _, forbidden := range []string{"session_activity", "last_user_message", "messages"} {
						if strings.Contains(desc, forbidden) {
							t.Errorf("ax_query without transcript:read leaked %q: %s", forbidden, desc)
						}
					}
				}
			}
			var reply struct {
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := dec.Decode(&reply); err != nil || reply.Result.IsError || len(reply.Result.Content) != 1 {
				t.Fatalf("schema reply: %+v %v", reply, err)
			}
			var schema struct {
				axql.CatalogSchema
				Limits     axql.Limits
				Support    service.AXQLSupport
				ReadOnly   bool  `json:"read_only"`
				AllowWrite *bool `json:"allow_write"`
			}
			wantSupport := service.AXQLSupportInfoFor(config.Config{Mux: "none"}, srv.Capabilities())
			if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &schema); err != nil || !schema.ReadOnly || schema.AllowWrite == nil || *schema.AllowWrite ||
				schema.LikeSyntax == nil || !schema.LikeSyntax.StandardWildcards || !reflect.DeepEqual(schema.Functions, axql.Schema().Functions) ||
				schema.Limits != service.AXQLParseLimits() || !reflect.DeepEqual(schema.Support, wantSupport) {
				t.Fatalf("MCP did not expose the canonical read-only catalog: %v (got support=%+v want=%+v)", err, schema.Support, wantSupport)
			}
			sessions, ok := schema.Entity("sessions")
			status, found := sessions.Field("status")
			if !ok || !sessions.ReadOnly || !found || status.Updatable || len(status.AllowedSet) > 0 || strings.Contains(status.Description, "UPDATE") {
				t.Fatalf("MCP advertised writable sessions/status: %+v", status)
			}
			if err := dec.Decode(&reply); err != nil || !reply.Result.IsError || !strings.Contains(reply.Result.Content[0].Text, "read-only") {
				t.Fatalf("UPDATE reached preview: %+v %v", reply, err)
			}
			for _, writeQuery := range []string{
				`{"query":"CREATE LOCATION 'axql_test';"}`,
				`{"query":"CREATE LOCATION 'tmux::axql_test';"}`,
				`{"query":"UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;"}`,
				`{"query":"UPDATE sessions SET name = 'renamed' WHERE id = 'one'"}`,
			} {
				got, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(writeQuery))
				if !failed || !strings.Contains(got, "read-only") {
					t.Errorf("MCP allowed or misclassified write query %s: failed=%v out=%s", writeQuery, failed, got)
				}
			}
			if len(schema.Support.WritableActions) != 0 || len(schema.Support.AllowedUpdateFields) != 0 || len(schema.Support.CreatableEntities) != 0 {
				t.Fatalf("MCP schema advertised write support: %+v", schema.Support)
			}
			for _, args := range []string{`null`, `[]`, `{"query":"SELECT * FROM hosts"}`, `{"confirm":null}`} {
				if _, failed := srv.callTool(t.Context(), "ax_query_schema", json.RawMessage(args)); !failed {
					t.Errorf("schema accepted %s", args)
				}
			}
			const start = `{"query":"SELECT id FROM sessions",`
			for _, args := range []string{
				`null`, `[]`, `{}`, `{"query":null}`, `{"query":true}`, `{"query":" "}`, `{"query":"SELECT id FROM sessions; UPDATE sessions SET status = 'closed'"}`,
				`{"query":"` + strings.Repeat("a", service.AXQLParseLimits().MaxQueryBytes+1) + `"}`,
				start + `"confirm":""}`, start + `"confirm":null}`, start + `"owner_history":true}`, start + `"peer":"east"}`, start + `"allow_write":true}`,
				start + `"client_scope":"login"}`, start + `"local_only":true,"local_\u006fnly":false}`,
				`{"query":"SELECT * FROM hosts"} {}`, `{"query":"SELECT * FROM hosts"}` + "\u00a0",
				`{"query":"SELECT id FROM sessions WHERE title = '` + string([]byte{0xff}) + `'"}`,
				start + `"cursor":""}`, start + `"cursor":"` + strings.Repeat("a", service.MaxAXQLTokenBytes+1) + `"}`,
				start + `"query":"SELECT * FROM hosts"}`, start + `"LOCAL_ONLY":true}`, start + `"local_only":true,"local_only":false}`, start + `"local_only":null}`, start + `"local_only":"true"}`,
				start + `"cursor":null}`, start + `"cursor":" "}`, start + `"cursor":"bad\nvalue"}`, start + `"cursor":"invalid"}`, start + `"cursor":123}`,
				start + `"page_size":null}`, start + `"page_size":1.5}`, start + `"page_size":-1}`, fmt.Sprintf(`%s"page_size":%d}`, start, service.MaxAXQLPageSize+1),
			} {
				if got, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(args)); !failed {
					t.Errorf("accepted %.100s: %s", args, got)
				}
			}
			if scans.Load() != 0 {
				t.Fatalf("discovery or refused query accessed the inventory %d times", scans.Load())
			}
		})
	}
}

func TestMCPQueryWritableFlowAndScopedParity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

	origin := mux.Location{Instance: "tmux::mcp-place-tmux", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &mcpPlaceMux{
		members: []string{"tmux", "rex"},
		inv: mux.Inventory{
			Scope:      "composite:tmux+rex",
			Complete:   true,
			Origin:     origin,
			OriginPane: "tmux::%1",
			Windows:    map[string]mux.LocationRecord{origin.Key(): {Location: origin}},
			Panes: []mux.Pane{
				{ID: "tmux::%1", Locator: "tmux:work:1.0", Location: origin, PID: os.Getpid(), Cmd: "zsh"},
				{ID: "tmux::%2", Locator: "tmux:work:1.1", Location: origin, PID: os.Getpid(), Cmd: "codex", Agent: "codex", SessionID: "mcp-live-1", SessionVerified: true, Tag: "mcp-live-1"},
			},
		},
	}

	cfg := config.Default()
	cfg.Mux = "all"
	cfg.AutoStores = new(false)
	cfg.AXQL = config.AXQLConfig{MaxResultRows: 900, MaxUpdateRows: 80, MaxPlacementRows: 7}

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        fm,
		LocalOnly:  true,
		IndexSessions: func(config.Config) []session.Session {
			rows := []session.Session{
				{Details: session.Details{ID: "mcp-live-1", Harness: "codex", Dir: workDir, Title: "Live"}, Format: "codex", Created: base},
				{Details: session.Details{ID: "mcp-stop-1", Harness: "claude", Dir: workDir, Title: "Stopped"}, Format: "claude", Created: base.Add(-time.Hour)},
			}
			for i := range rows {
				m := meta.Load(rows[i].ID)
				rows[i].Name = m.Name
				rows[i].Group = m.Group
				rows[i].Labels = m.Labels
				rows[i].Archived = m.Archived
			}
			return rows
		},
	})

	// 1. Full writable MCP exposes confirm in ax_query schema and custom [axql] bounds in ax_query_schema.
	srv, err := New(Options{Service: svc, ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}
	tools := srv.tools()
	qi := slices.IndexFunc(tools, func(d toolDef) bool { return d.Name == "ax_query" })
	if qi < 0 {
		t.Fatal("missing ax_query")
	}
	qProps := tools[qi].InputSchema["properties"].(map[string]any)
	if tools[qi].InputSchema["additionalProperties"] != false || qProps["confirm"] == nil {
		t.Fatalf("writable ax_query schema missing confirm or additionalProperties=false: %+v", tools[qi].InputSchema)
	}
	qDesc := tools[qi].Description
	for _, want := range []string{"messages", "session_activity", "session_keys", "aggregated:true"} {
		if !strings.Contains(qDesc, want) {
			t.Fatalf("writable+transcript ax_query description missing %q: %s", want, qDesc)
		}
	}
	if strings.Contains(qDesc, "last_user_message") || strings.Contains(qDesc, "last_assistant_message") {
		t.Fatalf("ax_query description still mentions removed sessions last_* fields: %s", qDesc)
	}
	for _, td := range tools {
		if strings.Contains(td.Description, "live Targets") || strings.Contains(td.Description, "Target preferences") {
			t.Fatalf("tool %s description still uses stale Target nomenclature: %s", td.Name, td.Description)
		}
	}

	schemaRaw, failed := srv.callTool(t.Context(), "ax_query_schema", json.RawMessage(`{}`))
	if failed {
		t.Fatalf("ax_query_schema failed: %s", schemaRaw)
	}
	var gotSchema service.AXQLSchema
	if err := json.Unmarshal([]byte(schemaRaw), &gotSchema); err != nil {
		t.Fatal(err)
	}
	if !gotSchema.AllowWrite || gotSchema.ReadOnly || gotSchema.Support.MaxResultRows != 900 || gotSchema.Support.MaxUpdateRows != 80 || gotSchema.Support.MaxPlacementRows != 7 {
		t.Fatalf("unexpected writable MCP schema: %+v", gotSchema.Support)
	}

	// Reject malformed confirm tokens before execution.
	for _, bad := range []string{
		`{"query":"SELECT id FROM sessions","confirm":""}`,
		`{"query":"SELECT id FROM sessions","confirm":"bad\nline"}`,
		`{"query":"SELECT id FROM sessions","confirm":"` + strings.Repeat("a", service.MaxAXQLTokenBytes+1) + `"}`,
	} {
		if got, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(bad)); !failed {
			t.Fatalf("expected invalid confirm rejection for %s, got %s", bad, got)
		}
	}

	// 2. Metadata UPDATE 2-step preview -> confirm -> replay blocked.
	const metaQ = "UPDATE sessions SET name = 'Alpha', group = 'core', labels = 'env=prod' WHERE id = 'mcp-stop-1'"
	out, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"local_only":true}`, metaQ)))
	var prev service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &prev) != nil || !prev.RequiresConfirm || prev.Confirm == "" || prev.Action != "metadata" || prev.Applied != 0 {
		t.Fatalf("metadata preview failed: failed=%v out=%s", failed, out)
	}
	if meta.Load("mcp-stop-1").Name != "" {
		t.Fatal("preview mutated metadata")
	}

	// Another MCP Server instance MUST NOT be able to replay this server's confirm token.
	otherSrv, err := New(Options{Service: svc, ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}
	if got, failed := otherSrv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"local_only":true,"confirm":%q}`, metaQ, prev.Confirm))); !failed {
		t.Fatalf("other MCP server replayed confirm token: %s", got)
	}

	// Confirm on original server applies once, replay fails.
	out, failed = srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"local_only":true,"confirm":%q}`, metaQ, prev.Confirm)))
	var applied service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &applied) != nil || applied.Applied != 1 {
		t.Fatalf("metadata confirm failed: failed=%v out=%s", failed, out)
	}
	m := meta.Load("mcp-stop-1")
	if m.Name != "Alpha" || m.Group != "core" || !slices.Contains(m.Labels, "env=prod") {
		t.Fatalf("metadata not persisted: %+v", m)
	}
	if got, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"local_only":true,"confirm":%q}`, metaQ, prev.Confirm))); !failed {
		t.Fatalf("replayed confirm succeeded: %s", got)
	}

	// 3. MCP NEVER infers calling mux (AllowCallerMux=false) in composite mode.
	if got, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(`{"query":"CREATE LOCATION 'mcp_loc';"}`)); !failed || !strings.Contains(got, "tmux::mcp_loc") {
		t.Fatalf("expected composite mux ambiguity error, got failed=%v out=%s", failed, got)
	}

	// 4. Explicit backend CREATE LOCATION preview -> confirm -> UPDATE SET location preview -> confirm.
	out, failed = srv.callTool(t.Context(), "ax_query", json.RawMessage(`{"query":"CREATE LOCATION 'tmux::mcp_loc';"}`))
	var cPrev service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &cPrev) != nil || !cPrev.RequiresConfirm || cPrev.Confirm == "" || cPrev.DestinationMux != "tmux" {
		t.Fatalf("CREATE LOCATION preview failed: failed=%v out=%s", failed, out)
	}
	out, failed = srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":"CREATE LOCATION 'tmux::mcp_loc';","confirm":%q}`, cPrev.Confirm)))
	var cApp service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &cApp) != nil || cApp.Applied != 1 || cApp.DestinationParentID == "" {
		t.Fatalf("CREATE LOCATION confirm failed: failed=%v out=%s", failed, out)
	}

	const placeQ = "UPDATE sessions SET location = 'mcp_loc' WHERE id = 'mcp-live-1' ORDER BY created_timestamp ASC LIMIT 1;"
	out, failed = srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q}`, placeQ)))
	var pPrev service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &pPrev) != nil || !pPrev.RequiresConfirm || pPrev.WillMove != 1 {
		t.Fatalf("place preview failed: failed=%v out=%s", failed, out)
	}
	out, failed = srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"confirm":%q}`, placeQ, pPrev.Confirm)))
	var pApp service.AXQLResponse
	if failed || json.Unmarshal([]byte(out), &pApp) != nil || pApp.Applied != 1 {
		t.Fatalf("place confirm failed: failed=%v out=%s", failed, out)
	}

	// 5. Partial scopes: metadata:write + batch:write permits metadata/archive UPDATE, rejects CREATE LOCATION and SET location.
	metaOnlySrv, err := New(Options{Service: svc, Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}})
	if err != nil {
		t.Fatal(err)
	}
	if out, failed := metaOnlySrv.callTool(t.Context(), "ax_query", json.RawMessage(`{"query":"UPDATE sessions SET name = 'Beta' WHERE id = 'mcp-stop-1'"}`)); failed {
		t.Fatalf("meta-batch MCP failed metadata preview: %s", out)
	}
	if out, failed := metaOnlySrv.callTool(t.Context(), "ax_query", json.RawMessage(`{"query":"CREATE LOCATION 'tmux::blocked';"}`)); !failed || !strings.Contains(out, service.ScopeLocationWrite) {
		t.Fatalf("meta-batch MCP allowed CREATE LOCATION: failed=%v out=%s", failed, out)
	}
	if out, failed := metaOnlySrv.callTool(t.Context(), "ax_query", json.RawMessage(`{"query":"UPDATE sessions SET location = 'mcp_loc' WHERE id = 'mcp-live-1' ORDER BY created_timestamp ASC LIMIT 1;"}`)); !failed || !strings.Contains(out, service.ScopeSessionLifecycle) {
		t.Fatalf("meta-batch MCP allowed SET location: failed=%v out=%s", failed, out)
	}
}

type mcpPlaceMux struct {
	stubMux
	mu       sync.Mutex
	inv      mux.Inventory
	members  []string
	nextSess int
	nextWin  int
	created  []string
	changed  []string
	placed   []mux.AgentPlacement
}

func (m *mcpPlaceMux) Inventory() (mux.Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.inv
	inv.Panes = slices.Clone(inv.Panes)
	inv.Windows = make(map[string]mux.LocationRecord, len(m.inv.Windows))
	for k, v := range m.inv.Windows {
		inv.Windows[k] = v
	}
	return inv, nil
}

func (m *mcpPlaceMux) ActiveMembers() []string { return slices.Clone(m.members) }

func (m *mcpPlaceMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.created = append(m.created, parent.Instance+"|"+name)
	m.nextSess++
	sessID := "$5" + string(rune('0'+m.nextSess))
	inst := parent.Instance
	if owner, rest, ok := mux.UnwrapLocation(parent); ok && rest.Instance == "" {
		inst = owner + "::mcp-place-" + owner
	} else if inst == "" {
		inst = "mcp-place-tmux"
	}
	loc := mux.Location{Instance: inst, SessionID: sessID, Session: name}
	win := loc
	win.WindowID = "@5" + string(rune('0'+m.nextSess))
	win.Window = "shell"
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	return loc, nil
}

func (m *mcpPlaceMux) RenameLocation(loc mux.Location, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.changed = append(m.changed, "rename:"+loc.SessionID+":"+name)
	return nil
}

func (m *mcpPlaceMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func (m *mcpPlaceMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placed = append(m.placed, req)
	m.nextWin++
	win := mux.Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   dst.Session,
		WindowID:  "@6" + string(rune('0'+m.nextWin)),
		Window:    req.Title,
	}
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	paneID := req.Pane
	if paneID == "" {
		paneID = "tmux::%6" + string(rune('0'+m.nextWin))
	}
	for i := range m.inv.Panes {
		if m.inv.Panes[i].ID == paneID {
			m.inv.Panes[i].Location = win
		}
	}
	return win, paneID, nil
}

func TestMCPQueryScopePagingAndPrivacy(t *testing.T) {
	for _, ro := range []bool{false, true} {
		t.Run(fmt.Sprintf("read_only=%t", ro), func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
			cfg := config.Config{Mux: "none", NodeID: "local-node", Hosts: []config.Host{{Name: "east", Transport: "ssh private-destination"}}}
			retired := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "retired-node"}
			if err := service.RecordHostReport(cfg, config.Host{Name: "retired"}, retired, time.Now()); err != nil {
				t.Fatal(err)
			}
			var fetches atomic.Int32
			svc := service.New(service.Options{
				LoadConfig: func() (config.Config, error) { return cfg, nil }, Mux: mux.New("none"),
				IndexSessions: func(config.Config) []session.Session {
					return []session.Session{
						{Details: session.Details{ID: "one", Harness: "claude"}},
						{Details: session.Details{ID: "two", Harness: "codex"}},
						{Details: session.Details{ID: "shell"}, NonAgent: true},
					}
				},
				FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
					fetches.Add(1)
					return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "private-node", Hostname: "private-host",
						Sessions:  []wire.Session{{Details: session.Details{ID: "one", Harness: "pi"}}},
						Locations: []wire.Location{{Instance: "/private-socket", SessionID: "$1", Session: "work", WindowID: "@1", Window: "build", DisplayName: "build"}},
					}, nil
				},
			})
			srv, err := New(Options{Service: svc, ReadOnly: ro})
			if err != nil {
				t.Fatal(err)
			}
			query := func(args string) service.AXQLResponse {
				t.Helper()
				out, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(args))
				var page service.AXQLResponse
				if failed || json.Unmarshal([]byte(out), &page) != nil || page.ReadOnly != ro || page.Confirm != "" || strings.Contains(out, "private-") || strings.Contains(out, "retired") || strings.Contains(out, `\u0000`) {
					t.Fatalf("unsafe or failed query %s: %s", args, out)
				}
				return page
			}
			const q = "SELECT id, status FROM sessions ORDER BY id LIMIT 10"
			first := query(`{"query":"` + q + `","local_only":true,"page_size":1}`)
			if !slices.Equal(first.Columns, []string{"id", "status"}) || first.Total != 2 || !first.HasMore || first.NextCursor == "" || !slices.Equal(first.Keys, []string{"one"}) || first.Rows[0][0] != "one" {
				t.Fatal(first)
			}
			next := query(fmt.Sprintf(`{"query":%q,"local_only":true,"cursor":%q}`, q, first.NextCursor))
			if next.HasMore || next.NextCursor != "" || !slices.Equal(next.Keys, []string{"two"}) || next.Rows[0][0] != "two" || next.PageSize != 1 {
				t.Fatal(next)
			}
			if _, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"cursor":%q}`, q, first.NextCursor))); !failed {
				t.Fatal("cursor widened local scope")
			}
			if hosts := query(`{"query":"SELECT * FROM hosts","local_only":true}`); hosts.Total != 1 || hosts.Rows[0][0] != "local" || fetches.Load() != 0 {
				t.Fatalf("local query fetched peers: %+v", hosts)
			}
			if sessions := query(`{"query":"SELECT id, status FROM sessions ORDER BY id"}`); !slices.Equal(sessions.Keys, []string{"east/one", "one", "two"}) || sessions.PageSize != service.DefaultAXQLPageSize {
				t.Fatal(sessions)
			}
			loc := query(`{"query":"SELECT id, instance, name FROM locations"}`)
			if loc.Total != 1 || !strings.HasPrefix(loc.Keys[0], "loc:") || loc.Rows[0][0] != loc.Keys[0] || !strings.HasPrefix(loc.Rows[0][1].(string), "inst:") || loc.Rows[0][2] != "build" {
				t.Fatal(loc)
			}
			const hostQuery = "SELECT * FROM hosts ORDER BY name"
			owner, err := svc.AXQL(t.Context(), service.AXQLRequest{Query: hostQuery, OwnerHistory: true, PageSize: 1}, false)
			if err != nil || owner.Total != 3 || owner.NextCursor == "" {
				t.Fatalf("missing private history fixture: %+v %v", owner, err)
			}
			if _, failed := srv.callTool(t.Context(), "ax_query", json.RawMessage(fmt.Sprintf(`{"query":%q,"cursor":%q}`, hostQuery, owner.NextCursor))); !failed {
				t.Fatal("accepted owner history cursor")
			}
			if hosts := query(`{"query":"` + hostQuery + `"}`); hosts.Total != 2 || hosts.Rows[0][0] != "east" || hosts.Rows[1][0] != "local" {
				t.Fatal(hosts)
			}
		})
	}
}

func TestMCPQueryRelationalContract(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &mcpPlaceMux{
		members: []string{"tmux"},
		inv: mux.Inventory{
			Scope:    "tmux:mcp-rel",
			Complete: true,
			Origin:   loc,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"s1"}}},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: "s1", SessionVerified: true, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude"},
			},
			LiveSessions: map[string]mux.Pane{
				"s1": {ID: "%1", SessionID: "s1", SessionVerified: true, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude"},
			},
		},
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		Mux:       fm,
		LocalOnly: true,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s1", Harness: "claude", InTok: 300}},
				{Details: session.Details{ID: "s2", Harness: "codex", InTok: 100}},
			}
		},
	})

	type wireResp struct {
		Entity      string   `json:"entity"`
		ColumnTypes []string `json:"column_types"`
		Rows        [][]any  `json:"rows"`
		Keys        []string `json:"keys"`
		SessionKeys []string `json:"session_keys"`
		Aggregated  bool     `json:"aggregated"`
	}
	call := func(srv *Server, q string) (wireResp, string, bool) {
		raw, _ := json.Marshal(map[string]any{"query": q, "local_only": true})
		out, failed := srv.callTool(t.Context(), "ax_query", raw)
		var resp wireResp
		if !failed {
			if err := json.Unmarshal([]byte(out), &resp); err != nil {
				t.Fatalf("decode %q: %v (%s)", q, err, out)
			}
		}
		return resp, out, failed
	}

	roSrv, err := New(Options{Service: svc, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	// Read-only without transcript:read blocks session_activity and messages, allows core tables & non-transcript views.
	for _, blocked := range []string{
		"SELECT id FROM session_activity",
		"SELECT s.id, a.last_user_message FROM sessions s LEFT JOIN session_activity a ON s.id = a.id",
		"SELECT content FROM messages",
		`WITH history AS (SELECT content FROM "messages") SELECT COUNT(*) FROM history`,
		"SELECT id FROM sessions WHERE EXISTS (SELECT 1 FROM session_activity)",
		"SELECT id FROM sessions UNION ALL SELECT session_id FROM messages",
	} {
		if _, out, failed := call(roSrv, blocked); !failed || !strings.Contains(out, service.ScopeTranscriptRead) {
			t.Errorf("read-only MCP allowed %q: failed=%v out=%s", blocked, failed, out)
		}
	}

	const native = `WITH inventory AS (
		SELECT harness, in_tokens FROM sessions WHERE harness ILIKE '%CLAUDE%'
		UNION ALL SELECT harness, in_tokens FROM sessions WHERE harness LIKE %codex%
	) SELECT json_extract(json_object('tokens', SUM(in_tokens)), '$.tokens') AS tokens,
		MAX_BY(harness, in_tokens) AS busiest FROM inventory`
	if resp, out, failed := call(roSrv, native); failed || resp.Entity != "query" || resp.SessionKeys != nil ||
		len(resp.Keys) != 1 || !reflect.DeepEqual(resp.Rows, [][]any{{float64(400), "claude"}}) {
		t.Fatalf("native SELECT failed=%v out=%s", failed, out)
	}

	if resp, out, failed := call(roSrv, "SELECT s.id, s.location, l.path, l.kind FROM sessions s LEFT JOIN locations l ON s.location_id = l.id ORDER BY s.id"); failed ||
		resp.Entity != "sessions" || resp.Aggregated || len(resp.SessionKeys) != 2 || len(resp.Keys) != 2 {
		t.Fatalf("join query failed=%v resp=%+v out=%s", failed, resp, out)
	}
	if resp, out, failed := call(roSrv, "SELECT harness, COUNT(*) AS n, AVG(in_tokens) AS avg_in FROM sessions GROUP BY harness ORDER BY harness"); failed ||
		!resp.Aggregated || len(resp.SessionKeys) != 0 || !slices.Equal(resp.ColumnTypes, []string{"string", "int", "float"}) {
		t.Fatalf("aggregate query failed=%v resp=%+v out=%s", failed, resp, out)
	}
	for _, viewQ := range []struct {
		entity   string
		sql      string
		wantSess bool
		wantRows int
	}{
		{"session_locations", "SELECT id, session_id, location_id FROM session_locations ORDER BY id", true, 1},
		{"session_locations", "SELECT id, session_id, location_id FROM session_locations WHERE session_id = 's2'", true, 0},
		{"location_occupancy", "SELECT id, path, kind, session_count FROM location_occupancy ORDER BY id", false, -1},
		{"host_summary", "SELECT id, name, status, session_count FROM host_summary ORDER BY id", false, 1},
	} {
		resp, out, failed := call(roSrv, viewQ.sql)
		if failed || resp.Entity != viewQ.entity || (len(resp.SessionKeys) > 0) != (viewQ.wantSess && len(resp.Rows) > 0) ||
			(viewQ.wantRows >= 0 && len(resp.Rows) != viewQ.wantRows) ||
			len(resp.Keys) != len(resp.Rows) {
			t.Fatalf("view %s (%q) failed=%v resp=%+v out=%s", viewQ.entity, viewQ.sql, failed, resp, out)
		}
		if viewQ.entity == "session_locations" && viewQ.wantRows == 1 && !slices.Equal(resp.SessionKeys, []string{"s1"}) {
			t.Fatalf("session_locations session_keys = %v, want [s1]", resp.SessionKeys)
		}
	}

	// With transcript:read, session_activity succeeds and carries session_keys.
	trSrv, err := New(Options{Service: svc, Scopes: []string{service.ScopeRead, service.ScopeTranscriptRead}})
	if err != nil {
		t.Fatal(err)
	}
	if resp, out, failed := call(trSrv, "SELECT id, harness, last_user_message FROM session_activity ORDER BY id"); failed ||
		resp.Entity != "session_activity" || resp.Aggregated || len(resp.SessionKeys) != len(resp.Rows) {
		t.Fatalf("transcript session_activity failed=%v resp=%+v out=%s", failed, resp, out)
	}
}

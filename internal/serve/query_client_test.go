package serve

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mcp"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/service"
)

func TestAXQLHTTPAndMCPSchemaParity(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	const header = "X-Test-Principal"
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header:        header,
		ReadOnlyUsers: []string{"viewer@example.com"},
		UserScopes: map[string][]string{
			"meta-batch":   {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite},
			"place-batch":  {service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeBatchWrite},
			"create-batch": {service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite},
			"meta-nobatch": {service.ScopeRead, service.ScopeMetadataWrite},
		},
		Proxy: proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	customCfg := config.Default()
	customCfg.Mux = "none"
	customCfg.AutoStores = new(false)
	customCfg.AXQL = config.AXQLConfig{
		MaxResultRows:    777,
		MaxUpdateRows:    123,
		MaxPlacementRows: 9,
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return customCfg, nil },
		LocalOnly:  true,
	})
	srv, err := New(Options{Service: svc, Auth: hdrAuth, Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	httpSchema := func(user string) service.AXQLSchema {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/v1/query/schema", nil)
		req.RemoteAddr = "127.0.0.1:4321"
		req.Header.Set(header, user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		var schema struct {
			service.AXQLSchema
			LocalOnly    bool  `json:"local_only"`
			MaxBodyBytes int64 `json:"max_body_bytes"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &schema) != nil || !schema.LocalOnly || schema.MaxBodyBytes != srv.queryBodyLimit() {
			t.Fatalf("HTTP schema(%s): %d %s", user, w.Code, w.Body)
		}
		return schema.AXQLSchema
	}
	mcpSchema := func(opts mcp.Options) service.AXQLSchema {
		t.Helper()
		opts.Service = srv.svc
		tools, err := mcp.New(opts)
		if err != nil {
			t.Fatal(err)
		}
		const input = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ax_query_schema","arguments":{}}}`
		var out strings.Builder
		if err := tools.Serve(t.Context(), strings.NewReader(input), &out); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Result struct {
				Content []struct{ Text string }
				IsError bool
			}
		}
		var got service.AXQLSchema
		if json.Unmarshal([]byte(out.String()), &reply) != nil || reply.Result.IsError || len(reply.Result.Content) != 1 ||
			json.Unmarshal([]byte(reply.Result.Content[0].Text), &got) != nil {
			t.Fatalf("MCP schema decode failed: %s", out.String())
		}
		return got
	}

	cases := []struct {
		name     string
		httpUser string
		mcpOpts  mcp.Options
		wantRO   bool
	}{
		{"read_only", "viewer@example.com", mcp.Options{ReadOnly: true}, true},
		{"full_writable", "admin", mcp.Options{ReadOnly: false}, false},
		{"meta_batch", "meta-batch", mcp.Options{Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}}, false},
		{"place_batch", "place-batch", mcp.Options{Scopes: []string{service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeBatchWrite}}, false},
		{"create_batch", "create-batch", mcp.Options{Scopes: []string{service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite}}, false},
		{"meta_without_batch", "meta-nobatch", mcp.Options{Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hs := httpSchema(tc.httpUser)
			ms := mcpSchema(tc.mcpOpts)
			if !reflect.DeepEqual(ms, hs) {
				t.Fatalf("MCP schema != HTTP schema:\nMCP:  %+v\nHTTP: %+v", ms, hs)
			}
			if hs.ReadOnly != tc.wantRO || hs.AllowWrite == tc.wantRO {
				t.Fatalf("ReadOnly=%v AllowWrite=%v wantRO=%v", hs.ReadOnly, hs.AllowWrite, tc.wantRO)
			}
			if hs.Support.MaxResultRows != 777 || hs.Support.MaxUpdateRows != 123 || hs.Support.MaxPlacementRows != 9 || hs.Limits.MaxLimit != 777 {
				t.Fatalf("custom [axql] bounds missing from schema: support=%+v limits=%+v", hs.Support, hs.Limits)
			}
		})
	}

	// A read-only request must not mutate the writable catalog for later callers.
	viewer := httpSchema("viewer@example.com")
	writer := httpSchema("admin")
	if !reflect.DeepEqual(writer.CatalogSchema, axql.Schema()) || !reflect.DeepEqual(writer.Support, service.AXQLSupportInfoFor(customCfg, service.AllCapabilities())) ||
		!writer.AllowWrite || writer.ReadOnly || !viewer.ReadOnly || viewer.AllowWrite || writer.Limits != viewer.Limits {
		t.Fatal("writer permissions or limits changed after read-only discovery")
	}
	sessions, ok := writer.Entity("sessions")
	status, found := sessions.Field("status")
	if !ok || sessions.ReadOnly || !found || !status.Updatable || !slices.Equal(status.AllowedSet, writer.Support.AllowedUpdateStatuses) {
		t.Fatalf("writable sessions/status missing: %+v", status)
	}
}

func TestAXQLHTTPStatements(t *testing.T) {
	const header = "X-Test-Principal"
	srv, _, _ := newAXQLTestServer(t, false, testTrustedHeaderAuth{header: header})
	srv.svc = nil
	check := func(query string, cursor *int, want ...axql.Span) {
		t.Helper()
		body, err := json.Marshal(struct {
			Query  string `json:"query"`
			Cursor *int   `json:"cursor,omitempty"`
		}{query, cursor})
		if err != nil {
			t.Fatal(err)
		}
		expected, err := json.Marshal(map[string][]axql.Span{"statements": append([]axql.Span{}, want...)})
		if err != nil {
			t.Fatal(err)
		}
		for _, user := range []string{"first", "viewer@example.com"} {
			r := httptest.NewRequest("POST", "/api/v1/query/statements", strings.NewReader(string(body)))
			r.Header.Set(header, user)
			r.Header.Set("Origin", "http://"+r.Host)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, r)
			if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(w.Body.String()) != string(expected) {
				t.Fatalf("%s: %d %s, want %s", body, w.Code, w.Body, expected)
			}
		}
	}
	const first = "SELECT 'é;界' AS \"a;b\"\nFROM sessions /* ; */\nWHERE live"
	const update = "UPDATE sessions SET status = 'archived' WHERE id = 'http-stop-1'"
	const script = first + "\n;\n-- ; ignored\n;  " + update
	a := axql.Span{Start: 0, End: len(first)}
	b := axql.Span{Start: strings.Index(script, update), End: len(script)}
	check(script, nil, a, b)
	for _, pos := range []int{0, strings.Index(script, "界"), strings.Index(script, "FROM"), strings.Index(script, "WHERE"), len(first) + 1} {
		check(script, &pos, a)
	}
	check(script, new(b.Start), b)
	check(script, new(len(script)), b)
	check("  FROM sessions ;", nil, axql.Span{Start: 2, End: 2 + len("FROM sessions")})
	for _, empty := range []string{"", " \n", ";;", "-- é;\n/* ; */ ;"} {
		check(empty, nil)
		check(empty, new(0))
	}
	if meta.Load("http-stop-1").Archived {
		t.Fatal("statement discovery applied an UPDATE")
	}
}

func TestAXQLHTTPClientBoundaries(t *testing.T) {
	const header = "X-Test-Principal"
	srv, _, _ := newAXQLTestServer(t, false, testTrustedHeaderAuth{header: header})
	call := func(user, route, body string, want int) string {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r := httptest.NewRequest(method, "/api/v1/"+route, strings.NewReader(body))
		r.Header.Set(header, user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", route, w.Code, w.Body)
		}
		if want != 200 {
			var env axqlErrorEnvelope
			if json.Unmarshal(w.Body.Bytes(), &env) != nil || env.Code == "" || env.Error == "" || strings.Contains(w.Body.String(), "not-public") {
				t.Fatalf("unsafe error %s", w.Body)
			}
		}
		return w.Body.String()
	}
	const selectQ = "SELECT id FROM sessions ORDER BY id"
	const updateQ = "UPDATE sessions SET status = 'archived' WHERE id = 'http-stop-1'"
	for _, body := range []string{
		`{"query":"SELECT id FROM sessions","QUERY":"not-public"}`, `{"query":"SELECT id FROM sessions","query":"SELECT * FROM hosts"}`,
		`{"query":"SELECT * FROM hosts","page_size":null}`, `{"query":"SELECT * FROM hosts","cursor":null}`, `{"query":"SELECT * FROM hosts","confirm":null}`,
		`{"query":"SELECT * FROM hosts","client_scope":"not-public"}`, `{"query":"SELECT * FROM hosts","local_only":true,"local_\u006fnly":false}`,
		`{"query":"SELECT * FROM hosts","confirm":"not-public","confirm":""}`, `{"query":"SELECT * FROM hosts","cursor":" "}`,
		`{"query":"SELECT id FROM sessions; UPDATE sessions SET status = 'archived' WHERE live = false;"}`,
		`{"query":"SELECT id FROM sessions WHERE title = '` + string([]byte{0xff}) + `'"}`,
	} {
		call("first", "query", body, 400)
	}
	call("first", "query?local_only=true", `{"query":"SELECT * FROM hosts"}`, 400)
	// Exactly at the wire limit the token reaches service validation (stale),
	// whereas an oversized token is rejected as malformed before dispatch.
	for _, field := range []string{"cursor", "confirm"} {
		query := selectQ
		if field == "confirm" {
			query = updateQ
		}
		for n, want := range map[int]int{service.MaxAXQLTokenBytes: 409, service.MaxAXQLTokenBytes + 1: 400} {
			call("first", "query", fmt.Sprintf(`{"query":%q,"%s":%q}`, query, field, strings.Repeat("a", n)), want)
		}
	}
	call("first", "query", `{"query":"SELECT * FROM hosts"}`+strings.Repeat(" ", int(maxAXQLRequestBodyBytes)), 413)
	for _, body := range []string{`null`, `{}`, `{"query":null}`, `{"query":"é","cursor":1}`, `{"query":"é","cursor":null}`, `{"query":"é","cursor":0,"cursor":2}`} {
		call("first", "query/complete", body, 400)
		call("first", "query/statements", body, 400)
	}
	for _, body := range []string{
		`{"Query":"x"}`, `{"query":1}`, `{"query":"x","query":"y"}`, `{"query":"x","Cursor":0}`,
		`{"query":"x","confirm":"not-public"}`, `{"query":"x","local_only":true}`, `{"query":"x"}{}`,
		`{"query":"\u0000"}`, `{"query":"` + string([]byte{0xff}) + `"}`,
	} {
		call("first", "query/statements", body, 400)
	}
	for _, cursor := range []string{"-1", "4", "1.5", `"1"`, "true", "{}", "[]", "1e100"} {
		call("first", "query/statements", `{"query":"a;b","cursor":`+cursor+`}`, 400)
	}
	call("first", "query/statements?cursor=1", `{"query":"a;b"}`, 400)
	call("first", "query/statements", `{"query":"x"}`+strings.Repeat(" ", int(srv.queryBodyLimit())), 413)
	limit := service.AXQLParseLimits().MaxQueryBytes
	call("first", "query/statements", `{"query":"`+strings.Repeat("é", limit/2)+`"}`, 200)
	long := call("first", "query/statements", `{"query":"`+strings.Repeat("é", limit/2+1)+`"}`, 400)
	if !strings.Contains(long, `"code":"axql_limit_exceeded"`) {
		t.Fatal(long)
	}
	many := strings.Repeat("x;", axql.MaxScriptStatements)
	call("first", "query/statements", `{"query":"`+many+`"}`, 200)
	for _, suffix := range []string{"", `,"cursor":0`} {
		raw := call("first", "query/statements", `{"query":"`+many+`x"`+suffix+`}`, 400)
		var env axqlErrorEnvelope
		if json.Unmarshal([]byte(raw), &env) != nil || env.Code != "axql_limit_exceeded" ||
			len(env.Diagnostics) != 1 || env.Diagnostics[0].Code != "ERR_TOO_MANY_STATEMENTS" || env.Diagnostics[0].Start != len(many) {
			t.Fatal(raw)
		}
	}
	const text = "SELECT 'é' AS x FROM ho"
	var comp axql.CompletionResult
	if err := json.Unmarshal([]byte(call("first", "query/complete", fmt.Sprintf(`{"query":%q,"cursor":%d}`, text, len(text)), 200)), &comp); err != nil || comp.Replace.Start != len(text)-2 || comp.Replace.End != len(text) || !slices.ContainsFunc(comp.Candidates, func(c axql.CompletionCandidate) bool { return c.Label == "hosts" }) {
		t.Fatalf("multibyte completion: %+v %v", comp, err)
	}
	for _, q := range []string{"UPDATE ", "UPDATE sessions SET ", "UPDATE sessions SET status = "} {
		if err := json.Unmarshal([]byte(call("viewer@example.com", "query/complete", fmt.Sprintf(`{"query":%q}`, q), 200)), &comp); err != nil || comp.Candidates == nil || len(comp.Candidates) != 0 {
			t.Fatalf("read-only completion: %+v %v", comp, err)
		}
	}
	for _, user := range []string{"viewer@example.com", "first"} {
		var schema struct {
			Entities  []axql.EntitySpec   `json:"entities"`
			Support   service.AXQLSupport `json:"support"`
			LocalOnly bool                `json:"local_only"`
		}
		if err := json.Unmarshal([]byte(call(user, "query/schema", "", 200)), &schema); err != nil || !schema.LocalOnly || len(schema.Entities) < 3 {
			t.Fatal(err, schema)
		}
		for _, e := range schema.Entities {
			ro := user != "first" || e.Name != "sessions" && e.Name != "locations"
			if e.ReadOnly != ro || slices.Contains(schema.Support.ReadOnlyEntities, e.Name) != ro {
				t.Fatalf("inconsistent access to %s", e.Name)
			}
			for _, f := range e.Fields {
				if ro && (f.Updatable || len(f.AllowedSet) > 0) {
					t.Fatalf("write advertised: %+v", f)
				}
			}
		}
	}
	request := func(user string, r service.AXQLRequest, want int) service.AXQLResponse {
		t.Helper()
		body, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		raw := call(user, "query", string(body), want)
		var resp service.AXQLResponse
		if want == 200 {
			if err := json.Unmarshal([]byte(raw), &resp); err != nil {
				t.Fatal(err)
			}
		}
		return resp
	}
	page := request("first", service.AXQLRequest{Query: selectQ, PageSize: 1}, 200)
	next := service.AXQLRequest{Query: selectQ, Cursor: page.NextCursor}
	request("other", next, 409)
	request("viewer@example.com", next, 409)
	if second := request("first", next, 200); second.Keys[0] == page.Keys[0] {
		t.Fatal("lost page position")
	}
	preview := request("first", service.AXQLRequest{Query: updateQ, LocalOnly: true}, 200)
	apply := service.AXQLRequest{Query: updateQ, LocalOnly: true, Confirm: preview.Confirm}
	request("other", apply, 409)
	request("viewer@example.com", apply, 403)
	changed := apply
	changed.Query += " "
	request("first", changed, 409)
	if _, err := srv.svc.AXQL(t.Context(), apply, true); err == nil || meta.Load("http-stop-1").Archived {
		t.Fatal("confirmation escaped its client scope")
	}
	if got := request("first", apply, 200); got.Applied != 1 || !meta.Load("http-stop-1").Archived {
		t.Fatal(got)
	}
	request("first", apply, 409)
}

// Exercise the actual package entry point against the Go wire contract without
// installing a package, launching a gateway or accessing a real peer.
func TestAXQLHTTPSDKLoopback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js unavailable")
	}
	srv, _, _ := newAXQLTestServer(t, false, nil)
	ts := httptest.NewServer(srv)
	defer ts.Close()
	cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", `
import assert from 'node:assert/strict';
import { createSessionClient, SessionError } from '@agentswitch/sdk';
if (Number(process.versions.node.split('.')[0]) < 22) process.exit(77);
const ax = createSessionClient({baseURL:process.argv[1],token:'test-axql-token-0123456789abcdef'});
const contract = await ax.contract();
assert.equal(contract.query.offset_unit,'utf8_bytes');
assert.equal(contract.query.statements,'POST /api/v1/query/statements');
assert.equal(contract.query.statements_per_request,1);
assert.equal(contract.query.supports_local_only,true);
const schema = await ax.querySchema();
assert.equal(schema.allow_write,true);
assert.equal(schema.like_syntax.standard_wildcards,true);
assert.ok(Array.isArray(schema.support.scopes) && schema.support.scopes.includes('batch:write'));
assert.deepEqual((await ax.hosts()).hosts,['local']);
assert.ok((await ax.locations()).locations.some(l => l.live));
const text = "SELECT 'é' AS x FROM ho";
const c = await ax.completeQuery(text,{cursor:Buffer.byteLength(text)});
assert.ok(c.candidates.some(c => c.label === 'hosts'));
assert.equal(c.replace.end,Buffer.byteLength(text));
const first = "SELECT 'é;界' AS label\nFROM hosts";
const second = "SELECT id FROM sessions";
const worksheet = first + "\n;\n-- ;\n" + second;
const bytes = new TextEncoder().encode(worksheet);
const slice = ({start,end}) => new TextDecoder().decode(bytes.subarray(start,end));
assert.deepEqual((await ax.queryStatements(worksheet)).statements.map(slice), [first,second]);
const cursor = Buffer.byteLength(first+"\n");
assert.deepEqual((await ax.queryStatements(worksheet,{cursor})).statements.map(slice), [first]);
assert.deepEqual(await ax.queryStatements("-- ;"), {statements:[]});
await assert.rejects(ax.queryStatements("x;".repeat(contract.query.max_script_statements+1)), {code:"axql_limit_exceeded"});
for (const entity of ['sessions','locations','hosts','session_locations','location_occupancy','host_summary','session_activity']) {
  const keys = [];
  const sessionKeys = [];
  for await (const p of ax.queryPages('SELECT * FROM '+entity+';', {localOnly:true,pageSize:1})) {
    assert.equal(p.entity,entity);
    if (p.rows.length === 0) {
      assert.equal(p.keys, undefined);
      assert.equal(p.session_keys, undefined);
    } else {
      assert.ok(Array.isArray(p.keys) && p.keys.length === p.rows.length);
      keys.push(...p.keys);
      if (['sessions','session_locations','session_activity'].includes(entity)) {
        assert.ok(Array.isArray(p.session_keys) && p.session_keys.length === p.rows.length);
        sessionKeys.push(...p.session_keys);
      } else {
        assert.equal(p.session_keys, undefined);
      }
    }
  }
  if (['sessions','locations','hosts','session_locations','location_occupancy','host_summary','session_activity'].includes(entity)) {
    assert.ok(keys.length > 0, entity + ' should return rows');
  }
  if (entity === 'sessions') assert.equal(keys.length, 3);
  if (entity === 'session_locations') assert.deepEqual(sessionKeys, ['http-live-1']);
  if (entity === 'session_activity') assert.equal(sessionKeys.length, 3);
}
for (const emptySQL of [
  "SELECT * FROM session_locations WHERE session_id = 'http-stop-1'",
  "SELECT * FROM messages",
]) {
  let pages = 0;
  for await (const p of ax.queryPages(emptySQL, {localOnly:true,pageSize:1})) {
    pages++;
    assert.equal(p.total, 0);
    assert.deepEqual(p.rows, []);
    assert.equal(p.keys, undefined);
    assert.equal(p.session_keys, undefined);
  }
  assert.equal(pages, 1);
}
for (const q of ['SELECT id,harness,activity,location FROM sessions WHERE live = true ORDER BY id LIMIT 20',
  "SELECT id,path,kind,session_count FROM locations WHERE live AND kind = 'concrete' ORDER BY path LIMIT 20",
  'SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC',
  'SELECT id,updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATE()-3 ORDER BY updated_timestamp LIMIT 10',
  'SELECT location_id, preferred_location_id FROM sessions WHERE live = true ORDER BY id',
  'SELECT s.id, l.path FROM sessions s LEFT JOIN locations l ON s.location_id = l.id ORDER BY s.id']) {
  const r = await ax.query(q);
  assert.equal(r.kind,'select');
}
const active = await ax.query(
  'WITH active AS (SELECT harness FROM sessions WHERE live) SELECT harness, COUNT(*) AS n FROM active GROUP BY harness ORDER BY n DESC, harness',
  {localOnly:true,pageSize:50});
assert.deepEqual(active.rows, [['claude',1]]);
assert.equal(active.entity, 'query');
assert.equal(active.session_keys, undefined);
const repeated = await ax.query("SELECT 'not-an-owner' AS id, 42 AS id, NULL AS empty", {localOnly:true});
assert.deepEqual(repeated.columns, ['id','id','empty']);
assert.deepEqual(repeated.rows, [['not-an-owner',42,null]]);
assert.equal(repeated.session_keys, undefined);
const history = await ax.query('WITH history AS (SELECT id FROM session_activity) SELECT COUNT(*) AS n FROM history');
assert.deepEqual(history.rows, [[3]]);
assert.equal(history.session_keys, undefined);
const agg = await ax.query('SELECT harness, COUNT(*) AS n, AVG(in_tokens) AS avg_in FROM sessions GROUP BY harness ORDER BY harness', {localOnly:true});
assert.equal(agg.aggregated, true);
assert.equal(agg.session_keys, undefined);
assert.deepEqual(agg.column_types, ['string', 'int', 'float']);
await assert.rejects(ax.query('SELECT unknown_column FROM hosts'), e => e instanceof SessionError && e.httpStatus===400 && e.diagnostics[0].start===7);
await assert.rejects(ax.query('SELECT * FROM hosts; SELECT * FROM sessions'), {code:'axql_invalid'});
const mq = "UPDATE sessions SET name = 'SDK Meta', group = 'sdk-grp' WHERE id = 'http-stop-2'";
const mReview = await ax.query(mq,{localOnly:true});
assert.equal(mReview.action,'metadata'); assert.equal(mReview.applied,0); assert.equal(mReview.requires_confirm,true);
const mApplied = await ax.confirmQuery(mReview);
assert.equal(mApplied.applied,1);
await assert.rejects(ax.confirmQuery(mReview),{code:'invalid_input'});
const mNoop = await ax.query(mq,{localOnly:true});
assert.equal(mNoop.total,1); assert.equal(mNoop.unchanged,1); assert.equal(mNoop.requires_confirm,undefined);
const q = "UPDATE sessions SET status = 'archived' WHERE id = 'http-stop-1' AND live = false AND archived = false";
const review = await ax.query(q,{localOnly:true});
assert.equal(review.applied,0); assert.equal(review.requires_confirm,true);
assert.equal((await ax.confirmQuery(review)).applied,1);
await assert.rejects(ax.confirmQuery(review),{code:'invalid_input'});
assert.equal((await ax.query(q,{localOnly:true})).total,0);
const sql = "WITH sample AS (SELECT id, CASE WHEN live THEN harness WHEN id = 'http-stop-1' THEN in_tokens END AS value FROM sessions) " +
  "SELECT id, value FROM sample UNION ALL SELECT 'z', json_extract('[3.5]', '$[0]') UNION ALL SELECT 'z', 3.5 ORDER BY id";
const mixed = [], mixedKeys = new Set();
for await (const p of ax.queryPages(sql, {localOnly:true,pageSize:1})) {
  assert.equal(p.entity, 'query');
  assert.equal(p.session_keys, undefined);
  assert.deepEqual(p.columns, ['id','value']);
  assert.equal(p.column_types[1], 'unknown');
  assert.equal(p.rows.length, 1);
  mixed.push(...p.rows);
  mixedKeys.add(p.keys[0]);
}
assert.deepEqual(mixed, [['http-live-1','claude'],['http-stop-1',400],['http-stop-2',null],['z',3.5],['z',3.5]]);
assert.equal(mixedKeys.size, mixed.length);
`, ts.URL)
	cmd.Dir = "ui/js"
	if output, err := cmd.CombinedOutput(); err != nil {
		if cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 77 {
			t.Skip("requires Node.js 22+")
		}
		t.Errorf("SDK: %v\n%s", err, output)
	}
	if !meta.Load("http-stop-1").Archived || meta.Load("http-stop-2").Archived {
		t.Fatal("unexpected confirmed set")
	}
	example, err := os.Open("../../examples/query-inventory.mjs")
	if err != nil {
		t.Fatal(err)
	}
	defer example.Close()
	cmd = exec.CommandContext(t.Context(), node, "--input-type=module", "-")
	cmd.Dir = "ui/js"
	cmd.Stdin = example
	cmd.Env = []string{"AX_URL=" + ts.URL, "AX_TOKEN=test-axql-token-0123456789abcdef"}
	output, err := cmd.CombinedOutput()
	var counts struct{ Hosts, Locations, Live, Matched int }
	if err != nil || json.Unmarshal(output, &counts) != nil || counts.Hosts != 1 || counts.Locations < 1 || counts.Live != 1 || counts.Matched != 1 {
		t.Fatalf("inventory example: %v %s", err, output)
	}
}

// Also runs verbatim outside the checkout beside an installed tarball.
import assert from "node:assert/strict";
import { createServer } from "node:http";
import { once } from "node:events";
import test from "node:test";
import { createSessionClient, preferredTarget, sessionProject, SessionError } from "@agentswitch/sdk";

const baseURL = "https://ax.test:7443", token = "test-bearer";
const local = { host: "local", id: "saved" }, peer = { host: "dev+one", id: local.id };
const live = { id: local.id, key: local.id, host: "", managed: true, state: "live", run_id: "generation",
  capabilities: { send: true, run_input: true } };
const requestID = "ef78d53a-e18a-4458-a777-a9111f4fd863";
const client = fetch => createSessionClient({ baseURL, token, fetch });
const stream = source => new Response(new ReadableStream(source), { headers: { "Content-Type": "text/event-stream; charset=utf-8" } });
const bytes = new TextEncoder();

test("SDK requires an origin, credentials and unambiguous Session addresses before I/O", async () => {
  let calls = 0;
  const fetch = () => { calls++; };
  for (const origin of [undefined, "", "//wrong", "file:///tmp", "https://user:pass@ax.test", baseURL + "/api/v1",
    baseURL + "/..", baseURL + "?token=x", baseURL + "#redirect", baseURL + "\\@wrong"]) {
    assert.throws(() => createSessionClient({ baseURL: origin, token, fetch }), { code: "invalid_config" });
  }
  for (const secret of [undefined, "", "a b", "key\r\nX: bad"]) {
    assert.throws(() => createSessionClient({ baseURL, token: secret, fetch }), { code: "invalid_config" });
  }
  const ax = client(fetch);
  for (const s of [{ id: "saved" }, { ...local, key: "peer/saved" }, ...["", "..", "dev/saved", "../secret", "\\bad", "%2", "proc-123", "pane-123", "\ud800"].map(id => ({ ...local, id })),
    ...["", " local", "LOCAL", "one/two", "bad\r", "-peer"].map(host => ({ ...peer, host }))]) {
    await assert.rejects(ax.inspect(s), { code: "invalid_address" });
  }
  for (const limit of [0, 501, 1.5]) {
    await assert.rejects(ax.recent(local, { limit }), { code: "invalid_input" });
    await assert.rejects(ax.turns(local, { limit }), { code: "invalid_input" });
  }
  for (const after of [null, "", false]) await assert.rejects(ax.turns(local, { after }), { code: "invalid_input" });
  assert.equal(calls, 0);
});

test("SDK never follows even same-origin redirects with a bearer or a submitted body", async t => {
  const seen = [];
  const server = createServer((req, res) => {
    seen.push([req.url, req.headers.authorization]);
    if (req.url.includes("/inspect?")) res.end(JSON.stringify(live));
    else if (req.url === "/leak") res.end("{}");
    else res.writeHead(307, { Location: "/leak" }).end();
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => { server.close(); server.closeAllConnections(); });
  const ax = createSessionClient({ baseURL: `http://127.0.0.1:${server.address().port}/`, token });
  await assert.rejects(ax.contract(), { code: "network_error" });
  await assert.rejects(ax.events(local).next(), { code: "network_error" });
  const inspection = await ax.inspect(local);
  await assert.rejects(ax.send(local, "once", { inspection, requestID }), { code: "network_error", delivery: "unknown", requestID });
  assert.deepEqual(seen, ["contract", ...["events", "inspect", "send"].map(op => `sessions/saved/${op}?host=local`)]
    .map(path => [`/api/v1/${path}`, `Bearer ${token}`]));
});

test("SDK reads authenticated v1 wire objects, preserving peer scope, opaque page cursors and recent tails", async () => {
  const key = `${peer.host}/${peer.id}`;
  const info = { ...live, host: peer.host, key };
  const page = { session_id: key, turns: [{ Role: "user", Text: "one" }], cursor: "next+/=?&", more: true };
  const tail = { id: key, turns: [{ Role: "screen", Text: "screen" }] };
  const paths = [], signal = new AbortController().signal;
  let response;
  const ax = client(async (url, init) => {
    const u = new URL(url);
    assert.equal(u.origin, baseURL);
    assert.equal(init.headers.Authorization, `Bearer ${token}`);
    assert.equal(init.credentials, "omit");
    assert.equal(init.redirect, "error");
    assert.equal(init.signal, signal);
    paths.push(u.pathname + u.search);
    return Response.json(response);
  });
  response = { version: 1, future: true };
  assert.deepEqual(await ax.contract({ signal }), response);
  response = { sessions: [info] };
  assert.deepEqual(await ax.sessions({ signal }), response);
  response = info;
  assert.deepEqual(await ax.inspect(peer, { signal }), info);
  response = tail;
  assert.deepEqual(await ax.recent(peer, { signal, limit: 20 }), tail);
  response = page;
  assert.deepEqual(await ax.turns(peer, { signal }), page);
  response = { ...page, turns: [], more: false };
  assert.deepEqual(await ax.turns(peer, { after: page.cursor, limit: 500, signal }), response);
  assert.deepEqual(paths, ["/api/v1/contract", "/api/v1/sessions?archived=0", ...[
    "inspect?", "turns?limit=20&tools=summary&", "turns?limit=100&after=0&", "turns?limit=500&after=next%2B%2F%3D%3F%26&",
  ].map(path => `/api/v1/sessions/saved/${path}host=dev%2Bone`)]);
});

test("SDK inventories, schema and UTF-8 completion use authenticated public routes", async () => {
  const signal = new AbortController().signal;
  const queries = [], ax = client(async (url, init) => {
    assert.equal(init.signal, signal);
    assert.equal(init.headers.Authorization, `Bearer ${token}`);
    assert.equal(init.redirect, "error");
    assert.equal(init.credentials, "omit");
    assert.equal(init.cache, "no-store");
    const path = new URL(url).pathname;
    queries.push([init.method, path, init.body && JSON.parse(init.body)]);
    if (path.endsWith("/hosts")) return Response.json({ hosts: ["local"], connections: [] });
    if (path.endsWith("/locations")) return Response.json({ mux: "none", locations: null });
    if (path.endsWith("/schema")) return Response.json({ entities: [], functions: [], limits: {}, support: { enabled: true, allow_write: false }, read_only: true, allow_write: false });
    return Response.json({ context: "from_entity", replace: { start: cursor - 2, end: cursor }, candidates: [{ label: "hosts", insert_text: "hosts", kind: "entity" }] });
  });
  const query = "SELECT 'é界' FROM ho", cursor = bytes.encode(query).length;
  assert.deepEqual((await ax.hosts({ signal })).hosts, ["local"]);
  assert.equal((await ax.locations({ signal })).locations, null);
  assert.equal((await ax.querySchema({ signal })).read_only, true);
  const completion = await ax.completeQuery(query, { cursor, signal });
  assert.equal(completion.replace.end, cursor);
  await ax.completeQuery(query, { signal });
  for (const n of [-1, 9, cursor + 1, null, "3", 1.1]) {
    await assert.rejects(ax.completeQuery(query, { cursor: n }), { code: "invalid_input" });
  }
  assert.deepEqual(queries, [
    ["GET", "/api/v1/hosts", undefined], ["GET", "/api/v1/locations", undefined],
    ["GET", "/api/v1/query/schema", undefined],
    ["POST", "/api/v1/query/complete", { query, cursor }], ["POST", "/api/v1/query/complete", { query }],
  ]);
  const bad = client(async () => Response.json({ replace: { start: 9, end: 9 }, context: "x", candidates: [] }));
  await assert.rejects(bad.completeQuery(query), { code: "invalid_response" });
  await assert.rejects(bad.hosts(), { code: "invalid_response" });
  await assert.rejects(bad.locations(), { code: "invalid_response" });
  await assert.rejects(bad.querySchema(), { code: "invalid_response" });

  // querySchema validates optional support.scopes as an array of non-empty strings.
  const scopedSchema = {
    entities: [], functions: [], limits: {},
    support: { enabled: true, allow_write: true, scopes: ["read", "metadata:write", "batch:write"] },
    read_only: false, allow_write: true,
  };
  const okScoped = await client(async () => Response.json(scopedSchema)).querySchema();
  assert.deepEqual(okScoped.support.scopes, ["read", "metadata:write", "batch:write"]);
  for (const badScopes of ["read", null, [""], [123], { read: true }]) {
    const badClient = client(async () => Response.json({
      ...scopedSchema,
      support: { ...scopedSchema.support, scopes: badScopes },
    }));
    await assert.rejects(badClient.querySchema(), { code: "invalid_response" });
  }
});

test("SDK queryStatements preserves the supplied selection, byte cursor and cancellation", async () => {
  const query = "é; 界", signal = new AbortController().signal;
  const first = { start: 0, end: 2 }, second = { start: 4, end: 7 };
  const calls = [], ax = client(async (url, init) => {
    assert.equal(url, baseURL + "/api/v1/query/statements");
    assert.equal(init.method, "POST");
    assert.equal(init.signal, signal);
    assert.equal(init.headers.Authorization, `Bearer ${token}`);
    assert.equal(init.cache, "no-store");
    const body = JSON.parse(init.body);
    calls.push(body);
    if (!body.query) return Response.json({ statements: [] });
    return Response.json({ statements: body.cursor === undefined ? [first, second] : [body.cursor === 0 ? first : second] });
  });
  assert.deepEqual(await ax.queryStatements(query, { signal }), { statements: [first, second] });
  assert.deepEqual(await ax.queryStatements(query, { cursor: 0, signal }), { statements: [first] });
  assert.deepEqual(await ax.queryStatements(query, { cursor: 7, signal }), { statements: [second] });
  assert.deepEqual(await ax.queryStatements("", { signal }), { statements: [] });
  await assert.rejects(ax.queryStatements(query, { signal: AbortSignal.abort() }), { code: "aborted" });
  for (const cursor of [-1, 1, 5, 8, 2.5, NaN, undefined, null, false, "0"]) {
    await assert.rejects(ax.queryStatements(query, { cursor, signal }), { code: "invalid_input" });
  }
  for (const options of [null, 0, [], { Cursor: 0 }, { confirm: "token" }, { localOnly: true }]) {
    await assert.rejects(ax.queryStatements(query, options), { code: "invalid_input" });
  }
  for (const text of [null, 1, "\0", "\ud800"]) {
    await assert.rejects(ax.queryStatements(text), { code: "invalid_input" });
  }
  assert.deepEqual(calls, [{ query }, { query, cursor: 0 }, { query, cursor: 7 }, { query: "" }]);
});

test("SDK queryStatements rejects invalid ranges and preserves AXQL errors", async () => {
  const query = "é; 界", first = { start: 0, end: 2 }, second = { start: 4, end: 7 };
  for (const statements of [null, {}, [null], [{}], [{ start: "0", end: 2 }], [{ start: -1, end: 2 }],
    [{ start: 1, end: 2 }], [{ start: 0, end: 5 }], [{ start: 0, end: 8 }], [{ start: 2, end: 2 }],
    [{ start: 4, end: 2 }], [second, first], [first, first]]) {
    const ax = client(async () => Response.json({ statements }));
    await assert.rejects(ax.queryStatements(query), { code: "invalid_response" });
  }
  const both = client(async () => Response.json({ statements: [first, second] }));
  await assert.rejects(both.queryStatements(query, { cursor: 0 }), { code: "invalid_response" });
  const error = { code: "axql_limit_exceeded", diagnostics: [{ code: "ERR_TOO_MANY_STATEMENTS", start: 4, end: 7 }] };
  const failed = client(async () => Response.json(error, { status: 400 }));
  await assert.rejects(failed.queryStatements(query), { httpStatus: 400, ...error });
});

const queryPage = { kind: "select", entity: "sessions", columns: ["name"], column_types: ["string"], rows: [["one"]],
  keys: ["first"], session_keys: ["first"], total: 2, page_size: 1, applied: 0, snapshot_at: "2026-01-01T00:00:00Z", has_more: true, next_cursor: "opaque+1" };

test("message and session_activity queries pin default reads to local history and require Session keys", async () => {
  for (const [entity, sql, col] of [
    ["messages", "SELECT content FROM messages", "content"],
    ["session_activity", "SELECT last_user_message FROM session_activity", "last_user_message"],
  ]) {
    const page = { ...queryPage, entity, columns: [col], keys: [`${entity}:1`], session_keys: ["one"] };
    const ax = client(async () => Response.json(page));
    assert.deepEqual((await ax.query(sql)).session_keys, ["one"]);
    page.session_keys = ["peer/one"];
    await assert.rejects(ax.query(sql), { code: "invalid_response" });
    page.host = "peer";
    await assert.rejects(ax.query(sql), { code: "invalid_response" });
    assert.deepEqual((await ax.query(sql, { host: "peer" })).session_keys, ["peer/one"]);
    for (const keys of [undefined, [], [""], ["one", "two"], ["one"], ["elsewhere/one"], ["peer/../two"], ["peer/a/b"]]) {
      page.session_keys = keys;
      await assert.rejects(ax.query(sql, { host: "peer" }), { code: "invalid_response" });
    }
  }
});

test("SDK relational contract validates session_keys, joins, local-vs-peer scope, aggregates, float AVG and non-session views", async () => {
  const base = { kind: "select", applied: 0, page_size: 10, snapshot_at: "2026-01-01T00:00:00Z", has_more: false };

  // 1. Non-aggregated session-rooted joins carry composite unique keys and repeating owning session_keys across local + peers.
  for (const entity of ["sessions", "session_locations"]) {
    const owner = entity === "sessions" ? "id" : "session_id";
    const joinPage = {
      ...base,
      entity,
      columns: [owner, "location_id"],
      column_types: ["string", "string"],
      rows: [["one", "loc:a"], ["one", "loc:b"], ["east/two", "loc:c"]],
      keys: ["row:one:a", "row:one:b", "row:east/two:c"],
      session_keys: ["one", "one", "east/two"],
      total: 3,
    };
    const gwAx = client(async () => Response.json(joinPage));
    const got = await gwAx.query(`SELECT ${owner}, location_id FROM ${entity}`);
    assert.deepEqual(got.session_keys, ["one", "one", "east/two"]);
    // Local-only / host:"local" rejects peer-prefixed session_keys.
    for (const localOpts of [{ localOnly: true }, { host: "local" }]) {
      await assert.rejects(gwAx.query(`SELECT ${owner}, location_id FROM ${entity}`, localOpts), { code: "invalid_response" });
    }
    // Gateway-wide rejects invalid/local-prefixed/malformed/missing session_keys.
    for (const badKeys of [undefined, ["one", "one"], ["one", "local/two", "east/two"], ["one", "LOCAL/two", "east/two"],
      ["one", "east/a/b", "east/two"], ["one", "east/../x", "east/two"], ["one", "", "east/two"]]) {
      await assert.rejects(client(async () => Response.json({ ...joinPage, session_keys: badKeys })).query(`SELECT ${owner}, location_id FROM ${entity}`),
        { code: "invalid_response" });
    }
    // Explicit peer host pins host and requires <peer>/ prefix on every session_key.
    const peerPage = { ...joinPage, host: "east", rows: [["east/two", "loc:c"]], keys: ["row:east/two:c"], session_keys: ["east/two"], total: 1 };
    assert.deepEqual((await client(async () => Response.json(peerPage)).query(`SELECT ${owner}, location_id FROM ${entity}`, { host: "east" })).session_keys, ["east/two"]);
    await assert.rejects(client(async () => Response.json({ ...peerPage, session_keys: ["one"] })).query(`SELECT ${owner}, location_id FROM ${entity}`, { host: "east" }),
      { code: "invalid_response" });
    // Empty non-aggregated result (e.g. detached session_locations) may omit keys and session_keys.
    const emptyPage = { ...joinPage, rows: [], keys: undefined, session_keys: undefined, total: 0 };
    const emptyAx = client(async () => Response.json(emptyPage));
    const emptySingle = await emptyAx.query(`SELECT ${owner}, location_id FROM ${entity}`, { localOnly: true });
    assert.deepEqual(emptySingle.rows, []);
    assert.equal(emptySingle.keys, undefined);
    assert.equal(emptySingle.session_keys, undefined);
    let emptyPages = 0;
    for await (const p of emptyAx.queryPages(`SELECT ${owner}, location_id FROM ${entity}`, { localOnly: true, pageSize: 1 })) {
      emptyPages++;
      assert.deepEqual(p.rows, []);
      assert.equal(p.keys, undefined);
      assert.equal(p.session_keys, undefined);
    }
    assert.equal(emptyPages, 1);
  }

  // 2. Non-session left sources (hosts, locations, location_occupancy, host_summary) omit session_keys and reject speculative owners.
  for (const entity of ["hosts", "locations", "location_occupancy", "host_summary"]) {
    const viewPage = {
      ...base, entity, columns: ["id", "count"], column_types: ["string", "int"],
      rows: [["k1", 2]], keys: ["k1"], total: 1,
    };
    const got = await client(async () => Response.json(viewPage)).query(`SELECT * FROM ${entity}`, { localOnly: true });
    assert.equal(got.session_keys, undefined);
    for (const bad of [[], ["one"]]) {
      await assert.rejects(client(async () => Response.json({ ...viewPage, session_keys: bad })).query(`SELECT * FROM ${entity}`, { localOnly: true }),
        { code: "invalid_response" });
    }
  }

  // 3. Aggregated queries set aggregated:true, support float AVG + NULL, omit session_keys, and pin aggregated across pages.
  const aggPage1 = {
    ...base, entity: "sessions", aggregated: true,
    columns: ["harness", "n", "avg_in"], column_types: ["string", "int", "float"],
    rows: [["claude", 3, 450.5]], keys: ["agg:claude"], total: 2, page_size: 1, has_more: true, next_cursor: "agg-next",
  };
  const aggPage2 = {
    ...aggPage1, rows: [["codex", 1, null]], keys: ["agg:codex"], has_more: false, next_cursor: undefined,
  };
  const aggAx = client(async (_url, init) => Response.json(JSON.parse(init.body).cursor ? aggPage2 : aggPage1));
  const aggRows = [];
  for await (const p of aggAx.queryPages("SELECT harness, COUNT(*), AVG(in_tokens) FROM sessions GROUP BY harness", { localOnly: true, pageSize: 1 })) {
    assert.equal(p.aggregated, true);
    assert.equal(p.session_keys, undefined);
    aggRows.push(...p.rows);
  }
  assert.deepEqual(aggRows, [["claude", 3, 450.5], ["codex", 1, null]]);

  // Reject speculative session_keys, invalid aggregated type, bad scalar/float/int cells, response host:"local", or aggregated drift across pages.
  for (const bad of [
    { ...aggPage2, session_keys: ["one"] },
    { ...aggPage2, session_keys: [] },
    { ...aggPage2, aggregated: "true" },
    { ...aggPage2, aggregated: null },
    { ...aggPage2, rows: [["codex", 1.5, 10]] },
    { ...aggPage2, rows: [["codex", 1, "10.5"]] },
    { ...aggPage2, host: "local" },
    { ...aggPage2, host: "LOCAL" },
    { ...aggPage2, total: 2 }, // page 1 with has_more:false and rows.length (1) < total (2)
    { ...aggPage1, total: 1 }, // has_more:true when rows.length === total
    { ...aggPage2, action: "archive" },
    { ...aggPage2, preview: "bad" },
    { ...aggPage2, destination: "work" },
    { ...aggPage2, rows: [["a", 1, 1.0], ["b", 2, 2.0]], keys: ["dup", "dup"], total: 2 },
  ]) {
    await assert.rejects(client(async () => Response.json(bad)).query("SELECT harness, COUNT(*), AVG(in_tokens) FROM sessions GROUP BY harness"),
      { code: "invalid_response" });
  }
  // Aggregated flag drift or duplicate keys across pages in queryPages rejected.
  const aggDriftAx = client(async (_url, init) => Response.json(JSON.parse(init.body).cursor
    ? { ...aggPage2, aggregated: undefined, session_keys: ["one"] } : aggPage1));
  const aggDriftIt = aggDriftAx.queryPages("SELECT harness, COUNT(*), AVG(in_tokens) FROM sessions GROUP BY harness", { localOnly: true });
  await aggDriftIt.next();
  await assert.rejects(aggDriftIt.next(), { code: "invalid_response" });

  const dupKeyAx = client(async (_url, init) => Response.json(JSON.parse(init.body).cursor
    ? { ...aggPage2, keys: ["agg:claude"] } : aggPage1));
  const dupKeyIt = dupKeyAx.queryPages("SELECT harness, COUNT(*), AVG(in_tokens) FROM sessions GROUP BY harness", { localOnly: true });
  await dupKeyIt.next();
  await assert.rejects(dupKeyIt.next(), { code: "invalid_response" });
});

test("SDK rejects unsafe SQLite integers in typed and mixed results before exposing a page", async () => {
  const sql = "SELECT 9007199254740993 AS n UNION ALL SELECT 'x'";
  // Supply actual wire digits, not a number rounded by the test's JS parser.
  const result = (type, digits) => {
    const page = { ...queryPage, entity: "query", session_keys: undefined, columns: ["n"], column_types: [type],
      rows: [["number"], [type === "unknown" ? "x" : null]], keys: ["row:" + "a".repeat(32), "row:" + "b".repeat(32)],
      page_size: 2, has_more: false, next_cursor: undefined };
    return client(async () => new Response(JSON.stringify(page).replace('"number"', digits)));
  };
  for (const type of ["unknown", "int"]) {
    for (const digits of ["9007199254740992", "9007199254740993", "-9007199254740993", "9223372036854775807", "-9223372036854775808"]) {
      const ax = result(type, digits);
      await assert.rejects(ax.query(sql), { code: "invalid_response" });
      await assert.rejects(ax.queryPages(sql).next(), { code: "invalid_response" });
    }
    for (const n of [Number.MIN_SAFE_INTEGER, Number.MAX_SAFE_INTEGER]) {
      assert.equal((await result(type, String(n)).query(sql)).rows[0][0], n);
    }
  }
  assert.deepEqual((await result("unknown", "3.5").query(sql)).rows, [[3.5], ["x"]]);
  assert.equal((await result("float", "1e30").query(sql)).rows[0][0], 1e30);
});

test("SDK keeps duplicate SQL labels positional but rejects forged or ambiguous row keys", async () => {
  const sql = "WITH inventory AS (SELECT id FROM sessions) SELECT id AS key, length(id) AS key FROM inventory";
  const keys = ["row:" + "a".repeat(32), "row:" + "b".repeat(32)];
  const projection = {
    ...queryPage, entity: "query", session_keys: undefined, columns: ["key", "key"],
    column_types: ["string", "unknown"], rows: [["one", 3], ["two", 3]], keys,
    page_size: 2, has_more: false, next_cursor: undefined,
  };
  const east = client(async () => Response.json({ ...projection, host: "east" }));
  const page = await east.query(sql, { host: "east" });
  assert.deepEqual(page.columns, ["key", "key"]);
  assert.deepEqual(page.rows, projection.rows);
  assert.equal(page.session_keys, undefined);
  for (const patch of [
    { session_keys: ["one", "two"] }, { session_keys: [] }, { entity: "panes" },
    { keys: [keys[0], keys[0]] }, { keys: ["east/one", "east/two"] }, { keys: ["one", "two"] },
    { aggregated: true }, { keys: ["row:short", keys[1]] },
    { column_types: ["string", "object"] }, { column_types: ["string", "constructor"] },
    { rows: [["one", []], ["two", 3]] }, { rows: [["one", { id: "one" }], ["two", 3]] },
    { host: "east" }, { requires_confirm: true, confirm: "forged" },
  ]) {
    const ax = client(async () => Response.json({ ...projection, ...patch }));
    await assert.rejects(ax.query(sql), { code: "invalid_response" });
    await assert.rejects(ax.queryPages(sql).next(), { code: "invalid_response" });
  }
});

test("SDK query paging pins scope, snapshot and offsets and stops on cancellation or a bad page", async () => {
  const q = "SELECT name FROM sessions ORDER BY id;";
  const bodies = [];
  const second = { ...queryPage, rows: [[null]], keys: ["second"], session_keys: ["second"], has_more: false, next_cursor: undefined };
  let next = second;
  const ax = client(async (url, init) => {
    assert.equal(url, `${baseURL}/api/v1/query`);
    const body = JSON.parse(init.body);
    bodies.push(body);
    return Response.json(body.cursor ? next : queryPage);
  });
  const options = { localOnly: true, pageSize: 1 };
  const pages = ax.queryPages(q, options);
  assert.deepEqual((await pages.next()).value.keys, ["first"]);
  options.localOnly = false;
  assert.deepEqual((await pages.next()).value.rows, [[null]]);
  assert.ok((await pages.next()).done);
  assert.deepEqual(bodies, [{ query: q, local_only: true, page_size: 1 }, { query: q, local_only: true, page_size: 1, cursor: "opaque+1" }]);
  for (const patch of [{ snapshot_at: "2026-01-02T00:00:00Z" }, { entity: "hosts" }, { columns: ["id"] },
    { rows: [] }, { total: 3 }, { page_size: 2 }, { keys: [] }, { has_more: true }, { has_more: true, next_cursor: queryPage.next_cursor }]) {
    next = { ...second, ...patch };
    const it = ax.queryPages(q);
    await it.next();
    await assert.rejects(it.next(), { code: "invalid_response" });
  }
  const control = new AbortController();
  const it = ax.queryPages(q, { signal: control.signal });
  await it.next();
  control.abort();
  const before = bodies.length;
  await assert.rejects(it.next(), { code: "aborted" });
  for (const opts of [{ local_only: true }, { localOnly: "true" }, { localOnly: null }, { cursor: "" }, { cursor: 1 },
    { pageSize: 0 }, { pageSize: -1 }, { confirm: "token" }, { peer: "other" }, { host: "east", localOnly: true }]) {
    await assert.rejects(ax.query(q, opts), { code: "invalid_input" });
  }
  await assert.rejects(ax.queryPages(q, { cursor: "partial" }).next(), { code: "invalid_input" });
  assert.equal(bodies.length, before);
});

test("SDK query errors preserve diagnostics and partial outcomes without returning raw payloads", async () => {
  const diagnostics = [{ kind: "semantic", code: "ERR_FIELD", start: 7, end: 11, message: "unknown field" }];
  const cases = [[400, { code: "axql_invalid", diagnostics }], [409, { code: "axql_partial", failed: ["id"], applied: 0 }],
    [409, { code: "axql_mutation_rejected", rejected: ["id"] }], [409, { code: "axql_stale_cursor" }],
    [403, { code: "axql_read_only" }], [401, { code: "unauthorized" }]];
  for (const [status, fields] of cases) {
    let count = 0;
    const ax = client(async () => {
      count++;
      return Response.json({ ...fields, error: "query failed", unrelated: token }, { status });
    });
    await assert.rejects(ax.query("SELECT id FROM sessions"), err => {
      assert.ok(err instanceof SessionError);
      assert.equal(err.httpStatus, status);
      for (const [name, value] of Object.entries(fields)) assert.deepEqual(err[name], value);
      assert.ok(!JSON.stringify(err).includes(token));
      return true;
    });
    assert.equal(count, 1);
  }
});

test("SDK only confirms a reviewed original preview once, including on uncertain delivery", async () => {
  const query = "UPDATE sessions SET status = 'archived' WHERE id = 'first'";
  const preview = { kind: "update", entity: "sessions", action: "archive", requested_status: "archived", columns: ["id", "action"],
    column_types: ["string", "string"], rows: [["first", "archive"]], keys: ["first"], total: 1, applied: 0, requires_confirm: true,
    confirm: "review-token", snapshot_at: queryPage.snapshot_at, expires_at: "2026-01-01T00:02:00Z" };
  const receipt = { ...preview, rows: [["first", "archived"]], applied: 1, requires_confirm: undefined, confirm: undefined, expires_at: undefined };
  for (const outcome of ["ok", "lost", "bad", "partial"]) {
    const requests = [];
    const ax = client(async (_url, init) => {
      const body = JSON.parse(init.body);
      requests.push(body);
      if (!body.confirm) return Response.json(preview);
      if (outcome === "lost") throw new Error("connection lost");
      if (outcome === "bad") return Response.json({ ...receipt, keys: ["other"] });
      if (outcome === "partial") return Response.json({ code: "axql_partial", applied: 0, failed: ["first"] }, { status: 409 });
      return Response.json(receipt);
    });
    const review = await ax.query(query, { localOnly: true });
    assert.throws(() => { review.rows[0][0] = "other"; }, TypeError);
    await assert.rejects(ax.confirmQuery({ ...review }), { code: "invalid_input" });
    await assert.rejects(client(() => {}).confirmQuery(review), { code: "invalid_input" });
    await assert.rejects(ax.confirmQuery(review, { localOnly: false }), { code: "invalid_input" });
    const pending = ax.confirmQuery(review);
    if (outcome === "ok") assert.equal((await pending).applied, 1);
    else await assert.rejects(pending, { code: { lost: "network_error", bad: "invalid_response", partial: "axql_partial" }[outcome] });
    await assert.rejects(ax.confirmQuery(review), { code: "invalid_input" });
    assert.deepEqual(requests, [{ query, local_only: true }, { query, local_only: true, confirm: preview.confirm }]);
  }
});

test("AXQL creation gets a new parent ID; placement pins it, ordered keys and no-op count", async () => {
  const dest = { destination: "review", destination_mux: "tmux", destination_instance: "inst:a",
    snapshot_at: queryPage.snapshot_at, columns: ["action"], column_types: ["string"], applied: 0,
    requires_confirm: true, confirm: "review-token", expires_at: "2026-01-01T00:02:00Z" };
  const create = { ...dest, kind: "create", entity: "locations", action: "create", total: 1,
    keys: ["tmux::review"], rows: [["create"]] };
  const place = { ...dest, kind: "update", entity: "sessions", action: "place", destination_parent_id: "$2",
    total: 2, already_placed: 1, keys: ["a", "b"], rows: [["resume"], ["already_placed"]] };
  for (const preview of [create, place]) {
    const sql = preview === create ? "CREATE LOCATION 'review'" :
      "UPDATE sessions SET location = 'review' ORDER BY created_timestamp LIMIT 2";
    const receipt = { ...preview, destination_parent_id: "$2", applied: 1, confirm: undefined, requires_confirm: undefined, expires_at: undefined };
    for (const change of [null, { destination_instance: "inst:b" }, { destination_parent_id: undefined },
      { expires_at: preview.expires_at }, { columns: ["other"] }, { column_types: ["int"] },
      ...(preview === place ? [{ destination_parent_id: "$3" }, { keys: ["b", "a"] }, { already_placed: 0, applied: 2 }] : [])]) {
      const ax = client(async (_, init) => Response.json(JSON.parse(init.body).confirm ? { ...receipt, ...change } : preview));
      const review = await ax.query(sql, { localOnly: true });
      if (change) await assert.rejects(ax.confirmQuery(review), { code: "invalid_response" });
      else assert.equal((await ax.confirmQuery(review)).destination_parent_id, "$2");
      await assert.rejects(ax.confirmQuery(review), { code: "invalid_input" });
    }
  }
});

test("AXQL DELETE accepts only reviewed local records and matching single-use receipts", async () => {
  for (const [entity, key, status] of [["sessions", "saved", "stopped"], ["locations", "loc:" + "a".repeat(32), "closed"]]) {
    const query = `DELETE FROM ${entity} WHERE id = '${key}'`;
    const preview = { kind: "delete", entity, action: "delete", columns: ["id", "status", "action", "description"],
      column_types: Array(4).fill("string"), rows: [[key, status, "delete", "fixture"]], keys: [key], total: 1, applied: 0,
      requires_confirm: true, confirm: "review-token", snapshot_at: queryPage.snapshot_at, expires_at: "2026-01-01T00:02:00Z" };
    for (const change of [{ host: "peer" }, { rows: [[key, "live", "delete", "fixture"]] },
      { keys: ["peer/saved"] }, { entity: "hosts" }, { kind: "update" }]) {
      await assert.rejects(client(async () => Response.json({ ...preview, ...change })).query(query), { code: "invalid_response" });
    }
    for (const description of ["fixture", "changed"]) {
      const ax = client(async (_url, init) => {
        const body = JSON.parse(init.body);
        assert.equal(body.query, query);
        assert.equal(body.local_only, true);
        if (!body.confirm) return Response.json(preview);
        assert.equal(body.confirm, preview.confirm);
        return Response.json({ ...preview, rows: [[key, status, "deleted", description]], applied: 1,
          confirm: undefined, expires_at: undefined, requires_confirm: undefined });
      });
      const review = await ax.query(query, { localOnly: true });
      if (description === "fixture") assert.equal((await ax.confirmQuery(review)).applied, 1);
      else await assert.rejects(ax.confirmQuery(review), { code: "invalid_response" });
      await assert.rejects(ax.confirmQuery(review), { code: "invalid_input" });
    }
  }
});

test("AXQL metadata preview, partial unchanged rows, 0-change no-op, confirm, replay, and tampered receipt rejection", async () => {
  const sql = "UPDATE sessions SET group = 'backend', labels = 'env=prod' WHERE harness = 'codex'";
  const baseCols = {
    columns: ["id", "status", "action", "name", "group", "labels", "archived"],
    column_types: ["string", "string", "string", "string", "string", "string", "bool"],
    snapshot_at: queryPage.snapshot_at,
  };
  const partialPreview = {
    ...baseCols,
    kind: "update", entity: "sessions", action: "metadata",
    rows: [
      ["s1", "stopped", "update", null, "backend", "env=prod", false],
      ["s2", "stopped", "unchanged", null, "backend", "env=prod", false],
    ],
    keys: ["s1", "s2"],
    total: 2, unchanged: 1, applied: 0,
    requires_confirm: true, confirm: "meta-confirm-token", expires_at: "2026-01-01T00:02:00Z",
  };
  const partialReceipt = {
    ...partialPreview,
    rows: [
      ["s1", "stopped", "updated", null, "backend", "env=prod", false],
      ["s2", "stopped", "unchanged", null, "backend", "env=prod", false],
    ],
    applied: 1, requires_confirm: undefined, confirm: undefined, expires_at: undefined,
  };

  // Happy path: preview -> confirm -> replay blocked.
  const calls = [];
  const ax = client(async (_url, init) => {
    const body = JSON.parse(init.body);
    calls.push(body);
    return Response.json(body.confirm ? partialReceipt : partialPreview);
  });
  const review = await ax.query(sql, { localOnly: true });
  assert.equal(review.action, "metadata");
  assert.equal(review.unchanged, 1);
  assert.equal(review.requires_confirm, true);
  assert.throws(() => { review.rows[0][0] = "tampered"; }, TypeError);
  const confirmed = await ax.confirmQuery(review);
  assert.equal(confirmed.applied, 1);
  assert.equal(confirmed.unchanged, 1);
  await assert.rejects(ax.confirmQuery(review), { code: "invalid_input" });
  assert.deepEqual(calls, [{ query: sql, local_only: true }, { query: sql, local_only: true, confirm: "meta-confirm-token" }]);

  // Tampered receipts must be rejected and still consume the preview so no replay is possible.
  for (const tamper of [
    { kind: "create" },
    { entity: "locations" },
    { action: "archive", requested_status: "archived" },
    { keys: ["s2", "s1"] },
    { keys: ["s1", "other"] },
    { total: 1, rows: [partialReceipt.rows[0]], keys: ["s1"], unchanged: 0, applied: 1 },
    { unchanged: 0, applied: 2 },
    { unchanged: 0, applied: 1 },
    { unchanged: 2, applied: 0 },
    { applied: 2 },
    { applied: 0 },
    { requires_confirm: true },
    { confirm: "extra-token" },
    { expires_at: "2026-01-01T00:02:00Z" },
    { aggregated: true },
    { session_keys: ["s1", "s2"] },
    { page_size: 10 },
  ]) {
    const tampered = client(async (_url, init) => Response.json(JSON.parse(init.body).confirm ? { ...partialReceipt, ...tamper } : partialPreview));
    const prev = await tampered.query(sql, { localOnly: true });
    await assert.rejects(tampered.confirmQuery(prev), { code: "invalid_response" });
    await assert.rejects(tampered.confirmQuery(prev), { code: "invalid_input" });
  }

  // 0-change no-op previews: all matched rows unchanged OR zero rows matched.
  for (const noop of [
    { ...baseCols, kind: "update", entity: "sessions", action: "metadata", rows: [partialPreview.rows[1]], keys: ["s2"], total: 1, unchanged: 1, applied: 0 },
    { ...baseCols, kind: "update", entity: "sessions", action: "metadata", rows: [], total: 0, applied: 0 },
  ]) {
    const noopClient = client(async () => Response.json(noop));
    const res = await noopClient.query(sql, { localOnly: true });
    assert.equal(res.applied, 0);
    assert.equal(res.requires_confirm, undefined);
    await assert.rejects(noopClient.confirmQuery(res), { code: "invalid_input" });
  }

  // Invalid metadata preview payloads (wrong kind/entity, negative/overflow unchanged, confirm on 0-change) are rejected.
  for (const invalid of [
    { ...partialPreview, entity: "hosts" },
    { ...partialPreview, kind: "create" },
    { ...partialPreview, unchanged: -1 },
    { ...partialPreview, unchanged: 3 },
    { ...partialPreview, unchanged: 2, requires_confirm: true, confirm: "unexpected" },
    { ...partialPreview, unchanged: 2, requires_confirm: undefined, confirm: undefined, expires_at: "2026-01-01T00:02:00Z" },
    { ...partialPreview, aggregated: true },
    { ...partialPreview, session_keys: ["s1", "s2"] },
    { ...partialPreview, page_size: 10 },
    { ...partialPreview, keys: ["s1", "s1"] },
  ]) {
    const badClient = client(async () => Response.json(invalid));
    await assert.rejects(badClient.query(sql, { localOnly: true }), { code: "invalid_response" });
  }

  // Remote host option validation and receipt host pinning.
  for (const badHost of ["", " ", ".", "..", "-box", "--flag", "a/b", "host\\1", "host\n1", 42]) {
    await assert.rejects(ax.query(sql, { host: badHost }), { code: "invalid_input" });
    await assert.rejects(ax.queryPages("SELECT id FROM sessions", { host: badHost }).next(), { code: "invalid_input" });
  }
  const remotePreview = { ...partialPreview, host: "box" };
  const remoteReceipt = { ...partialReceipt, host: "box" };
  const remoteCalls = [];
  const remoteAx = client(async (_url, init) => {
    const body = JSON.parse(init.body);
    remoteCalls.push(body);
    return Response.json(body.confirm ? remoteReceipt : remotePreview);
  });
  const remPrev = await remoteAx.query(sql, { host: "box" });
  assert.equal(remPrev.host, "box");
  assert.equal((await remoteAx.confirmQuery(remPrev)).host, "box");
  assert.deepEqual(remoteCalls, [{ query: sql, host: "box" }, { query: sql, host: "box", confirm: "meta-confirm-token" }]);
  const swappedHostAx = client(async (_url, init) => Response.json(JSON.parse(init.body).confirm ? { ...remoteReceipt, host: "other" } : remotePreview));
  const remPrev2 = await swappedHostAx.query(sql, { host: "box" });
  await assert.rejects(swappedHostAx.confirmQuery(remPrev2), { code: "invalid_response" });

  // Service metadata labels ("update_metadata" -> "updated_metadata") and status change on archived update succeed.
  const svcPreview = {
    ...partialPreview,
    rows: [
      ["s1", "stopped", "update_metadata", "New", "backend", "env=prod", true],
      ["s2", "stopped", "unchanged", null, "backend", "env=prod", false],
    ],
  };
  const svcReceipt = {
    ...partialReceipt,
    rows: [
      ["s1", "archived", "updated_metadata", "New", "backend", "env=prod", true],
      ["s2", "stopped", "unchanged", null, "backend", "env=prod", false],
    ],
  };
  const svcMetaAx = client(async (_url, init) => Response.json(JSON.parse(init.body).confirm ? svcReceipt : svcPreview));
  const svcPrev = await svcMetaAx.query(sql, { localOnly: true });
  assert.equal((await svcMetaAx.confirmQuery(svcPrev)).applied, 1);

  // Tampered metadata receipt rows under unchanged keys must be rejected.
  for (const badRows of [
    [["other-id", "stopped", "updated_metadata", "New", "backend", "env=prod", true], svcReceipt.rows[1]],
    [["s1", "archived", "update_metadata", "New", "backend", "env=prod", true], svcReceipt.rows[1]],
    [["s1", "archived", "updated", "New", "backend", "env=prod", true], svcReceipt.rows[1]],
    [["s1", "archived", "unchanged", "New", "backend", "env=prod", true], svcReceipt.rows[1]],
    [svcReceipt.rows[0], ["s2", "stopped", "updated_metadata", null, "backend", "env=prod", false]],
    [["s1", "archived", "updated_metadata", "Tampered", "backend", "env=prod", true], svcReceipt.rows[1]],
    [["s1", "archived", "updated_metadata", "New", "other-group", "env=prod", true], svcReceipt.rows[1]],
    [["s1", "archived", "updated_metadata", "New", "backend", "env=dev", true], svcReceipt.rows[1]],
    [["s1", "archived", "updated_metadata", "New", "backend", "env=prod", false], svcReceipt.rows[1]],
  ]) {
    const badRowAx = client(async (_url, init) => Response.json(JSON.parse(init.body).confirm ? { ...svcReceipt, rows: badRows } : svcPreview));
    const prev = await badRowAx.query(sql, { localOnly: true });
    await assert.rejects(badRowAx.confirmQuery(prev), { code: "invalid_response" });
    await assert.rejects(badRowAx.confirmQuery(prev), { code: "invalid_input" });
  }

  // Response host validation on query() and queryPages(): wrong-host preview/select,
  // localOnly/host:"local" returning non-empty host, and host change across pages.
  const selectBoxPage1 = { ...queryPage, host: "box", session_keys: ["box/first"] };
  const selectBoxPage2 = { ...queryPage, host: "box", rows: [["two"]], keys: ["second"], session_keys: ["box/second"], has_more: false, next_cursor: undefined };
  // Wrong host on select and write preview rejected.
  await assert.rejects(client(async () => Response.json({ ...queryPage, host: "other" })).query("SELECT name FROM sessions", { host: "box" }), { code: "invalid_response" });
  await assert.rejects(client(async () => Response.json(queryPage)).query("SELECT name FROM sessions", { host: "box" }), { code: "invalid_response" });
  await assert.rejects(client(async () => Response.json({ ...partialPreview, host: "other" })).query(sql, { host: "box" }), { code: "invalid_response" });
  await assert.rejects(client(async () => Response.json(partialPreview)).query(sql, { host: "box" }), { code: "invalid_response" });
  // localOnly / host:"local" returning non-empty host rejected on both query() and queryPages().
  for (const localOpts of [{ localOnly: true }, { host: "local" }, { host: "LOCAL" }]) {
    await assert.rejects(client(async () => Response.json({ ...queryPage, host: "box" })).query("SELECT name FROM sessions", localOpts), { code: "invalid_response" });
    await assert.rejects(client(async () => Response.json({ ...partialPreview, host: "box" })).query(sql, localOpts), { code: "invalid_response" });
    await assert.rejects(client(async () => Response.json({ ...queryPage, host: "box" })).queryPages("SELECT name FROM sessions", localOpts).next(), { code: "invalid_response" });
  }
  // queryPages() validates explicit remote host on every page and rejects host change across pages.
  const pageHostDrift = client(async (_url, init) => {
    const body = JSON.parse(init.body);
    return Response.json(body.cursor ? { ...selectBoxPage2, host: "other" } : selectBoxPage1);
  });
  const driftIt = pageHostDrift.queryPages("SELECT name FROM sessions", { host: "box" });
  assert.equal((await driftIt.next()).value.host, "box");
  await assert.rejects(driftIt.next(), { code: "invalid_response" });
  const pageLocalToRemote = client(async (_url, init) => {
    const body = JSON.parse(init.body);
    return Response.json(body.cursor ? selectBoxPage2 : queryPage);
  });
  const driftLocalIt = pageLocalToRemote.queryPages("SELECT name FROM sessions");
  assert.equal((await driftLocalIt.next()).value.host, undefined);
  await assert.rejects(driftLocalIt.next(), { code: "invalid_response" });
  const pageWrongExplicit = client(async () => Response.json({ ...selectBoxPage1, host: "other" }));
  await assert.rejects(pageWrongExplicit.queryPages("SELECT name FROM sessions", { host: "box" }).next(), { code: "invalid_response" });
});

test("SDK preserves exact preferred Target and scoped project edits without inspecting the list", async () => {
  const target = { key: "tmux\0$1\0@2", live: true, session_id: "$1", window_id: "@2" };
  const other = { ...target, key: "other" };
  const row = { ...live, labels: ["project=Mobile Lab"], preferred_location_key: target.key,
    location_key: other.key, location_keys: [other.key, target.key], client_history: { client_count: 2 } };
  const calls = [];
  const api = client((url, opts) => {
    calls.push([url, opts.method, opts.body && JSON.parse(opts.body)]);
    return Response.json(opts.method === "GET" ? { sessions: [row], locations: [other, target] } : { ok: true });
  });
  const { sessions: [current], locations } = await api.sessions({ archived: true });
  assert.equal(current.client_history.client_count, 2);
  assert.equal(sessionProject(current), "Mobile Lab");
  assert.deepEqual(preferredTarget(current, locations), target);
  for (const change of [{ state: "" }, { managed: false }, { observed_only: true }, { host: "peer" },
    { preferred_location_key: undefined }, { location_keys: [other.key] }]) {
    assert.equal(preferredTarget({ ...current, ...change }, locations), null);
  }
  for (const invalid of [[target, target], [other], [{ ...target, live: false }], [{ ...target, window_id: "" }]]) {
    assert.equal(preferredTarget(current, invalid), null);
  }
  const remote = { ...current, host: "dev", key: "dev/saved" }, remoteTarget = { ...target, host: "dev", remote: true };
  assert.equal(preferredTarget(remote, [remoteTarget]), remoteTarget);
  await assert.rejects(api.setProject(peer, "X"), { code: "invalid_address" });
  for (const value of [null, "two\nlines", "\ud800"]) await assert.rejects(api.setProject(local, value), { code: "invalid_input" });
  await api.setProject(local, " Mobile Lab ");
  await api.setProject(local, "");
  assert.deepEqual(calls, [[baseURL + "/api/v1/sessions?archived=1", "GET", undefined],
    ...["Mobile Lab", ""].map(value => [baseURL + "/api/v1/sessions/saved?host=local", "PATCH",
      { exact_local: true, add_labels: ["project=" + value] }])]);
  await assert.rejects(client(() => Response.json({})).setProject(local, "X"), { code: "invalid_response" });
});

test("SDK rejects changed owners, alias substitution, tail-only servers and incomplete rebuilds", async () => {
  let response;
  const ax = client(() => Response.json(response));
  for (const version of [undefined, "1", 2]) {
    response = { version };
    await assert.rejects(ax.contract(), { code: "unsupported_version" });
  }
  for (const conflict of [{ id: "other" }, { key: "other" }, { host: "other" }]) {
    response = { ...live, ...conflict };
    await assert.rejects(ax.inspect(local), { code: "session_changed" });
  }
  for (const conflict of [{ id: undefined }, { id: "other" }, { resolved_id: "another" }, { session_id: "peer/saved" }]) {
    response = { id: local.id, turns: [], ...conflict };
    await assert.rejects(ax.recent(local), { code: "session_changed" });
  }
  response = { id: local.id, turns: [] };
  await assert.rejects(ax.turns(local), { code: "history_unavailable" });
  for (const bad of [{ more: undefined }, { cursor: 1 }, { more: true }, { cursor: "0", more: true, turns: [{}] }]) {
    response = { session_id: local.id, turns: [], more: false, cursor: "next", ...bad };
    await assert.rejects(ax.turns(local), { code: "invalid_response" });
  }
  const stale = client(() => Response.json({ code: "history_changed" }, { status: 409 }));
  await assert.rejects(stale.turns(local, { after: "old" }), { code: "history_changed", httpStatus: 409 });
});

test("SDK streams split UTF-8 and CRLF incrementally, keeps each event ID distinct and cancels on break", { timeout: 2000 }, async () => {
  let cancelled = 0;
  const ax = client((url, init) => {
    assert.equal(url, `${baseURL}/api/v1/sessions/saved/events?cursor=old%2B%2F%3D&host=dev%2Bone`);
    assert.equal(init.headers.Accept, "text/event-stream");
    assert.equal(init.headers.Authorization, `Bearer ${token}`);
    return stream({
      start(controller) {
        const frames = ': ping\r\n\r\nid: a+/=\r\nevent:snapshot\r\ndata: {"session_id":"dev+one/saved",\r\ndata: "text":"café"}\r\n\r\n' +
          'event: reset\rdata:{"session_id":"dev+one/saved"}\r\r';
        for (const b of bytes.encode(frames)) controller.enqueue(Uint8Array.of(b));
        // The reader must deliver both frames before EOF or another packet.
      },
      cancel() { cancelled++; },
    });
  });
  const seen = [];
  for await (const item of ax.events(peer, { cursor: "old+/=" })) {
    seen.push(item);
    if (item.event === "reset") break;
  }
  assert.deepEqual(seen, [
    { event: "snapshot", id: "a+/=", data: { session_id: "dev+one/saved", text: "café" } },
    { event: "reset", id: "", data: { session_id: "dev+one/saved" } },
  ]);
  assert.equal(cancelled, 1);
});

test("SDK abort releases a pending SSE read and suppresses buffered events", { timeout: 2000 }, async () => {
  for (const buffered of [true, false]) {
    const controller = new AbortController();
    let cancelled = 0;
    const ax = client(() => stream({
      start(source) {
        source.enqueue(bytes.encode('event: status\ndata: {"session_id":"saved"}\n\n'.repeat(buffered ? 2 : 1)));
      },
      cancel() { cancelled++; },
    }));
    const events = ax.events(local, { signal: controller.signal });
    assert.equal((await events.next()).value.event, "status");
    const pending = buffered ? null : events.next();
    controller.abort();
    await assert.rejects(pending ?? events.next(), { code: "aborted" });
    assert.equal(cancelled, 1);
  }
});

test("SDK distinguishes stream authorization failures, wrong owners, malformed data and an unfinished frame", async () => {
  for (const [response, code, httpStatus] of [
    [new Response("login", { status: 401 }), "http_error", 401],
    [Response.json({ error: "no" }), "invalid_response", 200],
    [stream({ start(c) { c.enqueue(bytes.encode('data:{"session_id":"other"}\n\n')); } }), "session_changed"],
    [stream({ start(c) { c.enqueue(bytes.encode("data: broken\n\n")); } }), "invalid_response"],
  ]) {
    await assert.rejects(client(() => response).events(local).next(), { name: "SessionError", code, httpStatus });
  }
  const ax = client(() => stream({ start(c) { c.enqueue(bytes.encode('data:{"session_id":"saved"}\n')); c.close(); } }));
  assert.equal((await ax.events(local).next()).done, true);
});

test("SDK send rejects missing, forged, cross-client, observed, stale or nonlocal proof before POST", async () => {
  let response = live, posts = 0;
  const fetch = (_, init) => { if (init.method === "POST") posts++; return Response.json(response); };
  const ax = client(fetch);
  const original = await ax.inspect(local);
  for (const inspection of [undefined, live, { ...original }, await client(fetch).inspect(local)]) {
    await assert.rejects(ax.send(local, "no", { inspection }), { code: "input_unavailable", delivery: "rejected" });
  }
  for (const bad of [{ state: "stopped" }, { managed: false }, { observed_only: true }, { run_id: "" }, { capabilities: {} },
    { capabilities: { run_input: true } }, { capabilities: { send: true } }, { capabilities: { send: true, run_input: "true" } }]) {
    response = { ...live, ...bad };
    const inspection = await ax.inspect(local);
    await assert.rejects(ax.send(local, "no", { inspection }), { code: "input_unavailable" });
    Object.assign(inspection, live);
    await assert.rejects(ax.send(local, "no", { inspection }), { code: "input_unavailable" });
  }
  response = { ...live, host: peer.host, key: `${peer.host}/${peer.id}` };
  await assert.rejects(ax.send(peer, "no", { inspection: await ax.inspect(peer) }), { code: "input_unavailable" });
  await assert.rejects(ax.send(peer, "no", { inspection: original }), { code: "input_unavailable" });
  await assert.rejects(ax.send(local, "no", { inspection: original, signal: AbortSignal.abort() }), { code: "aborted", delivery: "rejected" });
  for (const id of ["", "invalid", "0".repeat(32)]) {
    await assert.rejects(ax.send(local, "no", { inspection: original, requestID: id }), { code: "invalid_input" });
  }
  original.run_id = "other";
  await assert.rejects(ax.send(local, "no", { inspection: original }), { code: "input_unavailable" });
  assert.equal(posts, 0);
});

test("SDK pins a single submit, checks receipts and preserves typed outcomes without replay", async () => {
  const writes = [];
  let reply;
  const ax = client((url, init) => {
    if (init.method === "GET") return Response.json(live);
    assert.equal(url, `${baseURL}/api/v1/sessions/saved/send?host=local`);
    assert.equal(init.headers["Content-Type"], "application/json");
    const body = JSON.parse(init.body);
    writes.push(body);
    return reply(body);
  });
  const inspection = await ax.inspect(local);
  reply = ({ request_id }) => Response.json({ ok: true, request_id, delivery: "submitted" });
  const receipt = await ax.send(local, "first", { inspection });
  assert.match(receipt.request_id, /^[a-f0-9]{32}$/);
  assert.deepEqual(writes, [{ text: "first", enter: true, request_id: receipt.request_id, run_id: live.run_id }]);
  for (const [response, code, delivery, httpStatus] of [
    [() => Response.json({ code: "run_changed", delivery: "rejected", request_id: requestID }, { status: 409 }), "run_changed", "rejected", 409],
    [() => Response.json({ code: "text_staged", delivery: "staged" }, { status: 409 }), "text_staged", "staged", 409],
    [() => Response.json({ code: "delivery_unknown", delivery: "unknown" }, { status: 409 }), "delivery_unknown", "unknown", 409],
    [() => Response.json({ code: "invalid_input", delivery: "rejected" }, { status: 400 }), "invalid_input", "rejected", 400],
    [() => new Response("unavailable", { status: 503 }), "http_error", "unknown", 503],
    [() => Response.json({ ok: true, request_id: "other", delivery: "submitted" }), "delivery_unknown", "unknown"],
    [() => Response.json({ ok: true, request_id: requestID }), "delivery_unknown", "unknown"],
    [() => new Response("broken"), "invalid_response", "unknown", 200],
    [() => { throw new TypeError(`network error: ${token}`); }, "network_error", "unknown"],
  ]) {
    reply = response;
    const before = writes.length;
    await assert.rejects(ax.send(local, "once", { inspection, requestID }), err => {
      assert.ok(err instanceof SessionError);
      assert.equal(err.code, code);
      assert.equal(err.delivery, delivery);
      assert.equal(err.requestID, requestID);
      assert.equal(err.httpStatus, httpStatus);
      assert.ok(!err.message.includes(token));
      return true;
    });
    assert.equal(writes.length, before + 1);
    assert.equal(writes.at(-1).request_id, requestID);
  }
  const controller = new AbortController();
  reply = () => { controller.abort(); throw controller.signal.reason; };
  await assert.rejects(ax.send(local, "cancel", { inspection, signal: controller.signal }), { code: "aborted", delivery: "unknown" });
});

test("SDK interrupt pins a local managed run, rejects forged/mutated/unknown-enum proof and checks receipts", async () => {
  const full = { ...live, capabilities: { send: true, interrupt: true, run_input: true } };
  let response = full;
  const writes = [];
  let reply;
  const ax = client((url, init) => {
    if (init.method === "GET") return Response.json(response);
    assert.equal(url, `${baseURL}/api/v1/sessions/saved/send?host=local`);
    const body = JSON.parse(init.body);
    writes.push(body);
    return reply(body);
  });
  const inspection = await ax.inspect(local);
  // Pre-POST rejections: missing, copied, cross-client, missing capability, unknown enums, mutated pin.
  for (const bad of [undefined, full, { ...inspection }, await client(() => Response.json(full)).inspect(local)]) {
    await assert.rejects(ax.interrupt(local, { inspection: bad }), { code: "input_unavailable", delivery: "rejected" });
  }
  for (const invalid of [
    { capabilities: { send: true, run_input: true } },
    { capabilities: { interrupt: true } },
    { state: "migrating" },
    { lifecycle: "future_phase" },
    { activity: "paused" },
    { observed_only: true },
  ]) {
    response = { ...full, ...invalid };
    const badInfo = await ax.inspect(local);
    await assert.rejects(ax.interrupt(local, { inspection: badInfo }), { code: "input_unavailable", delivery: "rejected" });
    if (invalid.lifecycle || invalid.activity || invalid.state) {
      await assert.rejects(ax.send(local, "no", { inspection: badInfo }), { code: "input_unavailable", delivery: "rejected" });
    }
    // Mutating returned inspection cannot elevate a denied pin.
    Object.assign(badInfo, full);
    await assert.rejects(ax.interrupt(local, { inspection: badInfo }), { code: "input_unavailable", delivery: "rejected" });
  }
  assert.equal(writes.length, 0);

  reply = ({ request_id }) => Response.json({ ok: true, request_id, delivery: "interrupted" });
  const receipt = await ax.interrupt(local, { inspection, requestID });
  assert.deepEqual(receipt, { ok: true, request_id: requestID, delivery: "interrupted" });
  assert.deepEqual(writes, [{ interrupt: true, request_id: requestID, run_id: full.run_id }]);

  for (const [fn, code, delivery, httpStatus] of [
    [() => Response.json({ code: "run_changed", delivery: "rejected", request_id: requestID }, { status: 409 }), "run_changed", "rejected", 409],
    [() => Response.json({ code: "delivery_unknown", delivery: "unknown" }, { status: 409 }), "delivery_unknown", "unknown", 409],
    [() => Response.json({}), "delivery_unknown", "unknown"],
    [() => Response.json({ ok: true, delivery: "interrupted" }), "delivery_unknown", "unknown"],
    [() => Response.json({ ok: true, request_id: requestID, delivery: "submitted" }), "delivery_unknown", "unknown"],
    [() => Response.json({ ok: true, request_id: requestID, delivery: "future_enum" }), "delivery_unknown", "unknown"],
    [() => Response.json({ ok: true, request_id: "other", delivery: "interrupted" }), "delivery_unknown", "unknown"],
    [() => new Response("broken"), "invalid_response", "unknown", 200],
    [() => { throw new TypeError(`network error: ${token}`); }, "network_error", "unknown"],
  ]) {
    reply = fn;
    await assert.rejects(ax.interrupt(local, { inspection, requestID }), err => {
      assert.ok(err instanceof SessionError);
      assert.equal(err.code, code);
      assert.equal(err.delivery, delivery);
      assert.equal(err.requestID, requestID);
      assert.equal(err.httpStatus, httpStatus);
      assert.ok(!err.message.includes(token));
      return true;
    });
  }
  inspection.run_id = "other";
  const count = writes.length;
  await assert.rejects(ax.interrupt(local, { inspection }), { code: "input_unavailable", delivery: "rejected" });
  assert.equal(writes.length, count);
});

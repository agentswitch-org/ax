// Run with Node 22.7+: node --test internal/serve/ui_test.mjs
import assert from "node:assert/strict";
import test from "node:test";
// Static imports run before the browser fixture exists.
import { createClient } from "./ui/js/client.js";
import { serializeLocation, sessionAllows, terminalRoute } from "./ui/js/client-session.js";

test("v1 discovery learns a run, rejects conflicting owners and pins permission and stage to that inspection", async () => {
  const s = { id: "saved", host: "peer" };
  const prompt = { kind: "permission", id: "one", challenge: "nonce", choices: ["once", "reject"] };
  const info = { ...s, key: "peer/saved", state: "live", managed: true, run_id: "generation", prompt,
    capabilities: { stage: true, respond: true, terminal: false } };
  const calls = [];
  let reply = info;
  const client = createClient({ fetch: async (path, opts) => {
    calls.push([path, opts]);
    if (opts.method === "POST") {
      const body = JSON.parse(opts.body);
      if (path.includes("/respond")) return Response.json({ ok: true, run_id: body.run_id, prompt_id: body.prompt_id, choice: body.choice });
      return Response.json({ ok: true, request_id: body.request_id, delivery: "staged" });
    }
    return Response.json(reply);
  } });
  const discovered = await client.inspect(s);
  assert.deepEqual(discovered, info);
  const current = { ...s, state: "live", managed: true, managed_run_id: info.run_id };
  await client.respond(current, discovered, "once");
  await client.stage(current, "draft", discovered, { scope: "device" });
  assert.deepEqual(calls.map(([p]) => p), ["inspect", "respond", "send"].map(op => `/api/v1/sessions/saved/${op}?host=peer`));
  assert.deepEqual(JSON.parse(calls[1][1].body), { run_id: "generation", prompt_id: "one", challenge: "nonce", choice: "once" });
  const stage = JSON.parse(calls[2][1].body);
  assert.equal(stage.enter, false);
  assert.equal(stage.run_id, "generation");
  assert.equal(calls[2][1].headers["X-AX-Draft-Scope"], "device");
  assert.equal(calls[2][1].credentials, "same-origin");
  assert.equal(calls[2][1].headers["Content-Type"], "application/json");
  for (const invalid of [{ host: "" }, { key: "other/saved" }, { id: "another" }, { run_id: "replacement" }]) {
    reply = { ...info, ...invalid };
    await assert.rejects(client.inspect(current), { code: "session_changed" });
    await assert.rejects(client.respond(current, reply, "once"), /unavailable/);
    await assert.rejects(client.stage(current, "x", reply), /unavailable/);
  }
  for (const bad of [{ ...s, key: "another/saved" }, { id: "local/saved" }, { id: "saved", host: "local" }]) {
    await assert.rejects(client.inspect(bad), /Invalid Session address/);
  }
  reply = { panes: [{ session_id: "saved", session: { id: "saved" } }] };
  await assert.rejects(client.sessionTarget(s), { code: "session_changed" });
  assert.equal(calls.filter(([, opts]) => opts.method === "POST").length, 2);
  assert.equal(calls.length, 8);
});

test("OMP permissions pin the local run or stopped history and reject unverified live input", async () => {
  const calls = [];
  const client = createClient({ fetch: async (_, opts) => {
    calls.push(JSON.parse(opts.body));
    return Response.json({ ok: true, run_id: calls.at(-1).run_id });
  } });
  const s = { id: "saved", harness: "omp", state: "live" };
  await assert.rejects(client.permissions(s, "on"), { code: "session_changed" });
  await client.permissions({ ...s, managed: true, managed_run_id: "selected" }, "off");
  await client.permissions({ ...s, state: "" }, "on");
  assert.deepEqual(calls, [{ action: "permissions", mode: "off", run_id: "selected" }, { mode: "on", run_id: "" }]);
});

test("managed Stop and permissions keep each selected run and never downgrade to legacy writes", async () => {
  const calls = [];
  const client = createClient({ fetch: async (path, opts) => {
    const body = opts.body && JSON.parse(opts.body);
    calls.push([opts.method, path, body]);
    if (path.includes("host=old")) return new Response(null, { status: 404 });
    if (path.includes("host=legacy")) return Response.json({ ok: true });
    return Response.json({ ok: true, run_id: body?.run_id });
  } });
  const s = { id: "saved", harness: "claude", state: "live", managed: true, managed_run_id: "A" };
  for (const host of ["", "peer", "old", "legacy"]) {
    const row = { ...s, host };
    const requests = [client.kill(row), client.permissions(row, "on")];
    row.managed_run_id = "B";
    if (host === "old" || host === "legacy") {
      for (const pending of requests) await assert.rejects(pending, host === "old" ? { httpStatus: 404 } : { code: "delivery_unknown" });
    } else await Promise.all(requests);
    const path = `/api/v1/sessions/saved/run-control${host ? "?host=" + host : ""}`;
    assert.deepEqual(calls.splice(0), [
      ["POST", path, { action: "stop", run_id: "A" }],
      ["POST", path, { action: "permissions", run_id: "A", mode: "on" }],
    ]);
    for (const managed_run_id of [undefined, "", " "]) {
      await assert.rejects(client.kill({ ...row, managed_run_id }));
      await assert.rejects(client.permissions({ ...row, managed_run_id }, "off"));
    }
    assert.deepEqual(calls, []);
  }
  const plain = { id: "plain", state: "live" };
  await client.kill(plain);
  await client.permissions(plain, "on");
  assert.deepEqual(calls, [["DELETE", "/api/v1/sessions/plain", undefined],
    ["POST", "/api/v1/sessions/plain/permissions", { mode: "on" }]]);
});

test("desktop and phone Stop confirmation preserves per-Session generations across delayed requests", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { confirmKillSelected } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const sheet = { querySelector: () => sheet, addEventListener() {}, focus() {} };
  const yes = { addEventListener(_, fn) { this.click = fn; } };
  t.mock.method(document, "getElementById", id => id === "cf-yes" ? yes :
    ["shell", "term-overlay", "modal-backdrop", "cf-no"].includes(id) ? sheet : null);
  const calls = [];
  let release;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    const { run_id, action } = JSON.parse(opts.body);
    calls.push([path, action, run_id]);
    await release.promise;
    return Response.json({ code: "run_changed", error: "Run changed" }, { status: 409 });
  });
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    const local = { id: "saved", state: "live", managed: true, managed_run_id: "A" };
    const peer = { ...local, host: "peer", managed_run_id: "other" };
    Object.assign(S, { readOnly: false, target: null, snap: { sessions: [local, peer] } });
    confirmKillSelected([local, peer]);
    local.managed_run_id = "B";
    await yes.click();
    assert.deepEqual(calls, []);
    local.managed_run_id = "A";
    release = Promise.withResolvers();
    confirmKillSelected([local, peer]);
    const pending = yes.click();
    S.snap.sessions = [{ ...local, managed_run_id: "B" }];
    release.resolve();
    await pending;
    assert.equal(S.flashText, "Run changed");
    assert.deepEqual(calls.splice(0), [
      ["/api/v1/sessions/saved/run-control", "stop", "A"],
      ["/api/v1/sessions/saved/run-control?host=peer", "stop", "other"],
    ]);
  }
});

test("a local tmux Session keeps its owner alongside unrelated tagged SSH viewers", async t => {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, paneSession, paneTerminalRoute } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const local = { id: "same", key: "same", pane_id: "%2", state: "live", harness: "pi" };
  const peer = { ...local, key: "peer/same", host: "peer", managed: true, managed_run_id: "private" };
  const viewer = { pane_id: "%1", kind: "agent", cmd: "ssh", session_id: "peer/same" };
  const active = { pane_id: "%2", active: true, kind: "agent", session_id: "same", session: local };
  const other = { ...viewer, pane_id: "%3", session_id: "other/same" };
  const mixed = { live: true, controllable: true, mux: "tmux", active_pane_id: "%2",
    location: { session_id: "$0", window_id: "@0" }, panes: [viewer, active, other] };
  let response = mixed;
  const writes = [];
  const client = createClient({ fetch: async (path, opts) => {
    if (opts.method === "POST") {
      const body = JSON.parse(opts.body);
      writes.push([path, body.text]);
      return Response.json({ ok: true, request_id: body.request_id, delivery: "submitted" });
    }
    return Response.json(response);
  } });
  const layout = await client.sessionTarget(local);
  assert.deepEqual(layout, mixed);
  Object.assign(S, { readOnly: false, terminalEnabled: true, snap: { sessions: [peer, local] },
    target: createTargetState(layout, { dormantSession: peer }) });
  const [first, selected, last] = layout.panes;
  assert.equal(paneSession(first), peer);
  assert.equal(paneSession(selected), local);
  assert.deepEqual(paneSession(last), { id: "same", key: "other/same", host: "other" });
  assert.equal(paneTerminalRoute(selected).params.get("pane_id"), "%2");
  assert.equal(paneTerminalRoute(last).path, "/api/v1/sessions/same/terminal?host=other");
  await client.send(paneSession(selected), "local");
  await client.send(paneSession(last), "other");
  assert.deepEqual(writes, [["/api/v1/sessions/same/send", "local"], ["/api/v1/sessions/same/send?host=other", "other"]]);
  for (const invalid of [
    { ...mixed, active_pane_id: "%1" },
    { ...mixed, active_pane_id: "%4" },
    { ...mixed, panes: [viewer, { ...active, session: peer }] },
    { ...mixed, panes: [viewer, { ...active, session: { ...local, host: "peer" } }] },
    { ...mixed, panes: [viewer, { ...active, session_id: "peer/same" }] },
  ]) {
    response = invalid;
    await assert.rejects(client.sessionTarget(local), { code: "session_changed" });
  }
  response = mixed;
  await assert.rejects(client.sessionTarget(peer), { code: "session_changed" });
});

test("Session Target accepts same-owner legacy pane promotion and verified launch aliases only", async () => {
  const native = "pane-0123456789abcdef01234567";
  for (const host of ["", "peer"]) {
    const key = host ? "peer/real" : "real";
    const session = { id: "real", key, host, observed_only: true };
    const pane = { pane_id: "%1", session_id: key, session, kind: "agent", active: true };
    const layout = { active_pane_id: "%1", panes: [pane] };
    let resolved, reads = 0;
    const { sessionTarget } = createClient({ fetch: async path => {
      if (path.includes("/turns?")) {
        reads++;
        return Response.json({ resolved_id: resolved, turns: [] });
      }
      return Response.json(layout);
    } });
    assert.deepEqual(await sessionTarget({ host, id: native }), layout);
    assert.equal(reads, 0);
    await assert.rejects(sessionTarget({ host: "wrong", id: native }), { code: "session_changed" });
    await assert.rejects(sessionTarget({ host, id: "different" }), { code: "session_changed" });
    resolved = key;
    assert.deepEqual(await sessionTarget({ host, id: "provisional" }), layout);
    assert.equal(reads, 2);
  }
});

test("managed launch handoff requires the same host, initial invocation and selected run", async () => {
  for (const host of ["", "peer"]) {
    const launch = "10000000-0000-4000-8000-000000000001";
    const key = host ? "peer/ses_first" : "ses_first";
    const source = { host, id: launch, managed: true, harness: "opencode", managed_launch_id: launch, managed_run_id: "run" };
    const native = { ...source, id: "ses_first", key, state: "live" };
    const pane = { pane_id: "managed:" + key, kind: "agent", session_id: key, session: native };
    const layout = { managed: true, live: true, active_pane_id: pane.pane_id, panes: [pane] };
    const client = createClient({ fetch: async path => {
      assert.equal(path.split("?")[0].endsWith("/target"), true);
      return Response.json(layout);
    } });
    for (const row of [source, { ...source, managed_run_id: undefined }]) {
      assert.deepEqual(await client.sessionTarget(row), layout);
    }
    const route = terminalRoute(pane, layout, native, { terminalEnabled: true });
    assert.equal(route.path.split("?")[0].endsWith("/ses_first/terminal"), true);
    assert.equal(route.params.get("managed_run_id"), "run");
    for (const change of [{ managed_run_id: "other" }, { managed_launch_id: "" }, { managed_run_id: "" },
      { harness: "codex" }, { observed_only: true }, { host: "foreign" }]) {
      pane.session = { ...native, ...change };
      await assert.rejects(client.sessionTarget(source), { code: "session_changed" });
    }
    pane.session = native;
    await assert.rejects(client.sessionTarget({ ...source, id: "ses_later" }), { code: "session_changed" });
  }
});

test("observations keep metadata, focus and private drafts but cannot control a Session or its terminal", async () => {
  const calls = [];
  const client = createClient({ fetch: async (path, opts) => {
    calls.push([opts.method, path]);
    return new Response(null, { status: 204 });
  } });
  const s = { id: "key", state: "live", observed_only: true };
  const pane = { pane_id: "%2", session_id: s.id, session: s, kind: "agent" };
  const layout = { mux: "tmux", live: true, controllable: true, location: { session_id: "$1", window_id: "@2" } };
  const access = { terminalEnabled: true };
  assert.equal(terminalRoute(pane, layout, s, access), null);
  for (const attempt of [client.send(s, "no"), client.interrupt(s), client.kill(s), client.move(s, layout.location), client.permissions(s, "on")]) {
    await assert.rejects(attempt);
  }
  await client.updateSession(s, { name: "new", archived: true });
  await client.focus(s);
  await client.saveDraft(s, { version: 2, text: "mine" }, { scope: "user" });
  assert.deepEqual(calls, [["PATCH", "/api/v1/sessions/key"], ["POST", "/api/v1/sessions/key/focus"], ["PUT", "/api/v1/sessions/key/draft"]]);
  delete s.observed_only;
  assert.equal(terminalRoute(pane, layout, s, access).mode, "pane");
  const info = { ...s, key: s.id, capabilities: { terminal: false, send: false, interrupt: false } };
  assert.equal(terminalRoute(pane, layout, s, access, info), null);
  assert.equal(sessionAllows(s, "send", info), false);
  assert.equal(sessionAllows(s, "kill", { ...info, observed_only: true }), false);
  assert.equal(sessionAllows(s, "send"), true);
  assert.equal(sessionAllows(s, "stage"), false);
  assert.equal(sessionAllows(s, "respond"), false);
});

test("old peers retain stopped resume, never implicitly resume a stale live selection, and never replay a failed write", async () => {
  const writes = [];
  let offline = false, gates = 0;
  const client = createClient({ unauthorized: () => gates++, fetch: async (path, opts) => {
    if (path.endsWith("/inspect")) return new Response(null, { status: 404 });
    if (path.endsWith("/hosts") || path.endsWith("/health")) return new Response(null, { status: 401 });
    writes.push(JSON.parse(opts.body));
    if (offline) throw new TypeError("offline");
    return Response.json({ error: "uncertain", code: "delivery_unknown" }, { status: 409 });
  } });
  const s = { id: "one", state: "live" };
  await assert.rejects(client.inspect(s), { httpStatus: 404 });
  await assert.rejects(client.send(s, "hello"), { httpStatus: 409, code: "delivery_unknown", message: "uncertain" });
  offline = true;
  for (const state of ["stopped", "", "crash"]) {
    await assert.rejects(client.send({ ...s, state, capabilities: { send: false } }, "resume"), /offline/);
  }
  await assert.rejects(client.send({ ...s, state: "stopped", capabilities: { resume: false } }, "no"), /unavailable/);
  assert.deepEqual(writes.map(w => w.resume_if_stopped), [false, true, true, true]);
  assert.ok(writes.every(w => w.enter === true && !("run_id" in w)));
  await assert.rejects(client.health(), { httpStatus: 401 });
  await assert.rejects(client.hosts(), { httpStatus: 401 });
  assert.equal(gates, 1);
});

test("forward history preserves cursors and rejects old tail-only responses and other owners", async () => {
  const s = { host: "other", id: "one" };
  const page = { session_id: "other/one", turns: [], cursor: "next+a/b=", more: false };
  let reply = page;
  const paths = [];
  const client = createClient({ fetch: async path => { paths.push(path); return Response.json(reply); } });
  assert.deepEqual(await client.turns(s, { after: 0 }), page);
  await client.turns(s, { after: page.cursor, limit: 50 });
  assert.deepEqual(paths, ["/api/v1/sessions/one/turns?after=0&host=other", "/api/v1/sessions/one/turns?limit=50&after=next%2Ba%2Fb%3D&host=other"]);
  reply = { turns: [] };
  await assert.rejects(client.turns(s, { after: 0 }), /Forward history/);
  reply = { ...page, session_id: "one" };
  await assert.rejects(client.turns(s, { after: 0 }), { code: "session_changed" });
  reply = { resolved_id: "wrong/one", turns: [] };
  await assert.rejects(client.turns(s), { code: "session_changed" });
});

test("Target control loss after send only checks layout, and terminal frames preserve the managed owner", async () => {
  const calls = [], sockets = [];
  class Socket {
    constructor(url) { this.url = url; this.readyState = 1; sockets.push(this); }
    send(value) { this.sent = value; }
    close() { this.readyState = 3; this.onclose?.(); }
  }
  const client = createClient({ WebSocket: Socket, location: { protocol: "https:", host: "gateway" },
    fetch: async (path, opts) => { calls.push([opts.method, path]); return Response.json({ live: true }); } });
  const channel = client.targetControl({});
  let uncertain = false;
  const pending = client.targetAction({ action: "split_h", location: { session_id: "$1" } }, channel, () => true, () => uncertain = true);
  assert.equal(JSON.parse(sockets[0].sent).action.action, "split_h");
  sockets[0].close();
  assert.deepEqual(await pending, { live: true });
  assert.ok(uncertain);
  assert.deepEqual(calls, [["GET", "/api/v1/targets/layout?session_id=%241"]]);
  const s = { host: "peer", id: "id", state: "live", managed: true, managed_run_id: "run" };
  const pane = { session_id: "peer/id", kind: "agent", session: s };
  const route = terminalRoute(pane, { live: true }, s, { terminalEnabled: true });
  const term = client.openTerminal(route, 80, 24);
  assert.equal(sockets[1].url, "wss://gateway/api/v1/sessions/id/terminal?host=peer&managed=1&managed_run_id=run&attach_only=1&status=off&cols=80&rows=24");
  term.resize(90, 30);
  assert.deepEqual(JSON.parse(sockets[1].sent), { type: "resize", cols: 90, rows: 30 });
  term.close();
});

test("attachment transport preserves peer, credentials and progress; a failure cannot become a partial upload", async () => {
  let upload, path, pct;
  class XHR extends EventTarget {
    upload = new EventTarget();
    open(method, url) { path = url; }
    send(form) {
      upload = this;
      assert.equal(form.get("file").name, "example.txt");
      this.upload.dispatchEvent(Object.assign(new Event("progress"), { lengthComputable: true, loaded: 2, total: 4 }));
    }
  }
  const client = createClient({ XMLHttpRequest: XHR });
  const pending = client.upload({ host: "other", id: "same" }, [new File(["text"], "example.txt")], (n, total) => pct = n / total);
  assert.equal(path, "/api/v1/sessions/same/attachments?host=other");
  assert.ok(upload.withCredentials);
  assert.equal(pct, 0.5);
  upload.status = 413;
  upload.responseText = JSON.stringify({ error: "too large" });
  upload.dispatchEvent(new Event("load"));
  await assert.rejects(pending, { httpStatus: 413, message: "too large" });
});

const store = new Map();
Object.defineProperty(globalThis, "localStorage", { value: {
  getItem: key => store.get(key) ?? null,
  setItem: (key, value) => store.set(key, value),
} });
globalThis.document = { getElementById: () => null };
globalThis.window = { navigator: {}, matchMedia: () => ({ matches: false }) };
const { beginOutgoing, finishOutgoing, reconcileOutgoing, renderOutgoing } = await import("./ui/js/outbox.js");

test("Web attribution survives reload and terminal reconnect but stays off reads and login", async t => {
  const calls = [], urls = [];
  t.mock.method(globalThis, "fetch", async (_, opts) => {
    calls.push(opts.headers["X-AX-Web-Client"]);
    return Response.json({});
  });
  const oldLocation = globalThis.location;
  const oldID = store.get("ax_ui_client_id");
  t.after(() => {
    if (oldID === undefined) store.delete("ax_ui_client_id");
    else store.set("ax_ui_client_id", oldID);
    if (oldLocation === undefined) delete globalThis.location;
    else globalThis.location = oldLocation;
  });
  globalThis.location = { protocol: "https:", host: "gateway" };
  t.mock.method(globalThis, "WebSocket", function (url) {
    urls.push(new URL(url));
    return { readyState: 1, close() {} };
  });
  const { ax } = await import("./ui/js/state.js?caller-first");
  await ax.health();
  await ax.authenticate({});
  await ax.launch({ harness: "claude" });
  const id = calls[2];
  assert.match(id, /^[0-9a-f]{32}$/);
  const { ax: reopened } = await import("./ui/js/state.js?caller-reopened");
  await reopened.launch({ harness: "claude" });
  const route = { path: "/api/v1/sessions/saved/terminal", params: "managed=1" };
  for (const client of [ax, reopened]) client.openTerminal(route, 80, 24).close();
  assert.deepEqual(calls, [undefined, undefined, id, id]);
  assert.deepEqual(urls.map(url => url.searchParams.get("ax_client")), [id, id]);
});

const user = (text, second) => ({ Role: "user", Text: text, Time: new Date(second * 1000).toISOString() });

test("OMP shows distinct pending and recent actions without promoting thoughts or tool bodies", async () => {
  const { renderPaneStatusDock, renderTraceClusterHTML } = await import("./ui/js/target.js");
  const sess = { id: "sample", harness: "omp", state: "live", activity: "working" };
  const trace = [
    { kind: "thought", summary: "private heading", text: "private thoughts" },
    { kind: "tool", status: "running", summary: "Building packages", input: "private command" },
    { kind: "tool", status: "done", summary: "Reading files" },
    { kind: "tool", status: "done", summary: "Checking types" },
    { kind: "tool", status: "running", summary: "Waiting for <tests>" },
  ];
  const dock = {};
  const wrap = { dataset: {}, querySelector: sel => sel === ".surf-status-dock" ? dock : null };
  const st = { turns: [{ Role: "trace", trace }], liveStatus: { phase: "working", summary: "private heading", thinking: "private thoughts", active: trace } };
  const render = () => renderPaneStatusDock(wrap, { pane_id: "example" }, sess, st);
  render();
  const cluster = renderTraceClusterHTML(trace, "sample", { sess, summaryOnly: true, activityInDock: true });
  const visible = dock.innerHTML + cluster;
  assert.doesNotMatch(visible, /private|Reading files|<tests>/);
  for (const label of ["Building packages", "Checking types", "Waiting for &lt;tests&gt;"]) {
    assert.equal(visible.split(`>${label}<`).length - 1, 1);
  }
  assert.match(visible, /aria-expanded="false"/);
  st.liveGutsOpen = true;
  render();
  assert.match(dock.innerHTML, /aria-expanded="true"/);
  assert.doesNotMatch(dock.innerHTML, /private thoughts|private heading/);
  st.liveGutsOpen = false;
  st.liveStatus = { phase: "working", summary: "Working…" };
  trace.at(-1).status = "done";
  render();
  assert.match(dock.innerHTML, /surf-live-summary[^>]*>Building packages</);
  trace[1].status = "done";
  render();
  assert.match(dock.innerHTML, /Last: Waiting for &lt;tests&gt;/);
  const history = renderTraceClusterHTML(trace, "sample", { sess, allowRunning: false, expandAll: true });
  assert.match(history, /surf-trace-label">Waiting for &lt;tests&gt;/);
  assert.match(history, /4 actions/);
  assert.doesNotMatch(history, /private thoughts|private heading|aria-label="running"/);
});

test("agent image and video links open the full file on the Session owner and share thumbnails", async () => {
  await import("./ui/markdown.js");
  const { renderMarkdown } = await import("./ui/js/state.js");
  const s = { id: "abc", host: "mac" };
  const html = renderMarkdown('[View](<file:///work/art%20(1).png> "title") ![Detail](/work/art%20(1).png) `films/final.mp4` films/final.mp4.', "", s);
  assert.equal(html.match(/<img /g)?.length, 1);
  assert.equal(html.match(/<video /g)?.length, 1);
  assert.match(html, /data-media-src="\/api\/v1\/sessions\/abc\/media\?path=%2Fwork%2Fart%20\(1\).png&amp;host=mac"/);
  assert.match(html, /<img src="[^" ]+&amp;thumbnail=1"/);
  assert.match(html, /data-media-kind="video"[^>]*><svg[^>]*class="md-file-ico"/);
  assert.match(html, /class="media-thumb-btn media-video-thumb"[^>]+data-media-open="1"/);
  const poster = renderMarkdown("[![Play](poster.jpg)](movie.webm)", "", s);
  assert.match(poster, /data-media-src="[^" ]+movie.webm&amp;host=mac"[^>]*data-media-kind="video"[^>]*><img src="[^" ]+poster.jpg/);
  assert.doesNotMatch(poster, /media-gallery/);
  assert.match(renderMarkdown("[Open](sandbox:/mnt/data/result.webp)", "", s), /path=%2Fmnt%2Fdata%2Fresult.webp/);
  assert.match(renderMarkdown("![clip](movies/demo.mov)", "", s), /<video /);
  const docs = renderMarkdown("[Report](results.pdf) and `track.mp3`", "", s);
  assert.match(docs, /data-media-kind="pdf"/);
  assert.match(docs, /<audio [^>]*src="[^" ]+track.mp3&amp;host=mac"/);
});

test("external media requires a click, retains signed URLs and never enters the host file API", async () => {
  await import("./ui/markdown.js");
  const { renderMarkdown } = await import("./ui/js/state.js");
  const s = { id: "s" };
  const html = renderMarkdown("![generated](https://cdn.example/art?id=123&sig=a%2Bb) https://cdn.example/view?filename=movie.mp4&token=x [site](https://example.org/)", "", s);
  assert.match(html, /data-media-src="https:\/\/cdn.example\/art\?id=123&amp;sig=a%2Bb"/);
  assert.match(html, /data-media-kind="video"/);
  assert.match(html, /href="https:\/\/example.org\/"/);
  assert.doesNotMatch(html, /<img |<video |\/api\//);
  const site = renderMarkdown("[example.png](https://example.org/gallery) http://example.org/movie.mp4", "", s);
  assert.match(site, /href="http:\/\/example.org\/movie.mp4"/);
  assert.doesNotMatch(site, /data-media-open|\/api\//);
  for (const raw of ["```\n/demo.png\n```", "![x](javascript:bad.png)", "[x](data:text/html,abc.jpg)", "![x](//host/test.png)", "[x](file://host/private.png)"]) {
    assert.doesNotMatch(renderMarkdown(raw, "", s), /data-media-open|<img |<video /, raw);
  }
});

test("mobile media stays inside AgentSwitch with retry, zoom and a way back", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { openMediaLightbox } = await import("./ui/js/modals.js");
  const old = S.modal, matches = MOBILE_MQ.matches;
  t.after(() => { S.modal = old; MOBILE_MQ.matches = matches; });
  MOBILE_MQ.matches = true;
  const controls = {};
  function element(key) {
    return controls[key] ??= { isConnected: true, focus() {}, addEventListener(k, f) { this[k] = f; }, querySelector: element };
  }
  t.mock.method(document, "getElementById", element);
  openMediaLightbox([{ kind: "image", src: "/original", thumbnail: "/thumb", name: "Photo" }]);
  const html = element("modal-backdrop").innerHTML;
  assert.doesNotMatch(html, /target="_blank"|Open raw/);
  assert.match(html, /class="lb-preview" src="\/thumb"/);
  for (const id of ["lb-close", "lb-zoom", "lb-retry"]) assert.match(html, new RegExp(`id="${id}"`));
  element(".lb-img").error();
  assert.equal(element("lb-retry").hidden, false);
  assert.equal(element("lb-zoom").disabled, true);
  assert.match(element("lb-status").textContent, /unavailable/);
});

async function settingsFixture(t, tab = "connections") {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { openSettingsModal, renderSettingsModal } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches, oldWindow = globalThis.window;
  t.after(() => {
    S.modal?.requests?.abort();
    Object.assign(S, prior);
    MOBILE_MQ.matches = mobile;
    globalThis.window = oldWindow;
  });
  MOBILE_MQ.matches = true;
  globalThis.window = { ...oldWindow, location: new URL("https://example.org/") };
  S.snap = { mux: "none", hosts: ["local", "peer", "alias"], peer_status: { peer: "online", alias: "duplicate" },
    sessions: [{ host: "peer", state: "live" }], version: "v1.2.3" };
  const shell = { addEventListener(k, f) { this[k] = f; } };
  const pane = { dataset: { tab }, scrollTop: 0 };
  const bd = { querySelector: s => s === ".set-shell" ? shell : s === ".set-pane" ? pane : bd,
    querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? bd : null);
  const requests = [];
  t.mock.method(globalThis, "fetch", (path, { signal }) => new Promise(resolve => requests.push({ path, signal, resolve })));
  openSettingsModal(tab);
  const reply = async (i, body, status = 200) => {
    requests[i].resolve(Response.json(body, { status }));
    await new Promise(resolve => setImmediate(resolve));
  };
  const click = (id, dataset = {}) => shell.click({ target: { closest: s => s === "button" ? { id, dataset, getAttribute: () => null } : null } });
  return { S, bd, pane, requests, reply, click, renderSettingsModal };
}

test("Settings never guesses SSH or counts the web server as a computer", async t => {
  const { bd, requests, reply, click } = await settingsFixture(t);
  assert.equal(requests[0].path, "/api/v1/hosts");
  assert.match(bd.innerHTML, /1 live Session/);
  assert.doesNotMatch(bd.innerHTML, /SSH|alias|This server|Add a computer/);
  await reply(0, { error: "internal relay error" }, 503);
  assert.match(bd.innerHTML, /last known status/);
  assert.doesNotMatch(bd.innerHTML, /SSH|relay|alias/);
  const refresh = click("set-conn-refresh");
  await reply(1, { relay_enabled: true, connections: [
    { name: "local", kind: "local", status: "gateway" },
    { name: "peer", kind: "relay", status: "online", os: "darwin", mux: "composite", live_sessions: 2, harnesses: ["pi", "<test>"] },
    { name: "other", kind: "ssh", status: "offline", os: "linux", live_sessions: 0 },
  ] });
  await refresh;
  assert.match(bd.innerHTML, /1 of 2 online/);
  assert.match(bd.innerHTML, /macOS · 2 live Sessions/);
  assert.match(bd.innerHTML, /Pi, &lt;test&gt;/);
  assert.match(bd.innerHTML, /peer connects to the server/);
  assert.match(bd.innerHTML, /SSH from the server/);
  assert.match(bd.innerHTML, /<details[^>]+id="set-setup"[\s\S]*ax connect https:\/\/example.org/);
  assert.doesNotMatch(bd.innerHTML, /<test>|relay|1-hop|darwin|composite|gateway|0 live Sessions|Verified/i);
});

test("connection checks survive a redraw, report failure and ignore a replaced computer", async t => {
  const { bd, requests, reply, click, pane } = await settingsFixture(t);
  const inventory = node_id => ({ connections: [{ name: "peer", kind: "relay", status: "online", node_id }] });
  await reply(0, inventory("first"));
  pane.scrollTop = 81;
  const check = () => click("conn-check-peer", { checkHost: "peer" });
  const slow = check();
  assert.match(bd.innerHTML, /Checking…/);
  const refresh = click("set-conn-refresh");
  await reply(2, inventory("first"));
  await refresh;
  await check();
  assert.deepEqual(requests.map(r => r.path), ["/api/v1/hosts", "/api/v1/hosts/peer/check", "/api/v1/hosts"]);
  await reply(1, { host: "peer", online: false, error: "connection timed out" });
  await slow;
  assert.match(bd.innerHTML, /0 of 1 online/);
  assert.match(bd.innerHTML, /Retry connection to peer/);
  assert.match(bd.innerHTML, /timed out/);
  const retry = check();
  await reply(3, { host: "peer", online: true, latency_ms: 375, home: "/private/path" });
  await retry;
  assert.match(bd.innerHTML, /1 of 1 online/);
  assert.match(bd.innerHTML, /375 ms/);
  assert.doesNotMatch(bd.innerHTML, /private|timed out|Retry connection/);
  const late = check(), replace = click("set-conn-refresh");
  await reply(5, inventory("second"));
  await replace;
  await reply(4, { host: "peer", online: true, node_id: "first", latency_ms: 250 });
  await late;
  assert.doesNotMatch(bd.innerHTML, /250 ms|375 ms|Checking…/);
  assert.equal(pane.scrollTop, 81);
});

test("Settings distinguishes a server sign-in, device themes and About from connection setup", async t => {
  const { S, bd, click, reply, renderSettingsModal } = await settingsFixture(t, "general");
  S.authRequired = true;
  S.authIdentity = { provider: "header", subject: "person" };
  S.webTheme = { profiles: [{ id: "day", name: "Paper", built_in: true, appearance: "light" },
    { id: "night", name: "Ink", built_in: true, appearance: "dark" }] };
  S.themeAuto = true;
  S.themeRandom = false;
  await reply(0, { connections: [{ kind: "local", name: "local", status: "gateway", os: "linux" }] });
  assert.match(bd.innerHTML, /Signed in through your server/);
  assert.match(bd.innerHTML, /No computers connected/);
  await click("", { setTab: "appearance" });
  assert.match(bd.innerHTML, /role="switch" aria-checked="true"/);
  assert.match(bd.innerHTML, /id="set-theme-light"[^>]*><option value="day" selected>Paper/);
  assert.match(bd.innerHTML, /id="set-theme-dark"[^>]*><option value="night" selected>Ink/);
  S.modal.tab = "about";
  renderSettingsModal();
  assert.match(bd.innerHTML, /AgentSwitch[\s\S]*v1.2.3/);
  assert.match(bd.innerHTML, /example.org[\s\S]*Linux/);
  assert.doesNotMatch(bd.innerHTML, /Layer-3|gateway|relay|1-hop|config.toml/i);
  S.updateNotice = { kind: "available", latest: "v1.3.0", message: "v1.3.0 available · run ax update" };
  renderSettingsModal();
  assert.match(bd.innerHTML, /<dt>Update<\/dt><dd>v1\.3\.0 available · run ax update<\/dd>/);
  S.updateNotice = null;
});

test("New Session retries a timed-out check without using directory suggestions as a launch gate", async t => {
  const { S } = await import("./ui/js/state.js");
  const { verifyNewSessionHost, browseNewSessionDirs } = await import("./ui/js/modals.js");
  const old = S.modal;
  t.after(() => { S.modal = old; });
  const bd = { querySelector: () => bd, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? bd : null);
  const paths = [];
  const timeout = { online: false, error: "connection timed out" };
  const responses = [timeout, { online: true, harnesses: ["pi"], recent_dirs: ["/work"] }, timeout, timeout, timeout];
  t.mock.method(globalThis, "fetch", async path => {
    paths.push(path);
    return Response.json(responses.shift());
  });
  const m = S.modal = {
    type: "new_session", hostSeq: 0, dirBrowseSeq: 0, fields: ["host", "harness", "dir", "launch"],
    cursor: 0, mode: "normal", values: { host: "mac", dir: "/work", harness: "pi" }, dirTouched: true,
    dirChoices: [], browsedDirs: [], modelsByHarness: {},
  };
  await verifyNewSessionHost(m, "mac", false);
  assert.deepEqual(paths, ["/api/v1/hosts/mac/check", "/api/v1/hosts/mac/check"]);
  assert.equal(m.hostState.status, "online");
  await browseNewSessionDirs(m, "/work", false);
  assert.equal(m.hostState.status, "online");
  assert.equal(m.dirBrowsing, false);
  assert.match(m.dirError, /type a path/);
  assert.ok(m.dirChoices.includes("/work"));
  assert.equal(m.values.dir, "/work");
  assert.doesNotMatch(bd.innerHTML, /id="ns-launch"[^>]*disabled/);
  await verifyNewSessionHost(m, "mac", false);
  assert.equal(paths.length, 5);
  assert.equal(m.hostState.status, "offline");
  assert.match(bd.innerHTML, /id="ns-retry"/);
  assert.match(bd.innerHTML, /id="ns-launch"[^>]*disabled/);
});

test("New Session cancels old host requests and ignores late paths across a switch", async t => {
  const { S } = await import("./ui/js/state.js");
  const { verifyNewSessionHost, browseNewSessionDirs } = await import("./ui/js/modals.js");
  const old = S.modal;
  t.after(() => { S.modal = old; });
  const bd = { querySelector: () => bd, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? bd : null);
  const requests = [];
  t.mock.method(globalThis, "fetch", (path, { signal }) => new Promise(resolve => requests.push({ path, signal, resolve })));
  const m = S.modal = {
    type: "new_session", hostSeq: 0, dirBrowseSeq: 0, fields: ["host", "harness", "dir", "launch"],
    cursor: 0, mode: "normal", values: { host: "mac", dir: "/old-home", harness: "pi", target: "old" },
    hostState: { status: "online", home: "/old-home" }, selectedLocation: { host: "mac" },
    dirChoices: ["/old-home"], browsedDirs: [], modelsByHarness: {},
  };
  const dirs = browseNewSessionDirs(m, "/old-home", false);
  const first = verifyNewSessionHost(m, "first", true);
  assert.ok(requests[0].signal.aborted);
  assert.ok(!m.dirChoices.includes("/old-home"));
  assert.equal(m.selectedLocation, null);
  assert.equal(m.values.target, "");
  const second = verifyNewSessionHost(m, "second", true);
  assert.ok(requests[1].signal.aborted);
  requests[2].resolve(Response.json({ online: true, home: "/second", harnesses: ["pi"] }));
  await second;
  requests[0].resolve(Response.json({ online: true, dirs: ["/old-home/late"] }));
  requests[1].resolve(Response.json({ online: false, error: "connection timed out" }));
  await Promise.all([dirs, first]);
  assert.equal(requests.length, 3);
  assert.equal(m.hostState.status, "online");
  assert.equal(m.values.dir, "/second");
  assert.deepEqual(m.browsedDirs, []);
});

test("Location Client groups follow the backend across hosts, folds and inventory changes", async t => {
  const { S, groupLabel } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { availableLocGroups, locGroupLabel, locationOwner, locationMuxName, muxLabel } = await import("./ui/js/locations.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const target = (host, instance, mux) => {
    const parent_key = `${instance}\0parent`, key = `${parent_key}\0child`;
    return { host, remote: !!host, instance, mux, parent_key, key, session_id: "parent", window_id: "child",
      session: "work", window: "editor", display_path: "work / editor", live: true };
  };
  const locations = [target("workstation", "workstation::tmux::1:2"), target("workstation", "workstation::herdr::socket"),
    target("workstation", "workstation::herdr-app::desktop"), target("server", "server::3:4", "tmux"),
    target("", "tmux::5:6"), target("", "herdr-app::local")];
  const sessions = locations.map((l, i) => ({ id: String(i), host: l.host, state: "live", location_key: l.key }));
  Object.assign(S, { snap: { sessions, locations, mux: "composite", active_muxes: ["tmux", "herdr-app"] },
    groupBy: "none", locGroupBy: "mux", locSelectedKey: "grp:group:mux:tmux", locCollapsed: new Set(["group:mux:tmux"]),
    locHideClosed: true, hostFilter: "", muxFilter: "", stateFilter: "All", query: "", locQuery: "" });
  const groups = () => S.locRows.filter(r => r.kind === "group").map(r => [r.groupName, r.count]);
  const ids = () => S.rows.map(r => r.s.id).sort();
  recomputeRows();
  assert.deepEqual(groups(), [["herdr", 1], ["herdr-app", 2], ["tmux", 3]]);
  assert.deepEqual(ids(), ["0", "3", "4"]);
  assert.equal(locationOwner(locations[3]), "", "remote grouping must not enable local controls");
  assert.equal(S.locRows.filter(r => r.kind === "target").length, 3);
  S.hostFilter = "workstation";
  recomputeRows();
  assert.ok(availableLocGroups().includes("mux"));
  assert.equal(groupLabel("mux"), "Client");
  assert.equal(locGroupLabel("mux"), "Client");
  assert.equal(muxLabel(locationMuxName({ remote: true })), "Unknown Client");
  assert.deepEqual(groups(), [["herdr", 1], ["herdr-app", 1], ["tmux", 1]]);
  assert.deepEqual(ids(), ["0"]);
  S.locSelectedKey = "grp:group:mux:herdr-app";
  S.snap.locations = [locations[2]];
  recomputeRows();
  assert.deepEqual(groups(), [["herdr-app", 1]]);
  assert.deepEqual(ids(), ["2"]);
  S.snap.locations = locations.toReversed();
  S.hostFilter = "";
  recomputeRows();
  assert.deepEqual(ids(), ["2", "5"]);
  S.locQuery = "herdr-app";
  recomputeRows();
  assert.deepEqual(S.locRows.filter(r => r.kind === "target").map(r => r.locKey).sort(), [locations[2].key, locations[5].key].sort());
  S.locQuery = "";
  S.muxFilter = "herdr-app";
  recomputeRows();
  assert.deepEqual(groups(), [["herdr-app", 1]]);
  assert.deepEqual(ids(), ["5"], "the local mux filter must not include remote Targets");
  S.muxFilter = "";
  S.locGroupBy = "host";
  S.locSelectedKey = "grp:group:host:workstation";
  recomputeRows();
  assert.deepEqual(groups(), [["local", 2], ["server", 1], ["workstation", 3]]);
  assert.deepEqual(ids(), ["0", "1", "2"]);
});

test("Tern shares Client groups across hosts and keeps exact desktop and phone destinations", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { canActOnLocation, locationControls, locationOwner, muxLabel } = await import("./ui/js/locations.js");
  const { newSessionDropdownItems } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  assert.equal(muxLabel("tern"), "Tern");
  const make = (host, instance, mux) => {
    const parent_key = `${instance}\0${1}`;
    return { host, instance, mux, remote: !!host, parent_key, key: `${parent_key}\0${2}`,
      session_id: "1", window_id: "2", session: "work", window: "dev", display_path: "work / dev", live: true };
  };
  const locations = [make("", "tern::tern:first", "tern"), make("", "tmux::1:2", "tmux"),
    make("mac", "mac::tern::tern:second"), make("mac", "mac::tmux::1:2"), make("other", "other::tern:third")];
  locations[2].relay_actions = true;
  const sessions = locations.map((l, i) => ({ id: String(i), host: l.host, state: "live", location_key: l.key }));
  Object.assign(S, { snap: { locations, sessions, mux: "composite", active_muxes: ["tmux", "tern"] },
    groupBy: "none", locCollapsed: new Set(), locHideClosed: true, stateFilter: "Live", query: "", hostFilter: "", muxFilter: "" });
  assert.equal(locationOwner(locations[2]), "");
  assert.equal(canActOnLocation(locations[2]), true);
  assert.equal(canActOnLocation(locations[4]), false);
  assert.equal(locationControls(locations[2]).child, "tab");
  assert.equal(locationControls(locations[0]).parent, "Tern session");
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    Object.assign(S, { locGroupBy: "mux", locQuery: "", locSelectedKey: "grp:group:mux:tern" });
    recomputeRows();
    assert.deepEqual(S.locRows.filter(r => r.kind === "group").map(r => [r.label, r.count]), [["Tern", 3], ["tmux", 2]]);
    assert.deepEqual(S.rows.map(r => r.s.id).sort(), ["0", "2", "4"]);
    assert.equal(S.locRows.filter(r => r.kind === "parent" && r.groupHeader === "tern").length, 3);
    for (const group of ["host", "none", "mux"]) {
      S.locGroupBy = group;
      S.locQuery = "TeRn";
      recomputeRows();
      assert.deepEqual(S.locRows.filter(r => r.kind === "target").map(r => r.loc.instance).sort(),
        [locations[0], locations[2], locations[4]].map(l => l.instance).sort());
    }
    for (const forkSource of [null, sessions[1]]) {
      for (const [host, want] of [["local", locations[0]], ["mac", locations[2]], ["other", locations[4]]]) {
        const items = newSessionDropdownItems({ fields: ["target"], cursor: 0, values: { host }, ddFilter: "tern", forkSource });
        const exact = items.filter(it => it.loc?.window_id);
        assert.equal(exact.length, 1);
        assert.match(exact[0].meta, /Tern/);
        assert.deepEqual([exact[0].loc.instance, exact[0].loc.session_id, exact[0].loc.window_id], [want.instance, "1", "2"]);
        assert.ok(items.some(it => it.loc?.instance === want.instance && !it.loc.window_id));
      }
    }
  }
});

test("Location moves name the destination level without exposing generic Client classifications", async t => {
  const { S } = await import("./ui/js/state.js");
  const { openMoveOrSwapLocationModal } = await import("./ui/js/modals.js");
  const prior = { ...S };
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); });
  const loc = { instance: "tmux::server", session_id: "s", window_id: "w", live: true };
  const src = { kind: "target", key: "src", live: true, loc };
  Object.assign(S, { readOnly: false, allLocRows: [src], snap: { mux: "tmux", sessions: [],
    controls: { ParentName: "tmux session", ChildName: "window", Swap: true } } });
  openMoveOrSwapLocationModal("move", src);
  assert.match(S.flashText, /live tmux session to move into/);
  openMoveOrSwapLocationModal("swap", src);
  assert.match(S.flashText, /live window to swap with/);
  S.snap.controls = { parent_name: "parent Location", child_name: "child Location", can_swap: true };
  openMoveOrSwapLocationModal("move", src);
  assert.match(S.flashText, /live Location to move into/);
  openMoveOrSwapLocationModal("swap", src);
  assert.match(S.flashText, /live Location to swap with/);
  loc.instance = "tern::server";
  openMoveOrSwapLocationModal("move", src);
  assert.match(S.flashText, /cannot move this tab/);
});

function rexWindow(instance = "rex::rex:25674ed4-572f-4924-a599-0f9eba0577f3") {
  const session_id = "session:8eb5069d-f329-46c6-bee4-1096866e889e";
  const window_id = "window:d3d58b25-0a79-49d6-83d8-a644b190c892";
  const parent_key = `${instance}\0${session_id}`;
  const loc = { instance, session_id, window_id, key: `${parent_key}\0${window_id}`, parent_key, live: true,
    session: "project:one", window: "editor:two", display_path: "project:one / editor:two", mux: "rex" };
  const panes = ["block:a6ca075a-edd5-427a-ad9b-cd55048a3220", "block:34a81dd5-0296-433b-8c75-884eb3f45744"].map((pane_id, i) => {
    const id = i ? "proc-1920" : "conversation";
    const session = { id, key: id, state: "live", mux: "rex", harness: i ? "shell" : "pi", non_agent: !!i, location_key: loc.key,
      pane_id: instance.startsWith("rex::") ? `rex::${pane_id}` : pane_id, locator: `rex:${pane_id}` };
    return { pane_id, session_id: id, session, kind: i ? "shell" : "agent", left: i * 500, top: 0, width: 499, height: 999, active: !i };
  });
  const layout = { mux: "rex", location: loc, live: true, controllable: true, panes, active_pane_id: panes[0].pane_id,
    window_width: 999, window_height: 999 };
  return { loc, layout, agent: panes[0], shell: panes[1] };
}

test("desktop and phone find Rex Targets by raw ID and launch with full identity, never closed namesakes", async t => {
  const { S, MOBILE_MQ, rexLabel } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { locationOwner, locationControls, locationMuxName } = await import("./ui/js/locations.js");
  const { newSessionDropdownItems } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const { loc, agent } = rexWindow();
  const old = { ...rexWindow("rex::rex:93594ef7-13d3-460c-9cc5-53a76013d167").loc, live: false };
  const remote = { ...rexWindow(`mac::${loc.instance}`).loc, mux: "", remote: true, host: "mac" };
  const sessions = [agent.session, { id: "elsewhere", host: "mac", state: "live", location_key: remote.key }];
  Object.assign(S, { snap: { locations: [loc, old, remote], sessions, mux: "composite", active_muxes: ["tmux", "rex"],
    mux_controls: { rex: { ParentName: "Rex session", ChildName: "window", Reorder: true } } },
    groupBy: "none", locCollapsed: new Set(), locHideClosed: true, stateFilter: "Live", hostFilter: "", muxFilter: "" });
  assert.equal(locationOwner({ instance: loc.instance.slice(5) }), "rex");
  assert.equal(locationOwner(remote), "");
  assert.equal(locationMuxName(remote), "rex");
  assert.equal(locationControls(loc).parent, "Rex session");
  assert.equal(locationControls(loc).reorder, true);
  assert.equal(rexLabel(agent.session.locator), "block 048a3220");
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    Object.assign(S, { locGroupBy: "mux", locSelectedKey: "grp:group:mux:rex", locQuery: "", query: "" });
    recomputeRows();
    assert.deepEqual(S.locRows.filter(r => r.kind === "group").map(r => [r.label, r.count]), [["Rex", 2]]);
    S.committedMode = "filter";
    S.query = agent.pane_id;
    recomputeRows();
    assert.deepEqual(S.rows.map(r => r.s.id), ["conversation"]);
    S.locQuery = loc.window_id;
    recomputeRows();
    assert.ok(S.locRows.some(r => r.kind === "target" && r.loc.key === loc.key));
    for (const forkSource of [null, agent.session]) {
      for (const ddFilter of ["rex", loc.window_id, "editor:two"]) {
        const items = newSessionDropdownItems({ fields: ["target"], cursor: 0, values: { host: "local" }, ddFilter, forkSource });
        if (ddFilter === "rex") assert.deepEqual(items.filter(it => it.newTarget).map(it => it.owner), ["rex"]);
        const targets = items.filter(it => it.loc?.window_id);
        assert.deepEqual(targets.map(({ loc: l }) => [l.instance, l.session_id, l.window_id]), [[loc.instance, loc.session_id, loc.window_id]]);
      }
    }
  }
});

test("move filters foreign muxes and rejects a Rex destination or owner replaced while the sheet is open", async t => {
  const { S } = await import("./ui/js/state.js");
  const { openMoveSessionModal } = await import("./ui/js/modals.js");
  const prior = { ...S };
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); });
  const sheet = { classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => ["modal-backdrop", "pop-filter-in"].includes(id) ? sheet : null);
  const { agent, loc } = rexWindow();
  const dest = { ...loc, window_id: "window:9a58390d-b873-4867-967c-76a059420614" };
  dest.key = `${dest.parent_key}\0${dest.window_id}`;
  const tmux = { ...loc, key: "tmux::socket\0$2\0@1", parent_key: "tmux::socket\0$2",
    session_id: "$2", window_id: "@1", mux: "tmux", instance: "tmux::socket" };
  S.snap = { sessions: [agent.session], locations: [loc, dest, tmux], active_muxes: ["tmux", "rex"], mux: "composite" };
  Object.assign(S, { readOnly: false, locCollapsed: new Set(), locQuery: "", muxFilter: "", hostFilter: "" });
  const { recomputeRows } = await import("./ui/js/sessions.js");
  recomputeRows();
  const sent = [];
  let inspection;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    if (path.endsWith("/inspect")) return Response.json(inspection);
    sent.push([path, JSON.parse(opts.body)]);
    return Response.json({ ok: true });
  });
  openMoveSessionModal([agent.session]);
  const { apply, items } = S.modal;
  assert.ok(items.every(row => row.loc.instance === loc.instance));
  const target = items.find(row => row.loc.window_id === dest.window_id);
  S.snap.locations = [loc];
  await assert.rejects(apply(target), /changed/);
  S.snap.locations.push(dest);
  S.snap.sessions = [{ ...agent.session, pane_id: "rex::block:changed" }];
  await assert.rejects(apply(target), /changed/);
  S.snap.sessions = [agent.session];
  await apply(target);
  assert.deepEqual(sent, [["/api/v1/sessions/conversation/move", { destination: serializeLocation(dest) }]]);
  const managed = { ...agent.session, managed: true, managed_run_id: "original", location_keys: [tmux.key] };
  S.snap.sessions = [managed];
  S.snap.locations.push(tmux);
  recomputeRows();
  openMoveSessionModal([managed]);
  const cross = S.modal.items.find(row => row.loc.instance === tmux.instance && row.kind === "target");
  assert.ok(cross);
  assert.deepEqual(S.modal.items, [cross]);
  assert.match(S.modal.title, /Prefer Location/);
  for (const change of [{ managed_run_id: "replacement" }, { location_keys: [] }, { managed: false }]) {
    S.snap.sessions = [{ ...managed, ...change }];
    await assert.rejects(S.modal.apply(cross), /changed/);
  }
  S.snap.sessions = [managed];
  for (const change of [{ run_id: "replacement" }, { location_keys: undefined }, { location_keys: [loc.key] }, { managed: false }]) {
    inspection = { ...managed, run_id: "original", ...change };
    await assert.rejects(S.modal.apply(cross), /changed/);
  }
  inspection = { ...managed, run_id: "original" };
  await S.modal.apply(cross);
  assert.deepEqual(sent.slice(1), [["/api/v1/sessions/conversation/move",
    { destination: serializeLocation(tmux), run_id: "original", preference_only: true }]]);
});

test("closed Rex history does not become live when a new server reuses the same labels", async t => {
  const { S } = await import("./ui/js/state.js");
  const { rexHistory } = await import("./ui/js/locations.js");
  const { recomputeRows, restoreTarget } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); });
  const { loc, agent } = rexWindow();
  const old = { ...rexWindow("rex::rex:93594ef7-13d3-460c-9cc5-53a76013d167").loc, live: false, latest: ["older"] };
  const stopped = { id: "older", state: "stopped", harness: "pi" };
  Object.assign(S, { snap: { mux: "composite", sessions: [agent.session, stopped], locations: [old, loc], active_muxes: ["rex", "tmux"] },
    stateFilter: "All", locCollapsed: new Set(), locHideClosed: false, locSelectedKey: "__all__", locQuery: "", query: "", muxFilter: "", hostFilter: "" });
  recomputeRows();
  assert.equal(rexHistory(stopped), true);
  assert.equal(rexHistory(agent.session), false);
  assert.equal(S.locRows.find(r => r.kind === "target" && r.loc.key === old.key)?.live, false);
  const fetch = t.mock.method(globalThis, "fetch", async () => Response.json({ ok: true }));
  await restoreTarget(stopped);
  assert.equal(fetch.mock.callCount(), 0);
  assert.match(S.flashText, /Move to Location/);
});

test("Rex actions pin the addressed shell, not the active agent, and reject stale replacement", async t => {
  const { S, targetRouteURL, parseRouteURL } = await import("./ui/js/state.js");
  const { createTargetState, runTargetAction, applyNewTargetLayout } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); });
  const { layout, shell, loc, agent } = rexWindow();
  const { instance, session_id, window_id } = loc;
  assert.deepEqual(parseRouteURL(new URL(targetRouteURL(loc, shell.pane_id), "https://example.test")),
    { kind: "target", location: { instance, session_id, window_id }, paneId: shell.pane_id });
  const sent = [];
  Object.assign(S, { readOnly: false, snap: { sessions: [agent.session, shell.session] }, target: createTargetState(layout) });
  // Force the HTTP path, with navigation away while the response is in flight.
  const ws = globalThis.WebSocket;
  t.after(() => { globalThis.WebSocket = ws; });
  globalThis.WebSocket = undefined;
  t.mock.method(globalThis, "fetch", async (url, opts) => {
    sent.push([url, JSON.parse(opts.body)]);
    S.target = null;
    return Response.json(layout);
  });
  await runTargetAction("next_layout");
  assert.deepEqual(sent, []);
  for (const action of ["resize_pane", "close_pane"]) {
    S.target = createTargetState(layout);
    assert.equal(S.target.activePaneId, agent.pane_id);
    await runTargetAction(action, { pane_id: shell.pane_id, direction: "left", amount: 25 });
    const [url, body] = sent.shift();
    assert.equal(url, "/api/v1/targets/action");
    assert.deepEqual([body.action, body.pane_id, body.session_id, body.location],
      [action, shell.pane_id, shell.session_id, serializeLocation(loc)]);
  }
  S.target = createTargetState(layout, { preferPaneId: shell.pane_id });
  S.target.ptyMap[shell.pane_id] = { status: "connecting" };
  applyNewTargetLayout({ ...layout, panes: [agent] }, { preserveActive: true });
  assert.equal(S.target.ptyMap[shell.pane_id], undefined);
  assert.match(S.target.layoutError, /changed/);
  assert.notEqual(S.target.activePaneId, agent.pane_id);
});

test("Rex Screen uses pinned agent and shell streams, never tmux; relay is Session-only", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { createTargetState, effectivePaneMode, paneTerminalRoute, openMobileTargetMenu } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const sheet = { classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? sheet : null);
  MOBILE_MQ.matches = true;
  for (const instance of [undefined, "rex:25674ed4-572f-4924-a599-0f9eba0577f3"]) {
    const { layout, loc, agent, shell } = rexWindow(instance);
    Object.assign(S, { readOnly: false, snap: { sessions: [agent.session, shell.session] }, terminalEnabled: true,
      target: createTargetState(layout, { paneModes: { [agent.pane_id]: "pty" } }) });
    for (const [pane, path] of [[agent, "/api/v1/sessions/conversation/terminal"], [shell, "/api/v1/locations/terminal"]]) {
      assert.equal(effectivePaneMode(pane), "pty");
      const route = paneTerminalRoute(pane);
      assert.equal(route.path, path);
      assert.deepEqual(Object.fromEntries(route.params), { instance: loc.instance, session_id: loc.session_id, window_id: loc.window_id,
        pane_id: pane.pane_id, attach_only: "1", status: "off" });
      assert.equal(paneTerminalRoute(pane).key, route.key);
    }
    openMobileTargetMenu();
    assert.match(sheet.innerHTML, /aria-pressed="true">Screen</);
    assert.doesNotMatch(sheet.innerHTML, /Attach file/);
    for (const status of ["connecting", "connected", "closed", "connecting", "connected"]) {
      S.target.ptyMap[agent.pane_id] = { status };
      openMobileTargetMenu();
      assert.equal(sheet.innerHTML.includes("Attach file"), status === "connected", status);
    }
    assert.match(sheet.innerHTML, /Resize right/);
    assert.match(sheet.innerHTML, /Split side-by-side/);
    assert.doesNotMatch(sheet.innerHTML, /PTY|Cycle pane layout|Restore Location|Restore Target/);
    S.snap.sessions = [{ ...agent.session, pane_id: shell.pane_id }];
    assert.equal(paneTerminalRoute(agent), null);
    S.snap.sessions = [{ ...agent.session, location_key: `old-server\0${loc.session_id}\0${loc.window_id}` }];
    assert.equal(paneTerminalRoute(agent), null);
    S.snap.sessions = [];
    for (const k of ["live", "controllable"]) {
      layout[k] = false;
      assert.equal(effectivePaneMode(agent), "surface");
      assert.equal(paneTerminalRoute(agent), null);
      layout[k] = true;
    }
    S.terminalEnabled = false;
    assert.equal(effectivePaneMode(shell), "surface");
    openMobileTargetMenu();
    assert.match(sheet.innerHTML, /disabled aria-describedby="pty-reason">Screen</);
    assert.match(sheet.innerHTML, /disabled on this server/);
    Object.assign(agent.session, { host: "mac", key: "mac/conversation" });
    agent.session_id = "mac/conversation";
    Object.assign(layout, { relay: true, controllable: false, panes: [agent] });
    S.relayTerminalEnabled = true;
    const remote = paneTerminalRoute(agent);
    assert.equal(remote.path, "/api/v1/sessions/conversation/terminal?host=mac");
    assert.deepEqual(Object.fromEntries(remote.params), { attach_only: "1", status: "off" });
    openMobileTargetMenu();
    assert.doesNotMatch(sheet.innerHTML, /Resize right|Split side-by-side|New Location|New Target/);
    S.relayTerminalEnabled = false;
    assert.equal(paneTerminalRoute(agent), null);
    S.readOnly = true;
    S.relayTerminalEnabled = true;
    assert.equal(effectivePaneMode(agent), "surface");
    assert.equal(paneTerminalRoute(agent), null);
  }
});

test("managed focus, peer Move and legacy native layouts cannot route to another client", async t => {
  const { S } = await import("./ui/js/state.js");
  const { focusHostSession } = await import("./ui/js/sessions.js");
  const { canActOnLocation } = await import("./ui/js/locations.js");
  const { agent, layout, loc } = rexWindow();
  const managed = { ...agent.session, managed: true, managed_run_id: "run", location_keys: [loc.key] };
  const prior = S.snap;
  t.after(() => { S.snap = prior; });
  S.snap = { sessions: [managed] };
  const calls = [];
  t.mock.method(globalThis, "fetch", async path => {
    calls.push(path);
    return Response.json(layout);
  });
  assert.equal(canActOnLocation(loc), false);
  assert.equal(canActOnLocation({ ...loc, window_id: "", key: loc.parent_key }), false);
  assert.equal(canActOnLocation({ ...loc, window_id: "other", key: `${loc.parent_key}\0other` }), true);
  const client = createClient();
  await focusHostSession(agent.session);
  for (const row of [managed, { ...managed, managed: false }, { ...managed, managed_run_id: "" }]) {
    await focusHostSession(row);
    await assert.rejects(client.focus(row), { code: "session_changed" });
  }
  await assert.rejects(client.move({ ...managed, host: "peer", key: "peer/conversation" }, loc));
  await assert.rejects(client.move(managed, { ...loc, window_id: "different" }));
  await assert.rejects(client.sessionTarget(managed), { code: "session_changed" });
  assert.deepEqual(calls, ["/api/v1/sessions/conversation/target"]);
});

test("managed PTY uses the Session generation on every mux and desktop or phone, never a viewer pin", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { createTargetState, effectivePaneMode, paneTerminalRoute, openMobileTargetMenu, targetPaneActions } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const sheet = { classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? sheet : null);
  const { layout, agent, shell } = rexWindow();
  Object.assign(agent.session, { managed: true, managed_run_id: "run-one" });
  Object.assign(S, { readOnly: false, terminalEnabled: true, snap: { sessions: [agent.session, shell.session] },
    target: createTargetState(layout, { paneModes: { [agent.pane_id]: "pty" }, yolo: true, args: "--extra" }) });
  // Real native split: the neighboring shell is still pinned to its own Rex block.
  for (const pane of [agent, shell]) {
    const actions = targetPaneActions(S.target, pane);
    assert.equal(actions.canSplit, false);
    assert.equal(actions.canClosePane, false);
    assert.equal(actions.canZoom, false);
  }
  assert.equal(targetPaneActions(S.target, agent).canFocusHost, false);
  assert.equal(paneTerminalRoute(shell).params.get("pane_id"), shell.pane_id);
  assert.equal(paneTerminalRoute(agent).nativeSize, false);
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    for (const mux of ["tmux", "tern", "zellij", "herdr", "herdr-app", "rex", "custom", "none"]) {
      layout.mux = mux;
      layout.location = mux === "none" ? {} : { instance: "old", session_id: "$1", window_id: "@2" };
      agent.pane_id = "%3";
      layout.active_pane_id = agent.pane_id;
      layout.panes = [agent];
      layout.controllable = false;
      layout.managed = true;
      S.target = createTargetState(layout, { paneModes: { "%3": "pty" } });
      assert.equal(effectivePaneMode(agent), "pty", mux);
      const route = paneTerminalRoute(agent);
      assert.equal(route.path, "/api/v1/sessions/conversation/terminal");
      assert.deepEqual(Object.fromEntries(route.params), { managed: "1", managed_run_id: "run-one", attach_only: "1", status: "off" });
      openMobileTargetMenu();
      assert.match(sheet.innerHTML, /aria-pressed="true">PTY</);
      assert.doesNotMatch(sheet.innerHTML, /Focus on host|Move to Location|Move to Target|Split side-by-side|Resize right|>Screen</);
    }
  }
  const first = paneTerminalRoute(agent);
  for (const change of [{ state: "stopped" }, { managed_run_id: "" }, { managed_run_id: "run-two" }, { non_agent: true }]) {
    S.snap.sessions = [{ ...agent.session, ...change }];
    assert.equal(paneTerminalRoute(agent), null);
    assert.equal(effectivePaneMode(agent), "surface");
  }
  S.snap.sessions = [];
  agent.session.managed_run_id = "run-two";
  assert.notEqual(paneTerminalRoute(agent).key, first.key);
  agent.session_id = "other";
  assert.equal(paneTerminalRoute(agent), null);
  agent.session_id = "conversation";
  S.readOnly = true;
  assert.equal(paneTerminalRoute(agent), null);
  S.readOnly = false;
  S.terminalEnabled = false;
  assert.equal(paneTerminalRoute(agent), null);
});

test("remote managed PTY keeps the owner and distinguishes relay permission from SSH", async t => {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, effectivePaneMode, paneTerminalRoute } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const session = { id: "one", host: "mac", state: "live", managed: true, managed_run_id: "owner-run" };
  const pane = { pane_id: "managed:mac/one", kind: "agent", session_id: "mac/one", session };
  const layout = { live: true, managed: true, mux: "tern", panes: [pane] };
  Object.assign(S, { readOnly: false, snap: { sessions: [{ ...session, host: "", managed_run_id: "wrong" }] },
    target: createTargetState(layout, { paneModes: { [pane.pane_id]: "pty" } }) });
  for (const relay of [true, false]) {
    layout.relay = relay;
    S.terminalEnabled = !relay;
    S.relayTerminalEnabled = relay;
    const route = paneTerminalRoute(pane);
    assert.equal(route.path, "/api/v1/sessions/one/terminal?host=mac");
    assert.equal(route.params.get("managed_run_id"), "owner-run");
    assert.equal(effectivePaneMode(pane), "pty");
    S.terminalEnabled = relay;
    S.relayTerminalEnabled = !relay;
    assert.equal(paneTerminalRoute(pane), null);
    assert.equal(effectivePaneMode(pane), "surface");
  }
});

test("Projects and Clients are scoped filters, not Targets or connection evidence", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { canSetProject, clientSummary } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const one = { kind: "web", id: "aaaa1111bbbb" }, two = { ...one, id: "aaaa2222bbbb" };
  const history = { client_count: 1, clients: [one], last_visit: { ...one, at: "2026-01-01T00:00:00Z" } };
  const first = { id: "Same", harness: "pi", state: "", labels: ["project=App"], client_history: history };
  const second = { ...first, id: "same", labels: ["project=app"], client_history: { client_count: 1, clients: [two] } };
  const peer = { ...first, host: "peer", key: "peer/Same" };
  const sessions = [first, second, peer, { ...first, id: "pane", non_agent: true }];
  Object.assign(S, { snap: { sessions, locations: [], mux: "none" }, groupBy: "none", locGroupBy: "none",
    locCollapsed: new Set(), locHideClosed: true, stateFilter: "All", query: "", locQuery: "", hostFilter: "", muxFilter: "" });
  assert.match(clientSummary(history), /Clients: 1 .*Last visit: Web aaaa…bbbb .*Last interaction: unknown/);
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    S.locSelectedKey = "__all__";
    recomputeRows();
    const logical = S.locRows.filter(r => r.kind === "logical");
    assert.equal(logical.length, 4);
    assert.ok(logical.every(r => !r.loc && !r.live));
    assert.equal(new Set(logical.map(r => r.label)).size, 4);
    for (const [id, expected] of [["App", [first, peer]], ["app", [second]], [one.id, [first]], [two.id, [second]]]) {
      S.locSelectedKey = logical.find(r => r.label === id || r.key.endsWith(":" + id)).key;
      recomputeRows();
      assert.deepEqual(new Set(S.rows.map(r => r.s)), new Set(expected));
    }
    S.hostFilter = "peer";
    recomputeRows();
    assert.deepEqual(S.locRows.filter(r => r.kind === "logical").map(r => r.label), ["App"]);
    S.hostFilter = "";
  }
  S.readOnly = true;
  assert.equal(canSetProject(first), false);
  S.readOnly = false;
  assert.equal(canSetProject(peer), false);
  assert.equal(canSetProject(first), true);
});

test("live managed Sessions appear once across verified Targets and remain visible without one", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { newSessionDropdownItems } = await import("./ui/js/modals.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const { loc, agent } = rexWindow();
  const other = { ...loc, mux: "tmux", key: "other", parent_key: "tmux", instance: "tmux::sock" };
  const former = { ...loc, key: "former", latest: [agent.session.id] };
  const sessions = [{ ...agent.session, managed: true, location_keys: [loc.key, other.key] },
    { id: "alone", state: "live", managed: true, harness: "omp" }];
  Object.assign(S, { snap: { locations: [loc, other, former], sessions, active_muxes: ["tmux", "rex"] },
    groupBy: "none", locCollapsed: new Set(), locHideClosed: true, stateFilter: "Live", query: "", locQuery: "", hostFilter: "", muxFilter: "" });
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    for (const [scope, ids] of [["__live__", ["alone", "conversation"]], ["__none__", ["alone"]],
      [`loc:${loc.key}`, ["conversation"]], ["loc:other", ["conversation"]], ["loc:former", []]]) {
      S.locSelectedKey = scope;
      recomputeRows();
      assert.deepEqual(S.rows.map(r => r.s.id).sort(), ids, scope);
    }
  }
  S.snap = { locations: [], sessions, mux: "none", mux_active: false, headless_launch: true };
  const choices = () => newSessionDropdownItems({ fields: ["target"], cursor: 0, values: { host: "local" }, ddFilter: "" });
  assert.deepEqual(choices().map(item => [item.label, item.loc]), [["No Location", null]]);
  S.snap.headless_launch = false;
  assert.deepEqual(choices(), []);
});

test("only an explicit stopped PTY switch can resume, with no old Target pins or repeat on reconnect", async t => {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, paneTerminalRoute } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const session = { id: "saved", state: "stopped", harness: "omp" };
  const pane = { pane_id: "%1", kind: "agent", session_id: session.id, session };
  const layout = { mux: "tmux", live: false, panes: [pane], location: { instance: "old", session_id: "$1", window_id: "@1" } };
  Object.assign(S, { readOnly: false, terminalEnabled: true, snap: { mux: "tmux", sessions: [session] },
    target: createTargetState(layout, { yolo: true, args: "--model fast" }) });
  const route = () => paneTerminalRoute(pane);
  const attach = { status: "off", attach_only: "1" };
  assert.deepEqual(Object.fromEntries(route().params), attach);
  S.target.resumeKey = session.id;
  const opening = route();
  assert.deepEqual(Object.fromEntries(opening.params), { status: "off", resume: "1", yolo: "1", args: "--model fast" });
  S.target.resumeKey = "";
  assert.equal(route().key, opening.key);
  assert.deepEqual(Object.fromEntries(route().params), attach);
  layout.mux = "rex";
  assert.deepEqual(Object.fromEntries(route().params), attach);
  S.snap.mux = "none";
  assert.equal(route(), null);
  S.snap.headless_launch = true;
  S.target.resumeKey = session.id;
  assert.equal(route().params.get("resume"), "1");
  Object.assign(session, { host: "peer", state: "live" });
  Object.assign(layout, { mux: "herdr", live: true });
  pane.session_id = "peer/saved";
  S.target.resumeKey = pane.session_id;
  assert.deepEqual(Object.fromEntries(route().params), attach);
});

test("a live Tern pane cannot inherit an interactive terminal from tmux", async t => {
  const { S, cellPlainText } = await import("./ui/js/state.js");
  assert.equal(cellPlainText("age", { last: "0001-01-01T00:00:00Z" }), "");
  const { effectivePaneMode } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  S.terminalEnabled = true;
  S.target = { layout: { live: true, mux: "tern" }, paneModes: { a: "pty" } };
  assert.equal(effectivePaneMode({ pane_id: "a", kind: "agent" }), "surface");
  assert.equal(effectivePaneMode({ pane_id: "b", kind: "shell" }), "surface");
  S.target.layout.mux = "tmux";
  assert.equal(effectivePaneMode({ pane_id: "a", kind: "agent" }), "pty");
});

test("Session view selection respects the owner and explains unavailable PTY without sibling Targets", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { createTargetState, effectivePaneMode, openMobileTargetMenu } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const sheet = { classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? sheet : null);
  const session = { id: "one", host: "mac", harness: "pi", state: "live" };
  const pane = { pane_id: "mac/one", kind: "agent", session_id: "mac/one", session };
  const layout = { live: true, mux: "tmux", relay: true, location: { session: "work" },
    panes: [pane], siblings: [{ label: "Alpha sibling" }, { label: "Beta sibling" }] };
  S.target = createTargetState(layout, { paneModes: { "mac/one": "pty" } });
  S.terminalEnabled = false;
  S.relayTerminalEnabled = true;
  for (const phone of [true, false]) {
    MOBILE_MQ.matches = phone;
    layout.mux = "tmux";
    layout.relay = true;
    S.readOnly = false;
    assert.equal(effectivePaneMode(pane), "pty");
    openMobileTargetMenu();
    assert.match(sheet.innerHTML, /aria-pressed="true">PTY</);
    assert.match(sheet.innerHTML, />Chat</);
    assert.match(sheet.innerHTML, />Settings</);
    assert.doesNotMatch(sheet.innerHTML, /Targets ·|Locations ·|Alpha sibling|Beta sibling|New Location|New Target|data-mt-sib/);
    for (const [mux, relay, readOnly, explanation] of [
      ["tern", true, false, /Open this Location in Tern/],
      ["tmux", false, false, /enable Web terminals/],
      ["tmux", true, true, /write access/],
    ]) {
      layout.mux = mux;
      layout.relay = relay;
      S.readOnly = readOnly;
      assert.equal(effectivePaneMode(pane), "surface");
      openMobileTargetMenu();
      assert.match(sheet.innerHTML, /disabled aria-describedby="pty-reason">PTY</);
      assert.match(sheet.innerHTML, explanation);
    }
  }
});

test("first inventory includes delegates and native subagents unless desktop starts on configured All Locations", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { acceptSnapshot } = await import("./ui/js/events.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(window, "matchMedia", query => ({ matches: query.includes("max-width") && MOBILE_MQ.matches }));
  const loc = { key: "a", parent_key: "p", session_id: "p", window_id: "a", live: true };
  const sessions = [
    { id: "top", state: "live", location_key: loc.key },
    { id: "worker", state: "live", location_key: loc.key, labels: ["ax.parent=top"] },
    { id: "native", state: "live", location_key: loc.key, subagent: true },
    { id: "past", state: "stopped" },
    { id: "arch", state: "stopped", archived: true, subagent: true },
  ];
  const ids = () => S.rows.map(r => r.s.id);
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    const fresh = await import(`./ui/js/state.js?picker-phone=${phone}`);
    for (const setting of ["live", "all"]) {
      const snap = { sessions, locations: [loc], default_location: setting, ui_prefs: { groupBy: "none" } };
      Object.assign(S, { ...fresh.S, readOnly: true });
      acceptSnapshot(snap, false);
      const topOnly = !phone && setting === "all";
      assert.equal(S.locSelectedKey, topOnly ? "__all__" : "__live__");
      recomputeRows();
      assert.deepEqual(ids(), topOnly ? ["past", "top"] : ["native", "top", "worker"]);
      assert.equal(S.hiddenWorkerCount, topOnly ? 2 : 0);
      if (!phone && !topOnly) {
        S.locSelectedKey = "__all__";
        recomputeRows();
        assert.deepEqual(ids(), ["native", "past", "top", "worker"]);
      }
      S.stateFilter = "Live";
      acceptSnapshot({ ...snap, default_location: "live" }, false);
      recomputeRows();
      assert.deepEqual(ids(), ["top"]);
      assert.equal(S.hiddenWorkerCount, 2);
      assert.equal(S.locSelectedKey, phone ? "__live__" : "__all__");
    }
  }
});

test("mobile global drawer switches preserve inclusive and explicit top-level ranges", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { globalLocationState } = await import("./ui/js/locations.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  MOBILE_MQ.matches = true;
  const sessions = [{ id: "worker", state: "live", labels: ["ax.parent=top"] },
    { id: "native", state: "stopped", subagent: true }, { id: "top", state: "live" },
    { id: "arch", state: "stopped", archived: true, subagent: true }];
  Object.assign(S, { snap: { sessions }, groupBy: "none", locSelectedKey: "__live__",
    hostFilter: "", muxFilter: "", query: "", locQuery: "" });
  for (const [from, key, want, ids] of [
    ["Live + subagents", "__all__", "All + subagents", ["native", "top", "worker"]],
    ["All + subagents", "__live__", "Live + subagents", ["top", "worker"]],
    ["Live", "__all__", "All", ["top"]],
    ["All", "__live__", "Live", ["top"]],
    ["Working", "__live__", "Live + subagents", ["top", "worker"]],
  ]) {
    S.stateFilter = globalLocationState(key, from);
    recomputeRows();
    assert.equal(S.locSelectedKey, key);
    assert.equal(S.stateFilter, want);
    assert.deepEqual(S.rows.map(r => r.s.id).sort(), ids);
  }
});

test("mobile global Location choices and State counts share the filtered inventory", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  MOBILE_MQ.matches = true;
  const sessions = Array.from({ length: 106 }, (_, i) => ({
    host: i === 105 ? "other" : "mac", id: String(i), state: i < 5 ? "live" : "stopped",
  }));
  Object.assign(S, { snap: { sessions, locations: [] }, groupBy: "none", locHideClosed: true,
    locSelectedKey: "__live__", stateFilter: "All", hostFilter: "", query: "", locQuery: "" });
  recomputeRows();
  assert.equal(S.locSelectedKey, "__all__");
  assert.equal(S.rows.length, 106);
  assert.deepEqual(S.scopeCounts, { All: 106, Live: 5, "Needs you": 0, Working: 0, Idle: 5,
    "All + subagents": 106, "Live + subagents": 5, Subagents: 0, Archived: 0 });
  S.stateFilter = "Live";
  recomputeRows();
  assert.equal(S.locSelectedKey, "__live__");
  assert.equal(S.rows.length, 5);
  S.stateFilter = "All";
  S.hostFilter = "other";
  recomputeRows();
  assert.equal(S.rows.length, 1);
  assert.deepEqual(S.scopeCounts, { All: 1, Live: 0, "Needs you": 0, Working: 0, Idle: 0,
    "All + subagents": 1, "Live + subagents": 0, Subagents: 0, Archived: 0 });
});

test("desktop and phone scopes distinguish delegation from native identity and retain worker alerts", async t => {
  const { S, MOBILE_MQ, parseRouteURL } = await import("./ui/js/state.js");
  const { recomputeRows, renderNavbar } = await import("./ui/js/sessions.js");
  const { findSessionForRoute } = await import("./ui/js/events.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const bars = { "nav-left": { querySelector: () => null }, "nav-right": {}, "sessions-toolbar": { querySelector: () => null } };
  t.mock.method(document, "getElementById", id => bars[id]);
  const worker = Object.freeze({ id: "worker", host: "mac", state: "live", labels: ["team=one", "ax.parent=lead"], waiting: "auth" });
  const sessions = [
    { id: "top", state: "live", parent: "other", labels: ["ax.parent=", "ax.parent=  ", "AX.parent=lead", "ax.parent.id=lead", "other=ax.parent=lead"] },
    { id: "past", state: "stopped" }, worker,
    { id: "native", state: "live", subagent: true, activity: "working" },
    { id: "both", state: "live", subagent: true, labels: ["ax.parent=lead"] },
    { id: "old", state: "stopped", labels: ["ax.parent=missing"] },
    { id: "arch", state: "stopped", archived: true, labels: ["ax.parent=lead"] },
    { id: "pane", state: "live", non_agent: true, labels: ["ax.parent=lead"] },
  ];
  Object.assign(S, { snap: { sessions }, groupBy: "none", locSelectedKey: "__all__", archiveLoaded: true,
    hostFilter: "", muxFilter: "", query: "", locQuery: "", hideNonAgentPanes: false, marks: new Set(), visual: null });
  const expected = {
    All: ["past", "top"], Live: ["top"], "Needs you": ["worker"], Working: ["native"], Idle: ["both", "top"],
    "All + subagents": ["both", "native", "old", "past", "top", "worker"],
    "Live + subagents": ["both", "native", "top", "worker"], Subagents: ["both", "native", "old", "worker"], Archived: ["arch"],
  };
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    for (const [state, ids] of Object.entries(expected)) {
      S.stateFilter = state;
      recomputeRows();
      assert.deepEqual(S.rows.filter(r => !r.s.non_agent).map(r => r.s.id).sort(), ids, state);
      assert.equal(S.scopeCounts[state], ids.length, state);
      if (phone) {
        assert.equal(S.locSelectedKey, state.startsWith("Live") ? "__live__" : "__all__");
      } else {
        renderNavbar();
        assert.match(bars["nav-left"].innerHTML, /1 needs you/);
        const options = [...bars["sessions-toolbar"].innerHTML.matchAll(/<option [^>]*>([^<]+)<\/option>/g)];
        const stateTitle = k => k === "All" ? "Top-level" : k === "Live" ? "Live top-level" : k;
        assert.deepEqual(options.slice(0, 9).map(m => m[1]), Object.entries(expected).map(([label, rows]) => `${stateTitle(label)} (${rows.length})`));
        const total = { All: 2, Live: 2, Subagents: 4, Archived: 1 }[state] ?? 6;
        assert.ok(bars["nav-right"].innerHTML.includes(`${ids.length} visible of ${total} `), state);
      }
    }
    S.stateFilter = "Live";
    recomputeRows();
    assert.equal(findSessionForRoute(parseRouteURL({ pathname: "/s/mac/worker" })).session, worker);
  }
});

test("worker labels refresh selection, tag grouping and filtered counts without changing scope", async t => {
  const { S } = await import("./ui/js/state.js");
  const { recomputeRows, selectedSessionKeys } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const s = { id: "one", state: "live", labels: ["ax.parent=first"] };
  Object.assign(S, { snap: { sessions: [s] }, stateFilter: "Subagents", groupBy: "tag:ax.parent", collapsedGroups: new Set(),
    locSelectedKey: "__all__", hostFilter: "", muxFilter: "", query: "ax.parent=", committedMode: "filter", locQuery: "",
    selectedSessionKey: "one", marks: new Set(), visual: { anchorKey: "s:one", keys: new Set(["one"]) } });
  recomputeRows();
  assert.equal(S.rows[0].label, "ax.parent=first");
  s.labels = ["ax.parent=second"];
  recomputeRows();
  assert.equal(S.rows[0].label, "ax.parent=second");
  assert.equal(S.selectedSessionKey, "one");
  assert.equal(S.scopeCounts.Live, 0);
  assert.equal(S.scopeCounts["Live + subagents"], 1);
  delete s.labels;
  recomputeRows();
  assert.equal(S.stateFilter, "Subagents");
  assert.equal(S.scopeCounts.Subagents, 0);
  assert.equal(S.rows.length, 0);
  assert.equal(S.selectedSessionKey, "");
  assert.deepEqual(selectedSessionKeys(), []);
  S.stateFilter = "Live";
  S.query = "";
  S.groupBy = "none";
  recomputeRows();
  assert.equal(S.selectedSessionKey, "one");
  s.labels = ["ax.parent=new"];
  recomputeRows();
  assert.equal(S.selectedSessionKey, "");
  assert.equal(S.scopeCounts.Subagents, 1);
});

test("explicit marks span States while the cursor follows visible rows and missing marks block actions", async t => {
  const { S } = await import("./ui/js/state.js");
  const { mutableSelection, recomputeRows, selectedSessionKeys } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const worker = { id: "one", host: "mac", state: "live", labels: ["ax.parent=lead"] };
  const archived = { id: "one", state: "stopped", archived: true };
  const lead = { id: "lead", state: "live" };
  Object.assign(S, { snap: { sessions: [worker, archived, lead] }, groupBy: "none", locSelectedKey: "__all__",
    stateFilter: "Subagents", hostFilter: "", muxFilter: "", locQuery: "", query: "", readOnly: false,
    marks: new Set(), visual: null, archiveEdits: new Map() });
  recomputeRows();
  assert.equal(S.selectedSessionKey, "mac/one");
  S.marks.add(S.selectedSessionKey);
  S.stateFilter = "Archived";
  recomputeRows();
  assert.equal(S.selectedSessionKey, "one");
  assert.deepEqual(selectedSessionKeys(), ["mac/one"]);
  S.marks.add(S.selectedSessionKey);
  S.stateFilter = "Live";
  recomputeRows();
  assert.equal(S.selectedSessionKey, "lead");
  assert.deepEqual(mutableSelection(), [worker, archived]);
  S.snap.sessions = [archived, lead];
  recomputeRows();
  assert.equal(mutableSelection(), null);
  assert.match(S.flashText, /Selection changed/);
  assert.deepEqual(selectedSessionKeys(), ["mac/one", "one"]);
});

test("entering a worker Target reveals the Session even when a pane is already visible", async t => {
  const { S } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { selectedLocRow } = await import("./ui/js/locations.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const loc = { key: "target", parent_key: "parent", session_id: "p", window_id: "w", live: true, shell_only: true };
  const sessions = [
    { id: "editor", non_agent: true, state: "live", location_key: loc.key },
    { id: "worker", state: "live", location_key: loc.key, waiting: "input", labels: ["ax.parent=p"] },
  ];
  Object.assign(S, { snap: { sessions, locations: [loc] }, groupBy: "none", locSelectedKey: "loc:target", locCollapsed: new Set(),
    stateFilter: "All", query: "", locQuery: "", hostFilter: "", muxFilter: "", hideNonAgentPanes: false, ackedAt: {} });
  recomputeRows();
  assert.equal(selectedLocRow().shellOnly, false);
  assert.equal(selectedLocRow().attn, 2);
  assert.equal(S.selectedSessionKey, "editor");
  recomputeRows(true);
  assert.equal(S.stateFilter, "All + subagents");
  assert.equal(S.selectedSessionKey, "worker");
  recomputeRows();
  assert.equal(S.selectedSessionKey, "worker");
  assert.equal(S.scopeCounts["Needs you"], 1);
  sessions.push({ id: "top", state: "live", location_key: loc.key });
  S.stateFilter = "All";
  recomputeRows(true);
  assert.deepEqual(S.rows.map(r => r.s.id).sort(), ["editor", "top", "worker"]);
});

test("mobile picker shows current choices and scoped counts without replacing focused options", async t => {
  const { S, MOBILE_MQ, STATE_CYCLE } = await import("./ui/js/state.js");
  const { recomputeRows, renderMobileFilterBar } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  MOBILE_MQ.matches = true;
  const elements = { "mobile-filter-bar": {}, "mobile-filter-pills": {}, "mobile-state-count": {} };
  for (const key of ["state", "group", "sort"]) {
    elements["mobile-" + key] = { options: [], add(opt) { this.options.push(opt); } };
    elements["mobile-" + key + "-value"] = {};
  }
  t.mock.method(document, "getElementById", id => elements[id]);
  globalThis.Option = class { constructor(text, value) { this.text = text; this.value = value; } };
  t.after(() => { delete globalThis.Option; });
  const sessions = [{ id: "a", state: "live", waiting: "input", labels: ["team=one"] },
    { id: "b", state: "live", subagent: true, activity: "working" }, { id: "c", state: "stopped", archived: true }];
  Object.assign(S, { snap: { sessions }, groupBy: "tag:team", stateFilter: "Live", sortColKey: "age", sortDesc: true,
    archiveLoaded: false, locSelectedKey: "__all__", hostFilter: "", muxFilter: "", query: "", locQuery: "" });
  recomputeRows();
  renderMobileFilterBar();
  const opts = elements["mobile-state"].options;
  assert.deepEqual(opts.map(o => o.value), STATE_CYCLE);
  assert.deepEqual(opts.map(o => o.text), ["Top-level (1)", "Live top-level (1)", "Needs you (1)", "Working (1)", "Idle (0)",
    "All + subagents (2)", "Live + subagents (2)", "Subagents (1)", "Archived"]);
  assert.equal(elements["mobile-state-value"].textContent, "Live top-level");
  assert.equal(elements["mobile-group-value"].textContent, "Tag: team");
  assert.equal(elements["mobile-sort-value"].textContent, "Newest");
  const live = opts[1];
  S.archiveLoaded = true;
  S.sortDesc = false;
  S.stateFilter = "Needs you";
  sessions[1].state = "stopped";
  recomputeRows();
  renderMobileFilterBar();
  assert.equal(opts[1], live);
  assert.equal(live.text, "Live top-level (1)");
  assert.equal(opts.at(-1).text, "Archived (1)");
  assert.equal(elements["mobile-state-value"].textContent, "Needs you");
  assert.equal(elements["mobile-state-count"].textContent, "1");
  assert.equal(elements["mobile-sort-value"].textContent, "Oldest");
});

test("a dismissed launch keeps its elapsed status and never replays the write", async t => {
  const { runAction, renderProgress } = await import("./ui/js/actions.js");
  const global = { textContent: "", dataset: {} }, local = { isConnected: true, dataset: {} };
  t.mock.method(document, "getElementById", id => id === "action-status" ? global : null);
  const now = Date.now();
  let resolve;
  const request = runAction("launch", "Launching…", () => new Promise(r => { resolve = r; }), () => local);
  try {
    t.mock.method(Date, "now", () => now + 2300);
    renderProgress();
    assert.equal(local.dataset.elapsed, "2s");
    assert.equal(global.textContent, "");
    local.isConnected = false;
    renderProgress();
    assert.equal(global.dataset.elapsed, "2s");
    assert.equal(global.textContent, "Launching…");
    assert.equal(request, runAction("launch", "Launching…", () => assert.fail("duplicate launch")));
  } finally { resolve(); await request; }
  assert.equal(global.textContent, "");
  assert.equal(global.dataset.elapsed, undefined);
});

async function historyFixture(t, replies, host = "other") {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, ensurePaneTurnState, loadPaneTurns } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const session = { id: "saved", host, state: "", harness: "omp" };
  const key = host ? `${host}/saved` : "saved";
  const pane = { pane_id: `dormant:${key}`, session_id: key, session, kind: "agent" };
  S.snap = { sessions: [session] };
  S.target = createTargetState({ panes: [pane], live: false });
  const requests = [];
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    requests.push({ path, cache: opts.cache, tag: opts.headers["If-None-Match"] });
    const reply = await replies.shift();
    if (reply instanceof Error) throw reply;
    if (reply instanceof Response) return reply;
    return Response.json(reply, { headers: { ETag: '"version"' } });
  });
  return { st: ensurePaneTurnState(pane), requests, load: () => loadPaneTurns(pane, true) };
}

test("blank or invalid history recovers once without HTTP cache or a conditional request", async t => {
  const saved = [user("Saved question", 1), { Role: "assistant", Text: "Answer" }];
  for (const [name, replies] of [
    ["orphan 304", [new Response(null, { status: 304 })]],
    ["null turn", [{ turns: [null] }]],
    ["missing turns", [{}]],
    ["blank turn", [{ turns: [{ role: "assistant", text: "  " }] }]],
    ["empty initial and summary", [{ turns: [] }, { turns: [] }]],
    ["summary loses initial text", [{ turns: saved }, { turns: null }]],
  ]) await t.test(name, async t => {
    const expected = replies.length + 1;
    const { st, requests, load } = await historyFixture(t, [...replies, { turns: saved }]);
    await load();
    assert.deepEqual(st.turns, saved);
    assert.equal(st.error, "");
    assert.equal(st.loaded, true);
    assert.equal(requests.length, expected);
    assert.match(requests.at(-1).path, /turns\?limit=80&tools=summary&watch=1&host=other$/);
    assert.equal(requests.at(-1).cache, "no-store");
    assert.equal(requests.at(-1).tag, undefined);
  });
});

test("an unlinked Session with unknown state picks up new turns without SSE until explicitly stopped", async t => {
  const { S } = await import("./ui/js/state.js");
  const { startTargetPoll } = await import("./ui/js/target.js");
  t.mock.timers.enable({ apis: ["Date", "setInterval"] });
  const saved = [user("Question", 1)];
  const grown = [...saved, { Role: "assistant", Text: "Later answer" }];
  const { st, requests, load } = await historyFixture(t, [
    { turns: saved }, { turns: saved }, { turns: grown },
  ]);
  S.conn = "live";
  await load();
  startTargetPoll();
  t.mock.timers.tick(16000);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(st.turns, grown);
  assert.equal(requests[2].tag, '"version"');
  S.snap.sessions[0].state = "stopped";
  t.mock.timers.tick(32000);
  assert.equal(requests.length, 3);
});

test("journal hints coalesce by host and keep one trailing read across an in-flight refresh", async t => {
  const { S } = await import("./ui/js/state.js");
  const { connectSSE } = await import("./ui/js/events.js");
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const saved = [user("Question", 1)], pending = Promise.withResolvers();
  const grown = [...saved, { Role: "assistant", Text: "Later answer" }];
  const { st, requests, load } = await historyFixture(t, [
    { turns: saved }, { turns: saved }, pending.promise, { turns: grown },
  ]);
  await load();
  st.draft = "keep me";
  const original = globalThis.EventSource;
  let inventory;
  globalThis.EventSource = class extends EventTarget {
    constructor() { super(); inventory = this; }
  };
  t.after(() => {
    if (original) globalThis.EventSource = original;
    else delete globalThis.EventSource;
  });
  S.conn = "live";
  connectSSE();
  const hint = key => inventory.dispatchEvent(new MessageEvent("turns.changed", { data: JSON.stringify({ session_id: key }) }));
  hint("different/saved");
  t.mock.timers.tick(500);
  assert.equal(requests.length, 2);
  for (let i = 0; i < 5; i++) hint("other/saved");
  t.mock.timers.tick(500);
  assert.equal(requests.length, 3);
  hint("other/saved");
  t.mock.timers.tick(500);
  assert.equal(requests.length, 3);
  pending.resolve({ turns: saved });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 4);
  assert.deepEqual(st.turns, grown);
  assert.equal(st.draft, "keep me");
  S.snap.sessions[0].state = "stopped";
  hint("other/saved");
  t.mock.timers.tick(500);
  assert.equal(requests.length, 4);
});

test("polling and journal hints do not restart empty or failed unlinked history recovery", async t => {
  const { S } = await import("./ui/js/state.js");
  const { schedulePaneUpdate, startTargetPoll } = await import("./ui/js/target.js");
  for (const [name, replies] of [
    ["empty", [{ turns: [] }, { turns: [] }, { turns: [] }]],
    ["failed", [{ turns: [null] }, { turns: [null] }]],
    ["failed refresh", [{ turns: [user("Question", 1)] }, { turns: [] }, { turns: [] }]],
  ]) await t.test(name, async t => {
    t.mock.timers.enable({ apis: ["Date", "setInterval", "setTimeout"] });
    const expected = replies.length;
    const { requests, load } = await historyFixture(t, replies);
    await load();
    startTargetPoll();
    schedulePaneUpdate(S.target.layout.panes[0], true);
    t.mock.timers.tick(32000);
    assert.equal(requests.length, expected);
  });
});

test("confirmed empty history stays empty and a valid revalidation still saves a download", async t => {
  const { st, requests, load } = await historyFixture(t, [
    { turns: null }, { turns: [] }, { turns: null }, new Response(null, { status: 304 }),
  ]);
  await load();
  assert.equal(requests.length, 3);
  assert.equal(st.loaded, true);
  assert.deepEqual(st.turns, []);
  assert.equal(st.error, "");
  await load();
  assert.equal(requests.length, 4);
  assert.equal(requests.at(-1).tag, '"version"');
  assert.equal(st.error, "");
});

test("bad refresh keeps initial text, draft and pending send until a successful fresh retry", async t => {
  const saved = [user("Saved question", 1)];
  const next = [...saved, { Role: "assistant", Text: "Answer" }];
  const { st, requests, load } = await historyFixture(t, [
    { turns: saved }, { turns: [] }, { turns: [null] }, { turns: next }, new Response(null, { status: 304 }),
  ]);
  st.draft = "unsent";
  const outgoing = beginOutgoing(st.outbox, "pending", null);
  await load();
  assert.match(st.error, /Couldn’t refresh/);
  assert.deepEqual(st.turns, saved);
  assert.equal(requests.length, 3);
  await load();
  assert.equal(requests[3].cache, "no-store");
  assert.equal(requests[3].tag, undefined);
  assert.deepEqual(st.turns, next);
  const cached = st.turns;
  await load();
  assert.equal(requests[4].tag, '"version"');
  assert.equal(st.turns, cached);
  assert.equal(st.draft, "unsent");
  assert.deepEqual(st.outbox, [outgoing]);
});

test("permanent history failure stops with a readable error and manual Retry starts fresh", async t => {
  const { st, requests, load } = await historyFixture(t, [
    new Response(null, { status: 503 }), new Response(null, { status: 503 }), { turns: [user("Recovered", 2)] },
  ]);
  await load();
  assert.equal(requests.length, 2);
  assert.match(st.error, /Couldn’t load this conversation/);
  assert.equal(st.loading, false);
  assert.equal(st.inFlight, false);
  await load();
  assert.equal(requests.length, 3);
  assert.equal(requests[2].cache, "no-store");
  assert.equal(st.turns[0].Text, "Recovered");
  assert.equal(st.error, "");
});

test("navigation cancels WebKit's failed history read before a retry; a visible network failure still recovers", async t => {
  const { suspendWorkspace } = await import("./ui/js/target.js");
  const original = globalThis.requestAnimationFrame;
  t.after(() => {
    if (original) globalThis.requestAnimationFrame = original;
    else delete globalThis.requestAnimationFrame;
  });
  const saved = { turns: [user("Before", 1)] };
  const { st, requests, load } = await historyFixture(t, [
    saved, saved, new TypeError("Load failed"), { turns: [user("Restored", 2)] },
    new TypeError("Load failed"), { turns: [user("Recovered", 3)] },
  ]);
  await load();
  let frame;
  globalThis.requestAnimationFrame = callback => { frame = callback; };
  const cancelled = load();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 3);
  suspendWorkspace();
  await load();
  frame();
  await cancelled;
  assert.equal(requests.length, 4);
  assert.equal(st.turns[0].Text, "Restored");
  const visible = load();
  await new Promise(resolve => setImmediate(resolve));
  frame();
  await visible;
  assert.equal(requests.length, 6);
  assert.equal(requests.at(-1).cache, "no-store");
  assert.equal(st.turns[0].Text, "Recovered");
  assert.equal(st.error, "");
});

test("a fresh history reply cannot overwrite a newer read after suspend and resume", async t => {
  const { suspendWorkspace } = await import("./ui/js/target.js");
  const late = Promise.withResolvers();
  const { st, requests, load } = await historyFixture(t, [
    { turns: [null] }, late.promise, { turns: [user("New", 2)] }, { turns: [user("New", 2)] },
  ]);
  const first = load();
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 2);
  suspendWorkspace();
  await load();
  late.resolve({ turns: [user("Old", 1)] });
  await first;
  assert.equal(st.turns[0].Text, "New");
  assert.equal(st.error, "");
});

test("one press binds pending uploads to the prompt and Session, in order, or restores unsent input", async t => {
  const { S } = await import("./ui/js/state.js");
  const { ensurePaneTurnState, sendPaneCommand } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const session = { id: "test", host: "a", state: "live" };
  const pane = { pane_id: "p", session_id: "a/test", session };
  S.snap = { sessions: [session] };
  S.target = { layout: { panes: [pane] }, tileEls: {}, paneTurns: {}, paneModes: {} };
  const st = ensurePaneTurnState(pane);
  st.inFlight = true;
  const sent = [];
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    const body = JSON.parse(opts.body);
    sent.push([path, body.text]);
    return Response.json({ ok: true, request_id: body.request_id, delivery: "submitted" });
  });
  const attach = promise => st.uploads.push({ owner: st.key, mode: "surface", promise });
  let first;
  attach(new Promise(r => { first = r; }));
  const prompt = sendPaneCommand(pane, "look");
  const repeated = sendPaneCommand(pane, "");
  attach(Promise.resolve([{ quoted: "b.jpg" }]));
  const image = sendPaneCommand(pane, "");
  st.draft = "next";
  assert.equal(st.uploadSends.length, 2);
  assert.deepEqual(sent, []);
  first([{ quoted: "'a image.png'" }]);
  await Promise.all([prompt, repeated, image]);
  assert.deepEqual(sent, [["/api/v1/sessions/test/send?host=a", "look 'a image.png'"], ["/api/v1/sessions/test/send?host=a", "b.jpg"]]);
  assert.equal(st.draft, "next");
  attach(Promise.reject(new Error("offline")));
  await sendPaneCommand(pane, "must not send text alone");
  assert.equal(st.draft, "must not send text alone");
  assert.match(st.uploadError, /offline/);
  assert.equal(sent.length, 2);
  st.uploadError = "";
  let complete;
  session.managed_run_id = "before";
  attach(new Promise(resolve => { complete = resolve; }));
  const oldRun = sendPaneCommand(pane, "not for the replacement");
  S.snap.sessions = [{ ...session, managed_run_id: "after" }];
  complete([{ quoted: "prior.jpg" }]);
  await oldRun;
  assert.equal(sent.length, 2);
  assert.equal(st.draft, "not for the replacement prior.jpg");
  attach(Promise.resolve([{ quoted: "private.jpg" }]));
  const stale = sendPaneCommand(pane, "prior login");
  S.authEpoch++;
  await stale;
  assert.equal(sent.length, 2);
  assert.equal(st.uploadSends.length, 0);
});

test("pending UI actions coalesce identical requests, not other hosts or values", async t => {
  const { ax } = await import("./ui/js/state.js");
  const status = { textContent: "" };
  t.mock.method(document, "getElementById", id => id === "action-status" ? status : null);
  const requests = [];
  t.mock.method(globalThis, "fetch", (path, opts) => new Promise((resolve, reject) => {
    requests.push({ path, opts, resolve, reject });
  }));
  const rename = (host, name) => ax.updateSession({ id: "id", host }, { name }, { progress: "Renaming Session…" });
  const first = rename("mac", "one");
  assert.equal(status.textContent, "Renaming Session…");
  assert.equal(rename("mac", "one"), first);
  const other = rename("other", "one");
  const different = rename("mac", "two");
  assert.equal(requests.length, 3);
  assert.equal(requests[0].opts.progress, undefined);
  requests[0].reject(new Error("offline"));
  await assert.rejects(first, /offline/);
  assert.match(status.textContent, /2 actions/);
  const retry = rename("mac", "one");
  assert.equal(requests.length, 4);
  for (const req of requests.slice(1)) req.resolve(new Response(null, { status: 204 }));
  await Promise.all([other, different, retry]);
  assert.equal(status.textContent, "");
});

test("archive toggles live and stopped marks immediately in both directions, without a warning", async t => {
  const { S, sessionArchived } = await import("./ui/js/state.js");
  const { toggleArchiveSelected } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const requests = [];
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    requests.push([opts.method, path, JSON.parse(opts.body)]);
    return new Response(null, { status: 204 });
  });
  const live = { id: "pane-one", state: "live", live_pane: "%1", activity: "working" };
  const old = { id: "pane-one", host: "mac", state: "stopped", archived: true };
  const sessions = [live, old];
  Object.assign(S, { snap: { sessions }, target: {}, modal: null, readOnly: false, archiveEdits: new Map(),
    marks: new Set(["mac/pane-one"]), visual: { keys: new Set(["pane-one"]) } });
  const batch = toggleArchiveSelected();
  assert.equal(S.modal, null);
  assert.deepEqual(sessions.map(sessionArchived), [true, false]);
  assert.deepEqual(requests, [
    ["PATCH", "/api/v1/sessions/pane-one", { archived: true }],
    ["PATCH", "/api/v1/sessions/pane-one?host=mac", { archived: false }],
  ]);
  assert.equal(S.marks.size, 0);
  assert.equal(S.visual, null);
  await batch;
  assert.equal(S.flashText, "1 archived, 1 unarchived");
  assert.equal(live.activity, "working");
  S.marks.add("mac/pane-one");
  await toggleArchiveSelected([live], true); // stale Archive sheet after another client archived it
  assert.equal(requests.length, 2);
  await toggleArchiveSelected([live]);
  assert.deepEqual(requests[2], ["PATCH", "/api/v1/sessions/pane-one", { archived: false }]);
  assert.equal(S.flashText, "Session unarchived");
  assert.deepEqual([...S.marks], ["mac/pane-one"]);
});

test("archive rejects read-only, non-agent and missing owner selections without clearing marks", async t => {
  const { S } = await import("./ui/js/state.js");
  const { toggleArchiveSelected } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const fetch = t.mock.method(globalThis, "fetch");
  const agent = { id: "one", state: "live" };
  const shell = { id: "proc-two", non_agent: true, state: "live" };
  Object.assign(S, { snap: { sessions: [agent, shell] }, target: null, modal: null, readOnly: true,
    archiveEdits: new Map(), marks: new Set(["one"]), visual: null });
  await toggleArchiveSelected();
  assert.match(S.flashText, /read-only/);
  S.readOnly = false;
  S.marks.add("proc-two");
  await toggleArchiveSelected();
  assert.match(S.flashText, /Not an agent/);
  S.marks = new Set(["mac/one"]);
  await toggleArchiveSelected();
  assert.match(S.flashText, /Selection changed/);
  assert.deepEqual([...S.marks], ["mac/one"]);
  assert.equal(fetch.mock.callCount(), 0);
  assert.equal(S.modal, null);
});

test("Target archive is available for a live pane-only agent but not a shell or read-only viewer", async t => {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, openMobileTargetMenu } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const sheet = { classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {} };
  t.mock.method(document, "getElementById", id => id === "modal-backdrop" ? sheet : null);
  const session = { id: "pane-one", live_pane: "%1", state: "live", harness: "pi" };
  const pane = { pane_id: "%1", kind: "agent", session_id: session.id, session };
  const target = createTargetState({ live: true, mux: "tmux", panes: [pane] });
  Object.assign(S, { target, snap: { sessions: [session] }, readOnly: false, archiveEdits: new Map() });
  openMobileTargetMenu();
  assert.match(sheet.innerHTML, />Archive Session</);
  assert.doesNotMatch(sheet.innerHTML, /Fork Session|Rename Session/);
  S.archiveEdits.set(session.id, { archived: true, saving: true });
  openMobileTargetMenu();
  assert.match(sheet.innerHTML, /data-mt-act="archive-sess" disabled/);
  S.archiveEdits.clear();
  session.archived = true;
  openMobileTargetMenu();
  assert.match(sheet.innerHTML, />Unarchive Session</);
  S.readOnly = true;
  openMobileTargetMenu();
  assert.doesNotMatch(sheet.innerHTML, /archive-sess/);
  S.readOnly = false;
  session.non_agent = true;
  openMobileTargetMenu();
  assert.doesNotMatch(sheet.innerHTML, /archive-sess/);
});

test("archive is immediate across snapshots, rolls back only failures, and preserves later selections", async t => {
  const { S, sessionArchived } = await import("./ui/js/state.js");
  const { archiveSessions, reconcileArchives, toggleArchiveSelected } = await import("./ui/js/sessions.js");
  const requests = [];
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", (path, opts) => new Promise(resolve => {
    requests.push({ path, body: JSON.parse(opts.body), resolve });
  }));
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const a = { id: "one", host: "a" }, b = { id: "one", host: "b" };
  Object.assign(S, { target: {}, snap: { sessions: [a, b] }, marks: new Set(["a/one", "b/one"]), archiveEdits: new Map() });
  const batch = toggleArchiveSelected();
  assert.deepEqual(S.snap.sessions.map(sessionArchived), [true, true]);
  assert.equal(S.marks.size, 0);
  S.marks.add("other");
  const latest = [{ ...a, title: "new title" }, { ...b, activity: "working" }];
  S.snap = { sessions: latest };
  reconcileArchives(latest);
  await toggleArchiveSelected([latest[0]]);
  assert.match(S.flashText, /already in progress/);
  await archiveSessions([{ s: latest[0], nextArchived: true }, { s: latest[1], nextArchived: false }]);
  assert.deepEqual(requests.map(r => r.path), ["/api/v1/sessions/one?host=a", "/api/v1/sessions/one?host=b"]);
  requests[0].resolve(new Response(null, { status: 204 }));
  requests[1].resolve(new Response('{"error":"unreachable"}', { status: 503 }));
  await batch;
  assert.match(S.flashText, /1 of 2.*unreachable/);
  assert.deepEqual([...S.marks], ["other"]);
  assert.deepEqual(latest.map(sessionArchived), [true, false]);
  assert.equal(latest[1].activity, "working");
  const stale = { ...latest[0], archived: false };
  reconcileArchives([stale]);
  assert.equal(sessionArchived(stale), true);
  reconcileArchives(latest);
  assert.equal(S.archiveEdits.size, 0);
  const undo = archiveSessions([{ s: latest[0], nextArchived: false }]);
  assert.equal(sessionArchived(latest[0]), false);
  assert.deepEqual(requests[2].body, { archived: false });
  requests[2].resolve(Response.json({ ok: true, request_id: requests[2].id, delivery: "submitted" }));
  await undo;
  t.mock.timers.tick(11000);
  assert.equal(S.archiveEdits.size, 0);
  assert.equal(sessionArchived(latest[0]), false);
});

test("late activity layout follows the live edge but leaves a reader in place", async t => {
  const { S } = await import("./ui/js/state.js");
  const { buildPaneSurfaceDOM } = await import("./ui/js/target.js");
  const { st } = await historyFixture(t, []);
  const [pane] = S.target.layout.panes;
  const observed = new Map();
  const original = globalThis.ResizeObserver;
  t.after(() => {
    if (original) globalThis.ResizeObserver = original;
    else delete globalThis.ResizeObserver;
  });
  globalThis.ResizeObserver = class {
    constructor(callback) { this.callback = callback; }
    observe(el) { observed.set(el, this.callback); }
  };
  const nodes = new Map();
  function node(sel) {
    if (!nodes.has(sel)) nodes.set(sel, Object.assign(new EventTarget(), {
      dataset: {}, value: "", querySelector: node, querySelectorAll: () => [], classList: { toggle() {} },
    }));
    return nodes.get(sel);
  }
  const sc = node(".surf-scroll"), dock = node(".surf-status-dock");
  Object.assign(sc, {
    children: [node(".surf-turns"), dock, node(".surf-outbox")],
    parentElement: node(".surf-body"), isConnected: true, clientHeight: 600, scrollHeight: 4800,
  });
  let top = 4200;
  Object.defineProperty(sc, "scrollTop", {
    get: () => top,
    set: v => { top = Math.min(sc.scrollHeight - sc.clientHeight, v); },
  });
  buildPaneSurfaceDOM(node(".pane-body"), pane);
  observed.get(sc)();
  sc.scrollHeight += 185;
  sc.dispatchEvent(new Event("scroll")); // queued from the previous pin
  observed.get(dock)?.();
  assert.equal(sc.scrollTop, 4385);
  sc.scrollTop -= 300;
  sc.dispatchEvent(new Event("scroll"));
  sc.scrollHeight += 200;
  observed.get(dock)?.();
  assert.equal(sc.scrollTop, 4085);
  assert.equal(node(".surf-jump-btn").inert, false);
  node(".surf-jump-btn").dispatchEvent(new Event("click"));
  assert.equal(sc.scrollTop, 4585);
  st.searchQuery = "earlier";
  sc.scrollHeight += 80;
  observed.get(dock)?.();
  assert.equal(sc.scrollTop, 4585);
});

test("preview scrolls the transcript without moving or retaining another Session’s header", async t => {
  const { S } = await import("./ui/js/state.js");
  const { renderPreview } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const head = { replaceChildren() { this.innerHTML = ""; } };
  const body = { querySelector: () => null };
  const sc = { scrollTop: 0, clientHeight: 250, scrollHeight: 3000,
    querySelector: selector => selector === "#pv-body-host" ? body : null };
  const elements = { "preview-scroll": sc, "pv-head-host": head, "pane-divider": {}, "send-bar": {} };
  t.mock.method(document, "getElementById", id => elements[id] || null);
  const s = { id: "example", name: "First", host: "one", harness: "pi", state: "live" };
  Object.assign(S, { cursor: 0, rows: [{ kind: "session", s }], previewKey: "one/example",
    previewTurns: [{ Role: "user", Text: "Last message" }], previewOutbox: [], query: "", readOnly: false });
  renderPreview();
  assert.match(head.innerHTML, /Session host">one</);
  assert.match(head.innerHTML, /pv-rename-btn/);
  assert.match(body.innerHTML, /Last message/);
  assert.doesNotMatch(sc.innerHTML || "", /pv-head-host/);
  assert.equal(sc.scrollTop, sc.scrollHeight);
  sc.scrollTop = 340;
  s.name = "Renamed";
  renderPreview();
  assert.match(head.innerHTML, /Renamed/);
  assert.equal(sc.scrollTop, 340);
  S.rows = [];
  renderPreview();
  assert.equal(head.innerHTML, "");
  S.rows = [{ kind: "session", s }];
  renderPreview();
  assert.match(head.innerHTML, /Renamed/);
  head.scrollTop = 30;
  s.host = "two";
  renderPreview();
  assert.equal(head.scrollTop, 0);
  assert.match(head.innerHTML, /Session host">two</);
  assert.doesNotMatch(body.innerHTML, /Last message/);
});

test("preview drafts follow the host-qualified Session, not the next row after archive", async t => {
  const { S } = await import("./ui/js/state.js");
  const { selectPreviewDraft } = await import("./ui/js/sessions.js");
  t.after(() => S.previewDrafts.clear());
  const input = { dataset: {}, value: "" };
  selectPreviewDraft(input, "mac/one");
  input.value = "only for the Mac";
  selectPreviewDraft(input, "other/one");
  assert.equal(input.value, "");
  input.value = "unrelated";
  selectPreviewDraft(input, "mac/one");
  assert.equal(input.value, "only for the Mac");
  input.value = "";
  selectPreviewDraft(input, "other/one");
  assert.equal(input.value, "unrelated");
  selectPreviewDraft(input, "mac/one");
  assert.equal(input.value, "");
});

test("archive updates Target fallbacks when active-only inventory drops a Session", async t => {
  const { S, sessionArchived } = await import("./ui/js/state.js");
  const { archiveSessions } = await import("./ui/js/sessions.js");
  const { paneSession } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const fetch = t.mock.method(globalThis, "fetch", async () => new Response(null, { status: 204 }));
  const row = { id: "one", host: "mac" };
  const pane = { session_id: "mac/one", session: { ...row } };
  const other = { session_id: "other/one", session: { ...row, host: "other" } };
  const target = { dormantSession: { ...row }, layout: { panes: [pane, other] } };
  Object.assign(S, { target, snap: { sessions: [row] }, archiveEdits: new Map() });
  await archiveSessions([{ s: paneSession(pane), nextArchived: true }]);
  S.snap.sessions = [];
  t.mock.timers.tick(11000);
  assert.equal(sessionArchived(paneSession(pane)), true);
  assert.equal(sessionArchived(target.dormantSession), true);
  assert.equal(sessionArchived(paneSession(other)), false);
  await archiveSessions([{ s: paneSession(pane), nextArchived: true }]);
  assert.equal(fetch.mock.callCount(), 1);
});

test("failed archive reversal respects the prior write until its original deadline", async t => {
  const { S, sessionArchived } = await import("./ui/js/state.js");
  const { archiveSessions, reconcileArchives } = await import("./ui/js/sessions.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const row = { id: "one", host: "mac" };
  Object.assign(S, { target: {}, snap: { sessions: [row] }, archiveEdits: new Map() });
  const responses = [new Response(null, { status: 204 }), new Response(null, { status: 503 })];
  t.mock.method(globalThis, "fetch", async () => responses.shift());
  await archiveSessions([{ s: row, nextArchived: true }]);
  t.mock.timers.tick(7000);
  const stale = { ...row, archived: false, title: "new title" };
  S.snap.sessions = [stale];
  reconcileArchives([stale]);
  await archiveSessions([{ s: stale, nextArchived: false }]);
  assert.equal(sessionArchived(stale), true);
  assert.match(S.flashText, /Couldn’t unarchive/);
  t.mock.timers.tick(3100);
  assert.equal(S.archiveEdits.size, 0);
  assert.equal(sessionArchived(stale), false);
});

test("saved request failures are searchable plain text, not assistant Markdown", async () => {
  const { turnErrorHTML } = await import("./ui/js/sessions.js");
  const html = turnErrorHTML('Grok usage exhausted <b>retry</b> [link](https://example.org)', 'usage', '14:15', 'error:"');
  assert.match(html, /Request failed/);
  assert.match(html, /<mark class="pv-hit">usage<\/mark>/);
  assert.match(html, /&lt;b&gt;retry/);
  assert.match(html, /data-turn-key="error:&quot;"/);
  assert.doesNotMatch(html, /<b>|<a /);
});

test("Session indicators distinguish work and unread events, not mere liveness", async t => {
  const { S, SPINNER, cellHTML } = await import("./ui/js/state.js");
  const { sessionIndicatorHTML, syncSpinGlyphs } = await import("./ui/js/sessions.js");
  const idle = { id: "one", state: "live", activity: "idle", last: "2026-12-01T00:00:00Z" };
  const working = { ...idle, activity: "working" };
  const prev = S.frame;
  t.after(() => { delete S.ackedAt.one; S.frame = prev; });
  assert.equal(sessionIndicatorHTML(idle), "");
  const first = sessionIndicatorHTML(working);
  assert.match(first, /spin-glyph/);
  assert.doesNotMatch(first, /dot/);
  S.frame = 3;
  assert.equal(sessionIndicatorHTML(working), first);
  const nodes = [{}, {}];
  syncSpinGlyphs({ querySelectorAll: () => nodes });
  assert.deepEqual(nodes.map(node => node.textContent), [SPINNER[3], SPINNER[3]]);
  for (const waiting of ["input", "auth", "done"]) {
    const unread = { ...idle, waiting, unread: true };
    const signal = cellHTML("spin", unread);
    assert.ok(signal.includes(`attn-dot ${waiting === "done" ? "yellow" : "red"}`));
    assert.ok(sessionIndicatorHTML(unread).includes(signal));
    assert.equal(sessionIndicatorHTML({ ...unread, unread: false }), "");
  }
  S.ackedAt.one = Date.parse(idle.last);
  assert.equal(sessionIndicatorHTML({ ...idle, unread: true, waiting: "input" }), "");
  assert.equal(sessionIndicatorHTML({ ...working, unread: true }), first);
});

test("a slow send survives stale reads; an echo before the POST resolves replaces it once", () => {
  const box = [];
  const history = [user("ok", 3), user("another message", 4)];
  const item = beginOutgoing(box, "ok", history);
  const el = { hidden: true };
  renderOutgoing(el, box);
  assert.match(el.innerHTML, /Sending…/);
  assert.equal(reconcileOutgoing(box, [user("ok", 1), ...history], null, null, Date.now() + 90000), false);
  assert.equal(reconcileOutgoing(box, [history[1], user("ok", 5)]), true);
  finishOutgoing(box, item);
  renderOutgoing(el, box);
  assert.equal(el.hidden, true);
  assert.equal(box.length, 0);
});

test("first history response cannot acknowledge a send with an old or undated turn", () => {
  const box = [];
  const item = beginOutgoing(box, "ok", null);
  const stale = [user("ok", 1), { role: "user", text: "ok" }];
  assert.equal(reconcileOutgoing(box, stale), false);
  assert.equal(reconcileOutgoing(box, stale, { queued: ["ok"] }), false);
  assert.deepEqual(box, [item]);
  finishOutgoing(box, item, true);
  assert.equal(box.length, 0);
});

test("echo before POST completion permits a distinct repeat; unconfirmed retries reuse their receipt", async t => {
  const { sendSessionText, isSendPending, clearSendReceipts } = await import("./ui/js/state.js");
  const requests = [];
  t.mock.method(globalThis, "fetch", (_, opts) => new Promise((resolve, reject) => {
    requests.push({ id: JSON.parse(opts.body).request_id, resolve, reject });
  }));
  t.after(clearSendReceipts);
  const session = { id: "test" };
  const box = [];
  const first = sendSessionText(session, "ok", beginOutgoing(box, "ok", []));
  assert.ok(isSendPending(session, "ok"));
  reconcileOutgoing(box, [user("ok", 1)]);
  assert.ok(!isSendPending(session, "ok"));
  const second = sendSessionText(session, "ok", beginOutgoing(box, "ok", [user("ok", 1)]));
  assert.notEqual(requests[0].id, requests[1].id);
  requests[0].reject(new Error("late disconnect"));
  await assert.rejects(first, /late disconnect/);
  assert.ok(isSendPending(session, "ok"));
  requests[1].reject(new Error("no echo"));
  await assert.rejects(second, /no echo/);
  const retry = sendSessionText(session, "ok");
  assert.equal(requests[1].id, requests[2].id);
  requests[2].resolve(Response.json({ ok: true, request_id: requests[2].id, delivery: "submitted" }));
  await retry;
});

test("late confirmation after disconnect releases only that Session’s retry ID", async t => {
  const { sendSessionText, clearSendReceipts } = await import("./ui/js/state.js");
  const requests = [];
  t.mock.method(globalThis, "fetch", async (_, opts) => {
    requests.push(JSON.parse(opts.body).request_id);
    throw new Error("disconnect");
  });
  t.after(clearSendReceipts);
  const a = { host: "a", id: "test" }, b = { host: "b", id: "test" };
  const box = [];
  for (const s of [a, b]) {
    const item = beginOutgoing(box, "ok", [user("ok", 1)]);
    await assert.rejects(sendSessionText(s, "ok", item), /disconnect/);
    finishOutgoing(box, item, true);
  }
  assert.equal(box.length, 0);
  reconcileOutgoing(box, [user("ok", 1), user("ok", 2)], null, a);
  await assert.rejects(sendSessionText(a, "ok"), /disconnect/);
  await assert.rejects(sendSessionText(b, "ok"), /disconnect/);
  assert.notEqual(requests[0], requests[2]);
  assert.equal(requests[1], requests[3]);
});

test("an initial read can confirm a dated echo after submission, not an existing queue", () => {
  const box = [];
  const item = beginOutgoing(box, "ok", null);
  const turn = { role: "user", text: "ok", time: new Date(item.through + 1).toISOString() };
  assert.equal(reconcileOutgoing(box, [], { queued: ["ok"] }), false);
  assert.equal(reconcileOutgoing(box, [turn]), true);
  assert.equal(item.confirmed, true);
});

test("repeated follow-ups consume one queue or history echo each", () => {
  const box = [];
  const queue = { queued: ["same text"] };
  finishOutgoing(box, beginOutgoing(box, "same text", [], null, true));
  const second = beginOutgoing(box, "same\ntext", [], null, true);
  reconcileOutgoing(box, [], queue);
  assert.deepEqual(box, [second]);
  reconcileOutgoing(box, [user("same text", 1)]);
  assert.deepEqual(box, [second]);
  reconcileOutgoing(box, [user("same text", 1)], queue);
  assert.equal(box.length, 0);
});

test("a failed send only removes its own row and acknowledged rows have a bounded lifetime", () => {
  const box = [];
  const failed = beginOutgoing(box, "first", []);
  const sent = beginOutgoing(box, "<example>", []);
  finishOutgoing(box, sent);
  finishOutgoing(box, failed, true);
  const el = {};
  renderOutgoing(el, box, true);
  assert.match(el.innerHTML, /Sent/);
  assert.match(el.innerHTML, /&lt;example&gt;/);
  assert.doesNotMatch(el.innerHTML, /first/);
  assert.equal(reconcileOutgoing(box, [], null, null, sent.sentAt + 2000), false);
  assert.equal(reconcileOutgoing(box, [], null, null, sent.sentAt + 31000), true);
});

test("installed app restores explicit choices without pinning server defaults or browser tabs", async () => {
  const snap = { ui_prefs: { webTheme: "light" }, web_theme: { profiles: [
    { id: "light", appearance: "light", colors: {} },
    { id: "sea", appearance: "dark", colors: { bg: "#003344" } },
  ] } };
  window.navigator.standalone = true;
  const app = await import("./ui/js/state.js?installed");
  app.syncWebThemeFromSnapshot(snap, true);
  assert.equal(app.S.themeId, "light");
  assert.equal(store.has("ax_app_theme"), false);
  app.S.readOnly = true;
  app.S.themeId = app.S.themeDark = "sea";
  app.applyResolvedTheme();
  app.saveWebThemePref(false);
  app.syncWebThemeFromSnapshot(snap, true);
  assert.equal(app.S.themeId, "sea");
  window.navigator.standalone = false;
  window.matchMedia = query => ({ matches: query === "(display-mode: standalone)" });
  const reopened = await import("./ui/js/state.js?reopened");
  reopened.syncWebThemeFromSnapshot(snap, true);
  assert.equal(reopened.activeThemeProfile().id, "sea");
  reopened.S.themeAuto = true;
  reopened.saveWebThemePref(false);
  const automatic = await import("./ui/js/state.js?automatic");
  automatic.syncWebThemeFromSnapshot(snap, true);
  assert.equal(automatic.S.themeAuto, true);
  assert.equal(automatic.S.themeDark, "sea");
  window.matchMedia = () => ({ matches: false });
  const browser = await import("./ui/js/state.js?browser");
  browser.S.readOnly = true;
  assert.equal(store.has("ax_ui_theme_ro_override"), false);
  browser.syncWebThemeFromSnapshot(snap, true);
  assert.equal(browser.S.themeAuto, false);
  assert.equal(browser.S.themeId, "light");
});

function mockClassList(initial = []) {
  const set = new Set(initial);
  return {
    add(...names) { for (const n of names) set.add(n); },
    remove(...names) { for (const n of names) set.delete(n); },
    toggle(n, force) {
      const next = force !== undefined ? !!force : !set.has(n);
      if (next) set.add(n); else set.delete(n);
      return next;
    },
    contains(n) { return set.has(n); },
  };
}

function mockMermaidBlock(source, closed = true, hasSearchHit = false) {
  const b64 = Buffer.from(source, "utf8").toString("base64");
  const props = new Map();
  const stage = {
    hidden: true,
    _svgMarkup: "",
    style: { setProperty(k, v) { props.set(k, v); }, getPropertyValue: k => props.get(k) || "" },
    replaceChildren() { this._svgMarkup = ""; },
  };
  const srcEl = { hidden: false };
  const errEl = { hidden: true, textContent: "" };
  const toggleBtn = { hidden: true, textContent: "Source", attrs: {}, setAttribute(k, v) { this.attrs[k] = v; } };
  const expandBtn = { hidden: true };
  const block = {
    isConnected: true,
    dataset: { mermaid: "1", mermaidClosed: closed ? "1" : "0", mermaidB64: b64 },
    classList: mockClassList(["md-code-block", "md-mermaid-block", ...(closed ? [] : ["is-streaming"])]),
    querySelector(sel) {
      if (sel === ".md-mermaid-stage") return stage;
      if (sel === ".md-mermaid-src") return srcEl;
      if (sel === ".md-mermaid-err") return errEl;
      if (sel === "[data-mermaid-toggle]") return toggleBtn;
      if (sel === "[data-mermaid-expand]") return expandBtn;
      if (sel === "pre mark.pv-hit") return hasSearchHit ? {} : null;
      return null;
    },
    closest() { return null; },
    stage, srcEl, errEl, toggleBtn, expandBtn,
  };
  return block;
}

test("markdown renders closed, unclosed streaming, tilde, and list-indented mermaid fences safely", async () => {
  await import("./ui/markdown.js");
  const { renderMarkdown } = await import("./ui/js/state.js");

  const closed = renderMarkdown("```mermaid\ngraph TD\n  A[<script>alert(1)</script>] --> B\n```");
  assert.match(closed, /class="md-code-block md-mermaid-block"/);
  assert.match(closed, /data-mermaid="1" data-mermaid-closed="1"/);
  assert.match(closed, /data-mermaid-toggle="1"/);
  assert.match(closed, /data-mermaid-expand="1"/);
  assert.match(closed, /data-copy-b64="/);
  assert.match(closed, /&lt;script&gt;alert\(1\)&lt;\/script&gt;/);
  assert.doesNotMatch(closed, /<script>/);

  const streaming = renderMarkdown("```mermaid\ngraph LR\n  A --> B");
  assert.match(streaming, /is-streaming/);
  assert.match(streaming, /data-mermaid-closed="0"/);
  assert.match(streaming, /streaming…/);

  const tilde = renderMarkdown("~~~mermaid\nsequenceDiagram\n  A->>B: ping\n~~~");
  assert.match(tilde, /data-mermaid="1" data-mermaid-closed="1"/);

  const inList = renderMarkdown("- Step one\n  ```mermaid\n  stateDiagram-v2\n    [*] --> Ready\n  ```\n- Step two");
  assert.match(inList, /<ul class="md-list">[\s\S]*data-mermaid="1" data-mermaid-closed="1"[\s\S]*<\/ul>/);

  const unclosedInList = renderMarkdown("1. Draft\n   ```mermaid\n   graph TD\n     X --> Y");
  assert.match(unclosedInList, /<ol class="md-list">[\s\S]*data-mermaid-closed="0"[\s\S]*<\/ol>/);
});

test("mermaid hydration skips streaming blocks, caches by (source, theme), preserves Source toggle, and degrades cleanly on syntax error", async t => {
  const { S } = await import("./ui/js/state.js");
  const diagrams = await import("./ui/js/diagrams.js");
  const prevTheme = S.theme;
  const prevWebTheme = S.webTheme;
  t.after(() => {
    diagrams.setMermaidEngineForTest(null);
    diagrams.clearMermaidCacheForTest();
    S.theme = prevTheme;
    S.webTheme = prevWebTheme;
  });

  diagrams.clearMermaidCacheForTest();
  S.webTheme = null;
  S.theme = "dark";

  const initCalls = [];
  const renderCalls = [];
  diagrams.setMermaidEngineForTest({
    initialize(cfg) { initCalls.push(cfg); },
    async render(id, code) {
      renderCalls.push({ id, code });
      if (code.includes("INVALID")) throw new Error("Syntax error in text\n  line 2 details");
      return { svg: `<svg id="${id}" viewBox="0 0 420 180"><g><text>ok</text></g></svg>` };
    },
  });

  const streamingBlock = mockMermaidBlock("graph TD\n  A --> B", false);
  const validBlock = mockMermaidBlock("graph TD\n  A --> B", true);
  const badBlock = mockMermaidBlock("graph TD\n  INVALID", true);
  const root = { id: "pv-body-host", querySelectorAll: () => [streamingBlock, validBlock, badBlock] };

  await Promise.all(diagrams.hydrateMermaid(root, { scopeId: "pv:test" }));

  // Streaming block never invokes Mermaid.
  assert.equal(renderCalls.length, 2);
  assert.equal(streamingBlock.stage.hidden, true);
  assert.equal(streamingBlock.srcEl.hidden, false);

  // Security config enforced.
  assert.equal(initCalls.length, 1);
  assert.equal(initCalls[0].startOnLoad, false);
  assert.equal(initCalls[0].securityLevel, "strict");
  assert.equal(initCalls[0].suppressErrorRendering, true);
  assert.equal(initCalls[0].theme, "base");
  assert.equal(initCalls[0].themeVariables.darkMode, true);

  // Valid block hydrated with SVG and controls shown.
  assert.equal(validBlock.stage.hidden, false);
  assert.equal(validBlock.srcEl.hidden, true);
  assert.equal(validBlock.toggleBtn.hidden, false);
  assert.equal(validBlock.toggleBtn.textContent, "Source");
  assert.equal(validBlock.expandBtn.hidden, false);
  assert.match(validBlock.stage._svgMarkup, /<svg id="ax-mmd-1-i\d+"/);

  // Invalid syntax block shows concise inline error and preserves source.
  assert.equal(badBlock.classList.contains("is-error"), true);
  assert.equal(badBlock.errEl.hidden, false);
  assert.equal(badBlock.errEl.textContent, "Syntax error in text");
  assert.equal(badBlock.srcEl.hidden, false);
  assert.equal(badBlock.stage.hidden, true);
  assert.equal(badBlock.toggleBtn.hidden, true);
  assert.equal(badBlock.expandBtn.hidden, true);

  // Toggle valid block to Source and verify redraw hits cache synchronously while preserving Source view.
  diagrams.toggleMermaidBlockView(validBlock);
  assert.equal(validBlock.stage.hidden, true);
  assert.equal(validBlock.srcEl.hidden, false);
  assert.equal(validBlock.toggleBtn.textContent, "Diagram");
  assert.equal(validBlock.toggleBtn.attrs["aria-pressed"], "true");

  const redrawnValid = mockMermaidBlock("graph TD\n  A --> B", true);
  const pendingCacheHit = diagrams.hydrateMermaid({ id: "pv-body-host", querySelectorAll: () => [redrawnValid] }, { scopeId: "pv:test" });
  assert.equal(pendingCacheHit.length, 0);
  assert.equal(renderCalls.length, 2);
  assert.equal(redrawnValid.stage.hidden, true);
  assert.equal(redrawnValid.srcEl.hidden, false);
  assert.equal(redrawnValid.toggleBtn.textContent, "Diagram");

  // Switching theme triggers one re-render with darkMode: false, and switching back hits dark cache.
  S.theme = "light";
  await Promise.all(diagrams.hydrateMermaid({ id: "pv-body-host", querySelectorAll: () => [redrawnValid] }, { scopeId: "pv:test" }));
  assert.equal(renderCalls.length, 3);
  assert.equal(initCalls.at(-1).themeVariables.darkMode, false);
  assert.equal(redrawnValid.toggleBtn.textContent, "Diagram");

  S.theme = "dark";
  const backToDark = diagrams.hydrateMermaid({ id: "pv-body-host", querySelectorAll: () => [redrawnValid] }, { scopeId: "pv:test" });
  assert.equal(backToDark.length, 0);
  assert.equal(renderCalls.length, 3);
});

test("mermaid SVG sanitizer strips scripts, inline handlers, javascript: links, and remote fetches while keeping internal markers", async () => {
  const { sanitizeMermaidSVG } = await import("./ui/js/diagrams.js");
  const hostile = `<svg id="ax-mmd-9" viewBox="0 0 300 120" onload="alert(1)">` +
    `<style>@import url("https://evil.example/a.css"); .edge { marker-end: url(#ax-mmd-9-arrow); background: url(https://evil.example/px.png); }</style>` +
    `<script>alert(1)</script><iframe src="https://evil.example"></iframe>` +
    `<image href="https://evil.example/track.png" width="10" height="10"/>` +
    `<a href="javascript:alert(1)" onclick="evil()" target="_blank"><rect width="20" height="20" onerror="evil()"/></a>` +
    `<a xlink:href="JavaScript:alert(2)"><text>click</text></a>` +
    `<a href="https://docs.example.org"><text>safe</text></a>` +
    `<path d="M0 0 L10 10" marker-end="url(#ax-mmd-9-arrow)"/>` +
    `</svg>`;
  const res = sanitizeMermaidSVG(hostile);
  assert.equal(res.width, 300);
  assert.equal(res.height, 120);
  assert.equal(res.baseId, "ax-mmd-9");
  assert.doesNotMatch(res.svg, /<script|<iframe|onload=|onclick=|onerror=|javascript:|@import|evil\.example|target="_blank"/i);
  assert.match(res.svg, /url\(#ax-mmd-9-arrow\)/);
  assert.match(res.svg, /href="https:\/\/docs\.example\.org"/);
});

test("mermaid lightbox mode opens without target=_blank and supports Fit/Actual size zoom and Copy source", async t => {
  const { S, MOBILE_MQ } = await import("./ui/js/state.js");
  const { openMediaLightbox } = await import("./ui/js/modals.js");
  const oldModal = S.modal;
  const oldMobile = MOBILE_MQ.matches;
  t.after(() => { S.modal = oldModal; MOBILE_MQ.matches = oldMobile; });

  MOBILE_MQ.matches = false;
  const controls = {};
  function element(key) {
    if (!controls[key]) {
      const attrs = {};
      const props = new Map();
      controls[key] = {
        isConnected: true,
        classList: mockClassList(),
        style: { setProperty(k, v) { props.set(k, v); } },
        focus() {},
        setAttribute(k, v) { attrs[k] = v; },
        getAttribute(k) { return attrs[k]; },
        addEventListener(k, f) { this[k] = f; },
        querySelector: element,
      };
    }
    return controls[key];
  }
  t.mock.method(document, "getElementById", element);

  openMediaLightbox([{
    kind: "mermaid",
    svg: '<svg id="ax-mmd-7" viewBox="0 0 640 320"><rect width="640" height="320"/></svg>',
    width: 640,
    height: 320,
    baseId: "ax-mmd-7",
    source: "graph TD\n  A --> B",
    name: "Mermaid diagram",
  }]);

  const html = element("modal-backdrop").innerHTML;
  assert.match(html, /lb-stage-svg/);
  assert.match(html, /data-mermaid-lightbox="1"/);
  assert.match(html, /id="lb-copy"[^>]*>Copy source</);
  assert.match(html, /id="lb-zoom"[^>]*aria-pressed="false">Actual size</);
  assert.doesNotMatch(html, /id="lb-zoom"[^>]*disabled/);
  assert.doesNotMatch(html, /target="_blank"|Open raw/);
  assert.match(element(".lb-svg-wrap")._svgMarkup, /<svg id="ax-mmd-7-i\d+"/);

  element("lb-zoom").click();
  assert.equal(element(".lb-stage").classList.contains("lb-actual"), true);
  assert.equal(element("lb-zoom").textContent, "Fit");
  assert.equal(element("lb-zoom").getAttribute("aria-pressed"), "true");

  element("lb-zoom").click();
  assert.equal(element(".lb-stage").classList.contains("lb-actual"), false);
  assert.equal(element("lb-zoom").textContent, "Actual size");
  assert.equal(element("lb-zoom").getAttribute("aria-pressed"), "false");
});

test("Web and Mobile group Sessions by new column dimensions and canonicalize win to Location", async t => {
  const { S, GROUP_CYCLE, MOBILE_MQ, canonicalGroupBy, groupLabel, syncUIPrefsFromSnapshot } = await import("./ui/js/state.js");
  const { availableGroupDims, recomputeRows, renderMobileFilterBar } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });

  for (const dim of ["status", "lifecycle", "activity", "effort", "yolo", "archived"]) {
    assert.ok(GROUP_CYCLE.includes(dim), `GROUP_CYCLE missing ${dim}`);
  }
  assert.equal(canonicalGroupBy("win"), "location");
  assert.equal(groupLabel("location"), "Location");
  assert.equal(groupLabel("win"), "Location");
  assert.equal(groupLabel("status"), "Status");
  assert.equal(groupLabel("lifecycle"), "Lifecycle");
  assert.equal(groupLabel("activity"), "Activity");
  assert.equal(groupLabel("effort"), "Effort");
  assert.equal(groupLabel("yolo"), "YOLO");
  assert.equal(groupLabel("archived"), "Archived");

  const now = new Date().toISOString();
  const sessions = [
    { id: "s1", state: "live", waiting: "input", display_phase: "live-waiting", effort: "high", yolo: true, locator: "dev:1", last: now },
    { id: "s2", state: "live", waiting: "auth", display_phase: "live-waiting", effort: "medium", yolo_pending: "on", last: now },
    { id: "s3", state: "live", waiting: "done", display_phase: "live-done-resident", last: now },
    { id: "s4", state: "live", waiting: "children", display_phase: "live-working", last: now },
    { id: "s5", state: "live", failed: true, display_phase: "concluded", last: now },
    { id: "s6", state: "live", done: true, display_phase: "live-done-resident", last: now },
    { id: "s7", state: "live", activity: "working", display_phase: "live-working", last: now },
    { id: "s8", state: "live", activity: "idle", detached: true, display_phase: "live-waiting", last: now },
    { id: "s9", state: "live", activity: "idle", display_phase: "live-waiting", last: now },
    { id: "s10", state: "crash", display_phase: "crashed", last: now },
    { id: "s11", state: "stopped", display_phase: "dormant", archived: true, last: now },
  ];
  Object.assign(S, {
    snap: { sessions, locations: [] },
    columns: ["name", "tag:team"],
    stateFilter: "All + subagents",
    hostFilter: "",
    muxFilter: "",
    query: "",
    locQuery: "",
    locSelectedKey: "__all__",
    locHideClosed: true,
    collapsedGroups: new Set(),
    sortColKey: "age",
    sortDesc: true,
  });

  const dims = availableGroupDims();
  for (const want of ["status", "lifecycle", "activity", "effort", "yolo", "archived", "tag:team"]) {
    assert.ok(dims.includes(want), `availableGroupDims missing ${want}`);
  }

  const buckets = (dim, stateFilter = "All + subagents") => {
    S.stateFilter = stateFilter;
    S.groupBy = dim;
    recomputeRows();
    return Object.fromEntries(S.rows.filter(r => r.kind === "group").map(r => [r.label, r.count]));
  };

  assert.deepEqual(buckets("status"), {
    "Needs you": 1, "Needs auth": 1, Review: 1, Waiting: 1,
    Failed: 1, Done: 1, Working: 1, Detached: 1, Idle: 1, Crash: 1,
  });
  assert.deepEqual(buckets("lifecycle"), {
    "waiting-live": 4, "done-resident": 2, "working-live": 2, concluded: 1, crashed: 1,
  });
  assert.deepEqual(buckets("activity"), {
    Waiting: 4, Working: 1, Idle: 4, Inactive: 1,
  });
  assert.deepEqual(buckets("effort"), {
    high: 1, medium: 1, "(unset)": 8,
  });
  assert.deepEqual(buckets("yolo"), {
    YOLO: 2, Standard: 8,
  });
  assert.deepEqual(buckets("archived", "Archived"), {
    Archived: 1,
  });
  assert.deepEqual(buckets("archived", "All + subagents"), {
    Active: 10,
  });
  assert.deepEqual(buckets("win"), {
    "dev:1": 1, "(no location)": 9,
  });

  // Persisted prefs canonicalize win -> location and preserve new dims on sync.
  S.prefsSig = "";
  syncUIPrefsFromSnapshot({ ui_prefs: { groupBy: "win" } }, true);
  assert.equal(S.groupBy, "location");
  syncUIPrefsFromSnapshot({ ui_prefs: { groupBy: "effort" } }, true);
  assert.equal(S.groupBy, "effort");

  // Mobile #mobile-group selector includes all new dimensions and shows exact label.
  MOBILE_MQ.matches = true;
  const elements = { "mobile-filter-bar": {}, "mobile-filter-pills": {}, "mobile-state-count": {} };
  for (const key of ["state", "group", "sort"]) {
    elements["mobile-" + key] = { options: [], add(opt) { this.options.push(opt); } };
    elements["mobile-" + key + "-value"] = {};
  }
  t.mock.method(document, "getElementById", id => elements[id]);
  globalThis.Option = class { constructor(text, value) { this.text = text; this.value = value; } };
  t.after(() => { delete globalThis.Option; });

  S.stateFilter = "All";
  S.groupBy = "effort";
  recomputeRows();
  renderMobileFilterBar();
  const groupOpts = elements["mobile-group"].options.map(o => [o.value, o.text]);
  assert.ok(groupOpts.some(([v, txt]) => v === "location" && txt === "Location"));
  for (const [v, txt] of [["status", "Status"], ["lifecycle", "Lifecycle"], ["activity", "Activity"], ["effort", "Effort"], ["yolo", "YOLO"], ["archived", "Archived"]]) {
    assert.ok(groupOpts.some(([ov, ot]) => ov === v && ot === txt), `mobile-group missing ${v}=${txt}`);
  }
  assert.equal(elements["mobile-group-value"].textContent, "Effort");
});

test("non-agent panes render subdued, group by Target, toggle persistently, and hide agent-only actions", async t => {
  const { S, MOBILE_MQ, applyColumnRegistry, cellHTML, syncUIPrefsFromSnapshot } = await import("./ui/js/state.js");
  const { openMobileSessionActions, recomputeRows, renderMobileFilterBar, renderPreview, renderSessions, renderSessionsToolbar, toggleNonAgentPanes } = await import("./ui/js/sessions.js");
  const { renderPaneStatusDock } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => {
    Object.assign(S, prior);
    MOBILE_MQ.matches = mobile;
  });

  applyColumnRegistry([
    { key: "harness", label: "Harness", width: 11, default_visible: true },
    { key: "name", label: "Session", width: 36, default_visible: true },
    { key: "status", label: "Status", width: 10, default_visible: false },
    { key: "model", label: "Model", width: 12, default_visible: false },
    { key: "cost", label: "Cost", width: 8, default_visible: false },
    { key: "win", label: "Location", width: 14, default_visible: true },
  ]);

  const now = new Date().toISOString();
  const sharedLoc = {
    key: "tmux::1:100\x00$1\x00@1",
    parent_key: "tmux::1:100\x00$1",
    mux: "tmux",
    instance: "tmux::1:100",
    session_id: "$1",
    session: "work",
    window_id: "@1",
    window: "dev",
    display_name: "dev",
    display_path: "work / dev",
    live: true,
    agents: ["agent-1"],
  };
  const ternLoc = {
    key: "tern::tern:w1\x001\x002",
    parent_key: "tern::tern:w1\x001",
    mux: "tern",
    instance: "tern::tern:w1",
    session_id: "1",
    session: "doc",
    window_id: "2",
    window: "notes",
    display_name: "notes",
    display_path: "doc / notes",
    live: true,
    shell_only: true,
  };
  const agentSess = {
    id: "agent-1", key: "agent-1", harness: "claude", name: "Ship fix",
    state: "live", activity: "working", model: "claude-sonnet-4",
    location_key: sharedLoc.key, location_path: sharedLoc.display_path,
    locator: "work:1.0", mux: "tmux", dir: "/work/repo", last: now,
  };
  const nvimPane = {
    id: "proc-0123456789abcdef01234567", key: "proc-0123456789abcdef01234567",
    non_agent: true, kind: "pane", cmd: "nvim", mux: "tmux",
    title: "app.go - NVIM · work / dev", state: "live",
    location_key: sharedLoc.key, location_path: sharedLoc.display_path,
    locator: "work:1.1", pane_id: "tmux::%2", dir: "/work/repo", last: now,
  };
  const ternShell = {
    id: "proc-fedcba9876543210fedcba98", key: "proc-fedcba9876543210fedcba98",
    non_agent: true, kind: "pane", cmd: "zsh", mux: "tern",
    title: "doc / notes", state: "live",
    location_key: ternLoc.key, location_path: ternLoc.display_path,
    locator: "tern:w1-7", pane_id: "tern::tern:w1-7", dir: "/work/notes", last: now,
  };

  const makeEl = () => ({
    hidden: false,
    innerHTML: "",
    textContent: "",
    className: "",
    children: [],
    dataset: {},
    style: {},
    classList: {
      set: new Set(),
      add(c) { this.set.add(c); },
      remove(c) { this.set.delete(c); },
      toggle(c, on) { if (on) this.set.add(c); else this.set.delete(c); },
      contains(c) { return this.set.has(c); },
    },
    addEventListener() {},
    focus() {},
    remove() {},
    replaceWith() {},
    insertBefore(node, ref) {
      const old = this.children.indexOf(node);
      if (old >= 0) this.children.splice(old, 1);
      const idx = ref ? this.children.indexOf(ref) : -1;
      if (idx >= 0) this.children.splice(idx, 0, node);
      else this.children.push(node);
    },
    replaceChildren(...nodes) { this.children.splice(0, this.children.length, ...nodes); this.innerHTML = ""; },
    querySelector() { return null; },
    querySelectorAll() { return []; },
    setAttribute(k, v) { this[k] = v; },
    getBoundingClientRect() { return { top: 0, bottom: 0, height: 0 }; },
  });
  const els = Object.fromEntries([
    "sessions-toolbar", "col-header", "sessions-list", "pv-head-host", "preview-scroll",
    "pane-divider", "send-bar", "footer-left", "footer-right", "flash-error",
    "modal-backdrop", "mobile-filter-bar", "mobile-filter-pills", "mobile-state-count",
    "mobile-search-wrap", "mobile-search-mode", "mobile-search-input", "mobile-search-clear",
    "mobile-restore-bar", "mobile-select-bar", "nav-left", "nav-right", "locations-list",
    "loc-header", "loc-tools", "loc-host-bar", "prompt-bar", "prompt-label", "prompt-input",
    "hints-left", "hints-right", "workspace", "sessions-area", "table-scroll",
  ].map(id => [id, makeEl()]));
  for (const key of ["state", "group", "sort"]) {
    els["mobile-" + key] = { options: [], add(opt) { this.options.push(opt); } };
    els["mobile-" + key + "-value"] = makeEl();
  }
  const pvBodyHost = makeEl();
  els["preview-scroll"].querySelector = (sel) => sel === "#pv-body-host" ? pvBodyHost : null;
  els["modal-backdrop"].querySelector = () => makeEl();
  els["locations-list"].querySelector = () => null;
  const listChildren = [];
  const makeNode = (html) => {
    const node = makeEl();
    node._html = html;
    node.remove = () => {
      const idx = listChildren.indexOf(node);
      if (idx >= 0) listChildren.splice(idx, 1);
    };
    node.replaceWith = (fresh) => {
      const idx = listChildren.indexOf(node);
      if (idx >= 0) listChildren[idx] = fresh;
    };
    return node;
  };
  els["sessions-list"] = {
    ...makeEl(),
    get children() { return listChildren; },
    replaceChildren(...nodes) { listChildren.splice(0, listChildren.length, ...nodes); },
    append(...nodes) { listChildren.push(...nodes); },
    insertBefore(node, ref) {
      const old = listChildren.indexOf(node);
      if (old >= 0) listChildren.splice(old, 1);
      const idx = ref ? listChildren.indexOf(ref) : -1;
      if (idx >= 0) listChildren.splice(idx, 0, node);
      else listChildren.push(node);
    },
  };
  let lastHTMLMarkup = "";
  globalThis.document.createElement = () => {
    const tpl = { _inner: "", content: { firstElementChild: null } };
    Object.defineProperty(tpl, "innerHTML", {
      get() { return tpl._inner; },
      set(html) {
        tpl._inner = html;
        lastHTMLMarkup += html + "\n";
        tpl.content.firstElementChild = makeNode(html);
      },
    });
    return tpl;
  };
  t.mock.method(document, "getElementById", id => els[id] ??= makeEl());
  globalThis.Option = class { constructor(text, value) { this.text = text; this.value = value; } };
  t.after(() => { delete globalThis.Option; delete globalThis.document.createElement; });

  const patches = [];
  t.mock.method(globalThis, "fetch", (path, opts = {}) => {
    if (path === "/api/v1/ui-prefs" && opts.method === "PATCH") {
      patches.push(JSON.parse(opts.body));
    }
    return Promise.resolve(Response.json({ ok: true }));
  });

  MOBILE_MQ.matches = false;
  Object.assign(S, {
    snap: {
      mux: "composite",
      mux_active: true,
      active_muxes: ["tmux", "tern"],
      sessions: [agentSess, nvimPane, ternShell],
      locations: [sharedLoc, ternLoc],
      ui_prefs: {},
    },
    readOnly: false,
    columns: ["harness", "name", "status", "model", "cost", "win"],
    stateFilter: "All",
    hostFilter: "",
    muxFilter: "",
    groupBy: "location",
    query: "",
    locQuery: "",
    locSelectedKey: "__all__",
    locHideClosed: false,
    hideNonAgentPanes: false,
    collapsedGroups: new Set(),
    marks: new Set(),
    visual: null,
    sortColKey: "age",
    sortDesc: true,
    focus: "sessions",
    prefsPending: 0,
    prefsInFlight: false,
    prefsSig: "",
  });

  // 1. Target grouping combines agent-1 and nvimPane under "work / dev" without inflating agent counts.
  recomputeRows();
  const groupRows = S.rows.filter(r => r.kind === "group");
  assert.equal(groupRows.length, 2);
  const sharedGrp = groupRows.find(g => g.groupKey === sharedLoc.key);
  assert.equal(sharedGrp.label, "work / dev");
  assert.equal(sharedGrp.count, 2);
  assert.equal(sharedGrp.panes, 1);
  assert.equal(sharedGrp.working, 1);
  assert.equal(S.scopeCounts.All, 1);
  assert.equal(S.scopeCounts.Working, 1);

  for (const [st, wantPanes] of [["Live", 2], ["Working", 0], ["Needs you", 0], ["Idle", 0],
    ["All + subagents", 2], ["Live + subagents", 2], ["Subagents", 0], ["Archived", 0], ["All", 2]]) {
    S.stateFilter = st;
    recomputeRows();
    const visiblePanes = S.rows.filter(r => r.kind === "session" && r.s.non_agent).length;
    assert.equal(visiblePanes, wantPanes, `state=${st} non-agent pane count`);
  }

  // 2. Desktop row rendering applies subdued class, muted h-pane badge, and blank agent-only cells.
  assert.match(cellHTML("harness", nvimPane), /h-badge h-pane[\s\S]*nvim/);
  assert.equal(cellHTML("model", nvimPane), "");
  assert.equal(cellHTML("cost", nvimPane), "");
  assert.equal(cellHTML("status", nvimPane), `<span class="c-dimmer">pane</span>`);

  lastHTMLMarkup = "";
  renderSessions();
  assert.match(lastHTMLMarkup, /class="sess-row[^"]*non-agent-pane"/);
  assert.match(lastHTMLMarkup, /1 session · 1 pane/);

  // Desktop toolbar shows accessible Panes toggle.
  renderSessionsToolbar();
  assert.match(els["sessions-toolbar"].innerHTML, /id="nav-panes-toggle"[^>]*aria-pressed="true"/);

  // 3. Desktop preview & footer hide agent-only actions (Fork, YOLO, Rename, Tags, Stop, Send).
  S.cursor = S.rows.findIndex(r => r.kind === "session" && r.s.key === nvimPane.key);
  S.selectedSessionKey = nvimPane.key;
  renderPreview();
  assert.match(els["pv-head-host"].innerHTML, /id="pv-enter-btn"[^>]*>Open Pane</);
  assert.doesNotMatch(els["pv-head-host"].innerHTML, /pv-fork-btn|pv-yolo-btn|pv-rename-btn|pv-tag-btn|pv-stop-btn/);
  assert.equal(els["send-bar"].hidden, true);
  assert.doesNotMatch(els["footer-right"].innerHTML, /yolo|rename|tag|send|stop/i);

  // Target surface dock hides agent composer for non-agent panes.
  const dockEl = { hidden: false };
  const fakeWrap = {
    dataset: {},
    querySelector: sel => sel === ".surf-dock" ? dockEl : null,
  };
  renderPaneStatusDock(fakeWrap, { pane_id: "tern:w1-7", kind: "shell" }, ternShell, { turns: [] });
  assert.equal(dockEl.hidden, true);

  // 4. Mobile card hides swipe actions & agent-only sheet buttons, and exposes toggle pill.
  MOBILE_MQ.matches = true;
  lastHTMLMarkup = "";
  els["sessions-list"]._keyedMap = null;
  renderSessions();
  assert.match(lastHTMLMarkup, /class="sess-card[^"]*non-agent-pane"/);
  assert.doesNotMatch(lastHTMLMarkup, /data-swipe-key="proc-0123456789abcdef01234567"/);

  renderMobileFilterBar();
  assert.match(els["mobile-filter-pills"].innerHTML, /id="mob-panes-toggle"[^>]*data-toggle-panes[^>]*aria-pressed="true"/);

  openMobileSessionActions(S.rows.findIndex(r => r.kind === "session" && r.s.key === nvimPane.key));
  assert.match(els["modal-backdrop"].innerHTML, /Open Pane/);
  assert.doesNotMatch(els["modal-backdrop"].innerHTML, /Fork|Archive|Rename|Edit Tags|Enable YOLO|Stop Session/);

  // 5. Toggle hides non-agent panes, persists hideNonAgentPanes via PATCH /api/v1/ui-prefs, and syncs back from snapshot.
  MOBILE_MQ.matches = false;
  toggleNonAgentPanes();
  assert.equal(S.hideNonAgentPanes, true);
  assert.equal(S.rows.filter(r => r.kind === "session" && r.s.non_agent).length, 0);
  await new Promise(resolve => setImmediate(resolve));
  assert.ok(patches.some(p => p.hideNonAgentPanes === true), `expected hideNonAgentPanes PATCH, got ${JSON.stringify(patches)}`);

  S.prefsSig = "";
  syncUIPrefsFromSnapshot({ ui_prefs: { hideNonAgentPanes: false } }, true);
  assert.equal(S.hideNonAgentPanes, false);
});

test("cumulative native text yields to saved text and errors, never to a screen echo or a previous exchange", async () => {
  const { chatTail } = await import("./ui/js/chat-live.js");
  const live = { text: "Alpha beta", time: new Date(3000).toISOString() };
  const answer = { Role: "assistant", Text: live.text };
  assert.equal(chatTail([answer], live).text, "");
  assert.equal(chatTail([answer], { ...live, text: "Alph" }).text, "");
  assert.equal(chatTail([{ role: "assistant", text: "Alpha" }], live).text, " beta");
  assert.equal(chatTail([answer, user("Again", 2)], live).text, live.text);
  assert.equal(chatTail([user("Next", 4)], live).text, "");
  assert.equal(chatTail([{ Role: "screen", Text: live.text }], live).text, live.text);
  assert.equal(chatTail([{ Role: "error", Text: "Provider: failed" }], { error: "failed" }).error, "");
});

async function liveFixture(t, st, refresh) {
  const { openChatStream } = await import("./ui/js/chat-live.js");
  const { S } = await import("./ui/js/state.js");
  const session = S.snap.sessions[0];
  Object.assign(session, { state: "live", managed: true, managed_run_id: "run-A" });
  st.run = session.managed_run_id;
  const frames = new Map();
  let source, paints = 0, id = 0;
  const globals = {
    EventSource: class extends EventTarget {
      static CLOSED = 2;
      constructor(path) {
        super();
        this.path = path;
        if (path.startsWith("/api/v1/events?")) this.constructor.inventory = this;
        else source ||= this;
      }
      close() { this.readyState = 2; }
    },
    requestAnimationFrame(fn) { frames.set(++id, fn); return id; },
    cancelAnimationFrame(key) { frames.delete(key); },
  };
  t.after(() => st.chat?.close());
  for (const [key, value] of Object.entries(globals)) {
    const prior = Object.getOwnPropertyDescriptor(globalThis, key);
    Object.defineProperty(globalThis, key, { value, configurable: true });
    t.after(() => prior ? Object.defineProperty(globalThis, key, prior) : delete globalThis[key]);
  }
  const chat = st.chat = openChatStream(session, st, {
    current: () => !document.hidden && session.managed_run_id === "run-A",
    refresh, paint: () => paints++,
  });
  const send = (type, data) => source.dispatchEvent(new MessageEvent(type, {
    data: JSON.stringify({ session_id: "other/saved", run_id: "run-A", ...data }),
  }));
  return { source, chat, send, draw() { frames.forEach(fn => fn()); frames.clear(); return paints; } };
}

test("native stream rejects other owners and generations, coalesces chunks, clears on loss and ignores late events", async t => {
  const { st } = await historyFixture(t, []);
  const reads = [];
  const { source, chat, send, draw } = await liveFixture(t, st, fresh => reads.push(!!fresh));
  assert.equal(source.path, "/api/v1/sessions/saved/events?host=other");
  const payload = { phase: "working", text: "not this Session", revision: "r1" };
  for (const session_id of ["saved", "another/saved", "other/next"]) send("live", { ...payload, session_id });
  send("live", { ...payload, run_id: "run-B" });
  send("live", { ...payload, run_id: "" });
  assert.equal(draw(), 0);
  send("snapshot", { turns: [], cursor: "c1" });
  send("live", { ...payload, text: "Hello" });
  send("live", { ...payload, text: "\x1b[31mHello\x1b[m world\x07", revision: "r2", thinking: "private" });
  send("live", { ...payload, revision: "r2" });
  assert.equal(draw(), 1);
  assert.equal(chat.live.text, "Hello world");
  assert.equal(chat.live.thinking, undefined);
  send("status", { phase: "tool", tool: "Read" });
  assert.equal(chat.live.tool, "Read");
  assert.equal(chat.live.text, "Hello world");
  assert.deepEqual(reads, []);
  send("status", { phase: "waiting" });
  assert.equal(chat.live.phase, "waiting");
  send("status", { phase: "error", error: "Provider failed" });
  assert.equal(chat.live.error, "Provider failed");
  send("status", { phase: "idle" });
  assert.equal(chat.live.text, "");
  source.onerror();
  assert.equal(chat.healthy, false);
  assert.equal(chat.reconnecting, true);
  assert.equal(chat.live, null);
  source.onopen();
  send("reset", { reason: "gap" });
  assert.equal(reads.at(-1), true);
  chat.close();
  send("live", payload);
  assert.equal(chat.live, null);
  assert.equal(draw(), 1);
});

test("slow history coalesces replacement tails and reset across a pending send without extra polling", async t => {
  const { S } = await import("./ui/js/state.js");
  const { schedulePaneUpdate, startTargetPoll } = await import("./ui/js/target.js");
  t.mock.timers.enable({ apis: ["setTimeout", "setInterval", "Date"], now: 1000 });
  const turns = [user("Earlier", 1)], saved = [...turns, user("New", 2)];
  const pending = Promise.withResolvers();
  const { st, load, requests } = await historyFixture(t, [{ turns }, { turns }, pending.promise, { turns: saved }, { turns: saved }]);
  const pane = S.target.layout.panes[0];
  const { source, send } = await liveFixture(t, st, fresh => {
    if (fresh) st.freshPending = true;
    schedulePaneUpdate(pane);
  });
  S.conn = "live";
  await load();
  startTargetPoll();
  send("snapshot", { cursor: "base", turns });
  t.mock.timers.tick(32000);
  assert.equal(requests.length, 2);
  const item = beginOutgoing(st.outbox, "New", turns);
  send("turns.changed", { cursor: "1", turns: saved.slice(-1) });
  t.mock.timers.tick(100);
  assert.equal(requests.length, 3);
  send("reset", { run_id: undefined, reason: "history_gap" });
  send("snapshot", { cursor: "2", turns: saved.slice(-1) });
  send("turns.changed", { cursor: "2", turns: saved.slice(-1) });
  t.mock.timers.tick(100);
  assert.equal(requests.length, 3);
  assert.equal(st.outbox[0], item);
  pending.resolve({ turns });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 4);
  assert.equal(requests.at(-1).cache, "no-store");
  assert.deepEqual(st.turns, saved);
  assert.equal(item.confirmed, true);
  assert.deepEqual(st.outbox, []);
  source.close();
  source.onerror();
  assert.equal(st.chat.reconnecting, false);
  t.mock.timers.tick(16000);
  assert.equal(requests.length, 5);
});

test("runless resets invalidate only the focused Session; unpinned content and previous sign-ins cannot paint", async t => {
  const { S } = await import("./ui/js/state.js");
  const { st } = await historyFixture(t, []);
  const refreshes = [];
  const { chat, send, draw } = await liveFixture(t, st, fresh => refreshes.push(fresh));
  const live = { phase: "working", revision: "1", text: "In progress" };
  send("live", live);
  assert.equal(draw(), 1);
  send("reset", { session_id: "elsewhere/saved", run_id: undefined });
  send("reset", { run_id: "old" });
  assert.equal(chat.live.text, "In progress");
  send("reset", { run_id: undefined, reason: "unavailable", ...live });
  assert.equal(chat.live, null);
  assert.equal(draw(), 2);
  assert.deepEqual(refreshes, [true]);
  for (const type of ["live", "status", "turns.changed", "snapshot"]) send(type, { ...live, run_id: undefined });
  assert.equal(chat.live, null);
  assert.equal(chat.healthy, false);
  st.key = "other/new";
  send("live", live);
  send("reset", { run_id: undefined });
  assert.equal(chat.live, null);
  st.key = "other/saved";
  S.snap.sessions[0].managed_run_id = "run-B";
  send("live", live);
  assert.equal(chat.live, null);
  S.snap.sessions[0].managed_run_id = "run-A";
  send("live", live);
  S.authEpoch++;
  send("reset", { run_id: undefined });
  assert.equal(draw(), 2);
  assert.deepEqual(refreshes, [true]);
});

test("suspending a chat stops pending paints and an expired draft owner cannot reappear on return", async t => {
  const { S } = await import("./ui/js/state.js");
  const { clearConversationCache, ensurePaneTurnState, suspendWorkspace } = await import("./ui/js/target.js");
  const { st } = await historyFixture(t, []);
  const { source, chat, send, draw } = await liveFixture(t, st, () => assert.fail("unexpected read"));
  const pane = S.target.layout.panes[0];
  S.target.chat = chat;
  chat.pid = pane.pane_id;
  send("live", { phase: "working", text: "Unpainted", revision: "1" });
  suspendWorkspace();
  assert.equal(source.readyState, 2);
  assert.equal(draw(), 0);
  assert.equal(st.chat, null);
  const session = pane.session;
  let disposed = false;
  st.draft = "Old identity";
  st.attachments.push({ blobURL: "blob:old" });
  const revoked = [];
  t.mock.method(URL, "revokeObjectURL", url => revoked.push(url));
  t.after(clearConversationCache);
  pane.session = { id: "different" };
  ensurePaneTurnState(pane);
  st.draftSync = { current: () => false, dispose: () => { disposed = true; } };
  pane.session = session;
  const restored = ensurePaneTurnState(pane);
  assert.equal(disposed, true);
  assert.deepEqual(revoked, ["blob:old"]);
  assert.notEqual(restored, st);
  assert.equal(restored.draft, "");
  assert.deepEqual(restored.attachments, []);
  S.target = null;
  suspendWorkspace();
});

test("local OMP journal hints avoid duplicate reads until the focused stream disconnects", async t => {
  const { S } = await import("./ui/js/state.js");
  const { schedulePaneUpdate } = await import("./ui/js/target.js");
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const turns = [user("First", 1)], saved = [...turns, user("Next", 2)];
  const offline = [...saved, user("Next", 3)];
  const { st, load, requests } = await historyFixture(t, [{ turns }, { turns }, { turns: saved }, { turns: offline }], "");
  const pane = S.target.layout.panes[0];
  const { source, send } = await liveFixture(t, st, () => schedulePaneUpdate(pane));
  await load();
  send("snapshot", { session_id: "saved", cursor: "before", turns });
  send("turns.changed", { session_id: "saved", cursor: "after", turns: saved });
  t.mock.timers.tick(40);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(st.turns, saved);
  assert.doesNotMatch(requests.at(-1).path, /watch=/);
  schedulePaneUpdate(pane, true);
  t.mock.timers.tick(1500);
  assert.equal(requests.length, 3);
  source.onerror();
  schedulePaneUpdate(pane, true);
  t.mock.timers.tick(100);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(st.turns, offline);
  assert.match(requests.at(-1).path, /watch=1/);
});

test("remote journal beats healthy but delayed Session history, with one read per burst", async t => {
  const { S } = await import("./ui/js/state.js");
  const { connectSSE } = await import("./ui/js/events.js");
  const { schedulePaneUpdate } = await import("./ui/js/target.js");
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const turns = [user("Check this", 1)];
  const saved = [...turns, { Role: "assistant", Text: "Remote final", Time: new Date(3000).toISOString() }];
  const { st, load, requests } = await historyFixture(t, [{ turns }, { turns }, { turns: saved }]);
  const pane = S.target.layout.panes[0];
  const { send } = await liveFixture(t, st, () => schedulePaneUpdate(pane));
  await load();
  S.conn = "live";
  connectSSE();
  send("snapshot", { cursor: "before", turns });
  send("status", { cursor: "before", phase: "working" });
  const hint = session_id => EventSource.inventory.dispatchEvent(new MessageEvent("turns.changed", { data: JSON.stringify({ session_id }) }));
  hint("elsewhere/saved");
  t.mock.timers.tick(100);
  assert.equal(requests.length, 2);
  for (let i = 0; i < 20; i++) hint("other/saved");
  t.mock.timers.tick(100);
  await new Promise(resolve => setImmediate(resolve));
  assert.deepEqual(st.turns, saved);
  assert.match(requests.at(-1).path, /host=other$/);
  assert.equal(requests.length, 3);
  t.mock.timers.tick(8000);
  send("turns.changed", { cursor: "after", turns: saved, truncated: false });
  send("status", { cursor: "after", phase: "idle" });
  t.mock.timers.tick(100);
  assert.equal(requests.length, 3);
});

test("idle keeps the native partial through a stale history read until the journal supplies the final", async t => {
  const { S } = await import("./ui/js/state.js");
  const { chatTail } = await import("./ui/js/chat-live.js");
  const { schedulePaneUpdate } = await import("./ui/js/target.js");
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const turns = [user("Question", 1)], pending = Promise.withResolvers();
  const saved = [...turns, { Role: "assistant", Text: "Final answer", Time: new Date(3000).toISOString() }];
  const { st, load, requests } = await historyFixture(t, [{ turns }, { turns }, pending.promise, { turns: saved }]);
  const pane = S.target.layout.panes[0];
  const { chat, send } = await liveFixture(t, st, () => schedulePaneUpdate(pane));
  await load();
  send("snapshot", { cursor: "initial", turns });
  send("live", { revision: "1", phase: "working", text: "Final ans", time: new Date(2000).toISOString() });
  send("status", { phase: "idle" });
  send("live", { revision: "2", phase: "idle", time: new Date(4000).toISOString() });
  t.mock.timers.tick(100);
  assert.equal(chat.live.phase, "idle");
  assert.equal(chatTail(st.turns, chat.live).text, "Final ans");
  for (let i = 0; i < 10; i++) schedulePaneUpdate(pane, true);
  t.mock.timers.tick(100);
  assert.equal(requests.length, 3);
  pending.resolve({ turns });
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(requests.length, 4);
  assert.deepEqual(st.turns, saved);
  assert.equal(chatTail(st.turns, chat.live).text, "");
  send("status", { phase: "working" });
  assert.equal(chat.live.text, "");
});

test("backup explorer filters sessions and renders archive & merged controls without color emojis", async t => {
  const { S } = await import("./ui/js/state.js");
  const { filterBackupSessions, renderBackupModal } = await import("./ui/js/backup.js");
  const { openMobileListMenu } = await import("./ui/js/sessions.js");

  const items = [
    { hostname: "srv-01", backup_name: "a.axbak", backup_time: "2026-12-21T14:00:00Z", summary: { session_id: "s1", harness: "claude", title: "Deploy web backup", dir: "/home/user/app", message_count: 6, has_native: true } },
    { hostname: "laptop1", backup_name: "b.axbak", backup_time: "2026-12-21T12:00:00Z", summary: { session_id: "s2", harness: "opencode", title: "SQLite migration", dir: "/Users/user/db", message_count: 4, has_native: true } },
  ];
  assert.equal(filterBackupSessions(items, "srv-01", "").length, 1);
  assert.equal(filterBackupSessions(items, "", "opencode")[0].summary.session_id, "s2");
  assert.equal(filterBackupSessions(items, "web", "claude").length, 1);

  const oldModal = S.modal;
  const oldRO = S.readOnly;
  t.after(() => { S.modal = oldModal; S.readOnly = oldRO; });
  S.readOnly = false;
  const controls = {};
  const el = key => controls[key] ??= {
    isConnected: true, hidden: true, innerHTML: "", classList: { add() {}, remove() {} },
    focus() {}, addEventListener(event, callback) { this[event] = callback; }, querySelector(sel) { return el(sel); }, querySelectorAll() { return []; },
  };
  t.mock.method(document, "getElementById", el);
  S.modal = {
    type: "backups",
    view: "merged",
    locations: [{ name: "vault-vol", uri: "sftp://vault/backups" }],
    harnesses: ["claude", "opencode"],
    from: "vault-vol",
    backups: [],
    merged: items,
    query: "",
    harnessFilter: "",
    selected: new Set(["a.axbak/s1"]),
    conflict: "skip",
    toHarness: "",
    busy: false,
    status: "",
    error: "",
  };
  renderBackupModal();
  const html = el("modal-backdrop").innerHTML;
  assert.match(html, /Session Backups/);
  assert.match(html, /Deploy web backup/);
  assert.match(html, /Restore Selected \(1\)/);
  assert.match(html, /Dry Run \(1\)/);
  assert.doesNotMatch(html, /[\p{Emoji_Presentation}\uFE0F]/u);
  assert.match(html, /aria-label="Select Deploy web backup from a.axbak"/);
  assert.doesNotMatch(html, /sftp:\/\/vault|bak-uri-input|bak-dir-override/);
  const m = S.modal;
  Object.assign(m, { view: "archive", activeArchive: "a.axbak", manifest: { sessions: [items[0].summary], omissions: ["s3: read failed"] } });
  renderBackupModal();
  assert.match(el("modal-backdrop").innerHTML, /Partial backup: s3: read failed/);
  el("bak-conflict").change({ target: { value: "overwrite" } });
  el("bak-to-harness").change({ target: { value: "opencode" } });
  const prompts = [];
  const prev = window.confirm;
  t.after(() => { window.confirm = prev; });
  window.confirm = msg => { prompts.push(msg); return false; };
  await el("bak-restore-all").click();
  assert.match(prompts[0], /a\.axbak.*opencode.*overwrite/s);
  m.busy = true;
  renderBackupModal();
  assert.match(el("modal-backdrop").innerHTML, /fieldset class="bak-modal" disabled/);
  await el("bak-restore-all").click();
  assert.equal(prompts.length, 1);
  m.busy = false;
  el("bak-back").click();
  assert.equal(m.conflict, "skip");
  assert.equal(m.toHarness, "");
  assert.equal(m.selected.size, 0);
  const oldSnap = S.snap;
  t.after(() => { S.snap = oldSnap; });
  S.snap = { mux: "none" };
  openMobileListMenu();
  assert.doesNotMatch(el("modal-backdrop").innerHTML, /data-ml-act="backups"/);
  S.snap = { backups_available: true };
  openMobileListMenu();
  assert.match(el("modal-backdrop").innerHTML, /data-ml-act="backups"/);
});

async function draftFixture(t) {
  const { S } = await import("./ui/js/state.js");
  const { SharedDraft } = await import("./ui/js/drafts.js");
  const prior = { ...S };
  Object.assign(S, { authIdentity: { draft_scope: "login" }, readOnly: false });
  const st = { key: "test", draft: "", attachments: [], uploads: [] };
  const sync = new SharedDraft(st, { id: st.key });
  t.after(() => { sync.dispose(); Object.assign(S, prior); });
  const label = {};
  const session = { id: st.key, state: "live", managed: true, managed_run_id: "run" };
  const info = { key: st.key, id: st.key, state: "live", run_id: "run", capabilities: { stage: true } };
  sync.view = { stageProof: () => ({ session, info }), sensitive: () => false, box: { querySelector: () => label },
    stage: {}, retry: {}, mine: {}, shared: {}, apply() {}, recover() {} };
  const edit = text => { st.draft = text; sync.edit(); };
  return { S, st, sync, label, edit };
}

test("draft recovery keeps concurrent edits and resolves CAS conflicts explicitly", async t => {
  const { sync, edit, st, label } = await draftFixture(t);
  let remote = { version: 1, text: "desktop" };
  const writes = [];
  let release;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    assert.equal(opts.headers["X-AX-Draft-Scope"], "login");
    if (!opts.body) return Response.json(remote);
    const doc = JSON.parse(opts.body);
    writes.push(doc);
    if (doc.version !== remote.version) return Response.json(remote, { status: 409 });
    if (doc.text === "phone") await new Promise(r => { release = r; });
    remote = { version: doc.version + 1, text: doc.text };
    return Response.json(remote);
  });
  await sync.sync(true);
  assert.equal(st.draft, "desktop");
  edit("phone");
  const saving = sync.sync();
  edit("next");
  release();
  await saving;
  assert.equal(st.draft, "next");
  await sync.sync();
  assert.deepEqual(remote, { text: "next", version: 3 });
  remote = { version: 4, text: "other" };
  edit("mine");
  await sync.sync();
  assert.equal(st.draft, "mine");
  assert.match(label.textContent, /changed elsewhere/);
  assert.equal(writes.length, 3);
  sync.resolve(true);
  assert.equal(st.draft, "other");
  remote = { version: 5, text: "concurrent" };
  edit("mine again");
  await sync.sync();
  sync.resolve(false);
  assert.deepEqual(writes.at(-1), { version: 5, text: "mine again" });
});

test("slow draft recovery, offline edits, private input and attachments never auto-send", async t => {
  const { S, sync, edit, st, label } = await draftFixture(t);
  let release;
  const calls = [];
  let offline = true;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    calls.push([path, opts.body]);
    if (calls.length === 1) await new Promise(r => { release = r; });
    if (offline) throw new TypeError("offline");
    return Response.json(opts.body ? { version: 1, text: JSON.parse(opts.body).text } : { version: 0, text: "" });
  });
  const load = sync.sync(true);
  edit("unsent");
  release();
  await load;
  assert.equal(st.draft, "unsent");
  assert.match(label.textContent, /not synced/);
  offline = false;
  await sync.sync(true);
  assert.equal(JSON.parse(calls.at(-1)[1]).text, "unsent");
  st.attachments.push({ path: "/private.jpg" });
  edit("look /private.jpg");
  await sync.sync();
  st.attachments = [];
  sync.view.sensitive = () => true;
  edit("secret");
  sync.view.sensitive = () => false;
  await sync.sync(true);
  assert.equal(calls.length, 3);
  assert.ok(calls.every(([p]) => p === "/api/v1/sessions/test/draft"));
  edit("");
  S.authEpoch++;
  await sync.sync(true);
  assert.equal(calls.length, 3);
});

test("a delayed initial draft never overwrites typing, a new Session or a new login", async t => {
  const { S, sync, st, edit } = await draftFixture(t);
  let release;
  t.mock.method(globalThis, "fetch", async () => {
    await new Promise(r => { release = r; });
    return Response.json({ version: 1, text: "other browser" });
  });
  const loading = sync.sync(true);
  edit("mine");
  release();
  await loading;
  assert.equal(st.draft, "mine");
  assert.equal(sync.conflict.text, "other browser");
  sync.resolve(true);
  for (const change of [() => { st.key = "another"; }, () => { S.authIdentity = { draft_scope: "another" }; }]) {
    st.key = "test";
    st.draft = "";
    const delayed = sync.sync(true);
    change();
    release();
    await delayed;
    assert.equal(st.draft, "");
  }
});

test("stage claims a version once, never appends twice on unknown delivery or a stale run", async t => {
  const { sync, st, edit, label } = await draftFixture(t);
  let remote = { version: 1, text: "saved" };
  const stages = [];
  let fail = "text_staged";
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    if (!opts.body) return Response.json(remote);
    const body = JSON.parse(opts.body);
    if (path.endsWith("/send")) {
      stages.push(body);
      if (fail === "disconnect") throw new TypeError("lost response");
      return Response.json({ code: fail }, { status: 409 });
    }
    if (body.version !== remote.version) return Response.json(remote, { status: 409 });
    remote = { version: remote.version + 1, text: body.text };
    return Response.json(remote);
  });
  for (fail of ["text_staged", "delivery_unknown", "disconnect"]) {
    remote = { version: remote.version + 1, text: "saved" };
    await sync.sync(true);
    await Promise.all([sync.stage(), sync.stage()]);
    await sync.sync(true);
    await sync.stage();
    assert.equal(st.draft, "");
    assert.equal(remote.text, "");
    assert.match(label.textContent, /already be staged/);
    assert.deepEqual(st.failedDrafts.at(-1), { text: "saved", attachments: [], uncertain: true });
    assert.equal(st.failedDrafts.length, stages.length);
  }
  assert.equal(stages.length, 3);
  assert.ok(stages.every(b => b.text === "saved" && b.enter === false && b.run_id === "run" && b.request_id));
  edit("unsent");
  await sync.sync();
  remote = { version: remote.version + 1, text: "changed elsewhere" };
  await sync.stage();
  assert.equal(st.draft, "unsent");
  assert.equal(stages.length, 3);
  sync.resolve(true);
  const stage = sync.stage();
  const proof = sync.view.stageProof();
  sync.view.stageProof = () => ({ session: { ...proof.session, managed_run_id: "new-run" }, info: { ...proof.info, run_id: "new-run" } });
  await stage;
  assert.equal(stages.length, 3);
  assert.equal(st.draft, "changed elsewhere");
});

async function composerFixture(t, mobile) {
  const { S, MOBILE_MQ, clearSendReceipts } = await import("./ui/js/state.js");
  const { applyNewTargetLayout, buildPaneSurfaceDOM, createTargetState, ensurePaneTurnState, sendPaneCommand } = await import("./ui/js/target.js");
  const prior = { ...S }, oldMobile = MOBILE_MQ.matches, oldWindow = globalThis.window;
  t.mock.timers.enable({ apis: ["setTimeout"] });
  MOBILE_MQ.matches = mobile;
  globalThis.window = { ...oldWindow, Event };
  const session = { key: "stage-test", id: "stage-test", host: "", state: "live", managed: true, managed_run_id: "run" };
  const info = { ...session, run_id: "run", capabilities: { stage: true, terminal: true, draft: true, send: true, run_input: true } };
  const pane = { pane_id: "%1", kind: "agent", session_id: session.key, session, active: true };
  const target = createTargetState({ live: true, managed: true, panes: [pane] });
  target.inspection = { key: session.key, run: "run", pid: pane.pane_id, epoch: S.authEpoch, info, controller: new AbortController() };
  Object.assign(S, { target, snap: { sessions: [session] }, readOnly: false, terminalEnabled: true, authIdentity: { draft_scope: "test" } });
  const st = ensurePaneTurnState(pane);
  st.inFlight = true;
  t.after(() => {
    st.draftSync?.dispose();
    clearSendReceipts();
    Object.assign(S, prior);
    MOBILE_MQ.matches = oldMobile;
    globalThis.window = oldWindow;
  });
  const nodes = new Map();
  function node(sel) {
    if (!nodes.has(sel)) nodes.set(sel, Object.assign(new EventTarget(), {
      dataset: { paneId: pane.pane_id }, style: {}, value: "", isConnected: true, querySelector: node, closest: node,
      querySelectorAll: () => [], classList: { toggle() {} }, focus() {},
    }));
    return nodes.get(sel);
  }
  const form = node(".surf-cmd"), ta = node(".surf-cmd-in");
  form.requestSubmit = () => form.dispatchEvent(new Event("submit"));
  const edit = text => { ta.value = text; ta.dispatchEvent(new Event("input")); };
  const settle = () => new Promise(resolve => setImmediate(resolve));
  let remote = { version: 1, text: "saved" };
  const posts = [];
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    if (!opts.body) return Response.json(remote);
    const body = JSON.parse(opts.body);
    if (path.endsWith("/draft")) {
      if (body.version !== remote.version) return Response.json(remote, { status: 409 });
      remote = { version: remote.version + 1, text: body.text };
      return Response.json(remote);
    }
    return new Promise((resolve, reject) => posts.push({ path, body, reject, reply: (delivery, status = 200, code) =>
      resolve(Response.json({ ok: status === 200, delivery, code, request_id: body.request_id }, { status })) }));
  });
  const body = node(".pane-body");
  body.dataset.mode = "surface";
  body.dataset.sessKey = session.key;
  buildPaneSurfaceDOM(body, pane);
  // Mount the editor and recovery controls without the unrelated transcript.
  const editor = { querySelector: sel => [".surf-failed", ".surf-cmd-in"].includes(sel) ? node(sel) : null,
    closest: node, dataset: {} };
  target.tileEls[pane.pane_id] = Object.assign(node(".ax-pane"), {
    querySelector: sel => sel === ".pane-body" ? body : sel === ".surf-wrap" ? editor : null,
  });
  await settle();
  assert.equal(ta.value, "saved");
  const promote = (run = "run") => {
    t.mock.method(document, "getElementById", id => ["target-canvas", "term-bar-left"].includes(id) ? node(id) : null);
    session.managed_launch_id = session.id;
    const native = { ...session, id: "native", key: "native", managed_run_id: run };
    const next = { ...pane, session_id: native.key, session: native };
    target.suspended = true;
    st.loading = true;
    applyNewTargetLayout({ managed: true, live: true, active_pane_id: next.pane_id, panes: [next] },
      { sessionTarget: true, preserveActive: true });
    if (st.key === native.key) {
      target.inspection = { ...target.inspection, key: native.key, run, epoch: S.authEpoch,
        info: { ...info, ...native, run_id: run } };
      st.inFlight = true;
      st.draftSync.paint();
    }
  };
  return { st, session, ta, edit, settle, posts, node, promote, remote: () => remote, send: () => sendPaneCommand(pane, ta.value, ta),
    stage: node('[data-draft="stage"]'), sendButton: node(".surf-send-btn") };
}

test("desktop Stage waits for queued uploads and sends to finish, including a failed upload", async t => {
  const { st, edit, settle, posts, send, stage, remote } = await composerFixture(t, false);
  let upload;
  st.uploads.push({ owner: st.key, mode: "surface", promise: new Promise(resolve => { upload = resolve; }) });
  const first = send();
  edit("follow-up");
  const second = send();
  edit("for the PTY");
  await settle();
  await st.draftSync.sync();
  assert.equal(remote().text, "for the PTY");
  assert.equal(stage.disabled, true);
  await stage.onclick();
  assert.equal(posts.length, 0);
  upload([{ quoted: "a.jpg" }]);
  await settle();
  assert.equal(posts[0].body.text, "saved a.jpg");
  posts[0].reply("submitted");
  await first;
  await settle();
  assert.equal(posts[1].body.text, "follow-up");
  await stage.onclick();
  assert.equal(remote().text, "for the PTY");
  posts[1].reply("submitted");
  await second;
  assert.equal(stage.disabled, false);
  st.uploads.push({ owner: st.key, mode: "surface", promise: Promise.reject(new Error("offline")) });
  const failed = send();
  edit("newer");
  await failed;
  // The failed upload can finish before the previous draft clear returns.
  await settle();
  t.mock.timers.tick(600);
  await settle();
  assert.equal(remote().text, "newer");
  assert.equal(st.failedDrafts[0].text, "for the PTY");
  assert.equal(stage.disabled, false);
  const staged = stage.onclick();
  await settle();
  assert.deepEqual(posts.map(p => [p.body.text, p.body.enter]), [["saved a.jpg", true], ["follow-up", true], ["newer", false]]);
  posts[2].reply("staged");
  await staged;
});

test("mobile Stage blocks tap and Enter through clear and dispatch; uncertain text is recoverable without replay", async t => {
  const { st, edit, settle, posts, node, ta, stage, sendButton, remote } = await composerFixture(t, true);
  const staged = stage.onclick();
  edit("newer");
  assert.equal(sendButton.disabled, true);
  node(".surf-cmd").requestSubmit();
  await settle();
  ta.dispatchEvent(Object.assign(new Event("keydown"), { key: "Enter" }));
  assert.equal(ta.value, "newer");
  assert.deepEqual(posts.map(p => [p.body.text, p.body.enter]), [["saved", false]]);
  posts[0].reject(new TypeError("disconnected"));
  await staged;
  await st.draftSync.sync();
  await st.draftSync.sync(true);
  assert.equal(sendButton.disabled, false);
  assert.equal(remote().text, "newer");
  assert.equal(ta.value, "newer");
  assert.match(node(".surf-failed").innerHTML, /Delivery unconfirmed/);
  node("button").onclick();
  assert.equal(ta.value, "saved");
  node("button").onclick();
  assert.equal(ta.value, "newer");
  assert.equal(posts.length, 1);
});

test("Stage aborts on run replacement and releases Send after explicit rejection without losing later edits", async t => {
  const { st, session, edit, settle, posts, stage, sendButton, ta, send } = await composerFixture(t, false);
  const stale = stage.onclick();
  session.managed_run_id = "replacement";
  await stale;
  assert.equal(posts.length, 0);
  assert.equal(ta.value, "saved");
  session.managed_run_id = "run";
  await st.draftSync.sync();
  const rejected = stage.onclick();
  await settle();
  edit("later");
  posts[0].reply("rejected", 503);
  await rejected;
  assert.equal(sendButton.disabled, false);
  assert.equal(ta.value, "later");
  assert.deepEqual(st.failedDrafts, [{ text: "saved", attachments: [], uncertain: false }]);
  const explicit = send();
  assert.deepEqual(posts.map(p => [p.body.text, p.body.enter]), [["saved", false], ["later", true]]);
  posts[1].reply("submitted");
  await explicit;
});

test("same-run launch promotion keeps Stage exclusive and recovers uncertain input on the native Session", async t => {
  const { st, stage, sendButton, posts, settle, promote, edit, send, ta, node } = await composerFixture(t, false);
  const staged = stage.onclick();
  await settle();
  promote();
  assert.equal(st.key, "native");
  edit("newer");
  assert.equal(sendButton.disabled, true);
  await send();
  assert.equal(ta.value, "newer");
  assert.equal(posts.length, 1);
  posts[0].reply("unknown", 409, "delivery_unknown");
  await staged;
  await settle();
  assert.equal(sendButton.disabled, false);
  assert.equal(ta.value, "newer");
  assert.match(node(".surf-failed").innerHTML, /Delivery unconfirmed/);
  assert.deepEqual(st.failedDrafts, [{ text: "saved", attachments: [], uncertain: true }]);
  const explicit = send();
  assert.deepEqual(posts.map(p => [p.path, p.body.enter]), [
    ["/api/v1/sessions/stage-test/send", false], ["/api/v1/sessions/native/send", true],
  ]);
  posts[1].reply("submitted");
  await explicit;
});

test("promotion during the Stage clear keeps unsent text without dispatching to either name", async t => {
  const { stage, st, promote, edit, settle, posts, ta } = await composerFixture(t, true);
  const staged = stage.onclick();
  promote();
  edit("newer");
  await staged;
  await settle();
  assert.equal(st.key, "native");
  assert.equal(ta.value, "newer");
  assert.deepEqual(st.failedDrafts, [{ text: "saved", attachments: [], uncertain: false }]);
  assert.equal(posts.length, 0);
});

test("a promoted Stage does not block a sibling Session with the same native ID on another host", async t => {
  const { S } = await import("./ui/js/state.js");
  const { ensurePaneTurnState, sendPaneCommand } = await import("./ui/js/target.js");
  const { stage, settle, posts, promote, st } = await composerFixture(t, false);
  const staged = stage.onclick();
  await settle();
  promote();
  const sibling = { pane_id: "%2", session_id: "peer/native", kind: "agent",
    session: { host: "peer", id: "native", state: "live" } };
  S.target.layout.panes.push(sibling);
  const other = ensurePaneTurnState(sibling);
  other.inFlight = true;
  const sent = sendPaneCommand(sibling, "sibling");
  assert.equal(posts[1].path, "/api/v1/sessions/native/send?host=peer");
  posts[1].reply("submitted");
  await sent;
  posts[0].reject(new TypeError("disconnect"));
  await staged;
  assert.equal(st.failedDrafts[0].text, "saved");
  assert.equal(other.failedDrafts?.length || 0, 0);
});

test("a different run cannot inherit a launch Stage or its recovery", async t => {
  const { stage, st, promote, settle, posts, sendButton } = await composerFixture(t, false);
  const staged = stage.onclick();
  await settle();
  promote("other");
  assert.equal(st.key, "stage-test");
  assert.equal(sendButton.disabled, true);
  posts[0].reject(new TypeError("offline"));
  await staged;
  assert.equal(st.failedDrafts[0].text, "saved");
  assert.equal(st.key, "stage-test");
});

test("a pending Send blocks Stage across native promotion and retains its unconfirmed attachment", async t => {
  const { st, stage, posts, settle, promote, edit, send, ta } = await composerFixture(t, false);
  const file = { quoted: "a.jpg", blobURL: "blob:local" };
  st.attachments.push(file);
  edit("see a.jpg");
  const sending = send();
  await settle();
  promote();
  assert.equal(st.key, "native");
  edit("newer");
  await settle();
  await st.draftSync.sync();
  assert.equal(stage.disabled, true);
  await stage.onclick();
  posts[0].reply("staged", 409, "text_staged");
  await sending;
  assert.equal(stage.disabled, false);
  assert.equal(ta.value, "newer");
  assert.equal(posts.length, 1);
  assert.equal(st.failedDrafts[0].uncertain, true);
  assert.deepEqual(st.failedDrafts[0].attachments, [file]);
});

for (const [code, delivery] of [["delivery_unknown", "unknown"], ["text_staged", "staged"]]) {
  test(`ordinary Send keeps ${code} and its attachment for manual recovery without replay`, async t => {
    const { st, posts, edit, send, node, ta, settle } = await composerFixture(t, delivery === "staged");
    const revoked = t.mock.method(URL, "revokeObjectURL", () => {});
    const file = { quoted: "photo.jpg", blobURL: "blob:photo" };
    st.attachments.push(file);
    edit("message photo.jpg");
    const sending = send();
    if (delivery === "unknown") edit("next draft");
    posts[0].reply(delivery, 409, code);
    await sending;
    await settle();
    assert.equal(st.outbox.length, 0);
    assert.equal(ta.value, delivery === "unknown" ? "next draft" : "");
    assert.equal(revoked.mock.callCount(), 0);
    assert.match(node(".surf-failed").innerHTML, /Delivery unconfirmed/);
    node("button").onclick();
    assert.equal(ta.value, "message photo.jpg");
    assert.deepEqual(st.attachments, [file]);
    if (delivery === "unknown") assert.equal(st.failedDrafts[0].text, "next draft");
    await st.draftSync.sync(true);
    assert.equal(posts.length, 1);
  });
}

test("a confirmed transcript echo before uncertain Send completion needs no recovery copy", async t => {
  const { st, posts, send, session } = await composerFixture(t, false);
  const revoked = t.mock.method(URL, "revokeObjectURL", () => {});
  st.attachments.push({ blobURL: "blob:echo" });
  const sending = send();
  reconcileOutgoing(st.outbox, [{ role: "user", text: "saved", ts: new Date(st.outbox[0].through + 1).toISOString() }], null, session);
  posts[0].reply("unknown", 409, "delivery_unknown");
  await sending;
  assert.equal(st.outbox.length, 0);
  assert.equal(st.failedDrafts?.length || 0, 0);
  assert.equal(revoked.mock.callCount(), 1);
});

test("cookie UI pins live submit and interrupt to run_id, fails closed on stale/absent v1 capabilities/unknown enums, and keeps stopped resume separate", async () => {
  const writes = [];
  let reply;
  const client = createClient({ fetch: async (path, opts) => {
    assert.equal(opts.credentials, "same-origin");
    assert.equal(opts.headers?.Authorization, undefined);
    const body = JSON.parse(opts.body);
    writes.push([path, body]);
    return reply(body);
  } });
  const s = { id: "saved", host: "", state: "live", managed: true, managed_run_id: "gen-1" };
  const fullInfo = { id: "saved", key: "saved", host: "", state: "live", managed: true, run_id: "gen-1",
    lifecycle: "live", activity: "idle", capabilities: { send: true, interrupt: true, run_input: true, terminal: true, events: true, draft: true } };

  reply = ({ request_id }) => Response.json({ ok: true, request_id, delivery: "submitted" });
  const sub = await client.send(s, "run check", { inspection: fullInfo });
  assert.equal(sub.delivery, "submitted");
  assert.equal(writes[0][0], "/api/v1/sessions/saved/send");
  assert.deepEqual(writes[0][1], { text: "run check", enter: true, request_id: sub.request_id, run_id: "gen-1" });
  assert.equal("resume_if_stopped" in writes[0][1], false);

  reply = ({ request_id }) => Response.json({ ok: true, request_id, delivery: "interrupted" });
  const stop = await client.interrupt(s, { inspection: fullInfo });
  assert.equal(stop.delivery, "interrupted");
  assert.deepEqual(writes[1][1], { interrupt: true, request_id: stop.request_id, run_id: "gen-1" });
  assert.equal("text" in writes[1][1], false);
  assert.equal("resume_if_stopped" in writes[1][1], false);

  // Bad or unknown delivery receipts fail closed as delivery_unknown.
  for (const badReceipt of [
    { ok: false, request_id: "11111111111111111111111111111111", delivery: "submitted" },
    { ok: true, request_id: "22222222222222222222222222222222", delivery: "submitted" },
    { ok: true, request_id: "11111111111111111111111111111111", delivery: "future_enum" },
    { ok: true, request_id: "11111111111111111111111111111111", delivery: "staged" },
  ]) {
    reply = () => Response.json(badReceipt);
    await assert.rejects(client.send(s, "check", { inspection: fullInfo, requestID: "11111111111111111111111111111111" }),
      { code: "delivery_unknown", delivery: "unknown", requestID: "11111111111111111111111111111111" });
  }

  // Absent v1 capabilities, missing run_input, unknown enums, and stale run fail closed before POST.
  const before = writes.length;
  for (const badInfo of [
    { ...fullInfo, capabilities: {} },
    { ...fullInfo, capabilities: { send: true } },
    { ...fullInfo, capabilities: { interrupt: true } },
    { ...fullInfo, capabilities: { run_input: true } },
    { ...fullInfo, managed: false },
    { ...fullInfo, run_id: "" },
    { ...fullInfo, run_id: "gen-2" },
    { ...fullInfo, state: "migrating" },
    { ...fullInfo, lifecycle: "unknown_v2" },
    { ...fullInfo, activity: "paused" },
  ]) {
    await assert.rejects(client.send(s, "no", { inspection: badInfo }), { code: "input_unavailable", delivery: "rejected" });
    await assert.rejects(client.interrupt(s, { inspection: badInfo }), { code: "input_unavailable", delivery: "rejected" });
  }
  assert.equal(sessionAllows(s, "terminal", { ...fullInfo, capabilities: { send: true } }), false);
  assert.equal(sessionAllows(s, "events", { ...fullInfo, capabilities: { send: true } }), false);
  assert.equal(sessionAllows(s, "draft", { ...fullInfo, capabilities: { send: true } }), false);
  assert.equal(sessionAllows({ id: "saved", state: "migrating" }, "send"), false);
  assert.equal(writes.length, before);

  // Explicit stopped resume stays separate (never pinned) and interrupt rejects stopped sessions.
  const stopped = { id: "saved", host: "", state: "stopped", managed: false };
  await assert.rejects(client.interrupt(stopped), { code: "input_unavailable", delivery: "rejected" });
  reply = ({ request_id }) => Response.json({ ok: true, request_id, delivery: "submitted" });
  await client.send(stopped, "resume me");
  assert.equal(writes.at(-1)[1].resume_if_stopped, true);
  assert.equal("run_id" in writes.at(-1)[1], false);
});

test("cookie UI requires affirmative correlated receipts across all writes and rejects missing inspection on live local managed runs", async t => {
  const { S, allows, clearSendReceipts, interruptSession, sendSessionText } = await import("./ui/js/state.js");
  const prior = { ...S };
  t.after(() => { clearSendReceipts(); Object.assign(S, prior); });
  const reqID = "ef78d53a-e18a-4458-a777-a9111f4fd863";
  let reply, posts = 0;
  const client = createClient({ fetch: async (_path, opts) => {
    if (opts.method === "POST") posts++;
    return reply(opts);
  } });

  // Missing inspection on live local managed runs never falls back to unpinned.
  for (const managed of [
    { id: "saved", host: "", state: "live", managed: true, managed_run_id: "gen-1" },
    { id: "saved", host: "", state: "live", managed: true },
    { id: "saved", host: "", state: "live", managed_run_id: "gen-1" },
  ]) {
    await assert.rejects(client.send(managed, "no"), { code: "input_unavailable", delivery: "rejected" });
    await assert.rejects(client.interrupt(managed), { code: "input_unavailable", delivery: "rejected" });
  }
  assert.equal(posts, 0);

  // Every cookie write (stage, remote peer send/interrupt, stopped resume, respond)
  // treats legacy 204, {}, missing/mismatched request_id, malformed JSON and network loss as unknown.
  const remote = { id: "saved", host: "peer", state: "live", managed: true, managed_run_id: "gen-1" };
  const prompt = { kind: "permission", id: "p1", challenge: "c1", choices: ["once", "reject"] };
  const remoteInfo = { ...remote, key: "peer/saved", run_id: "gen-1", prompt,
    capabilities: { send: true, interrupt: true, stage: true, respond: true } };
  const stopped = { id: "saved", host: "", state: "stopped" };

  for (const [fn, code, httpStatus] of [
    [() => new Response(null, { status: 204 }), "delivery_unknown", undefined],
    [() => Response.json({}), "delivery_unknown", undefined],
    [() => Response.json({ ok: true, delivery: "submitted" }), "delivery_unknown", undefined],
    [() => Response.json({ ok: true, request_id: "00000000-0000-0000-0000-000000000001", delivery: "submitted" }), "delivery_unknown", undefined],
    [() => new Response("not-json", { status: 200 }), "invalid_response", 200],
    [() => { throw new TypeError("network down"); }, undefined, undefined],
  ]) {
    reply = fn;
    for (const run of [
      () => client.send(remote, "hi", { requestID: reqID, inspection: remoteInfo }),
      () => client.interrupt(remote, { requestID: reqID, inspection: remoteInfo }),
      () => client.send(stopped, "resume", { requestID: reqID }),
      () => client.stage(remote, "draft", remoteInfo, { requestID: reqID }),
    ]) {
      await assert.rejects(run(), err => {
        assert.equal(err.delivery, "unknown");
        assert.equal(err.requestID, reqID);
        if (code) assert.equal(err.code, code);
        if (httpStatus) assert.equal(err.httpStatus, httpStatus);
        return true;
      });
    }
  }
  for (const badRespond of [
    () => new Response(null, { status: 204 }),
    () => Response.json({}),
    () => Response.json({ ok: true, run_id: "gen-1", prompt_id: "p1", choice: "reject" }),
    () => new Response("not-json", { status: 200 }),
  ]) {
    reply = badRespond;
    await assert.rejects(client.respond(remote, remoteInfo, "once"), err =>
      err.code === "delivery_unknown" || err.code === "invalid_response");
  }

  // sendSessionText / interruptSession never fall back to unpinned on missing or 404 inspection,
  // and preserve request identity without re-dispatch on malformed/legacy 204 or 200 responses.
  const localManaged = { id: "saved", host: "", state: "live", managed: true, managed_run_id: "gen-1" };
  let fetchPosts = 0;
  let inspectStatus = 404;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    if (path.endsWith("/inspect")) {
      if (inspectStatus === "network") throw new TypeError("offline");
      return new Response(null, { status: inspectStatus });
    }
    fetchPosts++;
    if (opts.body && JSON.parse(opts.body).text === "legacy-204") return new Response(null, { status: 204 });
    if (opts.body && JSON.parse(opts.body).text === "malformed-200") return new Response("not-json", { status: 200 });
    return Response.json({ ok: true, request_id: JSON.parse(opts.body).request_id, delivery: "submitted" });
  });
  S.readOnly = false;
  S.target = null;
  await assert.rejects(sendSessionText(localManaged, "no-inspect"), { code: "input_unavailable", delivery: "rejected" });
  await assert.rejects(interruptSession(localManaged), { code: "input_unavailable", delivery: "rejected" });
  for (inspectStatus of [404, 500, "network"]) {
    await assert.rejects(sendSessionText(localManaged, "no-fallback", null, "", { fetchIfMissing: true }),
      { code: "input_unavailable", delivery: "rejected" });
    await assert.rejects(interruptSession(localManaged, { fetchIfMissing: true }),
      { code: "input_unavailable", delivery: "rejected" });
  }
  S.target = { inspection: { key: "saved", run: "gen-1", epoch: S.authEpoch, unsupported: true, stale: false } };
  assert.equal(allows(localManaged, "send"), false);
  assert.equal(allows(localManaged, "interrupt"), false);
  await assert.rejects(sendSessionText(localManaged, "no-404-fallback"), { code: "input_unavailable", delivery: "rejected" });
  await assert.rejects(interruptSession(localManaged), { code: "input_unavailable", delivery: "rejected" });
  assert.equal(fetchPosts, 0);

  // Legacy 204 and malformed 200 on an unmanaged Session become uncertain, preserve identity and do not re-dispatch.
  S.target = null;
  const unmanaged = { id: "plain", host: "", state: "live" };
  const box = [];
  for (const [text, expectedCode] of [["legacy-204", "delivery_unknown"], ["malformed-200", "invalid_response"]]) {
    const before = fetchPosts;
    const item = beginOutgoing(box, text, [user("prev", 1)]);
    let err1;
    await assert.rejects(sendSessionText(unmanaged, text, item), err => {
      err1 = err;
      return err.code === expectedCode && err.delivery === "unknown" && !!err.requestID;
    });
    finishOutgoing(box, item, true);
    assert.equal(fetchPosts, before + 1);
    await assert.rejects(sendSessionText(unmanaged, text), err =>
      err.code === expectedCode && err.delivery === "unknown" && err.requestID === err1.requestID);
    assert.equal(fetchPosts, before + 1);
    reconcileOutgoing(box, [user("prev", 1), user(text, 2)], null, unmanaged);
  }
});

test("delivery_unknown and text_staged preserve request identity until reconciliation without re-dispatch; stale run fails closed", async t => {
  const { S, allows, clearSendReceipts, interruptSession, isFocusedInspectionStale, sendSessionText } = await import("./ui/js/state.js");
  const prior = { ...S };
  t.after(() => { clearSendReceipts(); Object.assign(S, prior); });
  const s = { id: "saved", host: "", state: "live", managed: true, managed_run_id: "gen-1" };
  const info = { id: "saved", key: "saved", host: "", state: "live", managed: true, run_id: "gen-1",
    capabilities: { send: true, interrupt: true, run_input: true } };
  S.readOnly = false;
  S.target = { inspection: { key: "saved", run: "gen-1", epoch: S.authEpoch, info, stale: false } };

  const posts = [];
  let mode = "delivery_unknown";
  t.mock.method(globalThis, "fetch", async (_path, opts) => {
    const body = JSON.parse(opts.body);
    posts.push(body);
    if (mode === "delivery_unknown") return Response.json({ code: "delivery_unknown", delivery: "unknown", request_id: body.request_id }, { status: 409 });
    if (mode === "text_staged") return Response.json({ code: "text_staged", delivery: "staged", request_id: body.request_id }, { status: 409 });
    if (mode === "run_changed") return Response.json({ code: "run_changed", delivery: "rejected", request_id: body.request_id }, { status: 409 });
    return Response.json({ ok: true, request_id: body.request_id, delivery: body.interrupt ? "interrupted" : "submitted" });
  });

  // 1. delivery_unknown: preserves request_id until reconciliation; retry before reconciliation does NOT re-dispatch.
  const box = [];
  const item1 = beginOutgoing(box, "deploy", [user("prev", 1)]);
  let firstErr;
  await assert.rejects(sendSessionText(s, "deploy", item1), err => { firstErr = err; return err.code === "delivery_unknown" && err.delivery === "unknown"; });
  finishOutgoing(box, item1, true);
  assert.equal(posts.length, 1);
  assert.equal(posts[0].run_id, "gen-1");
  await assert.rejects(sendSessionText(s, "deploy"), err =>
    err.code === "delivery_unknown" && err.delivery === "unknown" && err.requestID === firstErr.requestID);
  assert.equal(posts.length, 1);

  // Reconciling transcript echo releases the blocked identity so a new repeat gets a fresh request_id.
  reconcileOutgoing(box, [user("prev", 1), user("deploy", 2)], null, s);
  mode = "ok";
  const receipt = await sendSessionText(s, "deploy", beginOutgoing(box, "deploy", [user("prev", 1), user("deploy", 2)]));
  assert.equal(posts.length, 2);
  assert.notEqual(posts[1].request_id, firstErr.requestID);
  assert.equal(receipt.delivery, "submitted");

  // 2. text_staged: preserves request_id without re-dispatch until reconciliation.
  mode = "text_staged";
  const item2 = beginOutgoing(box, "staged msg", [user("deploy", 2)]);
  let stagedErr;
  await assert.rejects(sendSessionText(s, "staged msg", item2), err => { stagedErr = err; return err.code === "text_staged" && err.delivery === "staged"; });
  finishOutgoing(box, item2, true);
  assert.equal(posts.length, 3);
  await assert.rejects(sendSessionText(s, "staged msg"), err =>
    err.code === "text_staged" && err.delivery === "staged" && err.requestID === stagedErr.requestID);
  assert.equal(posts.length, 3);
  reconcileOutgoing(box, [user("deploy", 2), user("staged msg", 3)], null, s);

  // 3. 409 run_changed marks focused inspection stale and blocks further send/interrupt without unpinned fallback.
  mode = "run_changed";
  await assert.rejects(sendSessionText(s, "stale check"), { code: "run_changed", delivery: "rejected", httpStatus: 409 });
  assert.equal(posts.length, 4);
  assert.equal(isFocusedInspectionStale(s), true);
  assert.equal(allows(s, "send"), false);
  assert.equal(allows(s, "interrupt"), false);
  await assert.rejects(sendSessionText(s, "no fallback"), { code: "run_changed", delivery: "rejected" });
  await assert.rejects(interruptSession(s), { code: "run_changed", delivery: "rejected" });
  assert.equal(posts.length, 4);
});

test("desktop and phone retry failed and not-ready managed inspections in place without submitting drafts", async t => {
  const { S, MOBILE_MQ, allows, clearSendReceipts, sendSessionText } = await import("./ui/js/state.js");
  const { createTargetState, ensurePaneTurnState, renderTargetBar } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { clearSendReceipts(); Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const banner = {}, retry = {}, message = { classList: { toggle() {} } };
  const elements = { "workspace-connection": banner, "workspace-error": message, "workspace-retry": retry,
    "term-bar-left": { querySelectorAll: () => [] } };
  t.mock.method(document, "getElementById", id => elements[id]);
  const s = { id: "saved", key: "saved", state: "live", harness: "omp", managed: true, managed_run_id: "A" };
  const pane = { pane_id: "%1", kind: "agent", session_id: s.id, session: s };
  const info = { id: s.id, key: s.id, host: "", state: "live", managed: true, run_id: "A" };
  const writes = [];
  let reads;
  t.mock.method(globalThis, "fetch", async (path, opts) => {
    if (path.endsWith("/inspect")) {
      if (++reads === 1) return new Response(null, { status: 503 });
      const ready = reads >= 3;
      return Response.json({ ...info, capabilities: { run_input: ready, send: ready, interrupt: ready } });
    }
    const body = JSON.parse(opts.body);
    writes.push(body);
    return Response.json({ ok: true, delivery: "submitted", request_id: body.request_id });
  });
  for (const phone of [false, true]) {
    MOBILE_MQ.matches = phone;
    const T = createTargetState({ live: true, managed: true, panes: [pane] });
    Object.assign(S, { conn: "live", readOnly: false, target: T, snap: { sessions: [s] } });
    const st = ensurePaneTurnState(pane);
    st.draft = "unsent";
    reads = 0;
    renderTargetBar();
    assert.equal(allows(s, "send"), false);
    await assert.rejects(T.inspection.pending, { httpStatus: 503 });
    for (const reason of [/verify Session input/, /isn’t ready/]) {
      assert.equal(banner.hidden, false);
      assert.match(message.textContent, reason);
      assert.equal(allows(s, "send"), false);
      assert.equal(allows(s, "interrupt"), false);
      const click = retry.onclick;
      click();
      click();
      assert.equal(allows(s, "send"), false);
      await T.inspection.pending;
      assert.equal(ensurePaneTurnState(pane), st);
      assert.equal(st.draft, "unsent");
    }
    assert.equal(reads, 3);
    assert.equal(banner.hidden, true);
    assert.equal(allows(s, "send"), true);
    assert.equal(allows(s, "interrupt"), true);
    assert.deepEqual(writes, []);
    await sendSessionText(s, st.draft);
    assert.deepEqual(writes.splice(0).map(b => [b.text, b.run_id]), [["unsent", "A"]]);
  }
});

test("a late managed inspection cannot enable a replacement or release an old pending send", async t => {
  const { S, MOBILE_MQ, allows, ax, clearSendReceipts, sendSessionText } = await import("./ui/js/state.js");
  const { createTargetState, renderTargetBar } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { clearSendReceipts(); Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  MOBILE_MQ.matches = true;
  const row = { id: "saved", state: "live", managed: true, managed_run_id: "A" };
  const pane = { pane_id: "%1", kind: "agent", session_id: row.id, session: row };
  const T = createTargetState({ live: true, managed: true, panes: [pane] });
  Object.assign(S, { readOnly: false, target: T, snap: { sessions: [row] } });
  const first = Promise.withResolvers(), second = Promise.withResolvers();
  const info = { id: row.id, key: row.id, host: "", state: "live", managed: true,
    capabilities: { run_input: true, send: true, interrupt: true } };
  t.mock.method(ax, "inspect", s => s.managed_run_id === "A" ? first.promise : second.promise);
  const submit = t.mock.method(ax, "send", () => assert.fail("old message was dispatched"));
  renderTargetBar();
  const pending = sendSessionText(row, "old");
  const next = { ...row, managed_run_id: "B" };
  S.snap.sessions = [next];
  renderTargetBar();
  first.resolve({ ...info, run_id: "A" });
  await assert.rejects(pending, { code: "run_changed" });
  assert.equal(allows(next, "send"), false);
  second.resolve({ ...info, run_id: "B" });
  await second.promise;
  assert.equal(allows(next, "send"), true);
  assert.equal(submit.mock.callCount(), 0);
});

test("sendPaneCommand serializes rapid submits in order and aborts queued sends after stale run or uncertain delivery", async t => {
  const { S, clearSendReceipts } = await import("./ui/js/state.js");
  const { createTargetState, ensurePaneTurnState, sendPaneCommand } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => { clearSendReceipts(); Object.assign(S, prior); });
  const s = { id: "saved", key: "saved", host: "", state: "live", managed: true, managed_run_id: "gen-1" };
  const info = { id: "saved", key: "saved", host: "", state: "live", managed: true, run_id: "gen-1",
    capabilities: { send: true, interrupt: true, run_input: true } };
  const pane = { pane_id: "%1", kind: "agent", session_id: "saved", session: s, active: true };
  const layout = { live: true, managed: true, active_pane_id: "%1", panes: [pane] };
  const T = createTargetState(layout);
  T.inspection = { key: "saved", run: "gen-1", pid: "%1", epoch: S.authEpoch, info, stale: false };
  Object.assign(S, { readOnly: false, snap: { sessions: [s] }, target: T });
  const st = ensurePaneTurnState(pane);
  st.loaded = true;
  st.turns = [];

  const sent = [];
  let releaseFirst;
  t.mock.method(globalThis, "fetch", (path, opts) => {
    if (!path.endsWith("/send")) return Promise.resolve(Response.json({ id: "saved", turns: [] }));
    const body = JSON.parse(opts.body);
    sent.push(body);
    if (body.text === "first") {
      return new Promise(resolve => {
        releaseFirst = () => resolve(Response.json({ ok: true, request_id: body.request_id, delivery: "submitted" }));
      });
    }
    if (body.text === "third") {
      return new Promise(resolve => {
        releaseFirst = () => resolve(Response.json({ code: "run_changed", delivery: "rejected", request_id: body.request_id }, { status: 409 }));
      });
    }
    if (body.text === "fifth") {
      return new Promise(resolve => {
        releaseFirst = () => resolve(Response.json({ code: "delivery_unknown", delivery: "unknown", request_id: body.request_id }, { status: 409 }));
      });
    }
    return Promise.resolve(Response.json({ ok: true, request_id: body.request_id, delivery: "submitted" }));
  });

  // Back-to-back sends stay strictly ordered.
  const p1 = sendPaneCommand(pane, "first");
  const p2 = sendPaneCommand(pane, "second");
  assert.deepEqual(sent.map(b => b.text), ["first"]);
  releaseFirst();
  await Promise.all([p1, p2]);
  assert.deepEqual(sent.map(b => b.text), ["first", "second"]);
  assert.ok(sent.every(b => b.run_id === "gen-1"));

  // Stale run on an earlier send aborts queued follow-ups before dispatch.
  const p3 = sendPaneCommand(pane, "third");
  const p4 = sendPaneCommand(pane, "fourth");
  assert.deepEqual(sent.map(b => b.text), ["first", "second", "third"]);
  releaseFirst();
  await Promise.all([p3, p4]);
  assert.deepEqual(sent.map(b => b.text), ["first", "second", "third"]);
  assert.equal(T.inspection.stale, true);

  // Uncertain delivery on an earlier send aborts queued follow-ups before dispatch.
  s.managed_run_id = "gen-2";
  const info2 = { ...info, run_id: "gen-2" };
  T.inspection = { key: "saved", run: "gen-2", pid: "%1", epoch: S.authEpoch, info: info2, stale: false };
  st.draft = "";
  st.failedDrafts = [];
  const p5 = sendPaneCommand(pane, "fifth");
  const p6 = sendPaneCommand(pane, "sixth");
  releaseFirst();
  await Promise.all([p5, p6]);
  assert.deepEqual(sent.map(b => b.text), ["first", "second", "third", "fifth"]);
  assert.equal(st.draft, "sixth");
});

test("State selector shows hidden worker count and explicit unambiguous ID/prefix>=8 reveals hidden workers without bypassing host, location or permissions", async t => {
  const { S, MOBILE_MQ, allows } = await import("./ui/js/state.js");
  const { recomputeRows, renderMobileFilterBar, renderSessionsToolbar } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });
  const locA = { key: "locA", parent_key: "pA", session_id: "$1", window_id: "@1", live: true };
  const locB = { key: "locB", parent_key: "pB", session_id: "$2", window_id: "@2", live: true };
  const top = { id: "top-00001111", host: "mac", state: "live", location_key: locA.key };
  const w1 = { id: "wrk12345aaaa", host: "mac", state: "live", location_key: locA.key, labels: ["ax.parent=top"], observed_only: true };
  const w2 = { id: "wrk12345bbbb", host: "mac", state: "live", location_key: locA.key, labels: ["ax.parent=top"] };
  const wUnique = { id: "uniq98765432", host: "mac", state: "live", location_key: locA.key, labels: ["ax.parent=top"] };
  const wLocB = { id: "otherloc9999", host: "mac", state: "live", location_key: locB.key, labels: ["ax.parent=top"] };
  const wOtherHost = { id: "peer99990001", host: "linux", state: "live", location_key: locA.key, labels: ["ax.parent=top"] };
  const wDupA = { id: "sharedworker1", host: "mac", state: "live", location_key: locA.key, labels: ["ax.parent=top"] };
  const wDupB = { id: "sharedworker1", host: "linux", state: "live", location_key: locA.key, labels: ["ax.parent=top"] };
  const wArch = { id: "archwrk12345", host: "mac", state: "stopped", archived: true, location_key: locA.key, labels: ["ax.parent=top"] };
  const sessions = [top, w1, w2, wUnique, wLocB, wOtherHost, wDupA, wDupB, wArch];

  const els = { "sessions-toolbar": { querySelector: () => null }, "mobile-filter-bar": {}, "mobile-filter-pills": {},
    "mobile-state-count": {}, "mobile-state": { options: [], add(o) { this.options.push(o); } }, "mobile-state-value": {},
    "mobile-group": { options: [], add(o) { this.options.push(o); } }, "mobile-group-value": {},
    "mobile-sort": { options: [], add(o) { this.options.push(o); } }, "mobile-sort-value": {} };
  t.mock.method(document, "getElementById", id => els[id]);
  globalThis.Option = class { constructor(text, value) { this.text = text; this.value = value; } };
  t.after(() => { delete globalThis.Option; });

  Object.assign(S, { snap: { sessions, locations: [locA, locB] }, groupBy: "none", stateFilter: "All",
    locSelectedKey: "__all__", hostFilter: "", muxFilter: "", query: "", committedMode: "", mode: "normal",
    locQuery: "", hideNonAgentPanes: false, archiveLoaded: true, marks: new Set(), visual: null, readOnly: false });

  MOBILE_MQ.matches = false;
  recomputeRows();
  assert.equal(S.hiddenWorkerCount, 7);
  renderSessionsToolbar();
  assert.match(els["sessions-toolbar"].innerHTML, /Top-level \(1\)/);
  assert.match(els["sessions-toolbar"].innerHTML, /Live top-level \(1\)/);
  assert.match(els["sessions-toolbar"].innerHTML, /All \+ subagents \(8\)/);
  assert.match(els["sessions-toolbar"].innerHTML, /Live \+ subagents \(8\)/);
  assert.match(els["sessions-toolbar"].innerHTML, /\+7 subagents hidden/);

  MOBILE_MQ.matches = true;
  S.stateFilter = "Live";
  recomputeRows();
  renderMobileFilterBar();
  assert.equal(els["mobile-state-value"].textContent, "Live top-level");
  assert.match(els["mobile-filter-pills"].innerHTML, /\+7 subagents hidden/);

  // Explicit exact ID and unambiguous >=8 prefix reveal hidden worker without changing S.stateFilter.
  MOBILE_MQ.matches = false;
  S.stateFilter = "All";
  S.committedMode = "filter";
  S.query = "uniq9876"; // length 8 prefix -> unambiguous
  recomputeRows();
  assert.equal(S.stateFilter, "All");
  assert.deepEqual(S.rows.map(r => r.s.id), ["uniq98765432"]);
  assert.equal(S.hiddenWorkerCount, 0);

  // Prefix < 8 and non-prefix substrings >= 8 do NOT reveal.
  S.query = "uniq987"; // length 7
  recomputeRows();
  assert.deepEqual(S.rows, []);
  assert.equal(S.hiddenWorkerCount, 1);
  S.query = "98765432"; // length 8 suffix, not a prefix
  recomputeRows();
  assert.deepEqual(S.rows, []);
  assert.equal(S.hiddenWorkerCount, 1);

  // Ambiguous >=8 prefix reveals neither worker.
  S.query = "wrk12345";
  recomputeRows();
  assert.deepEqual(S.rows, []);
  assert.equal(S.hiddenWorkerCount, 2);

  // Ambiguous unqualified exact ID across 2 hosts reveals neither; host-qualified reveals only that host's worker.
  S.query = "sharedworker1";
  recomputeRows();
  assert.deepEqual(S.rows, []);
  S.query = "mac/sharedworker1";
  recomputeRows();
  assert.deepEqual(S.rows.map(r => `${r.s.host}/${r.s.id}`), ["mac/sharedworker1"]);

  // Column filter does NOT reveal hidden worker.
  S.committedMode = "filter_col";
  S.filterColKey = "id";
  S.query = "uniq98765432";
  recomputeRows();
  assert.deepEqual(S.rows, []);

  // Host filter and Location filter are NEVER bypassed; Archived workers are never revealed in active State.
  S.committedMode = "filter";
  S.hostFilter = "mac";
  S.query = "peer99990001";
  recomputeRows();
  assert.deepEqual(S.rows, []);
  S.query = "linux/peer99990001";
  recomputeRows();
  assert.deepEqual(S.rows, []);

  S.hostFilter = "";
  S.locSelectedKey = "loc:locA";
  S.query = "otherloc9999";
  recomputeRows();
  assert.deepEqual(S.rows, []);

  S.locSelectedKey = "__all__";
  S.query = "archwrk12345";
  recomputeRows();
  assert.deepEqual(S.rows, []);

  // Permissions (observed_only / readOnly) are never bypassed when revealed.
  S.query = "wrk12345aaaa";
  recomputeRows();
  assert.deepEqual(S.rows.map(r => r.s.id), ["wrk12345aaaa"]);
  assert.equal(allows(S.rows[0].s, "send"), false);
  S.readOnly = true;
  S.query = "uniq98765432";
  recomputeRows();
  assert.deepEqual(S.rows.map(r => r.s.id), ["uniq98765432"]);
  assert.equal(allows(S.rows[0].s, "send"), false);
});

test("targetPaneActions unifies desktop and mobile Target action decisions consistently", async t => {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, targetPaneActions } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const sess = { id: "saved", key: "saved", host: "", state: "live", activity: "working", managed: true, managed_run_id: "r1" };
  const p1 = { pane_id: "%1", kind: "agent", session_id: "saved", session: sess, active: true };
  const p2 = { pane_id: "%2", kind: "shell", cmd: "zsh" };
  const layout = { live: true, controllable: true, mux: "tmux", active_pane_id: "%1", panes: [p1, p2] };
  const T = createTargetState(layout);
  T.inspection = { key: "saved", run: "r1", pid: "%1", epoch: S.authEpoch, stale: false,
    info: { id: "saved", key: "saved", host: "", state: "live", managed: true, run_id: "r1",
      capabilities: { send: true, interrupt: true, run_input: true, terminal: true } } };
  Object.assign(S, { readOnly: false, snap: { sessions: [sess], mux_active: true }, target: T });

  const acts = targetPaneActions(T, p1);
  assert.equal(acts.canSend, true);
  assert.equal(acts.canStop, true);
  assert.equal(acts.canFork, true);
  assert.equal(acts.canYolo, true);
  assert.equal(acts.canSurfaceTools, true);
  assert.equal(acts.canFocusHost, false);
  assert.equal(acts.canSplit, false);
  assert.equal(acts.canZoom, false);
  assert.equal(acts.canCycleLayout, false);
  assert.equal(acts.canClosePane, false);

  // Stale inspection fails closed on send/stop/yolo/kill/close while keeping read-only surface tools.
  T.inspection.stale = true;
  const stale = targetPaneActions(T, p1);
  assert.equal(stale.canSend, false);
  assert.equal(stale.canStop, false);
  assert.equal(stale.canYolo, false);
  assert.equal(stale.canKill, false);
  assert.equal(stale.canClosePane, false);
  assert.equal(stale.canSurfaceTools, true);

  // Read-only disables mutations across both desktop and mobile decisions.
  T.inspection.stale = false;
  S.readOnly = true;
  const ro = targetPaneActions(T, p1);
  assert.equal(ro.canFork, false);
  assert.equal(ro.canSplit, false);
  assert.equal(ro.canZoom, false);
  assert.equal(ro.canStop, false);
  assert.equal(ro.canSurfaceTools, true);
});

test("reference watcher shows changed trace, tool and status without duplicating unchanged turns or status lines", async () => {
  const { registerHooks } = await import("node:module");
  const sdkURL = new URL("./ui/js/sdk.js", import.meta.url).href;
  const hooks = registerHooks({
    resolve(specifier, context, next) {
      if (specifier === "@agentswitch/sdk") return { url: sdkURL, shortCircuit: true };
      return next(specifier, context);
    },
  });
  let mod;
  try {
    mod = await import("../../examples/session-watch.mjs");
  } finally {
    hooks.deregister();
  }
  const lines = [], diags = [];
  const watcher = mod.createWatcher({ limit: 3, log: l => lines.push(l), diag: d => diags.push(d) });

  const u1 = { Role: "user", Time: "2026-12-23T00:00:01Z", Text: "run checks" };
  const t1Running = { Role: "trace", Time: "2026-12-23T00:00:02Z", Text: "", trace: [{ kind: "tool", name: "Bash", status: "running", summary: "go test" }] };
  const t1Done = { Role: "trace", Time: "2026-12-23T00:00:02Z", Text: "", trace: [{ kind: "tool", name: "Bash", status: "done", summary: "go test" }] };
  const a1Working = { Role: "assistant", Time: "2026-12-23T00:00:03Z", Text: "Checking", status: "working", tool: "Read" };
  const a1Done = { Role: "assistant", Time: "2026-12-23T00:00:03Z", Text: "Checking", status: "done", tool: "Read" };
  const u2 = { Role: "user", Time: "2026-12-23T00:00:04Z", Text: "thanks" };

  // Initial snapshot.
  watcher.show([u1, t1Running]);
  assert.deepEqual(lines, ["user: run checks", "trace: Bash[running] go test"]);
  assert.deepEqual(diags, []);

  // Identical repeat emits zero duplicates.
  watcher.show([u1, t1Running]);
  assert.equal(lines.length, 2);

  // Trace status changes in place while Role/Time/Text are unchanged -> emits ONLY updated trace, no duplicate u1, no window replacement.
  watcher.show([u1, t1Done]);
  assert.deepEqual(lines, ["user: run checks", "trace: Bash[running] go test", "trace: Bash[done] go test"]);
  assert.deepEqual(diags, []);

  // Assistant turn appended, then status changes while Role/Time/Text unchanged -> emits updated line without duplicating earlier turns.
  watcher.show([u1, t1Done, a1Working]);
  assert.equal(lines.at(-1), "assistant: [working] Read Checking");
  assert.equal(lines.length, 4);
  watcher.show([u1, t1Done, a1Done]);
  assert.equal(lines.at(-1), "assistant: [done] Read Checking");
  assert.equal(lines.length, 5);
  assert.deepEqual(diags, []);

  // Window slides by 1 (limit 3) and appends u2 without reprinting unchanged t1Done/a1Done.
  watcher.show([u1, t1Done, a1Done, u2]);
  assert.equal(lines.at(-1), "user: thanks");
  assert.equal(lines.length, 6);
  assert.deepEqual(diags, []);

  // Live/status events deduplicate identical consecutive frames and ignore unknown phase enums.
  assert.equal(watcher.showStatus("status", { phase: "tool", tool: "Bash" }), true);
  assert.equal(watcher.showStatus("status", { phase: "tool", tool: "Bash" }), false);
  assert.equal(watcher.showStatus("status", { phase: "unknown_v2", tool: "Bash" }), false);
  assert.equal(watcher.showStatus("live", { phase: "tool", tool: "Edit", summary: "app.css" }), true);
  assert.deepEqual(diags, ["status: tool Bash", "live: tool Edit app.css"]);
});

test("clampTerminalSize aligns Web PTY zoom bounds with server [20..400]x[5..200]", async () => {
  const { clampTerminalSize } = await import("./ui/js/target.js");
  assert.equal(clampTerminalSize(null), null);
  assert.equal(clampTerminalSize({ cols: 0, rows: 24 }), null);
  assert.equal(clampTerminalSize({ cols: 80, rows: 0 }), null);
  assert.deepEqual(clampTerminalSize({ cols: 12, rows: 3 }), { cols: 20, rows: 5 });
  assert.deepEqual(clampTerminalSize({ cols: 480, rows: 260 }), { cols: 400, rows: 200 });
  assert.deepEqual(clampTerminalSize({ cols: 119.8, rows: 35.9 }), { cols: 119, rows: 35 });
});

test("detached tmux pane_size stale echoes do not amplify ws.resize or thrash xterm", async () => {
  const { applyTerminalSizeMessage, planResizableSync } = await import("./ui/js/target.js");
  const state = {
    serverCols: 120,
    serverRows: 36,
    lastCols: 120,
    lastRows: 36,
    serverResizable: false,
    resizeSeq: 0,
    pendingResize: null,
    inFlightSizes: new Set(),
  };

  // Initial meta enables detached tmux resizing at 120x36.
  assert.equal(applyTerminalSizeMessage(state, { type: "meta", cols: 120, rows: 36, resizable: true }), true);
  let plan = planResizableSync(state, { cols: 120, rows: 36 }, true);
  assert.equal(plan.send, null);
  assert.equal(plan.shouldResizeXterm, true);
  assert.equal(plan.targetCols, 120);

  // Rapid browser zoom burst: 120x36 -> 105x32 -> 92x28 -> 80x24.
  const sent = [];
  for (const prop of [{ cols: 105, rows: 32 }, { cols: 92, rows: 28 }, { cols: 80, rows: 24 }]) {
    plan = planResizableSync(state, prop, true);
    assert.ok(plan.send);
    sent.push(plan.send);
    assert.equal(plan.shouldResizeXterm, false);
  }
  assert.deepEqual(sent, [
    { cols: 105, rows: 32, seq: 1 },
    { cols: 92, rows: 28, seq: 2 },
    { cols: 80, rows: 24, seq: 3 },
  ]);

  // Stale unsequenced %layout-change echo (105x32), stale initial echo (120x36),
  // and stale sequenced reply (seq=1) must NOT overwrite lastCols, re-send ws.resize,
  // or snap xterm to stale intermediate dimensions.
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 105, rows: 32, resizable: true }), false);
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 120, rows: 36, resizable: true }), false);
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 105, rows: 32, resizable: true, seq: 1 }), false);
  plan = planResizableSync(state, { cols: 80, rows: 24 }, true);
  assert.equal(plan.send, null);
  assert.equal(plan.shouldResizeXterm, false);

  // Final settled reply (80x24, seq=3) clears pending and resizes xterm once without re-sending.
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 80, rows: 24, resizable: true, seq: 3 }), true);
  plan = planResizableSync(state, { cols: 80, rows: 24 }, true);
  assert.equal(plan.send, null);
  assert.equal(plan.shouldResizeXterm, true);
  assert.equal(plan.targetCols, 80);
  assert.equal(plan.targetRows, 24);

  // Server-clamped reply (requested 90x28 seq=4, server settled at 90x27 seq=4)
  // snaps xterm to 90x27 without ping-pong re-sending 90x28.
  plan = planResizableSync(state, { cols: 90, rows: 28 }, true);
  assert.deepEqual(plan.send, { cols: 90, rows: 28, seq: 4 });
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 90, rows: 27, resizable: true, seq: 4 }), true);
  plan = planResizableSync(state, { cols: 90, rows: 28 }, true);
  assert.equal(plan.send, null);
  assert.equal(plan.shouldResizeXterm, true);
  assert.equal(plan.targetCols, 90);
  assert.equal(plan.targetRows, 27);

  // Interactive tmux client attaching mid-resize (resizable: false) immediately
  // clears pending resize and adopts the server grid.
  plan = planResizableSync(state, { cols: 110, rows: 34 }, true);
  assert.deepEqual(plan.send, { cols: 110, rows: 34, seq: 5 });
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 100, rows: 30, resizable: false }), true);
  assert.equal(state.pendingResize, null);
  plan = planResizableSync(state, { cols: 110, rows: 34 }, true);
  assert.equal(plan.send, null);
  assert.equal(plan.shouldResizeXterm, true);
  assert.equal(plan.targetCols, 100);
  assert.equal(plan.targetRows, 30);

  // When idle and resizable again, an external pane resize still reconciles cleanly.
  assert.equal(applyTerminalSizeMessage(state, { type: "pane_size", cols: 96, rows: 28, resizable: true }), true);
  plan = planResizableSync(state, { cols: 110, rows: 34 }, true);
  assert.deepEqual(plan.send, { cols: 110, rows: 34, seq: 6 });
});

async function authReconnectFixture(t) {
  const { S, clearPendingPrefs, clearSendReceipts, isSendPending, persistUIPrefs, sendSessionText } = await import("./ui/js/state.js");
  const { SharedDraft } = await import("./ui/js/drafts.js");
  const { selectPreviewDraft } = await import("./ui/js/sessions.js");
  const { clearConversationCache, closeWorkspace, ensurePaneTurnState, uploadPaneFiles } = await import("./ui/js/target.js");
  const { boot, connectSSE } = await import("./ui/js/events.js");

  const priorDoc = globalThis.document;
  const priorWin = globalThis.window;
  const priorES = globalThis.EventSource;
  const priorXHR = globalThis.XMLHttpRequest;
  const priorSessStore = globalThis.sessionStorage;
  const priorS = {
    authEpoch: S.authEpoch,
    authIdentity: S.authIdentity,
    authRequired: S.authRequired,
    canLogout: S.canLogout,
    readOnly: S.readOnly,
    terminalEnabled: S.terminalEnabled,
    relayTerminalEnabled: S.relayTerminalEnabled,
    bootId: S.bootId,
    wasConnected: S.wasConnected,
    conn: S.conn,
    es: S.es,
    snap: S.snap,
    rows: S.rows,
    target: S.target,
    modal: S.modal,
    sendOpen: S.sendOpen,
    previewKey: S.previewKey,
    previewTurns: S.previewTurns,
    previewOutbox: S.previewOutbox,
    archiveEdits: S.archiveEdits,
    yoloPending: S.yoloPending,
    lastEntered: S.lastEntered,
    prefsPending: S.prefsPending,
    prefsInFlight: S.prefsInFlight,
  };

  const makeEl = (id) => ({
    id,
    value: "",
    hidden: false,
    inert: false,
    innerHTML: "",
    textContent: "",
    dataset: {},
    style: {},
    classList: { toggle() {}, add() {}, remove() {} },
    querySelector: () => null,
    querySelectorAll: () => [],
    closest: () => null,
    setAttribute() {},
    removeAttribute() {},
    replaceChildren() {},
    append() {},
    addEventListener() {},
    remove() {},
    focus() {},
  });
  const els = Object.fromEntries([
    "send-input", "pv-outbox", "sessions-list", "col-header", "auth-gate", "shell",
    "term-overlay", "target-canvas", "target-drag-guide", "target-whichkey",
    "nav-brand", "nav-controls", "nav-conn", "tb-title", "tb-conn", "tb-actions",
    "sessions-toolbar", "toast", "modal-backdrop", "auth-methods-host", "auth-err",
  ].map(id => [id, makeEl(id)]));
  els["auth-gate"].hidden = true;
  const chatTextarea = makeEl("chat-ta");
  const fakeTile = {
    querySelector: sel => sel === ".surf-cmd-in" ? chatTextarea : null,
    remove() {},
  };
  const sessStore = new Map();
  const doc = {
    hidden: false,
    getElementById: id => (els[id] ??= makeEl(id)),
    querySelectorAll: () => [],
  };
  globalThis.document = doc;
  globalThis.window = { navigator: {}, matchMedia: () => ({ matches: false }), location: { pathname: "/", search: "" } };
  Object.defineProperty(globalThis, "sessionStorage", {
    configurable: true,
    value: {
      getItem: k => sessStore.get(k) ?? null,
      setItem: (k, v) => sessStore.set(k, String(v)),
      removeItem: k => sessStore.delete(k),
    },
  });

  const sources = [];
  globalThis.EventSource = class extends EventTarget {
    constructor(url) {
      super();
      this.url = url;
      this.closed = false;
      sources.push(this);
    }
    close() { this.closed = true; }
  };

  const xhrs = [];
  globalThis.XMLHttpRequest = class extends EventTarget {
    constructor() {
      super();
      this.upload = new EventTarget();
      this.aborted = false;
      this.status = 0;
      this.responseText = "";
      xhrs.push(this);
    }
    open(method, url) { this.method = method; this.url = url; }
    send(form) { this.form = form; }
    abort() {
      this.aborted = true;
      this.dispatchEvent(new Event("abort"));
    }
  };

  const revoked = [];
  t.mock.method(URL, "revokeObjectURL", url => revoked.push(url));

  t.after(() => {
    closeWorkspace(false, { discard: true });
    clearConversationCache();
    clearSendReceipts();
    clearPendingPrefs();
    S.es?.close();
    S.previewDrafts.clear();
    Object.assign(S, priorS);
    globalThis.document = priorDoc;
    globalThis.window = priorWin;
    if (priorES) globalThis.EventSource = priorES;
    else delete globalThis.EventSource;
    if (priorXHR) globalThis.XMLHttpRequest = priorXHR;
    else delete globalThis.XMLHttpRequest;
    if (priorSessStore !== undefined) {
      Object.defineProperty(globalThis, "sessionStorage", { configurable: true, value: priorSessStore });
    } else {
      delete globalThis.sessionStorage;
    }
  });

  return {
    S, SharedDraft, selectPreviewDraft, ensurePaneTurnState, uploadPaneFiles,
    persistUIPrefs, sendSessionText, isSendPending, boot, connectSSE,
    doc, els, chatTextarea, fakeTile, sessStore, sources, xhrs, revoked,
  };
}

test("health reconnect invalidates drafts, uploads and client state on principal change while preserving same-scope reconnects", async t => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const fx = await authReconnectFixture(t);
  const { S, SharedDraft, selectPreviewDraft, ensurePaneTurnState, uploadPaneFiles, persistUIPrefs, sendSessionText, isSendPending, connectSSE, els, chatTextarea, fakeTile, sessStore, sources, xhrs, revoked } = fx;

  const acctA = { provider: "password", subject: "acct-a", draft_scope: "scope-a" };
  const acctB = { provider: "password", subject: "acct-b", draft_scope: "scope-b" };
  let healthIdentity = acctA;
  const draftWrites = [];
  const prefWrites = [];
  let releaseDraftGet;
  let releaseSend;

  t.mock.method(globalThis, "fetch", async (path, opts = {}) => {
    if (path === "/api/v1/health") {
      return Response.json({
        ok: true, authenticated: true, auth_required: true, can_logout: true,
        boot_id: "boot-1", read_only: false, terminal_enabled: true,
        identity: healthIdentity,
      });
    }
    if (path.endsWith("/draft")) {
      if (opts.method === "PUT") {
        draftWrites.push({ scope: opts.headers?.["X-AX-Draft-Scope"], body: JSON.parse(opts.body) });
        return Response.json({ version: 2, text: JSON.parse(opts.body).text });
      }
      return await new Promise((resolve, reject) => {
        opts.signal?.addEventListener("abort", () => reject(new DOMException("Aborted", "AbortError")), { once: true });
        releaseDraftGet = () => resolve(Response.json({ version: 1, text: "late remote draft from acct-a" }));
      });
    }
    if (path === "/api/v1/ui-prefs") {
      prefWrites.push(JSON.parse(opts.body));
      return Response.json({ ok: true });
    }
    if (path.endsWith("/send")) {
      return await new Promise(resolve => {
        releaseSend = () => resolve(Response.json({ ok: true, delivery: "submitted", request_id: JSON.parse(opts.body).request_id }));
      });
    }
    return Response.json({ sessions: [], locations: [] });
  });

  // Establish Account A with visible/hidden picker drafts, active/parked chat drafts,
  // attachments, failed drafts, an in-flight upload, and client state on shared Session keys.
  S.authIdentity = acctA;
  S.bootId = "boot-1";
  S.readOnly = false;
  S.terminalEnabled = true;
  S.flashText = "";
  S.wasConnected = true;
  S.snap = { sessions: [{ id: "shared-sess", state: "live" }, { id: "hidden-sess", state: "live" }] };

  const pane = { pane_id: "p1", kind: "agent", session_id: "shared-sess", session: { id: "shared-sess", state: "live" } };
  S.target = {
    layout: { live: true, panes: [pane], location: { session_id: "", window_id: "" } },
    activePaneId: "p1",
    paneModes: { p1: "surface" },
    paneTurns: {},
    ptyMap: {},
    tileEls: { p1: fakeTile },
  };
  // Seed a hidden/parked chat draft on "hidden-sess" (no SharedDraft -> saved in drafts Map & recentChats).
  pane.session_id = "hidden-sess";
  pane.session = { id: "hidden-sess", state: "live" };
  const parked = ensurePaneTurnState(pane);
  parked.draft = "acct-a parked draft";
  parked.attachments.push({ blobURL: "blob:acct-a-parked" });

  // Switch active pane to "shared-sess" (parks "hidden-sess") and seed active draft, SharedDraft, attachment, failedDraft, and in-flight upload.
  pane.session_id = "shared-sess";
  pane.session = { id: "shared-sess", state: "live" };
  const activeSt = ensurePaneTurnState(pane);
  activeSt.draft = "acct-a visible chat draft";
  chatTextarea.value = activeSt.draft;
  activeSt.attachments.push({ blobURL: "blob:acct-a-active" });
  activeSt.failedDrafts = [{ text: "acct-a failed", attachments: [{ blobURL: "blob:acct-a-failed" }] }];
  const sync = activeSt.draftSync = new SharedDraft(activeSt, pane.session);
  const draftLoad = sync.sync(true);
  sync.edit(); // schedules debounced PUT /draft

  // Start a pending upload on "shared-sess".
  const uploadPromise = uploadPaneFiles(pane, [new File(["hello"], "note.txt")]);
  assert.equal(xhrs.length, 1);
  const uploadXHR = xhrs[0];

  // Seed visible + hidden picker drafts and client state.
  selectPreviewDraft(els["send-input"], "hidden-sess");
  els["send-input"].value = "acct-a hidden picker draft";
  selectPreviewDraft(els["send-input"], "shared-sess");
  els["send-input"].value = "acct-a visible picker draft";
  S.sendOpen = "shared-sess";
  S.previewKey = "shared-sess";
  S.previewOutbox = [{ text: "pending", sending: true }];
  S.archiveEdits.set("shared-sess", { archived: true, saving: false });
  S.yoloPending["shared-sess"] = { mode: "on" };
  S.lastEntered = { kind: "session", key: "shared-sess" };
  sessStore.set("ax_last_entered_id", "shared-sess");
  persistUIPrefs({ layout: "side-by-side" }, 200);
  const pendingSend = sendSessionText({ id: "shared-sess", state: "live" }, "acct-a queued send", null, "scope-a");
  assert.equal(isSendPending({ id: "shared-sess", state: "live" }, "acct-a queued send"), true);

  // 1) Same-user reconnect MUST NOT lose any same-scope drafts, uploads, or client state.
  connectSSE();
  const es1 = sources.at(-1);
  const epochBefore = S.authEpoch;
  await es1.onopen();
  assert.equal(S.flashText, "");
  assert.equal(S.authEpoch, epochBefore);
  assert.equal(S.authIdentity.draft_scope, "scope-a");
  assert.equal(els["send-input"].value, "acct-a visible picker draft");
  assert.equal(S.previewDrafts.get("hidden-sess"), "acct-a hidden picker draft");
  assert.equal(activeSt.draft, "acct-a visible chat draft");
  assert.equal(chatTextarea.value, "acct-a visible chat draft");
  assert.equal(uploadXHR.aborted, false);
  assert.equal(revoked.length, 0);
  assert.ok(S.target);

  // 2) Reconnect where login becomes Account B MUST invalidate everything before reuse.
  healthIdentity = acctB;
  await es1.onopen();
  assert.ok(S.authEpoch > epochBefore);
  assert.equal(S.authIdentity.subject, "acct-b");
  assert.equal(S.authIdentity.draft_scope, "scope-b");
  assert.equal(es1.closed, true);
  assert.equal(S.target, null);
  assert.equal(chatTextarea.value, "");
  assert.equal(els["send-input"].value, "");
  assert.equal(els["send-input"].dataset.sessionKey, undefined);
  assert.equal(S.sendOpen, false);
  assert.equal(S.previewDrafts.size, 0);
  assert.equal(S.previewOutbox.length, 0);
  assert.equal(uploadXHR.aborted, true);
  assert.deepEqual(revoked.sort(), ["blob:acct-a-active", "blob:acct-a-failed", "blob:acct-a-parked"]);
  assert.equal(S.archiveEdits.size, 0);
  assert.deepEqual(Object.keys(S.yoloPending), []);
  assert.equal(S.lastEntered, null);
  assert.equal(sessStore.get("ax_last_entered_id"), undefined);
  assert.equal(S.prefsPending, 0);
  assert.equal(isSendPending({ id: "shared-sess", state: "live" }, "acct-a queued send"), false);

  // Late callbacks from Account A (stale draft GET, stale XHR load/progress, debounced timers, stale send)
  // must NOT mutate Account B state or fire stale writes.
  releaseDraftGet?.();
  await draftLoad;
  uploadXHR.upload.dispatchEvent(Object.assign(new Event("progress"), { lengthComputable: true, loaded: 5, total: 5 }));
  uploadXHR.status = 201;
  uploadXHR.responseText = JSON.stringify({ attachments: [{ path: "/tmp/leaked.txt", kind: "file" }] });
  uploadXHR.dispatchEvent(new Event("load"));
  await uploadPromise;
  releaseSend?.();
  await pendingSend.catch(() => {});
  t.mock.timers.tick(1000);
  assert.equal(draftWrites.length, 0);
  assert.equal(prefWrites.length, 0);

  // Reopening the exact same Session keys as Account B must start completely clean.
  selectPreviewDraft(els["send-input"], "hidden-sess");
  assert.equal(els["send-input"].value, "");
  selectPreviewDraft(els["send-input"], "shared-sess");
  assert.equal(els["send-input"].value, "");

  S.target = { layout: { live: true, panes: [pane] }, activePaneId: "p1", paneModes: { p1: "surface" }, paneTurns: {}, ptyMap: {}, tileEls: {} };
  for (const key of ["shared-sess", "hidden-sess"]) {
    pane.session_id = key;
    pane.session = { id: key, state: "live" };
    const fresh = ensurePaneTurnState(pane);
    assert.equal(fresh.draft, "");
    assert.deepEqual(fresh.attachments, []);
    assert.deepEqual(fresh.failedDrafts || [], []);
  }
});

test("hidden reconnect and boot login or draft_scope switch invalidate prior account state before reuse", async t => {
  const fx = await authReconnectFixture(t);
  const { S, selectPreviewDraft, ensurePaneTurnState, uploadPaneFiles, boot, connectSSE, doc, els, fakeTile, sources, xhrs, revoked } = fx;

  let healthIdentity = { provider: "header", subject: "acct-a", draft_scope: "scope-a" };
  t.mock.method(globalThis, "fetch", async path => {
    if (path === "/api/v1/health") {
      return Response.json({
        ok: true, authenticated: true, auth_required: true, can_logout: false,
        boot_id: "boot-2", read_only: false, terminal_enabled: true,
        identity: healthIdentity,
      });
    }
    return Response.json({ sessions: [], locations: [] });
  });

  // 1) Hidden tab reconnect (document.hidden === true) changing from acct-a to acct-b.
  S.authIdentity = healthIdentity;
  S.bootId = "boot-2";
  S.wasConnected = true;
  const pane = { pane_id: "p1", kind: "agent", session_id: "shared-sess", session: { id: "shared-sess", state: "live" } };
  S.target = { layout: { live: true, panes: [pane] }, activePaneId: "p1", paneModes: { p1: "surface" }, paneTurns: {}, ptyMap: {}, tileEls: { p1: fakeTile } };
  const stHidden = ensurePaneTurnState(pane);
  stHidden.draft = "acct-a hidden-tab chat draft";
  stHidden.attachments.push({ blobURL: "blob:hidden-tab" });
  const hiddenUpload = uploadPaneFiles(pane, [new File(["data"], "doc.txt")]);
  // Hidden picker draft sitting in #send-input while S.sendOpen is false (after Esc).
  selectPreviewDraft(els["send-input"], "shared-sess");
  els["send-input"].value = "acct-a esc-hidden picker draft";
  S.sendOpen = false;
  S.previewDrafts.set("other-sess", "acct-a other picker draft");

  connectSSE();
  const hiddenES = sources.at(-1);
  doc.hidden = true;
  healthIdentity = { provider: "header", subject: "acct-b", draft_scope: "scope-b" };
  const sourcesBefore = sources.length;
  await hiddenES.onopen();
  await hiddenUpload;

  assert.equal(S.authIdentity.subject, "acct-b");
  assert.equal(S.target, null);
  assert.equal(S.es, null);
  assert.equal(sources.length, sourcesBefore); // does not open a new SSE stream while hidden
  assert.equal(els["send-input"].value, "");
  assert.equal(els["send-input"].dataset.sessionKey, undefined);
  assert.equal(S.previewDrafts.size, 0);
  assert.equal(xhrs[0].aborted, true);
  assert.deepEqual(revoked, ["blob:hidden-tab"]);

  // 2) boot() with same provider/subject ("token") but rotated draft_scope invalidates before reuse;
  //    subsequent boot() with the exact same draft_scope preserves same-scope drafts.
  doc.hidden = false;
  S.authIdentity = { provider: "token", subject: "token", draft_scope: "token-scope-1" };
  S.target = { layout: { live: true, panes: [pane] }, activePaneId: "p1", paneModes: { p1: "surface" }, paneTurns: {}, ptyMap: {}, tileEls: { p1: fakeTile } };
  ensurePaneTurnState(pane).draft = "old-token chat draft";
  selectPreviewDraft(els["send-input"], "shared-sess");
  els["send-input"].value = "old-token picker draft";
  S.previewDrafts.set("other-sess", "old-token other draft");

  healthIdentity = { provider: "token", subject: "token", draft_scope: "token-scope-2" };
  await boot();
  assert.equal(S.authIdentity.draft_scope, "token-scope-2");
  assert.equal(S.target, null);
  assert.equal(els["send-input"].value, "");
  assert.equal(S.previewDrafts.size, 0);

  // Reopen shared-sess under token-scope-2 -> clean; then add a same-scope draft and re-run boot().
  S.target = { layout: { live: true, panes: [pane] }, activePaneId: "p1", paneModes: { p1: "surface" }, paneTurns: {}, ptyMap: {}, tileEls: { p1: fakeTile } };
  const scope2St = ensurePaneTurnState(pane);
  assert.equal(scope2St.draft, "");
  scope2St.draft = "token-scope-2 keep draft";
  selectPreviewDraft(els["send-input"], "shared-sess");
  els["send-input"].value = "token-scope-2 keep picker";
  const epochStable = S.authEpoch;

  await boot();
  assert.equal(S.authEpoch, epochStable);
  assert.equal(scope2St.draft, "token-scope-2 keep draft");
  assert.equal(els["send-input"].value, "token-scope-2 keep picker");

  // 3) Older server without draft_scope: changing principal subject alone still invalidates.
  S.authIdentity = { provider: "header", subject: "acct-old" };
  scope2St.draft = "acct-old chat draft";
  els["send-input"].value = "acct-old picker draft";
  S.previewDrafts.set("other-sess", "acct-old hidden picker draft");
  healthIdentity = { provider: "header", subject: "acct-new" };
  await boot();
  assert.equal(S.authIdentity.subject, "acct-new");
  assert.equal(S.target, null);
  assert.equal(els["send-input"].value, "");
  assert.equal(S.previewDrafts.size, 0);
});

test("Web uses Location vocabulary on desktop and phone while preserving native controls", async t => {
  const { S, DEFAULT_KEYS, MOBILE_MQ, groupLabel } = await import("./ui/js/state.js");
  const { recomputeRows, renderPreview, openMobileSessionActions } = await import("./ui/js/sessions.js");
  const { newSessionDropdownItems, openMoveSessionModal } = await import("./ui/js/modals.js");
  const { createTargetState, openMobileTargetMenu } = await import("./ui/js/target.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { clearTimeout(S.flashTimer); Object.assign(S, prior); });
  t.after(() => { MOBILE_MQ.matches = mobile; });

  // Native keybinding identifier stays preserved outside AXQL.
  assert.deepEqual(DEFAULT_KEYS.go_to_target, ["L"]);
  assert.equal(groupLabel("location"), "Location");
  assert.equal(groupLabel("win"), "Location");

  const loc = {
    key: "tmux::1\x00$1\x00@1",
    parent_key: "tmux::1\x00$1",
    mux: "tmux",
    instance: "tmux::1",
    session_id: "$1",
    session: "work",
    window_id: "@1",
    window: "api",
    display_name: "api",
    display_path: "work / api",
    live: true,
  };
  const managed = {
    id: "m1",
    key: "m1",
    harness: "claude",
    state: "live",
    managed: true,
    managed_run_id: "r1",
    location_key: loc.key,
    preferred_location_key: loc.key,
    location_keys: [loc.key],
    location_path: loc.display_path,
  };
  const unmanaged = {
    id: "u1",
    key: "u1",
    harness: "codex",
    state: "live",
    location_key: loc.key,
    location_path: loc.display_path,
  };
  Object.assign(S, {
    readOnly: false,
    terminalEnabled: true,
    snap: {
      mux: "tmux",
      mux_active: true,
      active_muxes: ["tmux"],
      mux_controls: { tmux: { parent_name: "session", child_name: "window" } },
      locations: [loc],
      sessions: [managed, unmanaged],
    },
    stateFilter: "All + subagents",
    groupBy: "none",
    locCollapsed: new Set(),
    locHideClosed: true,
    locSelectedKey: "__all__",
    locQuery: "",
    query: "",
    hostFilter: "",
    muxFilter: "",
    target: null,
  });
  recomputeRows();

  // New Location clarifies native parent vs child levels without implying parent is a complete address.
  const choices = newSessionDropdownItems({ fields: ["target"], cursor: 0, values: { host: "local" }, ddFilter: "" });
  const parentChoice = choices.find(c => c.loc && !c.loc.window_id);
  const childChoice = choices.find(c => c.loc?.window_id);
  const newChoice = choices.find(c => c.newTarget);
  assert.match(parentChoice.meta, /session \(new window\)/);
  assert.match(childChoice.meta, /window$/);
  assert.equal(newChoice.label, "New Location");
  assert.match(newChoice.meta, /session \/ window/);

  const sheet = { innerHTML: "", classList: { add() {} }, querySelector: () => sheet, querySelectorAll: () => [], addEventListener() {}, focus() {}, scrollIntoView() {} };
  const headHost = { innerHTML: "", replaceChildren() {}, scrollTop: 0, scrollLeft: 0 };
  const bodyHost = { _lastHTML: "", innerHTML: "", querySelector: () => null, querySelectorAll: () => [] };
  const pvScroll = { innerHTML: "", querySelector: () => bodyHost, querySelectorAll: () => [], scrollTop: 0, scrollHeight: 0, clientHeight: 0 };
  const makeRow = (i) => ({
    dataset: { ri: String(i) },
    classList: { add() {}, remove() {}, contains: () => false },
    getBoundingClientRect: () => ({ top: i * 20, bottom: (i + 1) * 20 }),
  });
  const sessionsList = {
    innerHTML: "",
    children: [makeRow(0), makeRow(1)],
    querySelector: () => null,
    querySelectorAll: () => [],
    addEventListener() {},
  };
  const dummy = { innerHTML: "", hidden: false, className: "", style: {}, children: [], querySelector: () => null, querySelectorAll: () => [], addEventListener() {}, getBoundingClientRect: () => ({ top: 0, bottom: 200 }), scrollHeight: 200, clientHeight: 200, scrollTop: 0 };
  t.mock.method(document, "getElementById", id => ({
    "modal-backdrop": sheet,
    "pop-filter-in": sheet,
    "pv-head-host": headHost,
    "preview-scroll": pvScroll,
    "sessions-list": sessionsList,
    "table-scroll": dummy,
    "pane-divider": dummy,
    "send-bar": dummy,
    "footer-left": dummy,
    "footer-right": dummy,
  }[id] || null));

  // Desktop preview button uses Go to Location (preserving #pv-target-btn).
  MOBILE_MQ.matches = false;
  S.cursor = S.rows.findIndex(r => r.s?.id === "m1");
  renderPreview();
  assert.match(headHost.innerHTML, /id="pv-target-btn"[^>]*>Go to Location</);

  // Move / Prefer modals use exact approved titles.
  openMoveSessionModal([managed]);
  assert.match(S.modal.title, /^Prefer Location/);
  openMoveSessionModal([unmanaged]);
  assert.match(S.modal.title, /^Move to Location/);

  // Phone session action sheets use Go to Location, Prefer Location, Move to Location.
  MOBILE_MQ.matches = true;
  openMobileSessionActions(S.rows.findIndex(r => r.s?.id === "m1"));
  assert.match(sheet.innerHTML, /Go to Location/);
  assert.match(sheet.innerHTML, /Prefer Location/);
  openMobileSessionActions(S.rows.findIndex(r => r.s?.id === "u1"));
  assert.match(sheet.innerHTML, /Move to Location/);

  // Viewport action sheet uses Go to Location and Prefer Location.
  const pane = { pane_id: "%1", kind: "agent", session_id: "m1", session: managed };
  S.target = createTargetState({ live: true, mux: "tmux", controllable: true, location: loc, panes: [pane] });
  openMobileTargetMenu();
  assert.match(sheet.innerHTML, /Go to Location/);
  assert.match(sheet.innerHTML, /Prefer Location/);
});

// Run with Node 22.7+: node --test internal/serve/ui_test.mjs
import assert from "node:assert/strict";
import test from "node:test";

const store = new Map();
Object.defineProperty(globalThis, "localStorage", { value: {
  getItem: key => store.get(key) ?? null,
  setItem: (key, value) => store.set(key, value),
} });
globalThis.document = { getElementById: () => null };
globalThis.window = { navigator: {}, matchMedia: () => ({ matches: false }) };
const { beginOutgoing, finishOutgoing, reconcileOutgoing, renderOutgoing } = await import("./ui/js/outbox.js");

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

test("Location Mux groups follow the backend across hosts, folds and inventory changes", async t => {
  const { S } = await import("./ui/js/state.js");
  const { recomputeRows } = await import("./ui/js/sessions.js");
  const { availableLocGroups, locationOwner } = await import("./ui/js/locations.js");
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

test("Tern shares Mux groups across hosts and keeps exact desktop and phone destinations", async t => {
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
    assert.doesNotMatch(sheet.innerHTML, /Targets ·|Alpha sibling|Beta sibling|New Target|data-mt-sib/);
    for (const [mux, relay, readOnly, explanation] of [
      ["tern", true, false, /Open this Target in Tern/],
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

test("the phone picker starts on Live without changing the desktop default", async t => {
  t.mock.method(window, "matchMedia", query => ({ matches: query.includes("max-width") }));
  const mobile = await import("./ui/js/state.js?mobile-picker");
  const desktop = await import("./ui/js/state.js");
  assert.equal(mobile.S.stateFilter, "Live");
  assert.equal(desktop.S.stateFilter, "All");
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
  const worker = Object.freeze({ id: "worker", host: "mac", state: "live", labels: ["team=one", "ax.parent=boss"], waiting: "auth" });
  const sessions = [
    { id: "top", state: "live", parent: "other", labels: ["ax.parent=", "ax.parent=  ", "AX.parent=boss", "ax.parent.id=boss", "other=ax.parent=boss"] },
    { id: "past", state: "stopped" }, worker,
    { id: "native", state: "live", subagent: true, activity: "working" },
    { id: "both", state: "live", subagent: true, labels: ["ax.parent=boss"] },
    { id: "old", state: "stopped", labels: ["ax.parent=missing"] },
    { id: "arch", state: "stopped", archived: true, labels: ["ax.parent=boss"] },
    { id: "pane", state: "live", non_agent: true, labels: ["ax.parent=boss"] },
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
        assert.deepEqual(options.slice(0, 9).map(m => m[1]), Object.entries(expected).map(([label, rows]) => `${label} (${rows.length})`));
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
  assert.deepEqual(opts.map(o => o.text), ["All (1)", "Live (1)", "Needs you (1)", "Working (1)", "Idle (0)",
    "All + subagents (2)", "Live + subagents (2)", "Subagents (1)", "Archived"]);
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
  assert.equal(live.text, "Live (1)");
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

async function historyFixture(t, replies) {
  const { S } = await import("./ui/js/state.js");
  const { createTargetState, ensurePaneTurnState, loadPaneTurns } = await import("./ui/js/target.js");
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const session = { id: "saved", host: "other", state: "", harness: "omp" };
  const pane = { pane_id: "dormant:other/saved", session_id: "other/saved", session, kind: "agent" };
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
  globalThis.EventSource = class extends EventTarget {};
  t.after(() => {
    if (original) globalThis.EventSource = original;
    else delete globalThis.EventSource;
  });
  S.conn = "live";
  connectSSE();
  const hint = key => S.es.dispatchEvent(new MessageEvent("turns.changed", { data: JSON.stringify({ session_id: key }) }));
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
    sent.push([path, JSON.parse(opts.body).text]);
    return new Response(null, { status: 204 });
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
  attach(Promise.resolve([{ quoted: "private.jpg" }]));
  const stale = sendPaneCommand(pane, "prior login");
  S.authEpoch++;
  await stale;
  assert.equal(sent.length, 2);
  assert.equal(st.uploadSends.length, 0);
});

test("pending UI actions coalesce identical requests, not other hosts or values", async t => {
  const { api } = await import("./ui/js/state.js");
  const status = { textContent: "" };
  t.mock.method(document, "getElementById", id => id === "action-status" ? status : null);
  const requests = [];
  t.mock.method(globalThis, "fetch", (path, opts) => new Promise((resolve, reject) => {
    requests.push({ path, opts, resolve, reject });
  }));
  const rename = (host, name) => api(`/api/v1/sessions/id?host=${host}`, {
    method: "PATCH", progress: "Renaming Session…", body: JSON.stringify({ name }),
  });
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
  requests[2].resolve(new Response(null, { status: 204 }));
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
  requests[2].resolve(new Response(null, { status: 204 }));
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

test("Web and Mobile group Sessions by new column dimensions and canonicalize win to Target", async t => {
  const { S, GROUP_CYCLE, MOBILE_MQ, canonicalGroupBy, groupLabel, syncUIPrefsFromSnapshot } = await import("./ui/js/state.js");
  const { availableGroupDims, recomputeRows, renderMobileFilterBar } = await import("./ui/js/sessions.js");
  const prior = { ...S }, mobile = MOBILE_MQ.matches;
  t.after(() => { Object.assign(S, prior); MOBILE_MQ.matches = mobile; });

  for (const dim of ["status", "lifecycle", "activity", "effort", "yolo", "archived"]) {
    assert.ok(GROUP_CYCLE.includes(dim), `GROUP_CYCLE missing ${dim}`);
  }
  assert.equal(canonicalGroupBy("win"), "location");
  assert.equal(groupLabel("location"), "Target");
  assert.equal(groupLabel("win"), "Target");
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
    "dev:1": 1, "(no target)": 9,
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
  assert.ok(groupOpts.some(([v, txt]) => v === "location" && txt === "Target"));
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
    { key: "win", label: "Target", width: 14, default_visible: true },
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
    session: "lab",
    window_id: "2",
    window: "notes",
    display_name: "notes",
    display_path: "lab / notes",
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
    title: "lab / notes", state: "live",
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
test("backup explorer filters sessions and renders archive & merged controls without color emojis", async t => {
  const { S } = await import("./ui/js/state.js");
  const { filterBackupSessions, renderBackupModal } = await import("./ui/js/backup.js");
  const { openMobileListMenu } = await import("./ui/js/sessions.js");

  const items = [
    { hostname: "cx-001", backup_name: "a.axbak", backup_time: "2026-12-21T14:00:00Z", summary: { session_id: "s1", harness: "claude", title: "Deploy lab backup", dir: "/home/noah/ax", message_count: 6, has_native: true } },
    { hostname: "macbook", backup_name: "b.axbak", backup_time: "2026-12-21T12:00:00Z", summary: { session_id: "s2", harness: "opencode", title: "SQLite migration", dir: "/Users/noah/db", message_count: 4, has_native: true } },
  ];
  assert.equal(filterBackupSessions(items, "cx-001", "").length, 1);
  assert.equal(filterBackupSessions(items, "", "opencode")[0].summary.session_id, "s2");
  assert.equal(filterBackupSessions(items, "lab", "claude").length, 1);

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
    locations: [{ name: "space-ssd", uri: "sftp://space/backups" }],
    harnesses: ["claude", "opencode"],
    from: "space-ssd",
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
  assert.match(html, /Deploy lab backup/);
  assert.match(html, /Restore Selected \(1\)/);
  assert.match(html, /Dry Run \(1\)/);
  assert.doesNotMatch(html, /[\p{Emoji_Presentation}\uFE0F]/u);
  assert.match(html, /aria-label="Select Deploy lab backup from a.axbak"/);
  assert.doesNotMatch(html, /sftp:\/\/space|bak-uri-input|bak-dir-override/);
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

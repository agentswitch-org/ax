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
  assert.deepEqual(S.scopeCounts, { All: 106, Live: 5, "Needs you": 0, Working: 0, Idle: 5, "All + subagents": 106, Archived: 0 });
  S.stateFilter = "Live";
  recomputeRows();
  assert.equal(S.locSelectedKey, "__live__");
  assert.equal(S.rows.length, 5);
  S.stateFilter = "All";
  S.hostFilter = "other";
  recomputeRows();
  assert.equal(S.rows.length, 1);
  assert.deepEqual(S.scopeCounts, { All: 1, Live: 0, "Needs you": 0, Working: 0, Idle: 0, "All + subagents": 1, Archived: 0 });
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
  assert.deepEqual(opts.map(o => o.text), ["All (1)", "Live (2)", "Needs you (1)", "Working (1)", "Idle (0)", "All + subagents (2)", "Archived"]);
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

test("archive is immediate across snapshots, rolls back only failures, and preserves later selections", async t => {
  const { S, sessionArchived } = await import("./ui/js/state.js");
  const { archiveSessions, reconcileArchives } = await import("./ui/js/sessions.js");
  const requests = [];
  t.mock.timers.enable({ apis: ["setTimeout"] });
  t.mock.method(globalThis, "fetch", (path, opts) => new Promise(resolve => {
    requests.push({ path, body: JSON.parse(opts.body), resolve });
  }));
  const prior = { ...S };
  t.after(() => Object.assign(S, prior));
  const a = { id: "one", host: "a" }, b = { id: "one", host: "b" };
  Object.assign(S, { target: {}, snap: { sessions: [a, b] }, marks: new Set(["a/one", "b/one"]), archiveEdits: new Map() });
  const batch = archiveSessions([a, b].map(s => ({ s, nextArchived: true })), true);
  assert.deepEqual(S.snap.sessions.map(sessionArchived), [true, true]);
  assert.equal(S.marks.size, 0);
  S.marks.add("other");
  const latest = [{ ...a, title: "new title" }, { ...b, activity: "working" }];
  S.snap = { sessions: latest };
  reconcileArchives(latest);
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

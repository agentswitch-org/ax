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

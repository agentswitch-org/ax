import { renderFooter } from "./sessions.js";
import { showAuthGate } from "./events.js";

export const $ = (id) => document.getElementById(id);

// Full AX column registry matching internal/view/view.go
export const COL_REGISTRY = [
  { key: "host",      label: "Host",        width: 8,  desc: false, help: "machine the session runs on" },
  { key: "status",    label: "Status",      width: 10, desc: false, help: "merged status: needs-you / working / crashed" },
  { key: "lifecycle", label: "Life",        width: 13, desc: false, help: "working-live / waiting-live / done-resident / concluded" },
  { key: "archived",  label: "Arch",        width: 4,  desc: false, help: "archived session marker" },
  { key: "harness",   label: "Harness",     width: 11, desc: false, help: "agent tool (claude, codex, agy, ...)" },
  { key: "state",     label: "State",       width: 5,  desc: false, help: "live / idle / crashed marker" },
  { key: "spin",      label: "",            width: 1,  desc: false, help: "status indicator: needs-you / unread / working" },
  { key: "activity",  label: "Act",         width: 10, desc: false, help: "what the session is doing right now" },
  { key: "yolo",      label: "",            width: 3,  desc: false, help: "YOLO permission bypass indicator" },
  { key: "name",      label: "Session",     width: 36, desc: false, help: "session name, or transcript title" },
  { key: "run",       label: "Run",         width: 10, desc: false, help: "run (group) it belongs to" },
  { key: "tags",      label: "Tags",        width: 18, desc: false, help: "labels attached to the session" },
  { key: "model",     label: "Model",       width: 12, desc: false, help: "model in use" },
  { key: "effort",    label: "Eff",         width: 6,  desc: false, help: "reasoning effort level" },
  { key: "opened",    label: "Last opened", width: 11, desc: true,  help: "last opened through ax" },
  { key: "age",       label: "Updated",     width: 9,  desc: true,  help: "time since last conversation activity" },
  { key: "ctx",       label: "Ctx%",        width: 4,  desc: true,  help: "percentage of context window used" },
  { key: "ctx_ratio", label: "Ctx ratio",   width: 11, desc: true,  help: "context tokens used/window" },
  { key: "cost",      label: "Cost",        width: 8,  desc: true,  help: "dollars spent so far" },
  { key: "tokens",    label: "Tokens",      width: 9,  desc: true,  help: "tokens in / out" },
  { key: "dir",       label: "Dir",         width: 24, desc: false, help: "working directory" },
  { key: "win",       label: "Target",      width: 14, desc: false, help: "mux Target address of the Session" },
  { key: "title",     label: "Title",       width: 60, desc: false, help: "latest turn summary" },
  { key: "id",        label: "ID",          width: 8,  desc: false, help: "session id (first 8 chars)" },
];
export const COL_BY_KEY = Object.fromEntries(COL_REGISTRY.map((c) => [c.key, c]));

export const DEFAULT_KEYS = {
  locations: ["B"], focus_locations: ["H"], layout: ["|"], reset_view: ["ctrl-r"],
  down: ["j"], up: ["k"], top: ["g"], bottom: ["G"], half_down: ["d"], half_up: ["u"],
  preview_down: ["J"], preview_up: ["K"], preview_half_down: ["ctrl-d"], preview_half_up: ["ctrl-u"],
  preview_top: ["ctrl-g"], preview_bottom: ["ctrl-e"], next_match: ["n"], prev_match: ["N"],
  col_prev: ["h", "left"], col_next: ["l", "right"], sort: ["s"], col_expand: ["z"],
  col_narrow: ["["], col_widen: ["]"], scope: ["t"], machines: ["m"], group_by: ["b"], columns: ["\\"],
  fold: ["space"], collapse_all: ["-"], expand_all: ["="], filter: ["i"], filter_col: ["I"],
  yank: ["y"], search: ["/"], mark: ["V"], visual: ["v"], label: ["T"], rename: ["R"],
  toggle_archived: ["D"], move: ["M"], toggle_closed: ["o"], mux_filter: ["X"], open_target: ["O"],
  open_args: ["E"], kill: ["x"], permissions: ["Y"], new: ["c"], new_args: ["C"],
  quit: ["q"], help: ["?"],
};

export const STATE_CYCLE = ["All", "Live", "Needs you", "Working", "Idle", "All + subagents", "Archived"];
export const GROUP_CYCLE = ["none", "host", "dir", "harness", "location", "model", "run", "state"];
export function groupLabel(g) {
  if (g && g.startsWith("tag:")) return "Tag: " + g.slice(4);
  switch (g) {
    case "none": case "": return "None";
    case "dir": return "Directory";
    case "host": return "Host";
    case "harness": return "Harness";
    case "location": return "Location";
    case "model": return "Model";
    case "run": return "Run";
    case "state": return "State";
    default: return g;
  }
}
export const SPINNER = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];

export const S = {
  snap: null,
  readOnly: false,
  terminalEnabled: false,
  bootId: "",
  wasConnected: false,
  conn: "connecting",
  es: null,
  frame: 0,
  theme: localStorage.getItem("ax_ui_theme") || "dark",
  muxFilter: "", // "" = all active muxes, or specific mux name

  // Multi-pane Mux Target state (Pretty / PTY panes)
  target: null, // { layout, activePaneId, paneModes, paneTurns, ptyMap, tileEls, prefix, prefixTimer, resizeUntil, pollTimer, layoutRefreshing, dormantSession }
  navGen: 0,
  lastEntered: null,
  needsReload: false,

  // Focus & layout
  focus: "sessions", // "locations" | "sessions" | "preview"
  layout: "stacked", // "stacked" | "side-by-side"
  stackedSplit: 45,
  sideSplit: 55,
  sidebarHidden: false,
  mobileDrawerOpen: false,
  sidebarWidthCh: 27,
  sidebarFitPrev: 0,

  // Columns & sort
  columns: ["spin", "harness", "name", "dir", "age", "ctx", "win"],
  colWidths: {},
  colSnapPrev: {},
  selCol: 1,
  sortColKey: "age",
  sortDesc: true,

  // Locations state
  locRows: [],
  allLocRows: [],
  locSelectedKey: "__live__", // "__all__", "__live__", "__none__", "parent:<pk>", "loc:<key>"
  locHideClosed: true,
  locDesc: false,
  locGroupBy: localStorage.getItem("ax_loc_group_by") || "none",
  locQuery: "",
  locTyping: false,
  locMarks: new Set(),
  locVisualAnchor: "",
  locCollapsed: (() => {
    try {
      const arr = JSON.parse(localStorage.getItem("ax_loc_collapsed") || "[]");
      return new Set(Array.isArray(arr) ? arr.filter((k) => typeof k === "string" && !k.includes("\uFFFD")) : []);
    } catch { return new Set(); }
  })(),

  // Sessions state
  rows: [], // { kind: "group", ... } | { kind: "session", s, historyDim }
  cursor: 0,
  selectedSessionKey: "",
  ackedAt: Object.create(null),
  lastScrolledCursor: -1,
  lastScrolledLocKey: "",
  lastSessClick: { key: "", at: 0 },
  lastLocClick: { key: "", at: 0 },
  pointerDown: false,
  pointerHoldUntil: 0,
  pendingRecompute: false,
  pendingRecomputeTimer: null,
  stateFilter: "All",
  hostFilter: "",
  groupBy: "none",
  collapsedGroups: new Set(),
  marks: new Set(),
  visual: null,

  // Filter / Content Search
  mode: "normal", // "normal" | "filter" | "filter_col" | "search"
  committedMode: "", // "" | "filter" | "filter_col" | "search"
  filterColKey: "",
  query: "",
  searchHits: null,
  searchTimer: null,
  searchSeq: 0,
  keysFromServer: false,

  // Preview & matches
  previewKey: "",
  previewTurns: [],
  previewLoading: false,
  previewError: "",
  matchIdx: -1,
  sendOpen: false,

  // Transient footer flash / notice
  flashText: "",
  flashIsErr: false,
  flashTimer: null,

  // Active modal
  modal: null, // { type, ... }

  // Resolved keymap (normKey -> action)
  keyToAction: {},
  actionToKeys: {},
};

export const MOBILE_MQ = window.matchMedia("(max-width: 768px)");
export const isMobile = () => MOBILE_MQ.matches;

export function syncThemeMeta() {
  const meta = $("meta-theme-color");
  if (meta) meta.setAttribute("content", S.theme === "light" ? "#eceff4" : "#171a21");
}


export function setMobileDrawer(open) {
  S.mobileDrawerOpen = !!open && isMobile();
  const pane = $("locations-pane");
  const bd = $("loc-drawer-backdrop");
  if (pane) pane.classList.toggle("drawer-open", S.mobileDrawerOpen);
  if (bd) bd.hidden = !S.mobileDrawerOpen;
}

export function syncVisualViewport() {
  const vv = window.visualViewport;
  if (vv && vv.scale !== 1) return;
  const style = document.documentElement.style;
  const h = Math.round(vv ? vv.height : window.innerHeight);
  if (h > 0) style.setProperty("--vvh", h + "px");
  style.setProperty("--vv-top", Math.round(vv?.offsetTop || 0) + "px");
}

export function saveSplits() {
  try {
    localStorage.setItem("ax_ui_splits", JSON.stringify({
      stackedSplit: S.stackedSplit,
      sideSplit: S.sideSplit,
      sidebarWidthCh: S.sidebarWidthCh,
    }));
  } catch {}
}

export function saveLocCollapsed() {
  try {
    localStorage.setItem("ax_loc_collapsed", JSON.stringify(Array.from(S.locCollapsed)));
  } catch {}
}

export function saveLocGroupBy() {
  try {
    localStorage.setItem("ax_loc_group_by", S.locGroupBy || "none");
  } catch {}
}

export function hasTextSelection(el = null) {
  try {
    const sel = window.getSelection && window.getSelection();
    if (!sel || !sel.toString().trim()) return false;
    if (!el || typeof el.contains !== "function") return true;
    return !!(
      (sel.anchorNode && el.contains(sel.anchorNode)) ||
      (sel.focusNode && el.contains(sel.focusNode))
    );
  } catch {
    return false;
  }
}


export function themeToggleIconSVG() {
  return S.theme === "light"
    ? `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>`
    : `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>`;
}

// --- Utilities ---
export function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
  }[c]));
}

export function normKeyEvent(e) {
  if (e.metaKey || e.altKey) return "";
  if (e.ctrlKey) {
    if (e.key.length === 1) return "ctrl-" + e.key.toLowerCase();
    return "";
  }
  switch (e.key) {
    case " ": return "space";
    case "ArrowUp": return "up";
    case "ArrowDown": return "down";
    case "ArrowLeft": return "left";
    case "ArrowRight": return "right";
    case "Enter": return "enter";
    case "Escape": return "esc";
    case "Backspace": return "backspace";
    case "Tab": return "tab";
    default: return e.key.length === 1 ? e.key : "";
  }
}

export function buildKeymap(serverKeys) {
  const hasServer = !!(serverKeys && typeof serverKeys === "object" && Object.keys(serverKeys).length > 0);
  S.keysFromServer = hasServer;
  const src = hasServer ? serverKeys : DEFAULT_KEYS;
  const k2a = {};
  const a2k = {};
  for (const [act, ks] of Object.entries(src)) {
    if (!Array.isArray(ks)) continue;
    const action = act === "open_window" ? "open_target" : act;
    a2k[action] = ks;
    for (const k of ks) {
      const nk = k === " " ? "space" : k;
      k2a[nk] = action;
    }
  }
  S.keyToAction = k2a;
  S.actionToKeys = a2k;
}

export function keyFor(act, fallback = "") {
  const ks = S.actionToKeys[act];
  if (ks !== undefined) return ks.length ? ks[0] : "";
  return S.keysFromServer ? "" : fallback;
}

export function clearFlash() {
  clearTimeout(S.flashTimer);
  S.flashTimer = null;
  const alert = $("flash-error");
  if (alert) alert.innerHTML = "";
  S.flashText = "";
  S.flashIsErr = false;
  renderFooter();
}

function scheduleFlashClear(delayMs) {
  clearTimeout(S.flashTimer);
  S.flashTimer = setTimeout(() => {
    const sel = typeof window !== "undefined" && window.getSelection ? String(window.getSelection() || "") : "";
    if (S.flashHover || sel.length > 0) {
      scheduleFlashClear(1500);
      return;
    }
    clearFlash();
  }, delayMs);
}

export function flash(msg, isErr = false) {
  const alert = $("flash-error");
  if (alert) {
    if (isErr && msg) {
      alert.innerHTML = `<span class="flash-msg">${esc(msg)}</span><button type="button" class="flash-close" aria-label="Dismiss error" title="Dismiss">×</button>`;
      alert.querySelector(".flash-close")?.addEventListener("click", (e) => {
        e.stopPropagation();
        S.flashHover = false;
        clearFlash();
      });
    } else {
      alert.innerHTML = "";
    }
  }
  S.flashText = msg;
  S.flashIsErr = isErr;
  scheduleFlashClear(isErr ? 8000 : 2000);
  renderFooter();
}

export function isTransientFetchErr(err) {
  const msg = String((err && err.message) || err || "").toLowerCase();
  return msg.includes("failed to fetch") || msg.includes("networkerror") || msg.includes("load failed") || msg.includes("network request failed");
}

export async function api(path, opts = {}) {
  const res = await fetch(path, {
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", ...(opts.headers || {}) },
    ...opts,
  });
  const data = await res.json().catch(() => ({}));
  if (res.status === 401 && path !== "/api/v1/auth" && path !== "/api/v1/health") {
    showAuthGate(S.authMethods);
  }
  if (!res.ok) throw new Error(data.error || ("HTTP " + res.status));
  return data;
}

export function colWidth(key) {
  if (S.colWidths[key]) return S.colWidths[key];
  return (COL_BY_KEY[key] || { width: 12 }).width;
}

export function colLabel(key) {
  if (key.startsWith("tag:")) return key.slice(4);
  const c = COL_BY_KEY[key];
  if (!c) return key;
  if (key === "opened" && colWidth(key) < 12) return "Opened";
  return c.label;
}

export function humanTok(n) {
  if (!n) return "0";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (n >= 1e3) return Math.round(n / 1e3) + "K";
  return String(n);
}

export function costStr(s) {
  if (!s.has_cost || s.cost <= 0) return "-";
  if (s.cost >= 1000) return "$" + (s.cost / 1000).toFixed(1) + "k";
  if (s.cost >= 10) return "$" + s.cost.toFixed(0);
  return "$" + s.cost.toFixed(2);
}

export function costShort(c) {
  if (c >= 1000) return "$" + (c / 1000).toFixed(1) + "k";
  if (c >= 1) return "$" + c.toFixed(0);
  return "$" + c.toFixed(2);
}

export function ageOf(iso) {
  if (!iso) return "";
  const ms = Date.now() - new Date(iso).getTime();
  if (isNaN(ms) || ms < 0) return "now";
  const sec = Math.floor(ms / 1000);
  if (sec < 60) return sec < 5 ? "now" : sec + "s";
  const min = Math.floor(sec / 60);
  if (min < 60) return min + "m";
  const hr = Math.floor(min / 60);
  if (hr < 24) return hr + "h";
  const day = Math.floor(hr / 24);
  if (day < 30) return day + "d";
  const mo = Math.floor(day / 30);
  if (mo < 12) return mo + "mo";
  return Math.floor(mo / 12) + "y";
}

export function ageClass(iso) {
  if (!iso) return "c-dim";
  const ms = Date.now() - new Date(iso).getTime();
  if (ms < 3600 * 1000) return "c-green";
  if (ms < 86400 * 1000) return "";
  if (ms < 7 * 86400 * 1000) return "c-dim";
  return "c-dimmer";
}

export function shortModel(m) {
  if (!m) return "?";
  return m.replace(/^claude-/, "").replace(/-\d{8}$/, "");
}

export function tildeTail(dir, maxLen) {
  if (!dir) return "";
  let d = dir.replace(/^\/Users\/[^/]+/, "~").replace(/^\/home\/[^/]+/, "~");
  if (maxLen && d.length > maxLen) {
    d = "…" + d.slice(d.length - maxLen + 1);
  }
  return d;
}

export function sessionKey(s) {
  return s ? (s.key || (s.host ? `${s.host}/${s.id}` : s.id)) : "";
}

export function sessionHost(s) {
  const key = sessionKey(s);
  return s?.host || (key?.includes("/") ? key.split("/")[0] : "");
}

export function sessionPath(s, suffix = "") {
  const peer = sessionHost(s);
  const key = sessionKey(s);
  const rawId = peer && key.startsWith(peer + "/") ? key.slice(peer.length + 1) : (s?.id || key);
  const host = peer ? `${suffix.includes("?") ? "&" : "?"}host=${encodeURIComponent(peer)}` : "";
  return `/api/v1/sessions/${encodeURIComponent(rawId)}${suffix}${host}`;
}

export function canInteractSession(s) {
  if (!sessionKey(s)) return false;
  if (S.readOnly) {
    flash("read-only mode", true);
    return false;
  }
  return true;
}

export function canMutateSession(s) {
  if (!sessionKey(s)) return false;
  if (S.readOnly) {
    flash("read-only mode", true);
    return false;
  }
  return true;
}

export function canMutateLocalSession(s) {
  if (!sessionKey(s)) return false;
  if (S.readOnly) flash("read-only mode", true);
  else if (sessionHost(s)) flash("This action is only available for local multiplexer Sessions", true);
  else return true;
  return false;
}

export function sessionEventTime(s) {
  return Math.max(Date.parse(s.last) || 0, Date.parse(s.stopped_at) || 0, Date.parse(s.terminal_at) || 0);
}

export function attentionLevel(s) {
  const needs = s.waiting === "input" || s.waiting === "auth";
  if (!needs && s.activity === "working") return 0;
  if (s.unread === false) return 0;
  if (!needs && s.unread !== true && !(s.done || s.failed || s.waiting === "done")) return 0;
  const ack = S.ackedAt[sessionKey(s)];
  const last = sessionEventTime(s);
  if (ack && ack >= last && (last > 0 || s.unread !== true)) return 0;
  if (s.unread === true) return needs ? 2 : 1;
  if (Date.parse(s.last_opened) >= last) return 0;
  return needs ? 2 : 1;
}

export function displayName(s) {
  return s.name || s.title || "(no title)";
}

export function harnessClass(h) {
  const k = (h || "").toLowerCase();
  if (["claude", "pi", "codex", "opencode", "grok", "agy", "antigravity"].includes(k)) return "h-" + k;
  return "c-cyan";
}

export function statusRank(s) {
  if (s.waiting) return 0;
  if (s.failed) return 1;
  if (s.done) return 2;
  if (s.activity === "working") return 3;
  if (s.state === "live") return 4;
  if (s.state === "crash") return 5;
  return 6;
}

export function statusHTML(s, context = "row") {
  const forFooter = context !== "row";
  if (s.waiting === "input") return `<span class="c-red-b">${forFooter ? "needs input" : "needs you"}</span>`;
  if (s.waiting === "auth") return `<span class="c-yellow-b">needs auth</span>`;
  if (s.waiting === "done") return `<span class="c-green-b">${forFooter ? "✓ review ready" : "✓ review"}</span>`;
  if (s.waiting === "children") return `<span class="c-cyan-b">waiting</span>`;
  if (s.failed) return `<span class="c-red-b">${forFooter ? "failed" : "✗ failed"}</span>`;
  if (s.done) return `<span class="c-cyan-b">${forFooter ? "done" : "✓ done"}</span>`;
  if (s.activity === "working") {
    const sp = context === "pane" ? `<span class="spin-glyph">${SPINNER[S.frame]}</span> ` : "";
    return `<span class="c-green">${sp}working</span>`;
  }
  if (s.state === "live") return `<span class="c-dim">idle</span>`;
  if (s.state === "crash") return `<span class="${forFooter ? "c-red-b" : "c-yellow-b"}">${forFooter ? "crashed" : "crash"}</span>`;
  return forFooter ? `<span class="c-dim">inactive</span>` : "";
}

export function cellPlainText(colKey, s) {
  switch (colKey) {
    case "host": return s.host || "";
    case "status": return s.waiting || (s.failed ? "failed" : s.done ? "done" : s.activity === "working" ? "working" : s.state === "live" ? "idle" : s.state || "");
    case "lifecycle": return s.display_phase || "";
    case "archived": return s.archived ? "yes" : "";
    case "harness": return s.store ? s.harness + "·" + s.store : (s.harness || "");
    case "state": return s.state || "";
    case "spin": return cellTooltip("spin", s);
    case "activity": return s.waiting || s.activity || "";
    case "yolo": return s.yolo ? "yolo bypass" : "";
    case "name": return displayName(s);
    case "run": return s.group || "";
    case "tags": return (s.labels || []).join(" ");
    case "model": return shortModel(s.model);
    case "effort": return s.effort || "";
    case "opened": return s.last_opened ? ageOf(s.last_opened) : "?";
    case "age": return ageOf(s.last || s.created);
    case "ctx": return (s.has_ctx || s.ctx_pct > 0 || (s.ctx_tok > 0 && s.ctx_window > 0)) ? (s.ctx_pct || 0) + "%" : "";
    case "ctx_ratio": return (s.ctx_tok && s.ctx_window) ? `${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)}` : "";
    case "cost": return costStr(s);
    case "tokens": return (s.in_tok || s.out_tok) ? `${humanTok(s.in_tok)}/${humanTok(s.out_tok)}` : "-";
    case "dir": return tildeTail(s.dir, 0);
    case "win": return s.locator || s.location_path || "";
    case "title": return s.title || "(no title)";
    case "id": return (s.id || "").slice(0, 8);
    default:
      if (colKey.startsWith("tag:")) {
        const key = colKey.slice(4);
        const eqPref = key + "=";
        const colPref = key + ":";
        const hit = (s.labels || []).find((l) => l.startsWith(eqPref) || l.startsWith(colPref));
        return hit ? hit.slice(key.length + 1) : "";
      }
      return "";
  }
}

export function cellHTML(colKey, s, w) {
  switch (colKey) {
    case "host": return esc(s.host || "");
    case "status": return statusHTML(s);
    case "lifecycle": {
      const p = s.display_phase || "";
      const cls = p.includes("working") ? "c-green-b" : p.includes("waiting") || p.includes("done") ? "c-cyan-b" : p === "crashed" ? "c-yellow-b" : "c-dim";
      return `<span class="${cls}">${esc(p)}</span>`;
    }
    case "archived": return s.archived ? `<span class="c-dim">yes</span>` : "";
    case "harness": {
      const st = s.store ? `<span class="h-store">·${esc(s.store)}</span>` : "";
      return `<span class="h-badge ${harnessClass(s.harness)}">${esc(s.harness || "")}${st}</span>`;
    }
    case "state": {
      if (s.state === "live") return `<span class="c-green-b">live</span>`;
      if (s.state === "crash") return `<span class="c-yellow-b">crash</span>`;
      return "";
    }
    case "spin": {
      const level = attentionLevel(s);
      if (level) return `<span class="attn-dot ${level === 2 ? "red" : "yellow"}"></span>`;
      return s.activity === "working" ? `<span class="c-green-b spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span>` : "";
    }
    case "activity": return statusHTML(s);
    case "yolo": return s.yolo ? `<span class="c-yolo">☠︎</span>` : "";
    case "name": return esc(displayName(s));
    case "run": return esc(s.group || "");
    case "tags": return (s.labels || []).map((l) => `<span class="pv-tag-chip">${esc(l)}</span>`).join(" ");
    case "model": {
      const m = shortModel(s.model);
      return m === "?" ? `<span class="c-dim">?</span>` : esc(m);
    }
    case "effort": return esc(s.effort || "");
    case "opened": return `<span class="c-dim">${esc(s.last_opened ? ageOf(s.last_opened) : "?")}</span>`;
    case "age": {
      const ts = s.last || s.created;
      return `<span class="${ageClass(ts)}">${esc(ageOf(ts) || "?")}</span>`;
    }
    case "ctx": {
      if (!(s.has_ctx || s.ctx_pct > 0 || (s.ctx_tok > 0 && s.ctx_window > 0))) return "";
      const pct = s.ctx_pct || 0;
      const cls = pct >= 85 ? "c-red-b" : pct >= 60 ? "c-yellow" : "";
      return `<span class="${cls}">${pct}%</span>`;
    }
    case "ctx_ratio": {
      if (!s.ctx_tok || !s.ctx_window) return "";
      const pct = Math.min(100, Math.round((s.ctx_tok * 100) / s.ctx_window));
      const cls = pct >= 85 ? "c-red-b" : pct >= 60 ? "c-yellow" : "";
      return `<span class="${cls}">${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)}</span>`;
    }
    case "cost": {
      const txt = costStr(s);
      const cls = (!s.has_cost || s.cost <= 0) ? "c-dim" : s.cost >= 100 ? "c-yellow-b" : s.cost >= 10 ? "c-yellow" : "";
      return `<span class="${cls}">${esc(txt)}</span>`;
    }
    case "tokens": {
      if (!s.in_tok && !s.out_tok) return `<span class="c-dim">-</span>`;
      return `<span class="c-dim">${humanTok(s.in_tok)}</span>/${humanTok(s.out_tok)}`;
    }
    case "dir": {
      const d = tildeTail(s.dir, w);
      if (s.dir && s.dir_exists === false) return `<span class="c-yellow-b">!${esc(d)}</span>`;
      return esc(d);
    }
    case "win": return `<span class="c-cyan">${esc(s.locator || s.location_path || "")}</span>`;
    case "title": return esc(s.title || "");
    case "id": return `<span class="c-dim">${esc((s.id || "").slice(0, 8))}</span>`;
    default:
      if (colKey.startsWith("tag:")) return esc(cellPlainText(colKey, s));
      return "";
  }
}


export const TABULAR_COLS = new Set(["age", "opened", "ctx", "ctx_ratio", "cost", "tokens", "id"]);
export const LOC_ICONS = {
  all: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="6"/><path d="M2 8h12M8 2a9 9 0 0 1 0 12M8 2a9 9 0 0 0 0 12"/></svg>`,
  live: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6"><circle cx="8" cy="8" r="3" fill="currentColor"/><circle cx="8" cy="8" r="6" opacity="0.45"/></svg>`,
  parent: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2" y="2.5" width="12" height="11" rx="2"/><path d="M2 6h12M7 6v7.5"/></svg>`,
  target: `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2.5" y="3" width="11" height="10" rx="2"/><path d="M5 7l2 1.8L5 10.6M8.5 10.6h2.5"/></svg>`,
  none: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="5.5" stroke-dasharray="2.5 2.5"/></svg>`,
};

export function colWidthPx(key) {
  return Math.round(colWidth(key) * 7.8 + 16);
}

export function cellTooltip(colKey, s) {
  switch (colKey) {
    case "host": return s.host ? `Host: ${s.host}` : "Local host";
    case "status": {
      const st = cellPlainText("status", s);
      return `Status: ${st || "inactive"}`;
    }
    case "lifecycle": return s.display_phase ? `Lifecycle phase: ${s.display_phase}` : "";
    case "archived": return s.archived ? "Archived session (D to restore)" : "Active session";
    case "harness": return `Agent harness: ${s.harness || "unknown"}${s.store ? ` (store: ${s.store})` : ""}`;
    case "state": return `Session state: ${s.state || "stopped"}`;
    case "spin": {
      const level = attentionLevel(s);
      if (level === 2) return s.waiting === "auth" ? "Needs authorization" : "Needs your input";
      if (level === 1) return s.failed ? "Unread failure" : "Unread update";
      return s.activity === "working" ? "Agent is actively working" : "";
    }
    case "activity": return `Activity: ${cellPlainText("activity", s) || "idle"}`;
    case "yolo": return s.yolo ? "YOLO permission bypass enabled (press Y to toggle)" : "Standard permissions (press Y to toggle YOLO)";
    case "name": return displayName(s) + (s.title && s.name && s.title !== s.name ? `\nTitle: ${s.title}` : "");
    case "run": return s.group ? `Run group: ${s.group}` : "";
    case "tags": return (s.labels && s.labels.length) ? `Tags: ${s.labels.join(", ")}` : "";
    case "model": return s.model ? `Model: ${s.model}` : "Model unknown";
    case "effort": return s.effort ? `Reasoning effort: ${s.effort}` : "";
    case "opened": return s.last_opened ? `Last opened: ${new Date(s.last_opened).toLocaleString()}` : "Never opened via ax";
    case "age": {
      const ts = s.last || s.created;
      return ts ? `Last activity: ${new Date(ts).toLocaleString()}` : "";
    }
    case "ctx":
    case "ctx_ratio": {
      const hasCtx = Boolean(s.has_ctx || s.ctx_pct > 0 || (s.ctx_tok > 0 && s.ctx_window > 0));
      if (!hasCtx && !s.ctx_tok) return "";
      const pct = hasCtx ? `${s.ctx_pct || 0}%` : "";
      return `Context window: ${pct}${s.ctx_tok && s.ctx_window ? ` (${humanTok(s.ctx_tok)} / ${humanTok(s.ctx_window)} tokens)` : ""}`.trim();
    }
    case "cost": return s.has_cost ? `Total cost: $${s.cost.toFixed(4)}` : "No cost reported";
    case "tokens": return (s.in_tok || s.out_tok) ? `Tokens: ${s.in_tok.toLocaleString()} in / ${s.out_tok.toLocaleString()} out` : "No token usage reported";
    case "dir": return s.dir ? `Directory: ${s.dir}${s.dir_exists === false ? " (missing on disk)" : ""}` : "";
    case "win": return (s.location_path || s.locator) ? `Target Location: ${s.location_path || s.locator}` : "No active mux Target";
    case "title": return s.title || "(no title)";
    case "id": return `Session ID: ${s.id || ""} (press y to copy)`;
    default: {
      const txt = cellPlainText(colKey, s);
      return txt ? `${colLabel(colKey)}: ${txt}` : "";
    }
  }
}


export function renderMarkdown(raw, highlightQ) {
  if (window.AXMarkdown && typeof window.AXMarkdown.render === "function") {
    return window.AXMarkdown.render(raw, highlightQ || "");
  }
  return `<p class="md-p">${applyHighlight(String(raw || ""), highlightQ)}</p>`;
}

export function applyHighlight(text, q) {
  if (!q) return esc(text);
  const low = text.toLowerCase();
  const ql = q.toLowerCase();
  let res = "", pos = 0, idx;
  while ((idx = low.indexOf(ql, pos)) !== -1) {
    res += esc(text.slice(pos, idx)) + `<mark class="pv-hit">${esc(text.slice(idx, idx + ql.length))}</mark>`;
    pos = idx + ql.length;
  }
  return res + esc(text.slice(pos));
}


export function turnsSignature(turns) {
  if (!turns || !turns.length) return "0";
  const last = turns[turns.length - 1];
  const txt = String(last.Text || last.text || "");
  return `${turns.length}|${txt.length}|${txt.slice(-48)}|${last.Time || last.time || ""}`;
}


export function serializeLocation(loc) {
  if (!loc || typeof loc !== "object") return {};
  const out = {};
  if (loc.instance) out.instance = String(loc.instance);
  if (loc.session_id) out.session_id = String(loc.session_id);
  if (loc.session) out.session = String(loc.session);
  if (loc.window_id) out.window_id = String(loc.window_id);
  if (loc.window) out.window = String(loc.window);
  return out;
}

export function isSafeAuthURL(u) {
  const s = String(u || "").trim();
  return /^https?:\/\//i.test(s) || /^\/(?!\/)/.test(s);
}


export function stripCompositeJS(v) {
  const s = String(v || "");
  const idx = s.indexOf("::");
  return idx >= 0 ? s.slice(idx + 2) : s;
}

export function initThemeAndViewport(onMobileChange) {
  if (S.theme === "light") document.documentElement.setAttribute("data-theme", "light");
  syncThemeMeta();
  syncVisualViewport();
  if (window.visualViewport) {
    window.visualViewport.addEventListener("resize", syncVisualViewport);
    window.visualViewport.addEventListener("scroll", syncVisualViewport);
  }
  window.addEventListener("resize", syncVisualViewport);
  MOBILE_MQ.addEventListener("change", () => {
    setMobileDrawer(false);
    const sl = $("sessions-list");
    if (sl) sl._lastHTML = null;
    if (onMobileChange) onMobileChange();
  });
  
  // Restore persisted split/sidebar geometry.
  try {
    const saved = JSON.parse(localStorage.getItem("ax_ui_splits") || "null");
    if (saved && typeof saved === "object") {
      if (Number.isFinite(saved.stackedSplit)) S.stackedSplit = Math.max(15, Math.min(85, Math.round(saved.stackedSplit)));
      if (Number.isFinite(saved.sideSplit)) S.sideSplit = Math.max(20, Math.min(80, Math.round(saved.sideSplit)));
      if (Number.isFinite(saved.sidebarWidthCh)) S.sidebarWidthCh = Math.max(14, Math.min(60, Math.round(saved.sidebarWidthCh)));
    }
  } catch {}
}


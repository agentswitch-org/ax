(function() {
  "use strict";

  const $ = (id) => document.getElementById(id);

  // Full AX column registry matching internal/view/view.go
  const COL_REGISTRY = [
    { key: "host",      label: "Host",        width: 8,  desc: false, help: "machine the session runs on" },
    { key: "status",    label: "Status",      width: 10, desc: false, help: "merged status: needs-you / working / crashed" },
    { key: "lifecycle", label: "Life",        width: 13, desc: false, help: "working-live / waiting-live / done-resident / concluded" },
    { key: "archived",  label: "Arch",        width: 4,  desc: false, help: "archived session marker" },
    { key: "harness",   label: "Harness",     width: 11, desc: false, help: "agent tool (claude, codex, agy, ...)" },
    { key: "state",     label: "State",       width: 5,  desc: false, help: "live / idle / crashed marker" },
    { key: "spin",      label: "",            width: 1,  desc: false, help: "activity spinner" },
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
    { key: "win",       label: "Target",      width: 14, desc: false, help: "mux address of the session pane" },
    { key: "title",     label: "Title",       width: 60, desc: false, help: "latest turn summary" },
    { key: "id",        label: "ID",          width: 8,  desc: false, help: "session id (first 8 chars)" },
  ];
  const COL_BY_KEY = Object.fromEntries(COL_REGISTRY.map((c) => [c.key, c]));

  const DEFAULT_KEYS = {
    locations: ["B"], focus_locations: ["H"], layout: ["|"], reset_view: ["ctrl-r"],
    down: ["j"], up: ["k"], top: ["g"], bottom: ["G"], half_down: ["d"], half_up: ["u"],
    preview_down: ["J"], preview_up: ["K"], preview_half_down: ["ctrl-d"], preview_half_up: ["ctrl-u"],
    preview_top: ["ctrl-g"], preview_bottom: ["ctrl-e"], next_match: ["n"], prev_match: ["N"],
    col_prev: ["h", "left"], col_next: ["l", "right"], sort: ["s"], col_expand: ["z"],
    col_narrow: ["["], col_widen: ["]"], scope: ["t"], group_by: ["b"], columns: ["\\"],
    fold: ["space"], collapse_all: ["-"], expand_all: ["="], filter: ["i"], filter_col: ["I"],
    yank: ["y"], search: ["/"], mark: ["V"], visual: ["v"], label: ["T"], rename: ["R"],
    toggle_archived: ["D"], move: ["M"], toggle_closed: ["o"], open_window: ["O"],
    open_args: ["E"], kill: ["x"], permissions: ["Y"], new: ["c"], new_args: ["C"],
    quit: ["q"], help: ["?"],
  };

  const STATE_CYCLE = ["all", "live", "needs you", "working", "idle", "archived"];
  const GROUP_CYCLE = ["none", "harness", "dir", "location", "model", "run", "state"];
  const SPINNER = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];

  const S = {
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

    // Spatial AX Target Canvas state (multi-pane Mux Target Location)
    target: null, // { layout, activePaneId, paneModes, paneTurns, ptyMap, tileEls, prefix, prefixTimer, resizeUntil, pollTimer, layoutRefreshing, dormantSession }
    openSeq: 0,
    lastEntered: null, // { kind: "session", id } | { kind: "location", loc, label }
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
    columns: ["harness", "name", "dir", "age", "ctx", "win"],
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
    selectedSessionId: "",
    lastScrolledCursor: -1,
    lastScrolledLocKey: "",
    lastSessClick: { key: "", at: 0 },
    lastLocClick: { key: "", at: 0 },
    pointerDown: false,
    pointerHoldUntil: 0,
    pendingRecompute: false,
    pendingRecomputeTimer: null,
    stateFilter: "all",
    groupBy: "none",
    collapsedGroups: new Set(),
    marks: new Set(),
    visualAnchor: -1,

    // Filter / Content Search
    mode: "normal", // "normal" | "filter" | "filter_col" | "search"
    committedMode: "", // "" | "filter" | "filter_col" | "search"
    filterColKey: "",
    query: "",
    searchHits: null, // Set of session IDs from /api/v1/search
    searchTimer: null,

    // Preview & matches
    previewId: "",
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

  const MOBILE_MQ = window.matchMedia("(max-width: 768px)");
  const isMobile = () => MOBILE_MQ.matches;

  function syncThemeMeta() {
    const meta = $("meta-theme-color");
    if (meta) meta.setAttribute("content", S.theme === "light" ? "#eceff4" : "#171a21");
  }

  if (S.theme === "light") document.documentElement.setAttribute("data-theme", "light");
  syncThemeMeta();

  function setMobileDrawer(open) {
    S.mobileDrawerOpen = !!open && isMobile();
    const pane = $("locations-pane");
    const bd = $("loc-drawer-backdrop");
    if (pane) pane.classList.toggle("drawer-open", S.mobileDrawerOpen);
    if (bd) bd.hidden = !S.mobileDrawerOpen;
  }

  function syncVisualViewport() {
    const h = window.visualViewport ? Math.round(window.visualViewport.height) : window.innerHeight;
    if (h > 0) document.documentElement.style.setProperty("--vvh", h + "px");
  }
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
    render();
    if (S.target) renderTargetCanvas();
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
  function saveSplits() {
    try {
      localStorage.setItem("ax_ui_splits", JSON.stringify({
        stackedSplit: S.stackedSplit,
        sideSplit: S.sideSplit,
        sidebarWidthCh: S.sidebarWidthCh,
      }));
    } catch {}
  }

  function saveLocCollapsed() {
    try {
      localStorage.setItem("ax_loc_collapsed", JSON.stringify(Array.from(S.locCollapsed)));
    } catch {}
  }

  function toggleLocParentFold(parentKey) {
    if (!parentKey) return;
    if (S.locCollapsed.has(parentKey)) S.locCollapsed.delete(parentKey);
    else S.locCollapsed.add(parentKey);
    saveLocCollapsed();
    recomputeAndRender();
  }

  function setAllLocParentsCollapsed(collapse) {
    if (!collapse) {
      S.locCollapsed.clear();
    } else {
      for (const r of (S.allLocRows || [])) {
        if (r.kind === "parent" && r.childCount > 0) S.locCollapsed.add(r.parentKey);
      }
    }
    saveLocCollapsed();
    recomputeAndRender();
  }

  function themeToggleIconSVG() {
    return S.theme === "light"
      ? `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>`
      : `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>`;
  }

  // --- Utilities ---
  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({
      "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
    }[c]));
  }

  function normKeyEvent(e) {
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

  function buildKeymap(serverKeys) {
    const src = { ...DEFAULT_KEYS, ...(serverKeys || {}) };
    const k2a = {};
    const a2k = {};
    for (const [act, ks] of Object.entries(src)) {
      if (!Array.isArray(ks)) continue;
      a2k[act] = ks;
      for (const k of ks) {
        const nk = k === " " ? "space" : k;
        k2a[nk] = act;
      }
    }
    S.keyToAction = k2a;
    S.actionToKeys = a2k;
  }

  function keyFor(act, fallback = "") {
    const ks = S.actionToKeys[act];
    return ks && ks.length ? ks[0] : fallback;
  }

  function flash(msg, isErr = false) {
    S.flashText = msg;
    S.flashIsErr = isErr;
    clearTimeout(S.flashTimer);
    S.flashTimer = setTimeout(() => {
      S.flashText = "";
      S.flashIsErr = false;
      renderFooter();
    }, isErr ? 4000 : 1600);
    renderFooter();
  }

  function isTransientFetchErr(err) {
    const msg = String((err && err.message) || err || "").toLowerCase();
    return msg.includes("failed to fetch") || msg.includes("networkerror") || msg.includes("load failed") || msg.includes("network request failed");
  }

  async function api(path, opts = {}) {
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

  function colWidth(key) {
    if (S.colWidths[key]) return S.colWidths[key];
    return (COL_BY_KEY[key] || { width: 12 }).width;
  }

  function colLabel(key) {
    if (key.startsWith("tag:")) return key.slice(4);
    const c = COL_BY_KEY[key];
    if (!c) return key;
    if (key === "opened" && colWidth(key) < 12) return "Opened";
    return c.label;
  }

  function humanTok(n) {
    if (!n) return "0";
    if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
    if (n >= 1e3) return Math.round(n / 1e3) + "K";
    return String(n);
  }

  function costStr(s) {
    if (!s.has_cost || s.cost <= 0) return "-";
    if (s.cost >= 1000) return "$" + (s.cost / 1000).toFixed(1) + "k";
    if (s.cost >= 10) return "$" + s.cost.toFixed(0);
    return "$" + s.cost.toFixed(2);
  }

  function costShort(c) {
    if (c >= 1000) return "$" + (c / 1000).toFixed(1) + "k";
    if (c >= 1) return "$" + c.toFixed(0);
    return "$" + c.toFixed(2);
  }

  function ageOf(iso) {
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

  function ageClass(iso) {
    if (!iso) return "c-dim";
    const ms = Date.now() - new Date(iso).getTime();
    if (ms < 3600 * 1000) return "c-green";
    if (ms < 86400 * 1000) return "";
    if (ms < 7 * 86400 * 1000) return "c-dim";
    return "c-dimmer";
  }

  function shortModel(m) {
    if (!m) return "?";
    return m.replace(/^claude-/, "").replace(/-\d{8}$/, "");
  }

  function tildeTail(dir, maxLen) {
    if (!dir) return "";
    let d = dir.replace(/^\/Users\/[^/]+/, "~").replace(/^\/home\/[^/]+/, "~");
    if (maxLen && d.length > maxLen) {
      d = "…" + d.slice(d.length - maxLen + 1);
    }
    return d;
  }

  function displayName(s) {
    return s.name || s.title || "(no title)";
  }

  function harnessClass(h) {
    const k = (h || "").toLowerCase();
    if (["claude", "pi", "codex", "opencode", "grok", "agy", "antigravity"].includes(k)) return "h-" + k;
    return "c-cyan";
  }

  function statusRank(s) {
    if (s.waiting) return 0;
    if (s.failed) return 1;
    if (s.done) return 2;
    if (s.activity === "working") return 3;
    if (s.state === "live") return 4;
    if (s.state === "crash") return 5;
    return 6;
  }

  function statusHTML(s, forFooter = false) {
    if (s.waiting === "input") return `<span class="c-red-b">${forFooter ? "needs input" : "needs you"}</span>`;
    if (s.waiting === "auth") return `<span class="c-yellow-b">needs auth</span>`;
    if (s.waiting === "done") return `<span class="c-green-b">${forFooter ? "✓ review ready" : "✓ review"}</span>`;
    if (s.waiting === "children") return `<span class="c-cyan-b">waiting</span>`;
    if (s.failed) return `<span class="c-red-b">${forFooter ? "failed" : "✗ failed"}</span>`;
    if (s.done) return `<span class="c-cyan-b">${forFooter ? "done" : "✓ done"}</span>`;
    if (s.activity === "working") {
      const sp = forFooter ? `<span class="spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span> ` : "";
      return `<span class="c-green">${sp}working</span>`;
    }
    if (s.state === "live") return `<span class="c-dim">idle</span>`;
    if (s.state === "crash") return `<span class="${forFooter ? "c-red-b" : "c-yellow-b"}">${forFooter ? "crashed" : "crash"}</span>`;
    return forFooter ? `<span class="c-dim">inactive</span>` : "";
  }

  function cellPlainText(colKey, s) {
    switch (colKey) {
      case "host": return s.host || "";
      case "status": return s.waiting || (s.failed ? "failed" : s.done ? "done" : s.activity === "working" ? "working" : s.state === "live" ? "idle" : s.state || "");
      case "lifecycle": return s.display_phase || "";
      case "archived": return s.archived ? "yes" : "";
      case "harness": return s.store ? s.harness + "·" + s.store : (s.harness || "");
      case "state": return s.state || "";
      case "spin": return s.activity === "working" ? SPINNER[S.frame % SPINNER.length] : "";
      case "activity": return s.waiting || s.activity || "";
      case "yolo": return s.yolo ? "yolo bypass" : "";
      case "name": return displayName(s);
      case "run": return s.group || "";
      case "tags": return (s.labels || []).join(" ");
      case "model": return shortModel(s.model);
      case "effort": return s.effort || "";
      case "opened": return s.last_opened ? ageOf(s.last_opened) : "?";
      case "age": return ageOf(s.last || s.created);
      case "ctx": return s.ctx_pct ? s.ctx_pct + "%" : "";
      case "ctx_ratio": return (s.ctx_tok && s.ctx_window) ? `${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)}` : "";
      case "cost": return costStr(s);
      case "tokens": return (s.in_tok || s.out_tok) ? `${humanTok(s.in_tok)}/${humanTok(s.out_tok)}` : "-";
      case "dir": return tildeTail(s.dir, 0);
      case "win": return s.locator || s.location_path || "";
      case "title": return s.title || "(no title)";
      case "id": return (s.id || "").slice(0, 8);
      default:
        if (colKey.startsWith("tag:")) {
          const pref = colKey.slice(4) + ":";
          const hit = (s.labels || []).find((l) => l.startsWith(pref));
          return hit ? hit.slice(pref.length) : "";
        }
        return "";
    }
  }

  function cellHTML(colKey, s, w) {
    switch (colKey) {
      case "host": return esc(s.host || "");
      case "status": return statusHTML(s, false);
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
      case "spin": return s.activity === "working" ? `<span class="c-green-b spin-glyph">${SPINNER[0]}</span>` : "";
      case "activity": return statusHTML(s, false);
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
        if (!s.ctx_pct) return "";
        const cls = s.ctx_pct >= 85 ? "c-red-b" : s.ctx_pct >= 60 ? "c-yellow" : "";
        return `<span class="${cls}">${s.ctx_pct}%</span>`;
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

  // --- Locations Model (matching internal/finder/locations.go) ---
  function buildLocationRows() {
    const snap = S.snap;
    const locs = (snap && snap.locations) || [];
    const sessions = (snap && snap.sessions) || [];

    // Map unread/attention by location_key and parent_key
    const attnByLoc = {};
    const attnByParent = {};
    const locObjByKey = {};
    for (const l of locs) locObjByKey[l.key] = l;
    for (const s of sessions) {
      if (s.archived) continue;
      const lvl = (s.waiting === "input" || s.waiting === "auth") ? 2 : (s.done || s.failed) ? 1 : 0;
      if (!lvl || !s.location_key) continue;
      attnByLoc[s.location_key] = Math.max(attnByLoc[s.location_key] || 0, lvl);
      const l = locObjByKey[s.location_key];
      if (l) attnByParent[l.parent_key] = Math.max(attnByParent[l.parent_key] || 0, lvl);
    }

    const parents = new Map();
    const children = new Map();
    for (const l of locs) {
      if (!l.session_id) continue;
      if (S.locHideClosed && !l.live) continue;
      if (S.muxFilter) {
        const owner = (l.instance || "").includes("::") ? l.instance.split("::")[0] : (snap.mux || "");
        if (owner !== S.muxFilter) continue;
      }
      if (!l.window_id) {
        if (!parents.has(l.parent_key) || (!parents.get(l.parent_key).live && l.live)) {
          parents.set(l.parent_key, { ...l, isParent: true });
        }
        continue;
      }
      const list = children.get(l.parent_key) || [];
      list.push(l);
      children.set(l.parent_key, list);
      if (!parents.has(l.parent_key) || (!parents.get(l.parent_key).live && l.live)) {
        parents.set(l.parent_key, {
          key: l.parent_key, parent_key: l.parent_key, instance: l.instance,
          session_id: l.session_id, session: l.session || l.session_id,
          window_id: "", window: "", display_name: l.session || l.session_id,
          display_path: l.session || l.session_id, live: l.live, isParent: true,
        });
      }
    }

    const cmpLoc = (a, b) => {
      if (!!a.live !== !!b.live) return a.live ? -1 : 1;
      const an = (a.display_name || "").toLowerCase();
      const bn = (b.display_name || "").toLowerCase();
      let c = an < bn ? -1 : an > bn ? 1 : 0;
      if (S.locDesc) c = -c;
      return c || (a.key < b.key ? -1 : a.key > b.key ? 1 : 0);
    };

    const sortedParents = Array.from(parents.values()).sort(cmpLoc);
    const rows = [
      { kind: "all", key: "__all__", label: "All Locations", path: "All Locations", live: true },
      { kind: "live", key: "__live__", label: "Live Locations", path: "Live Locations", live: true },
    ];
    for (const p of sortedParents) {
      const kids = (children.get(p.parent_key) || []).sort(cmpLoc);
      const collapsed = kids.length > 0 && S.locCollapsed.has(p.parent_key);
      rows.push({
        kind: "parent", key: "parent:" + p.parent_key, parentKey: p.parent_key,
        label: p.session || p.session_id, path: p.session || p.session_id,
        live: p.live, closed: !p.live, loc: p, attn: attnByParent[p.parent_key] || 0,
        childCount: kids.length, collapsed,
      });
      kids.forEach((k, idx) => {
        rows.push({
          kind: "target", key: "loc:" + k.key, locKey: k.key, parentKey: k.parent_key,
          label: k.window || k.window_id, path: k.display_path,
          live: k.live, closed: !k.live, origin: !!k.origin, shellOnly: !!k.shell_only,
          lastChild: idx === kids.length - 1, loc: k, attn: attnByLoc[k.key] || 0,
          hiddenByFold: collapsed,
        });
      });
    }
    rows.push({ kind: "none", key: "__none__", label: "No Location", path: "No Location", live: true });

    S.allLocRows = rows;
    const q = S.locQuery.trim().toLowerCase();
    S.locRows = q
      ? rows.filter((r) => r.path.toLowerCase().includes(q) || r.label.toLowerCase().includes(q))
      : rows.filter((r) => !r.hiddenByFold);
    if (!S.locRows.some((r) => r.key === S.locSelectedKey)) {
      const hidden = rows.find((r) => r.key === S.locSelectedKey);
      if (hidden && hidden.parentKey && S.locRows.some((r) => r.key === "parent:" + hidden.parentKey)) {
        S.locSelectedKey = "parent:" + hidden.parentKey;
      } else {
        S.locSelectedKey = S.locRows.length ? S.locRows[0].key : "__all__";
      }
    }
  }

  function selectedLocRow() {
    return S.locRows.find((r) => r.key === S.locSelectedKey) || S.locRows[0] || { kind: "all", key: "__all__" };
  }

  function locIndex() {
    const i = S.locRows.findIndex((r) => r.key === S.locSelectedKey);
    return i >= 0 ? i : 0;
  }

  function selectLocByIndex(idx) {
    if (!S.locRows.length) return;
    idx = Math.max(0, Math.min(S.locRows.length - 1, idx));
    S.locSelectedKey = S.locRows[idx].key;
    recomputeAndRender();
  }

  // --- Sessions Filtering, Sorting & Grouping ---
  function recomputeRows() {
    buildLocationRows();
    const all = (S.snap && S.snap.sessions) || [];
    const locs = (S.snap && S.snap.locations) || [];
    const locByKey = Object.fromEntries(locs.map((l) => [l.key, l]));
    const selLoc = selectedLocRow();

    // Build agent-to-locations membership for stopped history rows
    const agentsInLoc = new Map();
    const agentsInParent = new Map();
    const agentsInLiveTargets = new Set();
    const agentsAnywhere = new Set();
    for (const l of locs) {
      const ids = new Set([...(l.agents || []), ...(l.latest || [])]);
      if (!ids.size) continue;
      for (const id of ids) {
        agentsAnywhere.add(id);
        if (l.live) agentsInLiveTargets.add(id);
      }
      agentsInLoc.set(l.key, ids);
      const pSet = agentsInParent.get(l.parent_key) || new Set();
      ids.forEach((id) => pSet.add(id));
      agentsInParent.set(l.parent_key, pSet);
    }

    const activeFilterMode = S.mode !== "normal" ? S.mode : S.committedMode;
    const q = S.query.trim().toLowerCase();

    let list = [];
    for (const s of all) {
      // State filter
      if (S.stateFilter === "archived") {
        if (!s.archived) continue;
      } else {
        if (s.archived) continue;
        if (S.stateFilter === "live" && s.state !== "live") continue;
        if (S.stateFilter === "needs you" && !s.waiting) continue;
        if (S.stateFilter === "working" && !(s.state === "live" && s.activity === "working")) continue;
        if (S.stateFilter === "idle" && !(s.state === "live" && s.activity !== "working" && !s.waiting)) continue;
      }

      // Optional multi-mux filter when multiple muxes are active
      if (S.muxFilter) {
        const sLoc = locByKey[s.location_key];
        const owner = sLoc && (sLoc.instance || "").includes("::")
          ? sLoc.instance.split("::")[0]
          : ((s.locator || "").includes(":") && (S.snap.active_muxes || []).includes((s.locator || "").split(":")[0]) ? s.locator.split(":")[0] : "");
        if (s.state === "live" && owner && owner !== S.muxFilter) continue;
        if (s.state !== "live" && !selLoc.locKey && selLoc.kind === "live") continue;
      }

      // Location filter
      let historyDim = false;
      if (selLoc.kind === "live") {
        if (s.state !== "live") {
          if (!S.locHideClosed && agentsInLiveTargets.has(s.id)) {
            historyDim = true;
          } else {
            continue;
          }
        }
      } else if (selLoc.kind === "none") {
        if (s.location_key || agentsAnywhere.has(s.id)) continue;
      } else if (selLoc.kind === "parent") {
        const sLoc = locByKey[s.location_key];
        const liveInParent = s.state === "live" && sLoc && sLoc.parent_key === selLoc.parentKey;
        const histInParent = (agentsInParent.get(selLoc.parentKey) || new Set()).has(s.id);
        if (!liveInParent) {
          if (!S.locHideClosed && histInParent) historyDim = true;
          else continue;
        }
      } else if (selLoc.kind === "target") {
        const liveInTarget = s.state === "live" && s.location_key === selLoc.locKey;
        const histInTarget = (agentsInLoc.get(selLoc.locKey) || new Set()).has(s.id);
        if (!liveInTarget) {
          if (!S.locHideClosed && histInTarget) historyDim = true;
          else continue;
        }
      }

      // Search / Filter query
      if (q) {
        if (activeFilterMode === "search") {
          if (S.searchHits && !S.searchHits.has(s.id)) continue;
        } else if (activeFilterMode === "filter_col" && S.filterColKey) {
          if (!cellPlainText(S.filterColKey, s).toLowerCase().includes(q)) continue;
        } else if (activeFilterMode === "filter") {
          const hay = [
            s.harness, s.name, s.title, s.dir, s.model, s.id,
            s.locator, s.location_path, s.group, (s.labels || []).join(" "), s.host
          ].join(" ").toLowerCase();
          if (!hay.includes(q)) continue;
        }
      }

      list.push({ s, historyDim });
    }

    // Sort by S.sortColKey / S.sortDesc
    const sortKey = S.sortColKey || "age";
    const desc = S.sortDesc;
    const val = (item) => {
      const s = item.s;
      switch (sortKey) {
        case "status": return statusRank(s);
        case "state": return s.state === "live" ? 0 : s.state === "crash" ? 1 : 2;
        case "activity": case "spin": return s.activity === "working" ? 0 : s.state === "live" ? 1 : 2;
        case "yolo": return s.yolo ? 0 : 1;
        case "archived": return s.archived ? 0 : 1;
        case "opened": return s.last_opened ? new Date(s.last_opened).getTime() : 0;
        case "age": return new Date(s.last || s.created || 0).getTime();
        case "ctx": return s.ctx_pct || 0;
        case "ctx_ratio": return s.ctx_window ? (s.ctx_tok / s.ctx_window) : 0;
        case "cost": return s.has_cost ? s.cost : -1;
        case "tokens": return (s.in_tok || 0) + (s.out_tok || 0);
        default: return cellPlainText(sortKey, s).toLowerCase();
      }
    };
    list.sort((a, b) => {
      const av = val(a), bv = val(b);
      let c = av < bv ? -1 : av > bv ? 1 : 0;
      if (desc) c = -c;
      return c || (a.s.id < b.s.id ? -1 : 1);
    });

    // Optional grouping
    if (S.groupBy === "none") {
      S.rows = list.map((it) => ({ kind: "session", s: it.s, historyDim: it.historyDim }));
    } else {
      const groups = new Map();
      for (const it of list) {
        const s = it.s;
        let gk = "(none)";
        if (S.groupBy === "harness") gk = s.harness || "(unknown)";
        else if (S.groupBy === "dir") gk = tildeTail(s.dir, 0) || "(no dir)";
        else if (S.groupBy === "location") gk = s.location_path || "(no location)";
        else if (S.groupBy === "model") gk = shortModel(s.model);
        else if (S.groupBy === "run") gk = s.group || "(no run)";
        else if (S.groupBy === "state") gk = s.waiting ? "needs you" : s.activity === "working" ? "working" : s.state || "stopped";
        const arr = groups.get(gk) || [];
        arr.push(it);
        groups.set(gk, arr);
      }
      const out = [];
      for (const [label, members] of groups.entries()) {
        let working = 0, waiting = 0, live = 0, cost = 0, latest = 0;
        for (const it of members) {
          if (it.s.waiting) waiting++;
          else if (it.s.activity === "working") working++;
          if (it.s.state === "live") live++;
          if (it.s.has_cost) cost += it.s.cost;
          const t = new Date(it.s.last || it.s.created || 0).getTime();
          if (t > latest) latest = t;
        }
        const collapsed = S.collapsedGroups.has(label);
        out.push({ kind: "group", label, count: members.length, working, waiting, live, cost, latest, collapsed });
        if (!collapsed) {
          for (const it of members) out.push({ kind: "session", s: it.s, historyDim: it.historyDim });
        }
      }
      S.rows = out;
    }

    // Preserve cursor on previously selected session if still visible
    if (S.selectedSessionId) {
      const idx = S.rows.findIndex((r) => r.kind === "session" && r.s.id === S.selectedSessionId);
      if (idx >= 0) S.cursor = idx;
    }
    if (S.rows.length === 0) {
      S.cursor = 0;
      S.selectedSessionId = "";
    } else {
      S.cursor = Math.max(0, Math.min(S.rows.length - 1, S.cursor));
      const cur = S.rows[S.cursor];
      if (cur.kind === "session") S.selectedSessionId = cur.s.id;
    }
  }

  function currentRow() {
    return S.rows[S.cursor] || null;
  }

  function currentSession() {
    const r = currentRow();
    return r && r.kind === "session" ? r.s : null;
  }

  function selectedSessionIDs() {
    const ids = new Set(S.marks);
    if (S.visualAnchor >= 0 && S.rows.length) {
      const lo = Math.min(S.visualAnchor, S.cursor);
      const hi = Math.max(S.visualAnchor, S.cursor);
      for (let i = lo; i <= hi; i++) {
        if (S.rows[i] && S.rows[i].kind === "session") ids.add(S.rows[i].s.id);
      }
    }
    if (!ids.size) {
      const cur = currentSession();
      if (cur) ids.add(cur.id);
    }
    return Array.from(ids);
  }

  function inVisual(i) {
    if (S.visualAnchor < 0) return false;
    const lo = Math.min(S.visualAnchor, S.cursor);
    const hi = Math.max(S.visualAnchor, S.cursor);
    return i >= lo && i <= hi;
  }

  // --- Rendering ---
  const TABULAR_COLS = new Set(["age", "opened", "ctx", "ctx_ratio", "cost", "tokens", "id"]);
  const LOC_ICONS = {
    all: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="6"/><path d="M2 8h12M8 2a9 9 0 0 1 0 12M8 2a9 9 0 0 0 0 12"/></svg>`,
    live: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6"><circle cx="8" cy="8" r="3" fill="currentColor"/><circle cx="8" cy="8" r="6" opacity="0.45"/></svg>`,
    parent: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2" y="2.5" width="12" height="11" rx="2"/><path d="M2 6h12M7 6v7.5"/></svg>`,
    target: `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2.5" y="3" width="11" height="10" rx="2"/><path d="M5 7l2 1.8L5 10.6M8.5 10.6h2.5"/></svg>`,
    none: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="5.5" stroke-dasharray="2.5 2.5"/></svg>`,
  };

  function colWidthPx(key) {
    return Math.round(colWidth(key) * 7.8 + 16);
  }

  function cellTooltip(colKey, s) {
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
      case "spin": return s.activity === "working" ? "Agent is actively working" : "";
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
      case "ctx_ratio":
        if (!s.ctx_pct && !s.ctx_tok) return "";
        return `Context window: ${s.ctx_pct ? s.ctx_pct + "%" : ""}${s.ctx_tok && s.ctx_window ? ` (${humanTok(s.ctx_tok)} / ${humanTok(s.ctx_window)} tokens)` : ""}`.trim();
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

  function renderMobileFilterBar() {
    const bar = $("mobile-filter-bar");
    if (!bar) return;
    const mob = isMobile();
    bar.hidden = !mob;
    if (!mob) return;

    const all = ((S.snap && S.snap.sessions) || []).filter((s) => !s.archived);
    const liveN = all.filter((s) => s.state === "live").length;
    const needN = all.filter((s) => s.waiting === "input" || s.waiting === "auth").length;
    const workN = all.filter((s) => s.state === "live" && s.activity === "working").length;

    const pills = [
      { key: "all", label: "All", count: all.length },
      { key: "live", label: "Live", count: liveN },
      ...(needN > 0 || S.stateFilter === "needs you" ? [{ key: "needs you", label: "Needs you", count: needN, alert: needN > 0 }] : []),
      { key: "working", label: "Working", count: workN },
      { key: "idle", label: "Idle", count: Math.max(0, liveN - workN) },
    ];
    const host = $("mobile-filter-pills");
    const html = pills.map((p) => {
      const act = S.stateFilter === p.key ? " active" : "";
      const al = p.alert ? " alert" : "";
      return `<button type="button" class="mob-chip${act}${al}" data-mstate="${esc(p.key)}">${esc(p.label)}${p.count > 0 ? `<span class="mob-chip-cnt">${p.count}</span>` : ""}</button>`;
    }).join("");
    if (host._lastHTML !== html) {
      host._lastHTML = html;
      host.innerHTML = html;
    }

    const inp = $("mobile-search-input");
    const clr = $("mobile-search-clear");
    if (inp && document.activeElement !== inp) inp.value = S.query;
    if (clr) clr.hidden = !S.query;
  }

  function renderNavbar() {
    const snap = S.snap || {};
    const all = (snap.sessions || []).filter((s) => !s.archived);
    const visSessions = S.rows.filter((r) => r.kind === "session").length;
    const liveN = all.filter((s) => s.state === "live").length;
    const needN = all.filter((s) => s.waiting === "input" || s.waiting === "auth").length;
    const totalCost = all.reduce((acc, s) => acc + (s.has_cost ? s.cost : 0), 0);
    const themeIcon = themeToggleIconSVG();

    if (isMobile()) {
      const curLoc = selectedLocRow();
      const locFiltered = curLoc && curLoc.kind !== "all" && curLoc.kind !== "live";
      const drawerSvg = `<svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round"><path d="M2.5 4h11M2.5 8h11M2.5 12h7"/></svg>`;
      const locLbl = locFiltered ? `<button type="button" class="mob-loc-badge" id="nav-mob-loc" title="Filtered by Location: ${esc(curLoc.path)}">${esc(curLoc.label)}</button>` : "";
      $("nav-left").innerHTML = [
        `<button type="button" class="nav-pill icon-btn mob-nav-btn${locFiltered ? " has-dot" : ""}" id="nav-drawer-btn" aria-label="Locations" title="Locations">${drawerSvg}</button>`,
        `<span class="brand-mark"><span class="ax-tile">ax</span></span>`,
        locLbl,
      ].filter(Boolean).join("");

      const connBadge = S.conn !== "live"
        ? `<span class="nav-pill" style="color:var(--yellow);cursor:default;height:30px;padding:0 7px">${esc(S.conn)}…</span>`
        : "";
      $("nav-right").innerHTML = [
        needN > 0 ? `<button type="button" class="nav-pill alert" id="nav-need" style="height:30px;padding:0 8px" aria-label="${needN} sessions need you">⚑ ${needN}</button>` : "",
        connBadge,
        !S.readOnly ? `<button type="button" class="term-btn sm primary" id="nav-new" style="height:30px;padding:0 10px" aria-label="New session"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round"><path d="M8 3v10M3 8h10"/></svg>New</button>` : "",
        `<button type="button" class="nav-pill icon-btn mob-nav-btn" id="nav-theme" aria-label="Toggle theme">${themeIcon}</button>`,
      ].filter(Boolean).join("");

      $("nav-drawer-btn")?.addEventListener("click", () => setMobileDrawer(!S.mobileDrawerOpen));
      $("nav-mob-loc")?.addEventListener("click", () => setMobileDrawer(true));
      $("nav-need")?.addEventListener("click", () => { S.stateFilter = S.stateFilter === "needs you" ? "all" : "needs you"; recomputeAndRender(); });
      $("nav-new")?.addEventListener("click", () => openNewSessionModal(false));
      $("nav-theme")?.addEventListener("click", toggleTheme);
      renderMobileFilterBar();
      return;
    }

    renderMobileFilterBar();

    let modeBadge = "";
    if (S.mode !== "normal" || S.locTyping) modeBadge = `<span class="mode-badge mode-insert" title="Typing in filter or search input (Enter to commit, Esc to exit)">INSERT</span>`;
    else if (S.visualAnchor >= 0 || S.locVisualAnchor) modeBadge = `<span class="mode-badge mode-visual" title="Visual range selection active (v to mark range, Esc to clear)">VISUAL</span>`;

    const activeMuxes = (snap.active_muxes || []).filter(Boolean);
    if (S.muxFilter && !activeMuxes.includes(S.muxFilter)) S.muxFilter = "";
    const muxFilterPill = activeMuxes.length > 1
      ? `<span class="nav-pill" id="nav-mux-flt" title="Filter by active multiplexer: ${esc(S.muxFilter || "all")} (click to cycle)"><span class="c-dim">Mux</span> <b>${esc(S.muxFilter || "all")}</b> <span class="c-dim">▾</span></span>`
      : "";

    const parts = [
      `<span class="brand-mark" title="AgentSwitch (AX) — Unified agent session and target switcher"><span class="ax-tile">ax</span>${snap.version ? `<span class="brand-ver" title="AX build version: ${esc(snap.version)}">${esc(snap.version)}</span>` : ""}</span>`,
      `<span class="bar-sep"></span>`,
      modeBadge,
      `<span class="nav-pill" id="nav-state" title="Filter sessions by state: ${esc(S.stateFilter)} (click or press t to cycle)"><span class="c-dim">State</span> <b>${esc(S.stateFilter)}</b> <span class="c-dim">▾</span></span>`,
      `<span class="nav-pill" id="nav-group" title="Group sessions by: ${esc(S.groupBy)} (click or press b to cycle)"><span class="c-dim">Group</span> <b>${esc(S.groupBy)}</b> <span class="c-dim">▾</span></span>`,
      muxFilterPill,
    ];
    if (needN > 0) {
      parts.push(`<span class="nav-pill alert" id="nav-need" title="${needN} session${needN === 1 ? "" : "s"} waiting for your input — click to filter">⚑ ${needN} need${needN === 1 ? "s" : ""} you</span>`);
    }
    if (S.committedMode === "filter" && S.query) {
      parts.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active session filter — click or press Esc to clear">filter: ${esc(S.query)} ×</span>`);
    } else if (S.committedMode === "filter_col" && S.query) {
      parts.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active column filter on ${esc(colLabel(S.filterColKey))} — click or press Esc to clear">${esc(colLabel(S.filterColKey))}: ${esc(S.query)} ×</span>`);
    } else if (S.committedMode === "search" && S.query) {
      parts.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active transcript search — click or press Esc to clear">search: ${esc(S.query)} ×</span>`);
    }
    if (S.visualAnchor >= 0) {
      parts.push(`<span class="nav-pill active-filter" title="Visual range active — press v to mark, Esc to clear">${selectedSessionIDs().length} in range</span>`);
    }
    if (S.marks.size > 0) {
      parts.push(`<span class="nav-pill" style="color:var(--magenta);border-color:color-mix(in srgb,var(--magenta) 40%,transparent)" title="${S.marks.size} marked session${S.marks.size === 1 ? "" : "s"} for batch actions (Esc to clear)">${S.marks.size} marked</span>`);
    }
    $("nav-left").innerHTML = parts.filter(Boolean).join("");

    const countStr = visSessions !== all.length ? `${visSessions}/${all.length} sessions` : `${all.length} sessions`;
    const liveStr = liveN > 0 ? ` · ${liveN} live` : "";
    const costPart = totalCost > 0 && S.columns.includes("cost") ? ` · ${costShort(totalCost)}` : "";
    const muxBadgeText = activeMuxes.length > 1 ? activeMuxes.join(" + ") : (snap.mux || "");
    const connWarn = S.conn !== "live"
      ? `<span class="nav-pill" style="color:var(--yellow);cursor:default" title="Live event stream status: ${esc(S.conn)}">${esc(S.conn)}…</span>`
      : "";
    const right = [
      `<span class="nav-pill muted mono" title="${visSessions} visible of ${all.length} non-archived sessions (${liveN} live)">${esc(countStr + liveStr + costPart)}</span>`,
      muxBadgeText ? `<span class="nav-pill muted mono" title="Active multiplexer backend: ${esc(muxBadgeText)}">${esc(muxBadgeText)}</span>` : "",
      S.readOnly ? `<span class="nav-pill" style="color:var(--yellow);cursor:default" title="Read-only server mode (mutations disabled)">Read-only</span>` : "",
      connWarn,
      `<span class="bar-sep"></span>`,
      !S.readOnly ? `<button type="button" class="term-btn sm primary" id="nav-new" title="Launch new agent or shell session (c)" style="height:28px"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round"><path d="M8 3v10M3 8h10"/></svg>New</button>` : "",
      `<button type="button" class="nav-pill icon-btn" id="nav-theme" title="${S.theme === "light" ? "Switch to dark theme" : "Switch to light theme"}" aria-label="${S.theme === "light" ? "Switch to dark theme" : "Switch to light theme"}">${themeIcon}</button>`,
    ];
    $("nav-right").innerHTML = right.filter(Boolean).join("");

    $("nav-state")?.addEventListener("click", () => { cycleState(); });
    $("nav-group")?.addEventListener("click", () => { cycleGroup(); });
    $("nav-mux-flt")?.addEventListener("click", () => {
      const order = ["", ...activeMuxes];
      S.muxFilter = order[(order.indexOf(S.muxFilter) + 1) % order.length];
      recomputeAndRender();
    });
    $("nav-need")?.addEventListener("click", () => { S.stateFilter = "needs you"; recomputeAndRender(); });
    $("nav-clear-flt")?.addEventListener("click", clearFilter);
    $("nav-new")?.addEventListener("click", () => openNewSessionModal(false));
    $("nav-theme")?.addEventListener("click", toggleTheme);
  }

  function renderLocations() {
    const pane = $("locations-pane");
    const div = $("loc-divider");
    const mob = isMobile();
    const hide = !mob && S.sidebarHidden;
    pane.hidden = hide;
    div.hidden = hide || mob;
    if (hide) return;
    if (mob) {
      pane.style.width = "";
      pane.classList.toggle("drawer-open", !!S.mobileDrawerOpen);
      const bd = $("loc-drawer-backdrop");
      if (bd) bd.hidden = !S.mobileDrawerOpen;
    } else {
      pane.classList.remove("drawer-open");
      pane.style.width = Math.round(S.sidebarWidthCh * 8.6) + "px";
      const bd = $("loc-drawer-backdrop");
      if (bd) bd.hidden = true;
    }

    const filterRow = $("loc-filter-row");
    const filterIn = $("loc-filter-input");
    const filterClr = $("loc-filter-clear");
    const addBtn = $("loc-add-btn");
    if (addBtn) addBtn.hidden = !!S.readOnly;
    filterRow.classList.toggle("active", !!(S.locTyping || S.locQuery));
    if (filterClr) filterClr.hidden = !S.locQuery;
    if (document.activeElement !== filterIn) {
      filterIn.value = S.locQuery;
    }

    const filtering = !!S.locQuery.trim();
    const list = $("locations-list");
    const idx = locIndex();
    const html = S.locRows.map((r, i) => {
      const sel = i === idx;
      const marked = S.locMarks.has(r.key);
      const cls = [
        "loc-row",
        r.kind === "parent" ? "is-parent" : "",
        r.kind === "target" ? "is-child" : "",
        sel ? (S.focus === "locations" ? "selected-focus" : "selected-blur") : "",
        marked ? "marked" : "",
      ].filter(Boolean).join(" ");

      const icon = LOC_ICONS[r.kind] || LOC_ICONS.target;
      const closedTag = r.closed ? `<span class="loc-closed-tag" title="Closed mux Location (history)">closed</span>` : "";
      const multiMux = ((S.snap && S.snap.active_muxes) || []).length > 1;
      const muxOwner = multiMux && r.kind === "parent" && r.loc && (r.loc.instance || "").includes("::")
        ? `<span class="loc-mux-tag" title="Multiplexer: ${esc(r.loc.instance.split("::")[0])}">${esc(r.loc.instance.split("::")[0])}</span>`
        : "";
      const lblCls = r.closed ? "c-dim" : "";

      const foldBtn = r.kind === "parent" && !filtering
        ? (r.childCount > 0
            ? `<button type="button" class="loc-fold-btn" data-fold-i="${i}" title="${r.collapsed ? `Expand ${r.childCount} target${r.childCount === 1 ? "" : "s"} (Space / l)` : `Collapse ${r.childCount} target${r.childCount === 1 ? "" : "s"} (Space / h)`}">${r.collapsed ? "▸" : "▾"}</button>`
            : `<span class="loc-fold-spacer"></span>`)
        : "";
      const countTag = r.kind === "parent" && r.collapsed && r.childCount > 0 && !filtering
        ? `<button type="button" class="loc-count-tag" data-fold-i="${i}" title="Expand ${r.childCount} collapsed target${r.childCount === 1 ? "" : "s"}">${r.childCount}</button>`
        : "";

      let suffix = "";
      if (r.origin) suffix += `<span class="c-cyan mono" style="font-size:11px" title="Origin Target">←</span>`;
      if (r.attn === 2) suffix += `<span class="attn-dot red" title="Session waiting for input"></span>`;
      else if (r.attn === 1) suffix += `<span class="attn-dot yellow" title="Updated session"></span>`;

      let rowTip = r.path || r.label || "";
      if (r.kind === "all") rowTip = "Show sessions across all Locations";
      else if (r.kind === "live") rowTip = "Show live sessions in active Locations";
      else if (r.kind === "none") rowTip = "Show sessions without a mux Location";
      else if (r.kind === "parent") {
        rowTip = `${r.path} · ${r.live ? "Live workspace" : "Closed workspace"}${r.childCount ? ` (${r.childCount} target${r.childCount === 1 ? "" : "s"} · Space to ${r.collapsed ? "expand" : "collapse"})` : ""}`;
      } else if (r.kind === "target") {
        rowTip = `${r.path} · ${r.live ? (r.shellOnly ? "Live shell Target (Enter or double-click to open)" : "Live Target (click to filter sessions)") : "Closed Target history"}`;
      }

      const sepBefore = (r.kind === "none" || (i === 2 && r.kind === "parent")) ? `<div class="loc-sep"></div>` : "";

      return `${sepBefore}<div class="${cls}" data-i="${i}" title="${esc(rowTip)}">
        ${foldBtn}
        <span class="loc-icon" style="${r.kind === "live" ? "color:var(--green)" : ""}">${marked ? `<span class="c-mag-b">+</span>` : icon}</span>
        <span class="loc-label ${lblCls}">${esc(r.label)}</span>
        ${countTag}
        ${muxOwner}
        ${closedTag}
        ${suffix ? `<span class="loc-suffix">${suffix}</span>` : ""}
      </div>`;
    }).join("") || `<div class="loc-row c-dim">No matching locations</div>`;

    if (list._lastHTML !== html) {
      list._lastHTML = html;
      list.innerHTML = html;
    }

    if (S.locSelectedKey !== S.lastScrolledLocKey) {
      S.lastScrolledLocKey = S.locSelectedKey;
      const activeEl = list.querySelector(`.loc-row[data-i="${idx}"]`);
      if (activeEl) activeEl.scrollIntoView({ block: "nearest" });
    }
  }

  function syncSpinGlyphs(root) {
    if (!root) return;
    const glyph = SPINNER[S.frame % SPINNER.length];
    const nodes = root.querySelectorAll(".spin-glyph");
    for (let i = 0; i < nodes.length; i++) nodes[i].textContent = glyph;
  }

  function renderColumnsHeader() {
    const selCol = S.focus === "sessions" ? S.selCol : -1;
    const arrow = S.sortDesc ? "▾" : "▴";
    let html = `<span class="col-gutter-h" title="Session status indicator"></span>`;
    S.columns.forEach((key, i) => {
      const wPx = colWidthPx(key);
      const lab = colLabel(key);
      const colInfo = COL_BY_KEY[key];
      const colHelp = colInfo ? colInfo.help : `Tag column (${lab})`;
      const sortNote = (key === "yolo" || key === "spin") ? "" : " · Click to select/sort (s)";
      const sortArrow = (key === S.sortColKey && key !== "yolo" && key !== "spin")
        ? `<span class="c-cyan">${arrow}</span>` : "";
      html += `<span class="col-h ${i === selCol ? "selected" : ""}" style="width:${wPx}px;flex:0 0 ${wPx}px" data-col="${i}" title="${esc((lab || key) + " — " + colHelp + sortNote)}">
        <span class="col-h-label">${esc(lab)}${sortArrow}</span>
        <span class="col-h-sep" data-resize-col="${i}" title="Drag to resize ${esc(lab || key)} column ([ / ])"></span>
      </span>`;
    });
    const hdr = $("col-header");
    if (hdr._lastHTML !== html) {
      hdr._lastHTML = html;
      hdr.innerHTML = html;
    }
  }

  function renderSessions() {
    renderColumnsHeader();
    const list = $("sessions-list");
    if (!S.rows.length) {
      const hasActiveFilter = !!(S.query || S.committedMode || S.stateFilter !== "all" || S.muxFilter);
      const emptyHTML = `<div class="empty-state">
        <div>No matching sessions</div>
        <div style="display:flex;align-items:center;gap:8px">
          ${hasActiveFilter ? `<button type="button" class="term-btn sm" id="empty-reset" title="Reset active filters (Ctrl-r)">Clear filters</button>` : ""}
          ${!S.readOnly ? `<button type="button" class="term-btn sm primary" id="empty-new" title="Launch new session (${esc(keyFor("new", "c"))})">New session (${esc(keyFor("new", "c"))})</button>` : ""}
        </div>
      </div>`;
      if (list._lastHTML !== emptyHTML) {
        list._lastHTML = emptyHTML;
        list.innerHTML = emptyHTML;
        $("empty-reset")?.addEventListener("click", resetView);
        $("empty-new")?.addEventListener("click", () => openNewSessionModal(false));
      }
      return;
    }

    const mob = isMobile();
    const html = S.rows.map((r, i) => {
      const isCur = i === S.cursor;
      if (r.kind === "group") {
        const cls = isCur ? (S.focus === "sessions" ? "selected-focus" : "selected-blur") : "";
        const arr = r.collapsed ? "▸" : "▾";
        const info = [`${r.count} session${r.count === 1 ? "" : "s"}`];
        const ph = [];
        if (r.working) ph.push(`<span class="c-green">${r.working} working</span>`);
        if (r.waiting) ph.push(`<span class="c-red">${r.waiting} waiting</span>`);
        if (ph.length) info.push(ph.join(" · "));
        else if (r.live) info.push(`<span class="c-green">${r.live} live</span>`);
        if (r.cost > 0 && S.columns.includes("cost")) info.push(costShort(r.cost));
        if (r.latest) info.push(ageOf(new Date(r.latest).toISOString()));
        return `<div class="group-row ${cls}" data-ri="${i}" data-row-key="${esc("g:" + r.label)}" title="${r.collapsed ? "Expand" : "Collapse"} group ${esc(r.label)} (${r.count} session${r.count === 1 ? "" : "s"} · Space)">
          <span class="c-cyan-b">${arr} ${esc(r.label)}</span>
          <span class="c-dim mono" style="font-size:11.5px">${info.join(" · ")}</span>
        </div>`;
      }

      const s = r.s;
      const marked = S.marks.has(s.id) || inVisual(i);
      const selCls = isCur ? (S.focus === "sessions" ? "selected-focus" : "selected-blur") : (marked ? "marked" : "");
      const extraCls = (s.archived ? " archived" : "") + (r.historyDim ? " history-dim" : "");

      let gutter = "";
      const needRed = s.waiting === "input" || s.waiting === "auth";
      const needYel = !needRed && (s.done || s.failed);
      if (marked) gutter = `<span class="c-mag-b" title="Marked for batch action">+</span>`;
      else if (needRed) gutter = `<span class="attn-dot red" title="Waiting for your input"></span>`;
      else if (needYel) gutter = `<span class="attn-dot yellow" title="Unread update / finished"></span>`;
      else if (s.state === "live" && s.activity === "working") gutter = `<span class="c-green mono spin-glyph" title="Agent is actively working">${SPINNER[0]}</span>`;
      else if (s.state === "live") gutter = `<span style="width:6px;height:6px;border-radius:99px;background:var(--green);opacity:0.55;display:inline-block" title="Live session (idle)"></span>`;

      if (mob) {
        const ts = s.last || s.created;
        const age = ageOf(ts) || "";
        const subMeta = [];
        const stHTML = statusHTML(s, false);
        if (stHTML) subMeta.push(stHTML);
        if (s.location_path) subMeta.push(`<span class="c-dim">${esc(s.location_path)}</span>`);
        else if (s.dir) subMeta.push(`<span class="c-dim">${esc(tildeTail(s.dir, 0))}</span>`);
        if (s.ctx_pct >= 60) {
          const ctxCls = s.ctx_pct >= 85 ? "c-red-b" : "c-yellow";
          subMeta.push(`<span class="${ctxCls}">${s.ctx_pct}%</span>`);
        }
        const yoloMark = s.yolo ? `<span class="c-yolo-inline" title="YOLO mode enabled">☠︎</span>` : "";
        const actBtn = !S.readOnly ? `<button type="button" class="mob-card-more" data-mob-act="${i}" aria-label="Session actions">⋯</button>` : "";
        return `<div class="sess-card ${selCls}${extraCls}" data-ri="${i}" data-row-key="${esc("s:" + s.id)}">
          <div class="sess-card-gutter">${gutter || `<span class="mob-idle-dot"></span>`}</div>
          <div class="sess-card-body">
            <div class="sess-card-top">
              <span class="sess-card-title">${esc(displayName(s))}</span>
              ${yoloMark}
              <span class="sess-card-age ${ageClass(ts)}">${esc(age)}</span>
            </div>
            <div class="sess-card-sub">
              <span class="h-badge ${harnessClass(s.harness)}">${esc(s.harness || "")}</span>
              <span class="sess-card-meta">${subMeta.join(`<span class="c-dimmer"> · </span>`)}</span>
            </div>
          </div>
          ${actBtn}
        </div>`;
      }

      const cells = S.columns.map((key) => {
        const w = colWidth(key);
        const wPx = colWidthPx(key);
        const cls = [
          "sess-cell",
          TABULAR_COLS.has(key) ? "mono-cell" : "",
          key === "name" ? "name-cell" : "",
          key === "yolo" ? "yolo-cell" : "",
          key === "spin" ? "center" : "",
        ].filter(Boolean).join(" ");
        const tip = cellTooltip(key, s);
        return `<span class="${cls}" style="width:${wPx}px;flex:0 0 ${wPx}px"${tip ? ` title="${esc(tip)}"` : ""}><span class="cell-clip">${cellHTML(key, s, w)}</span></span>`;
      }).join("");

      return `<div class="sess-row ${selCls}${extraCls}" data-ri="${i}" data-row-key="${esc("s:" + s.id)}">
        <span class="sess-gutter">${gutter}</span>${cells}
      </div>`;
    }).join("");

    if (list._lastHTML !== html) {
      list._lastHTML = html;
      list.innerHTML = html;
      syncSpinGlyphs(list);
    }

    if (S.cursor !== S.lastScrolledCursor) {
      S.lastScrolledCursor = S.cursor;
      const curEl = list.querySelector(`[data-ri="${S.cursor}"]`);
      if (curEl) curEl.scrollIntoView({ block: "nearest" });
    }
  }

  function renderPromptAndHints() {
    const pBar = $("prompt-bar");
    const typing = S.mode !== "normal";
    pBar.hidden = !typing;
    if (typing) {
      let lbl = "filter all ❯";
      if (S.mode === "filter_col") lbl = `filter ${colLabel(S.filterColKey)} ❯`;
      else if (S.mode === "search") lbl = "search ❯";
      $("prompt-label").textContent = lbl;
      if (document.activeElement !== $("prompt-input")) {
        $("prompt-input").value = S.query;
      }
    }

    const left = [];
    const right = [];
    const add = (arr, key, lbl, fn) => {
      if (!key || !lbl) return;
      arr.push({ key, lbl, fn });
    };

    if (typing) {
      add(left, "enter", "keep search", commitPrompt);
      add(left, "esc", "clear", cancelPrompt);
      add(left, "↑/↓", "rows", () => moveSessionCursor(S.cursor + 1));
    } else if (S.focus === "locations") {
      const r = selectedLocRow();
      const ctrl = (S.snap && S.snap.controls) || { ParentName: "workspace", ChildName: "target" };
      if (r.kind === "target" && r.live && r.shellOnly) {
        add(left, "enter", "focus", activateLocationEnter);
      } else {
        add(left, "enter", "show sessions", activateLocationEnter);
      }
      if (!S.readOnly && (r.kind === "all" || r.kind === "live" || ((r.kind === "parent" || r.kind === "target") && r.live))) {
        const createLbl = (r.kind === "all" || r.kind === "live")
          ? `new ${ctrl.ParentName || "workspace"}`
          : `new ${ctrl.ChildName || "target"} in ${r.kind === "parent" ? r.label : (r.loc.session || r.loc.session_id)}`;
        add(left, "t", createLbl, openCreateLocationModal);
      }
      if (!S.readOnly) add(left, keyFor("new", "c"), "new session", () => openNewSessionModal(false));
      if ((r.kind === "parent" && r.childCount > 0) || r.kind === "target") {
        add(left, "space", r.kind === "parent" && r.collapsed ? "expand" : "collapse", toggleFold);
      }
      add(left, "/ · i", "filter locations", startLocationFilter);
      if (!S.readOnly && (r.kind === "parent" || r.kind === "target")) {
        add(left, "x", r.closed ? "forget" : "close", confirmLocationCloseOrForget);
        if (!r.closed) add(left, "R", "rename", openRenameLocationModal);
        if (r.kind === "target" && !r.closed) {
          add(left, "M", "move", () => openMoveOrSwapLocationModal("move"));
          if (ctrl.Swap) add(left, "S", "swap", () => openMoveOrSwapLocationModal("swap"));
        }
      }
      add(left, keyFor("toggle_closed", "o"), S.locHideClosed ? "show closed" : "hide closed", toggleClosedHistory);
      add(left, "g/G", "all/end", () => selectLocByIndex(0));
      add(left, "[/]", "width", () => { S.sidebarWidthCh = Math.min(60, S.sidebarWidthCh + 3); renderLocations(); });
      add(left, "z", "fit", fitSidebarWidth);
      add(left, "s", "sort", () => { S.locDesc = !S.locDesc; recomputeAndRender(); });
      add(left, keyFor("locations", "B"), "hide", toggleLocations);
      add(right, keyFor("help", "?"), "help", openHelpModal);
    } else {
      add(left, "j/k", "↓/↑", () => moveSessionCursor(S.cursor + 1));
      add(left, "h/l", "←/→", () => selectColDelta(1));
      add(left, keyFor("visual", "v"), "select", toggleVisual);
      const cur = currentSession();
      add(left, "enter", cur && cur.state === "live" ? "focus" : "open", activateSessionEnter);
      if (S.visualAnchor >= 0 || S.marks.size > 0) {
        add(left, "esc", "clear selection", clearSelection);
      } else if (S.committedMode) {
        add(left, "esc", "clear filter", clearFilter);
      }
      add(left, keyFor("filter", "i"), "filter", () => startPrompt("filter"));
      add(left, keyFor("search", "/"), "search", () => startPrompt("search"));
      if (!S.readOnly) {
        add(left, keyFor("new", "c"), "new session", () => openNewSessionModal(false));
        if (cur) add(left, keyFor("move", "M"), "move to target", openMoveSessionModal);
      }
      add(left, keyFor("group_by", "b"), "group", cycleGroup);
      add(left, keyFor("scope", "t"), "state", cycleState);
      add(left, keyFor("toggle_closed", "o"), S.locHideClosed ? "history" : "hide closed", toggleClosedHistory);
      if (!S.readOnly) {
        add(left, keyFor("toggle_archived", "D"), "archive", toggleArchiveSelected);
        add(left, keyFor("permissions", "Y"), "yolo", toggleYoloCurrent);
      }
      add(right, keyFor("layout", "|"), "layout", toggleLayout);
      add(right, keyFor("columns", "\\"), "columns", openColumnsModal);
      add(right, keyFor("quit", "q"), "back", returnToLastOrLatestSession);
      add(right, keyFor("help", "?"), "help", openHelpModal);
    }

    const mount = (el, items) => {
      el.innerHTML = items.map((it, i) =>
        `<span class="hint-item" data-hi="${i}" title="${esc(`Shortcut ${it.key} — ${it.lbl}`)}"><kbd class="kbd">${esc(it.key)}</kbd><span class="hint-lbl">${esc(it.lbl)}</span></span>`
      ).join("");
      el.querySelectorAll(".hint-item").forEach((node) => {
        node.addEventListener("click", () => items[Number(node.dataset.hi)].fn());
      });
    };
    mount($("hints-left"), left);
    mount($("hints-right"), right);
  }

  function renderMarkdown(raw, highlightQ) {
    if (window.AXMarkdown && typeof window.AXMarkdown.render === "function") {
      return window.AXMarkdown.render(raw, highlightQ || "");
    }
    return `<p class="md-p">${applyHighlight(String(raw || ""), highlightQ)}</p>`;
  }

  function applyHighlight(text, q) {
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

  function renderPreview() {
    const sc = $("preview-scroll");
    const s = currentSession();
    const div = $("pane-divider");
    div.className = (S.layout === "side-by-side" ? "v-divider" : "h-divider") + (S.focus === "preview" ? " active" : "");

    if (!s) {
      const emptyHTML = `<div class="empty-state">Select a Session to preview its conversation.</div>`;
      if (sc._emptyHTML !== emptyHTML) {
        sc._emptyHTML = emptyHTML;
        sc.innerHTML = emptyHTML;
      }
      $("send-bar").hidden = true;
      renderFooter();
      return;
    }
    sc._emptyHTML = null;

    let headHost = sc.querySelector("#pv-head-host");
    let bodyHost = sc.querySelector("#pv-body-host");
    if (!headHost || !bodyHost) {
      sc.innerHTML = `<div id="pv-head-host"></div><div id="pv-body-host" class="pv-body"></div>`;
      headHost = sc.querySelector("#pv-head-host");
      bodyHost = sc.querySelector("#pv-body-host");
    }

    const q = ((S.mode === "search" || S.committedMode === "search") ? S.query.trim() : "");
    const title = esc(displayName(s));
    const hPill = `<span class="h-badge ${harnessClass(s.harness)}" title="Harness: ${esc(s.harness || "")}">${esc(s.harness)}</span>`;
    const modelChip = s.model ? `<span class="pv-model-chip" title="Model: ${esc(s.model)}">${esc(s.model)}</span>` : "";
    const yoloChip = s.yolo ? `<span class="pv-yolo-chip" title="YOLO permission bypass enabled (press Y to toggle)"><span class="c-yolo-inline">☠︎</span> YOLO</span>` : "";
    const tagChips = (s.labels || []).map((l) => `<span class="pv-tag-chip" title="Tag: ${esc(l)} (press T to edit tags)">${esc(l)}</span>`).join("");

    const lastAge = ageOf(s.last || s.created);
    const lastStr = !lastAge ? "no output yet" : (lastAge === "now" ? "active now" : `last ${lastAge} ago`);
    const metaItems = [
      { txt: lastStr, tip: (s.last || s.created) ? `Last activity: ${new Date(s.last || s.created).toLocaleString()}` : "No output yet" },
      { txt: `in ${humanTok(s.in_tok)} / out ${humanTok(s.out_tok)}`, tip: `Tokens: ${(s.in_tok || 0).toLocaleString()} input / ${(s.out_tok || 0).toLocaleString()} output` },
      s.ctx_pct ? { txt: `ctx ${s.ctx_pct}%`, tip: `Context window usage: ${s.ctx_pct}%${s.ctx_tok && s.ctx_window ? ` (${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)})` : ""}` } : null,
      s.has_cost ? { txt: costStr(s), tip: `Estimated session cost: $${s.cost.toFixed(4)}` } : null,
      s.location_path ? { txt: s.location_path, tip: `Mux Target Location: ${s.location_path}` } : null,
      s.dir ? { txt: tildeTail(s.dir, 0), tip: `Working directory: ${s.dir}` } : null,
      { txt: (s.id || "").slice(0, 12), tip: `Full session ID: ${s.id || ""} (press y to copy)` },
    ].filter(Boolean).map((m) => `<span title="${esc(m.tip)}">${esc(m.txt)}</span>`).join("");

    const quickBtns = S.readOnly ? "" : `<div class="pv-head-actions">
      <button type="button" class="term-btn sm primary" id="pv-enter-btn" title="Open Target Canvas for this session (Enter)">Open Session</button>
      <button type="button" class="term-btn sm yolo-icon-btn${s.yolo ? " active-yolo" : ""}" id="pv-yolo-btn" title="${s.yolo ? "YOLO enabled — click or press Y to turn off" : "YOLO off — click or press Y to enable"}" aria-label="Toggle YOLO mode">☠︎</button>
      <button type="button" class="term-btn sm" id="pv-rename-btn" title="Rename this session (R)">Rename</button>
      ${s.state === "live" ? `<button type="button" class="term-btn sm danger" id="pv-stop-btn" title="Stop live session and close its pane (x)">Stop</button>` : ""}
    </div>`;

    const headHTML = `<div class="pv-head-bar">
      <div class="pv-head-main">
        <div class="pv-title-row">${hPill}<span class="pv-title">${title}</span>${modelChip}${yoloChip}${tagChips}</div>
        <div class="pv-meta-line">${metaItems}</div>
      </div>
      ${quickBtns}
    </div>`;

    let turnsHTML = "";
    if (S.previewLoading && S.previewId === s.id && !S.previewTurns.length) {
      turnsHTML = `<div class="c-dim"><span class="c-cyan spin-glyph">${SPINNER[0]}</span> Loading conversation…</div>`;
    } else if (S.previewError && S.previewId === s.id && !S.previewTurns.length) {
      turnsHTML = `<div class="c-red">${esc(S.previewError)}</div>`;
    } else if (S.previewTurns.length) {
      let prevDay = "";
      turnsHTML = S.previewTurns.map((t) => {
        const role = t.Role || t.role || "?";
        const text = t.Text || t.text || "";
        const ts = t.Time || t.time || "";
        let whoLbl = role, whoCls = "c-dim", turnCls = "";
        if (role === "user") { whoLbl = "You"; whoCls = "c-cyan"; turnCls = "user"; }
        else if (role === "assistant") { whoLbl = "Agent"; whoCls = "c-bold"; turnCls = "assistant"; }
        else if (role === "screen") { whoLbl = "Screen capture"; whoCls = "c-dim"; turnCls = "pv-screen"; }
        else if (role === "tool" || role === "toolResult") { whoLbl = "Tool"; whoCls = "c-dim"; turnCls = "pv-tool"; }
        let stamp = "";
        if (ts) {
          const d = new Date(ts);
          if (!isNaN(d.getTime())) {
            const day = d.toISOString().slice(0, 10);
            const hm = d.toTimeString().slice(0, 5);
            stamp = day !== prevDay ? `${day.slice(5)} ${hm}` : hm;
            prevDay = day;
          }
        }
        const formatted = (turnCls === "pv-tool" || turnCls === "pv-screen") ? applyHighlight(text, q) : renderMarkdown(text, q);
        return `<div class="pv-turn ${turnCls}">
          <div class="pv-turn-head"><span class="pv-role ${whoCls}">${esc(whoLbl)}</span>${stamp ? `<span class="pv-stamp">${esc(stamp)}</span>` : ""}</div>
          <div class="pv-turn-body">${formatted}</div>
        </div>`;
      }).join("");
    } else {
      turnsHTML = `<div class="c-dim">No transcript turns recorded yet.</div>`;
    }

    const wasAtBottom = sc.scrollTop + sc.clientHeight >= sc.scrollHeight - 24;
    const prevTop = sc.scrollTop;
    const sessionSwitched = bodyHost._sessionId !== s.id;
    bodyHost._sessionId = s.id;

    if (headHost._lastHTML !== headHTML) {
      headHost._lastHTML = headHTML;
      headHost.innerHTML = headHTML;
    }
    const bodyChanged = bodyHost._lastHTML !== turnsHTML;
    if (bodyChanged) {
      bodyHost._lastHTML = turnsHTML;
      bodyHost.innerHTML = turnsHTML;
      syncSpinGlyphs(bodyHost);
    }

    if (q) {
      const hits = sc.querySelectorAll("mark.pv-hit");
      if (hits.length) {
        if (S.matchIdx < 0 || S.matchIdx >= hits.length) S.matchIdx = 0;
        hits[S.matchIdx].classList.add("cur");
        if (bodyChanged || sessionSwitched) hits[S.matchIdx].scrollIntoView({ block: "center" });
      }
    } else if (bodyChanged || sessionSwitched) {
      if (sessionSwitched || wasAtBottom) {
        sc.scrollTop = sc.scrollHeight;
      } else {
        sc.scrollTop = prevTop;
      }
    }

    $("send-bar").hidden = !(S.sendOpen && !S.readOnly && s.state === "live");
    renderFooter();
  }

  function renderFooter() {
    const fl = $("footer-left");
    const fr = $("footer-right");
    if (S.flashText) {
      fl.innerHTML = `<span class="${S.flashIsErr ? "c-red-b" : "c-green"}">${esc(S.flashText)}</span>`;
    } else {
      const s = currentSession();
      if (!s) {
        fl.innerHTML = "";
      } else {
        const age = ageOf(s.last || s.created);
        const outStr = !age ? "no output yet" : (age === "now" ? "last output just now" : `last output ${age} ago`);
        fl.innerHTML = `${statusHTML(s, true)}<span class="c-dim"> · ${esc(outStr)}</span>`;
      }
    }

    const s = currentSession();
    if (!s || S.readOnly) {
      fr.innerHTML = "";
      return;
    }
    const acts = [];
    if (s.state === "live") {
      acts.push({ key: ":", lbl: "send", fn: openSendBar });
      acts.push({ key: "f", lbl: "focus host", fn: () => focusHostSession(s) });
      acts.push({ key: "x", lbl: "stop", fn: confirmKillSelected });
    } else {
      acts.push({ key: "O", lbl: "open", fn: () => openSessionWorkspace(s, { yolo: false, args: "" }) });
    }
    acts.push({ key: "Y", lbl: s.yolo ? "yolo:on" : "yolo:off", fn: toggleYoloCurrent });
    acts.push({ key: "R", lbl: "rename", fn: openRenameSessionModal });
    acts.push({ key: "T", lbl: "tag", fn: openTagSessionModal });
    fr.innerHTML = acts.map((a, i) =>
      `<span class="hint-item" data-fa="${i}" title="${esc(`Shortcut ${a.key} — ${a.lbl}`)}"><kbd class="kbd">${esc(a.key)}</kbd><span class="hint-lbl">${esc(a.lbl)}</span></span>`
    ).join("");
    fr.querySelectorAll(".hint-item").forEach((el) => {
      el.addEventListener("click", () => acts[Number(el.dataset.fa)].fn());
    });
  }

  function applyLayoutDOM() {
    const ws = $("workspace");
    ws.className = S.layout === "side-by-side" ? "side-by-side" : "stacked";
    $("sessions-area").style.flex = isMobile()
      ? "1 1 0"
      : (S.layout === "side-by-side"
          ? `0 0 ${S.sideSplit}%`
          : `0 0 ${S.stackedSplit}%`);
    $("pane-divider").className = (S.layout === "side-by-side" ? "v-divider" : "h-divider") + (S.focus === "preview" ? " active" : "");
  }

  function render() {
    applyLayoutDOM();
    renderNavbar();
    renderLocations();
    renderSessions();
    renderPromptAndHints();
    renderPreview();
  }

  function recomputeAndRender() {
    const prevId = S.selectedSessionId;
    recomputeRows();
    render();
    const cur = currentSession();
    if (cur && cur.id !== prevId) loadPreview(cur.id);
    else if (!cur) { S.previewId = ""; S.previewTurns = []; renderPreview(); }
  }

  function turnsSignature(turns) {
    if (!turns || !turns.length) return "0";
    const last = turns[turns.length - 1];
    const txt = String(last.Text || last.text || "");
    return `${turns.length}|${txt.length}|${txt.slice(-48)}|${last.Time || last.time || ""}`;
  }

  async function loadPreview(id, force = false, silent = false) {
    if (!id) return;
    if (!force && S.previewId === id && S.previewTurns.length) return;
    const switched = S.previewId !== id;
    S.previewId = id;
    if (switched) S.previewTurns = [];
    if (!silent || switched) {
      S.previewLoading = true;
      S.previewError = "";
      S.matchIdx = -1;
      renderPreview();
    }
    try {
      const data = await api(`/api/v1/sessions/${encodeURIComponent(id)}/turns?limit=24&tools=1`);
      if (S.previewId !== id) return;
      const nextTurns = data.turns || [];
      const changed = switched || S.previewLoading || S.previewError || turnsSignature(nextTurns) !== turnsSignature(S.previewTurns);
      S.previewTurns = nextTurns;
      S.previewLoading = false;
      S.previewError = "";
      if (changed) renderPreview();
    } catch (err) {
      if (S.previewId !== id) return;
      S.previewLoading = false;
      if (S.previewTurns.length > 0) {
        // Keep existing preview visible during transient background failures.
        return;
      }
      if (isTransientFetchErr(err)) {
        setTimeout(() => { if (S.previewId === id && !S.previewTurns.length) loadPreview(id, true, true); }, 900);
        return;
      }
      if (!silent || switched) {
        S.previewError = err.message;
        renderPreview();
      }
    }
  }

  // --- Navigation & View Actions ---
  function syncRowSelectionInPlace() {
    const list = $("sessions-list");
    if (!list || S.visualAnchor >= 0) return false;
    const rows = list.querySelectorAll("[data-ri]");
    if (rows.length !== S.rows.length) return false;
    const focusCls = S.focus === "sessions" ? "selected-focus" : "selected-blur";
    for (let i = 0; i < rows.length; i++) {
      const el = rows[i];
      const ri = Number(el.dataset.ri);
      el.classList.remove("selected-focus", "selected-blur");
      if (ri === S.cursor) {
        el.classList.remove("marked");
        el.classList.add(focusCls);
      } else {
        const r = S.rows[ri];
        if (r && r.kind === "session" && S.marks.has(r.s.id)) el.classList.add("marked");
      }
    }
    list._lastHTML = null;
    if (S.cursor !== S.lastScrolledCursor) {
      S.lastScrolledCursor = S.cursor;
      const curEl = list.querySelector(`[data-ri="${S.cursor}"]`);
      if (curEl) curEl.scrollIntoView({ block: "nearest" });
    }
    const locList = $("locations-list");
    if (locList) {
      const activeLoc = locList.querySelector(".loc-row.selected-focus, .loc-row.selected-blur");
      if (activeLoc) {
        activeLoc.classList.remove("selected-focus", "selected-blur");
        activeLoc.classList.add(S.focus === "locations" ? "selected-focus" : "selected-blur");
        locList._lastHTML = null;
      }
    }
    renderColumnsHeader();
    return true;
  }

  function moveSessionCursor(idx) {
    if (!S.rows.length) return;
    S.cursor = Math.max(0, Math.min(S.rows.length - 1, idx));
    const cur = S.rows[S.cursor];
    const changed = !!(cur && cur.kind === "session" && cur.s.id !== S.selectedSessionId);
    if (cur && cur.kind === "session") S.selectedSessionId = cur.s.id;
    if (syncRowSelectionInPlace()) {
      renderNavbar();
      renderPromptAndHints();
      renderPreview();
    } else {
      render();
    }
    if (changed && cur && cur.kind === "session") loadPreview(cur.s.id);
  }

  function pageRowsCount() {
    const sc = $("table-scroll");
    return Math.max(3, Math.floor((sc.clientHeight - 29) / 30 / 2));
  }

  function selectColDelta(delta) {
    if (!S.columns.length) return;
    const next = S.selCol + delta;
    if (next < 0 && !S.sidebarHidden) {
      S.focus = "locations";
      render();
      return;
    }
    S.selCol = Math.max(0, Math.min(S.columns.length - 1, next));
    render();
    const h = $("col-header").querySelector(`.col-h[data-col="${S.selCol}"]`);
    if (h) h.scrollIntoView({ block: "nearest", inline: "nearest" });
  }

  function sortBySelectedCol() {
    const key = S.columns[S.selCol];
    if (!key) return;
    if (S.sortColKey === key) S.sortDesc = !S.sortDesc;
    else {
      S.sortColKey = key;
      S.sortDesc = !!(COL_BY_KEY[key] && COL_BY_KEY[key].desc);
    }
    recomputeAndRender();
  }

  function adjustSelectedColWidth(delta) {
    if (S.focus === "locations") {
      S.sidebarFitPrev = 0;
      S.sidebarWidthCh = Math.max(14, Math.min(60, S.sidebarWidthCh + delta));
      saveSplits();
      renderLocations();
      return;
    }
    const key = S.columns[S.selCol];
    if (!key) return;
    delete S.colSnapPrev[key];
    S.colWidths[key] = Math.max(3, Math.min(90, colWidth(key) + delta));
    renderSessions();
  }

  function snapSelectedColWidth() {
    if (S.focus === "locations") { fitSidebarWidth(); return; }
    const key = S.columns[S.selCol];
    if (!key) return;
    if (S.colSnapPrev[key]) {
      S.colWidths[key] = S.colSnapPrev[key];
      delete S.colSnapPrev[key];
    } else {
      S.colSnapPrev[key] = colWidth(key);
      let maxLen = colLabel(key).length + 2;
      for (const r of S.rows) {
        if (r.kind === "session") maxLen = Math.max(maxLen, cellPlainText(key, r.s).length + 1);
      }
      S.colWidths[key] = Math.max(4, Math.min(80, maxLen));
    }
    renderSessions();
  }

  function fitSidebarWidth() {
    if (S.sidebarFitPrev) {
      S.sidebarWidthCh = S.sidebarFitPrev;
      S.sidebarFitPrev = 0;
    } else {
      S.sidebarFitPrev = S.sidebarWidthCh;
      let w = 16;
      for (const r of S.locRows) w = Math.max(w, r.label.length + 10);
      S.sidebarWidthCh = Math.min(48, w);
    }
    saveSplits();
    renderLocations();
  }

  function toggleLocations() {
    S.sidebarHidden = !S.sidebarHidden;
    if (S.sidebarHidden) {
      S.focus = "sessions";
      S.locSelectedKey = "__all__";
    }
    recomputeAndRender();
  }

  function toggleLayout() {
    S.layout = S.layout === "side-by-side" ? "stacked" : "side-by-side";
    render();
  }

  function cycleState() {
    const i = STATE_CYCLE.indexOf(S.stateFilter);
    S.stateFilter = STATE_CYCLE[(i + 1) % STATE_CYCLE.length];
    recomputeAndRender();
  }

  function cycleGroup() {
    const i = GROUP_CYCLE.indexOf(S.groupBy);
    S.groupBy = GROUP_CYCLE[(i + 1) % GROUP_CYCLE.length];
    S.collapsedGroups.clear();
    recomputeAndRender();
  }

  function toggleClosedHistory() {
    S.locHideClosed = !S.locHideClosed;
    recomputeAndRender();
  }

  function toggleFold() {
    if (S.focus === "locations") {
      const r = selectedLocRow();
      if (r.kind === "parent" && r.childCount > 0) {
        toggleLocParentFold(r.parentKey);
      } else if (r.kind === "target" && r.parentKey) {
        S.locCollapsed.add(r.parentKey);
        S.locSelectedKey = "parent:" + r.parentKey;
        saveLocCollapsed();
        recomputeAndRender();
      }
      return;
    }
    const r = currentRow();
    if (!r || r.kind !== "group") return;
    if (S.collapsedGroups.has(r.label)) S.collapsedGroups.delete(r.label);
    else S.collapsedGroups.add(r.label);
    recomputeAndRender();
  }

  function collapseAllGroups(collapse) {
    if (S.focus === "locations") {
      setAllLocParentsCollapsed(collapse);
      return;
    }
    if (S.groupBy === "none") return;
    if (!collapse) S.collapsedGroups.clear();
    else {
      for (const r of S.rows) if (r.kind === "group") S.collapsedGroups.add(r.label);
    }
    recomputeAndRender();
  }

  function toggleVisual() {
    if (S.focus === "locations") {
      const r = selectedLocRow();
      if (S.locVisualAnchor) {
        const a = S.locRows.findIndex((x) => x.key === S.locVisualAnchor);
        const b = locIndex();
        if (a >= 0) {
          for (let i = Math.min(a, b); i <= Math.max(a, b); i++) {
            if (S.locRows[i].kind === "parent" || S.locRows[i].kind === "target") S.locMarks.add(S.locRows[i].key);
          }
        }
        S.locVisualAnchor = "";
      } else if (r.kind === "parent" || r.kind === "target") {
        S.locVisualAnchor = r.key;
      }
      render();
      return;
    }
    if (S.visualAnchor >= 0) {
      const lo = Math.min(S.visualAnchor, S.cursor);
      const hi = Math.max(S.visualAnchor, S.cursor);
      for (let i = lo; i <= hi; i++) {
        if (S.rows[i] && S.rows[i].kind === "session") S.marks.add(S.rows[i].s.id);
      }
      S.visualAnchor = -1;
    } else if (S.rows.length) {
      S.visualAnchor = S.cursor;
    }
    render();
  }

  function toggleMarkAndAdvance() {
    if (S.focus === "locations") {
      const r = selectedLocRow();
      if (r.kind === "parent" || r.kind === "target") {
        if (S.locMarks.has(r.key)) S.locMarks.delete(r.key); else S.locMarks.add(r.key);
      }
      selectLocByIndex(locIndex() + 1);
      return;
    }
    const cur = currentSession();
    if (cur) {
      if (S.marks.has(cur.id)) S.marks.delete(cur.id); else S.marks.add(cur.id);
    }
    moveSessionCursor(S.cursor + 1);
  }

  function clearSelection() {
    S.visualAnchor = -1;
    S.marks.clear();
    S.locVisualAnchor = "";
    S.locMarks.clear();
    render();
  }

  function clearFilter() {
    S.mode = "normal";
    S.committedMode = "";
    S.query = "";
    S.searchHits = null;
    S.matchIdx = -1;
    recomputeAndRender();
  }

  function resetView() {
    S.stateFilter = "all";
    S.groupBy = "none";
    S.collapsedGroups.clear();
    S.locQuery = "";
    S.locTyping = false;
    S.locSelectedKey = "__all__";
    clearSelection();
    clearFilter();
    refreshSnapshot();
    flash("view reset");
  }

  function toggleTheme() {
    S.theme = S.theme === "light" ? "dark" : "light";
    localStorage.setItem("ax_ui_theme", S.theme);
    if (S.theme === "light") document.documentElement.setAttribute("data-theme", "light");
    else document.documentElement.removeAttribute("data-theme");
    syncThemeMeta();
    applyTermTheme();
    renderNavbar();
    if (S.target) renderTargetBar();
  }

  // --- Prompts (Filter / Column Filter / Transcript Search / Location Filter) ---
  function startPrompt(mode) {
    S.focus = "sessions";
    S.mode = mode;
    if (mode === "filter_col") S.filterColKey = S.columns[S.selCol] || "name";
    renderPromptAndHints();
    renderNavbar();
    const inp = $("prompt-input");
    inp.value = S.query;
    inp.focus();
    inp.setSelectionRange(inp.value.length, inp.value.length);
  }

  function commitPrompt() {
    S.committedMode = S.query.trim() ? S.mode : "";
    S.mode = "normal";
    $("prompt-input").blur();
    recomputeAndRender();
  }

  function cancelPrompt() {
    S.mode = "normal";
    S.committedMode = "";
    S.query = "";
    S.searchHits = null;
    $("prompt-input").value = "";
    $("prompt-input").blur();
    recomputeAndRender();
  }

  function startLocationFilter() {
    S.focus = "locations";
    S.locTyping = true;
    renderLocations();
    renderNavbar();
    const inp = $("loc-filter-input");
    inp.value = S.locQuery;
    inp.focus();
  }

  function runTranscriptSearch(q) {
    clearTimeout(S.searchTimer);
    if (!q.trim()) {
      S.searchHits = null;
      recomputeAndRender();
      return;
    }
    S.searchTimer = setTimeout(async () => {
      try {
        const res = await api(`/api/v1/search?q=${encodeURIComponent(q.trim())}&limit=120`);
        S.searchHits = new Set((res.hits || []).map((h) => h.id));
        S.matchIdx = 0;
        recomputeAndRender();
      } catch (err) {
        flash("search: " + err.message, true);
      }
    }, 160);
  }

  function jumpMatch(delta) {
    const hits = $("preview-scroll").querySelectorAll("mark.pv-hit");
    if (!hits.length) return;
    hits.forEach((h) => h.classList.remove("cur"));
    S.matchIdx = (S.matchIdx + delta + hits.length) % hits.length;
    hits[S.matchIdx].classList.add("cur");
    hits[S.matchIdx].scrollIntoView({ block: "center" });
    flash(`match ${S.matchIdx + 1}/${hits.length}`);
  }

  function scrollPreview(deltaPx) {
    const sc = $("preview-scroll");
    sc.scrollTop += deltaPx;
  }

  // --- Server Actions ---
  async function refreshSnapshot() {
    try {
      S.snap = await api("/api/v1/sessions?archived=1");
      recomputeAndRender();
    } catch (err) {
      flash("refresh: " + err.message, true);
    }
  }

  function serializeLocation(loc) {
    if (!loc || typeof loc !== "object") return {};
    const out = {};
    if (loc.instance) out.instance = String(loc.instance);
    if (loc.session_id) out.session_id = String(loc.session_id);
    if (loc.session) out.session = String(loc.session);
    if (loc.window_id) out.window_id = String(loc.window_id);
    if (loc.window) out.window = String(loc.window);
    return out;
  }

  function isSafeAuthURL(u) {
    const s = String(u || "").trim();
    return /^https?:\/\//i.test(s) || /^\/(?!\/)/.test(s);
  }

  async function activateLocationEnter() {
    const r = selectedLocRow();
    if (r.kind === "target" && r.live && r.shellOnly && !S.readOnly) {
      if (S.terminalEnabled && r.loc && stripCompositeJS(r.loc.session_id).startsWith("$") && stripCompositeJS(r.loc.window_id).startsWith("@")) {
        openLocationTerminal(r.loc, r.path);
        return;
      }
      try {
        await api("/api/v1/locations/focus", { method: "POST", body: JSON.stringify({ location: serializeLocation(r.loc) }) });
        flash(`focused ${r.path}`);
      } catch (err) {
        flash(err.message, true);
      }
      return;
    }
    if (S.stateFilter !== "all" || S.query || S.committedMode) {
      S.stateFilter = "all";
      S.query = "";
      S.committedMode = "";
      S.searchHitIDs = null;
      const mi = $("mobile-search-input");
      if (mi) mi.value = "";
      const clr = $("mobile-search-clear");
      if (clr) clr.hidden = true;
    }
    S.focus = "sessions";
    recomputeAndRender();
  }

  async function activateSessionEnter() {
    const r = currentRow();
    if (!r) return;
    if (r.kind === "group") { toggleFold(); return; }
    const s = r.s;
    openSessionWorkspace(s, { yolo: false, args: "" });
  }

  async function focusHostSession(s) {
    if (!s || S.readOnly) return;
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/focus`, { method: "POST" });
      flash(`focused ${displayName(s)} on host`);
    } catch (err) {
      flash(err.message, true);
    }
  }

  function xtermTheme() {
    // Always use a dark slate terminal canvas with Nerd Font fallback so dark-hardcoded
    // ANSI and custom tmux headers (e.g. Catppuccin) stay crisp in both AX themes.
    return {
      background: "#0a0c10", foreground: "#dce2ec", cursor: "#a8e67a",
      selectionBackground: "#263628",
      black: "#131720", red: "#f47272", green: "#52d282", yellow: "#f2c464",
      blue: "#7cb9f2", magenta: "#cfa3ff", cyan: "#6ae0d6", white: "#dce2ec",
      brightBlack: "#5a6475", brightRed: "#ff9999", brightGreen: "#b2e986", brightYellow: "#fde08d",
      brightBlue: "#9cd0ff", brightMagenta: "#e2c2ff", brightCyan: "#8ef0e8", brightWhite: "#f5f7fa",
    };
  }

  function applyTermTheme() {
    const th = xtermTheme();
    if (S.target && S.target.ptyMap) {
      Object.values(S.target.ptyMap).forEach((p) => {
        if (p && p.xterm) p.xterm.options.theme = th;
      });
    }
  }

  function liveSessionById(id) {
    if (!id || !S.snap) return null;
    return (S.snap.sessions || []).find((x) => x.id === id) || null;
  }

  function targetPaneById(paneId) {
    const T = S.target;
    if (!T || !T.layout || !T.layout.panes) return null;
    return T.layout.panes.find((p) => p.pane_id === paneId) || null;
  }

  function activeTargetPane() {
    const T = S.target;
    if (!T || !T.layout || !T.layout.panes || !T.layout.panes.length) return null;
    return targetPaneById(T.activePaneId) || T.layout.panes.find((p) => p.active) || T.layout.panes[0];
  }

  function effectivePaneMode(pane) {
    const T = S.target;
    if (!pane) return "surface";
    if (T && T.paneModes && T.paneModes[pane.pane_id]) {
      if (T.paneModes[pane.pane_id] === "pty" && !S.terminalEnabled) return "surface";
      return T.paneModes[pane.pane_id];
    }
    if (pane.kind === "shell" && S.terminalEnabled) return "pty";
    return "surface";
  }

  function clearTargetPrefix() {
    const T = S.target;
    if (!T) return;
    clearTimeout(T.prefixTimer);
    T.prefixTimer = null;
    if (T.prefix) {
      T.prefix = false;
      renderTargetBar();
    }
  }

  function disposePanePTY(paneId) {
    const T = S.target;
    if (!T || !T.ptyMap || !T.ptyMap[paneId]) return;
    const st = T.ptyMap[paneId];
    delete T.ptyMap[paneId];
    if (st.roRaf) cancelAnimationFrame(st.roRaf);
    try { if (st.cleanupMouse) st.cleanupMouse(); } catch {}
    try { if (st.ro) st.ro.disconnect(); } catch {}
    try {
      if (st.ws && (st.ws.readyState === WebSocket.OPEN || st.ws.readyState === WebSocket.CONNECTING)) {
        st.ws.close(1000, "detach");
      }
    } catch {}
    try { st.xterm.dispose(); } catch {}
  }

  function closeWorkspace(reloadIfNeeded = true) {
    S.openSeq++;
    const T = S.target;
    if (T) {
      clearTimeout(T.prefixTimer);
      if (T.pollTimer) clearInterval(T.pollTimer);
      Object.keys(T.ptyMap || {}).forEach(disposePanePTY);
      Object.values(T.tileEls || {}).forEach((el) => {
        const sc = el.querySelector && el.querySelector(".surf-scroll");
        if (sc && sc._ro) { try { sc._ro.disconnect(); } catch {} }
        el.remove();
      });
      S.target = null;
    }
    $("target-canvas")?.querySelectorAll(".canvas-seam").forEach((el) => el.remove());
    $("target-drag-guide").hidden = true;
    const badge = $("target-drag-badge");
    if (badge) badge.hidden = true;
    $("target-whichkey").hidden = true;
    const mps = $("mobile-pane-strip");
    if (mps) mps.hidden = true;
    $("term-overlay").hidden = true;
    if (reloadIfNeeded && S.needsReload) {
      location.reload();
      return;
    }
    if (reloadIfNeeded) refreshSnapshot();
  }

  function createTargetState(layout, opts = {}) {
    return {
      layout,
      activePaneId: opts.preferPaneId || layout.active_pane_id || (layout.panes[0] ? layout.panes[0].pane_id : ""),
      paneModes: opts.paneModes || {},
      paneTurns: {},
      ptyMap: {},
      tileEls: {},
      prefix: false,
      prefixTimer: null,
      modalChord: "", // "" | "root" | "pane" | "resize" | "window"
      resizeUntil: 0,
      layoutSeq: 0,
      pollTimer: null,
      layoutRefreshing: false,
      dormantSession: opts.dormantSession || null,
      termOpts: { yolo: !!opts.yolo, args: opts.args || "" },
    };
  }

  async function openSessionWorkspace(s, opts = {}) {
    if (!s) return;
    closeWorkspace(false);
    S.lastEntered = { kind: "session", id: s.id };
    try { sessionStorage.setItem("ax_last_entered_id", s.id); } catch {}

    // Immediate synthetic placeholder so opening feels instantaneous while the
    // real multi-pane Mux Target Layout loads from /api/v1/sessions/{id}/target.
    const synthPaneId = s.pane_id ? stripCompositeJS(s.pane_id) : ("dormant:" + s.id);
    const synthLayout = {
      location: { session_id: "", window_id: "" },
      label: s.location_path || displayName(s),
      mux: (S.snap && S.snap.mux) || "tmux",
      live: s.state === "live",
      controllable: false,
      window_width: 120,
      window_height: 40,
      zoomed: false,
      active_pane_id: synthPaneId,
      panes: [{
        pane_id: synthPaneId,
        left: 0, top: 0, width: 120, height: 40,
        active: true,
        cmd: s.harness || "",
        cwd: s.dir || "",
        title: displayName(s),
        kind: s.harness === "shell" ? "shell" : "agent",
        session_id: s.id,
        harness: s.harness || "",
        session: s,
      }],
      siblings: [],
    };
    const initModes = {};
    if (opts.forceTerminal && S.terminalEnabled) initModes[synthPaneId] = "pty";

    const T = createTargetState(synthLayout, {
      preferPaneId: synthPaneId,
      paneModes: initModes,
      dormantSession: s,
      yolo: opts.yolo,
      args: opts.args,
    });
    S.target = T;
    $("term-overlay").hidden = false;
    renderTargetCanvas();
    startTargetPoll();

    const openSeq = S.openSeq;
    try {
      const realLayout = await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/target`);
      if (S.openSeq !== openSeq || S.target !== T) return;
      if (opts.forceTerminal && S.terminalEnabled && realLayout.active_pane_id) {
        T.paneModes[realLayout.active_pane_id] = "pty";
      }
      applyNewTargetLayout(realLayout, { preserveActive: false });
    } catch {
      // Keep synthetic single-pane surface if target lookup fails.
    }
  }

  async function openLocationTerminal(loc, label, extra = {}) {
    if (!loc) return;
    closeWorkspace(false);
    const openSeq = S.openSeq;
    S.lastEntered = { kind: "location", loc: serializeLocation(loc), label, paneId: extra.paneId || "", harness: extra.harness || "shell" };

    const q = new URLSearchParams();
    if (loc.instance) q.set("instance", loc.instance);
    if (loc.session_id) q.set("session_id", loc.session_id);
    if (loc.session) q.set("session", loc.session);
    if (loc.window_id) q.set("window_id", loc.window_id);
    if (loc.window) q.set("window", loc.window);

    try {
      const layout = await api(`/api/v1/targets/layout?${q.toString()}`);
      if (S.openSeq !== openSeq) return;
      const T = createTargetState(layout, { preferPaneId: stripCompositeJS(extra.paneId || "") || layout.active_pane_id });
      S.target = T;
      $("term-overlay").hidden = false;
      renderTargetCanvas();
      startTargetPoll();
    } catch (err) {
      if (S.openSeq === openSeq) flash(err.message, true);
    }
  }

  function stripCompositeJS(v) {
    const s = String(v || "");
    const idx = s.indexOf("::");
    return idx >= 0 ? s.slice(idx + 2) : s;
  }

  function applyNewTargetLayout(layout, opts = {}) {
    const T = S.target;
    if (!T || !layout) return;
    if (layout.closed) {
      closeWorkspace(true);
      return;
    }
    const prevActive = T.activePaneId;
    T.layout = layout;
    if (opts.preserveActive && prevActive && (layout.panes || []).some((p) => p.pane_id === prevActive)) {
      T.activePaneId = prevActive;
    } else if (layout.active_pane_id && (layout.panes || []).some((p) => p.pane_id === layout.active_pane_id)) {
      T.activePaneId = layout.active_pane_id;
    } else if (layout.panes && layout.panes.length) {
      T.activePaneId = layout.panes[0].pane_id;
    }
    if (layout.location && layout.location.session_id && layout.location.window_id) {
      S.lastEntered = { kind: "location", loc: layout.location, label: layout.label || "", paneId: T.activePaneId };
    }
    renderTargetCanvas();
  }

  async function refreshTargetLayout(preserveActive = true) {
    const T = S.target;
    if (!T || T.layoutRefreshing) return;
    T.layoutRefreshing = true;
    try {
      let nextLayout = null;
      const loc = T.layout && T.layout.location;
      if (loc && loc.session_id && loc.window_id) {
        const q = new URLSearchParams();
        if (loc.instance) q.set("instance", loc.instance);
        q.set("session_id", loc.session_id);
        if (loc.session) q.set("session", loc.session);
        q.set("window_id", loc.window_id);
        if (loc.window) q.set("window", loc.window);
        nextLayout = await api(`/api/v1/targets/layout?${q.toString()}`);
      } else if (T.dormantSession && T.dormantSession.id) {
        nextLayout = await api(`/api/v1/sessions/${encodeURIComponent(T.dormantSession.id)}/target`);
      }
      if (S.target !== T || !nextLayout) return;
      applyNewTargetLayout(nextLayout, { preserveActive });
    } catch {
      // Ignore transient poll errors while pane closes or reloads.
    } finally {
      if (T) T.layoutRefreshing = false;
    }
  }

  async function runTargetAction(action, extra = {}) {
    const T = S.target;
    if (!T || S.readOnly) return;
    const ap = activeTargetPane();
    const loc = (T.layout && T.layout.location) || {};
    const seq = ++T.layoutSeq;
    const body = {
      location: serializeLocation(loc),
      session_id: (ap && ap.session_id) || (T.dormantSession && T.dormantSession.id) || "",
      pane_id: extra.pane_id || (ap ? ap.pane_id : ""),
      action,
      direction: extra.direction || "",
      amount: extra.amount || 0,
      dir: extra.dir || (ap && ap.cwd) || "",
      harness: extra.harness || "",
    };
    try {
      const next = await api("/api/v1/targets/action", {
        method: "POST",
        body: JSON.stringify(body),
      });
      if (S.target !== T) return;
      if (seq < T.layoutSeq) return; // newer action superseded this response
      if (next.closed) {
        closeWorkspace(true);
        return;
      }
      // If we switched Targets (new/next/prev), clear old PTY sockets cleanly.
      const prevWin = loc.window_id || "";
      const nextWin = (next.location && next.location.window_id) || "";
      if (prevWin && nextWin && prevWin !== nextWin) {
        Object.keys(T.ptyMap).forEach(disposePanePTY);
        Object.values(T.tileEls).forEach((el) => el.remove());
        T.tileEls = {};
        T.paneTurns = {};
      }
      applyNewTargetLayout(next, { preserveActive: false });
      focusActivePaneInputOrPTY(action === "split_h" || action === "split_v" || action === "focus_pane" || action === "new_target");
    } catch (err) {
      flash(err.message, true);
    }
  }

  async function switchTargetSibling(loc) {
    const T = S.target;
    if (!T || !loc) return;
    const q = new URLSearchParams();
    if (loc.instance) q.set("instance", loc.instance);
    if (loc.session_id) q.set("session_id", loc.session_id);
    if (loc.session) q.set("session", loc.session);
    if (loc.window_id) q.set("window_id", loc.window_id);
    if (loc.window) q.set("window", loc.window);
    try {
      const next = await api(`/api/v1/targets/layout?${q.toString()}`);
      if (S.target !== T) return;
      Object.keys(T.ptyMap).forEach(disposePanePTY);
      Object.values(T.tileEls).forEach((el) => el.remove());
      T.tileEls = {};
      T.paneTurns = {};
      applyNewTargetLayout(next, { preserveActive: false });
    } catch (err) {
      flash(err.message, true);
    }
  }

  function focusActivePaneInputOrPTY(shouldFocusPTY = false) {
    const T = S.target;
    if (!T) return;
    const ap = activeTargetPane();
    if (!ap) return;
    if (effectivePaneMode(ap) === "pty") {
      const ptySt = T.ptyMap[ap.pane_id];
      if (shouldFocusPTY && ptySt && ptySt.xterm) {
        requestAnimationFrame(() => { try { ptySt.xterm.focus(); } catch {} });
      }
    }
  }

  function togglePaneMode(paneId) {
    const T = S.target;
    if (!T || !S.terminalEnabled) return;
    const pane = targetPaneById(paneId);
    if (!pane) return;
    const cur = effectivePaneMode(pane);
    const next = cur === "surface" ? "pty" : "surface";
    if (next === "surface" && pane.kind === "shell" && !pane.session_id) {
      flash("shell pane has no Pretty view", true);
      return;
    }
    T.paneModes[paneId] = next;
    if (next === "surface") {
      disposePanePTY(paneId);
    }
    renderTargetCanvas();
    if (next === "pty") {
      focusActivePaneInputOrPTY(true);
    }
  }

  function toggleActivePaneMode() {
    const ap = activeTargetPane();
    if (ap) togglePaneMode(ap.pane_id);
  }

  function setTargetModalChord(chord) {
    const T = S.target;
    if (!T) return;
    T.modalChord = chord || "";
    renderTargetBar();
    renderWhichKey();
  }

  function renderWhichKey() {
    const el = $("target-whichkey");
    const T = S.target;
    const chord = T ? T.modalChord : "";
    if (!el || !chord) {
      if (el) el.hidden = true;
      return;
    }
    const menus = {
      root: {
        title: "Menu",
        hint: "Esc close",
        items: [
          ["p", "Pane"],
          ["w", "Target"],
          ["l", "Cycle layout"],
          ["t", "Pretty / PTY"],
          ["a", "Sessions"],
        ],
      },
      pane: {
        title: "Pane",
        hint: "Esc close",
        items: [
          ["r", "Resize (h/j/k/l)"],
          ["h/j/k/l", "Focus pane"],
          ["v / %", "Split right"],
          ["s / \"", "Split down"],
          ["z", "Zoom"],
          ["x", "Close pane"],
          ["{ / }", "Swap pane"],
          ["t", "Pretty / PTY"],
        ],
      },
      resize: {
        title: "Resize Pane",
        hint: "Esc / Enter done",
        items: [
          ["h / ←", "Shrink / Left"],
          ["l / →", "Grow / Right"],
          ["j / ↓", "Down"],
          ["k / ↑", "Up"],
          ["H/J/K/L", "Large step"],
          ["Esc", "Finish"],
        ],
      },
      window: {
        title: "Target",
        hint: "Esc close",
        items: [
          ["c", "New Target"],
          ["n", "Next Target"],
          ["p", "Prev Target"],
          ["l", "Cycle layout"],
        ],
      },
    };
    const m = menus[chord];
    if (!m) { el.hidden = true; return; }
    el.hidden = false;
    el.innerHTML = `<div class="wk-head"><span>${esc(m.title)}</span><span class="c-dim" style="font-weight:400;font-size:11px">${esc(m.hint)}</span></div>
      <div class="wk-grid">${m.items.map(([k, lbl]) => `<div class="wk-item"><span class="wk-key">${esc(k)}</span><span>${esc(lbl)}</span></div>`).join("")}</div>`;
  }

  function selectTargetPane(paneId, syncMux = true) {
    const T = S.target;
    if (!T || !paneId) return;
    if (T.modalChord) setTargetModalChord("");
    const changed = T.activePaneId !== paneId;
    T.activePaneId = paneId;
    if (changed) {
      const singlePane = isMobile() || !!(T.layout && T.layout.zoomed);
      Object.entries(T.tileEls).forEach(([pid, el]) => {
        el.classList.toggle("active", pid === paneId);
        if (singlePane) el.hidden = pid !== paneId;
      });
      renderTargetBar();
      renderMobilePaneStrip();
      const ptySt = T.ptyMap && T.ptyMap[paneId];
      if (ptySt && ptySt.fit) {
        requestAnimationFrame(() => { try { ptySt.fit.fit(); } catch {} });
      }
    }
    if (syncMux && T.layout && T.layout.controllable && !S.readOnly && paneId.startsWith("%")) {
      api("/api/v1/targets/action", {
        method: "POST",
        body: JSON.stringify({
          location: serializeLocation(T.layout.location),
          pane_id: paneId,
          action: "focus_pane",
        }),
      }).catch(() => {});
    }
  }

  function startTargetPoll() {
    const T = S.target;
    if (!T) return;
    if (T.pollTimer) clearInterval(T.pollTimer);
    T.pollTimer = setInterval(() => {
      if (S.target !== T || !T.layout) return;
      (T.layout.panes || []).forEach((pane) => {
        if (effectivePaneMode(pane) === "surface" && pane.session_id) {
          const liveSess = liveSessionById(pane.session_id) || pane.session;
          if (!liveSess || liveSess.state === "live") {
            loadPaneTurns(pane, false);
          }
        }
      });
    }, 2000);
  }

  function ensurePaneTurnState(pane) {
    const T = S.target;
    if (!T) return null;
    let st = T.paneTurns[pane.pane_id];
    if (!st || st.sessionId !== pane.session_id) {
      st = {
        sessionId: pane.session_id || "",
        turns: [],
        sig: "",
        loading: false,
        error: "",
        failCount: 0,
        searchOpen: false,
        searchQuery: "",
        searchIdx: -1,
        stickToBottom: true,
      };
      T.paneTurns[pane.pane_id] = st;
    }
    return st;
  }

  async function loadPaneTurns(pane, showSpinner = false) {
    const T = S.target;
    if (!T || !pane || !pane.session_id) return;
    const st = ensurePaneTurnState(pane);
    if (showSpinner && !st.turns.length) {
      st.loading = true;
      st.error = "";
      renderPaneSurface(pane);
    }
    try {
      const data = await api(`/api/v1/sessions/${encodeURIComponent(pane.session_id)}/turns?limit=80&tools=1`);
      if (S.target !== T) return;
      st.turns = data.turns || [];
      st.loading = false;
      st.error = "";
      st.failCount = 0;
      renderPaneSurface(pane);
    } catch (err) {
      if (S.target !== T) return;
      st.loading = false;
      st.failCount = (st.failCount || 0) + 1;
      if (st.turns.length > 0) {
        // Never wipe a visible conversation on a transient restart/network blip;
        // surface a non-blocking banner only after repeated failures.
        st.error = st.failCount >= 3 ? err.message : "";
        renderPaneSurface(pane);
        return;
      }
      if (isTransientFetchErr(err) && st.failCount < 3) {
        setTimeout(() => { if (S.target === T) loadPaneTurns(pane, false); }, 700);
        return;
      }
      st.error = err.message;
      renderPaneSurface(pane);
    }
  }

  function renderTargetBar() {
    const T = S.target;
    if (!T || !T.layout) return;
    const layout = T.layout;
    const loc = layout.location || {};
    const parentName = loc.session || loc.session_id || "";
    const siblings = layout.siblings || [];

    const backSvg = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M10 3.5L5.5 8 10 12.5"/></svg>`;
    const plusSvg = `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><path d="M8 3v10M3 8h10"/></svg>`;
    const splitVSvg = `<svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="2.5" width="12" height="11" rx="1.5"/><path d="M8 2.5v11"/></svg>`;
    const splitHSvg = `<svg width="14" height="14" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><rect x="2" y="2.5" width="12" height="11" rx="1.5"/><path d="M2 8h12"/></svg>`;

    const tabsHTML = siblings.length > 0
      ? `<span class="target-parent-lbl" title="Multiplexer workspace: ${esc(parentName)}">${esc(parentName)}</span><span class="target-sep">/</span><div class="target-tabs">${
          siblings.map((sb, idx) => {
            const cnt = sb.agents > 0 ? `<span class="tab-cnt" title="${sb.agents} agent session${sb.agents === 1 ? "" : "s"} in this Target">${sb.agents}</span>` : "";
            const sbTip = `${sb.active ? "Active Target" : "Switch to Target"}: ${sb.label}${sb.agents > 0 ? ` (${sb.agents} agent${sb.agents === 1 ? "" : "s"})` : ""} · Ctrl-s n/p`;
            return `<button type="button" class="target-tab${sb.active ? " active" : ""}" data-sib-idx="${idx}" title="${esc(sbTip)}">${esc(sb.label)}${cnt}</button>`;
          }).join("")
        }${layout.controllable && !S.readOnly ? `<button type="button" class="target-tab" id="tb-new-target" title="Create new Target in ${esc(parentName)} (Ctrl-s c)" aria-label="New Target">${plusSvg}</button>` : ""}</div>`
      : `<span class="c-bold" style="overflow:hidden;text-overflow:ellipsis" title="${esc(layout.label || "Target")}">${esc(layout.label || "Target")}</span>`;

    $("term-bar-left").innerHTML = [
      `<button type="button" class="term-btn" id="tb-detach" title="Return to Sessions list (Ctrl-s a or Esc)">${backSvg}<span>Sessions</span></button>`,
      tabsHTML,
    ].join("");

    const resizing = T.modalChord === "resize" || Date.now() < (T.resizeUntil || 0);
    const prefBadge = T.prefix
      ? `<span class="mode-badge" style="background:var(--yellow-soft);color:var(--yellow)" title="Mux prefix active — press Space for menu, % or &quot; to split, h/j/k/l to navigate, a for Sessions">Ctrl-s …</span>`
      : T.modalChord === "resize"
        ? `<span class="mode-badge" style="background:var(--row-sel);color:var(--cyan)" title="Resize mode active — press h/j/k/l or arrows to resize active pane, Esc to finish">Resize h/j/k/l · Esc done</span>`
        : T.modalChord
          ? `<span class="mode-badge" style="background:var(--yellow-soft);color:var(--yellow)" title="Modal command menu active (Esc to cancel)">${esc(T.modalChord)} …</span>`
          : resizing
            ? `<span class="mode-badge" style="background:var(--row-sel);color:var(--cyan)" title="Quick resize window active — tap H/J/K/L to continue resizing">Resize H/J/K/L</span>`
            : "";
    const zoomBadge = layout.zoomed
      ? `<button type="button" class="term-btn primary" id="tb-unzoom" title="Unzoom active pane to restore split layout (Ctrl-s z)">Zoomed</button>`
      : "";
    const splitBtns = !isMobile() && (layout.controllable || !layout.live) && !S.readOnly
      ? `<button type="button" class="target-icon-btn" id="tb-split-h" title="Split active pane side-by-side (Ctrl-s %)" aria-label="Split side-by-side">${splitVSvg}</button>` +
        `<button type="button" class="target-icon-btn" id="tb-split-v" title="Split active pane top/bottom (Ctrl-s &quot;)" aria-label="Split top and bottom">${splitHSvg}</button>`
      : "";
    const themeBtn = `<button type="button" class="target-icon-btn" id="tb-theme" title="${S.theme === "light" ? "Switch to dark theme" : "Switch to light theme"}" aria-label="${S.theme === "light" ? "Switch to dark theme" : "Switch to light theme"}">${themeToggleIconSVG()}</button>`;
    const reloadBtn = S.needsReload
      ? `<button type="button" class="term-btn" id="tb-reload" title="Reload page to load newly rebuilt AX Web UI">Reload</button>`
      : "";

    $("term-bar-right").innerHTML = [
      prefBadge,
      zoomBadge,
      splitBtns,
      (splitBtns || zoomBadge) ? `<span class="bar-sep"></span>` : "",
      themeBtn,
      reloadBtn,
    ].filter(Boolean).join("");

    $("tb-detach")?.addEventListener("click", () => closeWorkspace(true));
    $("tb-reload")?.addEventListener("click", () => location.reload());
    $("tb-theme")?.addEventListener("click", toggleTheme);
    $("tb-unzoom")?.addEventListener("click", () => runTargetAction("zoom_pane"));
    $("tb-split-h")?.addEventListener("click", () => runTargetAction("split_h"));
    $("tb-split-v")?.addEventListener("click", () => runTargetAction("split_v"));
    $("tb-new-target")?.addEventListener("click", () => runTargetAction("new_target"));
    $("term-bar-left").querySelectorAll(".target-tab[data-sib-idx]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const sb = siblings[Number(btn.dataset.sibIdx)];
        if (sb && sb.location && !sb.active) switchTargetSibling(sb.location);
      });
    });
  }

  function renderMobilePaneStrip() {
    const strip = $("mobile-pane-strip");
    if (!strip) return;
    const T = S.target;
    const panes = (T && T.layout && T.layout.panes) || [];
    if (!isMobile() || panes.length <= 1) {
      strip.hidden = true;
      return;
    }
    strip.hidden = false;
    strip.innerHTML = panes.map((p, idx) => {
      const act = p.pane_id === T.activePaneId ? " active" : "";
      const sess = (p.session_id ? liveSessionById(p.session_id) : null) || p.session || null;
      const lbl = sess ? displayName(sess) : (p.title || p.cmd || `Pane ${idx + 1}`);
      const h = (sess && sess.harness) || p.harness || (p.kind === "shell" ? "shell" : "");
      return `<button type="button" class="mob-pane-tab${act}" data-mpid="${esc(p.pane_id)}">${h ? `<span class="mob-pane-h ${harnessClass(h)}">${esc(h)}</span>` : ""}<span class="mob-pane-lbl">${esc(lbl)}</span></button>`;
    }).join("");
    strip.querySelectorAll(".mob-pane-tab[data-mpid]").forEach((btn) => {
      btn.addEventListener("click", () => selectTargetPane(btn.dataset.mpid, true));
    });
  }

  function renderTargetCanvas() {
    const T = S.target;
    if (!T || !T.layout) return;
    renderTargetBar();
    renderMobilePaneStrip();

    const canvas = $("target-canvas");
    const layout = T.layout;
    const panes = layout.panes || [];
    const liveIds = new Set(panes.map((p) => p.pane_id));
    const singlePane = layout.zoomed || isMobile();

    // Dispose tiles & PTY sockets for panes that were closed.
    Object.keys(T.tileEls).forEach((pid) => {
      if (!liveIds.has(pid)) {
        disposePanePTY(pid);
        delete T.paneTurns[pid];
        delete T.paneModes[pid];
        T.tileEls[pid].remove();
        delete T.tileEls[pid];
      }
    });

    const winW = Math.max(1, layout.window_width || 120);
    const winH = Math.max(1, layout.window_height || 40);
    const denomX = winW + 1;
    const denomY = winH + 1;

    // Rebuild unclipped canvas-level split seam handles cleanly on each layout pass.
    canvas.querySelectorAll(".canvas-seam").forEach((el) => el.remove());

    for (const pane of panes) {
      const pid = pane.pane_id;
      const isActive = pid === T.activePaneId;
      let tile = T.tileEls[pid];
      if (!tile) {
        tile = document.createElement("section");
        tile.className = "ax-pane";
        tile.dataset.paneId = pid;
        tile.innerHTML = `<div class="pane-body"></div><div class="pane-foot"></div>`;
        tile.addEventListener("mousedown", () => selectTargetPane(pid, true));
        canvas.appendChild(tile);
        T.tileEls[pid] = tile;
      }

      tile.classList.toggle("active", isActive);
      const leftPct = (pane.left / denomX) * 100;
      const topPct = (pane.top / denomY) * 100;
      const widthPct = ((pane.width + 1) / denomX) * 100;
      const heightPct = ((pane.height + 1) / denomY) * 100;
      if (singlePane) {
        tile.hidden = !isActive;
        tile.style.left = "0%";
        tile.style.top = "0%";
        tile.style.width = "100%";
        tile.style.height = "100%";
      } else {
        tile.hidden = false;
        tile.style.left = leftPct.toFixed(4) + "%";
        tile.style.top = topPct.toFixed(4) + "%";
        tile.style.width = widthPct.toFixed(4) + "%";
        tile.style.height = heightPct.toFixed(4) + "%";
      }

      // Mount unclipped, generous 14px seam resize handles directly on #target-canvas
      // so overflow:hidden on .ax-pane never clips the grab zone.
      if (layout.controllable && !singlePane && panes.length > 1 && !S.readOnly) {
        const hasRightNeighbor = pane.left + pane.width < winW;
        const hasBottomNeighbor = pane.top + pane.height < winH;
        if (hasRightNeighbor) {
          const seamV = document.createElement("div");
          seamV.className = "canvas-seam canvas-seam-v";
          seamV.style.left = (((pane.left + pane.width + 1) / denomX) * 100).toFixed(4) + "%";
          seamV.style.top = topPct.toFixed(4) + "%";
          seamV.style.height = heightPct.toFixed(4) + "%";
          seamV.title = "Drag to resize split width (or Ctrl-s Space p r h/l)";
          seamV.addEventListener("mousedown", (ev) => ev.stopPropagation());
          seamV.addEventListener("pointerdown", (ev) => startPaneEdgeResize(ev, pane, "x", seamV));
          canvas.appendChild(seamV);
        }
        if (hasBottomNeighbor) {
          const seamH = document.createElement("div");
          seamH.className = "canvas-seam canvas-seam-h";
          seamH.style.left = leftPct.toFixed(4) + "%";
          seamH.style.top = (((pane.top + pane.height + 1) / denomY) * 100).toFixed(4) + "%";
          seamH.style.width = widthPct.toFixed(4) + "%";
          seamH.title = "Drag to resize split height (or Ctrl-s Space p r j/k)";
          seamH.addEventListener("mousedown", (ev) => ev.stopPropagation());
          seamH.addEventListener("pointerdown", (ev) => startPaneEdgeResize(ev, pane, "y", seamH));
          canvas.appendChild(seamH);
        }
      }

      const mode = effectivePaneMode(pane);
      renderPaneFoot(tile, pane, mode, panes.length);

      const body = tile.querySelector(".pane-body");
      const prevMode = body.dataset.mode || "";
      if (mode === "pty") {
        if (prevMode !== "pty") {
          body.dataset.mode = "pty";
          body.innerHTML = `<div class="pane-pty-shell"><div class="pane-pty-wrap"></div><div class="pty-touch-bar" data-pty-pid="${esc(pid)}">
            <button type="button" class="pty-key" data-seq="esc">Esc</button>
            <button type="button" class="pty-key" data-seq="tab">Tab</button>
            <button type="button" class="pty-key" data-seq="ctrl-c">^C</button>
            <button type="button" class="pty-key" data-seq="ctrl-d">^D</button>
            <button type="button" class="pty-key" data-seq="up">↑</button>
            <button type="button" class="pty-key" data-seq="down">↓</button>
            <button type="button" class="pty-key" data-seq="left">←</button>
            <button type="button" class="pty-key" data-seq="right">→</button>
            <button type="button" class="pty-key primary" data-seq="enter">↵</button>
          </div></div>`;
          const touchBar = body.querySelector(".pty-touch-bar");
          const TOUCH_SEQS = {
            esc: "\x1b",
            tab: "\t",
            "ctrl-c": "\x03",
            "ctrl-d": "\x04",
            up: "\x1b[A",
            down: "\x1b[B",
            left: "\x1b[D",
            right: "\x1b[C",
            enter: "\r",
          };
          touchBar?.addEventListener("pointerdown", (ev) => {
            const btn = ev.target.closest(".pty-key[data-seq]");
            if (!btn) return;
            ev.preventDefault();
            ev.stopPropagation();
            const seq = TOUCH_SEQS[btn.dataset.seq];
            const st = S.target && S.target.ptyMap && S.target.ptyMap[pid];
            if (seq && st && st.sendBytes) {
              st.sendBytes(new TextEncoder().encode(seq));
              if (st.xterm) st.xterm.focus();
            }
          });
          mountPanePTY(pane, body.querySelector(".pane-pty-wrap"));
        } else if (T.ptyMap[pid] && T.ptyMap[pid].fit && !tile.hidden) {
          requestAnimationFrame(() => {
            try { T.ptyMap[pid].fit.fit(); } catch {}
          });
        }
      } else {
        if (T.ptyMap[pid]) disposePanePTY(pid);
        const st = ensurePaneTurnState(pane);
        const remounted = prevMode !== "surface";
        if (remounted) {
          body.dataset.mode = "surface";
          buildPaneSurfaceDOM(body, pane);
          if (st) st.sig = "";
        }
        renderPaneSurface(pane);
        if (pane.session_id && ((!st.turns.length && !st.loading && !st.error) || remounted)) {
          loadPaneTurns(pane, !st.turns.length);
        }
      }
    }
  }

  function startPaneEdgeResize(e, pane, axis, seamEl) {
    if (e.button !== 0 || !S.target || !S.target.layout) return;
    e.preventDefault();
    e.stopPropagation();
    const canvas = $("target-canvas");
    const guide = $("target-drag-guide");
    const badge = $("target-drag-badge");
    const rect = canvas.getBoundingClientRect();
    const layout = S.target.layout;
    const winW = Math.max(1, layout.window_width || 120);
    const winH = Math.max(1, layout.window_height || 40);
    const startX = e.clientX;
    const startY = e.clientY;
    let lastX = startX;
    let lastY = startY;

    if (seamEl) seamEl.classList.add("dragging");
    guide.hidden = false;
    if (badge) badge.hidden = false;

    const positionGuide = (cx, cy) => {
      if (axis === "x") {
        const px = Math.max(40, Math.min(rect.width - 40, cx - rect.left));
        guide.style.left = (px - 1.5) + "px";
        guide.style.top = ((pane.top / (winH + 1)) * 100) + "%";
        guide.style.width = "3px";
        guide.style.height = (((pane.height + 1) / (winH + 1)) * 100) + "%";
        if (badge) {
          const dc = Math.round(((cx - startX) / Math.max(1, rect.width)) * winW);
          badge.textContent = dc === 0 ? "↔ Drag to resize" : `↔ ${dc > 0 ? "+" : ""}${dc} cols`;
          badge.style.left = Math.max(12, Math.min(rect.width - 120, px + 10)) + "px";
          badge.style.top = Math.max(12, Math.min(rect.height - 34, cy - rect.top - 12)) + "px";
        }
      } else {
        const py = Math.max(40, Math.min(rect.height - 40, cy - rect.top));
        guide.style.left = ((pane.left / (winW + 1)) * 100) + "%";
        guide.style.top = (py - 1.5) + "px";
        guide.style.width = (((pane.width + 1) / (winW + 1)) * 100) + "%";
        guide.style.height = "3px";
        if (badge) {
          const dr = Math.round(((cy - startY) / Math.max(1, rect.height)) * winH);
          badge.textContent = dr === 0 ? "↕ Drag to resize" : `↕ ${dr > 0 ? "+" : ""}${dr} rows`;
          badge.style.left = Math.max(12, Math.min(rect.width - 120, cx - rect.left + 12)) + "px";
          badge.style.top = Math.max(12, Math.min(rect.height - 34, py - 28)) + "px";
        }
      }
    };
    positionGuide(startX, startY);

    startDrag({
      captureEl: e.currentTarget,
      pointerId: e.pointerId,
      cursor: axis === "x" ? "col-resize" : "row-resize",
      onMove: (ev) => {
        lastX = ev.clientX;
        lastY = ev.clientY;
        positionGuide(lastX, lastY);
      },
      onEnd: () => {
        if (seamEl) seamEl.classList.remove("dragging");
        guide.hidden = true;
        if (badge) badge.hidden = true;
        if (axis === "x") {
          const deltaCols = Math.round(((lastX - startX) / Math.max(1, rect.width)) * winW);
          if (Math.abs(deltaCols) >= 1) {
            runTargetAction("resize_pane", {
              pane_id: pane.pane_id,
              direction: deltaCols > 0 ? "right" : "left",
              amount: Math.abs(deltaCols),
            });
          }
        } else {
          const deltaRows = Math.round(((lastY - startY) / Math.max(1, rect.height)) * winH);
          if (Math.abs(deltaRows) >= 1) {
            runTargetAction("resize_pane", {
              pane_id: pane.pane_id,
              direction: deltaRows > 0 ? "down" : "up",
              amount: Math.abs(deltaRows),
            });
          }
        }
      },
    });
  }

  function renderPaneFoot(tile, pane, mode, paneCount) {
    const foot = tile.querySelector(".pane-foot");
    if (!foot) return;
    const sess = (pane.session_id ? liveSessionById(pane.session_id) : null) || pane.session || null;
    const harness = (sess && sess.harness) || pane.harness || (pane.kind === "shell" ? "shell" : "");
    const title = (sess ? displayName(sess) : "") || pane.title || pane.cmd || pane.pane_id;
    const cwd = (sess && sess.dir) || pane.cwd || "";
    const hBadge = harness ? `<span class="h-badge ${harnessClass(harness)}" title="Harness: ${esc(harness)}">${esc(harness)}</span>` : "";

    let statusDot = "";
    if (mode === "pty" && S.target && S.target.ptyMap[pane.pane_id]) {
      const ps = S.target.ptyMap[pane.pane_id];
      if (ps.status === "connecting") statusDot = `<span class="sse-dot warn" title="Connecting live PTY stream…"></span>`;
      else if (ps.exited || ps.status === "closed") statusDot = `<span class="c-red" style="font-size:11px" title="PTY disconnected — press r to reconnect">closed</span>`;
      else statusDot = `<span class="sse-dot live" title="Live PTY terminal stream"></span>`;
    } else if (sess) {
      statusDot = `<span title="Session status: ${esc(cellPlainText("status", sess) || "inactive")}">${statusHTML(sess, true)}</span>`;
    }

    const ctxPct = (sess && sess.ctx_pct) || 0;
    const ctxCls = ctxPct >= 85 ? "crit" : ctxPct >= 60 ? "warn" : "";
    const ctxDetail = sess && sess.ctx_tok && sess.ctx_window ? ` (${humanTok(sess.ctx_tok)} / ${humanTok(sess.ctx_window)} tokens)` : "";
    const ctxWidget = ctxPct > 0
      ? `<span class="chat-ctx-bar" title="Context window usage: ${ctxPct}%${esc(ctxDetail)}"><span>${ctxPct}%</span><span class="chat-ctx-track"><span class="chat-ctx-fill ${ctxCls}" style="width:${Math.min(100, ctxPct)}%"></span></span></span>`
      : "";
    const modelChip = sess && sess.model ? `<span class="pv-model-chip" title="Active model: ${esc(sess.model)}">${esc(sess.model)}</span>` : "";
    const yoloBtn = sess && pane.kind === "agent" && !S.readOnly
      ? `<button type="button" class="pane-chip yolo-icon-btn${sess.yolo ? " active-yolo" : ""}" data-act="yolo" title="${sess.yolo ? "YOLO enabled — click or press Y to turn off" : "YOLO off — click or press Y to enable"}" aria-label="Toggle YOLO mode">☠︎</button>`
      : "";
    const modeBtn = S.terminalEnabled && (pane.kind === "agent" || pane.session_id)
      ? `<button type="button" class="pane-chip${mode === "pty" ? " on" : ""}" data-act="flip" title="${mode === "surface" ? "Switch pane to raw PTY terminal (Ctrl-s t or t)" : "Return pane to Pretty view (Ctrl-s t)"}">${mode === "surface" ? "PTY" : "Pretty"}</button>`
      : "";
    const closeBtn = paneCount > 1 && S.target && S.target.layout && S.target.layout.controllable && !S.readOnly
      ? `<button type="button" class="pane-chip danger" data-act="close" title="Close this pane (Ctrl-s x)">×</button>`
      : "";

    foot.innerHTML = `<div class="pane-foot-left">
        ${hBadge}
        <span class="pane-title" title="${esc(title)}">${esc(title)}</span>
        ${statusDot}
        ${cwd ? `<span class="pane-cwd" title="Working directory: ${esc(cwd)}">${esc(tildeTail(cwd, 0))}</span>` : ""}
      </div>
      <div class="pane-foot-right">
        ${modelChip}
        ${ctxWidget}
        ${yoloBtn}
        ${modeBtn}
        ${closeBtn}
      </div>`;

    foot.querySelector('[data-act="yolo"]')?.addEventListener("click", (e) => {
      e.stopPropagation();
      if (sess) toggleYoloBySession(sess);
    });
    foot.querySelector('[data-act="flip"]')?.addEventListener("click", (e) => {
      e.stopPropagation();
      selectTargetPane(pane.pane_id, false);
      togglePaneMode(pane.pane_id);
    });
    foot.querySelector('[data-act="close"]')?.addEventListener("click", (e) => {
      e.stopPropagation();
      runTargetAction("close_pane", { pane_id: pane.pane_id });
    });
  }

  function pinSurfaceBottom(sc, wrap, st) {
    if (!sc) return;
    if (st) st.stickToBottom = true;
    const jumpBtn = wrap && wrap.querySelector(".surf-jump-btn");
    if (jumpBtn) jumpBtn.hidden = true;
    sc._pinning = true;
    sc.scrollTop = sc.scrollHeight;
    requestAnimationFrame(() => {
      if (!sc.isConnected) return;
      sc.scrollTop = sc.scrollHeight;
      requestAnimationFrame(() => {
        sc._pinning = false;
      });
    });
  }

  function buildPaneSurfaceDOM(body, pane) {
    const pid = pane.pane_id;
    body.innerHTML = `<div class="surf-wrap">
      <div class="surf-search" hidden>
        <span class="c-cyan-b">/</span>
        <input class="surf-search-in" type="text" title="Search output in this pane (Enter next match, Esc close)" placeholder="search output (Enter jump, Esc close)" autocomplete="off" spellcheck="false">
        <span class="surf-search-cnt c-dim mono" style="font-size:11px"></span>
      </div>
      <div class="surf-alert" hidden></div>
      <div class="surf-scroll"></div>
      <button type="button" class="surf-jump-btn" title="Jump to latest output" hidden>↓ Latest</button>
      <form class="surf-cmd"${S.readOnly ? " hidden" : ""}>
        <div class="surf-cmd-box">
          <span class="surf-cmd-glyph">›</span>
          <textarea class="surf-cmd-in" rows="1" title="Send command or prompt to this session (Enter sends · Shift+Enter newline · Esc exits)" placeholder="Command or prompt… (Enter run · Shift+Enter newline · Ctrl-s % split)" autocomplete="off"></textarea>
          <div class="surf-cmd-actions">
            <button type="button" class="pane-chip" data-act="int" title="Interrupt running agent (^C)" hidden>^C</button>
            <button type="submit" class="term-btn sm primary" title="Send prompt (Enter)">↵</button>
          </div>
        </div>
      </form>
    </div>`;

    const wrap = body.querySelector(".surf-wrap");
    const sc = body.querySelector(".surf-scroll");
    const jumpBtn = body.querySelector(".surf-jump-btn");

    const syncStickyFromScroll = () => {
      if (sc._pinning) return;
      const p = targetPaneById(pid);
      if (!p) return;
      const st = ensurePaneTurnState(p);
      if (!st) return;
      const gap = sc.scrollHeight - sc.scrollTop - sc.clientHeight;
      st.stickToBottom = gap <= 72;
      if (jumpBtn) jumpBtn.hidden = st.stickToBottom || sc.scrollHeight <= sc.clientHeight + 80;
    };
    sc.addEventListener("scroll", syncStickyFromScroll, { passive: true });
    jumpBtn?.addEventListener("click", () => {
      const p = targetPaneById(pid);
      const st = p ? ensurePaneTurnState(p) : null;
      pinSurfaceBottom(sc, wrap, st);
    });
    if (typeof ResizeObserver === "function") {
      const ro = new ResizeObserver(() => {
        if (!sc.isConnected) { ro.disconnect(); return; }
        const p = targetPaneById(pid);
        if (!p) return;
        const st = ensurePaneTurnState(p);
        if (st && st.stickToBottom && !(st.searchQuery || "").trim()) {
          pinSurfaceBottom(sc, wrap, st);
        }
      });
      ro.observe(sc);
      sc._ro = ro;
    }

    const searchIn = body.querySelector(".surf-search-in");
    searchIn.addEventListener("input", () => {
      const p = targetPaneById(pid);
      if (!p) return;
      const st = ensurePaneTurnState(p);
      st.searchQuery = searchIn.value;
      st.searchIdx = 0;
      renderPaneSurface(p);
    });

    const ta = body.querySelector(".surf-cmd-in");
    const autoSize = () => {
      ta.style.height = "auto";
      ta.style.height = Math.min(160, Math.max(24, ta.scrollHeight)) + "px";
      const p = targetPaneById(pid);
      const st = p ? ensurePaneTurnState(p) : null;
      if (st && st.stickToBottom && !(st.searchQuery || "").trim()) {
        pinSurfaceBottom(sc, wrap, st);
      }
    };
    ta.addEventListener("input", autoSize);
    ta.addEventListener("focus", () => {
      selectTargetPane(pid, true);
      const p = targetPaneById(pid);
      const st = p ? ensurePaneTurnState(p) : null;
      if (st && st.stickToBottom && !(st.searchQuery || "").trim()) {
        pinSurfaceBottom(sc, wrap, st);
      }
    });
    ta.addEventListener("keydown", (e) => {
      if (e.key === "Escape") {
        e.preventDefault();
        ta.blur();
      } else if (e.key === "Enter" && !e.shiftKey) {
        e.preventDefault();
        body.querySelector(".surf-cmd").requestSubmit();
      }
    });

    body.querySelector(".surf-cmd").addEventListener("submit", async (e) => {
      e.preventDefault();
      const text = ta.value;
      if (!text.trim() || S.readOnly) return;
      const p = targetPaneById(pid);
      if (!p || !p.session_id) return;
      ta.value = "";
      autoSize();
      await sendPaneCommand(p, text, ta, autoSize);
    });

    body.querySelector('[data-act="int"]').addEventListener("click", () => {
      const p = targetPaneById(pid);
      if (p) interruptPane(p);
    });
  }

  async function sendPaneCommand(pane, text, ta, autoSize) {
    const T = S.target;
    if (!T || !pane || !pane.session_id) return;
    const sess = liveSessionById(pane.session_id) || pane.session;
    const st = ensurePaneTurnState(pane);
    try {
      let resumedFromDormant = false;
      if (sess && sess.state !== "live") {
        await api(`/api/v1/sessions/${encodeURIComponent(pane.session_id)}/resume`, {
          method: "POST",
          body: JSON.stringify({ no_focus: true }),
        });
        resumedFromDormant = true;
        await new Promise((r) => setTimeout(r, 900));
      }
      await api(`/api/v1/sessions/${encodeURIComponent(pane.session_id)}/send`, {
        method: "POST",
        body: JSON.stringify({ text, enter: true }),
      });
      st.stickToBottom = true;
      st.turns.push({ role: "user", text, time: new Date().toISOString() });
      renderPaneSurface(pane);
      setTimeout(() => {
        if (S.target === T) {
          loadPaneTurns(pane, false);
          if (resumedFromDormant) refreshTargetLayout(false);
        }
      }, 700);
    } catch (err) {
      if (ta) { ta.value = text; if (autoSize) autoSize(); }
      flash(err.message, true);
    }
  }

  async function interruptPane(pane) {
    if (!pane || !pane.session_id || S.readOnly) return;
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(pane.session_id)}/send`, {
        method: "POST",
        body: JSON.stringify({ interrupt: true }),
      });
      flash("sent ^C");
    } catch (err) {
      flash(err.message, true);
    }
  }

  function renderPaneSurface(pane) {
    const T = S.target;
    if (!T || !pane) return;
    const tile = T.tileEls[pane.pane_id];
    if (!tile) return;
    const wrap = tile.querySelector(".surf-wrap");
    if (!wrap) return;

    const sess = (pane.session_id ? liveSessionById(pane.session_id) : null) || pane.session || null;
    const st = ensurePaneTurnState(pane);

    // Waiting prompt escalation strip
    const alertEl = wrap.querySelector(".surf-alert");
    if (sess && (sess.waiting === "input" || sess.waiting === "auth")) {
      alertEl.hidden = false;
      alertEl.innerHTML = `<span>⚑ Waiting for interactive ${esc(sess.waiting)} (approval, login, or TUI prompt).</span>
        ${S.terminalEnabled ? `<button type="button" class="term-btn sm primary" data-act="open-pty" title="Switch pane to raw PTY to answer this prompt (t)">Open PTY (t)</button>` : ""}`;
      alertEl.querySelector('[data-act="open-pty"]')?.addEventListener("click", () => togglePaneMode(pane.pane_id));
    } else if (st.error && st.turns.length > 0) {
      alertEl.hidden = false;
      alertEl.innerHTML = `<span><span class="spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span> Reconnecting… (${esc(st.error)})</span>`;
    } else {
      alertEl.hidden = true;
    }

    // In-pane search bar
    const sb = wrap.querySelector(".surf-search");
    const sin = wrap.querySelector(".surf-search-in");
    sb.hidden = !st.searchOpen;
    if (st.searchOpen && document.activeElement !== sin) sin.value = st.searchQuery;

    // Interrupt button visibility
    const intBtn = wrap.querySelector('[data-act="int"]');
    if (intBtn) intBtn.hidden = !sess || sess.state !== "live";

    const sc = wrap.querySelector(".surf-scroll");
    const q = (st.searchQuery || "").trim();
    const lastTurn = st.turns.length ? st.turns[st.turns.length - 1] : null;
    const lastTxt = lastTurn ? (lastTurn.Text || lastTurn.text || "") : "";
    const isWorking = !!(sess && sess.state === "live" && sess.activity === "working");
    const sig = [
      pane.session_id || "",
      st.loading ? "L" : "",
      st.error || "",
      st.turns.length,
      lastTxt.length,
      lastTxt.slice(-48),
      lastTurn ? (lastTurn.Time || lastTurn.time || "") : "",
      isWorking ? "W" : "",
      q,
      st.searchIdx,
    ].join("|");

    if (sig === st.sig) return;
    st.sig = sig;

    const shouldStick = st.stickToBottom !== false;
    const prevTop = sc.scrollTop;

    let streamHTML = "";
    if (st.loading && !st.turns.length) {
      streamHTML = `<div class="c-dim" style="padding:12px 4px"><span class="c-cyan spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span> Loading output…</div>`;
    } else if (st.error && !st.turns.length) {
      streamHTML = `<div class="c-red" style="padding:12px 4px">${esc(st.error)}</div>`;
    } else if (!st.turns.length) {
      streamHTML = `<div class="empty-state"><div>Ready — enter a command or prompt below.</div></div>`;
    } else {
      const blocks = [];
      let toolBatch = [];
      const flushTools = () => {
        if (!toolBatch.length) return;
        const firstLine = (toolBatch[0].text || "").split("\n")[0].slice(0, 76);
        const lbl = toolBatch.length === 1
          ? `▸ ${firstLine || "action"}`
          : `▸ ${toolBatch.length} actions · ${firstLine || "expand"}`;
        const body = toolBatch.map((it) => `<div class="chat-tool-item">${applyHighlight(it.text, q)}</div>`).join("");
        blocks.push(`<details class="surf-tools"${q ? " open" : ""}><summary title="Click to expand or collapse tool output">${esc(lbl)}</summary>${body}</details>`);
        toolBatch = [];
      };

      let prevDay = "";
      for (const t of st.turns) {
        const role = t.Role || t.role || "?";
        const text = t.Text || t.text || "";
        const ts = t.Time || t.time || "";
        if (role === "tool" || role === "toolResult") {
          toolBatch.push({ role, text, ts });
          continue;
        }
        flushTools();
        let stamp = "";
        if (ts) {
          const d = new Date(ts);
          if (!isNaN(d.getTime())) {
            const day = d.toISOString().slice(0, 10);
            const hm = d.toTimeString().slice(0, 5);
            stamp = day !== prevDay ? `${day.slice(5)} ${hm}` : hm;
            prevDay = day;
          }
        }
        if (role === "user") {
          blocks.push(`<div class="surf-prompt">
            <span class="surf-prompt-glyph">›</span>
            <div class="surf-prompt-body">${renderMarkdown(text, q)}</div>
            ${stamp ? `<span class="surf-stamp">${esc(stamp)}</span>` : ""}
          </div>`);
        } else if (role === "screen") {
          blocks.push(`<div class="surf-screen"><div class="surf-screen-head">Screen capture</div><pre>${applyHighlight(text, q)}</pre></div>`);
        } else {
          blocks.push(`<div class="surf-output">${renderMarkdown(text, q)}</div>`);
        }
      }
      flushTools();

      if (isWorking) {
        blocks.push(`<div class="surf-working"><span class="spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span><span>working…</span></div>`);
      }
      streamHTML = `<div class="surf-stream">${blocks.join("")}</div>`;
    }

    sc.innerHTML = streamHTML;

    const cntEl = wrap.querySelector(".surf-search-cnt");
    if (q) {
      const hits = sc.querySelectorAll("mark.pv-hit");
      if (cntEl) cntEl.textContent = hits.length ? `${Math.max(1, st.searchIdx + 1)}/${hits.length}` : "0/0";
      if (hits.length) {
        st.searchIdx = ((st.searchIdx % hits.length) + hits.length) % hits.length;
        hits[st.searchIdx].classList.add("cur");
        hits[st.searchIdx].scrollIntoView({ block: "center" });
      }
    } else {
      if (cntEl) cntEl.textContent = "";
      if (shouldStick) {
        pinSurfaceBottom(sc, wrap, st);
      } else {
        sc._pinning = true;
        sc.scrollTop = prevTop;
        requestAnimationFrame(() => { sc._pinning = false; });
        const jumpBtn = wrap.querySelector(".surf-jump-btn");
        if (jumpBtn) jumpBtn.hidden = sc.scrollHeight <= sc.clientHeight + 80;
      }
    }
  }

  function mountPanePTY(pane, mount) {
    const T = S.target;
    if (!T || !mount) return;
    const pid = pane.pane_id;
    disposePanePTY(pid);
    if (typeof window.Terminal !== "function" || !window.FitAddon) {
      mount.innerHTML = `<div class="c-red" style="padding:12px">xterm assets failed to load</div>`;
      return;
    }

    mount.innerHTML = "";
    const th = xtermTheme();
    mount.style.background = th.background;

    const xterm = new window.Terminal({
      cursorBlink: false,
      macOptionIsMeta: true,
      fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono").trim() || "monospace",
      fontSize: 13,
      lineHeight: 1.2,
      scrollback: 5000,
      theme: th,
      allowProposedApi: false,
    });
    const fit = new window.FitAddon.FitAddon();
    xterm.loadAddon(fit);
    xterm.open(mount);
    try { fit.fit(); } catch {}

    const cols = Math.max(20, xterm.cols || 100);
    const rows = Math.max(5, xterm.rows || 32);
    const loc = (T.layout && T.layout.location) || {};
    const isLiveTmuxPane = loc.session_id && stripCompositeJS(loc.session_id).startsWith("$") && pid.startsWith("%");

    let wsPath = "";
    const params = new URLSearchParams();
    if (isLiveTmuxPane) {
      wsPath = "/api/v1/targets/pane-stream";
      if (loc.instance) params.set("instance", loc.instance);
      params.set("session_id", loc.session_id);
      if (loc.window_id) params.set("window_id", loc.window_id);
      params.set("pane_id", pid);
    } else if (pane.session_id) {
      wsPath = `/api/v1/sessions/${encodeURIComponent(pane.session_id)}/terminal`;
      params.set("status", "off");
      if (T.termOpts && T.termOpts.yolo) params.set("yolo", "1");
      if (T.termOpts && T.termOpts.args) params.set("args", T.termOpts.args);
    } else {
      mount.innerHTML = `<div class="c-dim" style="padding:12px">Unable to stream non-tmux pane</div>`;
      return;
    }
    params.set("cols", String(cols));
    params.set("rows", String(rows));

    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${proto}//${location.host}${wsPath}?${params.toString()}`);
    ws.binaryType = "arraybuffer";

    const encoder = new TextEncoder();
    const pState = {
      paneId: pid,
      xterm, fit, ws, ro: null, roRaf: 0,
      cleanupMouse: null,
      reconnect: () => mountPanePTY(pane, mount),
      status: "connecting",
      exited: false,
      exitCode: 0,
      inFlightWrites: 0,
      lastCols: cols,
      lastRows: rows,
      sendBytes: (bytes) => { if (ws.readyState === WebSocket.OPEN) ws.send(bytes); },
    };
    T.ptyMap[pid] = pState;

    // Guard against stuck SGR mouse drags.
    let mousePressed = false, mouseBtn = 0, lastMX = 0, lastMY = 0;
    const releaseStuckMouse = () => {
      if (!mousePressed) return;
      mousePressed = false;
      try {
        document.dispatchEvent(new MouseEvent("mouseup", {
          bubbles: true, cancelable: true, button: mouseBtn, buttons: 0,
          clientX: lastMX, clientY: lastMY,
        }));
      } catch {}
    };
    const onMouseDown = (ev) => {
      selectTargetPane(pid, true);
      mousePressed = true; mouseBtn = ev.button; lastMX = ev.clientX; lastMY = ev.clientY;
    };
    const onDocMove = (ev) => {
      if (!mousePressed) return;
      lastMX = ev.clientX; lastMY = ev.clientY;
      if (ev.buttons === 0) releaseStuckMouse();
    };
    const onDocUp = () => { mousePressed = false; };
    const onWinBlur = () => { releaseStuckMouse(); };
    mount.addEventListener("mousedown", onMouseDown, true);
    document.addEventListener("mousemove", onDocMove, true);
    document.addEventListener("mouseup", onDocUp, true);
    window.addEventListener("blur", onWinBlur);
    pState.cleanupMouse = () => {
      mousePressed = false;
      mount.removeEventListener("mousedown", onMouseDown, true);
      document.removeEventListener("mousemove", onDocMove, true);
      document.removeEventListener("mouseup", onDocUp, true);
      window.removeEventListener("blur", onWinBlur);
    };

    const ARROW_CSI = { ArrowUp: "A", ArrowDown: "B", ArrowRight: "C", ArrowLeft: "D" };
    xterm.attachCustomKeyEventHandler((ev) => {
      if (ev.type !== "keydown") return true;
      // Universal Ctrl-s prefix & modal chords are intercepted at window capture phase.
      if (S.target && (S.target.prefix || S.target.modalChord || Date.now() < (S.target.resizeUntil || 0))) return false;
      if (ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey && ev.key.toLowerCase() === "s") return false;
      if (pState.exited) {
        if (ev.key === "r" || ev.key === "R") {
          ev.preventDefault();
          pState.reconnect();
          return false;
        }
        return false;
      }
      if (ev.repeat && (pState.inFlightWrites >= 2 || ws.bufferedAmount > 0)) {
        ev.preventDefault();
        return false;
      }
      const arrowCode = ARROW_CSI[ev.key];
      if (arrowCode && !ev.metaKey && ev.altKey) {
        ev.preventDefault();
        const mod = 1 + (ev.shiftKey ? 1 : 0) + (ev.altKey ? 2 : 0) + (ev.ctrlKey ? 4 : 0);
        pState.sendBytes(encoder.encode(`\x1b[1;${mod}${arrowCode}`));
        return false;
      }
      return true;
    });

    xterm.onData((data) => {
      if (!pState.exited) pState.sendBytes(encoder.encode(data));
    });
    xterm.onBinary((data) => {
      if (pState.exited) return;
      const arr = new Uint8Array(data.length);
      for (let i = 0; i < data.length; i++) arr[i] = data.charCodeAt(i) & 0xff;
      pState.sendBytes(arr);
    });

    const ro = new ResizeObserver(() => {
      if (!S.target || S.target.ptyMap[pid] !== pState) return;
      if (pState.roRaf) cancelAnimationFrame(pState.roRaf);
      pState.roRaf = requestAnimationFrame(() => {
        pState.roRaf = 0;
        if (!S.target || S.target.ptyMap[pid] !== pState) return;
        try {
          fit.fit();
          if (!isLiveTmuxPane && ws.readyState === WebSocket.OPEN && (xterm.cols !== pState.lastCols || xterm.rows !== pState.lastRows)) {
            pState.lastCols = xterm.cols;
            pState.lastRows = xterm.rows;
            ws.send(JSON.stringify({ type: "resize", cols: xterm.cols, rows: xterm.rows }));
          }
        } catch {}
      });
    });
    ro.observe(mount);
    pState.ro = ro;

    const updateFoot = () => {
      const tile = S.target && S.target.tileEls[pid];
      const curPane = targetPaneById(pid) || pane;
      if (tile && curPane) renderPaneFoot(tile, curPane, effectivePaneMode(curPane), (S.target.layout.panes || []).length);
    };

    ws.onopen = () => {
      if (!S.target || S.target.ptyMap[pid] !== pState) return;
      pState.status = "connected";
      updateFoot();
      try { fit.fit(); } catch {}
      if (S.target.activePaneId === pid) xterm.focus();
    };
    ws.onmessage = (ev) => {
      if (!S.target || S.target.ptyMap[pid] !== pState) return;
      if (ev.data instanceof ArrayBuffer) {
        pState.inFlightWrites++;
        xterm.write(new Uint8Array(ev.data), () => {
          pState.inFlightWrites = Math.max(0, pState.inFlightWrites - 1);
        });
        return;
      }
      if (typeof ev.data === "string") {
        try {
          const msg = JSON.parse(ev.data);
          if (msg.type === "layout_changed") {
            refreshTargetLayout(true);
          } else if (msg.type === "exit") {
            pState.exited = true;
            pState.exitCode = msg.code || 0;
            pState.status = "exited";
            xterm.write(`\r\n\x1b[2m[pane closed — press r to reconnect, or Ctrl-s a for Sessions]\x1b[0m\r\n`);
            updateFoot();
            refreshTargetLayout(true);
          } else if (msg.type === "error") {
            pState.exited = true;
            pState.status = "closed";
            xterm.write(`\r\n\x1b[31m[pty error: ${msg.message || "unknown"}]\x1b[0m\r\n`);
            updateFoot();
          }
        } catch {}
      }
    };
    ws.onerror = () => {
      if (!S.target || S.target.ptyMap[pid] !== pState) return;
      if (!pState.exited) { pState.status = "closed"; updateFoot(); }
    };
    ws.onclose = () => {
      if (!S.target || S.target.ptyMap[pid] !== pState) return;
      pState.inFlightWrites = 0;
      if (!pState.exited) {
        pState.exited = true;
        pState.status = "closed";
        xterm.write("\r\n\x1b[2m[disconnected — press r to reconnect]\x1b[0m\r\n");
        updateFoot();
      }
    };
  }

  async function toggleYoloBySession(s) {
    if (!s || S.readOnly) return;
    const mode = s.yolo ? "off" : "on";
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/permissions`, {
        method: "POST",
        body: JSON.stringify({ mode }),
      });
      flash(`YOLO → ${mode}`);
      await refreshSnapshot();
      if (S.target) renderTargetCanvas();
    } catch (err) {
      flash(err.message, true);
    }
  }

  function returnToLastOrLatestSession() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const all = ((S.snap && S.snap.sessions) || []).filter((s) => !s.archived);
    if (S.lastEntered && S.lastEntered.kind === "location" && S.lastEntered.loc) {
      openLocationTerminal(S.lastEntered.loc, S.lastEntered.label, {
        paneId: S.lastEntered.paneId || "",
        harness: S.lastEntered.harness || "shell",
      });
      return;
    }
    let prevId = S.lastEntered && S.lastEntered.kind === "session" ? S.lastEntered.id : "";
    if (!prevId) {
      try { prevId = sessionStorage.getItem("ax_last_entered_id") || ""; } catch {}
    }
    let target = prevId ? all.find((s) => s.id === prevId) : null;
    if (!target) {
      const score = (s) => Math.max(
        s.last ? new Date(s.last).getTime() : 0,
        s.last_opened ? new Date(s.last_opened).getTime() : 0,
        s.created ? new Date(s.created).getTime() : 0
      );
      const live = all.filter((s) => s.state === "live").sort((a, b) => score(b) - score(a));
      const pool = live.length ? live : [...all].sort((a, b) => score(b) - score(a));
      target = pool[0] || null;
    }
    if (!target) {
      flash("no sessions available", true);
      return;
    }
    S.selectedSessionId = target.id;
    openSessionWorkspace(target, { yolo: false, args: "" });
  }

  async function resumeSession(id, yolo, args) {
    if (S.readOnly) { flash("read-only mode", true); return; }
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(id)}/resume`, {
        method: "POST",
        body: JSON.stringify({ yolo: !!yolo, args: args || "" }),
      });
      flash("opened session");
    } catch (err) {
      flash(err.message, true);
    }
  }

  async function toggleYoloCurrent() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const s = currentSession();
    if (!s) return;
    const mode = s.yolo ? "off" : "on";
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/permissions`, {
        method: "POST",
        body: JSON.stringify({ mode }),
      });
      flash(`YOLO → ${mode}`);
    } catch (err) {
      flash(err.message, true);
    }
  }

  async function toggleArchiveSelected() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const ids = selectedSessionIDs();
    if (!ids.length) return;
    const all = (S.snap && S.snap.sessions) || [];
    const first = all.find((x) => x.id === ids[0]);
    const nextArch = first ? !first.archived : true;
    try {
      await Promise.all(ids.map((id) =>
        api(`/api/v1/sessions/${encodeURIComponent(id)}`, { method: "PATCH", body: JSON.stringify({ archived: nextArch }) })
      ));
      clearSelection();
      flash(`${nextArch ? "archived" : "restored"} ${ids.length} session${ids.length === 1 ? "" : "s"}`);
    } catch (err) {
      flash(err.message, true);
    }
  }

  async function yankSessionID() {
    const s = currentSession();
    if (!s) return;
    try {
      await navigator.clipboard.writeText(s.id);
      flash(`copied ${s.id.slice(0, 12)}`);
    } catch {
      flash(s.id);
    }
  }

  function openSendBar() {
    const s = currentSession();
    if (!s || S.readOnly || s.state !== "live") {
      flash("select a live session to send input", true);
      return;
    }
    S.sendOpen = true;
    renderPreview();
    $("send-input").focus();
  }

  // --- Modals (Help, Columns, New Session, Move Target, Rename, Tags, Create Location, Confirm) ---
  function closeModal() {
    S.modal = null;
    $("modal-backdrop").hidden = true;
    $("modal-backdrop").innerHTML = "";
  }

  function showModal(title, subtitle, bodyHTML, footHTML, widthPx = 640) {
    const bd = $("modal-backdrop");
    bd.innerHTML = `<div class="modal-box" style="width:min(${widthPx}px, calc(100vw - 24px))">
      <div class="modal-head">
        <span class="c-cyan-b">${esc(title)}</span>
        <span class="c-dim">${esc(subtitle || "")}</span>
      </div>
      <div class="modal-body">${bodyHTML}</div>
      <div class="modal-foot">${footHTML || '<span><kbd class="kbd">esc</kbd> close</span>'}</div>
    </div>`;
    bd.hidden = false;
  }

  function openHelpModal() {
    S.modal = { type: "help" };
    const sec = (t, rows) => `<div class="help-sec">${esc(t)}</div>` +
      rows.map(([k, d]) => `<div class="help-row"><span class="help-k"><kbd class="kbd">${esc(k)}</kbd></span><span class="help-d">${esc(d)}</span></div>`).join("");
    const left = [
      sec("MOVE", [
        ["j / k", "move selection down / up"],
        ["g / G", "jump to top / bottom"],
        ["d / u", "scroll half page down / up"],
        ["h / l", "select left / right column"],
      ]),
      sec("SORT & VIEW", [
        ["s", "sort by selected column (flip)"],
        ["[ / ]", "narrow / widen column or sidebar"],
        ["z", "snap column or sidebar to content"],
        ["B / H", "hide/show / focus Locations"],
        ["|", "toggle stacked / side-by-side"],
        ["\\", "show, hide, reorder columns"],
        ["t / b", "cycle state / cycle group-by"],
        ["space/-/+", "fold / collapse all / expand all"],
        ["o", "toggle closed Locations history"],
        ["ctrl-r", "reset filters & refresh"],
      ]),
      sec("SEARCH", [
        ["i / I", "filter all columns / selected column"],
        ["/", "search transcript text"],
        ["n / N", "next / previous search match"],
        ["esc", "clear selection, filter, or back"],
      ]),
    ].join("");
    const right = [
      sec("LOCATIONS", [
        ["enter", "show Sessions; focus shell Target"],
        ["space / h / l", "collapse / expand parent Location"],
        ["- / =", "collapse / expand all Locations"],
        ["/ or i", "filter Locations by name"],
        ["t", "create empty parent or Target"],
        ["R", "rename selected Location"],
        ["x", "close live or forget closed Location"],
        ["g / G", "All Locations / end of list"],
      ]),
      sec("PREVIEW", [
        ["J / K", "scroll preview down / up"],
        ["ctrl-d/u", "preview half page down / up"],
        ["ctrl-g/e", "preview oldest / newest"],
        [":", "send text or ^C to live session"],
      ]),
      sec("TARGET CANVAS & SPLITS", [
        ["enter", "open Target Location (Pretty view)"],
        ["Ctrl-s % / \"", "split pane side-by-side / stacked"],
        ["Ctrl-s h/j/k/l", "focus neighbor pane in Target"],
        ["Ctrl-s Space p r", "resize mode (h/j/k/l, Esc done)"],
        ["Ctrl-s H/J/K/L", "quick resize active pane"],
        ["Ctrl-s z / x", "zoom pane / close pane"],
        ["Ctrl-s n / p / c", "next / prev / new Target"],
        ["Ctrl-s t / t", "toggle pane between Pretty & PTY"],
        ["Ctrl-s a / q", "back to Sessions / return to last"],
        ["f", "focus session on host mux"],
        ["c / C", "new session (Vim modal) / with args"],
        ["O / E", "reopen / resume with args"],
        ["M", "move selected to Target"],
        ["Y", "toggle YOLO permission mode"],
        ["R / T", "rename / tag session"],
        ["v / V", "visual range / mark row"],
        ["D / x", "archive / stop live session"],
        ["y", "yank session id to clipboard"],
      ]),
    ].join("");
    showModal(`ax ${(S.snap && S.snap.version) || ""}`, "Keybindings",
      `<div class="help-grid"><div>${left}</div><div>${right}</div></div>`,
      `<span><kbd class="kbd">esc</kbd> <kbd class="kbd">?</kbd> <kbd class="kbd">q</kbd> close</span><span class="c-dim">Mirrors ~/.config/ax/config.toml</span>`,
      860);
  }

  function openColumnsModal() {
    S.modal = { type: "columns", cursor: 0, filter: "", typing: false };
    renderColumnsModal();
  }

  function renderColumnsModal() {
    const m = S.modal;
    const all = [
      ...S.columns.map((k) => COL_BY_KEY[k]).filter(Boolean),
      ...COL_REGISTRY.filter((c) => !S.columns.includes(c.key)),
    ];
    const q = m.filter.trim().toLowerCase();
    const items = q ? all.filter((c) => c.key.includes(q) || c.label.toLowerCase().includes(q) || c.help.toLowerCase().includes(q)) : all;
    m.items = items;
    m.cursor = Math.max(0, Math.min(items.length - 1, m.cursor));

    const filterHTML = `<div class="modal-filter">
      <span class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
      <input id="pop-filter-in" type="text" value="${esc(m.filter)}" placeholder="i to filter columns" ${m.typing ? "" : "readonly"}>
    </div>`;
    const rowsHTML = items.map((c, i) => {
      const on = S.columns.includes(c.key);
      const sel = i === m.cursor;
      return `<div class="pop-row ${sel ? "selected" : ""}" data-pi="${i}">
        <span class="${on ? "c-green-b" : "c-dim"}">[${on ? "x" : " "}]</span>
        <span style="width:12ch;flex:0 0 12ch">${esc(c.label || c.key.toUpperCase())}</span>
        <span class="c-dim" style="width:4ch;flex:0 0 4ch">${colWidth(c.key)}ch</span>
        <span class="c-dim">${esc(c.help)}</span>
      </div>`;
    }).join("") || `<div class="c-dim">No matching columns</div>`;

    showModal("Columns", `${S.columns.length} visible`, filterHTML + rowsHTML,
      `<span><b class="c-bold">space/enter</b> toggle  <b class="c-bold">J/K</b> reorder  <b class="c-bold">i</b> filter  <b class="c-bold">esc</b> close</span>`, 680);

    const bd = $("modal-backdrop");
    bd.querySelectorAll(".pop-row[data-pi]").forEach((el) => {
      el.addEventListener("click", () => {
        m.cursor = Number(el.dataset.pi);
        toggleColumnInModal();
      });
    });
    const fin = $("pop-filter-in");
    if (m.typing && fin) {
      fin.focus();
      fin.setSelectionRange(fin.value.length, fin.value.length);
      fin.addEventListener("input", () => { m.filter = fin.value; renderColumnsModal(); });
    }
  }

  function toggleColumnInModal() {
    const m = S.modal;
    const item = m && m.items && m.items[m.cursor];
    if (!item) return;
    const idx = S.columns.indexOf(item.key);
    if (idx >= 0) {
      if (S.columns.length <= 1) return;
      S.columns.splice(idx, 1);
      S.selCol = Math.min(S.selCol, S.columns.length - 1);
    } else {
      S.columns.push(item.key);
    }
    render();
    renderColumnsModal();
  }

  function reorderColumnInModal(delta) {
    const m = S.modal;
    const item = m && m.items && m.items[m.cursor];
    if (!item) return;
    const idx = S.columns.indexOf(item.key);
    if (idx < 0) return;
    const next = idx + delta;
    if (next < 0 || next >= S.columns.length) return;
    [S.columns[idx], S.columns[next]] = [S.columns[next], S.columns[idx]];
    m.cursor = Math.max(0, Math.min(m.items.length - 1, m.cursor + delta));
    render();
    renderColumnsModal();
  }

  function inferHostFromText(text, hosts) {
    if (!text || !Array.isArray(hosts) || hosts.length < 2) return "";
    const tokens = String(text).toLowerCase().split(/[\s/:|]+/).filter(Boolean);
    for (const h of hosts) {
      if (!h || h === "local") continue;
      if (tokens.includes(h.toLowerCase())) return h;
    }
    return "";
  }

  function openNewSessionModal(withArgs) {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const baseHarnesses = (S.snap && S.snap.harnesses && S.snap.harnesses.length)
      ? S.snap.harnesses.slice()
      : ["claude", "codex", "pi", "opencode", "grok", "agy"];
    if (!baseHarnesses.includes("shell")) baseHarnesses.push("shell");

    const hosts = (S.snap && S.snap.hosts && S.snap.hosts.length)
      ? S.snap.hosts.slice()
      : ["local"];

    const cur = currentSession();
    const selLoc = selectedLocRow();
    const allSessions = (S.snap && S.snap.sessions) || [];
    const allLocs = (S.snap && S.snap.locations) || [];

    // Determine intended host: highlighted remote session -> location name match -> local.
    let defHost = "local";
    if (cur && cur.host && hosts.includes(cur.host)) {
      defHost = cur.host;
    } else {
      const inferred = inferHostFromText(selLoc.path || selLoc.label || "", hosts);
      if (inferred) defHost = inferred;
    }

    // Seed local recent directories (strictly excluding remote host paths).
    const localDirSet = new Set();
    const addLocalDir = (d) => { if (d && typeof d === "string" && d.trim()) localDirSet.add(d.trim()); };
    if (defHost === "local") {
      if (cur && !cur.host && cur.dir) addLocalDir(cur.dir);
      if (selLoc.loc && selLoc.loc.dirs) selLoc.loc.dirs.forEach(addLocalDir);
    }
    allSessions.forEach((s) => { if (!s.host) addLocalDir(s.dir); });
    allLocs.forEach((l) => (l.dirs || []).forEach(addLocalDir));
    const localDirs = Array.from(localDirSet).slice(0, 60);

    // Seed destination choices (default + live mux parents and exact child Targets).
    const targetChoices = [{ value: "", label: "(default mux target)", meta: "", loc: null }];
    const allLocRows = (S.allLocRows && S.allLocRows.length) ? S.allLocRows : S.locRows;
    for (const r of allLocRows) {
      if (!r.live || !r.loc) continue;
      if (r.kind === "parent") {
        targetChoices.push({
          value: r.path,
          label: r.label,
          meta: "workspace",
          loc: serializeLocation(r.loc),
        });
      } else if (r.kind === "target") {
        targetChoices.push({
          value: r.path,
          label: r.path,
          meta: "target",
          loc: serializeLocation(r.loc),
        });
      }
    }

    // Seed recent model names by harness.
    const modelsByHarness = {};
    for (const s of allSessions) {
      if (!s.model || !s.harness) continue;
      const set = modelsByHarness[s.harness] || (modelsByHarness[s.harness] = new Set());
      set.add(s.model);
    }

    const defHarness = (cur && cur.harness && baseHarnesses.includes(cur.harness)) ? cur.harness : baseHarnesses[0];
    const defDir = defHost === "local"
      ? ((cur && !cur.host && cur.dir) || (selLoc.loc && selLoc.loc.dirs && selLoc.loc.dirs[0]) || localDirs[0] || "")
      : "";
    const hasDefLoc = (selLoc.kind === "target" || selLoc.kind === "parent") && selLoc.live && selLoc.loc;
    const defTarget = hasDefLoc ? selLoc.path : "";
    const defLoc = hasDefLoc ? serializeLocation(selLoc.loc) : null;
    const ctrl = (S.snap && S.snap.controls) || { ParentName: "workspace" };
    const hasRemoteHosts = hosts.length > 1;
    const fields = hasRemoteHosts
      ? ["host", "harness", "dir", "target", "model", "args", "yolo", "launch"]
      : ["harness", "dir", "target", "model", "args", "yolo", "launch"];
    const argsIdx = fields.indexOf("args");

    S.modal = {
      type: "new_session",
      withArgs: !!withArgs,
      parentLabel: ctrl.ParentName || "Target",
      fields,
      cursor: withArgs ? argsIdx : 0,
      mode: withArgs ? "insert" : "normal", // "normal" | "insert" | "dropdown" | "dropdown_filter"
      ddCursor: 0,
      ddFilter: "",
      hosts,
      baseHarnesses,
      harnesses: baseHarnesses.slice(),
      localDirs,
      dirChoices: defHost === "local" ? localDirs.slice() : [],
      browsedDirs: [],
      dirBrowseTimer: null,
      dirBrowseSeq: 0,
      dirBrowsing: false,
      hostSeq: 0,
      hostTouched: false,
      hostState: { status: defHost === "local" ? "online" : "checking", latency_ms: 0, os: "", home: "", error: "" },
      targetChoices,
      modelsByHarness,
      selectedLocation: defLoc,
      values: {
        host: defHost,
        harness: defHarness,
        dir: defDir,
        target: defTarget,
        model: "",
        args: "",
        yolo: false,
      },
    };
    renderNewSessionModal();
    verifyNewSessionHost(S.modal, defHost, false);
  }

  async function verifyNewSessionHost(m, hostName, resetDir) {
    if (!m || S.modal !== m) return;
    const seq = ++m.hostSeq;
    m.values.host = hostName;
    if (resetDir) {
      m.values.dir = "";
      m.dirChoices = [];
      m.browsedDirs = [];
    }
    m.hostState = {
      status: hostName === "local" ? "online" : "checking",
      latency_ms: 0,
      os: "",
      home: "",
      error: "",
    };
    renderNewSessionModal();
    try {
      const info = await api(`/api/v1/hosts/${encodeURIComponent(hostName)}/check`);
      if (S.modal !== m || m.hostSeq !== seq) return;
      m.hostState = {
        status: info.online ? "online" : "offline",
        latency_ms: info.latency_ms || 0,
        os: info.os || "",
        home: info.home || "",
        error: info.error || "",
      };
      if (info.online) {
        if (Array.isArray(info.harnesses) && info.harnesses.length) {
          const hs = info.harnesses.slice();
          if (!hs.includes("shell")) hs.push("shell");
          m.harnesses = hs;
          if (!hs.includes(m.values.harness)) m.values.harness = hs[0];
        } else {
          m.harnesses = m.baseHarnesses.slice();
        }
        const dirs = [];
        const seen = new Set();
        const pushDir = (d) => { if (d && !seen.has(d)) { seen.add(d); dirs.push(d); } };
        (info.recent_dirs || []).forEach(pushDir);
        if (hostName === "local") (m.localDirs || []).forEach(pushDir);
        if (info.home) pushDir(info.home);
        m.dirChoices = dirs;
        if (resetDir || !m.values.dir) {
          m.values.dir = dirs[0] || info.home || (hostName === "local" ? "" : "~");
        }
        renderNewSessionModal();
        browseNewSessionDirs(m, m.values.dir || info.home || "~", true);
      } else {
        m.dirChoices = [];
        m.browsedDirs = [];
        renderNewSessionModal();
      }
    } catch (err) {
      if (S.modal !== m || m.hostSeq !== seq) return;
      m.hostState = { status: "offline", latency_ms: 0, os: "", home: "", error: err.message };
      m.dirChoices = [];
      m.browsedDirs = [];
      renderNewSessionModal();
    }
  }

  function scheduleBrowseNewSessionDirs(m, query) {
    if (!m || S.modal !== m) return;
    if (m.hostState && m.hostState.status === "offline") return;
    clearTimeout(m.dirBrowseTimer);
    m.dirBrowseTimer = setTimeout(() => browseNewSessionDirs(m, query, false), 180);
  }

  async function browseNewSessionDirs(m, query, quiet) {
    if (!m || S.modal !== m) return;
    if (m.hostState && m.hostState.status === "offline") return;
    const hostName = m.values.host || "local";
    const seq = ++m.dirBrowseSeq;
    if (!quiet) {
      m.dirBrowsing = true;
      renderNewSessionModal();
    }
    try {
      const res = await api(`/api/v1/hosts/${encodeURIComponent(hostName)}/dirs?prefix=${encodeURIComponent(query || "")}`);
      if (S.modal !== m || m.dirBrowseSeq !== seq || m.values.host !== hostName) return;
      m.dirBrowsing = false;
      if (!res.online) {
        m.hostState = { ...m.hostState, status: "offline", error: res.error || "host unreachable" };
        m.browsedDirs = [];
      } else {
        const list = [];
        const seen = new Set();
        const add = (d) => { if (d && !seen.has(d)) { seen.add(d); list.push(d); } };
        if (res.exists && res.prefix) add(res.prefix);
        (res.dirs || []).forEach(add);
        m.browsedDirs = list;
        if (!m.values.dir && (res.prefix || res.home)) {
          m.values.dir = res.prefix || res.home;
        }
      }
      renderNewSessionModal();
    } catch {
      if (S.modal !== m || m.dirBrowseSeq !== seq) return;
      m.dirBrowsing = false;
      renderNewSessionModal();
    }
  }

  function newSessionDropdownItems(m) {
    const f = m.fields[m.cursor];
    const q = m.ddFilter.trim().toLowerCase();
    let items = [];
    if (f === "host") {
      items = (m.hosts || ["local"]).map((h) => ({
        value: h,
        label: h,
        meta: h === "local" ? "this machine" : "remote host (SSH)",
      }));
    } else if (f === "harness") {
      items = m.harnesses.map((h) => ({ value: h, label: h, meta: h === "shell" ? "interactive terminal" : "agent harness", isHarness: true }));
    } else if (f === "dir") {
      const merged = [];
      const seen = new Set();
      const add = (d, meta) => {
        if (!d || seen.has(d)) return;
        seen.add(d);
        merged.push({ value: d, label: m.values.host === "local" ? tildeTail(d, 0) : d, meta });
      };
      (m.browsedDirs || []).forEach((d) => add(d, m.values.host === "local" ? "directory" : `${m.values.host} dir`));
      (m.dirChoices || []).forEach((d) => add(d, m.values.host === "local" ? "recent" : `${m.values.host} recent`));
      items = merged;
    } else if (f === "target") {
      items = m.targetChoices.slice();
    } else if (f === "model") {
      const set = m.modelsByHarness[m.values.harness] || new Set();
      items = [{ value: "", label: "(harness default)", meta: "" }, ...Array.from(set).map((md) => ({ value: md, label: md, meta: "" }))];
    }
    if (q) {
      items = items.filter((it) => it.label.toLowerCase().includes(q) || (it.value || "").toLowerCase().includes(q) || (it.meta || "").toLowerCase().includes(q));
      if ((f === "dir" || f === "target" || f === "model") && !items.some((it) => it.value === m.ddFilter.trim())) {
        items.push({ value: m.ddFilter.trim(), label: `Use "${m.ddFilter.trim()}"`, meta: "custom" });
      }
    }
    return items;
  }

  function renderNewSessionModal() {
    const m = S.modal;
    if (!m || m.type !== "new_session") return;
    const activeField = m.fields[m.cursor];
    const ddOpen = m.mode === "dropdown" || m.mode === "dropdown_filter";
    const ddItems = ddOpen ? newSessionDropdownItems(m) : [];
    if (ddOpen) {
      m.ddCursor = Math.max(0, Math.min(Math.max(0, ddItems.length - 1), m.ddCursor));
      m.ddItems = ddItems;
    }

    const fieldIdx = (key) => m.fields.indexOf(key);
    const rowHTML = (key, label, valueHTML, opts = {}) => {
      const idx = fieldIdx(key);
      if (idx < 0) return "";
      const active = m.cursor === idx;
      const editing = active && m.mode === "insert";
      const cls = `ns-row ${active ? "active" : ""} ${editing ? "editing" : ""}`;
      let ddHTML = "";
      if (active && ddOpen) {
        const emptyText = key === "dir" && m.dirBrowsing
          ? `Listing directories on ${esc(m.values.host)}…`
          : key === "dir" && m.hostState && m.hostState.status === "offline"
            ? `Host ${esc(m.values.host)} is offline`
            : "No matches";
        const listHTML = ddItems.map((it, di) => {
          const sel = di === m.ddCursor;
          const lbl = it.isHarness
            ? `<span class="h-badge ${harnessClass(it.value)}">${esc(it.label)}</span>`
            : `<span class="mono" style="font-size:12.5px">${esc(it.label)}</span>`;
          return `<div class="pop-row ${sel ? "selected" : ""}" data-nsdd="${di}">
            ${lbl}
            ${it.meta ? `<span class="c-dim mono" style="margin-left:auto;font-size:11px;overflow:hidden;text-overflow:ellipsis">${esc(it.meta)}</span>` : ""}
          </div>`;
        }).join("") || `<div class="pop-row c-dim">${emptyText}</div>`;
        const filterPH = key === "dir"
          ? `type / or ~/ to browse ${m.values.host} directories`
          : "i to filter or type custom value";
        ddHTML = `<div class="ns-dd">
          <div class="ns-dd-filter">
            <span class="c-cyan mono">${m.mode === "dropdown_filter" ? "INSERT /" : "/"}</span>
            <input id="ns-dd-in" type="text" value="${esc(m.ddFilter)}" placeholder="${esc(filterPH)}" ${m.mode === "dropdown_filter" ? "" : "readonly"}>
          </div>
          <div class="ns-dd-list">${listHTML}</div>
        </div>`;
      }
      return `<div class="${cls}" data-nsf="${idx}">
        <span class="ns-lbl">${esc(label)}</span>
        <div class="ns-ctrl">${valueHTML}${opts.caret ? `<span class="ns-caret">▾</span>` : ""}</div>
      </div>${ddHTML}`;
    };

    const hs = m.hostState || { status: "online" };
    let hostBadge = "";
    if (m.values.host !== "local") {
      if (hs.status === "checking") hostBadge = `<span class="c-yellow mono" style="font-size:11px;margin-left:8px">checking…</span>`;
      else if (hs.status === "online") hostBadge = `<span class="c-green mono" style="font-size:11px;margin-left:8px">online${hs.latency_ms ? ` · ${hs.latency_ms}ms` : ""}${hs.os ? ` · ${esc(hs.os)}` : ""}</span>`;
      else hostBadge = `<span class="c-red mono" style="font-size:11px;margin-left:8px">offline${hs.error ? `: ${esc(hs.error)}` : ""}</span>`;
    }
    const hostVal = `<span class="ns-val mono">${esc(m.values.host)}${hostBadge}</span>`;
    const hVal = `<span class="ns-val"><span class="h-badge ${harnessClass(m.values.harness)}">${esc(m.values.harness)}</span></span>`;
    const makeTextCtrl = (fieldKey, placeholder, mono = true) => {
      const active = activeField === fieldKey;
      if (active && m.mode === "insert") {
        return `<input id="ns-edit-in" class="ns-input" style="${mono ? "" : "font-family:var(--sans)"}" type="text" value="${esc(m.values[fieldKey])}" placeholder="${esc(placeholder)}" autocomplete="off" spellcheck="false">`;
      }
      const v = m.values[fieldKey];
      const disp = fieldKey === "dir" && m.values.host === "local" ? tildeTail(v, 0) : v;
      return v
        ? `<span class="ns-val ${mono ? "mono" : ""}">${esc(disp)}</span>`
        : `<span class="ns-val c-dim">${esc(placeholder)}</span>`;
    };
    const yoloCtrl = `<span class="ns-switch ${m.values.yolo ? "on" : ""}"><span class="ns-toggle-pill"></span><span>${m.values.yolo ? "Skip permission prompts" : "Standard approvals"}</span></span>`;
    const dirPlaceholder = m.values.host === "local"
      ? "/path/to/repo"
      : (hs.status === "checking" ? `Checking ${m.values.host}…` : hs.status === "offline" ? `${m.values.host} unavailable` : `Remote directory on ${m.values.host}`);
    const launchDisabled = m.values.host !== "local" && hs.status !== "online";
    const launchIdx = fieldIdx("launch");

    const bodyHTML = `<div class="ns-form">
      ${rowHTML("host", "Host", hostVal, { caret: true })}
      ${rowHTML("harness", "Harness", hVal, { caret: true })}
      ${rowHTML("dir", "Directory", makeTextCtrl("dir", dirPlaceholder), { caret: true })}
      ${rowHTML("target", m.parentLabel.charAt(0).toUpperCase() + m.parentLabel.slice(1), makeTextCtrl("target", "Default workspace"), { caret: true })}
      ${rowHTML("model", "Model", makeTextCtrl("model", "Harness default"), { caret: true })}
      ${rowHTML("args", "Arguments", makeTextCtrl("args", "Optional CLI flags"))}
      ${rowHTML("yolo", "Permissions", yoloCtrl)}
      <div class="ns-actions">
        <button type="button" class="term-btn" id="ns-cancel">Cancel</button>
        <button type="button" class="term-btn primary ${m.cursor === launchIdx ? "selected" : ""}" id="ns-launch" ${launchDisabled ? "disabled" : ""} style="${m.cursor === launchIdx ? "outline:2px solid var(--border-focus);outline-offset:2px" : ""}">${hs.status === "checking" ? "Checking…" : "Launch"}</button>
      </div>
    </div>`;

    const footHTML = ddOpen
      ? `<span><kbd class="kbd">j/k</kbd> select · <kbd class="kbd">i</kbd> filter · <kbd class="kbd">enter</kbd> choose · <kbd class="kbd">esc</kbd> back</span>`
      : m.mode === "insert"
        ? `<span><kbd class="kbd">enter</kbd> next · <kbd class="kbd">ctrl+enter</kbd> launch · <kbd class="kbd">esc</kbd> done editing</span>`
        : `<span><kbd class="kbd">j/k</kbd> move · <kbd class="kbd">enter</kbd> edit · <kbd class="kbd">space</kbd> toggle · <kbd class="kbd">ctrl+enter</kbd> launch</span>`;

    showModal(m.withArgs ? "New Session (with args)" : "New Session", "", bodyHTML, footHTML, 540);

    const bd = $("modal-backdrop");
    bd.querySelectorAll(".ns-row[data-nsf]").forEach((el) => {
      el.addEventListener("click", () => {
        const idx = Number(el.dataset.nsf);
        const f = m.fields[idx];
        m.cursor = idx;
        if (f === "yolo") {
          m.values.yolo = !m.values.yolo;
          m.mode = "normal";
        } else if (f === "host" || f === "harness" || f === "target" || f === "dir" || (f === "model" && (m.modelsByHarness[m.values.harness] || new Set()).size)) {
          m.mode = (m.mode === "dropdown" && activeField === f) ? "normal" : "dropdown";
          m.ddFilter = "";
          m.ddCursor = 0;
          if (f === "dir" && m.mode === "dropdown") {
            browseNewSessionDirs(m, m.values.dir || m.hostState.home || "~", false);
          }
        } else {
          m.mode = "insert";
        }
        renderNewSessionModal();
      });
    });
    bd.querySelectorAll("[data-nsdd]").forEach((el) => {
      el.addEventListener("click", (ev) => {
        ev.stopPropagation();
        m.ddCursor = Number(el.dataset.nsdd);
        commitNewSessionDropdown();
      });
    });
    $("ns-cancel")?.addEventListener("click", closeModal);
    $("ns-launch")?.addEventListener("click", submitNewSessionModal);

    const editIn = $("ns-edit-in");
    if (editIn) {
      editIn.focus();
      editIn.setSelectionRange(editIn.value.length, editIn.value.length);
      editIn.addEventListener("input", () => {
        m.values[activeField] = editIn.value;
        if (activeField === "target") m.selectedLocation = null;
        if (activeField === "dir") scheduleBrowseNewSessionDirs(m, editIn.value);
      });
    }
    const ddIn = $("ns-dd-in");
    if (ddIn && m.mode === "dropdown_filter") {
      ddIn.focus();
      ddIn.setSelectionRange(ddIn.value.length, ddIn.value.length);
      ddIn.addEventListener("input", () => {
        m.ddFilter = ddIn.value;
        m.ddCursor = 0;
        if (activeField === "dir") scheduleBrowseNewSessionDirs(m, ddIn.value);
        renderNewSessionModal();
      });
    }
  }

  function commitNewSessionDropdown() {
    const m = S.modal;
    if (!m || m.type !== "new_session") return;
    const f = m.fields[m.cursor];
    const picked = (m.ddItems || [])[m.ddCursor];
    if (picked) {
      const prevHost = m.values.host;
      m.values[f] = picked.value;
      if (f === "host") {
        m.hostTouched = true;
        m.mode = "normal";
        m.ddFilter = "";
        if (picked.value !== prevHost) {
          verifyNewSessionHost(m, picked.value, true);
          return;
        }
      } else if (f === "target") {
        m.selectedLocation = picked.loc || null;
        if (!m.hostTouched && m.hosts && m.hosts.length > 1) {
          const inferred = inferHostFromText(picked.value || picked.label || "", m.hosts);
          if (inferred && inferred !== m.values.host) {
            m.mode = "normal";
            m.ddFilter = "";
            verifyNewSessionHost(m, inferred, true);
            return;
          }
        }
      }
    }
    m.mode = "normal";
    m.ddFilter = "";
    renderNewSessionModal();
  }

  async function submitNewSessionModal() {
    const m = S.modal;
    if (!m || m.type !== "new_session") return;
    const hostName = (m.values.host || "local").trim();
    if (hostName !== "local" && m.hostState && m.hostState.status !== "online") {
      flash(m.hostState.status === "checking" ? `still verifying ${hostName}…` : `host ${hostName} is offline: ${m.hostState.error || "unreachable"}`, true);
      return;
    }
    const dir = (m.values.dir || "").trim();
    if (!dir) {
      flash("directory is required", true);
      m.cursor = m.fields.indexOf("dir");
      m.mode = "insert";
      renderNewSessionModal();
      return;
    }
    const argsRaw = (m.values.args || "").trim();
    const targetText = (m.values.target || "").trim();
    let exactLoc = m.selectedLocation || null;
    if (!exactLoc && targetText) {
      const hit = (m.targetChoices || []).find((c) => c.value === targetText && c.loc);
      if (hit) exactLoc = hit.loc;
    }
    const body = {
      host: hostName === "local" ? "" : hostName,
      harness: m.values.harness,
      dir,
      target: exactLoc ? "" : targetText,
      model: (m.values.model || "").trim(),
      yolo: !!m.values.yolo,
      args: argsRaw ? argsRaw.split(/\s+/) : [],
      focus: false,
    };
    if (exactLoc) body.location = exactLoc;
    closeModal();
    try {
      const res = await api("/api/v1/sessions", { method: "POST", body: JSON.stringify(body) });
      flash(`launched ${res.host ? `${res.host} ` : ""}${res.harness} (${(res.id || "").slice(0, 8)})`);
      if ((res.harness === "shell" || res.host) && S.terminalEnabled) {
        if (res.location && res.location.session_id && res.location.window_id) {
          openLocationTerminal(res.location, `${res.host ? `${res.host} · ` : ""}${res.harness} · ${tildeTail(res.dir, 0)}`, {
            paneId: res.pane_id || "",
            harness: res.harness,
          });
        }
      } else if (res.id) {
        openSessionWorkspace({
          id: res.id,
          harness: res.harness,
          title: tildeTail(res.dir, 0),
          dir: res.dir,
          state: "live",
          location_path: res.location ? (res.location.display_path || "") : "",
        }, { yolo: body.yolo, args: argsRaw });
      }
      refreshSnapshot();
    } catch (err) {
      flash(err.message, true);
    }
  }

  function openMoveSessionModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const ids = selectedSessionIDs();
    if (!ids.length) return;
    const liveLocs = (S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) => (r.kind === "parent" || r.kind === "target") && r.live);
    if (!liveLocs.length) { flash("no live Targets available", true); return; }
    S.modal = { type: "move", ids, cursor: 0, filter: "", typing: false, all: liveLocs };
    renderMoveModal();
  }

  function renderMoveModal() {
    const m = S.modal;
    const q = m.filter.trim().toLowerCase();
    m.items = q ? m.all.filter((r) => r.path.toLowerCase().includes(q)) : m.all;
    m.cursor = Math.max(0, Math.min(m.items.length - 1, m.cursor));
    const filterHTML = `<div class="modal-filter">
      <span class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
      <input id="pop-filter-in" type="text" value="${esc(m.filter)}" placeholder="i to filter live Targets" ${m.typing ? "" : "readonly"}>
    </div>`;
    const rowsHTML = m.items.map((r, i) => {
      const sel = i === m.cursor;
      const prefix = r.kind === "parent" ? "▦ " : " └─ ";
      return `<div class="pop-row ${sel ? "selected" : ""}" data-mi="${i}">
        <span class="${r.kind === "parent" ? "c-cyan-b" : ""}">${prefix}${esc(r.path)}</span>
      </div>`;
    }).join("") || `<div class="c-dim">No matching Targets</div>`;

    showModal(`Move to target (${m.ids.length})`, "", filterHTML + rowsHTML,
      `<span><b class="c-bold">enter</b> move  <b class="c-bold">i</b> filter  <b class="c-bold">esc</b> cancel</span>`, 540);

    $("modal-backdrop").querySelectorAll(".pop-row[data-mi]").forEach((el) => {
      el.addEventListener("click", () => { m.cursor = Number(el.dataset.mi); executeMoveModal(); });
    });
    const fin = $("pop-filter-in");
    if (m.typing && fin) {
      fin.focus();
      fin.setSelectionRange(fin.value.length, fin.value.length);
      fin.addEventListener("input", () => { m.filter = fin.value; renderMoveModal(); });
    }
  }

  async function executeMoveModal() {
    const m = S.modal;
    const dest = m && m.items && m.items[m.cursor];
    if (!dest) return;
    const ids = m.ids;
    closeModal();
    try {
      for (const id of ids) {
        await api(`/api/v1/sessions/${encodeURIComponent(id)}/move`, {
          method: "POST",
          body: JSON.stringify({ destination: serializeLocation(dest.loc) }),
        });
      }
      clearSelection();
      flash(`moved ${ids.length} session${ids.length === 1 ? "" : "s"} → ${dest.path}`);
    } catch (err) {
      flash(err.message, true);
    }
  }

  function openSimpleInputModal(title, label, initial, placeholder, onSubmit) {
    S.modal = { type: "plain" };
    showModal(title, "",
      `<form id="simple-form">
        <div class="term-input-row">
          <span class="c-cyan-b">${esc(label)} ❯</span>
          <input id="simple-in" class="term-input" type="text" value="${esc(initial)}" placeholder="${esc(placeholder)}">
          <button class="term-btn primary" type="submit">ok</button>
        </div>
      </form>`,
      `<span><b class="c-bold">enter</b> confirm  <b class="c-bold">esc</b> cancel</span>`, 520);
    const inp = $("simple-in");
    inp.focus();
    inp.select();
    $("simple-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const val = inp.value;
      closeModal();
      await onSubmit(val);
    });
  }

  function openConfirmModal(title, message, dangerLabel, onConfirm) {
    S.modal = { type: "confirm", onConfirm };
    showModal(title, "",
      `<p style="margin:4px 0 12px">${esc(message)}</p>
      <div style="display:flex;justify-content:flex-end;gap:8px">
        <button type="button" class="term-btn" id="cf-no">cancel (esc)</button>
        <button type="button" class="term-btn danger" id="cf-yes">${esc(dangerLabel)} (y/enter)</button>
      </div>`,
      `<span><b class="c-bold">y / enter</b> confirm  <b class="c-bold">n / esc</b> cancel</span>`, 460);
    $("cf-no").addEventListener("click", closeModal);
    $("cf-yes").addEventListener("click", async () => { closeModal(); await onConfirm(); });
  }

  function openRenameSessionModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const s = currentSession();
    if (!s) return;
    openSimpleInputModal("Rename session", "name", s.name || "", s.title || s.id, async (val) => {
      try {
        await api(`/api/v1/sessions/${encodeURIComponent(s.id)}`, { method: "PATCH", body: JSON.stringify({ name: val.trim() }) });
        flash("renamed session");
      } catch (err) { flash(err.message, true); }
    });
  }

  function openTagSessionModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const ids = selectedSessionIDs();
    if (!ids.length) return;
    openSimpleInputModal(`Tag ${ids.length} session${ids.length === 1 ? "" : "s"}`, "tag", "", "add tag, or -tag to remove", async (val) => {
      const words = val.trim().split(/\s+/).filter(Boolean);
      if (!words.length) return;
      const add = [], rem = [];
      for (const w of words) {
        if (w.startsWith("-") && w.length > 1) rem.push(w.slice(1));
        else add.push(w);
      }
      try {
        await Promise.all(ids.map((id) =>
          api(`/api/v1/sessions/${encodeURIComponent(id)}`, { method: "PATCH", body: JSON.stringify({ add_labels: add, remove_labels: rem }) })
        ));
        clearSelection();
        flash("updated tags");
      } catch (err) { flash(err.message, true); }
    });
  }

  function openResumeArgsModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const s = currentSession();
    if (!s) return;
    openSimpleInputModal("Resume with args", "args", "", "extra CLI flags", async (val) => {
      await resumeSession(s.id, false, val.trim());
      openSessionWorkspace(s, { yolo: false, args: val.trim() });
    });
  }

  function confirmKillSelected() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const ids = selectedSessionIDs();
    const all = (S.snap && S.snap.sessions) || [];
    const liveIds = ids.filter((id) => {
      const s = all.find((x) => x.id === id);
      return s && s.state === "live";
    });
    if (!liveIds.length) { flash("no live sessions selected", true); return; }
    openConfirmModal("Stop session", `Stop ${liveIds.length} running session${liveIds.length === 1 ? "" : "s"} and close pane?`, "stop", async () => {
      try {
        await Promise.all(liveIds.map((id) => api(`/api/v1/sessions/${encodeURIComponent(id)}`, { method: "DELETE" })));
        clearSelection();
        flash(`stopped ${liveIds.length} session${liveIds.length === 1 ? "" : "s"}`);
      } catch (err) { flash(err.message, true); }
    });
  }

  function openCreateLocationModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const r = selectedLocRow();
    const ctrl = (S.snap && S.snap.controls) || { ParentName: "workspace", ChildName: "target" };
    let parent = {}, label = ctrl.ParentName || "workspace", title = `New ${label}`;
    if ((r.kind === "parent" || r.kind === "target") && r.live) {
      parent = { instance: r.loc.instance, session_id: r.loc.session_id, session: r.loc.session };
      label = ctrl.ChildName || "target";
      title = `New ${label} in ${r.loc.session || r.loc.session_id}`;
    } else if (r.kind !== "all" && r.kind !== "live") {
      flash(`Cannot create here; select All Locations, Live Locations, or a live ${ctrl.ParentName}`, true);
      return;
    }
    openSimpleInputModal(title, label, "", "enter name", async (val) => {
      if (!val.trim()) return;
      try {
        await api("/api/v1/locations", { method: "POST", body: JSON.stringify({ parent, name: val.trim() }) });
        flash(`created ${val.trim()}`);
      } catch (err) { flash(err.message, true); }
    });
  }

  function openRenameLocationModal() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const r = selectedLocRow();
    if (!r.loc || r.closed) return;
    openSimpleInputModal("Rename location", "name", r.label, "new name", async (val) => {
      if (!val.trim()) return;
      try {
        await api("/api/v1/locations/action", {
          method: "POST",
          body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(r.loc), verb: "rename", value: val.trim() }),
        });
        flash(`renamed → ${val.trim()}`);
      } catch (err) { flash(err.message, true); }
    });
  }

  function confirmLocationCloseOrForget() {
    if (S.readOnly) { flash("read-only mode", true); return; }
    if (S.locMarks.size > 0) {
      const markedRows = S.locRows.filter((x) => S.locMarks.has(x.key) && x.loc);
      if (!markedRows.length) return;
      if (markedRows.some((x) => !x.closed)) {
        flash("cannot batch-forget: selection includes live Locations", true);
        return;
      }
      openConfirmModal("Forget closed locations", `Forget history for ${markedRows.length} marked closed Location${markedRows.length === 1 ? "" : "s"}?`, "forget", async () => {
        try {
          for (const item of markedRows) {
            await api("/api/v1/locations/action", {
              method: "POST",
              body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(item.loc), verb: "forget" }),
            });
          }
          clearSelection();
          flash(`forgot ${markedRows.length} location${markedRows.length === 1 ? "" : "s"}`);
        } catch (err) { flash(err.message, true); }
      });
      return;
    }
    const r = selectedLocRow();
    if (!r.loc) return;
    const verb = r.closed ? "forget" : "close";
    openConfirmModal(r.closed ? "Forget closed location" : "Close live location",
      `${r.closed ? "Forget history for" : "Close"} ${r.path}?`, verb, async () => {
        try {
          await api("/api/v1/locations/action", {
            method: "POST",
            body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(r.loc), verb }),
          });
          flash(`${verb}d ${r.label}`);
        } catch (err) { flash(err.message, true); }
      });
  }

  function openMoveOrSwapLocationModal(verb) {
    if (S.readOnly) { flash("read-only mode", true); return; }
    const src = selectedLocRow();
    if (src.kind !== "target" || src.closed || !src.loc) return;
    const candidates = (S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) => {
      if (!r.live || !r.loc) return false;
      if (verb === "swap") return r.kind === "target" && r.key !== src.key;
      return r.kind === "parent" && r.parentKey !== src.parentKey;
    });
    if (!candidates.length) {
      flash(verb === "swap" ? "no other live Targets to swap with" : "no other live parents to move into", true);
      return;
    }
    S.modal = { type: "loc_action", verb, src: src.loc, srcPath: src.path, cursor: 0, filter: "", typing: false, all: candidates };
    renderLocActionModal();
  }

  function renderLocActionModal() {
    const m = S.modal;
    const q = m.filter.trim().toLowerCase();
    m.items = q ? m.all.filter((r) => r.path.toLowerCase().includes(q)) : m.all;
    m.cursor = Math.max(0, Math.min(m.items.length - 1, m.cursor));
    const filterHTML = `<div class="modal-filter">
      <span class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
      <input id="pop-filter-in" type="text" value="${esc(m.filter)}" placeholder="i to filter" ${m.typing ? "" : "readonly"}>
    </div>`;
    const rowsHTML = m.items.map((r, i) => {
      const sel = i === m.cursor;
      const prefix = r.kind === "parent" ? "▦ " : " └─ ";
      return `<div class="pop-row ${sel ? "selected" : ""}" data-li="${i}">
        <span class="${r.kind === "parent" ? "c-cyan-b" : ""}">${prefix}${esc(r.path)}</span>
      </div>`;
    }).join("") || `<div class="c-dim">No matches</div>`;
    const title = m.verb === "swap" ? `Swap ${m.srcPath} with` : `Move ${m.srcPath} to`;
    showModal(title, "", filterHTML + rowsHTML,
      `<span><b class="c-bold">enter</b> ${esc(m.verb)}  <b class="c-bold">i</b> filter  <b class="c-bold">esc</b> cancel</span>`, 540);
    $("modal-backdrop").querySelectorAll(".pop-row[data-li]").forEach((el) => {
      el.addEventListener("click", () => { m.cursor = Number(el.dataset.li); executeLocActionModal(); });
    });
    const fin = $("pop-filter-in");
    if (m.typing && fin) {
      fin.focus();
      fin.setSelectionRange(fin.value.length, fin.value.length);
      fin.addEventListener("input", () => { m.filter = fin.value; renderLocActionModal(); });
    }
  }

  async function executeLocActionModal() {
    const m = S.modal;
    const dest = m && m.items && m.items[m.cursor];
    if (!dest) return;
    const { verb, src, srcPath } = m;
    closeModal();
    try {
      await api("/api/v1/locations/action", {
        method: "POST",
        body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(src), verb, destination: serializeLocation(dest.loc) }),
      });
      flash(`${verb === "swap" ? "swapped" : "moved"} ${srcPath} ↔ ${dest.path}`);
    } catch (err) { flash(err.message, true); }
  }

  // --- Pointer Drag Resizing (Sidebar, Split Divider, Columns) ---
  let activeDragEnd = null;
  function startDrag(opts) {
    if (activeDragEnd) activeDragEnd();
    const { captureEl, pointerId, cursor, onMove, onEnd } = opts;
    if (captureEl && pointerId != null) {
      try { captureEl.setPointerCapture(pointerId); } catch {}
    }
    const prevSelect = document.body.style.userSelect;
    const prevCursor = document.body.style.cursor;
    document.body.classList.add("dragging");
    document.body.style.userSelect = "none";
    if (cursor) document.body.style.cursor = cursor;

    let done = false;
    const end = () => {
      if (done) return;
      done = true;
      activeDragEnd = null;
      window.removeEventListener("pointermove", move);
      window.removeEventListener("pointerup", end);
      window.removeEventListener("pointercancel", end);
      window.removeEventListener("mouseup", end);
      window.removeEventListener("blur", end);
      window.removeEventListener("keydown", onKey);
      document.body.classList.remove("dragging");
      document.body.style.userSelect = prevSelect;
      document.body.style.cursor = prevCursor;
      if (captureEl && pointerId != null) {
        try {
          if (captureEl.hasPointerCapture(pointerId)) captureEl.releasePointerCapture(pointerId);
        } catch {}
      }
      $("loc-divider").classList.remove("active");
      $("pane-divider").classList.remove("active");
      if (onEnd) onEnd();
    };
    const move = (ev) => {
      if (pointerId != null && ev.pointerId !== pointerId) return;
      if (ev.buttons === 0) { end(); return; }
      onMove(ev);
    };
    const onKey = (ev) => {
      if (ev.key === "Escape") { ev.preventDefault(); end(); }
    };
    activeDragEnd = end;
    window.addEventListener("pointermove", move);
    window.addEventListener("pointerup", end);
    window.addEventListener("pointercancel", end);
    window.addEventListener("mouseup", end);
    window.addEventListener("blur", end);
    window.addEventListener("keydown", onKey);
  }

  $("loc-divider").addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const div = $("loc-divider");
    div.classList.add("active");
    startDrag({
      captureEl: div,
      pointerId: e.pointerId,
      cursor: "col-resize",
      onMove: (ev) => {
        S.sidebarFitPrev = 0;
        S.sidebarWidthCh = Math.max(18, Math.min(58, Math.round(ev.clientX / 8.6)));
        renderLocations();
      },
      onEnd: saveSplits,
    });
  });

  $("pane-divider").addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const div = $("pane-divider");
    div.classList.add("active");
    const rect = $("workspace").getBoundingClientRect();
    startDrag({
      captureEl: div,
      pointerId: e.pointerId,
      cursor: S.layout === "side-by-side" ? "col-resize" : "row-resize",
      onMove: (ev) => {
        if (S.layout === "side-by-side") {
          S.sideSplit = Math.max(20, Math.min(80, Math.round(((ev.clientX - rect.left) / rect.width) * 100)));
        } else {
          S.stackedSplit = Math.max(15, Math.min(85, Math.round(((ev.clientY - rect.top) / rect.height) * 100)));
        }
        applyLayoutDOM();
      },
      onEnd: saveSplits,
    });
  });

  function startColResize(e, ci) {
    if (e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();
    const key = S.columns[ci];
    const startX = e.clientX;
    const startW = colWidth(key);
    startDrag({
      pointerId: e.pointerId,
      cursor: "col-resize",
      onMove: (ev) => {
        const deltaCh = Math.round((ev.clientX - startX) / 7.8);
        S.colWidths[key] = Math.max(3, Math.min(90, startW + deltaCh));
        renderSessions();
      },
    });
  }

  // --- Universal Multiplexer Controls (Ctrl-s prefix works across EVERY tile: Surface, Command Input, AND Live PTY) ---
  window.addEventListener("keydown", (e) => {
    if (!$("auth-gate").hidden || S.modal || !S.target) return;
    const T = S.target;

    // Universal prefix trigger: Ctrl-s
    const isCtrlS = e.ctrlKey && !e.metaKey && !e.altKey && !e.shiftKey && e.key.toLowerCase() === "s";
    if (isCtrlS) {
      e.preventDefault();
      e.stopPropagation();
      if (e.repeat) return;
      if (T.prefix) {
        clearTargetPrefix();
        const ap = activeTargetPane();
        const ptySt = ap && T.ptyMap[ap.pane_id];
        if (ptySt && effectivePaneMode(ap) === "pty") ptySt.sendBytes(new Uint8Array([0x13]));
      } else {
        T.resizeUntil = 0;
        if (T.modalChord) setTargetModalChord("");
        T.prefix = true;
        renderTargetBar();
        T.prefixTimer = setTimeout(() => {
          clearTargetPrefix();
        }, 1400);
      }
      return;
    }

    // Active modal which-key chord (Ctrl-s Space -> p -> r -> h/j/k/l)
    if (T.modalChord) {
      if (e.key === "Shift" || e.key === "Control" || e.key === "Alt" || e.key === "Meta") {
        e.preventDefault();
        e.stopPropagation();
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      const k = e.key;
      const kl = k.toLowerCase();
      if (k === "Escape" || (T.modalChord === "resize" && (k === "Enter" || kl === "q"))) {
        setTargetModalChord("");
        return;
      }
      if (T.modalChord === "root") {
        if (kl === "p") { setTargetModalChord("pane"); return; }
        if (kl === "w") { setTargetModalChord("window"); return; }
        setTargetModalChord("");
        if (kl === "l") { runTargetAction("next_layout"); return; }
        if (kl === "t") { toggleActivePaneMode(); return; }
        if (kl === "a") { closeWorkspace(true); return; }
        return;
      }
      if (T.modalChord === "pane") {
        if (kl === "r") { setTargetModalChord("resize"); return; }
        setTargetModalChord("");
        if (k === "h" || k === "ArrowLeft") { runTargetAction("focus_pane", { direction: "left" }); return; }
        if (k === "j" || k === "ArrowDown") { runTargetAction("focus_pane", { direction: "down" }); return; }
        if (k === "k" || k === "ArrowUp") { runTargetAction("focus_pane", { direction: "up" }); return; }
        if (k === "l" || k === "ArrowRight") { runTargetAction("focus_pane", { direction: "right" }); return; }
        if (kl === "v" || k === "%" || k === "|") { runTargetAction("split_h"); return; }
        if (kl === "s" || k === "\"" || k === "-") { runTargetAction("split_v"); return; }
        if (kl === "z") { runTargetAction("zoom_pane"); return; }
        if (kl === "x") { runTargetAction("close_pane"); return; }
        if (k === "{") { runTargetAction("swap_pane", { direction: "up" }); return; }
        if (k === "}") { runTargetAction("swap_pane", { direction: "down" }); return; }
        if (kl === "t") { toggleActivePaneMode(); return; }
        return;
      }
      if (T.modalChord === "resize") {
        const stepMap = {
          h: ["left", 5], ArrowLeft: ["left", 5], H: ["left", 10],
          j: ["down", 3], ArrowDown: ["down", 3], J: ["down", 6],
          k: ["up", 3], ArrowUp: ["up", 3], K: ["up", 6],
          l: ["right", 5], ArrowRight: ["right", 5], L: ["right", 10],
        };
        if (stepMap[k]) {
          const [direction, amount] = stepMap[k];
          runTargetAction("resize_pane", { direction, amount });
          return;
        }
        setTargetModalChord("");
        return;
      }
      if (T.modalChord === "window") {
        setTargetModalChord("");
        if (kl === "c") { runTargetAction("new_target"); return; }
        if (kl === "n") { runTargetAction("next_target"); return; }
        if (kl === "p") { runTargetAction("prev_target"); return; }
        if (kl === "l") { runTargetAction("next_layout"); return; }
        return;
      }
      setTargetModalChord("");
      return;
    }

    // Active Ctrl-s prefix command dispatch
    if (T.prefix) {
      if (e.key === "Shift" || e.key === "Control" || e.key === "Alt" || e.key === "Meta") {
        e.preventDefault();
        e.stopPropagation();
        return;
      }
      e.preventDefault();
      e.stopPropagation();
      clearTargetPrefix();
      const k = e.key;
      const kl = k.toLowerCase();
      if (k === "Escape") return;
      if (k === " ") { setTargetModalChord("root"); return; }
      if (kl === "a") { closeWorkspace(true); return; }
      if (k === "%" || k === "|") { runTargetAction("split_h"); return; }
      if (k === "\"" || k === "-") { runTargetAction("split_v"); return; }
      if (k === "h" || k === "ArrowLeft") { runTargetAction("focus_pane", { direction: "left" }); return; }
      if (k === "j" || k === "ArrowDown") { runTargetAction("focus_pane", { direction: "down" }); return; }
      if (k === "k" || k === "ArrowUp") { runTargetAction("focus_pane", { direction: "up" }); return; }
      if (k === "l" || k === "ArrowRight") { runTargetAction("focus_pane", { direction: "right" }); return; }
      if (k === "H" || k === "J" || k === "K" || k === "L") {
        const dirMap = { H: ["left", 5], J: ["down", 3], K: ["up", 3], L: ["right", 5] };
        const [direction, amount] = dirMap[k];
        T.resizeUntil = Date.now() + 750;
        renderTargetBar();
        runTargetAction("resize_pane", { direction, amount });
        return;
      }
      if (kl === "z") { runTargetAction("zoom_pane"); return; }
      if (kl === "x") { runTargetAction("close_pane"); return; }
      if (k === "{") { runTargetAction("swap_pane", { direction: "up" }); return; }
      if (k === "}") { runTargetAction("swap_pane", { direction: "down" }); return; }
      if (kl === "c") { runTargetAction("new_target"); return; }
      if (kl === "n") { runTargetAction("next_target"); return; }
      if (kl === "p") { runTargetAction("prev_target"); return; }
      if (kl === "t") { toggleActivePaneMode(); return; }
      return;
    }

    // Repeatable resize window right after Ctrl-s H/J/K/L (never sticks: auto-expires in 750ms or on any other key)
    if (T.resizeUntil && Date.now() < T.resizeUntil) {
      const dirMap = {
        H: ["left", 5], J: ["down", 3], K: ["up", 3], L: ["right", 5],
        ArrowLeft: ["left", 5], ArrowDown: ["down", 3], ArrowUp: ["up", 3], ArrowRight: ["right", 5],
      };
      if (dirMap[e.key]) {
        e.preventDefault();
        e.stopPropagation();
        const [direction, amount] = dirMap[e.key];
        T.resizeUntil = Date.now() + 750;
        runTargetAction("resize_pane", { direction, amount });
        return;
      }
      T.resizeUntil = 0;
      renderTargetBar();
    } else if (T.resizeUntil) {
      T.resizeUntil = 0;
      renderTargetBar();
    }
  }, true);

  // --- Global Keyboard Engine (Exact AX Keybindings) ---
  document.addEventListener("keydown", (e) => {
    // Allow auth gate native typing
    if (!$("auth-gate").hidden) return;

    // 1. Active modal handling (follows AGENTS.md Vim popup rules)
    if (S.modal) {
      const m = S.modal;
      if (e.ctrlKey && e.key.toLowerCase() === "c") {
        e.preventDefault();
        closeModal();
        return;
      }
      if (m.type === "new_session") {
        if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
          e.preventDefault();
          submitNewSessionModal();
          return;
        }
        const f = m.fields[m.cursor];
        if (m.mode === "dropdown_filter") {
          if (e.key === "Escape") { e.preventDefault(); m.mode = "dropdown"; renderNewSessionModal(); return; }
          if (e.key === "Enter") { e.preventDefault(); commitNewSessionDropdown(); return; }
          if (e.key === "ArrowDown") { e.preventDefault(); m.ddCursor = Math.min((m.ddItems || []).length - 1, m.ddCursor + 1); renderNewSessionModal(); return; }
          if (e.key === "ArrowUp") { e.preventDefault(); m.ddCursor = Math.max(0, m.ddCursor - 1); renderNewSessionModal(); return; }
          return;
        }
        if (m.mode === "dropdown") {
          if (e.key === "Escape") { e.preventDefault(); m.mode = "normal"; m.ddFilter = ""; renderNewSessionModal(); return; }
          if (e.key === "i" || e.key === "/") { e.preventDefault(); m.mode = "dropdown_filter"; renderNewSessionModal(); return; }
          if (e.key === "j" || e.key === "ArrowDown") { e.preventDefault(); m.ddCursor = Math.min((m.ddItems || []).length - 1, m.ddCursor + 1); renderNewSessionModal(); return; }
          if (e.key === "k" || e.key === "ArrowUp") { e.preventDefault(); m.ddCursor = Math.max(0, m.ddCursor - 1); renderNewSessionModal(); return; }
          if (e.key === "Enter") { e.preventDefault(); commitNewSessionDropdown(); return; }
          return;
        }
        if (m.mode === "insert") {
          if (e.key === "Escape") { e.preventDefault(); m.mode = "normal"; renderNewSessionModal(); return; }
          if (e.key === "Enter") {
            e.preventDefault();
            m.mode = "normal";
            m.cursor = Math.min(m.fields.length - 1, m.cursor + 1);
            renderNewSessionModal();
            return;
          }
          if (e.key === "Tab") {
            e.preventDefault();
            m.mode = "normal";
            m.cursor = (m.cursor + (e.shiftKey ? -1 : 1) + m.fields.length) % m.fields.length;
            renderNewSessionModal();
            return;
          }
          return;
        }
        // NORMAL mode in New Session modal
        if (e.key === "Escape") { e.preventDefault(); closeModal(); return; }
        if (e.key === "j" || e.key === "ArrowDown" || (e.key === "Tab" && !e.shiftKey)) {
          e.preventDefault();
          m.cursor = (m.cursor + 1) % m.fields.length;
          renderNewSessionModal();
          return;
        }
        if (e.key === "k" || e.key === "ArrowUp" || (e.key === "Tab" && e.shiftKey)) {
          e.preventDefault();
          m.cursor = (m.cursor - 1 + m.fields.length) % m.fields.length;
          renderNewSessionModal();
          return;
        }
        if (e.key === "h" || e.key === "ArrowLeft" || e.key === "l" || e.key === "ArrowRight") {
          const dir = (e.key === "l" || e.key === "ArrowRight") ? 1 : -1;
          if (f === "host" && m.hosts && m.hosts.length > 1) {
            e.preventDefault();
            const hi = m.hosts.indexOf(m.values.host);
            const nextHost = m.hosts[(hi + dir + m.hosts.length) % m.hosts.length];
            m.hostTouched = true;
            verifyNewSessionHost(m, nextHost, true);
            return;
          }
          if (f === "harness") {
            e.preventDefault();
            const hi = m.harnesses.indexOf(m.values.harness);
            m.values.harness = m.harnesses[(hi + dir + m.harnesses.length) % m.harnesses.length];
            renderNewSessionModal();
            return;
          }
          if (f === "yolo") {
            e.preventDefault();
            m.values.yolo = !m.values.yolo;
            renderNewSessionModal();
            return;
          }
        }
        if (e.key === " ") {
          e.preventDefault();
          if (f === "yolo") { m.values.yolo = !m.values.yolo; renderNewSessionModal(); return; }
          if (f === "host" || f === "harness" || f === "dir" || f === "target" || f === "model") {
            m.mode = "dropdown"; m.ddFilter = ""; m.ddCursor = 0;
            if (f === "dir") browseNewSessionDirs(m, m.values.dir || m.hostState.home || "~", false);
            renderNewSessionModal();
            return;
          }
          if (f === "launch") { submitNewSessionModal(); return; }
        }
        if (e.key === "i") {
          e.preventDefault();
          if (f === "dir" || f === "target" || f === "model" || f === "args") {
            m.mode = "insert"; renderNewSessionModal(); return;
          }
          if (f === "host" || f === "harness") {
            m.mode = "dropdown_filter"; m.ddFilter = ""; m.ddCursor = 0; renderNewSessionModal(); return;
          }
        }
        if (e.key === "Enter") {
          e.preventDefault();
          if (f === "launch") { submitNewSessionModal(); return; }
          if (f === "yolo") { m.values.yolo = !m.values.yolo; renderNewSessionModal(); return; }
          if (f === "host" || f === "harness" || f === "target" || f === "dir" || (f === "model" && (m.modelsByHarness[m.values.harness] || new Set()).size)) {
            m.mode = "dropdown"; m.ddFilter = ""; m.ddCursor = 0;
            if (f === "dir") browseNewSessionDirs(m, m.values.dir || m.hostState.home || "~", false);
            renderNewSessionModal();
            return;
          }
          m.mode = "insert";
          renderNewSessionModal();
          return;
        }
        return;
      }
      if (m.type === "help") {
        if (e.key === "Escape" || e.key === "?" || e.key === "q") {
          e.preventDefault();
          closeModal();
        }
        return;
      }
      if (m.type === "confirm") {
        if (e.key === "Escape" || e.key === "n" || e.key === "N") { e.preventDefault(); closeModal(); }
        else if (e.key === "Enter" || e.key === "y" || e.key === "Y") { e.preventDefault(); const fn = m.onConfirm; closeModal(); fn(); }
        return;
      }
      if (m.type === "plain") {
        if (e.key === "Escape") { e.preventDefault(); closeModal(); }
        return;
      }
      // Vim filterable popups (columns / move / loc_action)
      if (m.type === "columns" || m.type === "move" || m.type === "loc_action") {
        const redraw = () => {
          if (m.type === "columns") renderColumnsModal();
          else if (m.type === "move") renderMoveModal();
          else renderLocActionModal();
        };
        if (m.typing) {
          if (e.key === "Escape" || e.key === "Enter") {
            e.preventDefault();
            m.typing = false;
            redraw();
          }
          return;
        }
        if (e.key === "Escape") { e.preventDefault(); closeModal(); return; }
        if (e.key === "i" || e.key === "/") {
          e.preventDefault();
          m.typing = true;
          redraw();
          return;
        }
        if (e.key === "j" || e.key === "ArrowDown") {
          e.preventDefault();
          m.cursor = Math.min((m.items || []).length - 1, m.cursor + 1);
          redraw();
          return;
        }
        if (e.key === "k" || e.key === "ArrowUp") {
          e.preventDefault();
          m.cursor = Math.max(0, m.cursor - 1);
          redraw();
          return;
        }
        if (m.type === "columns") {
          if (e.key === " " || e.key === "Enter") { e.preventDefault(); toggleColumnInModal(); return; }
          if (e.key === "J") { e.preventDefault(); reorderColumnInModal(1); return; }
          if (e.key === "K") { e.preventDefault(); reorderColumnInModal(-1); return; }
        } else if (m.type === "move" && e.key === "Enter") {
          e.preventDefault();
          executeMoveModal();
          return;
        } else if (m.type === "loc_action" && e.key === "Enter") {
          e.preventDefault();
          executeLocActionModal();
          return;
        }
      }
      return;
    }

    // 2. Active Spatial AX Target Canvas (multi-pane Surface / PTY navigation)
    if (S.target) {
      const T = S.target;
      const ap = activeTargetPane();
      if (!ap) return;
      const tile = T.tileEls[ap.pane_id];
      const mode = effectivePaneMode(ap);

      // Inside a live PTY pane
      if (mode === "pty" || (document.activeElement && tile && tile.querySelector(".pane-pty-wrap")?.contains(document.activeElement))) {
        const ps = T.ptyMap[ap.pane_id];
        if (ps && ps.exited) {
          if ((e.key === "r" || e.key === "R") && ps.reconnect) {
            e.preventDefault();
            ps.reconnect();
          } else if (e.key === "Escape" || e.key === "Enter" || e.key === "q") {
            e.preventDefault();
            closeWorkspace(true);
          }
        }
        return;
      }

      const st = ensurePaneTurnState(ap);
      const searchIn = tile ? tile.querySelector(".surf-search-in") : null;
      const cmdIn = tile ? tile.querySelector(".surf-cmd-in") : null;
      const sc = tile ? tile.querySelector(".surf-scroll") : null;

      // Active pane search input
      if (searchIn && document.activeElement === searchIn) {
        if (e.key === "Escape") {
          e.preventDefault();
          st.searchOpen = false;
          st.searchQuery = "";
          st.searchIdx = -1;
          searchIn.blur();
          renderPaneSurface(ap);
        } else if (e.key === "Enter") {
          e.preventDefault();
          st.searchIdx++;
          searchIn.blur();
          renderPaneSurface(ap);
        }
        return;
      }

      // Active pane command input (handled by textarea listener; don't steal typing)
      if (cmdIn && document.activeElement === cmdIn) return;

      // Surface NORMAL mode navigation & pane controls
      if (e.key === "Escape") {
        e.preventDefault();
        if (st.searchQuery) {
          st.searchOpen = false; st.searchQuery = ""; st.searchIdx = -1; renderPaneSurface(ap);
        } else {
          closeWorkspace(true);
        }
        return;
      }
      if (e.key === "q") { e.preventDefault(); closeWorkspace(true); return; }
      if (sc) {
        if (e.key === "j" || e.key === "ArrowDown") { e.preventDefault(); sc.scrollTop += 64; return; }
        if (e.key === "k" || e.key === "ArrowUp") { e.preventDefault(); sc.scrollTop -= 64; return; }
        if (e.ctrlKey && e.key.toLowerCase() === "d") { e.preventDefault(); sc.scrollTop += Math.max(180, sc.clientHeight * 0.5); return; }
        if (e.ctrlKey && e.key.toLowerCase() === "u") { e.preventDefault(); sc.scrollTop -= Math.max(180, sc.clientHeight * 0.5); return; }
        if (e.key === "g") { e.preventDefault(); sc.scrollTop = 0; return; }
        if (e.key === "G") { e.preventDefault(); sc.scrollTop = sc.scrollHeight; return; }
      }
      if (e.key === "/" && searchIn) {
        e.preventDefault();
        st.searchOpen = true;
        renderPaneSurface(ap);
        searchIn.focus();
        return;
      }
      if (e.key === "n" && st.searchQuery) { e.preventDefault(); st.searchIdx++; renderPaneSurface(ap); return; }
      if (e.key === "N" && st.searchQuery) { e.preventDefault(); st.searchIdx--; renderPaneSurface(ap); return; }
      if ((e.key === "i" || e.key === "a") && !S.readOnly && cmdIn) {
        e.preventDefault();
        cmdIn.focus();
        return;
      }
      if (e.key === "t" && S.terminalEnabled) {
        e.preventDefault();
        toggleActivePaneMode();
        return;
      }
      if (e.key === "r") {
        e.preventDefault();
        refreshTargetLayout(true);
        loadPaneTurns(ap, true);
        return;
      }
      if (e.key === "Y" && !S.readOnly) {
        e.preventDefault();
        const sess = (ap.session_id ? liveSessionById(ap.session_id) : null) || ap.session;
        if (sess) toggleYoloBySession(sess);
        return;
      }
      if (e.ctrlKey && e.key.toLowerCase() === "c" && !S.readOnly) {
        e.preventDefault();
        interruptPane(ap);
        return;
      }
      return;
    }

    // 2. Send bar input
    if (document.activeElement === $("send-input")) {
      if (e.key === "Escape") {
        e.preventDefault();
        S.sendOpen = false;
        $("send-input").blur();
        renderPreview();
      }
      return;
    }

    // 3. Locations filter input (INSERT)
    if (S.locTyping) {
      if (e.key === "Escape") {
        e.preventDefault();
        S.locTyping = false;
        S.locQuery = "";
        $("loc-filter-input").blur();
        recomputeAndRender();
      } else if (e.key === "Enter") {
        e.preventDefault();
        S.locTyping = false;
        $("loc-filter-input").blur();
        recomputeAndRender();
      } else if (e.key === "ArrowDown") {
        e.preventDefault();
        selectLocByIndex(locIndex() + 1);
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        selectLocByIndex(locIndex() - 1);
      }
      return;
    }

    // 4. Sessions filter / search input (INSERT)
    if (S.mode !== "normal") {
      if (e.key === "Escape") { e.preventDefault(); cancelPrompt(); return; }
      if (e.key === "Enter") { e.preventDefault(); commitPrompt(); return; }
      if (e.key === "ArrowDown") { e.preventDefault(); moveSessionCursor(S.cursor + 1); return; }
      if (e.key === "ArrowUp") { e.preventDefault(); moveSessionCursor(S.cursor - 1); return; }
      return;
    }

    // Ignore if user is typing in any unexpected input
    const tag = (document.activeElement && document.activeElement.tagName) || "";
    if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return;

    const nk = normKeyEvent(e);
    if (!nk) return;

    // Esc in NORMAL mode
    if (nk === "esc") {
      e.preventDefault();
      if (S.sendOpen) { S.sendOpen = false; renderPreview(); return; }
      if (S.visualAnchor >= 0 || S.marks.size > 0 || S.locVisualAnchor || S.locMarks.size > 0) {
        clearSelection();
        return;
      }
      if (S.focus === "locations" && S.locQuery) {
        S.locQuery = "";
        recomputeAndRender();
        return;
      }
      if (S.committedMode) {
        clearFilter();
        return;
      }
      if (S.focus === "preview") {
        S.focus = "sessions";
        render();
        return;
      }
      if (S.focus === "sessions" && !S.sidebarHidden) {
        S.focus = "locations";
        render();
        return;
      }
      return;
    }

    // Enter
    if (nk === "enter") {
      e.preventDefault();
      if (S.focus === "locations") activateLocationEnter();
      else activateSessionEnter();
      return;
    }

    // Send bar shortcut ':' and host-focus shortcut 'f'
    if (nk === ":") {
      e.preventDefault();
      openSendBar();
      return;
    }
    if (nk === "f" && S.focus === "sessions") {
      e.preventDefault();
      focusHostSession(currentSession());
      return;
    }

    // Direct arrow keys always work regardless of overrides
    if (nk === "down") {
      e.preventDefault();
      if (S.focus === "locations") selectLocByIndex(locIndex() + 1);
      else moveSessionCursor(S.cursor + 1);
      return;
    }
    if (nk === "up") {
      e.preventDefault();
      if (S.focus === "locations") selectLocByIndex(locIndex() - 1);
      else moveSessionCursor(S.cursor - 1);
      return;
    }

    // Locations-specific keys when Locations has focus
    if (S.focus === "locations") {
      const curLoc = selectedLocRow();
      if (nk === "/") { e.preventDefault(); startPrompt("search"); return; }
      if (nk === "space") { e.preventDefault(); toggleFold(); return; }
      if (nk === "-") { e.preventDefault(); setAllLocParentsCollapsed(true); return; }
      if (nk === "=" || nk === "+") { e.preventDefault(); setAllLocParentsCollapsed(false); return; }
      if (nk === "left" || nk === "h") {
        e.preventDefault();
        if (curLoc.kind === "parent" && curLoc.childCount > 0 && !curLoc.collapsed) {
          toggleLocParentFold(curLoc.parentKey);
        } else if (curLoc.kind === "target" && curLoc.parentKey) {
          S.locSelectedKey = "parent:" + curLoc.parentKey;
          recomputeAndRender();
        }
        return;
      }
      if (nk === "right" || nk === "l") {
        e.preventDefault();
        if (curLoc.kind === "parent" && curLoc.childCount > 0 && curLoc.collapsed) {
          toggleLocParentFold(curLoc.parentKey);
        } else {
          S.focus = "sessions";
          render();
        }
        return;
      }
      if (nk === "t") { e.preventDefault(); openCreateLocationModal(); return; }
      if (nk === "R") { e.preventDefault(); openRenameLocationModal(); return; }
      if (nk === "x") { e.preventDefault(); confirmLocationCloseOrForget(); return; }
      if (nk === "M") { e.preventDefault(); openMoveOrSwapLocationModal("move"); return; }
      if (nk === "S") { e.preventDefault(); openMoveOrSwapLocationModal("swap"); return; }
      if (nk === "s") { e.preventDefault(); S.locDesc = !S.locDesc; recomputeAndRender(); return; }
      if (nk === "g") { e.preventDefault(); selectLocByIndex(0); return; }
      if (nk === "G") { e.preventDefault(); selectLocByIndex(S.locRows.length - 1); return; }
    }

    const act = S.keyToAction[nk];
    if (!act) return;
    e.preventDefault();

    switch (act) {
      case "down":
        if (S.focus === "locations") selectLocByIndex(locIndex() + 1);
        else if (S.focus === "preview") scrollPreview(24);
        else moveSessionCursor(S.cursor + 1);
        break;
      case "up":
        if (S.focus === "locations") selectLocByIndex(locIndex() - 1);
        else if (S.focus === "preview") scrollPreview(-24);
        else moveSessionCursor(S.cursor - 1);
        break;
      case "top":
        if (S.focus === "locations") selectLocByIndex(0);
        else if (S.focus === "preview") $("preview-scroll").scrollTop = 0;
        else moveSessionCursor(0);
        break;
      case "bottom":
        if (S.focus === "locations") selectLocByIndex(S.locRows.length - 1);
        else if (S.focus === "preview") $("preview-scroll").scrollTop = $("preview-scroll").scrollHeight;
        else moveSessionCursor(S.rows.length - 1);
        break;
      case "half_down":
        if (S.focus === "locations") selectLocByIndex(locIndex() + 8);
        else if (S.focus === "preview") scrollPreview(Math.max(120, $("preview-scroll").clientHeight / 2));
        else moveSessionCursor(S.cursor + pageRowsCount());
        break;
      case "half_up":
        if (S.focus === "locations") selectLocByIndex(locIndex() - 8);
        else if (S.focus === "preview") scrollPreview(-Math.max(120, $("preview-scroll").clientHeight / 2));
        else moveSessionCursor(S.cursor - pageRowsCount());
        break;
      case "col_prev": selectColDelta(-1); break;
      case "col_next": selectColDelta(1); break;
      case "sort": sortBySelectedCol(); break;
      case "col_narrow": adjustSelectedColWidth(-3); break;
      case "col_widen": adjustSelectedColWidth(3); break;
      case "col_expand": snapSelectedColWidth(); break;
      case "locations": toggleLocations(); break;
      case "focus_locations":
        if (S.sidebarHidden) S.sidebarHidden = false;
        S.focus = "locations";
        render();
        break;
      case "focus_sessions": S.focus = "sessions"; render(); break;
      case "layout": toggleLayout(); break;
      case "columns": openColumnsModal(); break;
      case "scope": cycleState(); break;
      case "group_by": cycleGroup(); break;
      case "fold": toggleFold(); break;
      case "collapse_all": collapseAllGroups(true); break;
      case "expand_all": collapseAllGroups(false); break;
      case "toggle_closed": toggleClosedHistory(); break;
      case "reset_view": resetView(); break;
      case "filter":
        if (S.focus === "locations") startLocationFilter();
        else startPrompt("filter");
        break;
      case "filter_col": startPrompt("filter_col"); break;
      case "search": startPrompt("search"); break;
      case "next_match": jumpMatch(1); break;
      case "prev_match": jumpMatch(-1); break;
      case "preview_down": scrollPreview(24); break;
      case "preview_up": scrollPreview(-24); break;
      case "preview_half_down": scrollPreview(Math.max(120, $("preview-scroll").clientHeight / 2)); break;
      case "preview_half_up": scrollPreview(-Math.max(120, $("preview-scroll").clientHeight / 2)); break;
      case "preview_top": $("preview-scroll").scrollTop = 0; break;
      case "preview_bottom": $("preview-scroll").scrollTop = $("preview-scroll").scrollHeight; break;
      case "visual": toggleVisual(); break;
      case "mark": toggleMarkAndAdvance(); break;
      case "yank": yankSessionID(); break;
      case "permissions": toggleYoloCurrent(); break;
      case "toggle_archived": toggleArchiveSelected(); break;
      case "rename": openRenameSessionModal(); break;
      case "label": openTagSessionModal(); break;
      case "move": openMoveSessionModal(); break;
      case "new": openNewSessionModal(false); break;
      case "new_args": openNewSessionModal(true); break;
      case "open_window": {
        const cur = currentSession();
        if (cur) openSessionWorkspace(cur, { yolo: false, args: "" });
        break;
      }
      case "open_args": openResumeArgsModal(); break;
      case "kill": confirmKillSelected(); break;
      case "help": openHelpModal(); break;
      case "quit": returnToLastOrLatestSession(); break;
    }
  });

  // Live input listeners
  $("prompt-input").addEventListener("input", () => {
    S.query = $("prompt-input").value;
    if (S.mode === "search") runTranscriptSearch(S.query);
    else recomputeAndRender();
  });

  $("loc-filter-input").addEventListener("input", () => {
    S.locQuery = $("loc-filter-input").value;
    recomputeAndRender();
  });
  $("loc-filter-input").addEventListener("focus", () => {
    S.focus = "locations";
    S.locTyping = true;
    renderLocations();
    renderNavbar();
  });
  $("loc-filter-input").addEventListener("blur", () => {
    S.locTyping = false;
    renderLocations();
    renderNavbar();
  });
  $("loc-filter-clear")?.addEventListener("click", () => {
    S.locQuery = "";
    S.locTyping = false;
    $("loc-filter-input").value = "";
    recomputeAndRender();
  });
  $("loc-collapse-all")?.addEventListener("click", () => {
    S.focus = "locations";
    setAllLocParentsCollapsed(true);
  });
  $("loc-expand-all")?.addEventListener("click", () => {
    S.focus = "locations";
    setAllLocParentsCollapsed(false);
  });
  $("loc-add-btn")?.addEventListener("click", () => {
    S.focus = "locations";
    openCreateLocationModal();
  });

  $("send-bar").addEventListener("submit", async (e) => {
    e.preventDefault();
    const s = currentSession();
    const text = $("send-input").value;
    if (!s || !text.trim()) return;
    $("send-input").value = "";
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/send`, {
        method: "POST",
        body: JSON.stringify({ text, enter: true }),
      });
      flash("sent");
    } catch (err) { flash(err.message, true); }
  });

  $("send-int-btn").addEventListener("click", async () => {
    const s = currentSession();
    if (!s) return;
    try {
      await api(`/api/v1/sessions/${encodeURIComponent(s.id)}/send`, {
        method: "POST",
        body: JSON.stringify({ interrupt: true }),
      });
      flash("sent ^C");
    } catch (err) { flash(err.message, true); }
  });

  // Delegated actions for column header sort/resize, preview buttons, markdown code/file copy.
  $("col-header").addEventListener("click", (e) => {
    if (e.target.closest(".col-h-sep")) return;
    const el = e.target.closest(".col-h[data-col]");
    if (!el) return;
    const ci = Number(el.dataset.col);
    S.focus = "sessions";
    if (S.selCol === ci) {
      sortBySelectedCol();
    } else {
      S.selCol = ci;
      render();
    }
  });
  $("col-header").addEventListener("pointerdown", (e) => {
    const sep = e.target.closest(".col-h-sep[data-resize-col]");
    if (sep) startColResize(e, Number(sep.dataset.resizeCol));
  });

  $("preview-scroll").addEventListener("click", (e) => {
    if (e.target.closest("#pv-enter-btn")) { activateSessionEnter(); return; }
    if (e.target.closest("#pv-yolo-btn")) { toggleYoloCurrent(); return; }
    if (e.target.closest("#pv-rename-btn")) { openRenameSessionModal(); return; }
    if (e.target.closest("#pv-stop-btn")) { confirmKillSelected(); return; }
    if (e.target.closest("button, a")) return;
    if (S.focus !== "preview") { S.focus = "preview"; render(); }
  });

  document.addEventListener("click", async (e) => {
    const copyBtn = e.target.closest(".chat-code-copy[data-copy-b64]");
    if (copyBtn) {
      e.stopPropagation();
      try {
        const decoded = decodeURIComponent(escape(atob(copyBtn.dataset.copyB64 || "")));
        await navigator.clipboard.writeText(decoded);
        copyBtn.textContent = "Copied";
        setTimeout(() => { copyBtn.textContent = "Copy"; }, 1200);
      } catch {
        copyBtn.textContent = "Failed";
      }
      return;
    }
    const fileChip = e.target.closest(".md-file-link[data-copy-path]");
    if (fileChip) {
      e.stopPropagation();
      const targetPath = fileChip.dataset.copyPath || "";
      if (!targetPath) return;
      try {
        await navigator.clipboard.writeText(targetPath);
        fileChip.classList.add("copied");
        flash(`copied ${targetPath}`);
        setTimeout(() => fileChip.classList.remove("copied"), 900);
      } catch {
        flash("copy failed", true);
      }
    }
  });

  // Pointer & double-click deferral: prevent live SSE updates from detaching or
  // re-sorting DOM rows while a pointer is pressed or mid double-click.
  function flushDeferredRecompute() {
    clearTimeout(S.pendingRecomputeTimer);
    S.pendingRecomputeTimer = null;
    if (!S.pendingRecompute) return;
    const waitMs = S.pointerDown ? 120 : Math.max(0, S.pointerHoldUntil - Date.now());
    if (waitMs > 0) {
      S.pendingRecomputeTimer = setTimeout(flushDeferredRecompute, waitMs + 16);
      return;
    }
    S.pendingRecompute = false;
    recomputeAndRender();
  }

  function scheduleLiveRecompute() {
    if (S.pointerDown || Date.now() < S.pointerHoldUntil) {
      S.pendingRecompute = true;
      if (!S.pendingRecomputeTimer) {
        const waitMs = Math.max(16, S.pointerHoldUntil - Date.now() + 16);
        S.pendingRecomputeTimer = setTimeout(flushDeferredRecompute, waitMs);
      }
      return;
    }
    recomputeAndRender();
  }

  let listDownPt = null;
  window.addEventListener("pointerdown", (e) => {
    if (e.button === 0) {
      S.pointerDown = true;
      listDownPt = { x: e.clientX, y: e.clientY };
    }
  }, true);
  const releasePointer = () => {
    if (!S.pointerDown) return;
    S.pointerDown = false;
    if (S.pendingRecompute) {
      setTimeout(flushDeferredRecompute, 0);
    }
  };
  window.addEventListener("pointerup", releasePointer, true);
  window.addEventListener("pointercancel", releasePointer, true);
  window.addEventListener("blur", () => {
    S.pointerDown = false;
    S.pointerHoldUntil = 0;
    if (S.pendingRecompute) flushDeferredRecompute();
  });

  function wasDragSelect(e) {
    if (!listDownPt) return false;
    const dist = Math.hypot(e.clientX - listDownPt.x, e.clientY - listDownPt.y);
    if (dist > 14) return true;
    if (dist > 5) {
      const sel = window.getSelection ? window.getSelection().toString().trim() : "";
      return sel.length > 0;
    }
    return false;
  }

  function openMobileSessionActions(ri) {
    const r = S.rows[ri];
    if (!r || r.kind !== "session") return;
    moveSessionCursor(ri);
    const s = r.s;
    const acts = [
      { id: "open", label: "Open conversation", cls: "primary", fn: () => activateSessionEnter() },
      { id: "yolo", label: s.yolo ? "Disable YOLO (☠︎)" : "Enable YOLO (☠︎)", cls: "", fn: () => toggleYoloCurrent() },
      { id: "rename", label: "Rename session", cls: "", fn: () => openRenameSessionModal() },
      ...(s.state === "live" ? [
        { id: "focus", label: "Focus on host mux", cls: "", fn: () => focusHostSession(s) },
        { id: "stop", label: "Stop live session", cls: "danger", fn: () => confirmKillSelected() },
      ] : []),
    ];
    S.modal = { type: "plain" };
    const btns = acts.map((a, idx) =>
      `<button type="button" class="term-btn mob-sheet-btn ${a.cls}" data-mact="${idx}">${esc(a.label)}</button>`
    ).join("");
    showModal(displayName(s), s.harness || "", `<div class="mob-sheet-list">${btns}</div>`, "", 420);
    $("modal-backdrop").querySelectorAll("[data-mact]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const act = acts[Number(btn.dataset.mact)];
        closeModal();
        if (act) act.fn();
      });
    });
  }

  $("loc-drawer-backdrop")?.addEventListener("click", () => setMobileDrawer(false));
  $("loc-drawer-close")?.addEventListener("click", () => setMobileDrawer(false));
  $("mobile-filter-pills")?.addEventListener("click", (e) => {
    const btn = e.target.closest(".mob-chip[data-mstate]");
    if (!btn) return;
    S.stateFilter = btn.dataset.mstate;
    recomputeAndRender();
  });
  $("mobile-search-input")?.addEventListener("input", (e) => {
    S.query = e.target.value;
    S.committedMode = S.query.trim() ? "filter" : "";
    S.mode = "normal";
    const clr = $("mobile-search-clear");
    if (clr) clr.hidden = !S.query;
    recomputeAndRender();
  });
  $("mobile-search-clear")?.addEventListener("click", () => {
    const inp = $("mobile-search-input");
    if (inp) inp.value = "";
    clearFilter();
  });

  $("sessions-list").addEventListener("click", (e) => {
    const mobActBtn = e.target.closest(".mob-card-more[data-mob-act]");
    if (mobActBtn) {
      e.stopPropagation();
      openMobileSessionActions(Number(mobActBtn.dataset.mobAct));
      return;
    }
    if (e.target.closest("button")) return;
    if (wasDragSelect(e)) return;
    const rowEl = e.target.closest("[data-ri]");
    if (!rowEl) return;
    const ri = Number(rowEl.dataset.ri);
    const row = S.rows[ri];
    const rowKey = rowEl.dataset.rowKey || String(ri);
    const now = Date.now();
    const alreadySelected = ri === S.cursor && (!row || row.kind !== "session" || row.s.id === S.selectedSessionId);
    const isDouble = S.lastSessClick.key === rowKey && (now - S.lastSessClick.at) < 550;
    S.focus = "sessions";
    if (isMobile() || alreadySelected || isDouble) {
      S.lastSessClick = { key: "", at: 0 };
      S.pointerHoldUntil = 0;
      try { window.getSelection()?.removeAllRanges(); } catch {}
      moveSessionCursor(ri);
      activateSessionEnter();
      return;
    }
    S.lastSessClick = { key: rowKey, at: now };
    S.pointerHoldUntil = now + 520;
    moveSessionCursor(ri);
  });

  $("locations-list").addEventListener("click", (e) => {
    const foldBtn = e.target.closest("[data-fold-i]");
    if (foldBtn) {
      e.stopPropagation();
      const fi = Number(foldBtn.dataset.foldI);
      const row = S.locRows[fi];
      if (row && row.parentKey) {
        S.focus = "locations";
        toggleLocParentFold(row.parentKey);
      }
      return;
    }
    if (wasDragSelect(e)) return;
    const rowEl = e.target.closest(".loc-row[data-i]");
    if (!rowEl) return;
    const idx = Number(rowEl.dataset.i);
    const row = S.locRows[idx];
    const locKey = (row && row.key) || String(idx);
    const now = Date.now();
    const isDouble = S.lastLocClick.key === locKey && (now - S.lastLocClick.at) < 550;
    S.focus = "locations";
    if (isMobile()) {
      selectLocByIndex(idx);
      setMobileDrawer(false);
      if (row && row.kind === "target" && row.live && row.shellOnly) {
        activateLocationEnter();
      }
      return;
    }
    if (isDouble) {
      S.lastLocClick = { key: "", at: 0 };
      S.pointerHoldUntil = 0;
      try { window.getSelection()?.removeAllRanges(); } catch {}
      selectLocByIndex(idx);
      activateLocationEnter();
      return;
    }
    S.lastLocClick = { key: locKey, at: now };
    S.pointerHoldUntil = now + 520;
    selectLocByIndex(idx);
  });

  $("modal-backdrop").addEventListener("click", (e) => {
    if (e.target === $("modal-backdrop")) closeModal();
  });

  // Auth form
  // --- Auth Splash (extensible across token, password, trusted header, and oauth2) ---
  function showAuthGate(methods) {
    if (S.es) { S.es.close(); S.es = null; }
    closeWorkspace(false);
    const list = (Array.isArray(methods) && methods.length)
      ? methods
      : [{ type: "token", label: "Access token" }];
    S.authMethods = list;

    const host = $("auth-methods-host");
    const blocks = [];
    for (const m of list) {
      if (m.type === "oauth2" && isSafeAuthURL(m.login_url)) {
        blocks.push(`<a class="auth-oauth-btn" href="${esc(m.login_url)}">${esc(m.label || "Continue with SSO")}</a>`);
      } else if (m.type === "password") {
        blocks.push(`<form class="auth-stack" data-auth-method="password">
          <div class="auth-field">
            <label for="auth-user">Username</label>
            <input id="auth-user" class="term-input" type="text" autocomplete="username" required>
          </div>
          <div class="auth-field">
            <label for="auth-pass">Password</label>
            <input id="auth-pass" class="term-input" type="password" autocomplete="current-password" required>
          </div>
          <button class="term-btn primary" type="submit">Sign in</button>
        </form>`);
      } else if (m.type === "token") {
        blocks.push(`<p>Enter the token printed by <code>ax serve</code> (saved in <code>~/.local/state/ax/serve-token</code>), or open the tokenized URL directly.</p>
        <form class="term-input-row" data-auth-method="token">
          <input id="token-input" class="term-input" type="password" placeholder="Paste access token" autocomplete="off" required>
          <button class="term-btn primary" type="submit">Sign in</button>
        </form>`);
      } else if (m.type === "header") {
        blocks.push(`<p>Sign in through your configured reverse proxy (${esc(m.label || "trusted header")}) to access AX.</p>`);
      }
    }
    host.innerHTML = `<div class="auth-stack">${blocks.join('<div class="auth-divider">or</div>')}</div>`;
    $("auth-err").textContent = "";

    host.querySelectorAll("form[data-auth-method]").forEach((form) => {
      form.addEventListener("submit", async (e) => {
        e.preventDefault();
        $("auth-err").textContent = "";
        const method = form.dataset.authMethod;
        const payload = method === "password"
          ? { method: "password", username: form.querySelector("#auth-user").value, password: form.querySelector("#auth-pass").value }
          : { method: "token", token: form.querySelector("#token-input").value };
        try {
          await api("/api/v1/auth", { method: "POST", body: JSON.stringify(payload) });
          boot();
        } catch (err) {
          $("auth-err").textContent = err.message;
        }
      });
    });

    $("auth-gate").hidden = false;
    $("shell").hidden = true;
    const firstInput = host.querySelector("input");
    if (firstInput) firstInput.focus();
  }

  // --- SSE Live Stream ---
  function connectSSE() {
    if (S.es) S.es.close();
    const es = new EventSource("/api/v1/events");
    S.es = es;
    es.onopen = async () => {
      const reconnected = S.wasConnected;
      S.wasConnected = true;
      S.conn = "live";
      renderNavbar();
      if (reconnected) {
        if (S.target && S.target.layout) {
          (S.target.layout.panes || []).forEach((p) => {
            if (effectivePaneMode(p) === "surface" && p.session_id) loadPaneTurns(p, false);
          });
        }
        try {
          const h = await api("/api/v1/health");
          if (!h.authenticated) {
            showAuthGate(h.auth_methods);
            return;
          }
          if (h.boot_id && S.bootId && h.boot_id !== S.bootId) {
            if (!S.target) {
              location.reload();
              return;
            }
            S.bootId = h.boot_id;
            S.needsReload = true;
            renderTargetBar();
            flash("ax serve rebuilt — reload UI or return to Sessions to update");
          }
        } catch {}
      }
    };
    es.onerror = () => { S.conn = "reconnecting"; renderNavbar(); };
    es.addEventListener("snapshot", (e) => {
      const ev = JSON.parse(e.data);
      if (ev.snapshot) {
        S.snap = ev.snapshot;
        scheduleLiveRecompute();
        if (S.target && S.target.layout) {
          const panes = S.target.layout.panes || [];
          panes.forEach((p) => {
            const tile = S.target.tileEls[p.pane_id];
            if (tile) renderPaneFoot(tile, p, effectivePaneMode(p), panes.length);
            if (effectivePaneMode(p) === "surface") renderPaneSurface(p);
          });
          renderTargetBar();
        }
      }
    });
    const onSessionEv = (e) => {
      const ev = JSON.parse(e.data);
      if (!S.snap || !ev.session) return;
      const list = S.snap.sessions || [];
      const idx = list.findIndex((x) => x.id === ev.session.id);
      if (idx >= 0) list[idx] = ev.session; else list.unshift(ev.session);
      scheduleLiveRecompute();
      if (ev.type === "session.needs_input") {
        flash(`⚑ needs you: ${displayName(ev.session)}`, true);
      }
      if (ev.session.id === S.selectedSessionId && !S.pointerDown) loadPreview(S.selectedSessionId, true, true);
      if (S.target && S.target.layout) {
        const panes = S.target.layout.panes || [];
        panes.forEach((p) => {
          if (p.session_id === ev.session.id) {
            p.session = ev.session;
            const tile = S.target.tileEls[p.pane_id];
            if (tile) renderPaneFoot(tile, p, effectivePaneMode(p), panes.length);
            if (effectivePaneMode(p) === "surface") loadPaneTurns(p, false);
          }
        });
      }
    };
    es.addEventListener("session.updated", onSessionEv);
    es.addEventListener("session.needs_input", onSessionEv);
    es.addEventListener("session.completed", onSessionEv);
    es.addEventListener("session.removed", (e) => {
      const ev = JSON.parse(e.data);
      if (!S.snap) return;
      S.snap.sessions = (S.snap.sessions || []).filter((x) => x.id !== ev.session_id);
      scheduleLiveRecompute();
    });
    es.addEventListener("location.updated", (e) => {
      const ev = JSON.parse(e.data);
      if (ev.snapshot) {
        S.snap = ev.snapshot;
        scheduleLiveRecompute();
        if (S.target) refreshTargetLayout(true);
      }
    });
  }

  // Smooth 12.5fps spinner ticker: mutates only .spin-glyph text nodes in-place
  // so it never tears down row/footer DOM or interrupts mouse clicks/text selection.
  setInterval(() => {
    if (!$("auth-gate").hidden) return;
    const nodes = document.querySelectorAll(".spin-glyph");
    if (!nodes.length) return;
    S.frame = (S.frame + 1) % SPINNER.length;
    const glyph = SPINNER[S.frame];
    for (let i = 0; i < nodes.length; i++) nodes[i].textContent = glyph;
  }, 80);

  // Keep preview transcript fresh when viewing a working live session.
  setInterval(() => {
    if (!S.snap || !$("auth-gate").hidden || S.target) return;
    const cur = currentSession();
    if (cur && cur.state === "live" && cur.activity === "working") {
      loadPreview(cur.id, true, true);
    }
  }, 1500);

  // --- Boot ---
  async function boot() {
    try {
      const health = await api("/api/v1/health");
      S.bootId = health.boot_id || "";
      S.readOnly = !!health.read_only;
      S.terminalEnabled = !!health.terminal_enabled;
      S.authMethods = health.auth_methods || [];
      if (!health.authenticated) {
        showAuthGate(health.auth_methods);
        return;
      }
      $("auth-gate").hidden = true;
      $("shell").hidden = false;

      const snap = await api("/api/v1/sessions?archived=1");
      S.snap = snap;
      buildKeymap(snap.keys);
      if (snap.layout === "side-by-side" || snap.layout === "stacked") S.layout = snap.layout;
      const alias = (k) => k === "updated" ? "age" : k === "group" ? "run" : k;
      if (snap.columns && snap.columns.length) {
        S.columns = snap.columns.map(alias).filter((c) => COL_BY_KEY[c] || c.startsWith("tag:"));
      }
      if (snap.col_widths && typeof snap.col_widths === "object") {
        S.colWidths = {};
        for (const [k, w] of Object.entries(snap.col_widths)) {
          const ck = alias(k);
          if (typeof w === "number" && w > 0) S.colWidths[ck] = w;
        }
      }
      if (!S.columns.length) S.columns = ["harness", "name", "dir", "age", "ctx", "win"];
      S.selCol = Math.min(1, S.columns.length - 1);
      S.locSelectedKey = snap.default_location === "all" ? "__all__" : "__live__";
      if (!snap.locations || !snap.locations.length) {
        S.locSelectedKey = "__all__";
      }

      recomputeAndRender();
      const cur = currentSession();
      if (cur) loadPreview(cur.id);
      connectSSE();
    } catch (err) {
      S.conn = "reconnecting";
      renderNavbar();
      if (isTransientFetchErr(err)) {
        setTimeout(() => boot(), 1200);
      } else {
        S.conn = "offline";
        renderNavbar();
        flash("offline: " + err.message, true);
      }
    }
  }

  boot();
})();

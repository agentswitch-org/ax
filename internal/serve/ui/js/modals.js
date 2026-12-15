import { $, COL_BY_KEY, S, api, colWidth, esc, flash, harnessClass, keyFor, serializeLocation, tildeTail } from "./state.js";
import { selectedLocRow } from "./locations.js";
import { clearSelection, currentSession, refreshSnapshot, render, resumeSession, selectedSessionIDs } from "./sessions.js";
import { openLocationTerminal, openSessionWorkspace } from "./target.js";

// --- Modals (Help, Columns, New Session, Move Target, Rename, Tags, Create Location, Confirm) ---
export function closeModal() {
  S.modal = null;
  $("modal-backdrop").hidden = true;
  $("modal-backdrop").innerHTML = "";
}

export function showModal(title, subtitle, bodyHTML, footHTML, widthPx = 640) {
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

export function openHelpModal() {
  S.modal = { type: "help", filter: "", typing: false };
  renderHelpModal();
}

function helpGridData() {
  return {
    left: [
      {
        title: "MOVE",
        rows: [
          ["j / k", "move selection down / up"],
          ["g / G", "jump to top / bottom"],
          ["d / u", "scroll half page down / up"],
          ["h / l", "select left / right column"],
        ],
      },
      {
        title: "SORT & VIEW",
        rows: [
          ["s", "sort by selected column (flip)"],
          ["[ / ]", "narrow / widen column or sidebar"],
          ["z", "snap column or sidebar to content"],
          ["B / H", "hide/show / focus Locations"],
          ["|", "toggle stacked / side-by-side"],
          ["\\", "show, hide, reorder columns"],
          ["t / b", "cycle state / cycle group-by"],
          ["space/-/+", "fold / collapse all / expand all"],
          ["o", "toggle closed Locations history"],
          [keyFor("mux_filter", "X"), "cycle active multiplexer filter"],
          ["ctrl-r", "reset filters & refresh"],
        ],
      },
      {
        title: "SEARCH",
        rows: [
          ["i / I", "filter all columns / selected column"],
          ["/", "search transcript text"],
          ["n / N", "next / previous search match"],
          ["esc", "clear selection, filter, or back"],
        ],
      },
    ],
    right: [
      {
        title: "LOCATIONS",
        rows: [
          ["enter", "show Sessions; focus shell Target"],
          ["space / h / l", "collapse / expand Location"],
          ["- / =", "collapse / expand all Locations"],
          ["i", "filter Locations by name"],
          ["t", "new Location or Target"],
          [keyFor("mux_filter", "X"), "cycle active multiplexer filter"],
          ["R", "rename selected Location"],
          ["x", "close live or forget closed Location"],
          ["g / G", "All Locations / end of list"],
        ],
      },
      {
        title: "PREVIEW",
        rows: [
          ["J / K", "scroll preview down / up"],
          ["ctrl-d/u", "preview half page down / up"],
          ["ctrl-g/e", "preview oldest / newest"],
          [":", "send text or ^C to live Session"],
        ],
      },
      {
        title: "TARGET & PANES",
        rows: [
          ["enter", "open Target (Pretty view)"],
          ["Ctrl-s % / \"", "split pane side-by-side / stacked"],
          ["Ctrl-s h/j/k/l", "focus neighbor pane in Target"],
          ["Ctrl-s Space p r", "resize mode (h/j/k/l, Esc done)"],
          ["Ctrl-s H/J/K/L", "quick resize active pane"],
          ["Ctrl-s z / x", "zoom pane / close pane"],
          ["Ctrl-s n / p / c", "next / prev / new Target"],
          ["Ctrl-s t / t", "toggle pane between Pretty & PTY"],
          ["Ctrl-s a / q", "back to Sessions / return to last"],
          ["f", "focus Session on host mux"],
          ["c / C", "new Session / with args"],
          ["O / E", "reopen / resume with args"],
          ["M", "move selected to Target"],
          ["Y", "toggle YOLO permission mode"],
          ["R / T", "rename / tag Session"],
          ["v / V", "visual range / mark row"],
          ["D / x", "archive / stop live Session"],
          ["y", "yank Session ID to clipboard"],
        ],
      },
    ],
  };
}

function buildHelpGridHTML(filterText) {
  const tokens = (filterText || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
  const filterSections = (sections) => {
    let count = 0;
    const html = sections.map((sec) => {
      const matched = tokens.length === 0
        ? sec.rows
        : sec.rows.filter(([k, d]) => {
            const hay = `${sec.title} ${k} ${d}`.toLowerCase();
            return tokens.every((tok) => hay.includes(tok));
          });
      if (!matched.length) return "";
      count += matched.length;
      return `<div class="help-sec">${esc(sec.title)}</div>` +
        matched.map(([k, d]) => `<div class="help-row"><span class="help-k"><kbd class="kbd">${esc(k)}</kbd></span><span class="help-d">${esc(d)}</span></div>`).join("");
    }).filter(Boolean).join("");
    return { html, count };
  };
  const data = helpGridData();
  const L = filterSections(data.left);
  const R = filterSections(data.right);
  const total = L.count + R.count;
  if (tokens.length && total === 0) {
    return {
      total: 0,
      html: `<div class="c-dim" style="padding:18px 4px;text-align:center">No keybindings match "${esc(filterText.trim())}"</div>`,
    };
  }
  const cols = [L.html, R.html].filter(Boolean);
  return {
    total,
    html: cols.length === 1
      ? `<div class="help-grid" style="grid-template-columns:1fr"><div>${cols[0]}</div></div>`
      : `<div class="help-grid"><div>${L.html}</div><div>${R.html}</div></div>`,
  };
}

export function renderHelpModal() {
  const m = S.modal;
  if (!m || m.type !== "help") return;
  const { total, html } = buildHelpGridHTML(m.filter);
  const existingIn = $("help-filter-in");
  const existingHost = $("help-grid-host");
  if (existingIn && existingHost) {
    const prefix = $("help-filter-prefix");
    if (prefix) prefix.textContent = m.typing ? "INSERT /" : "/";
    existingIn.readOnly = !m.typing;
    if (document.activeElement !== existingIn) existingIn.value = m.filter;
    const cnt = $("help-match-count");
    if (cnt) cnt.textContent = m.filter.trim() ? `${total} match${total === 1 ? "" : "es"}` : "";
    existingHost.innerHTML = html;
    const foot = $("help-modal-foot");
    if (foot) {
      foot.innerHTML = `<kbd class="kbd">/</kbd> search  <kbd class="kbd">esc</kbd> ${m.typing ? "done" : (m.filter ? "clear" : "close")}  <kbd class="kbd">?</kbd> <kbd class="kbd">q</kbd> close`;
    }
    if (m.typing) {
      existingIn.focus();
      existingIn.setSelectionRange(existingIn.value.length, existingIn.value.length);
    } else if (document.activeElement === existingIn) {
      existingIn.blur();
    }
    return;
  }

  const filterHTML = `<div class="modal-filter">
    <span id="help-filter-prefix" class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
    <input id="help-filter-in" type="text" value="${esc(m.filter)}" placeholder="/ to search keys or descriptions…" ${m.typing ? "" : "readonly"}>
    <span id="help-match-count" class="c-dim mono" style="font-size:11px;margin-left:auto">${m.filter.trim() ? `${total} match${total === 1 ? "" : "es"}` : ""}</span>
  </div>`;

  showModal(`ax ${(S.snap && S.snap.version) || ""}`, "Keybindings",
    `${filterHTML}<div id="help-grid-host">${html}</div>`,
    `<span id="help-modal-foot"><kbd class="kbd">/</kbd> search  <kbd class="kbd">esc</kbd> ${m.filter ? "clear" : "close"}  <kbd class="kbd">?</kbd> <kbd class="kbd">q</kbd> close</span><span class="c-dim">Mirrors ~/.config/ax/config.toml</span>`,
    860);

  const inp = $("help-filter-in");
  if (inp) {
    inp.addEventListener("click", () => {
      if (!m.typing) {
        m.typing = true;
        renderHelpModal();
      }
    });
    inp.addEventListener("input", () => {
      m.filter = inp.value;
      const updated = buildHelpGridHTML(m.filter);
      const host = $("help-grid-host");
      if (host) host.innerHTML = updated.html;
      const cnt = $("help-match-count");
      if (cnt) cnt.textContent = m.filter.trim() ? `${updated.total} match${updated.total === 1 ? "" : "es"}` : "";
    });
    if (m.typing) {
      inp.focus();
      inp.setSelectionRange(inp.value.length, inp.value.length);
    }
  }
}

export function openColumnsModal() {
  S.modal = { type: "columns", cursor: 0, filter: "", typing: false };
  renderColumnsModal();
}

export function renderColumnsModal() {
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

export function toggleColumnInModal() {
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

export function reorderColumnInModal(delta) {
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

export function inferHostFromText(text, hosts) {
  if (!text || !Array.isArray(hosts) || hosts.length < 2) return "";
  const tokens = String(text).toLowerCase().split(/[\s/:|]+/).filter(Boolean);
  for (const h of hosts) {
    if (!h || h === "local") continue;
    if (tokens.includes(h.toLowerCase())) return h;
  }
  return "";
}

export function openNewSessionModal(withArgs) {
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

  // Determine intended host: highlighted remote session -> selected remote peer Location -> location name match -> local.
  let defHost = "local";
  if (cur && cur.host && hosts.includes(cur.host)) {
    defHost = cur.host;
  } else if (selLoc.loc && selLoc.loc.remote && selLoc.loc.host && hosts.includes(selLoc.loc.host)) {
    defHost = selLoc.loc.host;
  } else {
    const inferred = inferHostFromText(selLoc.path || selLoc.label || "", hosts);
    if (inferred) defHost = inferred;
  }

  // Seed local recent directories (strictly excluding remote host paths).
  const localDirSet = new Set();
  const addLocalDir = (d) => { if (d && typeof d === "string" && d.trim()) localDirSet.add(d.trim()); };
  if (defHost === "local") {
    if (cur && !cur.host && cur.dir) addLocalDir(cur.dir);
    if (selLoc.loc && !selLoc.loc.remote && selLoc.loc.dirs) selLoc.loc.dirs.forEach(addLocalDir);
  }
  allSessions.forEach((s) => { if (!s.host) addLocalDir(s.dir); });
  allLocs.forEach((l) => { if (!l.remote) (l.dirs || []).forEach(addLocalDir); });
  const localDirs = Array.from(localDirSet).slice(0, 60);

  // Seed local destination choices (default + live local Locations and exact Targets).
  const targetChoices = [{ value: "", label: "(default Target)", meta: "", loc: null }];
  const allLocRows = (S.allLocRows && S.allLocRows.length) ? S.allLocRows : S.locRows;
  for (const r of allLocRows) {
    if (!r.live || !r.loc || r.loc.remote) continue;
    if (r.kind === "parent") {
      targetChoices.push({
        value: r.path,
        label: r.label,
        meta: "Location",
        loc: serializeLocation(r.loc),
      });
    } else if (r.kind === "target") {
      targetChoices.push({
        value: r.path,
        label: r.path,
        meta: "Target",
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
  const hasDefLoc = (selLoc.kind === "target" || selLoc.kind === "parent") && selLoc.live && selLoc.loc && !selLoc.loc.remote;
  const defTarget = hasDefLoc ? selLoc.path : "";
  const defLoc = hasDefLoc ? serializeLocation(selLoc.loc) : null;
  const hasRemoteHosts = hosts.length > 1;
  const fields = hasRemoteHosts
    ? ["host", "harness", "dir", "target", "model", "args", "yolo", "launch"]
    : ["harness", "dir", "target", "model", "args", "yolo", "launch"];
  const argsIdx = fields.indexOf("args");

  S.modal = {
    type: "new_session",
    withArgs: !!withArgs,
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

export async function verifyNewSessionHost(m, hostName, resetDir) {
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

export function scheduleBrowseNewSessionDirs(m, query) {
  if (!m || S.modal !== m) return;
  if (m.hostState && m.hostState.status === "offline") return;
  clearTimeout(m.dirBrowseTimer);
  m.dirBrowseTimer = setTimeout(() => browseNewSessionDirs(m, query, false), 180);
}

export async function browseNewSessionDirs(m, query, quiet) {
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

export function newSessionDropdownItems(m) {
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

export function renderNewSessionModal() {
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
    ${rowHTML("target", "Target", makeTextCtrl("target", "Default Target"), { caret: true })}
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

export function commitNewSessionDropdown() {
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

export async function submitNewSessionModal() {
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

export function openMoveSessionModal() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const ids = selectedSessionIDs();
  if (!ids.length) return;
  const liveLocs = (S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) => (r.kind === "parent" || r.kind === "target") && r.live && !(r.loc && r.loc.remote));
  if (!liveLocs.length) { flash("no live Targets available", true); return; }
  S.modal = { type: "move", ids, cursor: 0, filter: "", typing: false, all: liveLocs };
  renderMoveModal();
}

export function renderMoveModal() {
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

export async function executeMoveModal() {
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

export function openSimpleInputModal(title, label, initial, placeholder, onSubmit) {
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

export function openConfirmModal(title, message, dangerLabel, onConfirm) {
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

export function openRenameSessionModal() {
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

export function openTagSessionModal() {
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

export function openResumeArgsModal() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const s = currentSession();
  if (!s) return;
  openSimpleInputModal("Resume with args", "args", "", "extra CLI flags", async (val) => {
    await resumeSession(s.id, false, val.trim());
    openSessionWorkspace(s, { yolo: false, args: val.trim() });
  });
}

export function confirmKillSelected() {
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

export function openCreateLocationModal() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const r = selectedLocRow();
  if (r.loc && r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  let parent = {}, label = "Location", title = "New Location";
  if ((r.kind === "parent" || r.kind === "target") && r.live) {
    parent = { instance: r.loc.instance, session_id: r.loc.session_id, session: r.loc.session };
    label = "Target";
    title = `New Target in ${r.loc.session || r.loc.session_id}`;
  } else if (r.kind !== "all" && r.kind !== "live") {
    flash("Cannot create here; select All Locations, Live Locations, or a live Location", true);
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

export function openRenameLocationModal() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const r = selectedLocRow();
  if (r.loc && r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  if (!r.loc || r.closed) return;
  openSimpleInputModal("Rename Location", "name", r.label, "new name", async (val) => {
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

export function confirmLocationCloseOrForget() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  if (S.locMarks.size > 0) {
    const markedRows = S.locRows.filter((x) => S.locMarks.has(x.key) && x.loc);
    if (!markedRows.length) return;
    if (markedRows.some((x) => !x.closed)) {
      flash("cannot batch-forget: selection includes live Locations", true);
      return;
    }
    openConfirmModal("Forget closed Locations", `Forget history for ${markedRows.length} marked closed Location${markedRows.length === 1 ? "" : "s"}?`, "forget", async () => {
      try {
        for (const item of markedRows) {
          await api("/api/v1/locations/action", {
            method: "POST",
            body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(item.loc), verb: "forget" }),
          });
        }
        clearSelection();
        flash(`forgot ${markedRows.length} Location${markedRows.length === 1 ? "" : "s"}`);
      } catch (err) { flash(err.message, true); }
    });
    return;
  }
  const r = selectedLocRow();
  if (!r.loc) return;
  if (r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  const verb = r.closed ? "forget" : "close";
  openConfirmModal(r.closed ? "Forget closed Location" : "Close live Location",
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

export function openMoveOrSwapLocationModal(verb) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const src = selectedLocRow();
  if (src.loc && src.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  if (src.kind !== "target" || src.closed || !src.loc) return;
  const candidates = (S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) => {
    if (!r.live || !r.loc || r.loc.remote) return false;
    if (verb === "swap") return r.kind === "target" && r.key !== src.key;
    return r.kind === "parent" && r.parentKey !== src.parentKey;
  });
  if (!candidates.length) {
    flash(verb === "swap" ? "no other live Targets to swap with" : "no other live Locations to move into", true);
    return;
  }
  S.modal = { type: "loc_action", verb, src: src.loc, srcPath: src.path, cursor: 0, filter: "", typing: false, all: candidates };
  renderLocActionModal();
}

export function renderLocActionModal() {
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

export async function executeLocActionModal() {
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

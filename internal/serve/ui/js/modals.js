import { $, COL_BY_KEY, COL_REGISTRY, S, activeThemeProfile, api, axVersion, canMutateSession, colWidth, displayName, esc, flash, harnessClass, installedApp, isMobile, isSafeAuthURL, keyFor, profileForAppearance, saveColumnsPrefs, saveLayoutPref, serializeLocation, sessionHost, sessionPath, setMobileDrawer, systemAppearance, tildeTail } from "./state.js";
import { locSelection, locationControls, locationOwner, selectLocByIndex, selectedLocRow, unusedClosedLocations } from "./locations.js";
import { activateLocationEnter, availableHosts, clearSelection, currentSession, localMutableSelection, mutableSelection, refreshSnapshot, render, renderMobileFilterBar, renderNavbar, renderSessionsToolbar, resumeSession, rollRandomTheme, selectThemeProfile, setThemeAutoMode, setThemeRandomMode } from "./sessions.js";
import { openLocationTerminal, openSessionWorkspace } from "./target.js";
import { showAuthGate } from "./events.js";
import { actionPending, renderProgress, runAction } from "./actions.js";

// --- Modals (Help, Columns, Settings, New Session, Move Target, Rename, Tags, Create Location, Confirm) ---
let modalInvoker;

function containSheetKeys(event) {
  if (event.key !== "Tab") {
    if ((event.key === "Enter" || event.key === " ") && event.target.closest("button,summary,[role=button]") && !event.ctrlKey && !event.metaKey) {
      event.stopPropagation();
      if (event.target.matches("[role=button]")) {
        event.preventDefault();
        event.target.click();
      }
    }
    return;
  }
  event.preventDefault();
  event.stopPropagation();
  const controls = Array.from($("modal-backdrop").querySelectorAll("button,input,textarea,select,summary,a[href],[tabindex]"))
    .filter(el => el.tabIndex >= 0 && !el.disabled && !el.closest("[inert]") && el.getClientRects().length);
  if (!controls.length) return;
  const i = controls.indexOf(document.activeElement);
  const start = Math.max(i, event.shiftKey ? 0 : -1);
  controls[(start + (event.shiftKey ? -1 : 1) + controls.length) % controls.length].focus();
}

export function closeModal() {
  const prev = S.modal;
  if (prev?.type === "new_session") {
    prev.hostCheck?.abort();
    cancelDirectoryBrowse(prev);
  }
  S.modal = null;
  $("modal-backdrop").hidden = true;
  $("modal-backdrop")._sheet = null;
  $("modal-backdrop").innerHTML = "";
  if (prev?.submitting || prev?.busy) renderProgress();
  if (!prev && !modalInvoker) return;
  $("shell").inert = !!S.target;
  $("term-overlay").inert = false;
  const origin = modalInvoker;
  modalInvoker = null;
  if (prev && typeof prev.onClose === "function") prev.onClose();
  if (S.modal || !origin) return;
  const row = origin.key && Array.from(document.querySelectorAll(".sess-card")).find(el => el.dataset.rowKey === origin.key);
  const restore = origin.el?.isConnected ? origin.el : (origin.id && $(origin.id)) || row?.querySelector("[data-mob-act]") || $(S.target ? "tb-mob-title" : "nav-mob-menu");
  restore?.focus?.({ preventScroll: true });
}

export function showModal(title, subtitle, bodyHTML, footHTML, widthPx = 640, actions = "", opts = {}) {
  const bd = $("modal-backdrop");
  const el = document.activeElement;
  const same = bd._sheet === S.modal && !bd.hidden;
  const top = same ? bd.querySelector(".modal-body")?.scrollTop : 0;
  const focusedId = same && el && bd.contains(el) ? el.id : "";
  if (bd.hidden) {
    const source = S.sheetTrigger?.isConnected ? S.sheetTrigger : el;
    modalInvoker = { el: source, id: source?.id, key: source?.closest?.(".sess-card")?.dataset.rowKey };
    S.sheetTrigger = null;
    $("shell").inert = true;
    $("term-overlay").inert = true;
    bd.addEventListener("keydown", containSheetKeys);
  }
  bd._sheet = S.modal;
  const onBack = typeof opts.onBack === "function" ? opts.onBack : null;
  const backLabel = opts.backLabel || "Back";
  const backIcon = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M10 3.5L5.5 8 10 12.5"/></svg>`;
  bd.innerHTML = `<div class="modal-box" role="dialog" aria-modal="true" tabindex="-1" aria-label="${esc(title)}" style="width:min(${widthPx}px, calc(100vw - 24px))">
    <div class="modal-head">
      <div class="modal-head-left">
        ${onBack ? `<button type="button" class="modal-back" title="Back to ${esc(backLabel)}" aria-label="Back to ${esc(backLabel)}">${backIcon}<span>${esc(backLabel)}</span></button><span class="modal-head-sep" aria-hidden="true">/</span>` : ""}
        <div class="modal-heading">
          <span class="modal-head-title c-cyan-b">${esc(title)}</span>
          ${opts.sessionHeader ? `<span class="modal-session-sub">${esc(subtitle)}</span>` : `<span class="brand-ver">${esc(axVersion())}</span>`}
        </div>
      </div>
      <div class="modal-head-right">
        ${subtitle && !opts.sessionHeader ? `<span class="modal-head-sub c-dim">${esc(subtitle)}</span>` : ""}
        <button type="button" class="rail-icon-btn modal-close" title="Close (Esc)" aria-label="Close">×</button>
      </div>
    </div>
    <div class="modal-body">${bodyHTML}</div>
    ${actions ? `<div class="modal-actions">${actions}</div>` : ""}
    <div class="modal-foot">${footHTML || '<span><kbd class="kbd">esc</kbd> close</span>'}</div>
  </div>`;
  bd.querySelector(".modal-back")?.addEventListener("click", () => onBack());
  bd.querySelector(".modal-close")?.addEventListener("click", closeModal);
  bd.hidden = false;
  if (!same) bd.querySelector(".modal-box").classList?.add("sheet-arriving");
  if (top) bd.querySelector(".modal-body").scrollTop = top;
  const restore = focusedId && $(focusedId);
  (restore && !restore.disabled ? restore : bd.querySelector(".modal-box")).focus({ preventScroll: true });
}

export function openHelpModal(opts = {}) {
  S.modal = {
    type: "help",
    filter: "",
    typing: false,
    onBack: typeof opts.onBack === "function" ? opts.onBack : null,
    backLabel: opts.backLabel || "Back",
  };
  renderHelpModal();
}

function helpGridData() {
  const pair = (a, b, fbA, fbB) => [keyFor(a, fbA), keyFor(b, fbB)].filter(Boolean).join(" / ");
  const kRow = (act, fb, desc) => {
    const k = keyFor(act, fb);
    return k ? [k, desc] : null;
  };
  const pRow = (a, b, fbA, fbB, desc) => {
    const k = pair(a, b, fbA, fbB);
    return k ? [k, desc] : null;
  };
  const clean = (arr) => arr.filter(Boolean);
  return {
    left: [
      {
        title: "MOVE",
        rows: clean([
          pRow("down", "up", "j", "k", "move selection down / up"),
          pRow("top", "bottom", "g", "G", "jump to top / bottom"),
          pRow("half_down", "half_up", "d", "u", "scroll half page down / up"),
          pRow("col_prev", "col_next", "h", "l", "select left / right column"),
        ]),
      },
      {
        title: "SORT & VIEW",
        rows: clean([
          kRow("sort", "s", "sort by selected column (flip)"),
          pRow("col_narrow", "col_widen", "[", "]", "narrow / widen column or sidebar"),
          kRow("col_expand", "z", "snap column or sidebar to content"),
          pRow("locations", "focus_locations", "B", "H", "hide/show / focus Locations"),
          kRow("layout", "|", "toggle stacked / side-by-side"),
          kRow("columns", "\\", "show, hide, reorder columns"),
          pRow("scope", "group_by", "t", "b", "cycle state / cycle group-by"),
          kRow("machines", "m", "filter by machine"),
          [ [keyFor("fold", "space"), keyFor("collapse_all", "-"), keyFor("expand_all", "=")].filter(Boolean).join(" / "), "fold / collapse all / expand all" ],
          kRow("toggle_closed", "o", "toggle closed Locations history"),
          kRow("mux_filter", "X", "cycle active multiplexer filter"),
          kRow("reset_view", "ctrl-r", "reset filters & refresh"),
        ]).filter(([k]) => !!k),
      },
      {
        title: "SEARCH",
        rows: clean([
          pRow("filter", "filter_col", "i", "I", "filter all columns / selected column"),
          kRow("search", "/", "search transcript text"),
          pRow("next_match", "prev_match", "n", "N", "next / previous search match"),
          ["esc", "clear selection, filter, or switch focus"],
        ]),
      },
      {
        title: "MOUSE",
        rows: [
          ["click", "select row, sort header, or cycle scope/toolbar filter"],
          ["click selected / dblclick", "open Session or shell Target"],
          ["drag edge", "resize sidebar, split divider, or column edge"],
          ["dblclick edge", "auto-fit column width or Locations sidebar"],
        ],
      },
    ],
    right: [
      {
        title: "LOCATIONS",
        rows: clean([
          ["enter", "show Sessions; focus shell Target"],
          [[keyFor("fold", "space"), "h / l"].filter(Boolean).join(" / "), "collapse / expand Location; focus Sessions"],
          pRow("collapse_all", "expand_all", "-", "=", "collapse / expand all Locations"),
          [[keyFor("search", "/"), keyFor("filter", "i")].filter(Boolean).join(" / "), "filter Locations by name"],
          kRow("group_by", "b", "group Locations by Host / Mux"),
          ["t", "new Location or Target"],
          kRow("mux_filter", "X", "cycle active multiplexer filter"),
          ["R", "rename selected Location"],
          ["M / S", "move or reorder / swap live Target"],
          pRow("visual", "mark", "v", "V", "select Location range / mark row"),
          ["x", "close live or forget marked closed Locations"],
          ["g then x", "forget unused closed Locations with history shown"],
          ["g / G", "All Locations (clear filter) / end of list"],
        ]),
      },
      {
        title: "PREVIEW",
        rows: clean([
          pRow("preview_down", "preview_up", "J", "K", "scroll preview down / up"),
          pRow("preview_half_down", "preview_half_up", "ctrl-d", "ctrl-u", "preview half page down / up"),
          pRow("preview_top", "preview_bottom", "ctrl-g", "ctrl-e", "preview oldest / newest"),
          [":", "send text or ^C to live Session"],
        ]),
      },
      {
        title: "SESSIONS",
        rows: clean([
          ["enter", "open Target (Pretty view); commit visual range"],
          ["f", "focus Session on host mux"],
          pRow("new", "new_args", "c", "C", "new Session / with args"),
          kRow("fork", "F", "fork Session to any host, harness, or model"),
          kRow("restore", "r", "restore dead Sessions into resurrected Targets"),
          pRow("open_target", "open_args", "O", "E", "restore Target / resume with args"),
          kRow("move", "M", "move selected to Target"),
          kRow("permissions", "Y", "toggle YOLO permission mode"),
          pRow("rename", "label", "R", "T", "rename / tag Session"),
          pRow("visual", "mark", "v", "V", "visual range / mark row"),
          pRow("toggle_archived", "kill", "D", "x", "archive / stop live Session"),
          kRow("yank", "y", "yank Session ID to clipboard"),
          kRow("quit", "q", "return to last or latest Session"),
        ]),
      },
      {
        title: "BROWSER TARGET VIEWPORT",
        rows: [
          ["Ctrl-s \\ | % / - \"", "split pane side-by-side / stacked"],
          ["Ctrl-s h/j/k/l", "focus neighbor pane in Target"],
          ["Ctrl-s r / Space p r", "resize mode (hold h/j/k/l, Esc done)"],
          ["Ctrl-s H/J/K/L", "quick resize active pane"],
          ["Ctrl-s z / x", "zoom pane / close pane"],
          ["Ctrl-s n / p / c", "next / prev / new Target"],
          ["Ctrl-s t / t", "toggle pane between Pretty & PTY"],
          ["e", "expand / collapse execution traces in Pretty"],
          ["F", "fork active Session (host / harness / model)"],
          ["Ctrl-s a", "return to Sessions list"],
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
      foot.innerHTML = `<kbd class="kbd">/</kbd> search  <kbd class="kbd">esc</kbd> ${m.typing ? "done" : "close"}  <kbd class="kbd">?</kbd> <kbd class="kbd">q</kbd> close`;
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
    <input id="help-filter-in" type="text" value="${esc(m.filter)}" placeholder="${isMobile() ? "Search keybindings" : "/ to search keys or descriptions…"}" ${m.typing ? "" : "readonly"}>
    <span id="help-match-count" class="c-dim mono" style="font-size:11px;margin-left:auto">${m.filter.trim() ? `${total} match${total === 1 ? "" : "es"}` : ""}</span>
  </div>`;

  showModal("Keyboard shortcuts", "",
    `${filterHTML}<div id="help-grid-host">${html}</div>`,
    `<span id="help-modal-foot"><kbd class="kbd">/</kbd> search  <kbd class="kbd">esc</kbd> ${m.typing ? "done" : "close"}  <kbd class="kbd">?</kbd> <kbd class="kbd">q</kbd> close</span><span class="c-dim">Mirrors ~/.config/ax/config.toml</span>`,
    860, "", { onBack: m.onBack, backLabel: m.backLabel });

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

export function openColumnsModal(opts = {}) {
  S.modal = {
    type: "columns",
    cursor: 0,
    filter: "",
    typing: false,
    onBack: typeof opts.onBack === "function" ? opts.onBack : null,
    backLabel: opts.backLabel || "Back",
  };
  renderColumnsModal();
}

export function renderColumnsModal() {
  const m = S.modal;
  const order = S.colOrder.length ? S.colOrder : [...S.columns, ...COL_REGISTRY.map((c) => c.key).filter((k) => !S.columns.includes(k))];
  const seen = new Set();
  const all = [];
  for (const k of [...order, ...COL_REGISTRY.map((c) => c.key)]) {
    if (seen.has(k)) continue;
    seen.add(k);
    const c = COL_BY_KEY[k] || (k.startsWith("tag:") ? { key: k, label: k.slice(4).toUpperCase(), header: k.slice(4), width: 14, help: `value of the ${k.slice(4)} label` } : null);
    if (c) all.push(c);
  }
  S.colOrder = all.map((c) => c.key);
  const q = m.filter.trim().toLowerCase();
  const items = q ? all.filter((c) => c.key.includes(q) || (c.label || "").toLowerCase().includes(q) || (c.help || "").toLowerCase().includes(q)) : all;
  m.items = items;
  m.cursor = Math.max(0, Math.min(items.length - 1, m.cursor));

  const filterHTML = `<div class="modal-filter">
    <span class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
    <input id="pop-filter-in" type="text" value="${esc(m.filter)}" placeholder="Filter columns" ${m.typing ? "" : "readonly"}>
  </div>`;
  const rowsHTML = items.map((c, i) => {
    const on = S.columns.includes(c.key);
    const sel = i === m.cursor;
    const ordIdx = S.colOrder.indexOf(c.key);
    const canUp = !q && ordIdx > 0;
    const canDown = !q && ordIdx >= 0 && ordIdx < S.colOrder.length - 1;
    const w = colWidth(c.key);
    return `<div class="pop-row col-modal-row ${sel ? "selected" : ""}" data-pi="${i}">
      <span class="${on ? "c-green-b" : "c-dim"}">[${on ? "x" : " "}]</span>
      <span style="width:12ch;flex:0 0 12ch">${esc(c.label || c.key.toUpperCase())}</span>
      <span class="col-w-ctrl">
        <button type="button" class="col-mini-btn" data-col-w="-2" data-col-key="${esc(c.key)}" title="Narrow column" aria-label="Narrow ${esc(c.label || c.key)}">−</button>
        <span class="c-dim mono" style="width:4ch;text-align:center">${w}ch</span>
        <button type="button" class="col-mini-btn" data-col-w="2" data-col-key="${esc(c.key)}" title="Widen column" aria-label="Widen ${esc(c.label || c.key)}">+</button>
      </span>
      <span class="c-dim col-help-txt">${esc(c.help || "")}</span>
      <span class="col-ord-ctrl">
        <button type="button" class="col-mini-btn" data-col-ord="-1" data-col-pi="${i}" title="Move up (K)" aria-label="Move up"${canUp ? "" : " disabled"}>↑</button>
        <button type="button" class="col-mini-btn" data-col-ord="1" data-col-pi="${i}" title="Move down (J)" aria-label="Move down"${canDown ? "" : " disabled"}>↓</button>
      </span>
    </div>`;
  }).join("") || `<div class="c-dim">No matching columns</div>`;

  const colActions = `<button type="button" class="term-btn sm ghost" id="col-reset-btn" title="Restore default columns and widths">Reset defaults</button><button type="button" class="term-btn sm" id="col-done-btn">Done</button>`;
  showModal("Columns", `${S.columns.length} visible`, filterHTML + rowsHTML,
    `<span><b class="c-bold">space/enter</b> toggle  <b class="c-bold">J/K</b> reorder  <b class="c-bold">i</b> filter  <b class="c-bold">esc</b> close</span>`,
    720, colActions, { onBack: m.onBack, backLabel: m.backLabel });

  const bd = $("modal-backdrop");
  bd.querySelectorAll(".col-mini-btn[data-col-w]").forEach((btn) => {
    btn.addEventListener("click", (e) => {
      e.stopPropagation();
      const key = btn.dataset.colKey;
      const delta = Number(btn.dataset.colW);
      if (!key || !delta) return;
      delete S.colSnapPrev[key];
      S.colWidths[key] = Math.max(key === "spin" ? 1 : 3, Math.min(90, colWidth(key) + delta));
      saveColumnsPrefs();
      render();
      renderColumnsModal();
    });
  });
  bd.querySelectorAll(".col-mini-btn[data-col-ord]").forEach((btn) => {
    btn.addEventListener("click", (e) => {
      e.stopPropagation();
      m.cursor = Number(btn.dataset.colPi);
      reorderColumnInModal(Number(btn.dataset.colOrd));
    });
  });
  $("col-reset-btn")?.addEventListener("click", () => {
    const defaults = COL_REGISTRY.filter((c) => c.default).map((c) => c.key);
    S.columns = defaults.length ? defaults : COL_REGISTRY.slice(0, 7).map((c) => c.key);
    S.colOrder = COL_REGISTRY.map((c) => c.key);
    S.colWidths = {};
    S.colSnapPrev = {};
    S.selCol = 0;
    saveColumnsPrefs();
    render();
    renderColumnsModal();
    flash("reset columns to defaults");
  });
  $("col-done-btn")?.addEventListener("click", closeModal);
  bd.querySelectorAll(".pop-row[data-pi]").forEach((el) => {
    el.addEventListener("click", (e) => {
      if (e.target.closest("button")) return;
      if (String(window.getSelection?.() || "")) return;
      m.cursor = Number(el.dataset.pi);
      toggleColumnInModal();
    });
  });
  bindPopupFilter(m, renderColumnsModal);
}

export function toggleColumnInModal() {
  const m = S.modal;
  const item = m && m.items && m.items[m.cursor];
  if (!item) return;
  const visible = new Set(S.columns);
  if (visible.has(item.key)) {
    if (visible.size <= 1) return;
    visible.delete(item.key);
  } else {
    visible.add(item.key);
  }
  S.columns = S.colOrder.filter((k) => visible.has(k));
  S.selCol = Math.min(S.selCol, Math.max(0, S.columns.length - 1));
  saveColumnsPrefs();
  render();
  renderColumnsModal();
}

export function reorderColumnInModal(delta) {
  const m = S.modal;
  const item = m && m.items && m.items[m.cursor];
  if (!item) return;
  const idx = S.colOrder.indexOf(item.key);
  if (idx < 0) return;
  const next = idx + delta;
  if (next < 0 || next >= S.colOrder.length) return;
  [S.colOrder[idx], S.colOrder[next]] = [S.colOrder[next], S.colOrder[idx]];
  const visible = new Set(S.columns);
  S.columns = S.colOrder.filter((k) => visible.has(k));
  m.cursor = Math.max(0, Math.min(m.items.length - 1, m.cursor + delta));
  saveColumnsPrefs();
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

function liveTargetRows() {
  return (S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) =>
    r.live && r.loc?.session_id && !r.loc.remote && !r.loc.host && (r.kind === "parent" || (r.kind === "target" && r.loc.window_id)));
}

function validLaunchLocation(loc) {
  if (!loc || !(loc.window_id || loc.window?.trim())) return false;
  const live = (S.snap?.locations || []).filter((l) => l.live && l.session_id && !l.remote && !l.host);
  if (loc.session_id) {
    return live.some((l) => (l.instance || "") === (loc.instance || "") && l.session_id === loc.session_id &&
      (!loc.window_id || l.window_id === loc.window_id));
  }
  return !loc.window_id && loc.session?.trim() && !live.some((l) =>
    (!S.muxFilter || locationOwner(l) === S.muxFilter) && (l.session || l.session_id) === loc.session);
}

function newSessionTargetChoices() {
  const choices = [];
  const paths = new Set(), duplicates = new Set();
  for (const r of liveTargetRows()) {
    if (paths.has(r.path)) duplicates.add(r.path);
    paths.add(r.path);
    choices.push({ value: r.path, label: r.path, meta: r.kind === "parent" ? "Location" : "Target", loc: serializeLocation(r.loc) });
  }
  for (const choice of choices) {
    if (!duplicates.has(choice.value)) continue;
    const l = choice.loc;
    choice.meta = [l.instance, l.session_id, l.window_id].filter(Boolean).join(" / ");
  }
  choices.push({ label: "New Target", newTarget: true });
  return choices;
}

function promptNewSessionTarget(m, parent) {
  const owner = S.muxFilter || S.snap?.active_muxes?.[0];
  const instance = S.snap?.mux === "composite" && owner ? `${owner}::` : "";
  const ctrl = locationControls(parent || (instance ? { instance } : null));
  const level = parent ? ctrl.child : ctrl.parent;
  const prefix = parent ? (parent.session || parent.session_id) + " / " : "";
  m.mode = "target_name";
  showModal("New Target", "", `<form id="ns-target-form" class="term-input-row">
    ${prefix ? `<span class="ns-path-prefix mono" title="${esc(prefix)}">${esc(prefix)}</span>` : ""}
    <input id="ns-target-name" class="term-input" type="text" aria-label="${esc(level)} name" placeholder="${esc(level)} name" autocomplete="off" spellcheck="false" required>
    <button class="term-btn primary" type="submit">${parent ? "Choose" : "Next"}</button>
  </form>`, "", 520);
  const input = $("ns-target-name");
  input.focus();
  $("ns-target-form").addEventListener("submit", (event) => {
    event.preventDefault();
    const name = input.value.trim();
    if (!name || /[\x00-\x1f\x7f-\x9f]/.test(name)) {
      flash(`Enter a valid ${level} name`, true);
      return;
    }
    if (!parent) {
      const matches = liveTargetRows().filter((r) => r.kind === "parent" && r.label === name);
      if (matches.length > 1) {
        flash("Multiple Locations have that name. Choose one from the Target list.", true);
        return;
      }
      const loc = matches.length ? matches[0].loc : { instance, session: name };
      promptNewSessionTarget(m, serializeLocation(loc));
      return;
    }
    m.selectedLocation = { ...parent, window: name };
    m.values.target = prefix + name;
    m.mode = m.withArgs && m.fields[m.cursor] === "args" ? "insert" : "normal";
    renderNewSessionModal();
  });
}

export function openNewSessionModal(withArgs, explicitLocRow = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const baseHarnesses = (S.snap && S.snap.harnesses && S.snap.harnesses.length)
    ? S.snap.harnesses.slice()
    : ["claude", "codex", "pi", "opencode", "grok", "agy"];
  const localHarnesses = baseHarnesses.includes("shell") ? baseHarnesses.slice() : [...baseHarnesses, "shell"];
  const remoteHarnesses = baseHarnesses.filter((h) => h !== "shell");

  const allHosts = availableHosts();
  const hasLocalMux = !!(S.snap && (S.snap.mux_active || (S.snap.active_muxes && S.snap.active_muxes.length)));
  const remoteHosts = allHosts.filter((h) => h !== "local");
  const hosts = (!hasLocalMux && remoteHosts.length) ? remoteHosts : allHosts;
  const cur = currentSession();
  const selLoc = explicitLocRow || selectedLocRow();
  const fromLoc = !!explicitLocRow || S.focus === "locations";
  const allSessions = (S.snap && S.snap.sessions) || [];
  const allLocs = (S.snap && S.snap.locations) || [];

  let defHost = hosts[0] || "local";
  if (fromLoc && selLoc.loc && (selLoc.kind === "parent" || selLoc.kind === "target")) {
    const locOwner = selLoc.loc.remote ? (selLoc.loc.host || "") : "local";
    if (!locOwner || !hosts.includes(locOwner) || (locOwner === "local" && !hasLocalMux)) {
      flash(locOwner === "local" ? "local multiplexer is unavailable" : `host ${locOwner || "unknown"} is unavailable`, true);
      return;
    }
    defHost = locOwner;
  } else if (selLoc.loc && selLoc.loc.remote && selLoc.loc.host && hosts.includes(selLoc.loc.host)) {
    defHost = selLoc.loc.host;
  } else if (S.hostFilter && hosts.includes(S.hostFilter)) {
    defHost = S.hostFilter;
  } else if (cur && cur.host && hosts.includes(cur.host)) {
    defHost = cur.host;
  } else if (selLoc.loc && !selLoc.loc.remote && hosts.includes("local")) {
    defHost = "local";
  }

  // Seed local recent directories (strictly excluding remote host paths).
  const localDirSet = new Set();
  const addLocalDir = (d) => { if (d && typeof d === "string" && d.trim()) localDirSet.add(d.trim()); };
  if (defHost === "local") {
    if (explicitLocRow) {
      if (selLoc.loc && !selLoc.loc.remote && selLoc.loc.dirs) selLoc.loc.dirs.forEach(addLocalDir);
      if (cur && !cur.host && cur.dir) addLocalDir(cur.dir);
    } else {
      if (cur && !cur.host && cur.dir) addLocalDir(cur.dir);
      if (selLoc.loc && !selLoc.loc.remote && selLoc.loc.dirs) selLoc.loc.dirs.forEach(addLocalDir);
    }
  }
  allSessions.forEach((s) => { if (!s.host) addLocalDir(s.dir); });
  allLocs.forEach((l) => { if (!l.remote) (l.dirs || []).forEach(addLocalDir); });
  const localDirs = Array.from(localDirSet).slice(0, 60);

  // Seed recent model names by harness.
  const modelsByHarness = {};
  for (const s of allSessions) {
    if (!s.model || !s.harness) continue;
    const set = modelsByHarness[s.harness] || (modelsByHarness[s.harness] = new Set());
    set.add(s.model);
  }

  const activeHarnesses = defHost === "local" ? localHarnesses : remoteHarnesses;
  const defHarness = (cur && cur.harness && activeHarnesses.includes(cur.harness)) ? cur.harness : activeHarnesses[0];
  const locDir = selLoc.loc && !selLoc.loc.remote && selLoc.loc.dirs && selLoc.loc.dirs[0];
  const curDir = cur && !cur.host && cur.dir;
  const defDir = defHost === "local"
    ? ((explicitLocRow ? (locDir || curDir) : (curDir || locDir)) || localDirs[0] || "")
    : "";
  const liveRows = liveTargetRows();
  const selected = defHost === "local" ? liveRows.find((r) => r.key === selLoc.key) : null;
  const parent = defHost === "local" && fromLoc && selected?.kind === "parent" ? selected.loc : null;
  const target = defHost === "local"
    ? (selected?.kind === "target" ? selected
      : !fromLoc && S.focus === "sessions" && cur?.state === "live" && !sessionHost(cur) && cur.location_key
        ? liveRows.find((r) => r.kind === "target" && r.loc.key === cur.location_key) : null)
    : null;
  const remoteSelLoc = defHost !== "local" && selLoc.loc && selLoc.loc.remote && selLoc.loc.host === defHost && selLoc.loc.live
    ? serializeLocation(selLoc.loc)
    : null;
  const remoteDefTarget = remoteSelLoc ? (selLoc.path || selLoc.loc.display_path || selLoc.loc.session || "") : "";
  const showHostField = hosts.length > 1 || (hosts.length === 1 && hosts[0] !== "local");
  const fields = showHostField
    ? ["host", "harness", "dir", "target", "model", "args", "yolo", "launch"]
    : ["harness", "dir", "target", "model", "args", "yolo", "launch"];
  const argsIdx = fields.indexOf("args");

  S.modal = {
    type: "new_session",
    withArgs: !!withArgs,
    fields,
    cursor: withArgs ? argsIdx : 0,
    mode: withArgs ? "insert" : "normal",
    ddCursor: 0,
    ddFilter: "",
    hosts,
    baseHarnesses: localHarnesses,
    remoteBaseHarnesses: remoteHarnesses,
    harnesses: activeHarnesses.slice(),
    localDirs,
    dirChoices: [],
    recentDirsAll: [],
    recentDirsByHarness: {},
    recentModelsByHarness: {},
    dirTouched: false,
    modelTouched: false,
    browsedDirs: [],
    dirBrowseTimer: null,
    dirBrowseSeq: 0,
    dirBrowsing: false,
    hostSeq: 0,
    hostTouched: false,
    hostState: { status: defHost === "local" ? "online" : "checking", latency_ms: 0, os: "", home: "", error: "" },
    modelsByHarness,
    selectedLocation: target ? serializeLocation(target.loc) : remoteSelLoc,
    values: {
      host: defHost,
      harness: defHarness,
      dir: defDir,
      target: target ? target.path : remoteDefTarget,
      model: "",
      args: "",
      yolo: false,
    },
  };
  rebuildNewSessionDirChoices(S.modal);
  if (!S.modal.values.dir) S.modal.values.dir = defaultDirForNewSession(S.modal);
  if (parent) promptNewSessionTarget(S.modal, serializeLocation(parent));
  verifyNewSessionHost(S.modal, defHost, false);
}

export function isRealModelName(model) {
  const m = String(model || "").trim().toLowerCase();
  return !!m && m !== "unknown" && m !== "ax-import" && m !== "?";
}

export function snapshotDirsForHost(hostName, harnessName, sessions = S.snap?.sessions || [], locs = S.snap?.locations || []) {
  const dirs = [];
  const seen = new Set();
  const push = (d) => {
    const v = typeof d === "string" ? d.trim() : "";
    if (v && !seen.has(v)) { seen.add(v); dirs.push(v); }
  };
  const wantHost = hostName || "local";
  const wantHarness = (harnessName || "").trim();
  for (const s of sessions) {
    if ((sessionHost(s) || "local") !== wantHost) continue;
    if (wantHarness && s.harness === wantHarness) push(s.dir);
  }
  for (const s of sessions) {
    if ((sessionHost(s) || "local") !== wantHost) continue;
    push(s.dir);
  }
  for (const l of locs) {
    const lHost = l.remote ? (l.host || "") : "local";
    if (lHost !== wantHost) continue;
    (l.dirs || []).forEach(push);
  }
  return dirs;
}

export function modelsForHostHarness(hostName, harnessName, sessions = S.snap?.sessions || [], hostModelsByHarness = null, forkSource = null) {
  const out = [];
  const seen = new Set();
  const push = (md) => {
    const v = String(md || "").trim();
    if (isRealModelName(v) && !seen.has(v)) { seen.add(v); out.push(v); }
  };
  const wantHost = hostName || "local";
  const wantHarness = (harnessName || "").trim();
  if (forkSource && (sessionHost(forkSource) || "local") === wantHost && forkSource.harness === wantHarness) {
    push(forkSource.model);
  }
  if (hostModelsByHarness && Array.isArray(hostModelsByHarness[wantHarness])) {
    hostModelsByHarness[wantHarness].forEach(push);
  }
  for (const s of sessions) {
    if ((sessionHost(s) || "local") === wantHost && s.harness === wantHarness) {
      push(s.model);
    }
  }
  return out;
}

export function defaultForkModelFor(forkSource, hostName, harnessName) {
  if (!forkSource) return "";
  const srcHost = sessionHost(forkSource) || "local";
  const dstHost = hostName || "local";
  if (srcHost === dstHost && forkSource.harness === harnessName && isRealModelName(forkSource.model)) {
    return String(forkSource.model).trim();
  }
  return "";
}

function rebuildNewSessionDirChoices(m) {
  const dirs = [];
  const seen = new Set();
  const pushDir = (d) => { if (d && !seen.has(d)) { seen.add(d); dirs.push(d); } };
  const h = (m.values.harness || "").trim();
  const byH = (m.recentDirsByHarness || {})[h] || [];
  byH.forEach(pushDir);
  snapshotDirsForHost(m.values.host, h).forEach(pushDir);
  if (m.hostState && m.hostState.home) pushDir(m.hostState.home);
  (m.recentDirsAll || []).forEach(pushDir);
  if (m.values.host === "local") (m.localDirs || []).forEach(pushDir);
  m.dirChoices = dirs;
}

function defaultDirForNewSession(m) {
  const h = (m.values.harness || "").trim();
  const byH = (m.recentDirsByHarness || {})[h] || [];
  if (byH.length) return byH[0];
  if (m.values.host !== "local") {
    return (m.dirChoices || [])[0] || (m.hostState && m.hostState.home) || "~";
  }
  return (m.dirChoices || [])[0] || (m.hostState && m.hostState.home) || "";
}

const FORK_UNWRITABLE_HARNESSES = new Set(["shell", "grok", "opencode"]);

function filterForkHarnesses(list) {
  return (list || []).filter((h) => {
    const lo = String(h || "").trim().toLowerCase();
    return lo && !FORK_UNWRITABLE_HARNESSES.has(lo);
  });
}

export function openForkSessionModal(srcSession) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const src = srcSession || currentSession();
  if (!src || !src.id) { flash("select a session to fork", true); return; }
  if (src.live_pane) { flash("fork requires a saved session", true); return; }

  const baseHarnesses = filterForkHarnesses(
    (S.snap && S.snap.harnesses && S.snap.harnesses.length) ? S.snap.harnesses : ["claude", "codex", "pi", "agy"]
  );
  const allHosts = availableHosts();
  const srcHost = sessionHost(src) || "local";
  const hasLocalMux = !!(S.snap && (S.snap.mux_active || (S.snap.active_muxes && S.snap.active_muxes.length)));
  const remoteHosts = allHosts.filter((h) => h !== "local");
  const hosts = (!hasLocalMux && remoteHosts.length && srcHost !== "local") ? remoteHosts : allHosts;
  const defHost = hosts.includes(srcHost) ? srcHost : (hosts[0] || "local");

  const allSessions = (S.snap && S.snap.sessions) || [];
  const allLocs = (S.snap && S.snap.locations) || [];
  const localDirSet = new Set();
  const addLocalDir = (d) => { if (d && typeof d === "string" && d.trim()) localDirSet.add(d.trim()); };
  if (defHost === "local" && src.dir) addLocalDir(src.dir);
  allSessions.forEach((s) => { if (!s.host) addLocalDir(s.dir); });
  allLocs.forEach((l) => { if (!l.remote) (l.dirs || []).forEach(addLocalDir); });
  const localDirs = Array.from(localDirSet).slice(0, 60);

  const modelsByHarness = {};
  for (const s of allSessions) {
    if (!s.model || !s.harness) continue;
    const set = modelsByHarness[s.harness] || (modelsByHarness[s.harness] = new Set());
    set.add(s.model);
  }
  if (src.model && src.harness) {
    const set = modelsByHarness[src.harness] || (modelsByHarness[src.harness] = new Set());
    set.add(src.model);
  }

  const defHarness = baseHarnesses.includes(src.harness) ? src.harness : baseHarnesses[0];
  const sameHost = defHost === srcHost;
  const seedHostDirs = snapshotDirsForHost(defHost, defHarness, allSessions, allLocs);
  const defDir = sameHost ? (src.dir || seedHostDirs[0] || "") : (seedHostDirs[0] || (defHost === "local" ? (localDirs[0] || "") : ""));
  const defModel = defaultForkModelFor(src, defHost, defHarness);
  const rawName = (displayName(src) || "").trim();
  const defName = rawName && !rawName.endsWith("(fork)") ? `${rawName} (fork)` : rawName;

  const showHostField = hosts.length > 1 || (hosts.length === 1 && hosts[0] !== "local");
  const fields = showHostField
    ? ["host", "harness", "dir", "target", "model", "name", "args", "yolo", "launch"]
    : ["harness", "dir", "target", "model", "name", "args", "yolo", "launch"];

  S.modal = {
    type: "new_session",
    forkSource: src,
    withArgs: false,
    fields,
    cursor: 0,
    mode: "normal",
    ddCursor: 0,
    ddFilter: "",
    hosts,
    baseHarnesses: baseHarnesses.slice(),
    remoteBaseHarnesses: baseHarnesses.slice(),
    harnesses: baseHarnesses.slice(),
    localDirs,
    dirChoices: [],
    recentDirsAll: [],
    recentDirsByHarness: {},
    recentModelsByHarness: {},
    dirTouched: sameHost && !!src.dir,
    modelTouched: false,
    browsedDirs: [],
    dirBrowseTimer: null,
    dirBrowseSeq: 0,
    dirBrowsing: false,
    hostSeq: 0,
    hostTouched: true,
    hostState: { status: defHost === "local" ? "online" : "checking", latency_ms: 0, os: "", home: "", error: "" },
    modelsByHarness,
    selectedLocation: null,
    values: {
      host: defHost,
      harness: defHarness,
      dir: defDir,
      target: "",
      model: defModel,
      name: defName,
      args: "",
      yolo: !!src.yolo,
    },
  };
  rebuildNewSessionDirChoices(S.modal);
  verifyNewSessionHost(S.modal, defHost, false);
}

export function selectNewSessionHarness(m, harness) {
  m.values.harness = harness;
  if (m.forkSource && !m.modelTouched) {
    m.values.model = defaultForkModelFor(m.forkSource, m.values.host, harness);
  }
  rebuildNewSessionDirChoices(m);
  if (m.dirTouched) return;
  const next = defaultDirForNewSession(m);
  if (next && next !== m.values.dir) {
    m.values.dir = next;
    cancelDirectoryBrowse(m);
    m.browsedDirs = [];
  }
}

export async function verifyNewSessionHost(m, hostName, resetDir) {
  if (!m || S.modal !== m) return;
  const seq = ++m.hostSeq;
  m.hostCheck?.abort();
  m.hostCheck = new AbortController();
  cancelDirectoryBrowse(m);
  const harness = m.values.harness;
  m.values.host = hostName;
  // Clear the previous owner's home before seeding directory choices.
  m.hostState = {
    status: hostName === "local" ? "online" : "checking",
    latency_ms: 0,
    os: "",
    home: "",
    error: "",
  };
  if (resetDir) {
    m.values.dir = "";
    m.dirTouched = false;
    m.modelTouched = false;
    m.values.model = defaultForkModelFor(m.forkSource, hostName, m.values.harness);
    m.dirChoices = [];
    m.recentDirsAll = [];
    m.recentDirsByHarness = {};
    m.recentModelsByHarness = {};
    m.browsedDirs = [];
    m.selectedLocation = null;
    m.values.target = "";
    rebuildNewSessionDirChoices(m);
    const seedDir = (m.dirChoices || [])[0] || "";
    if (seedDir) m.values.dir = seedDir;
  }
  renderNewSessionModal();
  try {
    const path = `/api/v1/hosts/${encodeURIComponent(hostName)}/check`;
    const options = { signal: m.hostCheck.signal, timeoutMs: 6500 };
    // A brief relay stall can exhaust the gateway's four-second probe.
    // Retry only this read, never the launch or fork POST.
    let info = await api(path, options).catch(err => {
      if (err.name === "TimeoutError" || err.httpStatus === 504 || err.httpStatus === 408) return null;
      throw err;
    });
    if (S.modal !== m || m.hostSeq !== seq) return;
    if (!info || (!info.online && /timed out|deadline exceeded/i.test(info.error || ""))) {
      info = await api(path, options);
      if (S.modal !== m || m.hostSeq !== seq) return;
    }
    m.hostState = {
      status: info.online ? "online" : "offline",
      latency_ms: info.latency_ms || 0,
      os: info.os || "",
      home: info.home || "",
      error: info.error || "",
    };
    if (info.online) {
      if (Array.isArray(info.harnesses) && info.harnesses.length) {
        let hs = info.harnesses.filter((h) => hostName === "local" || h !== "shell");
        if (m.forkSource) {
          hs = filterForkHarnesses(hs);
        } else if (hostName === "local" && !hs.includes("shell")) {
          hs.push("shell");
        }
        m.harnesses = hs;
        if (!hs.includes(m.values.harness)) m.values.harness = hs[0] || "";
      } else {
        let hs = (hostName === "local" ? m.baseHarnesses : (m.remoteBaseHarnesses || m.baseHarnesses.filter((h) => h !== "shell"))).slice();
        if (m.forkSource) hs = filterForkHarnesses(hs);
        m.harnesses = hs;
        if (!m.harnesses.includes(m.values.harness)) m.values.harness = m.harnesses[0] || "";
      }
      if (!m.modelTouched) {
        m.values.model = defaultForkModelFor(m.forkSource, hostName, m.values.harness);
      }
      m.recentDirsAll = Array.isArray(info.recent_dirs) ? info.recent_dirs.slice() : [];
      m.recentDirsByHarness = (info.recent_dirs_by_harness && typeof info.recent_dirs_by_harness === "object")
        ? info.recent_dirs_by_harness
        : {};
      m.recentModelsByHarness = (info.recent_models_by_harness && typeof info.recent_models_by_harness === "object")
        ? info.recent_models_by_harness
        : {};
      rebuildNewSessionDirChoices(m);
      if (!m.dirTouched && (resetDir || !m.values.dir || hostName !== "local" || m.values.harness !== harness)) {
        m.values.dir = defaultDirForNewSession(m);
      }
      renderNewSessionModal();
      // Recent paths are already in the check response. Only scan the
      // filesystem when the user actually opens the directory picker.
      if (m.fields[m.cursor] === "dir" && (m.mode === "dropdown" || m.mode === "dropdown_filter")) {
        browseNewSessionDirs(m, m.ddFilter || m.values.dir || info.home || "~", false);
      }
    } else {
      m.browsedDirs = [];
      renderNewSessionModal();
    }
  } catch (err) {
    if (S.modal !== m || m.hostSeq !== seq) return;
    m.hostState = { status: "offline", latency_ms: 0, os: "", home: "", error: err.message };
    m.browsedDirs = [];
    renderNewSessionModal();
  }
}

function cancelDirectoryBrowse(m) {
  clearTimeout(m.dirBrowseTimer);
  m.dirRequest?.abort();
  m.dirRequest = null;
  m.dirBrowseSeq++;
  m.dirBrowsing = false;
  m.dirError = "";
}

export function scheduleBrowseNewSessionDirs(m, query) {
  if (!m || S.modal !== m || m.hostState.status !== "online") return;
  cancelDirectoryBrowse(m);
  m.dirBrowseTimer = setTimeout(() => browseNewSessionDirs(m, query, false), 180);
}

export async function browseNewSessionDirs(m, query, quiet) {
  if (!m || S.modal !== m || m.hostState.status !== "online") return;
  cancelDirectoryBrowse(m);
  const hostName = m.values.host || "local";
  const seq = m.dirBrowseSeq;
  m.dirRequest = new AbortController();
  m.dirBrowsing = true;
  if (!quiet) renderNewSessionModal();
  try {
    const res = await api(`/api/v1/hosts/${encodeURIComponent(hostName)}/dirs?prefix=${encodeURIComponent(query || "")}`, {
      signal: m.dirRequest.signal, timeoutMs: 6500,
    });
    if (S.modal !== m || m.dirBrowseSeq !== seq || m.values.host !== hostName) return;
    if (!res.online) throw new Error(res.error || "Directory lookup failed");
    const dirs = new Set();
    if (res.exists && res.prefix) dirs.add(res.prefix);
    for (const dir of res.dirs || []) if (dir) dirs.add(dir);
    m.browsedDirs = [...dirs];
    if (!m.dirTouched && !m.values.dir && (res.prefix || res.home)) {
      m.values.dir = res.prefix || res.home;
    }
  } catch {
    if (S.modal !== m || m.dirBrowseSeq !== seq || m.values.host !== hostName) return;
    // Suggestions are optional. The owner checks the actual path at launch.
    m.browsedDirs = [];
    m.dirError = "Can’t list directories. Choose a recent directory or type a path.";
  }
  m.dirBrowsing = false;
  m.dirRequest = null;
  if (!m.submitting) renderNewSessionModal();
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
    if (m.values.host !== "local") {
      const seenParents = new Set();
      const seenTargets = new Set();
      items = [{ value: "", label: "(default remote Target)", meta: `${m.values.host} auto`, loc: null }];
      const remoteMuxLabel = (loc) => {
        const inst = String(loc?.instance || "");
        const afterHost = inst.includes("::") ? inst.slice(inst.indexOf("::") + 2) : inst;
        const backend = afterHost.split(":")[0];
        return backend && backend !== "mux" ? `${m.values.host} ${backend}` : `${m.values.host}`;
      };
      for (const l of (S.snap && S.snap.locations) || []) {
        if (!l.remote || !l.live || l.host !== m.values.host || !l.session_id) continue;
        const pKey = l.parent_key || `${l.instance}|${l.session_id}`;
        if (!seenParents.has(pKey)) {
          seenParents.add(pKey);
          const parentLoc = {
            instance: l.instance,
            session_id: l.session_id,
            session: l.session || l.session_id,
            window_id: "",
            window: "",
          };
          items.push({
            value: parentLoc.session,
            label: parentLoc.session,
            meta: `${remoteMuxLabel(l)} · new Target`,
            loc: serializeLocation(parentLoc),
          });
        }
        if (l.window_id && !seenTargets.has(l.key)) {
          seenTargets.add(l.key);
          const path = l.display_path || `${l.session || l.session_id} / ${l.window || l.window_id}`;
          items.push({
            value: path,
            label: path,
            meta: `${remoteMuxLabel(l)} · Target`,
            loc: serializeLocation(l),
          });
        }
      }
    } else {
      items = m.forkSource
        ? [{ value: "", label: "(default local Target)", meta: "auto", loc: null }, ...newSessionTargetChoices()]
        : newSessionTargetChoices();
    }
  } else if (f === "model") {
    const models = modelsForHostHarness(m.values.host, m.values.harness, (S.snap && S.snap.sessions) || [], m.recentModelsByHarness, m.forkSource);
    items = [{ value: "", label: "(harness default)", meta: "" }, ...models.map((md) => ({ value: md, label: md, meta: "" }))];
  }
  if (q) {
    items = items.filter((it) => it.label.toLowerCase().includes(q) || (it.value || "").toLowerCase().includes(q) || (it.meta || "").toLowerCase().includes(q));
    if ((f === "dir" || f === "model" || (f === "target" && m.values.host !== "local")) && !items.some((it) => it.value === m.ddFilter.trim())) {
      items.push({ value: m.ddFilter.trim(), label: `Use "${m.ddFilter.trim()}"`, meta: "custom" });
    }
  }
  return items;
}

export function renderNewSessionModal() {
  const m = S.modal;
  if (!m || m.type !== "new_session" || m.mode === "target_name") return;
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
    const active = !m.submitting && m.cursor === idx;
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
          : `<span class="mono ns-choice">${esc(it.label)}</span>`;
        return `<button type="button" class="pop-row ${sel ? "selected" : ""}" data-nsdd="${di}">
          ${lbl}
          ${it.meta && !(isMobile() && it.isHarness) ? `<span class="c-dim mono" style="margin-left:auto;font-size:11px;overflow:hidden;text-overflow:ellipsis">${esc(it.meta)}</span>` : ""}
        </button>`;
      }).join("") || `<div class="pop-row c-dim">${emptyText}</div>`;
      const filterPH = isMobile() ? (key === "dir" ? "Directory path" : "Filter") : key === "dir"
        ? `type / or ~/ to browse ${m.values.host} directories`
        : key === "model" ? "i to filter or type custom value" : "i to filter";
      ddHTML = `<div class="ns-dd">
        <div class="ns-dd-filter">
          <span class="c-cyan mono${key === "dir" && m.dirBrowsing ? " ax-busy" : ""}">${m.mode === "dropdown_filter" ? "INSERT /" : "/"}</span>
          <input id="ns-dd-in" aria-label="Filter ${esc(label)}" type="text" value="${esc(m.ddFilter)}" placeholder="${esc(filterPH)}" ${m.mode === "dropdown_filter" ? "" : "readonly"}>
        </div>
        ${key === "dir" && m.dirError ? `<div class="c-yellow" role="status">${esc(m.dirError)}</div>` : ""}
        <div class="ns-dd-list">${listHTML}</div>
      </div>`;
    }
    return `<div class="${cls}" data-nsf="${idx}"${editing ? "" : ' role="button" tabindex="0"'}>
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
      return `<input id="ns-edit-in" aria-label="${esc(fieldKey)}" class="ns-input" style="${mono ? "" : "font-family:var(--sans)"}" type="text" value="${esc(m.values[fieldKey])}" placeholder="${esc(placeholder)}" autocomplete="off" spellcheck="false">`;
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
  const launchDisabled = m.submitting || (m.values.host !== "local" && hs.status !== "online");
  const launchIdx = fieldIdx("launch");

  const targetLabel = m.values.host !== "local"
    ? (m.values.target || "(default remote Target)")
    : (m.values.target || (m.forkSource ? "(default local Target)" : "Choose Target"));
  const targetValHTML = `<span class="ns-val mono${!m.values.target && (m.values.host !== "local" || m.forkSource) ? " c-dim" : ""}">${esc(targetLabel)}</span>`;
  const forkBanner = m.forkSource
    ? `<div class="fork-source-banner"><svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="5" cy="3.5" r="1.75"/><circle cx="11" cy="3.5" r="1.75"/><circle cx="8" cy="12.5" r="1.75"/><path d="M5 5.25v1.5c0 1.4 3 1.6 3 3.25V10.75M11 5.25v1.5c0 1.4-3 1.6-3 3.25"/></svg><span class="c-dim">From</span><span class="mono">${esc(sessionHost(m.forkSource) || "local")}</span><span class="c-dim">·</span><span class="h-badge ${harnessClass(m.forkSource.harness)}">${esc(m.forkSource.harness || "?")}</span><span class="fork-source-title" title="${esc(displayName(m.forkSource))}">${esc(displayName(m.forkSource))}</span></div>`
    : "";
  const bodyHTML = `${forkBanner}<div class="ns-form">
    ${rowHTML("host", "Host", hostVal, { caret: true })}
    ${rowHTML("harness", "Harness", hVal, { caret: true })}
    ${rowHTML("dir", "Directory", makeTextCtrl("dir", dirPlaceholder), { caret: true })}
    ${rowHTML("target", "Target", targetValHTML, { caret: true })}
    ${rowHTML("model", "Model", makeTextCtrl("model", "Harness default"), { caret: true })}
    ${rowHTML("name", "Name", makeTextCtrl("name", "Optional session name", false))}
    ${rowHTML("args", "Arguments", makeTextCtrl("args", "Optional CLI flags"))}
    ${rowHTML("yolo", "Permissions", yoloCtrl)}
  </div>`;
  const primaryLbl = hs.status === "checking" ? "Checking…" : (m.forkSource ? "Fork & Open" : "Launch");
  const actions = m.submitting ? `
      <div id="ns-progress" class="ax-busy" role="status">${esc(m.progress)}</div>
      <button type="button" class="term-btn" id="ns-cancel" title="Continue in the background">Hide</button>` : `
      <button type="button" class="term-btn" id="ns-cancel" title="Cancel (Esc)">Cancel</button>
      ${hs.status === "offline" && !m.submitting ? '<button type="button" class="term-btn" id="ns-retry">Retry check</button>' : ""}
      <button type="button" class="term-btn primary ${hs.status === "checking" ? "ax-busy" : ""} ${m.cursor === launchIdx ? "selected" : ""}" id="ns-launch" title="${m.forkSource ? "Fork Session (Ctrl+Enter)" : "Launch Session (Ctrl+Enter)"}" ${launchDisabled ? "disabled" : ""} style="${m.cursor === launchIdx ? "outline:2px solid var(--border-focus);outline-offset:2px" : ""}">${primaryLbl}</button>`;

  const footHTML = ddOpen
    ? `<span><kbd class="kbd">j/k</kbd> select · <kbd class="kbd">i</kbd> filter · <kbd class="kbd">enter</kbd> choose · <kbd class="kbd">esc</kbd> back</span>`
    : m.mode === "insert"
      ? `<span><kbd class="kbd">enter</kbd> next · <kbd class="kbd">ctrl+enter</kbd> ${m.forkSource ? "fork" : "launch"} · <kbd class="kbd">esc</kbd> done editing</span>`
      : `<span><kbd class="kbd">j/k</kbd> move · <kbd class="kbd">enter</kbd> edit · <kbd class="kbd">space</kbd> toggle · <kbd class="kbd">ctrl+enter</kbd> ${m.forkSource ? "fork" : "launch"}</span>`;

  const modalTitle = m.forkSource ? "Fork Session" : (m.withArgs ? "New Session (with args)" : "New Session");
  const failure = m.launchError ? `<div class="launch-failure" role="alert">${esc(m.launchError)}</div>` : "";
  showModal(modalTitle, "", bodyHTML + failure, m.submitting ? "You can hide this window while AgentSwitch continues." : footHTML, 560, actions);
  $("modal-backdrop").querySelector(".modal-body").inert = !!m.submitting;
  if (m.submitting) {
    $("ns-cancel")?.addEventListener("click", closeModal);
    return;
  }
  if (m.launchError) $("modal-backdrop").querySelector(".launch-failure").scrollIntoView({ block: "nearest" });

  const bd = $("modal-backdrop");
  bd.querySelectorAll(".ns-row[data-nsf]").forEach((el) => {
    el.addEventListener("click", (event) => {
      if (event.target === $("ns-edit-in") || String(window.getSelection?.() || "")) return;
      const idx = Number(el.dataset.nsf);
      const f = m.fields[idx];
      m.cursor = idx;
      if (f === "yolo") {
        m.values.yolo = !m.values.yolo;
        m.mode = "normal";
      } else if (f === "host" || f === "harness" || f === "target" || f === "dir" || (f === "model" && (m.modelsByHarness[m.values.harness] || new Set()).size)) {
        m.mode = (ddOpen && activeField === f) ? "normal" : "dropdown";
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
      if (String(window.getSelection?.() || "")) return;
      ev.stopPropagation();
      m.ddCursor = Number(el.dataset.nsdd);
      commitNewSessionDropdown();
    });
  });
  $("ns-cancel")?.addEventListener("click", closeModal);
  $("ns-retry")?.addEventListener("click", () => verifyNewSessionHost(m, m.values.host, false));
  $("ns-launch")?.addEventListener("click", submitNewSessionModal);

  const editIn = $("ns-edit-in");
  if (editIn) {
    editIn.focus();
    editIn.setSelectionRange(editIn.value.length, editIn.value.length);
    editIn.addEventListener("input", () => {
      m.values[activeField] = editIn.value;
      if (activeField === "model") m.modelTouched = true;
      if (activeField === "dir") {
        m.dirTouched = true;
        scheduleBrowseNewSessionDirs(m, editIn.value);
      }
    });
  }
  const ddIn = $("ns-dd-in");
  if (ddIn && m.mode === "dropdown") {
    ddIn.addEventListener("click", () => {
      m.mode = "dropdown_filter";
      renderNewSessionModal();
    });
    if (isMobile()) bd.querySelector(".ns-dd").scrollIntoView({ block: "nearest" });
  }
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
    if (f === "target" && m.values.host === "local" && (picked.newTarget || (!m.forkSource && !picked.loc?.window_id) || (m.forkSource && picked.loc && !picked.loc.window_id))) {
      m.ddFilter = "";
      promptNewSessionTarget(m, picked.loc);
      return;
    }
    const prevHost = m.values.host;
    m.values[f] = picked.value;
    if (f === "model") m.modelTouched = true;
    if (f === "host") {
      m.hostTouched = true;
      m.mode = "normal";
      m.ddFilter = "";
      if (picked.value !== prevHost || m.hostState.status === "offline") {
        verifyNewSessionHost(m, picked.value, picked.value !== prevHost);
        return;
      }
    } else if (f === "dir") {
      cancelDirectoryBrowse(m);
      m.dirTouched = true;
    } else if (f === "harness") {
      selectNewSessionHarness(m, picked.value);
    } else if (f === "target") {
      m.selectedLocation = picked.loc || null;
    }
  }
  m.mode = "normal";
  m.ddFilter = "";
  renderNewSessionModal();
}

export function splitArgs(raw) {
  const args = [];
  let quote = "", word = "", started = false;
  for (let i = 0; i < raw.length; i++) {
    const c = raw[i];
    if (c === "\\" && quote !== "'") {
      const next = raw[++i];
      if (next === undefined) throw new Error("Trailing backslash in arguments");
      if (next === "\n") continue;
      if (quote && !'\\$`"'.includes(next)) word += "\\";
      word += next;
    } else if (quote) {
      if (c === quote) quote = "";
      else word += c;
    } else if (c === "'" || c === '"') {
      quote = c;
    } else if (/\s/.test(c)) {
      if (started) args.push(word);
      word = "";
      started = false;
      continue;
    } else word += c;
    started = true;
  }
  if (quote) throw new Error("Unclosed quote in arguments");
  if (started) args.push(word);
  return args;
}

async function launchSession(m, path, body) {
  const key = JSON.stringify([path, body]);
  if (actionPending(key)) {
    flash("This request is already in progress");
    return null;
  }
  const auth = S.authEpoch;
  const dest = `${body.harness} on ${body.dest_host || body.host || "local"}`;
  cancelDirectoryBrowse(m);
  m.submitting = true;
  m.mode = "normal";
  m.launchError = "";
  m.progress = `${m.forkSource ? "Forking to" : "Launching"} ${dest}…`;
  renderNewSessionModal();
  try {
    // A cross-host fork can require two 45s transfers. Neither write can
    // safely be retried just because its response was lost.
    const res = await runAction(key, m.progress, () => api(path, {
      method: "POST", timeoutMs: m.forkSource ? 100000 : 30000, body: JSON.stringify(body),
    }), () => S.modal === m && $("ns-progress"));
    if (S.authEpoch !== auth) return null;
    if (!res || (!res.id && res.harness !== "shell")) throw new Error("Missing Session confirmation");
    if (S.modal !== m) {
      flash(res.launch_error ? `Fork saved, launch failed: ${res.launch_error}` : `${m.forkSource ? "Forked to" : "Launched"} ${dest}`, !!res.launch_error);
      refreshSnapshot();
      return null;
    }
    closeModal();
    return res;
  } catch (err) {
    if (S.authEpoch !== auth) return null;
    const uncertain = !err.httpStatus || err.httpStatus >= 500 || err.httpStatus === 408;
    const message = uncertain ? `${err.message}. Check Sessions before trying again; ${dest} may have started.` : err.message;
    if (uncertain) refreshSnapshot();
    if (S.modal !== m) flash(message, true);
    else {
      m.submitting = false;
      m.launchError = message;
      renderNewSessionModal();
    }
    return null;
  }
}

export async function submitNewSessionModal() {
  const m = S.modal;
  if (!m || m.type !== "new_session" || m.mode === "target_name" || m.submitting) return;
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
  const argsRaw = m.values.args || "";
  let args;
  try {
    args = splitArgs(argsRaw);
  } catch (err) {
    flash(err.message, true);
    m.cursor = m.fields.indexOf("args");
    m.mode = "insert";
    renderNewSessionModal();
    return;
  }
  const isRemoteHost = hostName !== "local";
  const loc = m.selectedLocation;
  if (m.forkSource) {
    if (!isRemoteHost && loc && !validLaunchLocation(loc)) {
      flash("Location changed. Choose a Target again.", true);
      m.selectedLocation = null;
      m.values.target = "";
      m.cursor = m.fields.indexOf("target");
      m.mode = "dropdown";
      m.ddFilter = "";
      m.ddCursor = 0;
      renderNewSessionModal();
      return;
    }
    const src = m.forkSource;
    const body = {
      dest_host: isRemoteHost ? hostName : "local",
      harness: m.values.harness,
      dir,
      model: (m.values.model || "").trim(),
      name: (m.values.name || "").trim(),
      yolo: !!m.values.yolo,
      args: argsRaw.trim(),
      launch: true,
      focus: false,
    };
    if (loc) {
      body.location = serializeLocation(loc);
    } else {
      const remTarget = (m.values.target || "").trim();
      if (remTarget) body.target = remTarget;
    }
    const res = await launchSession(m, sessionPath(src, "/fork"), body);
    if (res) {
      const destLabel = `${res.host ? `${res.host} · ` : ""}${res.harness}${res.model ? ` (${res.model})` : ""}`;
      if (res.launch_error) {
        flash(`forked to ${destLabel}, launch failed: ${res.launch_error}`, true);
      } else {
        flash(`forked → ${destLabel} · ${res.messages || 0} msgs`);
      }
      if (res.id) {
        openSessionWorkspace({
          id: res.id,
          key: res.key || (res.host ? `${res.host}/${res.id}` : res.id),
          host: res.host || "",
          harness: res.harness,
          model: res.model || "",
          name: res.name || "",
          title: res.name || tildeTail(res.dir, 0),
          dir: res.dir,
          state: res.launched ? "live" : "stopped",
          yolo: !!body.yolo,
          location_path: res.location ? (res.location.display_path || "") : "",
        }, {});
      }
      refreshSnapshot();
    }
    return;
  }
  if (!isRemoteHost && !validLaunchLocation(loc)) {
    flash(loc ? "Location changed. Choose a Target again." : "Choose a Target", true);
    m.selectedLocation = null;
    m.values.target = "";
    m.cursor = m.fields.indexOf("target");
    m.mode = "dropdown";
    m.ddFilter = "";
    m.ddCursor = 0;
    renderNewSessionModal();
    return;
  }
  const body = {
    host: isRemoteHost ? hostName : "",
    harness: m.values.harness,
    dir,
    model: (m.values.model || "").trim(),
    yolo: !!m.values.yolo,
    args,
    focus: false,
  };
  if (isRemoteHost) {
    if (loc) {
      body.location = serializeLocation(loc);
    } else {
      const remTarget = (m.values.target || "").trim();
      if (remTarget) body.target = remTarget;
    }
  } else {
    body.location = serializeLocation(loc);
  }
  const res = await launchSession(m, "/api/v1/sessions", body);
  if (res) {
    flash(`launched ${res.host ? `${res.host} ` : ""}${res.harness} (${(res.id || "").slice(0, 8)})`);
    if (res.harness === "shell" && !res.host && S.terminalEnabled) {
      if (res.location && res.location.session_id && res.location.window_id) {
        openLocationTerminal(res.location, `${res.harness} · ${tildeTail(res.dir, 0)}`, {
          paneId: res.pane_id || "",
          harness: res.harness,
        });
      }
    } else if (res.id) {
      // Do not pass launch-only yolo/args into openSessionWorkspace: the Session
      // is already live with those flags, and forwarding yolo would trigger
      // stopForRelaunch when flipping to PTY.
      openSessionWorkspace({
        id: res.id,
        key: res.key || (res.host ? `${res.host}/${res.id}` : res.id),
        host: res.host || "",
        harness: res.harness,
        model: res.model || body.model,
        model_provider: res.model_provider,
        title: tildeTail(res.dir, 0),
        dir: res.dir,
        state: "live",
        location_path: res.location ? (res.location.display_path || "") : "",
        launch_location: res.location || null,
      }, {});
    }
    refreshSnapshot();
  }
}

export function openMoveSessionModal(explicitSessions = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const explicit = Array.isArray(explicitSessions);
  const selected = explicit
    ? explicitSessions.filter((s) => s && !sessionHost(s) && canMutateSession(s))
    : localMutableSelection();
  if (!selected || !selected.length) return;
  const owners = new Set();
  for (const s of selected) {
    if (s.state !== "live") continue;
    const loc = S.snap.locations?.find((l) => l.key === s.location_key);
    const prefix = s.locator?.split(":")[0];
    if (loc) owners.add(locationOwner(loc));
    else if (s.pane_id?.includes("::")) owners.add(s.pane_id.split("::")[0]);
    else if (S.snap.active_muxes?.includes(prefix)) owners.add(prefix);
  }
  if (owners.size > 1) { flash("Select Sessions on the same multiplexer", true); return; }
  const liveLocs = liveTargetRows().filter((r) => !owners.size || owners.has(locationOwner(r.loc)));
  if (!liveLocs.length) { flash("no live Targets available", true); return; }
  openDestinationModal(`Move to Target (${selected.length})`, "move", liveLocs, async (dest) => {
    for (const s of selected) {
      await api(sessionPath(s, "/move"), {
        method: "POST", progress: "Moving Session…",
        body: JSON.stringify({ destination: serializeLocation(dest.loc) }),
      });
    }
    if (!explicit) clearSelection();
    flash(`moved ${selected.length} session${selected.length === 1 ? "" : "s"} → ${dest.path}`);
  });
}

function openDestinationModal(title, verb, all, apply) {
  S.modal = { type: "destination", title, verb, all, apply, cursor: 0, filter: "", typing: false };
  renderDestinationModal();
}

export function renderDestinationModal() {
  const m = S.modal;
  const q = m.filter.trim().toLowerCase();
  m.items = q ? m.all.filter((r) => r.path.toLowerCase().includes(q)) : m.all;
  m.cursor = Math.max(0, Math.min(m.items.length - 1, m.cursor));
  const filterHTML = `<div class="modal-filter">
    <span class="c-cyan">${m.typing ? "INSERT /" : "/"}</span>
    <input id="pop-filter-in" type="text" value="${esc(m.filter)}" placeholder="Filter Locations" ${m.typing ? "" : "readonly"}>
  </div>`;
  const rowsHTML = m.items.map((r, i) => {
    const sel = i === m.cursor;
    const prefix = r.kind === "parent" ? "▦ " : r.kind === "target" ? " └─ " : "";
    return `<div class="pop-row ${sel ? "selected" : ""}" data-mi="${i}">
      <span class="${r.kind === "parent" ? "c-cyan-b" : ""}">${prefix}${esc(r.path)}</span>
    </div>`;
  }).join("") || `<div class="c-dim">No matches</div>`;

  showModal(m.title, "", filterHTML + rowsHTML,
    `<span><b class="c-bold">enter</b> ${esc(m.verb)}  <b class="c-bold">i</b> filter  <b class="c-bold">esc</b> cancel</span>`, 540);

  $("modal-backdrop").querySelectorAll(".pop-row[data-mi]").forEach((el) => {
    el.addEventListener("click", () => {
      if (String(window.getSelection?.() || "")) return;
      m.cursor = Number(el.dataset.mi);
      executeDestinationModal();
    });
  });
  bindPopupFilter(m, renderDestinationModal);
}

function bindPopupFilter(m, redraw) {
  const fin = $("pop-filter-in");
  if (!m.typing) {
    fin.addEventListener("click", () => { m.typing = true; redraw(); });
    return;
  }
  fin.focus();
  fin.setSelectionRange(fin.value.length, fin.value.length);
  fin.addEventListener("input", () => { m.filter = fin.value; redraw(); });
}

export async function executeDestinationModal() {
  const m = S.modal;
  const dest = m && m.items && m.items[m.cursor];
  if (!dest) return;
  closeModal();
  try {
    await m.apply(dest);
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
        <button class="term-btn primary" type="submit" title="Confirm (Enter)">ok</button>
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
  S.modal = { type: "confirm", title, message, dangerLabel, onConfirm, choice: false };
  renderConfirmModal();
}

export function renderConfirmModal() {
  const m = S.modal;
  if (!m || m.type !== "confirm") return;
  showModal(m.title, "",
    `<p style="margin:4px 0">${esc(m.message)}</p>`,
    `<span><b class="c-bold">←/→</b> choose  <b class="c-bold">enter</b> ${m.choice ? esc(m.dangerLabel) : "cancel"}  <b class="c-bold">y</b> confirm  <b class="c-bold">n / esc</b> cancel</span>`, 460,
    `<button type="button" class="term-btn${!m.choice ? " primary" : ""}" id="cf-no" title="Cancel (Esc)">${isMobile() ? "Cancel" : "no (esc)"}</button>
     <button type="button" class="term-btn danger${m.choice ? " primary" : ""}" id="cf-yes" title="${esc(m.dangerLabel)} (y)">${esc(m.dangerLabel)}${isMobile() ? "" : " (y)"}</button>`);
  $("cf-no").addEventListener("click", () => closeModal());
  $("cf-yes").addEventListener("click", async () => {
    const fn = m.onConfirm;
    closeModal();
    await fn();
  });
}

export function openRenameSessionModal(explicitSess = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const s = explicitSess || currentSession();
  if (!canMutateSession(s)) return;
  openSimpleInputModal("Rename Session", "name", s.name || "", s.title || s.id, async (val) => {
    try {
      await api(sessionPath(s), { method: "PATCH", progress: "Renaming Session…", body: JSON.stringify({ name: val.trim() }) });
      flash("renamed session");
    } catch (err) { flash(err.message, true); }
  });
}

export function openTagSessionModal(explicitSessions = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const explicit = Array.isArray(explicitSessions);
  const selected = explicit
    ? explicitSessions.filter((s) => canMutateSession(s))
    : mutableSelection();
  if (!selected || !selected.length) return;

  const counts = new Map();
  for (const s of selected) {
    for (const lbl of (s.labels || [])) {
      counts.set(lbl, (counts.get(lbl) || 0) + 1);
    }
  }
  const existing = Array.from(counts.entries()).sort((a, b) => a[0].localeCompare(b[0]));
  const pendingRem = new Set();

  const renderTags = () => {
    const host = $("tag-existing-host");
    if (!host) return;
    const vis = existing.filter(([tag]) => !pendingRem.has(tag));
    if (!vis.length) {
      host.innerHTML = `<span class="c-dimmer" style="font-size:12px">No tags yet</span>`;
      return;
    }
    host.innerHTML = vis.map(([tag, n]) => {
      const ratio = selected.length > 1 ? ` <span class="c-dimmer">${n}/${selected.length}</span>` : "";
      return `<span class="tag-edit-chip"><span>${esc(tag)}${ratio}</span><button type="button" class="tag-chip-rm" data-rm-tag="${esc(tag)}" aria-label="Remove tag ${esc(tag)}" title="Remove ${esc(tag)}">×</button></span>`;
    }).join("");
    host.querySelectorAll("[data-rm-tag]").forEach((btn) => {
      btn.addEventListener("click", () => {
        pendingRem.add(btn.dataset.rmTag);
        renderTags();
      });
    });
  };

  const title = `Tag ${selected.length} session${selected.length === 1 ? "" : "s"}`;
  S.modal = { type: "plain" };
  showModal(
    title,
    "",
    `<div class="tag-existing-wrap">
      <div class="tag-existing-lbl">Existing tags</div>
      <div id="tag-existing-host" class="tag-existing-list"></div>
    </div>
    <form id="simple-in-form">
      <div class="term-input-row">
        <span class="c-cyan-b">tag ❯</span>
        <input id="simple-in" class="term-input" type="text" value="" placeholder="add tag, key=val, or -tag to remove" autocomplete="off">
      </div>
    </form>`,
    `<span><b class="c-bold">enter</b> apply  <b class="c-bold">esc</b> cancel</span>`,
    520,
    `<button type="button" class="term-btn" id="si-cancel">cancel</button><button type="button" class="term-btn primary" id="si-ok">apply</button>`
  );
  if (isMobile()) $("modal-backdrop")?.querySelector(".modal-box")?.classList.add("is-mob-sheet");
  renderTags();
  const inp = $("simple-in");
  inp.focus();
  const submit = async () => {
    const words = inp.value.trim().split(/\s+/).filter(Boolean);
    const add = [];
    const rem = Array.from(pendingRem);
    for (const w of words) {
      if (w.startsWith("-") && w.length > 1) rem.push(w.slice(1));
      else add.push(w);
    }
    closeModal();
    if (!add.length && !rem.length) return;
    try {
      await Promise.all(selected.map((s) =>
        api(sessionPath(s), { method: "PATCH", progress: "Updating tags…", body: JSON.stringify({ add_labels: add, remove_labels: rem }) })
      ));
      if (!explicit) clearSelection();
      flash("updated tags");
    } catch (err) { flash(err.message, true); }
  };
  $("simple-in-form").addEventListener("submit", (e) => { e.preventDefault(); submit(); });
  $("si-ok").addEventListener("click", submit);
  $("si-cancel").addEventListener("click", closeModal);
}

export function openResumeArgsModal(explicitSess = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const s = explicitSess || currentSession();
  if (!canMutateSession(s)) return;
  openSimpleInputModal("Resume with args", "args", "", "extra CLI flags", async (val) => {
    const options = { yolo: false, args: val.trim() };
    if (await resumeSession(s, options)) openSessionWorkspace(s, options);
  });
}

export function confirmKillSelected(explicitSessions = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const explicit = Array.isArray(explicitSessions);
  const selected = explicit
    ? explicitSessions.filter((s) => canMutateSession(s))
    : mutableSelection();
  if (!selected || !selected.length) return;
  const live = selected.filter((s) => s.state === "live");
  if (!live.length) { flash("no live sessions selected", true); return; }
  const msg = live.length === 1
    ? `Stop "${displayName(live[0])}" and close pane?`
    : `Stop ${live.length} running Sessions and close panes?`;
  openConfirmModal("Stop Session", msg, "Stop", async () => {
    try {
      await Promise.all(live.map((s) => api(sessionPath(s), { method: "DELETE", progress: "Stopping Session…" })));
      if (!explicit) clearSelection();
      flash(`stopped ${live.length} session${live.length === 1 ? "" : "s"}`);
    } catch (err) { flash(err.message, true); }
  });
}

export function openCreateLocationModal(explicitRow = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const r = explicitRow || selectedLocRow();
  if (r.loc && r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  const ctrl = locationControls(r.loc);
  const creatingParent = r.kind === "all" || r.kind === "live";
  if (!creatingParent && (!r.loc || !r.live)) {
    flash("Select All Locations, Live Locations, or a live Location", true);
    return;
  }
  const parent = creatingParent ? {} : { instance: r.loc.instance, session_id: r.loc.session_id, session: r.loc.session };
  const mux = creatingParent && S.muxFilter ? S.muxFilter : undefined;
  const label = creatingParent ? ctrl.parent : ctrl.child;
  const title = creatingParent ? `New ${label}` : `New ${label} in ${parent.session || parent.session_id}`;
  openSimpleInputModal(title, label, "", "enter name", async (val) => {
    if (!val.trim()) return;
    try {
      await api("/api/v1/locations", { method: "POST", progress: "Creating Location…", body: JSON.stringify({ parent, name: val.trim(), mux }) });
      flash(`created ${val.trim()}`);
    } catch (err) { flash(err.message, true); }
  });
}

export function openRenameLocationModal(explicitRow = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const r = explicitRow || selectedLocRow();
  if (r.loc && r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  if (!r.loc || r.closed) return;
  openSimpleInputModal("Rename Location", "name", r.label, "new name", async (val) => {
    if (!val.trim()) return;
    try {
      await api("/api/v1/locations/action", {
        method: "POST", progress: "Renaming Location…",
        body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(r.loc), verb: "rename", value: val.trim() }),
      });
      flash(`renamed → ${val.trim()}`);
    } catch (err) { flash(err.message, true); }
  });
}

export function confirmLocationCloseOrForget(explicitRow = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  if (!explicitRow) {
    const selected = locSelection();
    if (selected.length > 0) {
      if (selected.some((x) => !x.closed)) {
        flash("cannot batch-forget: selection includes live Locations", true);
        return;
      }
      if (selected.some((x) => x.loc && x.loc.remote)) {
        flash("remote peer Locations are read-only from this node", true);
        return;
      }
      openConfirmModal("Forget closed Locations", `Forget history for ${selected.length} selected closed Location${selected.length === 1 ? "" : "s"}?`, "forget", async () => {
        try {
          for (const item of selected) {
            await api("/api/v1/locations/action", {
              method: "POST", progress: "Forgetting Locations…",
              body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(item.loc), verb: "forget" }),
            });
          }
          clearSelection();
          flash(`forgot ${selected.length} Location${selected.length === 1 ? "" : "s"}`);
        } catch (err) { flash(err.message, true); }
      });
      return;
    }
    const unused = unusedClosedLocations();
    if (unused.length > 0) {
      openConfirmModal("Forget unused Locations", `Forget ${unused.length} unused closed Location${unused.length === 1 ? "" : "s"} with no recorded Sessions?`, "forget", async () => {
        try {
          for (const item of unused) {
            await api("/api/v1/locations/action", {
              method: "POST", progress: "Forgetting Locations…",
              body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(item.loc), verb: "forget" }),
            });
          }
          flash(`forgot ${unused.length} unused Location${unused.length === 1 ? "" : "s"}`);
        } catch (err) { flash(err.message, true); }
      });
      return;
    }
  }
  const r = explicitRow || selectedLocRow();
  if (!r.loc) return;
  if (r.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  const verb = r.closed ? "forget" : "close";
  openConfirmModal(r.closed ? "Forget closed Location" : "Close live Location",
    `${r.closed ? "Forget history for" : "Close"} ${r.path}?`, verb, async () => {
      try {
        await api("/api/v1/locations/action", {
          method: "POST", progress: r.closed ? "Forgetting Location…" : "Closing Location…",
          body: JSON.stringify({ scope: S.snap.scope || "", location: serializeLocation(r.loc), verb }),
        });
        flash(`${verb}d ${r.label}`);
      } catch (err) { flash(err.message, true); }
    });
}

export function openMoveOrSwapLocationModal(verb, explicitRow = null) {
  if (S.readOnly) { flash("read-only mode", true); return; }
  const src = explicitRow || selectedLocRow();
  if (src.loc && src.loc.remote) { flash("remote peer Locations are read-only from this node", true); return; }
  if (src.kind !== "target" || src.closed || !src.loc) return;
  const owner = locationOwner(src.loc);
  const ctrl = locationControls(src.loc);
  const location = serializeLocation(src.loc);
  const scope = S.snap.scope || "";
  if (verb === "swap" && !ctrl.swap) {
    flash("This multiplexer does not support swapping Targets", true);
    return;
  }
  if (verb === "move" && ctrl.reorder) {
    const directions = [{ path: "Left", verb: "left" }, { path: "Right", verb: "right" }];
    openDestinationModal(`Move ${src.path}`, "move", directions, async (dest) => {
      await api("/api/v1/locations/action", {
        method: "POST", progress: "Moving Target…",
        body: JSON.stringify({ scope, location, verb: dest.verb }),
      });
      flash(`moved ${src.path} ${dest.verb}`);
    });
    return;
  }
  const candidates = (S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows).filter((r) => {
    if (!r.live || !r.loc || r.loc.remote || locationOwner(r.loc) !== owner) return false;
    if (verb === "swap") return r.kind === "target" && r.key !== src.key;
    return r.kind === "parent" && r.parentKey !== src.parentKey;
  });
  if (!candidates.length) {
    flash(verb === "swap" ? "no other live Targets to swap with" : "no other live Locations to move into", true);
    return;
  }
  const title = verb === "swap" ? `Swap ${src.path} with` : `Move ${src.path} to`;
  openDestinationModal(title, verb, candidates, async (dest) => {
    await api("/api/v1/locations/action", {
      method: "POST", progress: verb === "swap" ? "Swapping Targets…" : "Moving Target…",
      body: JSON.stringify({ scope, location, verb, destination: serializeLocation(dest.loc) }),
    });
    flash(`${verb === "swap" ? "swapped" : "moved"} ${src.path} ↔︎ ${dest.path}`);
  });
}

export function openLocationActionsModal(rowIdx) {
  const r = S.locRows[rowIdx];
  if (!r || !r.loc) return;
  selectLocByIndex(rowIdx);
  const isRemote = !!r.loc.remote;
  const ctrl = locationControls(r.loc);
  const unused = unusedClosedLocations();
  const acts = [];
  if (r.kind === "target" && r.live) {
    acts.push({
      label: r.loc.shell_only && !isRemote ? "Open shell Target" : "Open Target",
      fn: () => { setMobileDrawer(false); activateLocationEnter(); },
    });
  } else {
    acts.push({
      label: "Filter Sessions to Location",
      fn: () => { setMobileDrawer(false); activateLocationEnter(); },
    });
  }
  if (!S.readOnly) {
    acts.push({
      label: "New Session here…",
      fn: () => { setMobileDrawer(false); openNewSessionModal(false, r); },
    });
  }
  if (!S.readOnly && !isRemote) {
    if (r.live) {
      if (r.kind === "parent") {
        acts.push({ label: `New ${ctrl.child} in ${r.label}…`, fn: () => openCreateLocationModal(r) });
      }
      acts.push({ label: "Rename Location…", fn: () => openRenameLocationModal(r) });
      if (r.kind === "target") {
        acts.push({ label: ctrl.reorder ? "Reorder Target…" : "Move Target…", fn: () => openMoveOrSwapLocationModal("move", r) });
        if (ctrl.swap) acts.push({ label: "Swap Target…", fn: () => openMoveOrSwapLocationModal("swap", r) });
      }
      acts.push({ label: "Close live Location", danger: true, fn: () => confirmLocationCloseOrForget(r) });
    } else if (r.closed) {
      acts.push({ label: "Forget closed Location", danger: true, fn: () => confirmLocationCloseOrForget(r) });
    }
    if (unused.length > 0) {
      acts.push({ label: `Forget ${unused.length} unused closed`, danger: true, fn: () => confirmLocationCloseOrForget(null) });
    }
  }
  S.modal = { type: "plain" };
  const sub = [isRemote ? r.loc.host : "local", r.closed ? "closed" : "live"].filter(Boolean).join(" · ");
  const btns = acts.map((a, idx) =>
    `<button type="button" class="mob-sheet-row${a.danger ? " is-danger" : ""}" data-lact="${idx}"><span class="mob-sheet-lbl">${esc(a.label)}</span></button>`
  ).join("");
  showModal(r.path || r.label, sub, `<div class="mob-target-sheet"><div class="mob-sheet-group">${btns}</div></div>`, "", 440);
  if (isMobile()) $("modal-backdrop")?.querySelector(".modal-box")?.classList.add("is-mob-sheet");
  $("modal-backdrop")?.querySelectorAll("[data-lact]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const act = acts[Number(btn.dataset.lact)];
      closeModal();
      if (act) act.fn();
    });
  });
}

function formatConnAge(iso) {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts) || ts <= 0) return "";
  const sec = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  if (sec < 5) return "just now";
  if (sec < 60) return `${sec}s ago`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m ago`;
  const hr = Math.floor(min / 60);
  if (hr < 24) return `${hr}h ago`;
  return `${Math.floor(hr / 24)}d ago`;
}

function fallbackConnectionsFromSnapshot() {
  const snap = S.snap || {};
  const sessions = snap.sessions || [];
  const locations = snap.locations || [];
  const ps = snap.peer_status || {};
  const countHost = (name) => {
    let total = 0, live = 0, locs = 0;
    for (const s of sessions) {
      if ((s.host || "local") === name) {
        total++;
        if (s.state === "live") live++;
      }
    }
    for (const l of locations) {
      if (l.live && (l.host || "local") === name) locs++;
    }
    return { total, live, locs };
  };
  const out = [];
  const localCounts = countHost("local");
  const isGateway = (snap.mux || "") === "none";
  out.push({
    name: "local",
    kind: "local",
    source: "local",
    status: isGateway ? "gateway" : "online",
    ax_version: snap.version || "",
    mux: snap.mux || "",
    sessions: localCounts.total,
    live_sessions: localCounts.live,
    locations: localCounts.locs,
  });
  const seen = new Set(["local"]);
  for (const name of (snap.hosts || [])) {
    if (!name || seen.has(name)) continue;
    seen.add(name);
    const c = countHost(name);
    out.push({
      name,
      kind: "ssh",
      source: "config",
      status: ps[name] || "checking",
      sessions: c.total,
      live_sessions: c.live,
      locations: c.locs,
    });
  }
  return out;
}

async function fetchSettingsConnections(modalRef) {
  if (!modalRef || modalRef.type !== "settings" || modalRef.connLoading) return;
  modalRef.connLoading = true;
  modalRef.connError = "";
  if (S.modal === modalRef) renderSettingsModal();
  try {
    const res = await api("/api/v1/hosts");
    if (S.modal !== modalRef) return;
    modalRef.connections = Array.isArray(res?.connections) ? res.connections : fallbackConnectionsFromSnapshot();
    modalRef.relayEnabled = !!res?.relay_enabled;
    modalRef.connLoaded = true;
    modalRef.connLoading = false;
    renderSettingsModal();
  } catch (err) {
    if (S.modal !== modalRef) return;
    modalRef.connLoading = false;
    modalRef.connError = err?.message || "Failed to load connections";
    renderSettingsModal();
  }
}

async function probeSettingsConnection(modalRef, hostName) {
  if (!modalRef || modalRef.type !== "settings" || !hostName) return;
  modalRef.connChecks = modalRef.connChecks || {};
  modalRef.connChecks[hostName] = { loading: true };
  if (S.modal === modalRef) renderSettingsModal();
  try {
    const res = await api(`/api/v1/hosts/${encodeURIComponent(hostName)}/check`, { timeoutMs: 6500 });
    if (S.modal !== modalRef) return;
    modalRef.connChecks[hostName] = { loading: false, res };
    renderSettingsModal();
  } catch (err) {
    if (S.modal !== modalRef) return;
    modalRef.connChecks[hostName] = { loading: false, error: err?.message || "Check failed" };
    renderSettingsModal();
  }
}

export function openSettingsModal(initialTab = "general") {
  const validTabs = ["general", "connections", "appearance", "about"];
  const tab = validTabs.includes(initialTab) ? initialTab : "general";
  const m = {
    type: "settings",
    tab,
    connections: fallbackConnectionsFromSnapshot(),
    relayEnabled: false,
    connLoaded: false,
    connLoading: false,
    connError: "",
    connChecks: {},
  };
  S.modal = m;
  renderSettingsModal();
  fetchSettingsConnections(m);
}

function themeSwatchesHTML(prof) {
  const c = prof?.colors || {};
  const sw = [c.bg, c.surface_1, c.accent, c.fg].filter(Boolean);
  return `<span class="theme-swatches">${sw.map((hex) => `<span class="theme-dot" style="background:${esc(hex)}"></span>`).join("")}</span>`;
}

function themeOptionsFor(profiles, appearance, selectedId) {
  const wantLight = appearance === "light";
  const matching = profiles.filter((p) => (p.appearance === "light") === wantLight);
  const list = matching.length ? [...matching] : [...profiles];
  if (selectedId && !list.some((p) => p.id === selectedId)) {
    const extra = profiles.find((p) => p.id === selectedId);
    if (extra) list.unshift(extra);
  }
  return list;
}

function renderSettingsConnectionsTab(m) {
  const conns = Array.isArray(m.connections) ? m.connections : [];
  const remotes = conns.filter((c) => c.kind !== "local");
  const onlineRemotes = remotes.filter((c) => c.status === "online").length;
  const localEntry = conns.find((c) => c.kind === "local");
  const isGateway = localEntry?.status === "gateway" || (S.snap?.mux || "") === "none";
  const ordered = isGateway && remotes.length ? [...remotes, ...(localEntry ? [localEntry] : [])] : conns;

  const refreshIcon = `<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12a9 9 0 0 0-9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/><path d="M3 12a9 9 0 0 0 9 9 9.75 9.75 0 0 0 6.74-2.74L21 16"/><path d="M16 16h5v5"/></svg>`;
  const copyIcon = `<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="9" y="9" width="13" height="13" rx="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>`;

  const kindLabel = (c) => {
    if (c.kind === "relay") return c.source === "dynamic" ? "Outbound relay · dynamic" : "Outbound relay";
    if (c.kind === "ssh") return "1-hop SSH";
    if (c.status === "gateway") return "Stateless gateway";
    return "Local host";
  };

  const statusMeta = (st) => {
    switch (st) {
      case "online": return { cls: "online", label: "Online" };
      case "gateway": return { cls: "gateway", label: "Gateway" };
      case "checking": return { cls: "checking", label: "Checking" };
      case "stale": return { cls: "warn", label: "Stale" };
      case "offline": return { cls: "offline", label: "Offline" };
      default: return { cls: "warn", label: st || "Unknown" };
    }
  };

  const cardsHTML = ordered.map((c) => {
    const st = statusMeta(c.status);
    const chk = m.connChecks?.[c.name];
    const metaParts = [];
    if (c.os) metaParts.push(c.os);
    if (c.mux && c.mux !== "none") metaParts.push(c.mux);
    if (c.ax_version) metaParts.push(c.ax_version);
    const counts = [];
    if (c.sessions > 0 || c.status !== "gateway") counts.push(`${c.sessions} session${c.sessions === 1 ? "" : "s"}`);
    if (c.live_sessions > 0) counts.push(`${c.live_sessions} live`);
    if (c.locations > 0) counts.push(`${c.locations} target${c.locations === 1 ? "" : "s"}`);
    if (counts.length) metaParts.push(counts.join(" · "));
    const age = c.kind === "relay" && c.connected_at
      ? `connected ${formatConnAge(c.connected_at)}`
      : (c.last_seen ? `seen ${formatConnAge(c.last_seen)}` : "");
    if (age) metaParts.push(age);

    const harnesses = Array.isArray(c.harnesses) && c.harnesses.length
      ? `<div class="conn-harnesses">${c.harnesses.map((h) => `<span class="conn-chip">${esc(h)}</span>`).join("")}</div>`
      : "";

    let checkResultHTML = "";
    if (chk?.loading) {
      checkResultHTML = `<div class="conn-probe c-dim ax-busy">Checking connectivity…</div>`;
    } else if (chk?.error) {
      checkResultHTML = `<div class="conn-probe err">${esc(chk.error)}</div>`;
    } else if (chk?.res) {
      const r = chk.res;
      if (r.online) {
        const parts = [];
        if (r.latency_ms > 0) parts.push(`${r.latency_ms}ms`);
        if (r.os) parts.push(r.os);
        if (Array.isArray(r.harnesses) && r.harnesses.length) parts.push(`${r.harnesses.length} harness${r.harnesses.length === 1 ? "" : "es"}`);
        if (r.home) parts.push(r.home);
        checkResultHTML = `<div class="conn-probe ok">Verified: ${esc(parts.join(" · ") || "reachable")}</div>`;
      } else {
        checkResultHTML = `<div class="conn-probe err">${esc(r.error || "Host unreachable")}</div>`;
      }
    }

    const canCheck = c.status !== "gateway";
    const titleName = c.name === "local" ? (c.status === "gateway" ? "this server" : "local") : c.name;
    return `<div class="conn-card${c.status === "offline" ? " is-offline" : ""}">
      <div class="conn-card-top">
        <div class="conn-card-id">
          <span class="conn-dot ${st.cls}" aria-hidden="true"></span>
          <span class="conn-name">${esc(titleName)}</span>
          <span class="conn-badge kind-${esc(c.kind)}">${esc(kindLabel(c))}</span>
        </div>
        <div class="conn-card-right">
          <span class="conn-status-lbl ${st.cls}">${esc(st.label)}</span>
          ${canCheck ? `<button type="button" class="term-btn sm ghost conn-check-btn" data-check-host="${esc(c.name)}"${chk?.loading ? " disabled" : ""}>${chk?.loading ? "…" : "Check"}</button>` : ""}
        </div>
      </div>
      ${metaParts.length ? `<div class="conn-meta">${esc(metaParts.join(" · "))}</div>` : ""}
      ${harnesses}
      ${checkResultHTML}
    </div>`;
  }).join("");

  const origin = (typeof window !== "undefined" && window.location?.origin) ? window.location.origin : "https://your-ax-host";
  const connectCmd = `ax connect ${origin} --name <alias> --token-file ~/.config/ax/peer.token`;
  const configNote = m.relayEnabled
    ? `<div class="conn-hint-card">
        <div class="conn-hint-head">
          <span class="set-sec-title">Connect another machine</span>
          <button type="button" class="term-btn sm ghost" id="set-copy-connect" title="Copy ax connect command">${copyIcon}Copy</button>
        </div>
        <div class="conn-hint-sub">Connections are defined in <code>config.toml</code> (<code>[[host]]</code> for 1-hop SSH or <code>[[server.peer]]</code> for outbound relays). Run on any machine with <code>ax</code>:</div>
        <code class="conn-cmd" id="set-connect-cmd">${esc(connectCmd)}</code>
      </div>`
    : `<div class="conn-hint-card">
        <div class="conn-hint-head">
          <span class="set-sec-title">Configuring hosts</span>
        </div>
        <div class="conn-hint-sub">Configure 1-hop SSH peers with <code>[[host]]</code> or enable outbound <code>ax connect</code> peers with <code>[[server.peer]]</code> / <code>AX_PEER_TOKEN</code> in <code>config.toml</code>.</div>
      </div>`;

  const subtitle = remotes.length
    ? `${onlineRemotes} of ${remotes.length} remote host${remotes.length === 1 ? "" : "s"} online`
    : "Local workstation (no remote hosts configured)";

  return `<div class="set-pane-head">
    <div>
      <div class="set-pane-title">Connections</div>
      <div class="set-pane-sub">${esc(subtitle)}</div>
    </div>
    <button type="button" class="term-btn sm ghost" id="set-conn-refresh"${m.connLoading ? ' disabled aria-busy="true"' : ""}>${m.connLoading ? "Refreshing" : refreshIcon + "Refresh"}</button>
  </div>
  ${m.connError ? `<div class="conn-probe err">${esc(m.connError)}</div>` : ""}
  <div class="conn-list">${cardsHTML || '<div class="c-dim">No connections reported.</div>'}</div>
  ${isMobile() ? `<details class="conn-setup"><summary>Host setup</summary>${configNote}</details>` : configNote}`;
}

export function renderSettingsModal() {
  const m = S.modal;
  if (!m || m.type !== "settings") return;
  const wt = S.webTheme || S.snap?.web_theme || {};
  const profiles = Array.isArray(wt.profiles) ? wt.profiles : [];
  const themesDir = wt.themes_dir ? tildeTail(wt.themes_dir, 0) : "~/.config/ax/themes";
  const ro = !!S.readOnly;
  const disAttr = ro ? " disabled" : "";
  const sysMode = systemAppearance();
  const activeProf = activeThemeProfile();
  const activeId = activeProf ? activeProf.id : S.themeId;

  const conns = Array.isArray(m.connections) ? m.connections : [];
  const remotes = conns.filter((c) => c.kind !== "local");
  const onlineRemotes = remotes.filter((c) => c.status === "online").length;
  const connBadge = remotes.length ? `${onlineRemotes}/${remotes.length}` : "";

  const icons = {
    general: `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="4" y1="7" x2="20" y2="7"/><circle cx="9" cy="7" r="2.2" fill="var(--bg)"/><line x1="4" y1="17" x2="20" y2="17"/><circle cx="15" cy="17" r="2.2" fill="var(--bg)"/></svg>`,
    connections: `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="3" y="4" width="18" height="6" rx="1.5"/><rect x="3" y="14" width="18" height="6" rx="1.5"/><circle cx="7" cy="7" r="0.8" fill="currentColor"/><circle cx="7" cy="17" r="0.8" fill="currentColor"/></svg>`,
    appearance: `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 3a9 9 0 0 0 0 18z" fill="currentColor"/></svg>`,
    about: `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="9"/><line x1="12" y1="11" x2="12" y2="16"/><circle cx="12" cy="8" r="0.8" fill="currentColor"/></svg>`,
    chev: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M6 3.5L10.5 8 6 12.5"/></svg>`,
  };

  const mob = isMobile();
  const navItems = [
    { id: "general", label: "General", icon: icons.general },
    { id: "connections", label: "Connections", icon: icons.connections, badge: connBadge },
    { id: "appearance", label: "Appearance", icon: icons.appearance },
    { id: "about", label: "About", icon: icons.about },
  ];
  const navHTML = `<nav class="set-nav" role="tablist" aria-label="Settings sections">
    ${navItems.map((it) => `<button type="button" class="set-nav-item${m.tab === it.id ? " active" : ""}" role="tab" aria-selected="${m.tab === it.id ? "true" : "false"}" data-set-tab="${it.id}">
      <span class="set-nav-ic">${it.icon}</span>
      <span class="set-nav-lbl">${it.label}</span>
      ${it.badge ? `<span class="set-nav-badge">${esc(it.badge)}</span>` : ""}
    </button>`).join("")}
  </nav>`;

  let paneHTML = "";
  if (m.tab === "general") {
    const connSummaryParts = [];
    if (remotes.length) {
      connSummaryParts.push(`${onlineRemotes} of ${remotes.length} online`);
      for (const c of remotes) {
        if (c.status !== "online") connSummaryParts.push(`${c.name} ${c.status || "unknown"}`);
      }
    } else {
      connSummaryParts.push("Local host only");
    }
    const themeSummary = S.themeRandom
      ? `Random (${activeProf?.name || activeId || "default"})`
      : (S.themeAuto ? `System (${sysMode} · ${activeProf?.name || activeId})` : (activeProf?.name || activeId || "Default"));
    const dotCls = remotes.length === 0 ? "online" : (onlineRemotes === remotes.length ? "online" : (onlineRemotes > 0 ? "warn" : "offline"));

    const layoutSec = mob ? "" : `<div class="set-section">
      <div class="set-row-card">
        <div class="set-toggle-text">
          <span class="set-toggle-title">Picker layout</span>
          <span class="set-toggle-sub">Arrange Locations and Sessions stacked or side-by-side</span>
        </div>
        <div class="seg-group">
          <button type="button" class="seg-btn${S.layout !== "side-by-side" ? " active" : ""}" id="set-layout-stacked"${disAttr}>Stacked</button>
          <button type="button" class="seg-btn${S.layout === "side-by-side" ? " active" : ""}" id="set-layout-side"${disAttr}>Side-by-side</button>
        </div>
      </div>
    </div>`;
    const colsRow = mob ? "" : `<button type="button" class="set-link-row" id="set-open-cols">
          <span class="set-toggle-text">
            <span class="set-toggle-title">Table columns</span>
            <span class="set-toggle-sub">Choose visible columns and order in Sessions</span>
          </span>
          <span class="set-link-right"><kbd class="kbd">\\</kbd>${icons.chev}</span>
        </button>`;
    const authAction = S.canLogout
      ? `<button type="button" class="term-btn sm ghost ghost-danger" id="set-logout-btn">Sign out</button>`
      : (S.authIdentity?.provider === "header" ? `<span class="c-dimmer" style="font-size:12px">Managed by proxy</span>` : "");
    const authSec = S.authRequired ? `<div class="set-section">
      <div class="set-sec-head"><span class="set-sec-title">Account</span></div>
      <div class="set-row-card">
        <div class="set-toggle-text">
          <span class="set-toggle-title">${esc(S.authIdentity?.subject || "Signed in")}</span>
          <span class="set-toggle-sub">${esc(S.authIdentity?.provider ? `Authenticated via ${S.authIdentity.provider}` : "Active session")}</span>
        </div>
        ${authAction}
      </div>
    </div>` : "";
    paneHTML = `${mob ? "" : `<div class="set-pane-head">
      <div>
        <div class="set-pane-title">General</div>
        <div class="set-pane-sub">Workspace layout, table views, and quick navigation</div>
      </div>
    </div>`}
    ${layoutSec}
    <div class="set-section">
      ${mob ? "" : `<div class="set-sec-head"><span class="set-sec-title">Workspace</span></div>`}
      <div class="set-link-list">
        <button type="button" class="set-link-row" id="set-jump-conns">
          <span class="set-toggle-text">
            <span class="set-toggle-title"><span class="conn-dot inline ${dotCls}" aria-hidden="true"></span>Connections</span>
            <span class="set-toggle-sub">${esc(connSummaryParts.join(" · "))}</span>
          </span>
          <span class="set-link-right">${icons.chev}</span>
        </button>
        <button type="button" class="set-link-row" id="set-jump-appearance">
          <span class="set-toggle-text">
            <span class="set-toggle-title">Appearance</span>
            <span class="set-toggle-sub">${esc(themeSummary)}</span>
          </span>
          <span class="set-link-right">${icons.chev}</span>
        </button>
        ${colsRow}
        <button type="button" class="set-link-row" id="set-open-help">
          <span class="set-toggle-text">
            <span class="set-toggle-title">Keyboard shortcuts</span>
            ${mob ? "" : `<span class="set-toggle-sub">Browse navigation, pane, and session bindings</span>`}
          </span>
          <span class="set-link-right">${mob ? "" : '<kbd class="kbd">?</kbd>'}${icons.chev}</span>
        </button>
        ${mob ? `<button type="button" class="set-link-row" data-set-tab="about">
          <span class="set-toggle-title">About AgentSwitch</span>
          <span class="set-link-right">${icons.chev}</span>
        </button>` : ""}
      </div>
    </div>
    ${authSec}`;
  } else if (m.tab === "connections") {
    paneHTML = renderSettingsConnectionsTab(m);
  } else if (m.tab === "appearance") {
    const moonIcon = `<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12.79A9 9 0 1 1 11.21 3 7 7 0 0 0 21 12.79z"/></svg>`;
    const sunIcon = `<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="4"/><path d="M12 2v2M12 20v2M4.93 4.93l1.41 1.41M17.66 17.66l1.41 1.41M2 12h2M20 12h2M6.34 17.66l-1.41 1.41M19.07 4.93l-1.41 1.41"/></svg>`;
    let themeControlHTML = "";
    if (S.themeRandom) {
      const rolled = activeProf;
      const rollMeta = rolled ? `${rolled.appearance === "light" ? "light" : "dark"} · predefined` : "";
      const rollIcon = `<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 12a9 9 0 0 0-9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/><path d="M3 12a9 9 0 0 0 9 9 9.75 9.75 0 0 0 6.74-2.74L21 16"/><path d="M16 16h5v5"/></svg>`;
      themeControlHTML = `<div class="theme-random-card">
        ${themeSwatchesHTML(rolled)}
        <span class="theme-card-text">
          <span class="theme-card-name">${esc(rolled?.name || rolled?.id || "Random")}</span>
          <span class="theme-card-meta">${esc(rollMeta)}</span>
        </span>
        <button type="button" class="term-btn sm ghost" id="set-theme-roll" title="Pick another predefined theme now">${rollIcon}Roll</button>
      </div>`;
    } else if (S.themeAuto) {
      const darkProf = profileForAppearance(S.themeDark, "dark", profiles);
      const lightProf = profileForAppearance(S.themeLight, "light", profiles);
      const darkOpts = themeOptionsFor(profiles, "dark", darkProf?.id);
      const lightOpts = themeOptionsFor(profiles, "light", lightProf?.id);
      const renderOpts = (list, selId) => list.map((p) => {
        const suffix = p.built_in ? "" : " (custom)";
        return `<option value="${esc(p.id)}"${p.id === selId ? " selected" : ""}>${esc((p.name || p.id) + suffix)}</option>`;
      }).join("");
      themeControlHTML = `<div class="theme-auto-rows">
        <div class="theme-auto-row${sysMode === "dark" ? " current" : ""}">
          <span class="theme-auto-label">${moonIcon}<span>Dark</span>${sysMode === "dark" ? '<span class="theme-auto-now">active</span>' : ""}</span>
          ${themeSwatchesHTML(darkProf)}
          <select class="theme-auto-select" id="set-theme-dark" aria-label="Dark appearance theme">${renderOpts(darkOpts, darkProf?.id)}</select>
        </div>
        <div class="theme-auto-row${sysMode === "light" ? " current" : ""}">
          <span class="theme-auto-label">${sunIcon}<span>Light</span>${sysMode === "light" ? '<span class="theme-auto-now">active</span>' : ""}</span>
          ${themeSwatchesHTML(lightProf)}
          <select class="theme-auto-select" id="set-theme-light" aria-label="Light appearance theme">${renderOpts(lightOpts, lightProf?.id)}</select>
        </div>
      </div>`;
    } else {
      const cards = profiles.map((p) => {
        const active = p.id === activeId;
        const meta = [p.appearance === "light" ? "light" : "dark", p.built_in ? "" : "custom"].filter(Boolean).join(" · ");
        return `<button type="button" class="theme-card${active ? " active" : ""}" data-theme-id="${esc(p.id)}" title="Use ${esc(p.name)} (${esc(p.id)})">
          ${themeSwatchesHTML(p)}
          <span class="theme-card-text">
            <span class="theme-card-name">${esc(p.name || p.id)}</span>
            <span class="theme-card-meta">${esc(meta)}</span>
          </span>
          <span class="theme-card-check">${active ? "✓" : ""}</span>
        </button>`;
      }).join("");
      themeControlHTML = `<div class="theme-grid">${cards || '<div class="c-dim">No theme profiles loaded.</div>'}</div>`;
    }
    const headRight = S.themeRandom
      ? (S.themeAuto ? `Random · ${sysMode}` : "Random on reload")
      : (S.themeAuto ? `System · ${sysMode}` : `${profiles.length} profiles`);
    const randomSub = S.themeAuto
      ? `Pick a random built-in ${sysMode} theme on each reload`
      : "Pick a random built-in theme on each reload";
    paneHTML = `<div class="set-pane-head">
      <div>
        <div class="set-pane-title">Appearance</div>
        <div class="set-pane-sub">${esc(headRight)}</div>
      </div>
    </div>
    <div class="set-section">
      <button type="button" class="set-toggle-row" id="set-theme-auto" role="switch" aria-checked="${S.themeAuto ? "true" : "false"}">
        <span class="set-toggle-text">
          <span class="set-toggle-title">Match system appearance</span>
          <span class="set-toggle-sub">Use separate Dark and Light profiles for your OS theme</span>
        </span>
        <span class="ns-switch${S.themeAuto ? " on" : ""}"><span class="ns-toggle-pill"></span></span>
      </button>
      <label class="set-check-row" for="set-theme-random">
        <input type="checkbox" class="set-checkbox" id="set-theme-random"${S.themeRandom ? " checked" : ""}>
        <span class="set-toggle-text">
          <span class="set-toggle-title">Random theme on reload</span>
          <span class="set-toggle-sub">${esc(randomSub)}</span>
        </span>
      </label>
      ${themeControlHTML}
      <div class="set-file-row">
        <span class="c-dimmer">Custom profiles:</span>
        <code class="set-file-path" title="Drop .toml theme files here to add or override profiles">${esc(themesDir)}/*.toml</code>
      </div>
    </div>`;
  } else {
    const modeLabel = (S.snap?.mux || "") === "none" ? "Stateless gateway" : `Local (${S.snap?.mux || "auto"})`;
    const caps = [
      modeLabel,
      ro ? "Read-only" : "Read-write",
      m.relayEnabled ? "Peer relay enabled" : "Peer relay off",
    ];
    paneHTML = `<div class="set-pane-head">
      <div>
        <div class="set-pane-title">About AgentSwitch</div>
        <div class="set-pane-sub">Layer-3 coding-agent orchestrator and web companion</div>
      </div>
    </div>
    <div class="set-about-card">
      <div class="set-about-brand">
        <span class="set-about-mark">ax</span>
        <div>
          <div class="set-toggle-title">AgentSwitch</div>
          <div class="set-toggle-sub mono">${esc(axVersion())}</div>
        </div>
      </div>
      <div class="set-about-caps">${caps.map((c) => `<span class="conn-chip">${esc(c)}</span>`).join("")}</div>
      <div class="set-about-row">
        <span class="set-about-meta">
          <a class="set-about-link" href="https://github.com/agentswitch-org/ax/blob/master/LICENSE" target="_blank" rel="noopener noreferrer">MIT License</a>
        </span>
        <span class="set-about-links">
          <a class="set-about-link" href="https://agentswitch.org" target="_blank" rel="noopener noreferrer"><svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="12" cy="12" r="10"/><path d="M2 12h20M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/></svg>agentswitch.org</a>
          <a class="set-about-link" href="https://github.com/agentswitch-org/ax" target="_blank" rel="noopener noreferrer"><svg width="12" height="12" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path d="M12 1.5a10.5 10.5 0 0 0-3.32 20.46c.53.1.72-.23.72-.5v-1.78c-2.92.64-3.54-1.4-3.54-1.4-.48-1.22-1.17-1.54-1.17-1.54-.95-.65.07-.64.07-.64 1.06.08 1.61 1.09 1.61 1.09.94 1.61 2.46 1.15 3.06.88.1-.68.37-1.15.67-1.41-2.33-.27-4.78-1.17-4.78-5.19 0-1.15.41-2.09 1.09-2.82-.11-.27-.47-1.34.1-2.79 0 0 .88-.28 2.89 1.08a10.05 10.05 0 0 1 5.26 0c2-1.36 2.89-1.08 2.89-1.08.57 1.45.21 2.52.1 2.79.68.73 1.09 1.67 1.09 2.82 0 4.03-2.46 4.92-4.8 5.18.38.33.71.97.71 1.96v2.9c0 .28.19.61.73.5A10.5 10.5 0 0 0 12 1.5z"/></svg>GitHub</a>
        </span>
      </div>
    </div>`;
  }

  const body = `<div class="set-shell">${mob ? "" : navHTML}<div class="set-pane">${paneHTML}</div></div>`;
  const actions = mob ? "" : `<button type="button" class="term-btn sm" id="set-close">Done</button>`;
  const nested = mob && m.tab !== "general";
  const title = nested ? navItems.find(it => it.id === m.tab).label : "Settings";
  const onBack = nested ? () => {
    const tab = m.tab;
    m.tab = "general";
    renderSettingsModal();
    const origin = tab === "about" ? document.querySelector('[data-set-tab="about"]') : $(tab === "connections" ? "set-jump-conns" : "set-jump-appearance");
    origin?.focus();
  } : null;
  showModal(title, "", body, "", 680, actions, { onBack, backLabel: "Settings" });

  const bd = $("modal-backdrop");
  bd.querySelectorAll("[data-set-tab]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const next = btn.dataset.setTab;
      if (!next || m.tab === next) return;
      m.tab = next;
      renderSettingsModal();
      if (next === "connections" && !m.connLoaded && !m.connLoading) {
        fetchSettingsConnections(m);
      }
    });
  });

  $("set-jump-conns")?.addEventListener("click", () => {
    m.tab = "connections";
    renderSettingsModal();
    if (!m.connLoaded && !m.connLoading) fetchSettingsConnections(m);
  });
  $("set-jump-appearance")?.addEventListener("click", () => {
    m.tab = "appearance";
    renderSettingsModal();
  });
  $("set-conn-refresh")?.addEventListener("click", () => fetchSettingsConnections(m));
  bd.querySelectorAll("[data-check-host]").forEach((btn) => {
    btn.addEventListener("click", () => probeSettingsConnection(m, btn.dataset.checkHost));
  });
  $("set-copy-connect")?.addEventListener("click", async () => {
    const cmd = $("set-connect-cmd")?.textContent || "";
    if (!cmd) return;
    try {
      await navigator.clipboard.writeText(cmd);
      flash("copied ax connect command");
    } catch {
      flash("select the command text to copy");
    }
  });

  $("set-theme-auto")?.addEventListener("click", () => {
    setThemeAutoMode(!S.themeAuto, {}, !S.readOnly);
    renderSettingsModal();
  });
  $("set-theme-random")?.addEventListener("change", (e) => {
    setThemeRandomMode(e.target.checked, !S.readOnly);
    renderSettingsModal();
  });
  $("set-theme-roll")?.addEventListener("click", () => {
    rollRandomTheme();
    renderSettingsModal();
  });
  $("set-theme-dark")?.addEventListener("change", (e) => {
    setThemeAutoMode(true, { darkId: e.target.value }, !S.readOnly);
    renderSettingsModal();
  });
  $("set-theme-light")?.addEventListener("change", (e) => {
    setThemeAutoMode(true, { lightId: e.target.value }, !S.readOnly);
    renderSettingsModal();
  });
  bd.querySelectorAll("[data-theme-id]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const id = btn.dataset.themeId;
      selectThemeProfile(id, !S.readOnly);
      renderSettingsModal();
    });
  });
  $("set-layout-stacked")?.addEventListener("click", () => {
    if (S.layout === "stacked") return;
    S.layout = "stacked";
    saveLayoutPref();
    render();
    renderSettingsModal();
  });
  $("set-layout-side")?.addEventListener("click", () => {
    if (S.layout === "side-by-side") return;
    S.layout = "side-by-side";
    saveLayoutPref();
    render();
    renderSettingsModal();
  });
  $("set-open-cols")?.addEventListener("click", () => openColumnsModal({ onBack: () => openSettingsModal("general"), backLabel: "Settings" }));
  $("set-open-help")?.addEventListener("click", () => openHelpModal({ onBack: () => openSettingsModal("general"), backLabel: "Settings" }));
  $("set-logout-btn")?.addEventListener("click", async () => {
    try {
      const res = await api("/api/v1/auth/logout", { method: "POST", progress: "Signing out…", timeoutMs: 12000 });
      if (res && res.logout_url && isSafeAuthURL(res.logout_url)) {
        closeModal();
        if (S.es) { try { S.es.close(); } catch {} S.es = null; }
        location.assign(res.logout_url);
        return;
      }
      const h = await api("/api/v1/health", { progress: "Checking sign-out…", timeoutMs: 8000 });
      S.authMethods = h.auth_methods || S.authMethods;
      S.authRequired = !!h.auth_required;
      S.authIdentity = h.identity || null;
      S.canLogout = !!h.can_logout;
      if (h.authenticated) {
        renderSettingsModal();
        flash("Session is still authenticated by your proxy or client", true);
        return;
      }
      closeModal();
      if (S.es) { try { S.es.close(); } catch {} S.es = null; }
      showAuthGate(S.authMethods);
    } catch (err) {
      flash(err.message, true);
    }
  });
  $("set-close")?.addEventListener("click", closeModal);
}

export function openMediaLightbox(items, index = 0) {
  const list = Array.isArray(items) ? items.filter((it) => it && it.src) : [];
  if (!list.length) return;
  const idx = Math.max(0, Math.min(list.length - 1, index));
  S.modal = { type: "media", items: list, index: idx };
  renderMediaLightbox();
}

export function stepMediaLightbox(delta) {
  const m = S.modal;
  if (!m || m.type !== "media" || m.items.length <= 1) return;
  m.index = (m.index + delta + m.items.length) % m.items.length;
  renderMediaLightbox();
}

export function renderMediaLightbox() {
  const m = S.modal;
  if (!m || m.type !== "media") return;
  const item = m.items[m.index];
  if (!item) return;
  const multi = m.items.length > 1;
  const sub = multi ? `${m.index + 1} / ${m.items.length}` : (item.kind || "media");

  let stageHTML = "";
  if (item.kind === "video") {
    stageHTML = `<video class="lb-video" src="${esc(item.src)}" controls autoplay playsinline></video>`;
  } else if (item.kind === "audio") {
    stageHTML = `<audio class="lb-audio" src="${esc(item.src)}" controls autoplay></audio>`;
  } else if (item.kind === "pdf") {
    stageHTML = `<iframe class="lb-pdf" src="${esc(item.src)}" title="${esc(item.name || "PDF preview")}"></iframe>`;
  } else {
    stageHTML = `<img class="lb-img" src="${esc(item.src)}" alt="${esc(item.name || "Preview")}">`;
  }

  const photo = item.kind === "image";
  const preview = photo && item.thumbnail ? `<img class="lb-preview" src="${esc(item.thumbnail)}" alt="">` : "";
  const body = `<div class="lb-stage">${preview}${stageHTML}</div>
    <div id="lb-status" class="ax-busy" role="status"${photo ? "" : " hidden"}>Loading original…</div>
    ${item.path ? `<div class="lb-path-row"><code class="set-file-path">${esc(item.path)}</code></div>` : ""}`;

  const navBtns = multi
    ? `<button type="button" class="term-btn sm ghost" id="lb-prev" title="Previous (←)">‹ Prev</button><button type="button" class="term-btn sm ghost" id="lb-next" title="Next (→)">Next ›</button>`
    : "";
  const copyBtn = item.path
    ? `<button type="button" class="term-btn sm ghost" id="lb-copy" title="Copy file path">Copy path</button>`
    : "";
  // A standalone iOS window has no browser Back control. Never navigate it
  // to a raw file, including when a transfer fails or is still pending.
  const openBtn = !installedApp && !isMobile()
    ? `<a class="term-btn sm ghost" href="${esc(item.src)}" target="_blank" rel="noopener noreferrer">Open raw</a>` : "";
  const zoom = photo ? `<button type="button" class="term-btn sm ghost" id="lb-zoom" aria-pressed="false" disabled>Actual size</button>` : "";
  const actions = `${navBtns}${copyBtn}${openBtn}${zoom}<button type="button" class="term-btn sm ghost" id="lb-retry" hidden>Retry</button><button type="button" class="term-btn sm" id="lb-close">Done</button>`;

  const foot = multi
    ? `<span><kbd class="kbd">←</kbd> <kbd class="kbd">→</kbd> browse  <kbd class="kbd">esc</kbd> close</span>`
    : `<span><kbd class="kbd">esc</kbd> close</span>`;

  showModal(item.name || "Preview", sub, body, foot, 920, actions);

  const stage = $("modal-backdrop").querySelector(".lb-stage");
  const original = stage.querySelector(".lb-img");
  const status = $("lb-status");
  const retry = $("lb-retry");
  const zoomBtn = $("lb-zoom");
  const unavailable = () => {
    if (!stage.isConnected) return;
    status.hidden = false;
    status.className = "lb-error";
    status.textContent = "Original unavailable. Check the file and its folder permissions, or retry.";
    retry.hidden = false;
    if (original) original.hidden = true;
    if (zoomBtn) zoomBtn.disabled = true;
  };
  if (original) {
    const loaded = () => {
      if (!stage.isConnected) return;
      stage.querySelector(".lb-preview")?.remove();
      status.hidden = true;
      retry.hidden = true;
      zoomBtn.disabled = false;
    };
    original.addEventListener("load", loaded);
    original.addEventListener("error", unavailable);
    if (original.complete) (original.naturalWidth ? loaded : unavailable)();
    zoomBtn.addEventListener("click", () => {
      const full = stage.classList.toggle("lb-actual");
      zoomBtn.textContent = full ? "Fit" : "Actual size";
      zoomBtn.setAttribute("aria-pressed", String(full));
    });
  } else {
    stage.querySelector("video,audio")?.addEventListener("error", unavailable);
  }
  retry.addEventListener("click", renderMediaLightbox);
  $("lb-prev")?.addEventListener("click", () => stepMediaLightbox(-1));
  $("lb-next")?.addEventListener("click", () => stepMediaLightbox(1));
  $("lb-copy")?.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(item.path);
      flash(`copied ${item.path}`);
    } catch {
      flash("copy failed", true);
    }
  });
  $("lb-close")?.addEventListener("click", closeModal);
}

// --- Post-Resurrect Session Restore ---
export async function refreshRestorePlan(force = false, explicit = false) {
  if (S.readOnly) {
    S.restorePlan = null;
    return null;
  }
  const now = Date.now();
  if (!force && (S.restorePlanInFlight || now - S.restorePlanAt < 5000)) {
    return S.restorePlan;
  }
  const request = {};
  S.restorePlanInFlight = request;
  try {
    const plan = await api("/api/v1/restore/plan?subagents=1", { timeoutMs: 30000 });
    if (S.restorePlanInFlight !== request) return null;
    S.restorePlan = plan && Array.isArray(plan.restorable) ? plan : { restorable: [], skipped: [] };
    S.restorePlanAt = Date.now();
    renderSessionsToolbar();
    renderMobileFilterBar();
    renderNavbar();
    return S.restorePlan;
  } catch (err) {
    if (explicit) throw err;
    return S.restorePlan;
  } finally {
    if (S.restorePlanInFlight === request) S.restorePlanInFlight = false;
  }
}

let restoreModalOpening = false;
let restoreModalOpenSeq = 0;

export async function openRestoreModal() {
  if (S.readOnly) { flash("read-only mode", true); return; }
  if (S.modal?.type === "restore" || restoreModalOpening) return;
  restoreModalOpening = true;
  const seq = ++restoreModalOpenSeq;
  let plan = null;
  try {
    plan = await runAction("restore-plan", "Checking Sessions…", () => refreshRestorePlan(true, true));
  } catch (err) {
    flash(`Couldn’t check Sessions: ${err.message}`, true);
    return;
  } finally {
    if (restoreModalOpenSeq === seq) restoreModalOpening = false;
  }
  if (restoreModalOpenSeq !== seq || S.modal) return;
  const items = plan?.restorable || [];
  if (!items.length) {
    flash("no dead sessions to restore");
    return;
  }
  const restorable = items.map((e, idx) => ({
    ...e,
    _idx: idx,
    target: e.target ? { ...e.target } : null,
  }));
  S.modal = {
    type: "restore",
    busy: false,
    query: "",
    cursor: 0,
    selected: new Set(),
    plan: {
      mux: plan?.mux || "",
      restorable,
      skipped: (plan?.skipped || []).slice(),
    },
  };
  renderRestoreModal();
}

function restoreSlotName(e) {
  return e.action === "in_place" ? `pane ${e.pane_index}` : e.action === "split_target" ? "split" : "new target";
}

function restoreTargetText(e) {
  return e.target?.display_path || `${e.target?.session || ""} / ${e.target?.window || ""}`.trim();
}

export function restoreFilteredItems(m = S.modal) {
  if (!m || m.type !== "restore") return [];
  const items = m.plan?.restorable || [];
  const terms = String(m.query || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
  if (!terms.length) return items;
  return items.filter((e) => {
    const hay = [
      restoreTargetText(e),
      restoreSlotName(e),
      e.title || "",
      e.session_id || "",
      e.harness || "",
      e.dir || "",
      e.yolo ? "yolo" : "",
      e.subagent ? "subagent" : "",
      e.confidence || "",
    ].join(" ").toLowerCase();
    return terms.every((t) => hay.includes(t));
  });
}

export function moveRestoreCursor(delta, absolute = false, focusList = true) {
  const m = S.modal;
  if (!m || m.type !== "restore" || m.busy) return;
  if (focusList) {
    const listEl = $("rs-list");
    if (listEl && document.activeElement !== listEl) {
      listEl.focus?.({ preventScroll: true });
    }
  }
  const visible = restoreFilteredItems(m);
  if (!visible.length) return;
  const raw = absolute ? delta : (m.cursor || 0) + delta;
  m.cursor = Math.max(0, Math.min(visible.length - 1, raw));
  renderRestoreList(true);
}

export function toggleRestoreCursor() {
  const m = S.modal;
  if (!m || m.type !== "restore" || m.busy) return;
  const visible = restoreFilteredItems(m);
  const item = visible[m.cursor || 0];
  if (!item) return;
  if (m.selected.has(item._idx)) m.selected.delete(item._idx);
  else m.selected.add(item._idx);
  renderRestoreList(false);
}

function onlyRegularVisibleSelected(m, visible) {
  let regN = 0, regOn = 0, subOn = 0;
  for (const e of visible) {
    if (e.subagent) {
      if (m.selected.has(e._idx)) subOn++;
    } else {
      regN++;
      if (m.selected.has(e._idx)) regOn++;
    }
  }
  return regN > 0 && regOn === regN && subOn === 0;
}

export function toggleRestoreSessionsInModal() {
  const m = S.modal;
  if (!m || m.type !== "restore" || m.busy) return;
  const items = m.plan?.restorable || [];
  const visible = restoreFilteredItems(m);
  if (!visible.length) return;
  const hasSubPlan = items.some((e) => e.subagent);
  if (!hasSubPlan) {
    toggleAllRestoreInModal();
    return;
  }
  const hasReg = visible.some((e) => !e.subagent);
  if (!hasReg) {
    for (const e of visible) m.selected.delete(e._idx);
    renderRestoreList(false);
    return;
  }
  const clearAll = onlyRegularVisibleSelected(m, visible);
  for (const e of visible) {
    if (e.subagent) m.selected.delete(e._idx);
    else if (clearAll) m.selected.delete(e._idx);
    else m.selected.add(e._idx);
  }
  renderRestoreList(false);
}

export function toggleAllRestoreInModal() {
  const m = S.modal;
  if (!m || m.type !== "restore" || m.busy) return;
  const visible = restoreFilteredItems(m);
  if (!visible.length) return;
  const allOn = visible.every((e) => m.selected.has(e._idx));
  for (const e of visible) {
    if (allOn) m.selected.delete(e._idx);
    else m.selected.add(e._idx);
  }
  renderRestoreList(false);
}

export function clearRestoreSelectionInModal() {
  const m = S.modal;
  if (!m || m.type !== "restore" || m.busy) return;
  m.selected.clear();
  renderRestoreList(false);
}

export function focusRestoreFilter() {
  const inp = $("rs-filter");
  if (!inp || inp.disabled) return;
  inp.focus();
  inp.select?.();
}

export function renderRestoreList(scrollCursor = false) {
  const m = S.modal;
  if (!m || m.type !== "restore") return;
  const items = m.plan?.restorable || [];
  const visible = restoreFilteredItems(m);
  m.cursor = Math.max(0, Math.min(Math.max(0, visible.length - 1), m.cursor || 0));

  const selTotal = items.reduce((acc, e) => acc + (m.selected.has(e._idx) ? 1 : 0), 0);
  const subTotal = items.reduce((acc, e) => acc + (e.subagent ? 1 : 0), 0);
  const regTotal = items.length - subTotal;
  const visSel = visible.reduce((acc, e) => acc + (m.selected.has(e._idx) ? 1 : 0), 0);
  const hasFilter = !!String(m.query || "").trim();

  const headTitle = $("modal-backdrop")?.querySelector(".modal-head-title");
  if (headTitle) {
    headTitle.textContent = subTotal > 0
      ? `↺ Restore (${selTotal}/${items.length} selected · ${regTotal} sess, ${subTotal} sub)`
      : `↺ Restore dead sessions (${selTotal}/${items.length} selected)`;
  }

  const clrBtn = $("rs-filter-clr");
  if (clrBtn) clrBtn.hidden = !m.query;
  const filtIn = $("rs-filter");
  if (filtIn) {
    filtIn.disabled = !!m.busy;
    if (filtIn.value !== m.query) filtIn.value = m.query;
  }

  const sessBtn = $("rs-sel-sessions");
  const allSubBtn = $("rs-sel-all");
  const clearSelBtn = $("rs-sel-clear");
  const allVisSelected = visible.length > 0 && visSel === visible.length;
  const regVisSelected = onlyRegularVisibleSelected(m, visible);
  const hasVisReg = visible.some((e) => !e.subagent);
  if (sessBtn) {
    sessBtn.disabled = !!m.busy || visible.length === 0 || (subTotal > 0 && !hasVisReg);
    const active = subTotal > 0 ? (hasVisReg && regVisSelected) : allVisSelected;
    sessBtn.classList.toggle("is-active", active);
    sessBtn.setAttribute("aria-pressed", String(active));
    if (subTotal > 0) {
      sessBtn.textContent = hasFilter ? "Shown sessions" : "All sessions";
    } else {
      sessBtn.textContent = hasFilter ? (allVisSelected ? "Deselect shown" : "Select shown") : (allVisSelected ? "Deselect all" : "Select all");
    }
  }
  if (allSubBtn) {
    allSubBtn.hidden = subTotal === 0;
    allSubBtn.disabled = !!m.busy || visible.length === 0;
    allSubBtn.classList.toggle("is-active", allVisSelected);
    allSubBtn.setAttribute("aria-pressed", String(allVisSelected));
    allSubBtn.textContent = hasFilter ? "Shown + subagents" : "Sessions + subagents";
  }
  if (clearSelBtn) {
    clearSelBtn.hidden = selTotal === 0;
    clearSelBtn.disabled = !!m.busy;
  }

  const countEl = $("rs-count");
  if (countEl) {
    countEl.textContent = `${selTotal} of ${items.length} selected${hasFilter ? ` · ${visible.length} shown` : ""}`;
  }

  const listEl = $("rs-list");
  if (listEl) {
    const prevTop = listEl.scrollTop;
    if (!visible.length) {
      listEl.innerHTML = `<div class="restore-empty c-dim">No sessions match "${esc(m.query.trim())}"</div>`;
    } else {
      listEl.innerHTML = visible.map((e, vi) => {
        const target = restoreTargetText(e);
        const slot = restoreSlotName(e);
        const checked = m.selected.has(e._idx);
        const badges = [];
        if (e.harness) badges.push(`<span class="restore-badge ${harnessClass(e.harness)}">${esc(e.harness)}</span>`);
        if (e.yolo) badges.push(`<span class="restore-badge restore-yolo">YOLO</span>`);
        if (e.subagent) badges.push(`<span class="restore-badge restore-subagent">subagent</span>`);
        if (e.confidence === "inferred") badges.push(`<span class="restore-badge">inferred</span>`);
        const title = e.title || e.session_id;
        const tip = [target, title, e.dir || ""].filter(Boolean).join(" · ");
        return `<div class="restore-row${checked ? " is-selected" : " is-unchecked"}${vi === m.cursor ? " is-cursor" : ""}" role="option" aria-selected="${checked}" data-rs-idx="${e._idx}" data-rs-vis="${vi}" title="${esc(tip)}">
          <input type="checkbox" class="restore-cb" data-rs-cb="${e._idx}" ${checked ? "checked" : ""} ${m.busy ? "disabled" : ""} tabindex="-1" aria-label="Select ${esc(title)}">
          <div class="restore-row-main">
            <span class="restore-target">${esc(target)}</span>
            <span class="restore-slot">[${esc(slot)}]</span>
            <span class="c-dim">→</span>
            <span class="restore-title">${esc(title)}</span>
          </div>
          <div class="restore-row-meta">${badges.join("")}</div>
        </div>`;
      }).join("");
    }
    listEl.scrollTop = prevTop;
    if (scrollCursor) {
      const curRow = listEl.querySelector(".restore-row.is-cursor");
      curRow?.scrollIntoView?.({ block: "nearest" });
    }
  }

  const confirmBtn = $("rs-confirm");
  if (confirmBtn) {
    confirmBtn.disabled = !!m.busy || selTotal === 0;
    confirmBtn.classList.toggle("ax-busy", !!m.busy);
    const selNoun = selTotal === 1 ? "session" : "sessions";
    confirmBtn.textContent = m.busy ? "Restoring…" : (selTotal === 0 ? "Select sessions" : `Restore ${selTotal} ${selNoun}`);
  }
  const dismissBtn = $("rs-dismiss");
  if (dismissBtn) dismissBtn.disabled = !!m.busy;
  const cancelBtn = $("rs-cancel");
  if (cancelBtn) cancelBtn.disabled = !!m.busy;
}

export function renderRestoreModal() {
  const m = S.modal;
  if (!m || m.type !== "restore") return;
  const plan = m.plan || { restorable: [], skipped: [] };
  const items = plan.restorable || [];
  const skipped = plan.skipped || [];
  if (!items.length && !m.busy) {
    closeModal();
    return;
  }
  const subTotal = items.reduce((acc, e) => acc + (e.subagent ? 1 : 0), 0);
  const skipNote = skipped.length
    ? `<div class="c-dim restore-note">${skipped.length} skipped (pane busy, missing dir, or ambiguous)</div>`
    : "";
  const body = `<div class="restore-toolbar">
      <div class="restore-filter-wrap">
        <input id="rs-filter" class="term-input restore-filter-in" type="search" value="${esc(m.query || "")}" placeholder="Filter by title, target, harness, dir, subagent…" autocomplete="off" spellcheck="false" aria-label="Filter restorable sessions">
        <button type="button" class="restore-filter-clr" id="rs-filter-clr" aria-label="Clear filter" hidden>×</button>
      </div>
      <div class="restore-bulk-bar">
        <div class="restore-pick-group">
          <button type="button" class="restore-pick-btn" id="rs-sel-sessions" title="Toggle regular sessions (a)">${subTotal > 0 ? "All sessions" : "Select all"}</button>
          <button type="button" class="restore-pick-btn" id="rs-sel-all" title="Toggle all sessions including subagents (s)"${subTotal === 0 ? " hidden" : ""}>Sessions + subagents</button>
          <button type="button" class="restore-pick-btn ghost" id="rs-sel-clear" title="Clear selection (c)" hidden>Clear</button>
        </div>
        <span class="restore-count c-dim" id="rs-count"></span>
      </div>
    </div>
    <div class="restore-list" id="rs-list" role="listbox" aria-multiselectable="true" tabindex="-1"></div>
    ${skipNote}`;
  const actions = `
    <button type="button" class="term-btn ghost" id="rs-dismiss" title="Dismiss restore prompt (d)">${isMobile() ? "Dismiss" : "dismiss (d)"}</button>
    <button type="button" class="term-btn" id="rs-cancel" title="Cancel (Esc)">${isMobile() ? "Cancel" : "cancel (esc)"}</button>
    <button type="button" class="term-btn primary" id="rs-confirm" title="Restore selected (Enter / y)" disabled>Select sessions</button>`;
  const foot = subTotal > 0
    ? `<span><b class="c-bold">space</b> toggle  <b class="c-bold">a</b> sessions  <b class="c-bold">s</b> +subagents  <b class="c-bold">/</b> filter  <b class="c-bold">j/k</b> scroll  <b class="c-bold">enter</b> restore  <b class="c-bold">d</b> dismiss</span>`
    : `<span><b class="c-bold">space</b> toggle  <b class="c-bold">a</b> all/none  <b class="c-bold">/</b> filter  <b class="c-bold">j/k</b> scroll  <b class="c-bold">enter</b> restore  <b class="c-bold">d</b> dismiss</span>`;
  showModal(`↺ Restore dead sessions (0/${items.length} selected)`, plan.mux || "", body, foot, 720, actions);
  if (isMobile()) $("modal-backdrop")?.querySelector(".modal-box")?.classList.add("is-mob-sheet");

  $("rs-filter")?.addEventListener("input", (e) => {
    if (S.modal !== m || m.busy) return;
    m.query = e.target.value;
    m.cursor = 0;
    renderRestoreList(false);
  });
  $("rs-filter-clr")?.addEventListener("click", () => {
    if (S.modal !== m || m.busy) return;
    m.query = "";
    m.cursor = 0;
    renderRestoreList(false);
    $("rs-filter")?.focus();
  });
  $("rs-sel-sessions")?.addEventListener("click", () => {
    if (S.modal !== m || m.busy) return;
    toggleRestoreSessionsInModal();
    $("rs-list")?.focus?.({ preventScroll: true });
  });
  $("rs-sel-all")?.addEventListener("click", () => {
    if (S.modal !== m || m.busy) return;
    toggleAllRestoreInModal();
    $("rs-list")?.focus?.({ preventScroll: true });
  });
  $("rs-sel-clear")?.addEventListener("click", () => {
    if (S.modal !== m || m.busy) return;
    clearRestoreSelectionInModal();
    $("rs-list")?.focus?.({ preventScroll: true });
  });
  $("rs-list")?.addEventListener("click", (e) => {
    if (S.modal !== m || m.busy) return;
    const row = e.target.closest(".restore-row[data-rs-idx]");
    if (!row) return;
    if (e.target.closest(".restore-cb")) return;
    const idx = Number(row.dataset.rsIdx);
    m.cursor = Number(row.dataset.rsVis) || 0;
    if (m.selected.has(idx)) m.selected.delete(idx);
    else m.selected.add(idx);
    $("rs-list")?.focus?.({ preventScroll: true });
    renderRestoreList(false);
  });
  $("rs-list")?.addEventListener("change", (e) => {
    if (S.modal !== m || m.busy) return;
    const cb = e.target.closest(".restore-cb[data-rs-cb]");
    if (!cb) return;
    const idx = Number(cb.dataset.rsCb);
    const row = cb.closest(".restore-row[data-rs-vis]");
    if (row) m.cursor = Number(row.dataset.rsVis) || 0;
    if (cb.checked) m.selected.add(idx);
    else m.selected.delete(idx);
    $("rs-list")?.focus?.({ preventScroll: true });
    renderRestoreList(false);
  });
  $("rs-cancel")?.addEventListener("click", () => closeModal());
  $("rs-dismiss")?.addEventListener("click", () => dismissRestorePrompt());
  $("rs-confirm")?.addEventListener("click", () => executeRestoreFromModal());
  renderRestoreList(false);
  $("rs-list")?.focus?.({ preventScroll: true });
}

export async function executeRestoreFromModal() {
  if (S.readOnly) return;
  const m = S.modal;
  const planItems = m?.type === "restore" && Array.isArray(m.plan?.restorable)
    ? m.plan.restorable
    : [];
  const chosen = m?.selected instanceof Set
    ? planItems.filter((e) => m.selected.has(e._idx))
    : planItems.slice();
  if (!chosen.length) {
    flash("select at least one session to restore", true);
    return;
  }
  if (m?.type === "restore") {
    if (m.busy) return;
    m.busy = true;
    renderRestoreList(false);
  }
  const confirmed = chosen.map((e) => ({
    session_id: e.session_id,
    action: e.action || "",
    target: e.target ? {
      instance: e.target.instance || "",
      session_id: e.target.session_id || "",
      session: e.target.session || "",
      window_id: e.target.window_id || "",
      window: e.target.window || "",
    } : {},
    pane_id: e.pane_id || "",
    pane_index: e.pane_index || 0,
    yolo: !!e.yolo,
    subagent: !!e.subagent,
    prior_instance: e.prior_instance || "",
    remote_endpoint: e.remote_endpoint || "",
  }));
  try {
    const res = await runAction(JSON.stringify(["restore", confirmed]), "Restoring Sessions…", () =>
      api("/api/v1/restore", { method: "POST", timeoutMs: 90000, body: JSON.stringify({ include_subagents: true, confirmed }) }),
      () => S.modal === m && $("rs-confirm"));
    if (S.modal === m) closeModal();
    refreshSnapshot();
    const n = res?.restored || 0;
    const failed = res?.failed || 0;
    if (failed > 0) {
      flash(`restored ${n}, ${failed} failed`, true);
    } else if (n > 0) {
      flash(`↺ restored ${n} ${n === 1 ? "session" : "sessions"}`);
    } else {
      flash("nothing to restore");
    }
    await refreshRestorePlan(true);
  } catch (err) {
    if (S.modal === m && m?.type === "restore") {
      m.busy = false;
      renderRestoreList(false);
    }
    flash("restore failed: " + err.message, true);
  }
}

export async function dismissRestorePrompt() {
  if (S.readOnly) return;
  try {
    await api("/api/v1/restore/dismiss", { method: "POST", progress: "Dismissing restore prompt…" });
    S.restorePlan = { restorable: [], skipped: [] };
    S.restorePlanAt = Date.now();
    if (S.modal?.type === "restore") closeModal();
    renderSessionsToolbar();
    renderMobileFilterBar();
    renderNavbar();
    flash("dismissed restore prompt");
  } catch (err) {
    flash("dismiss failed: " + err.message, true);
  }
}

// Backup Explorer modal for `ax serve` Web Companion (strict offline ES module).
import { $, S, ax, esc, flash } from "./state.js";
import { showModal } from "./modals.js";

export function filterBackupSessions(items, query, harness) {
  const q = String(query || "").trim().toLowerCase();
  const h = String(harness || "").trim().toLowerCase();
  return (items || []).filter((raw) => {
    const s = raw.summary || raw;
    if (h && String(s.harness || "").toLowerCase() !== h) return false;
    if (!q) return true;
    const hay = [
      raw.hostname || "",
      raw.backup_name || "",
      s.session_id || "",
      s.harness || "",
      s.title || "",
      s.name || "",
      s.group || "",
      s.dir || "",
      s.model || "",
      ...(s.labels || []),
    ].join(" ").toLowerCase();
    return hay.includes(q);
  });
}

function fmtSize(n) {
  const v = Number(n || 0);
  if (v >= 1048576) return `${(v / 1048576).toFixed(1)} MiB`;
  if (v >= 1024) return `${(v / 1024).toFixed(1)} KiB`;
  return `${v} B`;
}

function fmtDate(iso) {
  if (!iso) return "";
  try {
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return iso;
    return d.toISOString().slice(0, 16).replace("T", " ") + "Z";
  } catch {
    return iso;
  }
}

export async function openBackupModal() {
  if (!S.snap?.backups_available || S.modal?.type === "backups") return;
  const m = S.modal = {
    type: "backups",
    view: "files", // "files" | "merged" | "archive" | "preview"
    locations: [],
    harnesses: [],
    from: "",
    backups: [],
    merged: [],
    activeArchive: null,
    manifest: null,
    previewRec: null,
    query: "",
    harnessFilter: "",
    selected: new Set(),
    conflict: "skip",
    toHarness: "",
    busy: true,
    status: "",
    error: "",
  };
  renderBackupModal();
  try {
    const data = await ax.backupLocations();
    if (S.modal !== m) return;
    m.locations = Array.isArray(data?.locations) ? data.locations : [];
    m.harnesses = Array.isArray(data?.harnesses) ? data.harnesses : [];
    m.busy = false;
    if (m.locations.length > 0) {
      m.from = m.locations[0].Name || m.locations[0].name || "";
      await loadBackupLocation(m);
    } else {
      renderBackupModal();
    }
  } catch (err) {
    if (S.modal !== m) return;
    m.busy = false;
    m.error = err.message || "Failed to load backup locations";
    renderBackupModal();
  }
}

function resetRestore(m) {
  m.selected.clear();
  m.conflict = "skip";
  m.toHarness = "";
  m.status = "";
  m.query = "";
  m.harnessFilter = "";
}

async function withBackupBusy(m, fallbackErr, work, status = null) {
  m.busy = true;
  m.error = "";
  if (status !== null) m.status = status;
  renderBackupModal();
  try {
    await work();
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || fallbackErr;
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

async function loadBackupLocation(m) {
  const from = m.from;
  if (!from) {
    m.error = "Configure a [[backup]] location on this AgentSwitch host first.";
    renderBackupModal();
    return;
  }
  resetRestore(m);
  m.backups = [];
  m.merged = [];
  await withBackupBusy(m, "Failed to list backups", async () => {
    const isMerged = m.view === "merged";
    const data = await ax.backups(from, isMerged);
    if (S.modal !== m) return;
    if (isMerged) m.merged = Array.isArray(data?.sessions) ? data.sessions : [];
    else m.backups = Array.isArray(data?.backups) ? data.backups : [];
  });
}

async function openArchiveInModal(m, archiveName) {
  const from = m.from;
  resetRestore(m);
  m.activeArchive = archiveName;
  await withBackupBusy(m, "Failed to inspect archive", async () => {
    const data = await ax.inspectBackup(from, archiveName);
    if (S.modal !== m) return;
    m.manifest = data?.manifest || null;
    m.view = "archive";
  });
}

async function openPreviewInModal(m, archiveName, sessionID) {
  const from = m.from;
  m.prevView = m.view;
  await withBackupBusy(m, "Failed to load session preview", async () => {
    const data = await ax.inspectBackup(from, archiveName, sessionID);
    if (S.modal !== m) return;
    m.previewRec = data?.session || null;
    m.previewHasNative = !!data?.has_native;
    m.view = "preview";
  });
}

async function runBackupCreate(m, changedOnly) {
  const target = m.from;
  if (!target) { m.error = "Specify a backup location first."; renderBackupModal(); return; }
  await withBackupBusy(m, "Backup creation failed", async () => {
    const res = await ax.createBackup({ target, changed_only: !!changedOnly });
    if (S.modal !== m) return;
    await loadBackupLocation(m);
    if (S.modal !== m) return;
    m.status = `${res.partial ? "Partial backup" : "Created"} ${res.filename} (${res.session_count} sessions, ${fmtSize(res.bytes)})`;
    m.error = [m.error, ...(res.warnings || [])].filter(Boolean).join("; ");
    if (!m.error && !res.partial) flash(m.status);
  }, "Creating backup…");
}

async function runBackupVerify(m, archiveName) {
  const from = m.from;
  await withBackupBusy(m, "Verify failed", async () => {
    const res = await ax.verifyBackup({ from, archive: archiveName });
    if (S.modal !== m) return;
    const v = res?.verify || {};
    if (v.ok) m.status = `Verify OK: ${archiveName} (${v.verified}/${v.session_count} sessions verified)`;
    else m.error = `Verify FAILED: ${(v.errors || []).join("; ")}`;
  }, `Verifying ${archiveName}…`);
}

function restoreDetails(res) {
  return (res.items || []).flatMap((item) => {
    if (item.error) return [item.error];
    return Object.entries(item.losses || {}).map(([kind, count]) => `${kind}: ${count}`);
  });
}

async function executeBackupRestore(m, requests, { dryRun, status }) {
  const from = m.from;
  await withBackupBusy(m, "Restore failed", async () => {
    const totals = { restored: 0, forked: 0, overwritten: 0, skipped: 0, errors: 0 };
    const details = [];
    for (const req of requests) {
      const res = await ax.restoreBackup({ from, ...req, dry_run: !!dryRun });
      for (const k of Object.keys(totals)) totals[k] += res[k] || 0;
      details.push(...restoreDetails(res));
    }
    if (S.modal !== m) return;
    const tag = dryRun ? "Dry-run" : "Restore";
    m.status = `${tag}: restored=${totals.restored} forked=${totals.forked} overwritten=${totals.overwritten} skipped=${totals.skipped} errors=${totals.errors}`;
    m.error = details.join("; ");
    if (!dryRun && !m.error && totals.errors === 0) flash(m.status);
  }, status);
}

async function runBackupRestore(m, { archive, all, sessions, dryRun }) {
  if (m.busy || S.modal !== m) return;
  const scoped = m.view === "archive" && m.activeArchive === archive;
  const harness = scoped ? m.toHarness : "";
  const conflict = scoped ? m.conflict : "skip";
  if (all && !window.confirm(`Restore all Sessions in ${archive} from ${m.from}?\nDestination: ${harness || "original harness"}, original directories on this AgentSwitch host.\nConflicts: ${conflict}.`)) return;
  await executeBackupRestore(m, [{
    archive,
    all: !!all,
    sessions: sessions || [],
    to_harness: harness,
    on_conflict: conflict,
  }], { dryRun, status: dryRun ? "Computing restore dry-run…" : "Restoring sessions…" });
}

async function runMergedRestore(m, dryRun) {
  if (m.busy || S.modal !== m) return;
  const byArch = new Map();
  for (const row of m.merged) {
    const key = `${row.backup_name}/${row.summary.session_id}`;
    if (m.selected.has(key)) {
      if (!byArch.has(row.backup_name)) byArch.set(row.backup_name, []);
      byArch.get(row.backup_name).push(row.summary.session_id);
    }
  }
  if (byArch.size === 0) {
    m.error = "Select at least one session to restore.";
    renderBackupModal();
    return;
  }
  const requests = [...byArch.entries()].map(([archive, sessions]) => ({
    archive,
    sessions,
    to_harness: (m.toHarness || "").trim(),
    on_conflict: m.conflict || "skip",
  }));
  await executeBackupRestore(m, requests, {
    dryRun,
    status: dryRun ? "Computing dry-run…" : "Restoring selected sessions…",
  });
}

function selectOptions(values, selected, emptyLabel = "") {
  const lead = emptyLabel ? `<option value="">${esc(emptyLabel)}</option>` : "";
  return lead + values.map((v) => `<option value="${esc(v)}"${v === selected ? " selected" : ""}>${esc(v)}</option>`).join("");
}

function renderBackupSessionList(m, { items, subbar = "", placeholder, emptyText, harnessFilterOptions, harnessOptions, rowSpec }) {
  const filtered = filterBackupSessions(items, m.query, m.harnessFilter);
  const rows = filtered.map((item) => {
    const { key, title, ariaLabel, sub, previewAttr } = rowSpec(item);
    const checked = m.selected.has(key) ? " checked" : "";
    return `<div class="bak-row">
      <label class="bak-check"><input type="checkbox" aria-label="${esc(ariaLabel)}" data-bak-sel="${esc(key)}"${checked}></label>
      <div class="bak-row-main">
        <div class="bak-row-title">${esc(title)}</div>
        <div class="bak-row-sub mono c-dim">${sub}</div>
      </div>
      <button type="button" class="term-btn sm" ${previewAttr}="${esc(key)}">Preview</button>
    </div>`;
  }).join("");
  return `
    ${typeof subbar === "function" ? subbar(filtered.length) : subbar}
    <div class="bak-filters">
      <input id="bak-query" type="text" placeholder="${esc(placeholder)}" value="${esc(m.query)}">
      <select id="bak-harness-filter" aria-label="Filter by harness">${harnessFilterOptions}</select>
      <button type="button" class="term-btn sm" id="bak-sel-all">All</button>
      <button type="button" class="term-btn sm" id="bak-sel-none">None</button>
    </div>
    <div class="bak-list">${rows || `<div class="c-dim">${esc(emptyText)}</div>`}</div>
    ${restoreControlsHTML(m, harnessOptions, m.selected.size)}
  `;
}

export function renderBackupModal() {
  const m = S.modal;
  if (!m || m.type !== "backups") return;

  const locNames = m.locations.map((l) => l.Name || l.name || "");
  const locOptions = selectOptions(locNames, m.from);
  const harnessOptions = selectOptions(m.harnesses, m.toHarness, "Original harness");
  const harnessFilterOptions = selectOptions(m.harnesses, m.harnessFilter, "All harnesses");

  let bodyHTML = "";
  if (m.view === "preview" && m.previewRec) {
    const rec = m.previewRec;
    const msgs = (rec.messages || []).map((msg) => {
      const txt = (msg.parts || []).map((p) => {
        if (p.kind === "text") return p.text || "";
        if (p.kind === "call") return `[tool: ${p.name || "call"}]`;
        if (p.kind === "image") return `[image: ${p.mime || "image"}]`;
        return "";
      }).join("\n");
      return `<div class="bak-turn"><div class="bak-turn-hdr"><span class="mono">${esc(msg.role)}</span>${msg.model ? ` <span class="c-dim">${esc(msg.model)}</span>` : ""}</div><pre class="bak-turn-body">${esc(txt)}</pre></div>`;
    }).join("");
    bodyHTML = `
      <div class="bak-subbar">
        <button type="button" class="term-btn sm" id="bak-back">← Back</button>
        <span class="mono">${esc(rec.origin?.session_id || "")} · ${esc(rec.origin?.harness || "")} · ${esc(rec.origin?.hostname || "")} · ${m.previewHasNative ? "native+canonical" : "canonical"}</span>
      </div>
      <div class="bak-meta c-dim mono">${esc(rec.origin?.dir || "")}</div>
      <div class="bak-preview-list">${msgs || '<div class="c-dim">No canonical messages in this session.</div>'}</div>
    `;
  } else if (m.view === "archive" && m.manifest) {
    bodyHTML = renderBackupSessionList(m, {
      items: m.manifest.sessions,
      placeholder: "Filter sessions (title, dir, label, id)…",
      emptyText: "No matching sessions.",
      harnessFilterOptions,
      harnessOptions,
      subbar: (shown) => `
        <div class="bak-subbar">
          <button type="button" class="term-btn sm" id="bak-back">← Backups</button>
          <span class="mono">${esc(m.activeArchive)} · ${esc(m.manifest.hostname || "")} · ${shown}/${m.manifest.sessions.length} sessions</span>
          ${m.manifest.omissions?.length ? `<div class="bak-banner is-err">Partial backup: ${esc(m.manifest.omissions.join("; "))}</div>` : ""}
          ${!S.readOnly ? `<button type="button" class="term-btn sm" id="bak-restore-all">Restore Full</button>` : ""}
        </div>`,
      rowSpec: (s) => {
        const title = s.name || s.title || s.session_id;
        return {
          key: s.session_id,
          title,
          ariaLabel: `Select ${title}`,
          sub: `${esc(s.harness)} · ${s.message_count} msgs · ${s.has_native ? "native" : "canon"} · ${esc(s.dir || "")}`,
          previewAttr: "data-bak-preview",
        };
      },
    });
  } else if (m.view === "merged") {
    bodyHTML = renderBackupSessionList(m, {
      items: m.merged,
      placeholder: "Filter across all backups…",
      emptyText: "No backed-up sessions discovered.",
      harnessFilterOptions,
      harnessOptions,
      rowSpec: (r) => {
        const s = r.summary || {};
        const title = s.name || s.title || s.session_id;
        return {
          key: `${r.backup_name}/${s.session_id}`,
          title,
          ariaLabel: `Select ${title} from ${r.backup_name}`,
          sub: `${esc(r.hostname || "")} · ${esc(s.harness)} · ${fmtDate(r.backup_time)} · ${esc(s.dir || "")}`,
          previewAttr: "data-bak-mpreview",
        };
      },
    });
  } else {
    const rows = (m.backups || []).map((b) => {
      const mf = b.manifest;
      const obj = b.object || {};
      const meta = mf
        ? `${fmtDate(mf.created_at)} · ${esc(mf.hostname || mf.node_id)} · ${esc(mf.kind)} · ${mf.session_count} sessions · ${fmtSize(obj.size)}`
        : `${fmtDate(obj.mod_time)} · ${fmtSize(obj.size)}${b.error ? " · error: " + esc(b.error) : ""}`;
      return `<div class="bak-row">
        <div class="bak-row-main">
          <div class="bak-row-title mono">${esc(obj.name || "")}</div>
          <div class="bak-row-sub mono c-dim">${meta}</div>
          ${mf?.omissions?.length ? `<div class="bak-banner is-err">Partial: ${mf.omissions.length} omitted</div>` : ""}
        </div>
        <div class="bak-row-acts">
          <button type="button" class="term-btn sm" data-bak-open="${esc(obj.name || "")}">Explore</button>
          <button type="button" class="term-btn sm" data-bak-verify="${esc(obj.name || "")}">Verify</button>
          ${!S.readOnly ? `<button type="button" class="term-btn sm" data-bak-full="${esc(obj.name || "")}">Restore Full</button>` : ""}
        </div>
      </div>`;
    }).join("");
    bodyHTML = `<div class="bak-list">${rows || '<div class="c-dim">No .axbak backups found at this location.</div>'}</div>`;
  }

  const topTabs = m.view === "files" || m.view === "merged" ? `
    <div class="bak-toolbar">
      <div class="bak-loc-row">
        ${m.locations.length > 0 ? `<select id="bak-loc-select" aria-label="Configured backup location">${locOptions}</select>` : ""}
        <button type="button" class="term-btn sm" id="bak-load-btn"${m.busy ? " disabled" : ""}>Load</button>
      </div>
      <div class="bak-mode-row">
        <button type="button" class="term-btn sm${m.view === "files" ? " active" : ""}" id="bak-tab-files">Backup Files</button>
        <button type="button" class="term-btn sm${m.view === "merged" ? " active" : ""}" id="bak-tab-merged">All Sessions (Merged)</button>
        ${!S.readOnly ? `<button type="button" class="term-btn sm" id="bak-create-btn"${m.busy ? " disabled" : ""}>Backup Now</button>` : ""}
        ${!S.readOnly ? `<button type="button" class="term-btn sm" id="bak-changed-btn"${m.busy ? " disabled" : ""}>Backup Changed</button>` : ""}
      </div>
    </div>` : "";

  const modalBody = `
    <fieldset class="bak-modal"${m.busy ? " disabled" : ""}>
      ${topTabs}
      ${m.error ? `<div class="bak-banner is-err">${esc(m.error)}</div>` : ""}
      ${m.status ? `<div class="bak-banner">${esc(m.status)}</div>` : ""}
      ${m.busy ? `<div class="bak-banner c-dim">Loading…</div>` : ""}
      ${bodyHTML}
    </fieldset>
  `;
  const sub = m.from || "Configure [[backup]] on this AgentSwitch host";
  const foot = '<span><kbd class="kbd">esc</kbd> close</span><span class="c-dim">Configured locations</span>';
  showModal("Session Backups", sub, modalBody, foot, 840, "", { hideVersion: true });

  const bd = $("modal-backdrop");
  if (m.busy) return;
  const restoreSel = (dryRun) => {
    if (m.view === "merged") runMergedRestore(m, dryRun);
    else runBackupRestore(m, { archive: m.activeArchive, sessions: [...m.selected], dryRun });
  };
  const directHandlers = [
    ["bak-loc-select", "change", (e) => { m.from = e.target.value; loadBackupLocation(m); }],
    ["bak-load-btn", "click", () => loadBackupLocation(m)],
    ["bak-tab-files", "click", () => { m.view = "files"; loadBackupLocation(m); }],
    ["bak-tab-merged", "click", () => { m.view = "merged"; loadBackupLocation(m); }],
    ["bak-create-btn", "click", () => runBackupCreate(m, false)],
    ["bak-changed-btn", "click", () => runBackupCreate(m, true)],
    ["bak-back", "click", () => {
      if (m.view === "preview") {
        m.view = m.prevView || "archive";
      } else {
        resetRestore(m);
        m.activeArchive = null;
        m.manifest = null;
        m.view = "files";
      }
      m.error = "";
      renderBackupModal();
    }],
    ["bak-query", "input", (e) => {
      m.query = e.target.value;
      const pos = e.target.selectionStart;
      renderBackupModal();
      const inp = $("bak-query");
      if (inp) { inp.focus(); inp.setSelectionRange(pos, pos); }
    }],
    ["bak-harness-filter", "change", (e) => { m.harnessFilter = e.target.value; renderBackupModal(); }],
    ["bak-sel-all", "click", () => {
      const items = filterBackupSessions(m.view === "merged" ? m.merged : (m.manifest?.sessions || []), m.query, m.harnessFilter);
      for (const it of items) {
        m.selected.add(m.view === "merged" ? `${it.backup_name}/${it.summary.session_id}` : it.session_id);
      }
      renderBackupModal();
    }],
    ["bak-sel-none", "click", () => { m.selected.clear(); renderBackupModal(); }],
    ["bak-conflict", "change", (e) => { m.conflict = e.target.value; }],
    ["bak-to-harness", "change", (e) => { m.toHarness = e.target.value; }],
    ["bak-restore-all", "click", () => runBackupRestore(m, { archive: m.activeArchive, all: true, dryRun: false })],
    ["bak-restore-sel", "click", () => restoreSel(false)],
    ["bak-restore-dry", "click", () => restoreSel(true)],
  ];
  for (const [id, ev, fn] of directHandlers) $(id)?.addEventListener(ev, fn);

  const rowHandlers = [
    ["[data-bak-open]", "click", (el) => openArchiveInModal(m, el.dataset.bakOpen)],
    ["[data-bak-verify]", "click", (el) => runBackupVerify(m, el.dataset.bakVerify)],
    ["[data-bak-full]", "click", (el) => runBackupRestore(m, { archive: el.dataset.bakFull, all: true, dryRun: false })],
    ["[data-bak-preview]", "click", (el) => openPreviewInModal(m, m.activeArchive, el.dataset.bakPreview)],
    ["[data-bak-mpreview]", "click", (el) => {
      const raw = el.dataset.bakMpreview || "";
      const idx = raw.lastIndexOf("/");
      if (idx > 0) openPreviewInModal(m, raw.slice(0, idx), raw.slice(idx + 1));
    }],
    ["[data-bak-sel]", "change", (el) => {
      const key = el.dataset.bakSel;
      if (el.checked) m.selected.add(key);
      else m.selected.delete(key);
      renderBackupModal();
    }],
  ];
  for (const [sel, ev, fn] of rowHandlers) {
    bd?.querySelectorAll(sel).forEach((el) => el.addEventListener(ev, () => fn(el)));
  }
}

function restoreControlsHTML(m, harnessOptions, selCount) {
  if (S.readOnly) return "";
  return `
    <div class="bak-restore-bar">
      <label class="bak-opt">Conflict
        <select id="bak-conflict">
          <option value="skip"${m.conflict === "skip" ? " selected" : ""}>Skip existing</option>
          <option value="fork"${m.conflict === "fork" ? " selected" : ""}>Fork new ID</option>
          <option value="overwrite"${m.conflict === "overwrite" ? " selected" : ""}>Overwrite</option>
        </select>
      </label>
      <label class="bak-opt">Harness
        <select id="bak-to-harness">${harnessOptions}</select>
      </label>
      <span class="c-dim">Original directories on this AgentSwitch host</span>
      <div class="bak-restore-acts">
        <button type="button" class="term-btn sm" id="bak-restore-dry"${selCount === 0 || m.busy ? " disabled" : ""}>Dry Run (${selCount})</button>
        <button type="button" class="term-btn sm primary" id="bak-restore-sel"${selCount === 0 || m.busy ? " disabled" : ""}>Restore Selected (${selCount})</button>
      </div>
    </div>
  `;
}

// Backup Explorer modal for `ax serve` Web Companion (strict offline ES module).
import { $, S, api, esc, flash } from "./state.js";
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
    const data = await api("/api/v1/backups/locations", { timeoutMs: 8000 });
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

async function loadBackupLocation(m) {
  const from = m.from;
  if (!from) {
    m.error = "Configure a [[backup]] location on this AX host first.";
    renderBackupModal();
    return;
  }
  m.busy = true;
  m.error = "";
  resetRestore(m);
  m.backups = [];
  m.merged = [];
  renderBackupModal();
  try {
    const isMerged = m.view === "merged";
    const qs = new URLSearchParams({ from, merged: isMerged ? "1" : "0" });
    const data = await api(`/api/v1/backups?${qs}`, { timeoutMs: 20000 });
    if (S.modal !== m) return;
    if (isMerged) {
      m.merged = Array.isArray(data?.sessions) ? data.sessions : [];
    } else {
      m.backups = Array.isArray(data?.backups) ? data.backups : [];
    }
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Failed to list backups";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

async function openArchiveInModal(m, archiveName) {
  const from = m.from;
  m.busy = true;
  m.error = "";
  resetRestore(m);
  m.activeArchive = archiveName;
  renderBackupModal();
  try {
    const qs = new URLSearchParams({ from, archive: archiveName });
    const data = await api(`/api/v1/backups/inspect?${qs}`, { timeoutMs: 20000 });
    if (S.modal !== m) return;
    m.manifest = data?.manifest || null;
    m.view = "archive";
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Failed to inspect archive";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

async function openPreviewInModal(m, archiveName, sessionID) {
  const from = m.from;
  m.busy = true;
  m.error = "";
  m.prevView = m.view;
  renderBackupModal();
  try {
    const qs = new URLSearchParams({ from, archive: archiveName, session: sessionID });
    const data = await api(`/api/v1/backups/inspect?${qs}`, { timeoutMs: 20000 });
    if (S.modal !== m) return;
    m.previewRec = data?.session || null;
    m.previewHasNative = !!data?.has_native;
    m.view = "preview";
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Failed to load session preview";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

async function runBackupCreate(m, changedOnly) {
  const target = m.from;
  if (!target) { m.error = "Specify a backup location first."; renderBackupModal(); return; }
  m.busy = true;
  m.error = "";
  m.status = "Creating backup…";
  renderBackupModal();
  try {
    const res = await api("/api/v1/backups/create", {
      method: "POST",
      body: JSON.stringify({ target, changed_only: !!changedOnly }),
      timeoutMs: 60000,
    });
    if (S.modal !== m) return;
    await loadBackupLocation(m);
    if (S.modal !== m) return;
    m.status = `${res.partial ? "Partial backup" : "Created"} ${res.filename} (${res.session_count} sessions, ${fmtSize(res.bytes)})`;
    m.error = [m.error, ...(res.warnings || [])].filter(Boolean).join("; ");
    if (!m.error && !res.partial) flash(m.status);
    renderBackupModal();
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Backup creation failed";
    m.busy = false;
    renderBackupModal();
  }
}

async function runBackupVerify(m, archiveName) {
  const from = m.from;
  m.busy = true;
  m.error = "";
  m.status = `Verifying ${archiveName}…`;
  renderBackupModal();
  try {
    const res = await api("/api/v1/backups/verify", {
      method: "POST",
      body: JSON.stringify({ from, archive: archiveName }),
      timeoutMs: 30000,
    });
    if (S.modal !== m) return;
    const v = res?.verify || {};
    if (v.ok) {
      m.status = `Verify OK: ${archiveName} (${v.verified}/${v.session_count} sessions verified)`;
    } else {
      m.error = `Verify FAILED: ${(v.errors || []).join("; ")}`;
    }
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Verify failed";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

function restoreDetails(res) {
  return (res.items || []).flatMap((item) => {
    if (item.error) return [item.error];
    return Object.entries(item.losses || {}).map(([kind, count]) => `${kind}: ${count}`);
  });
}

async function runBackupRestore(m, { archive, all, sessions, dryRun }) {
  if (m.busy || S.modal !== m) return;
  const from = m.from;
  const scoped = m.view === "archive" && m.activeArchive === archive;
  const harness = scoped ? m.toHarness : "";
  const conflict = scoped ? m.conflict : "skip";
  if (all && !window.confirm(`Restore all Sessions in ${archive} from ${from}?\nDestination: ${harness || "original harness"}, original directories on this AX host.\nConflicts: ${conflict}.`)) return;
  m.busy = true;
  m.error = "";
  m.status = dryRun ? "Computing restore dry-run…" : "Restoring sessions…";
  renderBackupModal();
  try {
    const res = await api("/api/v1/backups/restore", {
      method: "POST",
      body: JSON.stringify({
        from,
        archive,
        all: !!all,
        sessions: sessions || [],
        to_harness: harness,
        on_conflict: conflict,
        dry_run: !!dryRun,
      }),
      timeoutMs: 60000,
    });
    if (S.modal !== m) return;
    const tag = dryRun ? "Dry-run" : "Restore";
    m.status = `${tag}: restored=${res.restored} forked=${res.forked} overwritten=${res.overwritten} skipped=${res.skipped} errors=${res.errors}`;
    m.error = restoreDetails(res).join("; ");
    if (!dryRun && !m.error && res.errors === 0) flash(m.status);
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Restore failed";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

async function runMergedRestore(m, dryRun) {
  if (m.busy || S.modal !== m) return;
  const details = [];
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
  m.busy = true;
  m.error = "";
  m.status = dryRun ? "Computing dry-run…" : "Restoring selected sessions…";
  renderBackupModal();
  let restored = 0, forked = 0, overwritten = 0, skipped = 0, errors = 0;
  try {
    const from = m.from;
    for (const [arch, ids] of byArch.entries()) {
      const res = await api("/api/v1/backups/restore", {
        method: "POST",
        body: JSON.stringify({
          from,
          archive: arch,
          sessions: ids,
          to_harness: (m.toHarness || "").trim(),
          on_conflict: m.conflict || "skip",
          dry_run: !!dryRun,
        }),
        timeoutMs: 60000,
      });
      restored += res.restored || 0;
      forked += res.forked || 0;
      overwritten += res.overwritten || 0;
      skipped += res.skipped || 0;
      errors += res.errors || 0;
      details.push(...restoreDetails(res));
    }
    if (S.modal !== m) return;
    const tag = dryRun ? "Dry-run" : "Restore";
    m.status = `${tag}: restored=${restored} forked=${forked} overwritten=${overwritten} skipped=${skipped} errors=${errors}`;
    m.error = details.join("; ");
    if (!dryRun && !m.error && errors === 0) flash(m.status);
  } catch (err) {
    if (S.modal !== m) return;
    m.error = err.message || "Restore failed";
  } finally {
    if (S.modal === m) {
      m.busy = false;
      renderBackupModal();
    }
  }
}

export function renderBackupModal() {
  const m = S.modal;
  if (!m || m.type !== "backups") return;

  const locOptions = m.locations.map((l) => {
    const name = l.Name || l.name || "";
    return `<option value="${esc(name)}"${name === m.from ? " selected" : ""}>${esc(name)}</option>`;
  }).join("");

  const harnessOptions = `<option value="">Original harness</option>` +
    m.harnesses.map((h) => `<option value="${esc(h)}"${h === m.toHarness ? " selected" : ""}>${esc(h)}</option>`).join("");

  const harnessFilterOptions = `<option value="">All harnesses</option>` +
    m.harnesses.map((h) => `<option value="${esc(h)}"${h === m.harnessFilter ? " selected" : ""}>${esc(h)}</option>`).join("");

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
    const filtered = filterBackupSessions(m.manifest.sessions, m.query, m.harnessFilter);
    const rows = filtered.map((s) => {
      const checked = m.selected.has(s.session_id) ? " checked" : "";
      const title = s.name || s.title || s.session_id;
      return `<div class="bak-row">
        <label class="bak-check"><input type="checkbox" aria-label="Select ${esc(title)}" data-bak-sel="${esc(s.session_id)}"${checked}></label>
        <div class="bak-row-main">
          <div class="bak-row-title">${esc(title)}</div>
          <div class="bak-row-sub mono c-dim">${esc(s.harness)} · ${s.message_count} msgs · ${s.has_native ? "native" : "canon"} · ${esc(s.dir || "")}</div>
        </div>
        <button type="button" class="term-btn sm" data-bak-preview="${esc(s.session_id)}">Preview</button>
      </div>`;
    }).join("");
    bodyHTML = `
      <div class="bak-subbar">
        <button type="button" class="term-btn sm" id="bak-back">← Backups</button>
        <span class="mono">${esc(m.activeArchive)} · ${esc(m.manifest.hostname || "")} · ${filtered.length}/${m.manifest.sessions.length} sessions</span>
        ${m.manifest.omissions?.length ? `<div class="bak-banner is-err">Partial backup: ${esc(m.manifest.omissions.join("; "))}</div>` : ""}
        ${!S.readOnly ? `<button type="button" class="term-btn sm" id="bak-restore-all">Restore Full</button>` : ""}
      </div>
      <div class="bak-filters">
        <input id="bak-query" type="text" placeholder="Filter sessions (title, dir, label, id)…" value="${esc(m.query)}">
        <select id="bak-harness-filter" aria-label="Filter by harness">${harnessFilterOptions}</select>
        <button type="button" class="term-btn sm" id="bak-sel-all">All</button>
        <button type="button" class="term-btn sm" id="bak-sel-none">None</button>
      </div>
      <div class="bak-list">${rows || '<div class="c-dim">No matching sessions.</div>'}</div>
      ${restoreControlsHTML(m, harnessOptions, m.selected.size)}
    `;
  } else if (m.view === "merged") {
    const filtered = filterBackupSessions(m.merged, m.query, m.harnessFilter);
    const rows = filtered.map((r) => {
      const s = r.summary || {};
      const key = `${r.backup_name}/${s.session_id}`;
      const checked = m.selected.has(key) ? " checked" : "";
      const title = s.name || s.title || s.session_id;
      return `<div class="bak-row">
        <label class="bak-check"><input type="checkbox" aria-label="Select ${esc(title)} from ${esc(r.backup_name)}" data-bak-sel="${esc(key)}"${checked}></label>
        <div class="bak-row-main">
          <div class="bak-row-title">${esc(title)}</div>
          <div class="bak-row-sub mono c-dim">${esc(r.hostname || "")} · ${esc(s.harness)} · ${fmtDate(r.backup_time)} · ${esc(s.dir || "")}</div>
        </div>
        <button type="button" class="term-btn sm" data-bak-mpreview="${esc(key)}">Preview</button>
      </div>`;
    }).join("");
    bodyHTML = `
      <div class="bak-filters">
        <input id="bak-query" type="text" placeholder="Filter across all backups…" value="${esc(m.query)}">
        <select id="bak-harness-filter" aria-label="Filter by harness">${harnessFilterOptions}</select>
        <button type="button" class="term-btn sm" id="bak-sel-all">All</button>
        <button type="button" class="term-btn sm" id="bak-sel-none">None</button>
      </div>
      <div class="bak-list">${rows || '<div class="c-dim">No backed-up sessions discovered.</div>'}</div>
      ${restoreControlsHTML(m, harnessOptions, m.selected.size)}
    `;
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
  const sub = m.from || "Configure [[backup]] on this AX host";
  const foot = '<span><kbd class="kbd">esc</kbd> close</span><span class="c-dim">Configured locations</span>';
  showModal("Session Backups", sub, modalBody, foot, 840, "", { hideVersion: true });

  const bd = $("modal-backdrop");
  if (m.busy) return;
  $("bak-loc-select")?.addEventListener("change", (e) => {
    m.from = e.target.value;
    loadBackupLocation(m);
  });
  $("bak-load-btn")?.addEventListener("click", () => loadBackupLocation(m));
  $("bak-tab-files")?.addEventListener("click", () => { m.view = "files"; loadBackupLocation(m); });
  $("bak-tab-merged")?.addEventListener("click", () => { m.view = "merged"; loadBackupLocation(m); });
  $("bak-create-btn")?.addEventListener("click", () => runBackupCreate(m, false));
  $("bak-changed-btn")?.addEventListener("click", () => runBackupCreate(m, true));
  $("bak-back")?.addEventListener("click", () => {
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
  });
  $("bak-query")?.addEventListener("input", (e) => {
    m.query = e.target.value;
    const pos = e.target.selectionStart;
    renderBackupModal();
    const inp = $("bak-query");
    if (inp) { inp.focus(); inp.setSelectionRange(pos, pos); }
  });
  $("bak-harness-filter")?.addEventListener("change", (e) => { m.harnessFilter = e.target.value; renderBackupModal(); });
  $("bak-sel-all")?.addEventListener("click", () => {
    const items = m.view === "merged" ? filterBackupSessions(m.merged, m.query, m.harnessFilter) : filterBackupSessions(m.manifest?.sessions || [], m.query, m.harnessFilter);
    for (const it of items) {
      m.selected.add(m.view === "merged" ? `${it.backup_name}/${it.summary.session_id}` : it.session_id);
    }
    renderBackupModal();
  });
  $("bak-sel-none")?.addEventListener("click", () => { m.selected.clear(); renderBackupModal(); });
  $("bak-conflict")?.addEventListener("change", (e) => { m.conflict = e.target.value; });
  $("bak-to-harness")?.addEventListener("change", (e) => { m.toHarness = e.target.value; });
  $("bak-restore-all")?.addEventListener("click", () => runBackupRestore(m, { archive: m.activeArchive, all: true, dryRun: false }));
  $("bak-restore-sel")?.addEventListener("click", () => {
    if (m.view === "merged") runMergedRestore(m, false);
    else runBackupRestore(m, { archive: m.activeArchive, sessions: [...m.selected], dryRun: false });
  });
  $("bak-restore-dry")?.addEventListener("click", () => {
    if (m.view === "merged") runMergedRestore(m, true);
    else runBackupRestore(m, { archive: m.activeArchive, sessions: [...m.selected], dryRun: true });
  });

  bd?.querySelectorAll("[data-bak-open]").forEach((btn) => btn.addEventListener("click", () => openArchiveInModal(m, btn.dataset.bakOpen)));
  bd?.querySelectorAll("[data-bak-verify]").forEach((btn) => btn.addEventListener("click", () => runBackupVerify(m, btn.dataset.bakVerify)));
  bd?.querySelectorAll("[data-bak-full]").forEach((btn) => btn.addEventListener("click", () => runBackupRestore(m, { archive: btn.dataset.bakFull, all: true, dryRun: false })));
  bd?.querySelectorAll("[data-bak-preview]").forEach((btn) => btn.addEventListener("click", () => openPreviewInModal(m, m.activeArchive, btn.dataset.bakPreview)));
  bd?.querySelectorAll("[data-bak-mpreview]").forEach((btn) => btn.addEventListener("click", () => {
    const raw = btn.dataset.bakMpreview || "";
    const idx = raw.lastIndexOf("/");
    if (idx > 0) openPreviewInModal(m, raw.slice(0, idx), raw.slice(idx + 1));
  }));
  bd?.querySelectorAll("[data-bak-sel]").forEach((cb) => cb.addEventListener("change", () => {
    const key = cb.dataset.bakSel;
    if (cb.checked) m.selected.add(key);
    else m.selected.delete(key);
    renderBackupModal();
  }));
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
      <span class="c-dim">Original directories on this AX host</span>
      <div class="bak-restore-acts">
        <button type="button" class="term-btn sm" id="bak-restore-dry"${selCount === 0 || m.busy ? " disabled" : ""}>Dry Run (${selCount})</button>
        <button type="button" class="term-btn sm primary" id="bak-restore-sel"${selCount === 0 || m.busy ? " disabled" : ""}>Restore Selected (${selCount})</button>
      </div>
    </div>
  `;
}

import { $, COL_BY_KEY, S, SPINNER, api, buildKeymap, canInteractSession, clearSendReceipts, canMutateSession, colWidth, displayName, esc, flash, isMobile, isSafeAuthURL, isSendPending, isTransientFetchErr, normKeyEvent, parseRouteURL, reconcileYoloPending, saveColumnsPrefs, saveSidebarPrefs, saveSplits, sessionHost, sessionKey, sessionPath, sendSessionText, setMobileDrawer, setOnDeferredPrefsReplay, syncBrowserURL, syncUIPrefsFromSnapshot } from "./state.js";
import { cycleLocGroup, fitSidebarWidth, locIndex, renderLocations, selectLocByIndex, selectedLocRow, setAllLocParentsCollapsed, setLocGroup, startLocationFilter, toggleClosedHistory, toggleLocGroupFold, toggleLocParentFold, toggleLocations } from "./locations.js";
import { beginOutgoing, finishOutgoing, renderOutgoing } from "./outbox.js";
import { clearActions } from "./actions.js";
import { activateLocationEnter, activateSessionEnter, adjustSelectedColWidth, applyLayoutDOM, archiveSessions, cancelPrompt, clearFilter, clearSelection, collapseAllGroups, commitPrompt, currentSession, cycleGroup, cycleHostFilter, cycleMuxFilter, cycleState, focusHostSession, jumpMatch, loadPreview, moveSessionCursor, openMobileSessionActions, openSendBar, pageRowsCount, recomputeAndRender, reconcileArchives, refreshSnapshot, render, renderNavbar, renderPreview, renderPromptAndHints, renderSessions, resetSearch, resetView, restoreTarget, returnToLastOrLatestSession, runTranscriptSearch, scrollPreview, selectColDelta, setGroup, setSort, snapColWidth, snapSelectedColWidth, sortBySelectedCol, startPrompt, toggleArchiveSelected, toggleFold, toggleLayout, toggleMarkAndAdvance, toggleNonAgentPanes, toggleVisual, toggleYoloBySession, toggleYoloCurrent, yankSessionID } from "./sessions.js";
import { activeTargetPane, applyTermTheme, clearConversationCache, clearTargetPrefix, closeWorkspace, effectivePaneMode, ensurePaneTurnState, interruptPane, loadPaneTurns, openLocationTerminal, openSessionWorkspace, paneSession, reconcileTargetPanesFromSnapshot, refreshTargetLayout, renderMobilePaneStrip, resumeWorkspace, suspendWorkspace, renderPaneFoot, renderTargetCanvas, renderPaneSurface, renderTargetBar, runTargetAction, schedulePaneUpdate, setTargetModalChord, startResizeHold, stopResizeHold, syncTargetArchive, toggleActivePaneMode, toggleAllPaneTraces } from "./target.js";
import { browseNewSessionDirs, clearRestoreSelectionInModal, closeModal, commitNewSessionDropdown, confirmKillSelected, confirmLocationCloseOrForget, dismissRestorePrompt, executeDestinationModal, executeRestoreFromModal, focusRestoreFilter, moveRestoreCursor, openBackupModal, openColumnsModal, openCreateLocationModal, openForkSessionModal, openHelpModal, openLocationActionsModal, openMediaLightbox, openMoveOrSwapLocationModal, openMoveSessionModal, openNewSessionModal, openRenameLocationModal, openRenameSessionModal, openRestoreModal, openResumeArgsModal, openTagSessionModal, refreshRestorePlan, refreshSettingsConnections, renderColumnsModal, renderConfirmModal, renderHelpModal, renderDestinationModal, renderNewSessionModal, renderRestoreList, renderSettingsModal, reorderColumnInModal, selectNewSessionHarness, stepMediaLightbox, submitNewSessionModal, toggleAllRestoreInModal, toggleColumnInModal, toggleRestoreCursor, toggleRestoreSessionsInModal, verifyNewSessionHost } from "./modals.js";
import { applyMermaidTheme, collectMermaidLightboxItems, hydrateMermaid, toggleMermaidBlockView } from "./diagrams.js";


// --- Pointer Drag Resizing (Sidebar, Split Divider, Columns) ---
let activeDragEnd = null;
export function startDrag(opts) {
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


let lastEdgeClick = { target: "", at: 0 };
let lastEdgeSnapAt = 0;

export function startColResize(e, ci) {
  if (e.button !== 0) return;
  e.preventDefault();
  e.stopPropagation();
  const key = S.columns[ci];
  const startX = e.clientX;
  const startW = colWidth(key);
  let moved = false;
  startDrag({
    pointerId: e.pointerId,
    cursor: "col-resize",
    onMove: (ev) => {
      if (Math.abs(ev.clientX - startX) < 2 && !moved) return;
      moved = true;
      delete S.colSnapPrev[key];
      const deltaCh = Math.round((ev.clientX - startX) / 7.8);
      S.colWidths[key] = Math.max(key === "spin" ? 1 : 3, Math.min(90, startW + deltaCh));
      renderSessions();
    },
    onEnd: () => {
      if (moved) {
        lastEdgeClick = { target: "", at: 0 };
        saveColumnsPrefs();
        return;
      }
      const now = Date.now();
      const target = "col:" + ci;
      if (lastEdgeClick.target === target && now - lastEdgeClick.at < 480 && now - lastEdgeSnapAt > 120) {
        lastEdgeClick = { target: "", at: 0 };
        lastEdgeSnapAt = now;
        snapColWidth(ci);
      } else {
        lastEdgeClick = { target, at: now };
      }
    },
  });
}


export function flushDeferredRecompute(immediate = false) {
  clearTimeout(S.pendingRecomputeTimer);
  S.pendingRecomputeTimer = null;
  if (!S.pendingRecompute || document.hidden || S.target) return;
  const waitMs = S.pointerDown ? 120 : Math.max(0, S.pointerHoldUntil - Date.now());
  if (!immediate && waitMs > 0) {
    S.pendingRecomputeTimer = setTimeout(flushDeferredRecompute, waitMs + 16);
    return;
  }
  S.pendingRecompute = false;
  recomputeAndRender();
}

export function scheduleLiveRecompute() {
  // The picker is inert behind a Target on desktop too. Flush once on return
  // instead of rebuilding a hidden preview for every live chat update.
  if (document.hidden || S.target) { S.pendingRecompute = true; return; }
  if (S.pointerDown || Date.now() < S.pointerHoldUntil) {
    S.pendingRecompute = true;
    if (!S.pendingRecomputeTimer) {
      const waitMs = Math.max(16, S.pointerHoldUntil - Date.now() + 16);
      S.pendingRecomputeTimer = setTimeout(flushDeferredRecompute, waitMs);
    }
    return;
  }
  S.pendingRecompute = true;
  if (!S.pendingRecomputeTimer) S.pendingRecomputeTimer = setTimeout(flushDeferredRecompute, 16);
}


let listDownPt = null;

export function wasDragSelect(e) {
  if (!listDownPt) return false;
  const dist = Math.hypot(e.clientX - listDownPt.x, e.clientY - listDownPt.y);
  if (dist > 14) return true;
  if (dist > 5) {
    const sel = window.getSelection ? window.getSelection().toString().trim() : "";
    return sel.length > 0;
  }
  return false;
}


// --- Auth Splash (extensible across token, password, trusted header, and oauth2) ---
export function showAuthGate(methods) {
  S.authEpoch++;
  S.yoloPending = Object.create(null);
  if (S.es) { S.es.close(); S.es = null; }
  clearTimeout(snapshotTimer);
  if (S.modal) closeModal();
  closeWorkspace(false);
  clearConversationCache();
  clearSendReceipts();
  clearActions();
  S.archiveEdits.clear();
  S.archiveEdits = new Map();
  S.snap = null;
  S.rows = [];
  S.previewKey = "";
  S.previewTurns = [];
  S.previewOutbox = [];
  S.previewDrafts.clear();
  S.sendOpen = false;
  $("send-input").value = "";
  delete $("send-input").dataset.sessionKey;
  S.archiveRequested = false;
  S.archiveLoaded = false;
  S.snapshotError = "";
  S.wasConnected = false;
  S.marks.clear();
  resetSearch();
  S.query = "";
  S.locQuery = "";
  S.stateFilter = isMobile() ? "Live" : "All";
  S.committedMode = "";
  S.mode = "normal";
  const list = (Array.isArray(methods) && methods.length)
    ? methods
    : [{ type: "token", label: "Access token" }];
  S.authMethods = list;

  const host = $("auth-methods-host");
  const blocks = [];
  for (const m of list) {
    if (m.type === "oauth2" && isSafeAuthURL(m.login_url)) {
      let loginURL = m.login_url;
      try {
        const cur = new URL(location.href);
        cur.searchParams.delete("token");
        const nextPath = cur.pathname + (cur.search ? cur.search : "");
        if (nextPath && nextPath !== "/") {
          const sep = loginURL.includes("?") ? "&" : "?";
          loginURL = `${loginURL}${sep}next=${encodeURIComponent(nextPath)}`;
        }
      } catch {}
      blocks.push(`<a class="auth-oauth-btn" href="${esc(loginURL)}">${esc(m.label || "Continue with SSO")}</a>`);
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
      blocks.push(`<p>Sign in through your configured reverse proxy (${esc(m.label || "trusted header")}) to access AgentSwitch.</p>`);
    }
  }
  host.innerHTML = `<div class="auth-stack">${blocks.join('<div class="auth-divider">or</div>')}</div>`;
  $("auth-err").textContent = "";

  host.querySelectorAll("form[data-auth-method]").forEach((form) => {
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const submit = form.querySelector("button[type=submit]");
      if (submit.disabled) return;
      submit.disabled = true;
      submit.textContent = "Signing in…";
      submit.classList.add("ax-busy");
      $("auth-err").textContent = "";
      const method = form.dataset.authMethod;
      const payload = method === "password"
        ? { method: "password", username: form.querySelector("#auth-user").value, password: form.querySelector("#auth-pass").value }
        : { method: "token", token: form.querySelector("#token-input").value };
      try {
        await api("/api/v1/auth", { method: "POST", timeoutMs: 30000, body: JSON.stringify(payload) });
        await boot();
      } catch (err) {
        $("auth-err").textContent = err.message;
      } finally {
        submit.disabled = false;
        submit.textContent = "Sign in";
        submit.classList.remove("ax-busy");
      }
    });
  });

  $("auth-gate").hidden = false;
  $("shell").hidden = true;
  const firstInput = host.querySelector("input");
  if (firstInput) firstInput.focus();
}

// --- SSE Live Stream ---
let snapshotTimer;
let bootTimer;

export function acceptSnapshot(snap, includesArchive) {
  if (!snap || !Array.isArray(snap.sessions)) throw new Error("Invalid session list");
  const first = !S.snap;
  if (!first && !includesArchive && S.archiveRequested) return;
  if (!first && S.archiveLoaded === includesArchive && Date.parse(snap.generated_at) < Date.parse(S.snap.generated_at)) return;
  clearTimeout(snapshotTimer);
  const previousPeers = S.snap?.peer_status;
  S.snap = snap;
  S.snapGen++;
  S.snapshotError = "";
  S.archiveLoaded = includesArchive;
  const prevThemeSig = S.webThemeSig;
  if (first) buildKeymap(snap.keys);
  syncUIPrefsFromSnapshot(snap, first);
  if (first) {
    S.selCol = Math.min(1, Math.max(0, S.columns.length - 1));
    const live = isMobile() ? S.stateFilter === "Live" : snap.default_location !== "all" && snap.locations?.length;
    S.locSelectedKey = live ? "__live__" : "__all__";
  }
  if (S.webThemeSig !== prevThemeSig) {
    applyTermTheme();
    applyMermaidTheme();
    if (S.modal?.type === "settings") renderSettingsModal();
  }
  if (S.modal?.type === "settings" && JSON.stringify(previousPeers) !== JSON.stringify(snap.peer_status)) {
    refreshSettingsConnections(S.modal);
  }
  reconcileYoloPending(snap.sessions);
  reconcileArchives(snap.sessions);
  scheduleLiveRecompute();
  if (!S.target) refreshRestorePlan(first);
  if (S.target?.layout) {
    reconcileTargetPanesFromSnapshot();
    // Tern has no PTY control stream to update renamed or closed siblings.
    const layout = S.target.layout;
    if (!document.hidden && (layout.controllable || (layout.mux === "tern" && layout.live))) refreshTargetLayout(true);
  }
}

function applyAccess(health) {
  const readOnly = !!health.read_only;
  const terminal = !!health.terminal_enabled;
  const relay = !!health.relay_terminal_enabled;
  if (S.readOnly === readOnly && S.terminalEnabled === terminal && S.relayTerminalEnabled === relay) return;
  S.readOnly = readOnly;
  S.terminalEnabled = terminal;
  S.relayTerminalEnabled = relay;
  if (S.target) renderTargetCanvas();
}

export function connectSSE() {
  S.es?.close();
  if (S.wasConnected && S.conn !== "live") {
    S.conn = "reconnecting";
    renderNavbar();
    if (S.target) renderTargetBar();
  }
  clearTimeout(snapshotTimer);
  const includesArchive = S.archiveRequested;
  const es = new EventSource(`/api/v1/events?archived=${includesArchive ? 1 : 0}`);
  S.es = es;
  if (!S.snap || (includesArchive && !S.archiveLoaded)) {
    snapshotTimer = setTimeout(() => {
      if (S.es === es && !document.hidden) refreshSnapshot();
    }, 1500);
  }
  let opened = false;
  es.onopen = async () => {
    if (S.es !== es) return;
    const reconnected = S.wasConnected;
    const reopened = opened;
    opened = true;
    S.wasConnected = true;
    S.conn = "live";
    renderNavbar();
    if (S.target) renderTargetBar();
    if (!reconnected) return;
    // An automatic EventSource reconnect can leave an older GET stalled.
    // A new stream on pageshow already restarted the workspace in resume().
    if (S.target && !document.hidden) resumeWorkspace(reopened);
    try {
      const h = await api("/api/v1/health", { timeoutMs: 8000 });
      if (S.es !== es) return;
      S.authRequired = !!h.auth_required;
      S.authIdentity = h.identity || null;
      S.canLogout = !!h.can_logout;
      if (!h.authenticated) {
        showAuthGate(h.auth_methods);
        return;
      }
      applyAccess(h);
      if (h.boot_id && S.bootId && h.boot_id !== S.bootId) {
        S.bootId = h.boot_id;
        S.needsReload = true;
        if (S.target) renderTargetBar();
        else renderNavbar();
      }
    } catch (err) {
      if (S.es === es && !document.hidden) flash("Couldn’t check the gateway connection", true);
    }
  };
  es.onerror = () => {
    if (S.es !== es) return;
    S.conn = navigator.onLine === false ? "offline" : "reconnecting";
    renderNavbar();
    if (S.target) renderTargetBar();
  };
  const onSnapshot = (e) => {
    if (S.es !== es) return;
    const ev = JSON.parse(e.data);
    if (ev.snapshot) acceptSnapshot(ev.snapshot, includesArchive);
  };
  es.addEventListener("snapshot", onSnapshot);
  es.addEventListener("location.updated", onSnapshot);
  // Delta events carry the inventory generation too. Advance the watermark
  // so a slower HTTP refresh cannot undo a newer rename, removal or status.
  const acceptDelta = ev => {
    if (S.es !== es || !S.snap || S.archiveLoaded !== includesArchive) return false;
    if (Date.parse(ev.time) < Date.parse(S.snap.generated_at)) return false;
    if (Number.isFinite(Date.parse(ev.time))) S.snap.generated_at = ev.time;
    return true;
  };
  const onSessionEv = (e) => {
    const ev = JSON.parse(e.data);
    if (!ev.session || !acceptDelta(ev)) return;
    const list = S.snap.sessions ||= [];
    const key = sessionKey(ev.session);
    const idx = list.findIndex((x) => sessionKey(x) === key);
    const prev = list[idx];
    // A visit, rename, archive or label edit need not refetch chat history.
    const historyChanged = !prev || ev.type !== "session.updated" ||
      ["last", "state", "activity", "waiting", "done", "failed", "model", "ctx_tok", "cost", "terminal_at", "stopped_at"].some(k => prev[k] !== ev.session[k]);
    if (idx >= 0) list[idx] = ev.session; else list.unshift(ev.session);
    S.snapGen++;
    reconcileYoloPending(list);
    reconcileArchives([ev.session]);
    scheduleLiveRecompute();
    if (ev.type === "session.needs_input") {
      flash(`⚑ needs you: ${displayName(ev.session)}`, true);
    }
    if (historyChanged && !isMobile() && !document.hidden && !S.target && key === S.selectedSessionKey && !S.pointerDown) loadPreview(ev.session, true, true);
    if (S.target && S.target.layout) {
      const panes = S.target.layout.panes || [];
      let activeMatched = false, matched = false;
      panes.forEach((p) => {
        if (sessionKey(paneSession(p)) === key) {
          p.session = ev.session;
          matched = true;
          if (p.pane_id === S.target.activePaneId) activeMatched = true;
          const tile = S.target.tileEls[p.pane_id];
          if (tile) renderPaneFoot(tile, p, effectivePaneMode(p), panes.length);
          if (historyChanged && effectivePaneMode(p) === "surface") schedulePaneUpdate(p);
        }
      });
      if (activeMatched) renderTargetBar();
      else if (matched) renderMobilePaneStrip();
    }
  };
  // Journal hints have no inventory generation. Never advance the snapshot
  // watermark or refresh a picker, a different host, or a background chat.
  es.addEventListener("turns.changed", e => {
    if (S.es !== es || !S.target?.layout || document.hidden) return;
    const key = JSON.parse(e.data).session_id;
    for (const pane of S.target.layout.panes || []) {
      if (key && sessionKey(paneSession(pane)) === key && effectivePaneMode(pane) === "surface") {
        schedulePaneUpdate(pane, true);
      }
    }
  });
  es.addEventListener("session.updated", onSessionEv);
  es.addEventListener("session.needs_input", onSessionEv);
  es.addEventListener("session.completed", onSessionEv);
  es.addEventListener("session.removed", (e) => {
    const ev = JSON.parse(e.data);
    if (!acceptDelta(ev)) return;
    const key = ev.session_key || ev.key || sessionKey(ev.session) || sessionKey({ id: ev.session_id, host: ev.session_id?.includes("/") ? "" : ev.host });
    S.snap.sessions = (S.snap.sessions || []).filter((x) => sessionKey(x) !== key);
    const edit = S.archiveEdits.get(key);
    if (edit?.archived && !edit.saving) {
      syncTargetArchive(key, true);
      S.archiveEdits.delete(key);
    }
    S.snapGen++;
    scheduleLiveRecompute();
  });
}

export function findSessionForRoute(route, sessions = S.snap?.sessions || []) {
  if (!route || route.kind !== "session") return { session: null, ambiguous: false };
  const sameHost = (s) => (route.host ? sessionHost(s) === route.host : !sessionHost(s));
  const exact = sessions.find((s) => sameHost(s) && (sessionKey(s) === route.key || s.id === route.id));
  if (exact) return { session: exact, ambiguous: false };
  const prefixMatches = sessions.filter((s) => sameHost(s) && (s.id || "").startsWith(route.id));
  if (prefixMatches.length === 1) return { session: prefixMatches[0], ambiguous: false };
  if (prefixMatches.length > 1) return { session: null, ambiguous: true };
  return { session: null, ambiguous: false };
}

export function restoreRouteFromURL(fromPopstate = false) {
  const route = parseRouteURL();
  if (route.kind === "picker") {
    if (S.target) closeWorkspace(true, { fromPopstate });
    else S.navGen++;
    return;
  }
  if (route.kind === "session") {
    const { session: found, ambiguous } = findSessionForRoute(route);
    if (ambiguous) {
      if (S.target) closeWorkspace(true, { fromPopstate: true });
      else S.navGen++;
      flash(`Ambiguous Session prefix: ${route.key}`, true);
      return;
    }
    const stub = found || { id: route.id, key: route.key, host: route.host || "", title: route.id };
    if (found) {
      S.selectedSessionKey = sessionKey(found);
      const idx = S.rows.findIndex((r) => r.kind === "session" && sessionKey(r.s) === S.selectedSessionKey);
      if (idx >= 0) S.cursor = idx;
    }
    openSessionWorkspace(stub, {
      forceTerminal: route.mode === "pty",
      fromURL: true,
    });
    return;
  }
  if (route.kind === "target") {
    openLocationTerminal(route.location, "", {
      paneId: route.paneId || "",
      fromURL: true,
    });
  }
}

// --- Boot ---
export async function boot() {
  clearTimeout(bootTimer);
  try {
    const health = await api("/api/v1/health", { timeoutMs: 8000 });
    S.bootId = health.boot_id || "";
    applyAccess(health);
    S.authMethods = health.auth_methods || [];
    S.authRequired = !!health.auth_required;
    S.authIdentity = health.identity || null;
    S.canLogout = !!health.can_logout;
    S.updateNotice = health.update || null;
    if (!health.authenticated) {
      showAuthGate(health.auth_methods);
      return;
    }
    $("auth-gate").hidden = true;
    $("shell").hidden = false;
    S.conn = "connecting";
    const route = parseRouteURL();
    if (route.kind !== "picker" && !S.target) restoreRouteFromURL(false);
    renderNavbar();
    renderSessions();
    connectSSE();
  } catch (err) {
    S.conn = isTransientFetchErr(err) ? "reconnecting" : "offline";
    S.snapshotError = "Couldn’t connect to AgentSwitch";
    $("shell").hidden = false;
    renderNavbar();
    renderSessions();
    if (S.conn === "reconnecting" && !document.hidden) bootTimer = setTimeout(boot, 2000);
  }
}

export function initEvents() {
  document.addEventListener("click", (event) => {
    if (S.modal || !isMobile()) return;
    const button = event.target.closest("button");
    if (!button) return;
    S.sheetTrigger = button;
    setTimeout(() => { if (S.sheetTrigger === button) S.sheetTrigger = null; }, 0);
  }, true);
  let suspended = false;
  const suspend = () => {
    if (suspended) return;
    suspended = true;
    suspendWorkspace();
  };
  const resume = () => {
    if (document.hidden || !$("auth-gate").hidden) return;
    const wasSuspended = suspended;
    suspended = false;
    if (S.pendingRecompute) flushDeferredRecompute();
    if (!S.bootId) {
      boot();
      return;
    }
    if (S.target) resumeWorkspace(wasSuspended);
    if (wasSuspended || !S.es || S.conn !== "live") connectSSE();
    else if (!S.target) refreshSnapshot();
  };
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) suspend();
    else resume();
  });
  window.addEventListener("pagehide", () => {
    suspend();
    clearTimeout(bootTimer);
    clearTimeout(snapshotTimer);
    S.es?.close();
    S.es = null;
  });
  window.addEventListener("pageshow", (e) => { if (e.persisted && suspended) resume(); });
  window.addEventListener("offline", () => {
    S.conn = "offline";
    suspend();
    if ($("auth-gate").hidden) {
      renderNavbar();
      if (S.target) renderTargetBar();
    }
  });
  window.addEventListener("online", resume);
  setOnDeferredPrefsReplay((themeChanged) => {
    if (themeChanged) {
      applyTermTheme();
      applyMermaidTheme();
      if (S.modal?.type === "settings") renderSettingsModal();
    }
    recomputeAndRender();
  });
  $("loc-divider").addEventListener("pointerdown", (e) => {
    if (e.button !== 0) return;
    e.preventDefault();
    const div = $("loc-divider");
    div.classList.add("active");
    const startX = e.clientX;
    let moved = false;
    startDrag({
      captureEl: div,
      pointerId: e.pointerId,
      cursor: "col-resize",
      onMove: (ev) => {
        if (Math.abs(ev.clientX - startX) < 2 && !moved) return;
        moved = true;
        S.sidebarFitPrev = 0;
        S.sidebarWidthCh = Math.max(18, Math.min(58, Math.round(ev.clientX / 8.6)));
        renderLocations();
      },
      onEnd: () => {
        if (moved) {
          lastEdgeClick = { target: "", at: 0 };
          saveSplits();
          return;
        }
        const now = Date.now();
        if (lastEdgeClick.target === "loc-divider" && now - lastEdgeClick.at < 480 && now - lastEdgeSnapAt > 120) {
          lastEdgeClick = { target: "", at: 0 };
          lastEdgeSnapAt = now;
          fitSidebarWidth();
        } else {
          lastEdgeClick = { target: "loc-divider", at: now };
        }
      },
    });
  });
  $("loc-divider").addEventListener("dblclick", (e) => {
    e.preventDefault();
    e.stopPropagation();
    const now = Date.now();
    if (now - lastEdgeSnapAt > 120) {
      lastEdgeSnapAt = now;
      lastEdgeClick = { target: "", at: 0 };
      fitSidebarWidth();
    }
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
        if (kl === "w") { setTargetModalChord("target"); return; }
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
        if (kl === "v" || k === "%" || k === "|" || k === "\\" || (!e.altKey && !e.metaKey && e.code === "Backslash")) { runTargetAction("split_h"); return; }
        if (kl === "s" || k === "\"" || k === "-" || k === "_" || (!e.altKey && !e.metaKey && e.code === "Minus")) { runTargetAction("split_v"); return; }
        if (kl === "z") { runTargetAction("zoom_pane"); return; }
        if (kl === "x") { runTargetAction("close_pane"); return; }
        if (k === "{") { runTargetAction("swap_pane", { direction: "up" }); return; }
        if (k === "}") { runTargetAction("swap_pane", { direction: "down" }); return; }
        if (kl === "t") { toggleActivePaneMode(); return; }
        return;
      }
      if (T.modalChord === "resize") {
        const stepMap = {
          h: ["left", 2], ArrowLeft: ["left", 2], H: ["left", 6],
          j: ["down", 1], ArrowDown: ["down", 1], J: ["down", 3],
          k: ["up", 1], ArrowUp: ["up", 1], K: ["up", 3],
          l: ["right", 2], ArrowRight: ["right", 2], L: ["right", 6],
        };
        if (stepMap[k]) {
          if (e.repeat && T.resizeHold && (T.resizeHold.code === e.code || T.resizeHold.key === k)) return;
          const [direction, amount] = stepMap[k];
          startResizeHold(e.code, k, direction, amount, false);
          return;
        }
        stopResizeHold();
        setTargetModalChord("");
        return;
      }
      if (T.modalChord === "target") {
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
      if (k === "%" || k === "|" || k === "\\" || (!e.altKey && !e.metaKey && e.code === "Backslash")) { runTargetAction("split_h"); return; }
      if (k === "\"" || k === "-" || k === "_" || (!e.altKey && !e.metaKey && e.code === "Minus")) { runTargetAction("split_v"); return; }
      if (k === "h" || k === "ArrowLeft") { runTargetAction("focus_pane", { direction: "left" }); return; }
      if (k === "j" || k === "ArrowDown") { runTargetAction("focus_pane", { direction: "down" }); return; }
      if (k === "k" || k === "ArrowUp") { runTargetAction("focus_pane", { direction: "up" }); return; }
      if (k === "l" || k === "ArrowRight") { runTargetAction("focus_pane", { direction: "right" }); return; }
      if (k === "H" || k === "J" || k === "K" || k === "L") {
        const dirMap = { H: ["left", 3], J: ["down", 2], K: ["up", 2], L: ["right", 3] };
        const [direction, amount] = dirMap[k];
        T.resizeUntil = Date.now() + 750;
        renderTargetBar();
        startResizeHold(e.code, k, direction, amount, true);
        return;
      }
      if (kl === "r") { setTargetModalChord("resize"); return; }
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
        H: ["left", 3], J: ["down", 2], K: ["up", 2], L: ["right", 3],
        ArrowLeft: ["left", 2], ArrowDown: ["down", 1], ArrowUp: ["up", 1], ArrowRight: ["right", 2],
      };
      if (dirMap[e.key]) {
        e.preventDefault();
        e.stopPropagation();
        if (e.repeat && T.resizeHold && (T.resizeHold.code === e.code || T.resizeHold.key === e.key)) {
          T.resizeUntil = Date.now() + 750;
          return;
        }
        const [direction, amount] = dirMap[e.key];
        startResizeHold(e.code, e.key, direction, amount, true);
        return;
      }
      stopResizeHold();
      T.resizeUntil = 0;
      renderTargetBar();
    } else if (T.resizeUntil) {
      stopResizeHold();
      T.resizeUntil = 0;
      renderTargetBar();
    }
  }, true);

  window.addEventListener("keyup", (e) => {
    if (!S.target || !S.target.resizeHold) return;
    stopResizeHold(e.code, e.key);
  }, true);
  window.addEventListener("blur", () => stopResizeHold());
  window.addEventListener("popstate", () => {
    if (!$("auth-gate").hidden) return;
    restoreRouteFromURL(true);
  });

  // --- Global Keyboard Engine (AgentSwitch keybindings) ---
  document.addEventListener("keydown", (e) => {
    // Leave native pickers, IME and keys handled by the composer alone.
    if (!$("auth-gate").hidden || e.defaultPrevented || e.isComposing || e.keyCode === 229) return;
    if (!S.modal && e.target.tagName === "SELECT") return;

    // 1. Active modal handling (follows AGENTS.md Vim popup rules)
    if (S.modal) {
      const m = S.modal;
      if (e.ctrlKey && e.key.toLowerCase() === "c") {
        e.preventDefault();
        closeModal();
        return;
      }
      if (m.type === "new_session") {
        if (m.submitting) {
          if (e.key === "Escape") closeModal();
          return;
        }
        if (m.mode === "target_name") {
          if (e.key === "Escape") { e.preventDefault(); closeModal(); }
          return;
        }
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
            selectNewSessionHarness(m, m.harnesses[(hi + dir + m.harnesses.length) % m.harnesses.length]);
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
          if (f === "dir" || f === "model" || f === "name" || f === "args") {
            m.mode = "insert"; renderNewSessionModal(); return;
          }
          if (f === "host" || f === "harness" || f === "target") {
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
        if (m.typing) {
          if (e.ctrlKey && e.key.toLowerCase() === "u") {
            e.preventDefault();
            m.filter = "";
            renderHelpModal();
            return;
          }
          if (e.key === "Escape" || e.key === "Enter") {
            e.preventDefault();
            m.typing = false;
            renderHelpModal();
            return;
          }
          return;
        }
        if (e.key === "/" || e.key === "i") {
          e.preventDefault();
          m.typing = true;
          renderHelpModal();
          return;
        }
        if (e.key === "Escape" || e.key === "?" || e.key === "q") {
          e.preventDefault();
          closeModal();
          return;
        }
        if (e.key === "j" || e.key === "ArrowDown") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop += 32;
          return;
        }
        if (e.key === "k" || e.key === "ArrowUp") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop -= 32;
          return;
        }
        if (e.ctrlKey && e.key.toLowerCase() === "d") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop += Math.max(120, body.clientHeight / 2);
          return;
        }
        if (e.ctrlKey && e.key.toLowerCase() === "u") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop -= Math.max(120, body.clientHeight / 2);
          return;
        }
        if (e.key === "g") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop = 0;
          return;
        }
        if (e.key === "G") {
          e.preventDefault();
          const body = $("modal-backdrop").querySelector(".modal-body");
          if (body) body.scrollTop = body.scrollHeight;
          return;
        }
        return;
      }
      if (m.type === "restore") {
        if (m.busy) {
          if (e.key === "Escape") { e.preventDefault(); closeModal(); }
          return;
        }
        const filt = $("rs-filter");
        const inFilter = document.activeElement === filt;
        if (inFilter) {
          if (e.key === "Escape") {
            e.preventDefault();
            if (m.query) {
              m.query = "";
              m.cursor = 0;
              renderRestoreList(false);
            } else {
              const listEl = $("rs-list");
              if (listEl) listEl.focus?.({ preventScroll: true });
              else filt.blur();
            }
          } else if (e.key === "Enter") {
            e.preventDefault();
            const listEl = $("rs-list");
            if (listEl) listEl.focus?.({ preventScroll: true });
            else filt.blur();
          } else if (e.key === "ArrowDown") {
            e.preventDefault();
            moveRestoreCursor(1, false, false);
          } else if (e.key === "ArrowUp") {
            e.preventDefault();
            moveRestoreCursor(-1, false, false);
          }
          return;
        }
        const activeCtrl = document.activeElement && $("modal-backdrop")?.contains(document.activeElement) && (document.activeElement.tagName === "BUTTON" || document.activeElement.tagName === "INPUT");
        if (activeCtrl && (e.key === "Enter" || e.key === " ")) {
          return;
        }
        if (e.key === "Escape" || e.key === "n" || e.key === "N" || e.key === "q") {
          e.preventDefault();
          if (e.key === "Escape" && m.query) {
            m.query = "";
            m.cursor = 0;
            renderRestoreList(false);
            return;
          }
          closeModal();
        } else if (e.key === "/" || e.key === "i") { e.preventDefault(); focusRestoreFilter(); }
        else if (e.key === "j" || e.key === "ArrowDown") { e.preventDefault(); moveRestoreCursor(1); }
        else if (e.key === "k" || e.key === "ArrowUp") { e.preventDefault(); moveRestoreCursor(-1); }
        else if (e.key === "PageDown") { e.preventDefault(); moveRestoreCursor(6); }
        else if (e.key === "PageUp") { e.preventDefault(); moveRestoreCursor(-6); }
        else if (e.key === "Home" || e.key === "g") { e.preventDefault(); moveRestoreCursor(0, true); }
        else if (e.key === "End" || e.key === "G") { e.preventDefault(); moveRestoreCursor(Infinity, true); }
        else if (e.key === " ") { e.preventDefault(); toggleRestoreCursor(); }
        else if (e.key === "a" || e.key === "A") { e.preventDefault(); $("rs-list")?.focus?.({ preventScroll: true }); toggleRestoreSessionsInModal(); }
        else if (e.key === "s" || e.key === "S") { e.preventDefault(); $("rs-list")?.focus?.({ preventScroll: true }); toggleAllRestoreInModal(); }
        else if (e.key === "c" || e.key === "C") { e.preventDefault(); $("rs-list")?.focus?.({ preventScroll: true }); clearRestoreSelectionInModal(); }
        else if (e.key === "Enter" || e.key === "y" || e.key === "Y" || e.key === "r" || e.key === "R") { e.preventDefault(); executeRestoreFromModal(); }
        else if (e.key === "d" || e.key === "D") { e.preventDefault(); dismissRestorePrompt(); }
        return;
      }
      if (m.type === "confirm") {
        const activeBtn = document.activeElement && document.activeElement.tagName === "BUTTON" && $("modal-backdrop")?.contains(document.activeElement);
        if (activeBtn && (e.key === "Enter" || e.key === " ")) {
          return;
        }
        if (e.key === "Escape" || e.key === "n" || e.key === "N") { e.preventDefault(); closeModal(); }
        else if (e.key === "y" || e.key === "Y") { e.preventDefault(); const fn = m.onConfirm; closeModal(); fn(); }
        else if (e.key === "ArrowLeft" || e.key === "ArrowRight" || e.key === "h" || e.key === "l" || e.key === "Tab") {
          e.preventDefault();
          m.choice = !m.choice;
          renderConfirmModal();
        } else if (e.key === "Enter") {
          e.preventDefault();
          if (m.choice) { const fn = m.onConfirm; closeModal(); fn(); }
          else closeModal();
        }
        return;
      }
      if (m.type === "media") {
        if (e.key === "Escape") { e.preventDefault(); closeModal(); }
        else if (e.key === "ArrowLeft" || e.key === "h") { e.preventDefault(); stepMediaLightbox(-1); }
        else if (e.key === "ArrowRight" || e.key === "l") { e.preventDefault(); stepMediaLightbox(1); }
        return;
      }
      if (m.type === "plain" || m.type === "settings" || m.type === "backups") {
        if (e.key === "Escape") { e.preventDefault(); closeModal(); }
        return;
      }
      if (m.type === "columns" || m.type === "destination") {
        const activeBtn = document.activeElement && document.activeElement.tagName === "BUTTON" && $("modal-backdrop")?.contains(document.activeElement);
        if (activeBtn && (e.key === "Enter" || e.key === " ")) {
          return;
        }
        const redraw = m.type === "columns" ? renderColumnsModal : renderDestinationModal;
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
        } else if (e.key === "Enter") {
          e.preventDefault();
          executeDestinationModal();
          return;
        }
      }
      return;
    }

    // 2. Active Mux Target view (multi-pane Pretty / PTY navigation)
    if (S.target) {
      const T = S.target;
      const ap = activeTargetPane();
      if (!ap) return;
      const tile = T.tileEls[ap.pane_id];
      const mode = effectivePaneMode(ap);

      if (e.target === $("tb-target")) return;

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
      if (e.key === "e") {
        e.preventDefault();
        toggleAllPaneTraces();
        return;
      }
      if (e.key === "t") {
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
        const sess = paneSession(ap);
        if (sess) toggleYoloBySession(sess);
        return;
      }
      if ((S.keyToAction[normKeyEvent(e)] === "fork" || e.key === "F") && !S.readOnly) {
        e.preventDefault();
        const sess = paneSession(ap) || T.dormantSession;
        if (sess) openForkSessionModal(sess);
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
        if (S.locRows.length > 0) {
          if (isMobile()) setMobileDrawer(false);
          activateLocationEnter();
        } else recomputeAndRender();
      } else if (e.key === "ArrowDown") {
        e.preventDefault();
        selectLocByIndex(locIndex() + 1);
      } else if (e.key === "ArrowUp") {
        e.preventDefault();
        selectLocByIndex(locIndex() - 1);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        S.locTyping = false;
        $("loc-filter-input").blur();
        if (S.locRows.length > 0) S.focus = "sessions";
        recomputeAndRender();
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
      if (S.focus === "locations") {
        if (S.locVisualAnchor || S.locMarks.size > 0) {
          S.locVisualAnchor = "";
          S.locMarks.clear();
          render();
          return;
        }
        if (S.locQuery) {
          S.locQuery = "";
          recomputeAndRender();
          return;
        }
        S.focus = "sessions";
        render();
        return;
      }
      if (S.visual || S.marks.size > 0) {
        clearSelection();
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
      if (S.focus === "sessions") {
        if (S.sidebarHidden) { S.sidebarHidden = false; saveSidebarPrefs(); }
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
      else if (S.focus === "sessions") activateSessionEnter();
      return;
    }

    // Preview-focused navigation (isolated from Sessions/Locations)
    if (S.focus === "preview") {
      const sc = $("preview-scroll");
      if (nk === "down" || nk === "j") { e.preventDefault(); scrollPreview(24); return; }
      if (nk === "up" || nk === "k") { e.preventDefault(); scrollPreview(-24); return; }
      if (nk === "left" || nk === "h") { e.preventDefault(); if (sc) sc.scrollLeft = Math.max(0, sc.scrollLeft - 36); return; }
      if (nk === "right" || nk === "l") { e.preventDefault(); if (sc) sc.scrollLeft += 36; return; }
      if (nk === "d" || nk === "ctrl-d") { e.preventDefault(); scrollPreview(Math.max(120, (sc ? sc.clientHeight : 300) / 2)); return; }
      if (nk === "u" || nk === "ctrl-u") { e.preventDefault(); scrollPreview(-Math.max(120, (sc ? sc.clientHeight : 300) / 2)); return; }
      if (nk === "g" || nk === "ctrl-g") { e.preventDefault(); if (sc) sc.scrollTop = 0; return; }
      if (nk === "G" || nk === "ctrl-e") { e.preventDefault(); if (sc) sc.scrollTop = sc.scrollHeight; return; }
      if (nk === ":") { e.preventDefault(); openSendBar(); return; }
      const pAct = S.keyToAction[nk];
      if (pAct === "help") { e.preventDefault(); openHelpModal(); return; }
      if (pAct === "focus_locations") { e.preventDefault(); if (S.sidebarHidden) { S.sidebarHidden = false; saveSidebarPrefs(); } S.focus = "locations"; render(); return; }
      if (pAct === "focus_sessions") { e.preventDefault(); S.focus = "sessions"; render(); return; }
      if (pAct === "locations") { e.preventDefault(); toggleLocations(); return; }
      if (pAct === "layout") { e.preventDefault(); toggleLayout(); return; }
      if (pAct === "quit") { e.preventDefault(); returnToLastOrLatestSession(); return; }
      return;
    }

    // Locations-focused dispatch: resolve shared/Location actions first (honoring [keys]),
    // then Location literals, and NEVER fall through to Session-only mutations.
    if (S.focus === "locations") {
      const curLoc = selectedLocRow();
      const locAct = S.keyToAction[nk];
      switch (locAct) {
        case "col_narrow": e.preventDefault(); adjustSelectedColWidth(-3); return;
        case "col_widen": e.preventDefault(); adjustSelectedColWidth(3); return;
        case "col_expand": e.preventDefault(); snapSelectedColWidth(); return;
        case "locations": e.preventDefault(); toggleLocations(); return;
        case "focus_locations": e.preventDefault(); return;
        case "focus_sessions":
          e.preventDefault();
          if (curLoc.kind === "group" && curLoc.collapsed) {
            toggleLocGroupFold(curLoc.groupKey);
          } else if (curLoc.kind === "parent" && curLoc.childCount > 0 && curLoc.collapsed) {
            toggleLocParentFold(curLoc.parentKey);
          } else {
            S.focus = "sessions";
            render();
          }
          return;
        case "new": e.preventDefault(); openNewSessionModal(false); return;
        case "new_args": e.preventDefault(); openNewSessionModal(true); return;
        case "layout": e.preventDefault(); toggleLayout(); return;
        case "columns": e.preventDefault(); openColumnsModal(); return;
        case "visual": e.preventDefault(); toggleVisual(); return;
        case "mark": e.preventDefault(); toggleMarkAndAdvance(); return;
        case "filter": e.preventDefault(); startLocationFilter(); return;
        case "search": e.preventDefault(); startLocationFilter(); return;
        case "group_by": e.preventDefault(); cycleLocGroup(); return;
        case "machines": e.preventDefault(); cycleHostFilter(); return;
        case "toggle_closed": e.preventDefault(); toggleClosedHistory(); return;
        case "toggle_panes": e.preventDefault(); toggleNonAgentPanes(); return;
        case "mux_filter": e.preventDefault(); cycleMuxFilter(); return;
        case "fold": e.preventDefault(); toggleFold(); return;
        case "collapse_all": e.preventDefault(); setAllLocParentsCollapsed(true); return;
        case "expand_all": e.preventDefault(); setAllLocParentsCollapsed(false); return;
        case "half_down": e.preventDefault(); selectLocByIndex(locIndex() + 8); return;
        case "half_up": e.preventDefault(); selectLocByIndex(locIndex() - 8); return;
        case "help": e.preventDefault(); openHelpModal(); return;
        case "restore": e.preventDefault(); openRestoreModal(); return;
        case "backups": e.preventDefault(); openBackupModal(); return;

        case "quit": e.preventDefault(); returnToLastOrLatestSession(); return;
        case "reset_view": e.preventDefault(); resetView(); return;
      }
      if (nk === "left" || nk === "h") {
        e.preventDefault();
        if (curLoc.kind === "group" && !curLoc.collapsed) {
          toggleLocGroupFold(curLoc.groupKey);
        } else if (curLoc.kind === "parent" && curLoc.childCount > 0 && !curLoc.collapsed) {
          toggleLocParentFold(curLoc.parentKey);
        } else if (curLoc.kind === "target" && curLoc.parentKey) {
          S.marks.clear();
          S.visual = null;
          S.locSelectedKey = "parent:" + curLoc.parentKey;
          S.forceScrollLoc = true;
          S.forceScrollCursor = true;
          recomputeAndRender();
        } else if (curLoc.kind === "parent" && curLoc.groupKey) {
          S.marks.clear();
          S.visual = null;
          S.locSelectedKey = "grp:" + curLoc.groupKey;
          S.forceScrollLoc = true;
          S.forceScrollCursor = true;
          recomputeAndRender();
        }
        return;
      }
      if (nk === "right" || nk === "l") {
        e.preventDefault();
        if (curLoc.kind === "group" && curLoc.collapsed) {
          toggleLocGroupFold(curLoc.groupKey);
        } else if (curLoc.kind === "parent" && curLoc.childCount > 0 && curLoc.collapsed) {
          toggleLocParentFold(curLoc.parentKey);
        } else {
          S.focus = "sessions";
          render();
        }
        return;
      }
      if (nk === "down" || nk === "j") { e.preventDefault(); selectLocByIndex(locIndex() + 1); return; }
      if (nk === "up" || nk === "k") { e.preventDefault(); selectLocByIndex(locIndex() - 1); return; }
      if (nk === "g") {
        e.preventDefault();
        if (S.locQuery) {
          S.locQuery = "";
          S.locMarks.clear();
          S.locVisualAnchor = "";
        }
        S.locSelectedKey = "__all__";
        if (isMobile()) S.stateFilter = "All";
        S.forceScrollLoc = true;
        S.forceScrollCursor = true;
        recomputeAndRender();
        return;
      }
      if (nk === "G") { e.preventDefault(); selectLocByIndex(S.locRows.length - 1); return; }
      if (nk === "s") { e.preventDefault(); S.locDesc = !S.locDesc; saveSidebarPrefs(); recomputeAndRender(); return; }
      if (nk === "t") { e.preventDefault(); openCreateLocationModal(); return; }
      if (nk === "R") { e.preventDefault(); openRenameLocationModal(); return; }
      if (nk === "x") { e.preventDefault(); confirmLocationCloseOrForget(); return; }
      if (nk === "M") { e.preventDefault(); openMoveOrSwapLocationModal("move"); return; }
      if (nk === "S") { e.preventDefault(); openMoveOrSwapLocationModal("swap"); return; }
      return;
    }

    // Sessions-focused shortcuts
    if (nk === ":") {
      e.preventDefault();
      openSendBar();
      return;
    }
    if (nk === "f") {
      e.preventDefault();
      focusHostSession(currentSession());
      return;
    }
    if (nk === "down") {
      e.preventDefault();
      moveSessionCursor(S.cursor + 1);
      return;
    }
    if (nk === "up") {
      e.preventDefault();
      moveSessionCursor(S.cursor - 1);
      return;
    }

    const act = S.keyToAction[nk];
    if (!act) return;
    e.preventDefault();

    switch (act) {
      case "down": moveSessionCursor(S.cursor + 1); break;
      case "up": moveSessionCursor(S.cursor - 1); break;
      case "top": moveSessionCursor(0); break;
      case "bottom": moveSessionCursor(S.rows.length - 1); break;
      case "half_down": moveSessionCursor(S.cursor + pageRowsCount()); break;
      case "half_up": moveSessionCursor(S.cursor - pageRowsCount()); break;
      case "col_prev": selectColDelta(-1); break;
      case "col_next": selectColDelta(1); break;
      case "sort": sortBySelectedCol(); break;
      case "col_narrow": adjustSelectedColWidth(-3); break;
      case "col_widen": adjustSelectedColWidth(3); break;
      case "col_expand": snapSelectedColWidth(); break;
      case "locations": toggleLocations(); break;
      case "focus_locations":
        if (S.sidebarHidden) { S.sidebarHidden = false; saveSidebarPrefs(); }
        S.focus = "locations";
        render();
        break;
      case "focus_sessions": S.focus = "sessions"; render(); break;
      case "layout": toggleLayout(); break;
      case "columns": openColumnsModal(); break;
      case "scope": cycleState(); break;
      case "machines": cycleHostFilter(); break;
      case "group_by": cycleGroup(); break;
      case "fold": toggleFold(); break;
      case "collapse_all": collapseAllGroups(true); break;
      case "expand_all": collapseAllGroups(false); break;
      case "toggle_closed": toggleClosedHistory(); break;
      case "toggle_panes": toggleNonAgentPanes(); break;
      case "mux_filter": cycleMuxFilter(); break;
      case "reset_view": resetView(); break;
      case "filter": startPrompt("filter"); break;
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
      case "fork": openForkSessionModal(currentSession()); break;
      case "restore": openRestoreModal(); break;
      case "backups": openBackupModal(); break;

      case "open_target": restoreTarget(); break;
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
    renderPromptAndHints();
  });
  $("loc-filter-input").addEventListener("blur", () => {
    S.locTyping = false;
    renderLocations();
    renderNavbar();
    renderPromptAndHints();
  });
  $("loc-filter-clear")?.addEventListener("click", () => {
    S.locQuery = "";
    S.locTyping = false;
    $("loc-filter-input").value = "";
    recomputeAndRender();
  });
  $("loc-history-btn")?.addEventListener("click", () => {
    S.focus = "locations";
    toggleClosedHistory();
  });
  $("loc-sort-btn")?.addEventListener("click", () => {
    S.focus = "locations";
    S.locDesc = !S.locDesc;
    saveSidebarPrefs();
    recomputeAndRender();
  });
  $("loc-group")?.addEventListener("change", (e) => {
    S.focus = "locations";
    setLocGroup(e.target.value);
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
    const input = $("send-input");
    const text = input.value;
    const key = sessionKey(s);
    if (!text.trim() || !canInteractSession(s) || S.sendOpen !== key || S.previewKey !== key || input.dataset.sessionKey !== key) return;
    const outbox = S.previewOutbox;
    if (isSendPending(s, text)) return flash("This message is still sending");
    const history = S.previewTurns.length || (!S.previewLoading && !S.previewError) ? S.previewTurns : null;
    const item = beginOutgoing(outbox, text, history);
    input.value = "";
    renderOutgoing($("pv-outbox"), outbox, true);
    const sc = $("preview-scroll");
    sc.scrollTop = sc.scrollHeight;
    const current = () => S.previewOutbox === outbox && sessionKey(currentSession()) === key;
    try {
      await sendSessionText(s, text, item);
      finishOutgoing(outbox, item);
      if (!current()) return;
      renderOutgoing($("pv-outbox"), outbox, true);
      if (outbox.includes(item)) loadPreview(s, true, true);
    } catch (err) {
      if (item.confirmed && (!err.httpStatus || err.httpStatus >= 500)) return;
      finishOutgoing(outbox, item, true);
      if (current()) {
        renderOutgoing($("pv-outbox"), outbox, true);
        if (err.code !== "delivery_unknown" && err.code !== "text_staged" && S.sendOpen === key && !input.value) input.value = text;
      }
      if (S.snap) flash(err.message, true);
    }
  });

  $("send-int-btn").addEventListener("click", async () => {
    const s = currentSession();
    if (!canInteractSession(s) || S.sendOpen !== sessionKey(s)) return;
    try {
      await api(sessionPath(s, "/send"), {
        method: "POST", progress: "Interrupting Session…",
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
    const prevFocus = S.focus;
    S.focus = "sessions";
    if (S.selCol === ci && prevFocus === "sessions") {
      sortBySelectedCol();
    } else if (prevFocus === "sessions") {
      selectColDelta(ci - S.selCol);
    } else {
      S.selCol = ci;
      render();
    }
  });
  $("col-header").addEventListener("pointerdown", (e) => {
    const sep = e.target.closest(".col-h-sep[data-resize-col]");
    if (sep) startColResize(e, Number(sep.dataset.resizeCol));
  });
  $("col-header").addEventListener("dblclick", (e) => {
    const sep = e.target.closest(".col-h-sep[data-resize-col]");
    if (!sep) return;
    e.preventDefault();
    e.stopPropagation();
    const now = Date.now();
    if (now - lastEdgeSnapAt > 120) {
      lastEdgeSnapAt = now;
      lastEdgeClick = { target: "", at: 0 };
      snapColWidth(Number(sep.dataset.resizeCol));
    }
  });

  $("preview-area").addEventListener("click", (e) => {
    if (!e.target.closest("#pv-head-host, #preview-scroll")) return;
    const pv = currentSession();
    const enterBtn = e.target.closest("#pv-enter-btn");
    if (enterBtn) { activateSessionEnter(); return; }
    const focusHostBtn = e.target.closest("#pv-focus-host-btn");
    if (focusHostBtn) { if (pv) focusHostSession(pv); return; }
    const forkBtn = e.target.closest("#pv-fork-btn");
    if (forkBtn) { if (pv) openForkSessionModal(pv); return; }
    const yoloBtn = e.target.closest("#pv-yolo-btn");
    if (yoloBtn) { toggleYoloCurrent(); return; }
    const renameBtn = e.target.closest("#pv-rename-btn");
    if (renameBtn) { if (pv) openRenameSessionModal(pv); return; }
    const tagBtn = e.target.closest("#pv-tag-btn");
    if (tagBtn) { if (pv) openTagSessionModal([pv]); return; }
    const copyIdBtn = e.target.closest("#pv-copy-id-btn");
    if (copyIdBtn) { if (pv) yankSessionID(pv); return; }
    const argsBtn = e.target.closest("#pv-args-btn");
    if (argsBtn) { if (pv) openResumeArgsModal(pv); return; }
    const stopBtn = e.target.closest("#pv-stop-btn");
    if (stopBtn) { if (pv) confirmKillSelected([pv]); return; }
    if (e.target.closest("button, a")) return;
    if (S.focus !== "preview") { S.focus = "preview"; render(); }
  });

  $("preview-scroll")?.addEventListener("toggle", (ev) => {
    const det = ev.target;
    if (det?.open) {
      const sc = $("preview-scroll");
      hydrateMermaid(det, {
        scrollEl: sc,
        scopeId: `pv:${S.previewKey || "doc"}`,
        isPinnedBottom: () => sc.scrollTop + sc.clientHeight >= sc.scrollHeight - 24,
      });
    }
  }, true);

  document.addEventListener("keydown", (e) => {
    if (e.key !== "Enter" && e.key !== " ") return;
    const stage = e.target?.closest?.('.md-mermaid-stage[data-mermaid-stage="1"]');
    if (!stage || e.target.closest("a[href]")) return;
    e.preventDefault();
    e.stopPropagation();
    const lb = collectMermaidLightboxItems(stage.closest(".md-mermaid-block"));
    if (lb) openMediaLightbox(lb.items, lb.index);
  });

  document.addEventListener("click", async (e) => {
    const mermaidToggle = e.target.closest('.md-mermaid-toggle[data-mermaid-toggle="1"]');
    if (mermaidToggle) {
      e.stopPropagation();
      toggleMermaidBlockView(mermaidToggle.closest(".md-mermaid-block"));
      return;
    }
    const mermaidExpand = e.target.closest('.md-mermaid-expand[data-mermaid-expand="1"]');
    if (mermaidExpand) {
      e.stopPropagation();
      const lb = collectMermaidLightboxItems(mermaidExpand.closest(".md-mermaid-block"));
      if (lb) openMediaLightbox(lb.items, lb.index);
      return;
    }
    const mermaidStage = e.target.closest('.md-mermaid-stage[data-mermaid-stage="1"]');
    if (mermaidStage && !e.target.closest("a[href]")) {
      const sel = typeof window !== "undefined" && window.getSelection ? window.getSelection().toString() : "";
      if (!sel) {
        e.stopPropagation();
        const lb = collectMermaidLightboxItems(mermaidStage.closest(".md-mermaid-block"));
        if (lb) openMediaLightbox(lb.items, lb.index);
        return;
      }
    }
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
    const mediaTrigger = e.target.closest("[data-media-open=\"1\"]");
    if (mediaTrigger) {
      e.stopPropagation();
      const scope = mediaTrigger.closest(".surf-stream, #preview-scroll, .surf-attach-strip, .surf-live-guts") || mediaTrigger;
      // External URLs require a deliberate tap on that particular link, not
      // just browsing to the next item in a local gallery.
      const all = /^https?:/i.test(mediaTrigger.dataset.mediaSrc) ? [mediaTrigger]
        : Array.from(scope.querySelectorAll('[data-media-open="1"]')).filter(el => el.dataset.mediaSrc && !/^https?:/i.test(el.dataset.mediaSrc));
      const indexByKey = new Map();
      const items = [];
      for (const el of all) {
        const key = `${el.dataset.mediaSrc}|${el.dataset.mediaPath || ""}`;
        // Only reuse a decoded local thumbnail of this exact file. A
        // linked poster may intentionally open a different destination.
        const img = el.querySelector("img");
        const thumbnail = img?.naturalWidth && img.getAttribute("src") === el.dataset.mediaSrc + "&thumbnail=1" ? img.src : "";
        if (indexByKey.has(key)) {
          if (thumbnail) items[indexByKey.get(key)].thumbnail = thumbnail;
          continue;
        }
        indexByKey.set(key, items.length);
        items.push({
          src: el.dataset.mediaSrc || "",
          thumbnail,
          path: el.dataset.mediaPath || "",
          kind: el.dataset.mediaKind || "image",
          name: el.dataset.mediaName || "Preview",
        });
      }
      const clickedKey = `${mediaTrigger.dataset.mediaSrc || ""}|${mediaTrigger.dataset.mediaPath || ""}`;
      let startIdx = indexByKey.has(clickedKey) ? indexByKey.get(clickedKey) : 0;
      if (!items.length) {
        items.push({
          src: mediaTrigger.dataset.mediaSrc || "",
          path: mediaTrigger.dataset.mediaPath || "",
          kind: mediaTrigger.dataset.mediaKind || "image",
          name: mediaTrigger.dataset.mediaName || "Preview",
        });
        startIdx = 0;
      }
      openMediaLightbox(items, startIdx);
      return;
    }
    const fileChip = e.target.closest("[data-copy-path]");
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

  document.addEventListener("error", (e) => {
    const el = e.target;
    if (!el || !el.tagName) return;
    const tag = el.tagName.toUpperCase();
    if (tag !== "IMG" && tag !== "VIDEO" && tag !== "AUDIO") return;
    if (el.closest?.(".lb-stage")) {
      if (el.matches(".lb-preview")) el.remove();
      return;
    }
    const thumb = el.closest?.(".md-inline-media, .media-thumb-btn");
    if (thumb) {
      // A missing poster or a transient relay failure must not destroy the
      // original link. Opening it retries the full file, not the thumbnail.
      thumb.className = "md-file-link md-media-link";
      thumb.textContent = `Open ${thumb.dataset.mediaName || "media"}`;
      thumb.title = "Thumbnail unavailable. Open preview";
      return;
    }
    const card = el.closest?.("[data-media-card=\"1\"]");
    if (card) {
      const gallery = card.parentElement;
      const p = card.dataset.mediaPath || card.querySelector("[data-copy-path]")?.dataset.copyPath || "";
      const name = card.dataset.mediaName || p.split(/[\\/]/).filter(Boolean).pop() || p;
      const turnBody = card.closest(".pv-turn-body, .surf-output, .surf-prompt-body");
      const alreadyHasChip = !!(p && turnBody && Array.from(turnBody.querySelectorAll(".md-file-link[data-copy-path]")).some((n) => n.dataset.copyPath === p));
      if (p && !alreadyHasChip) {
        const fallback = document.createElement("button");
        fallback.type = "button";
        fallback.className = "md-file-link";
        fallback.dataset.copyPath = p;
        fallback.title = `Click to copy path: ${p}`;
        fallback.textContent = name;
        card.replaceWith(fallback);
      } else {
        card.remove();
        if (gallery && gallery.classList.contains("media-gallery") && !gallery.children.length) {
          gallery.remove();
        }
      }
    }
  }, true);

  const termOverlay = $("term-overlay");
  if (termOverlay) {
    termOverlay.addEventListener("dragover", (e) => {
      if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files")) e.preventDefault();
    });
    termOverlay.addEventListener("drop", (e) => {
      if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files")) e.preventDefault();
    });
  }

  // Pointer & double-click deferral: prevent live SSE updates from detaching or
  // re-sorting DOM rows while a pointer is pressed or mid double-click.

  window.addEventListener("pointerdown", (e) => {
    if (e.button === 0) {
      S.pointerDown = true;
      listDownPt = { x: e.clientX, y: e.clientY };
    }
  }, true);
  const releasePointer = (e) => {
    if (!S.pointerDown) return;
    S.pointerDown = false;
    // Don't let a queued SSE render replace a touched control between
    // pointerup and the browser's synthesized click. Never delay the click.
    if (e.pointerType === "touch" && e.type === "pointerup") S.pointerHoldUntil = Date.now() + 64;
    if (S.pendingRecompute) scheduleLiveRecompute();
  };
  window.addEventListener("pointerup", releasePointer, true);
  window.addEventListener("pointercancel", releasePointer, true);
  window.addEventListener("blur", () => {
    S.pointerDown = false;
    S.pointerHoldUntil = 0;
    if (S.pendingRecompute) flushDeferredRecompute();
  });

  $("loc-drawer-backdrop")?.addEventListener("click", () => setMobileDrawer(false));
  $("loc-drawer-close")?.addEventListener("click", () => setMobileDrawer(false));
  $("list-connection")?.addEventListener("click", () => connectSSE());
  $("mobile-state").addEventListener("change", e => {
    const state = e.target.value;
    // A drawer search isn't a named scope. It must not keep an empty or
    // conflicting global selection active after the drawer closes.
    if (["all", "live", "empty"].includes(selectedLocRow().kind)) {
      S.locQuery = "";
      S.locSelectedKey = "__all__"; // recomputeRows syncs the global row with State.
    }
    S.stateFilter = state;
    S.marks.clear();
    S.visual = null;
    recomputeAndRender();
  });
  $("mobile-group").addEventListener("change", e => setGroup(e.target.value));
  $("mobile-sort").addEventListener("change", e => {
    const value = e.target.value;
    setSort(value.replace(/^-/, ""), value.startsWith("-"));
  });
  $("mobile-filter-pills")?.addEventListener("click", (e) => {
    if (e.target.closest("[data-toggle-panes]")) {
      toggleNonAgentPanes();
      return;
    }
    if (e.target.closest("[data-clear-mux]")) {
      S.muxFilter = "";
      S.marks.clear();
      S.visual = null;
      recomputeAndRender();
      return;
    }
    const hostBtn = e.target.closest(".mob-chip[data-mhost]");
    if (hostBtn) {
      const h = hostBtn.dataset.mhost || "";
      S.hostFilter = S.hostFilter === h ? "" : h;
      S.marks.clear();
      S.visual = null;
      recomputeAndRender();
    }
  });
  $("mobile-search-input")?.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      e.preventDefault();
      S.mobSearchOpen = false;
      e.target.value = "";
      e.target.blur();
      clearFilter();
      return;
    }
    if (e.key !== "Enter" || e.isComposing) return;
    e.stopPropagation();
    e.target.blur();
  });
  $("mobile-search-mode")?.addEventListener("click", () => {
    S.mobSearchMode = S.mobSearchMode === "search" ? "filter" : "search";
    if (S.query.trim()) {
      S.committedMode = S.mobSearchMode;
      S.mode = "normal";
      if (S.mobSearchMode === "search") runTranscriptSearch(S.query);
      else {
        resetSearch();
        recomputeAndRender();
      }
    } else {
      recomputeAndRender();
    }
    $("mobile-search-input")?.focus();
  });
  $("mobile-search-input")?.addEventListener("input", (e) => {
    S.query = e.target.value;
    const trimmed = S.query.trim();
    S.committedMode = trimmed ? S.mobSearchMode : "";
    S.mode = "normal";
    const clr = $("mobile-search-clear");
    if (clr) clr.hidden = !S.query;
    if (trimmed && S.mobSearchMode === "search") {
      runTranscriptSearch(S.query);
    } else {
      resetSearch();
      recomputeAndRender();
    }
  });
  $("mobile-search-clear")?.addEventListener("click", () => {
    const inp = $("mobile-search-input");
    if (inp) inp.value = "";
    S.mobSearchOpen = false;
    S.mobSearchMode = "filter";
    clearFilter();
  });

  let lastSwipeTap;
  $("sessions-list").addEventListener("click", (e) => {
    // When a swiped card disappears, a second tap at the same spot would
    // land on a different Session. Leave other rows and keyboard input alone.
    const swipe = e.target.closest("[data-swipe]");
    if (e.detail && lastSwipeTap && e.timeStamp - lastSwipeTap.at < 350 &&
        Math.hypot(e.clientX - lastSwipeTap.x, e.clientY - lastSwipeTap.y) < 24) return;
    if (swipe) {
      const key = swipe.closest("[data-swipe-key]").dataset.swipeKey;
      const session = S.snap?.sessions?.find(item => sessionKey(item) === key);
      if (swipe.disabled || S.mobSelectMode || !canMutateSession(session)) return;
      if (e.detail) lastSwipeTap = { at: e.timeStamp, x: e.clientX, y: e.clientY };
      const action = swipe.dataset.swipe;
      if (action !== "archive") swipe.closest(".sess-card").scrollLeft = 0;
      if (action === "rename") openRenameSessionModal(session);
      if (action === "copy-id") yankSessionID(session);
      if (action === "yolo") toggleYoloBySession(session, swipe.dataset.mode);
      if (action === "archive") archiveSessions([{ s: session, nextArchived: swipe.dataset.archiveValue === "true" }]);
      return;
    }
    const mobActBtn = e.target.closest(".mob-card-more[data-mob-act]");
    if (mobActBtn) {
      e.stopPropagation();
      openMobileSessionActions(Number(mobActBtn.dataset.mobAct));
      return;
    }
    const open = e.target.closest("[data-session-open]");
    if (e.target.closest("button") && !open) return;
    if (e.detail && wasDragSelect(e)) return;
    const rowEl = e.target.closest("[data-ri]");
    if (!rowEl) return;
    const ri = Number(rowEl.dataset.ri);
    const row = S.rows[ri];
    if (open && sessionKey(row?.s) !== open.dataset.sessionOpen) return;
    const rowKey = rowEl.dataset.rowKey || String(ri);
    const now = Date.now();
    const alreadySelected = ri === S.cursor && (!row || row.kind !== "session" || sessionKey(row.s) === S.selectedSessionKey);
    const isDouble = S.lastSessClick.key === rowKey && (now - S.lastSessClick.at) < 550;
    S.focus = "sessions";
    if (isMobile() && S.mobSelectMode && row && row.kind === "session") {
      const k = sessionKey(row.s);
      if (S.marks.has(k)) S.marks.delete(k);
      else S.marks.add(k);
      moveSessionCursor(ri, true);
      return;
    }
    if (!isMobile() && (e.metaKey || e.ctrlKey) && row && row.kind === "session") {
      const k = sessionKey(row.s);
      if (S.marks.has(k)) S.marks.delete(k);
      else S.marks.add(k);
      moveSessionCursor(ri, false, true);
      render();
      return;
    }
    if (!isMobile() && e.shiftKey && row && row.kind === "session") {
      const lo = Math.min(S.cursor, ri);
      const hi = Math.max(S.cursor, ri);
      for (let i = lo; i <= hi; i++) {
        if (S.rows[i]?.kind === "session" && S.rows[i].s) S.marks.add(sessionKey(S.rows[i].s));
      }
      moveSessionCursor(ri, false, true);
      render();
      return;
    }
    if (isMobile() && open && row?.kind === "session") {
      S.selectedSessionKey = sessionKey(row.s);
      S.cursor = ri;
      S.pointerHoldUntil = 0;
      openSessionWorkspace(row.s);
      return;
    }
    if (isMobile() || alreadySelected || isDouble) {
      S.lastSessClick = { key: "", at: 0 };
      S.pointerHoldUntil = 0;
      try { window.getSelection()?.removeAllRanges(); } catch {}
      moveSessionCursor(ri, false, true);
      activateSessionEnter();
      return;
    }
    S.lastSessClick = { key: rowKey, at: now };
    S.pointerHoldUntil = now + 520;
    moveSessionCursor(ri, false, true);
  });

  $("locations-list").addEventListener("click", (e) => {
    const locActBtn = e.target.closest(".loc-more-btn[data-loc-act]");
    if (locActBtn) {
      e.stopPropagation();
      openLocationActionsModal(Number(locActBtn.dataset.locAct));
      return;
    }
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
    if (row && row.kind === "group" && row.groupKey) {
      S.focus = "locations";
      if (row.key !== S.locSelectedKey) {
        S.marks.clear();
        S.visual = null;
        S.forceScrollCursor = true;
      }
      S.locSelectedKey = row.key;
      S.forceScrollLoc = true;
      toggleLocGroupFold(row.groupKey);
      return;
    }
    const locKey = (row && row.key) || String(idx);
    const now = Date.now();
    const isDouble = S.lastLocClick.key === locKey && (now - S.lastLocClick.at) < 550;
    S.focus = "locations";
    if (isMobile()) {
      selectLocByIndex(idx);
      setMobileDrawer(false);
      if (row && row.kind === "target" && row.live && row.loc.shell_only) {
        activateLocationEnter();
      } else if (row && (row.kind === "parent" || row.kind === "target")) {
        const hiddenWorkers = row.kind === "target" && (S.stateFilter === "All" || S.stateFilter === "Live") && S.scopeCounts.Subagents;
        const empty = !S.rows.some(x => x.kind === "session") && (S.stateFilter !== "All" || S.query || S.scopeCounts.Subagents);
        if (hiddenWorkers || empty) {
          S.stateFilter = "All";
          clearFilter({ enterLocation: true });
        }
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

  let modalBackdropDown = false;
  $("modal-backdrop").addEventListener("mousedown", (e) => {
    modalBackdropDown = e.target === $("modal-backdrop");
  });
  $("modal-backdrop").addEventListener("click", (e) => {
    const sel = String(window.getSelection?.() || "");
    if (modalBackdropDown && e.target === $("modal-backdrop") && !sel) closeModal();
    modalBackdropDown = false;
  });

  // Pause auto-dismiss while hovering over error toasts or the status footer so users can copy text.
  for (const el of [$("flash-error"), $("footer-bar")]) {
    el?.addEventListener("mouseenter", () => { S.flashHover = true; });
    el?.addEventListener("mouseleave", () => { S.flashHover = false; });
  }

  // Auth form

  setInterval(() => {
    if (document.hidden || !$("auth-gate").hidden) return;
    const root = S.target ? $("term-overlay") : $("shell");
    if (!root) return;
    const nodes = root.querySelectorAll(".spin-glyph");
    if (!nodes.length) return;
    S.frame = (S.frame + 1) % SPINNER.length;
    const glyph = SPINNER[S.frame];
    for (let i = 0; i < nodes.length; i++) nodes[i].textContent = glyph;
  }, 80);

  // A send can reach the transcript before a working-state event arrives.
  setInterval(() => {
    if (document.hidden || isMobile() || !S.snap || !$("auth-gate").hidden || S.target) return;
    const cur = currentSession();
    if (cur && cur.state === "live" && (cur.activity === "working" || S.previewOutbox.length)) {
      loadPreview(cur, true, true);
    }
  }, 1500);
}


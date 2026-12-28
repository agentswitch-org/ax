import { $, S, SPINNER, activeThemeProfile, allows, applyHighlight, autoSizeTextarea, ax, axVersion, canInteractSession, canMutateLocalSession, cellPlainText, costStr, displayName, esc, flash, focusedInspection, formatTurnStamp, harnessClass, hasSessionCtx, humanTok, interruptSession, isFocusedInspectionStale, isMobile, isNonAgentPane, isSendPending, isStatelessGateway, isUncertainSendErr, markFocusedInspectionStale, patchKeyedList, renderMarkdown, rexLabel, sendSessionText, sessionArchived, sessionModelLabel, sessionRouteURL, settingsIconSVG, statusHTML, syncBrowserURL, targetRouteURL, tildeTail, turnsSignature, yoloIconSVG, yoloPendingLabel, yoloPendingMode } from "./state.js";
import { canPinRunInput, inspectionAllows, matchesInspection, preferredTarget, requiresPinnedRunInput, sessionHost, sessionID, sessionKey } from "./client-api.js";
import { canFocusHost, managedPane as isManagedPane, managedSession, paneSessionKey, serializeLocation, stoppedAgent, stripCompositeJS, terminalMode, terminalRoute, terminalUnavailable } from "./client-session.js";
import { isTransientFetchErr } from "./client.js";
import { acknowledgeSession, focusHostSession, goToTarget, refreshSnapshot, restoreTarget, sessionIndicatorHTML, syncSpinGlyphs, toggleArchiveSelected, toggleYoloBySession, turnErrorHTML, yankSessionID } from "./sessions.js";
import { connectSSE, flushDeferredRecompute, startDrag } from "./events.js";
import { beginOutgoing, finishOutgoing, reconcileOutgoing, renderOutgoing } from "./outbox.js";
import { openChatStream, renderChatTail } from "./chat-live.js";
import { renderPermission } from "./chat-permission.js";
import { runAction } from "./actions.js";
import { localHistory, locationMuxName, rexHistory } from "./locations.js";
import { canSetProject, closeModal, confirmKillSelected, openClientsModal, openForkSessionModal, openMoveSessionModal, openProjectModal, openRenameSessionModal, openSettingsModal, openTagSessionModal, showModal } from "./modals.js";
import { hydrateMermaid } from "./diagrams.js";
import { SharedDraft, changeDraftOwner, claimPromptInput } from "./drafts.js";

export function xtermTheme() {
  const prof = activeThemeProfile();
  const useProfile = prof && prof.appearance !== "light";
  const d = useProfile ? (prof.colors || {}) : {};
  const bg = (prof && prof.colors && prof.colors.pty_bg) || "#0a0c10";
  return {
    background: bg,
    foreground: d.fg || "#dce2ec",
    cursor: d.accent || "#b2e986",
    selectionBackground: "#263628",
    black: "#131720",
    red: d.red || "#f47272",
    green: d.green || "#52d282",
    yellow: d.yellow || "#f2c464",
    blue: d.h_opencode || "#7cb9f2",
    magenta: d.magenta || "#cfa3ff",
    cyan: d.h_agy || "#62d8cf",
    white: d.fg || "#dce2ec",
    brightBlack: "#5a6475",
    brightRed: "#ff9999",
    brightGreen: d.accent || "#b2e986",
    brightYellow: "#fde08d",
    brightBlue: "#9cd0ff",
    brightMagenta: "#e2c2ff",
    brightCyan: "#8ef0e8",
    brightWhite: d.bright || "#f5f7fa",
  };
}

export function applyTermTheme() {
  const th = xtermTheme();
  if (S.target && S.target.ptyMap) {
    Object.values(S.target.ptyMap).forEach((p) => {
      if (p && p.xterm) p.xterm.options.theme = th;
    });
  }
}

export function paneSession(pane) {
  const key = paneSessionKey(pane);
  if (!key) return null;
  const source = S.target?.dormantSession;
  return S.snap?.sessions?.find(s => sessionKey(s) === key) || pane.session ||
    (sessionKey(source) === key ? source : { id: sessionID({ key }), host: sessionHost({ key }), key });
}

export function targetPaneById(paneId) {
  const T = S.target;
  if (!T || !T.layout || !T.layout.panes) return null;
  return T.layout.panes.find((p) => p.pane_id === paneId) || null;
}

export function activeTargetPane() {
  const T = S.target;
  if (!T || !T.layout || !T.layout.panes || !T.layout.panes.length) return null;
  return targetPaneById(T.activePaneId) || T.layout.panes.find((p) => p.active) || T.layout.panes[0];
}

function managedPane(pane, layout = S.target?.layout, sess = paneSession(pane)) {
  return isManagedPane(pane, layout, sess);
}

// Layout changes can resize, swap or reveal a neighbor, even if the
// active pane is a shell. Exact shell streams remain independent.
function hasManagedClient(layout) {
  return layout?.managed || layout?.panes?.some(p => managedPane(p, layout));
}

function terminalLabel(pane = activeTargetPane()) {
  return terminalMode(pane, S.target?.layout, paneSession(pane)) === "screen" ? "Screen" : "PTY";
}

function terminalAccess() {
  return { readOnly: S.readOnly, terminalEnabled: S.terminalEnabled, relayTerminalEnabled: S.relayTerminalEnabled,
    stateless: isStatelessGateway() };
}

function ptyUnavailable(pane = activeTargetPane()) {
  const sess = paneSession(pane);
  return terminalUnavailable(pane, S.target?.layout, sess, terminalAccess(), focusedInspection(sess));
}

function pinnedTerminal(pane) {
  const mode = terminalMode(pane, S.target.layout, paneSession(pane));
  return mode === "managed" || mode === "screen";
}

function hasViewChoice(pane) {
  return pane && (pane.kind === "agent" || !!pane.session_id);
}

export function effectivePaneMode(pane) {
  const T = S.target;
  if (!pane || T?.openingSession || ptyUnavailable(pane)) return "surface";
  if (T && T.paneModes && T.paneModes[pane.pane_id]) {
    return T.paneModes[pane.pane_id];
  }
  if (pane.kind === "shell") return "pty";
  return "surface";
}

export function clearTargetPrefix() {
  const T = S.target;
  if (!T) return;
  clearTimeout(T.prefixTimer);
  T.prefixTimer = null;
  if (T.prefix) {
    T.prefix = false;
    renderTargetBar();
  }
}

export function disposePanePTY(paneId) {
  const T = S.target;
  if (!T || !T.ptyMap || !T.ptyMap[paneId]) return;
  const st = T.ptyMap[paneId];
  delete T.ptyMap[paneId];
  clearTimeout(st.reconnectTimer);
  clearTimeout(st.connectTimer);
  if (st.roRaf) cancelAnimationFrame(st.roRaf);
  try { if (st.cleanupMouse) st.cleanupMouse(); } catch {}
  try { if (st.ro) st.ro.disconnect(); } catch {}
  try { st.ws?.close(); } catch {}
  try { st.xterm.dispose(); } catch {}
}

export function syncTargetURL(replace = true) {
  const T = S.target;
  if (!T || !T.layout) return;
  const ap = activeTargetPane();
  const loc = T.layout.location;
  const isLiveTarget = !!(T.layout.live && T.layout.controllable && loc && loc.session_id && loc.window_id);
  const sess = isLiveTarget ? paneSession(ap) : (paneSession(ap) || T.dormantSession);
  if (sess && sessionKey(sess)) {
    const mode = ap ? effectivePaneMode(ap) : "surface";
    syncBrowserURL(sessionRouteURL(sess, mode === "pty" ? "pty" : ""), replace);
    return;
  }
  if (loc && loc.session_id && loc.window_id) {
    syncBrowserURL(targetRouteURL(loc, T.activePaneId || ""), replace);
  }
}

function revokeBlobList(list) {
  if (!Array.isArray(list)) return;
  for (const att of list) {
    if (att && att.blobURL) {
      try { URL.revokeObjectURL(att.blobURL); } catch {}
    }
  }
}

function revokeAttachmentBlobs(st) {
  if (!st || !Array.isArray(st.attachments)) return;
  for (const draft of st.failedDrafts || []) revokeBlobList(draft.attachments);
  st.failedDrafts = [];
  revokeBlobList(st.attachments);
  st.attachments = [];
}

function quotePathForPrompt(p) {
  const s = String(p || "").replace(/[\x00-\x1f\x7f]/g, "");
  if (!s) return "";
  if (/^[A-Za-z0-9_./:@+-]+$/.test(s)) return s;
  return "'" + s.replace(/'/g, "'\\''") + "'";
}

function humanBytes(n) {
  if (!n || n < 1024) return `${n || 0} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MB`;
}

const targetLayoutCache = new Map();
const recentChats = new Map();
const drafts = new Map();
const activeUploadControllers = new Set();
let layoutRequest;

// An active-only stream drops archived rows. The Target may hold its own
// Session objects, so update those before paneSession falls back to them.
export function syncTargetArchive(key, archived) {
  const update = s => { if (s && sessionKey(s) === key) s.archived = archived; };
  update(S.target?.dormantSession);
  for (const layout of [S.target?.layout, ...targetLayoutCache.values()]) {
    for (const pane of layout?.panes || []) update(pane.session);
  }
}

function disposeConversationState(st) {
  if (!st) return;
  cancelTurnRead(st);
  st.draftSync?.dispose();
  st.draftSync = null;
  for (const job of st.uploads || []) {
    job.controller?.abort();
  }
  st.uploads = [];
  for (const sub of st.uploadSends || []) {
    for (const job of sub.jobs || []) job.controller?.abort();
  }
  st.uploadSends = [];
  st.uploadError = "";
  st.draft = "";
  st.outbox = [];
  st.response = null;
  revokeAttachmentBlobs(st);
}

export function clearConversationCache() {
  for (const ctrl of Array.from(activeUploadControllers)) {
    try { ctrl.abort(); } catch {}
  }
  activeUploadControllers.clear();
  for (const st of Object.values(S.target?.paneTurns || {})) {
    disposeConversationState(st);
  }
  for (const st of recentChats.values()) {
    disposeConversationState(st);
  }
  recentChats.clear();
  drafts.clear();
  targetLayoutCache.clear();
  S.pickerPosition = null;
}

function cancelTurnRead(st) {
  if (!st) return;
  clearTimeout(st.eventTimer);
  st.eventTimer = null;
  st.refreshPending = false;
  st.freshPending = false;
  st.readController?.abort();
  st.readController = null;
  st.reqSeq++;
  st.inFlight = false;
  st.loading = false;
}

function parkConversation(st, tile) {
  if (!st) return;
  cancelTurnRead(st);
  if (!st.key) return;
  const sc = tile?.querySelector(".surf-scroll");
  if (sc?.clientHeight) st.scrollTop = sc.scrollTop;
  if (st.draftSync) {
    st.draftSync.view = null;
    st.draftSync.sync();
  } else if (st.draft) drafts.set(st.key, st.draft);
  else drafts.delete(st.key);
  st.pendingVisit = null;
  st.sig = "";
  st.statusSig = "";
  st.error = "";
  recentChats.delete(st.key);
  recentChats.set(st.key, st);
  while (recentChats.size > 6) {
    const oldest = Array.from(recentChats.keys()).find(key => {
      const chat = recentChats.get(key);
      return !chat.draftSync?.pending && !chat.attachments.length && !chat.uploadSends.length && !chat.sendTail && !chat.uploads.length && !chat.failedDrafts?.length && !chat.outbox.some(m => m.sending);
    });
    if (!oldest) break;
    recentChats.get(oldest).draftSync?.dispose();
    revokeAttachmentBlobs(recentChats.get(oldest));
    recentChats.delete(oldest);
  }
}

function rememberPickerPosition(key) {
  const sc = $("table-scroll");
  if (!isMobile() || !sc || S.target) return;
  const row = $("sessions-list")?._keyedMap?.get("m:s:" + key);
  const offset = row?.getBoundingClientRect?.().top;
  const restoreFocus = row?.querySelector("[data-session-open]:focus-visible") != null;
  S.pickerPosition = { key, offset, top: sc.scrollTop, restoreFocus };
}

function restorePickerPosition() {
  const saved = S.pickerPosition;
  S.pickerPosition = null;
  if (!saved || !isMobile()) return;
  const sc = $("table-scroll");
  const row = $("sessions-list")?._keyedMap?.get("m:s:" + saved.key);
  if (!sc) return;
  if (row && Number.isFinite(saved.offset)) {
    sc.scrollTop += row.getBoundingClientRect().top - saved.offset;
  } else {
    sc.scrollTop = saved.top;
  }
  if (saved.restoreFocus) row?.querySelector("[data-session-open]")?.focus?.({ preventScroll: true });
}

function visiblePane(pane) {
  const T = S.target;
  return T && !document.hidden && (!(isMobile() || T.layout.zoomed) || pane.pane_id === T.activePaneId);
}

function stopChat(T) {
  const chat = T.chat;
  if (!chat) return;
  chat.close();
  chat.st.chat = T.chat = null;
  const pane = targetPaneById(chat.pid);
  if (pane && T.tileEls[chat.pid]?.querySelector(".surf-wrap") && effectivePaneMode(pane) === "surface" &&
      T.paneTurns[chat.pid] === chat.st && sessionKey(paneSession(pane)) === chat.key) renderPaneSurface(pane);
}

// One check per focused live owner, not per row or polling tick. The chat,
// history, editor and private draft recovery all start independently.
function clearInspection(T) {
  T.inspection?.controller.abort();
  T.inspection = null;
}

function syncInspection(T) {
  const pane = activeTargetPane(), s = paneSession(pane);
  if (T.suspended || T.openingSession || !T.layout.live || document.hidden || S.readOnly ||
      pane?.kind !== "agent" || s?.state !== "live" || isNonAgentPane(s) || !sessionKey(s)) {
    clearInspection(T);
    return;
  }
  const prev = T.inspection, key = sessionKey(s), run = s.managed_run_id, pid = pane.pane_id;
  if (prev && prev.key === key && prev.run === run && prev.pid === pid && prev.epoch === S.authEpoch &&
      prev.location === s.location_key && prev.observed === s.observed_only) return;
  clearInspection(T);
  const controller = new AbortController();
  const check = T.inspection = { key, run, pid, controller, epoch: S.authEpoch, location: s.location_key, observed: s.observed_only, stale: false, unsupported: false, failed: false };
  const current = () => {
    if (S.target !== T || T.inspection !== check || check.epoch !== S.authEpoch || check.stale ||
        T.activePaneId !== pid || controller.signal.aborted) return false;
    const row = paneSession(activeTargetPane());
    return sessionKey(row) === key && row.managed_run_id === run && row.state === "live" &&
      row.location_key === check.location && row.observed_only === check.observed;
  };
  check.pending = ax.inspect(s, { signal: controller.signal, timeoutMs: 8000, scope: S.authIdentity?.draft_scope });
  check.pending.then(info => {
    check.pending = null;
    if (!current()) return;
    const active = activeTargetPane(), session = paneSession(active);
    if (!matchesInspection(session, info)) {
      check.stale = true;
      check.info = null;
      refreshTargetLayout(true);
      if (T.tileEls[pid]) renderPaneFoot(T.tileEls[pid], active, effectivePaneMode(active), T.layout.panes.length);
      renderTargetBar();
      return;
    }
    // A permission challenge belongs only to the waiting prompt, not the
    // general capability cache that survives a stream reconnect.
    const { prompt, ...capabilities } = info;
    check.info = capabilities;
    check.stale = false;
    check.unsupported = false;
    check.failed = false;
    // The first native report can arrive after the broker is visible. Keep
    // the editor and draft mounted; Retry must obtain fresh input evidence.
    check.retryable = requiresPinnedRunInput(session) && !session.observed_only && !info.observed_only &&
      !info.non_agent && !canPinRunInput(info, "send");
    syncChat(T);
    T.paneTurns[pid]?.draftSync?.paint();
    if (T.ptyMap[pid] && ptyUnavailable(active)) {
      disposePanePTY(pid);
      delete T.paneModes[pid];
      renderTargetCanvas();
      syncTargetURL(true);
    } else {
      if (effectivePaneMode(active) === "surface") renderPaneSurface(active);
      if (T.tileEls[pid]) renderPaneFoot(T.tileEls[pid], active, effectivePaneMode(active), T.layout.panes.length);
      renderTargetBar();
    }
  }, err => {
    check.pending = null;
    if (!current()) return;
    // Old gateways may not implement inspection (404). Keep legacy actions there,
    // but fail closed on changed owners or unexpected inspection failures.
    if (err?.code === "session_changed") {
      check.stale = true;
      check.info = null;
      refreshTargetLayout(true);
      const active = activeTargetPane();
      if (active && T.tileEls[pid]) renderPaneFoot(T.tileEls[pid], active, effectivePaneMode(active), T.layout.panes.length);
      renderTargetBar();
      return;
    }
    check.unsupported = err?.httpStatus === 404;
    check.failed = !check.unsupported;
    if (requiresPinnedRunInput(s) && !s.observed_only) {
      check.retryable = true;
      const active = activeTargetPane();
      if (effectivePaneMode(active) === "surface") renderPaneSurface(active);
      renderTargetBar();
    }
  });
}

function syncChat(T) {
  const pane = activeTargetPane();
  const sess = paneSession(pane);
  const pid = pane?.pane_id;
  const run = sess?.managed_run_id || "";
  const info = focusedInspection(sess);
  const eventsAllowed = !isFocusedInspectionStale(sess) && (!info || inspectionAllows(info, "events"));
  const eligible = ax.supportsEvents && eventsAllowed && !T.suspended && !T.openingSession &&
    pane?.session_id && pane.kind === "agent" && visiblePane(pane) && effectivePaneMode(pane) === "surface" &&
    sess?.state === "live" && !isNonAgentPane(sess) && (!managedPane(pane) ||
      (run && T.layout.live && run === pane.session?.managed_run_id));
  const st = eligible && ensurePaneTurnState(pane);
  if (T.chat) {
    if (T.chat.pid === pid && T.chat.st === st && T.chat.key === st.key && T.chat.run === run) return;
    stopChat(T);
  }
  if (!st) return;
  const chat = openChatStream(sess, st, {
    current() {
      const p = activeTargetPane(), s = paneSession(p);
      return S.target === T && T.chat === chat && p?.pane_id === pid && T.paneTurns[pid] === st &&
        visiblePane(p) && effectivePaneMode(p) === "surface" && s?.state === "live" &&
        sessionKey(s) === chat.key && (s.managed_run_id || "") === run;
    },
    refresh(fresh) {
      if (fresh) st.freshPending = true;
      schedulePaneUpdate(targetPaneById(pid));
    },
    paint(statusChanged) {
      const wrap = T.tileEls[pid]?.querySelector(".surf-wrap");
      if (!wrap) return;
      if (statusChanged) renderPaneSurface(targetPaneById(pid));
      else renderChatTail(wrap, st);
    },
  });
  chat.pid = pid;
  T.chat = st.chat = chat;
}

export function suspendWorkspace() {
  const T = S.target;
  if (T) {
    T.suspended = true;
    clearInspection(T);
    stopChat(T);
  }
  layoutRequest?.abort();
  if (!T) return;
  for (const st of Object.values(T.paneTurns)) {
    cancelTurnRead(st);
    st.draftSync?.sync(false, true);
  }
  closeTargetControlWS(T);
}

export function resumeWorkspace(restart = true) {
  const T = S.target;
  if (!T || document.hidden) return;
  T.suspended = false;
  if (restart) {
    layoutRequest?.abort();
    T.layoutRefreshing = null;
  }
  for (const pane of T.layout.panes || []) {
    if (!visiblePane(pane)) continue;
    const pid = pane.pane_id;
    if (effectivePaneMode(pane) === "surface" && pane.session_id) {
      const st = ensurePaneTurnState(pane);
      if (pid === T.activePaneId) st.draftSync?.sync(true);
      const missing = st.turns.length && !mountedHistory(T.tileEls[pid]?.querySelector(".surf-turns"));
      if (restart || missing) cancelTurnRead(st);
      if (missing) renderPaneSurface(pane);
      if (!st.inFlight && (restart || missing || !st.lastRead || Date.now() - st.lastRead > 1000)) {
        loadPaneTurns(pane, !st.turns.length, false, missing || !st.turns.length);
      }
    } else {
      const terminal = T.ptyMap[pid];
      if (terminal?.status === "closed" && !terminal.exited) terminal.reconnect();
    }
  }
  if (restart || T.layoutError) refreshTargetLayout(true);
  renderTargetBar();
}


function locCacheKey(loc) {
  if (!loc) return "";
  const s = serializeLocation(loc);
  if (!s.session_id || !s.window_id) return "";
  return `${s.instance || ""}|${s.session_id}|${s.window_id}`;
}

function cacheTargetLayout(layout) {
  // Opening a cached Rex layout would attach to stale blocks before the
  // service confirms the current occupants and server identity.
  if (!layout || layout.closed || !layout.controllable || layout.mux === "rex") return;
  const k = locCacheKey(layout.location);
  if (!k) return;
  targetLayoutCache.delete(k);
  if (hasManagedClient(layout)) return;
  targetLayoutCache.set(k, layout);
  while (targetLayoutCache.size > 24) {
    const oldest = targetLayoutCache.keys().next().value;
    targetLayoutCache.delete(oldest);
  }
}

function closeTargetControlWS(T) {
  const ctrl = T?.control;
  if (!ctrl) return;
  T.control = null;
  clearTimeout(ctrl.reconnectTimer);
  ctrl.channel?.close();
}

export function ensureTargetControlWS(T = S.target) {
  if (!T || document.hidden || S.readOnly) return null;
  const ctrl = T.control ??= { backoff: 350 };
  if (ctrl.channel?.active) return ctrl.channel;
  clearTimeout(ctrl.reconnectTimer);
  ctrl.channel?.close();
  try {
    ctrl.channel = ax.targetControl({
      opened() {
        if (S.target !== T || T.control !== ctrl) return ctrl.channel.close();
        ctrl.backoff = 350;
      },
      disconnected() {
        ctrl.channel = null;
        if (S.target !== T || T.control !== ctrl || S.readOnly || document.hidden || !T.layout.controllable) return;
        ctrl.reconnectTimer = setTimeout(() => {
          if (S.target === T && T.control === ctrl) ensureTargetControlWS(T);
        }, ctrl.backoff);
        ctrl.backoff = Math.min(4000, ctrl.backoff * 2);
      },
    });
    return ctrl.channel;
  } catch {
    return null;
  }
}

function callTargetActionAPI(T, body) {
  if (hasManagedClient(T.layout) && (body.action !== "focus_pane" || body.direction ||
      !body.pane_id || managedPane(targetPaneById(body.pane_id)))) {
    throw new Error("This Location contains a managed client. Open its Session in AX.");
  }
  return ax.targetAction(body, ensureTargetControlWS(T), () => S.target === T,
    () => flash("Location action not confirmed. Checking the layout before you retry.", true));
}

function callTargetLayoutAPI(T, loc) {
  return ax.readLayout(loc, T.control && ensureTargetControlWS(T), () => S.target === T);
}

export function closeWorkspace(reloadIfNeeded = true, opts = {}) {
  S.navGen++;
  layoutRequest?.abort();
  layoutRequest = null;
  const T = S.target;
  if (T) {
    stopResizeHold();
    clearInspection(T);
    stopChat(T);
    closeTargetControlWS(T);
    clearTimeout(T.prefixTimer);
    if (T.pollTimer) clearInterval(T.pollTimer);
    if (T.elapsedTimer) clearInterval(T.elapsedTimer);
    Object.entries(T.paneTurns || {}).forEach(([pid, st]) => {
      if (opts.discard) {
        const ta = T.tileEls?.[pid]?.querySelector?.(".surf-cmd-in");
        if (ta) ta.value = "";
        disposeConversationState(st);
      } else {
        parkConversation(st, T.tileEls[pid]);
      }
    });
    Object.keys(T.ptyMap || {}).forEach(disposePanePTY);
    Object.values(T.tileEls || {}).forEach((el) => {
      const sc = el.querySelector && el.querySelector(".surf-scroll");
      if (sc && sc._ro) { try { sc._ro.disconnect(); } catch {} }
      el.remove?.();
    });
    S.target = null;
  }
  $("target-canvas")?.querySelectorAll(".canvas-seam").forEach((el) => el.remove());
  const dragGuide = $("target-drag-guide");
  if (dragGuide) dragGuide.hidden = true;
  const badge = $("target-drag-badge");
  if (badge) badge.hidden = true;
  const whichKey = $("target-whichkey");
  if (whichKey) whichKey.hidden = true;
  const mps = $("mobile-pane-strip");
  if (mps) mps.hidden = true;
  const overlay = $("term-overlay");
  if (overlay) overlay.hidden = true;
  const shell = $("shell");
  if (shell) shell.inert = false;
  if (reloadIfNeeded && !opts.fromPopstate) {
    syncBrowserURL("/", false);
  }
  if (reloadIfNeeded) {
    if (S.pendingRecompute) flushDeferredRecompute(true);
    restorePickerPosition();
    if (!S.snap || S.conn !== "live" || !isMobile()) refreshSnapshot();
    if (S.needsReload) flash("AgentSwitch updated. Reload when you’re ready.");
  }
}

export function createTargetState(layout, opts = {}) {
  return {
    layout,
    activePaneId: opts.preferPaneId || layout.active_pane_id || (layout.panes[0] ? layout.panes[0].pane_id : ""),
    paneModes: opts.paneModes || {},
    paneTurns: {},
    ptyMap: {},
    tileEls: {},
    prefix: false,
    prefixTimer: null,
    modalChord: "", // "" | "root" | "pane" | "resize" | "target"
    resizeUntil: 0,
    resizeHold: null,
    resizeState: { inFlight: false, paneId: "", dx: 0, dy: 0, epoch: 0, gen: 0, predicted: true, lastLayout: null },
    resizeDirty: false,
    resumeKey: "",
    focusQueue: Promise.resolve(),
    pollTimer: null,
    elapsedTimer: null,
    layoutRefreshing: null,
    dormantSession: opts.dormantSession || null,
    termOpts: { yolo: !!opts.yolo, args: opts.args || "" },
    control: null,
  };
}

export async function openSessionWorkspace(s, opts = {}) {
  if (!s) return;
  const key = sessionKey(s);
  rememberPickerPosition(key);
  closeWorkspace(false);
  S.lastEntered = { kind: "session", key };
  try { sessionStorage.setItem("ax_last_entered_id", key); } catch {}

  // Immediate synthetic placeholder so opening feels instantaneous while the
  // real Target layout loads.
  const synthPaneId = managedSession(s) ? "managed:" + key : s.pane_id ? stripCompositeJS(s.pane_id) : ("dormant:" + key);
  const location = s.launch_location || (s.location_key && S.snap?.locations?.find(l => l.key === s.location_key));
  const synthLayout = {
    location: { session_id: "", window_id: "" },
    label: s.location_path || displayName(s),
    mux: s.mux || (location ? locationMuxName(location) : sessionHost(s) ? "" : S.snap?.mux),
    live: s.state === "live",
    managed: managedSession(s),
    controllable: false,
    window_width: 120,
    window_height: 40,
    zoomed: false,
    active_pane_id: synthPaneId,
    panes: [{
      pane_id: synthPaneId,
      left: 0, top: 0, width: 120, height: 40,
      active: true,
      cmd: s.cmd || s.harness || "",
      cwd: s.dir || "",
      title: displayName(s),
      kind: (isNonAgentPane(s) || s.harness === "shell") ? "shell" : "agent",
      session_id: key,
      harness: isNonAgentPane(s) ? "" : (s.harness || ""),
      session: s,
    }],
    siblings: [],
  };
  const T = createTargetState(synthLayout, {
    preferPaneId: synthPaneId,
    dormantSession: s,
    yolo: opts.yolo,
    args: opts.args,
  });
  // Don't open a socket from a route stub or cancel the initial owner lookup
  // when the user taps PTY before the real Target arrives.
  T.openingSession = { key, runID: s.managed_run_id, forceTerminal: opts.forceTerminal, fromURL: opts.fromURL };
  S.target = T;
  if (S.previewKey === key && S.previewTurns.length) {
    const st = ensurePaneTurnState(synthLayout.panes[0]);
    if (!st.turns.length && validHistory(S.previewTurns)) setPaneHistory(st, S.previewTurns.slice());
  }
  if (!opts.fromURL) {
    syncBrowserURL(sessionRouteURL(s, opts.forceTerminal ? "pty" : ""), !!opts.replaceURL);
  }
  $("shell").inert = true;
  $("term-overlay").hidden = false;
  renderTargetCanvas();
  startTargetPoll();

  return fetchLayout(opts => ax.sessionTarget(s, opts), layout => applyNewTargetLayout(layout, { visit: true, sessionTarget: true }));
}

async function fetchLayout(read, apply, quiet = false) {
  const T = S.target;
  const gen = S.navGen;
  layoutRequest?.abort();
  const controller = new AbortController();
  layoutRequest = controller;
  if (T) {
    T.layoutRefreshing = gen;
    T.lastLayout = Date.now();
  }
  let layout;
  try {
    const load = () => read({ signal: controller.signal });
    layout = !T && !quiet ? await runAction(controller, "Opening Location…", load) : await load();
    if (!layout.closed && !layout.panes?.length) throw new Error("Location layout has no panes");
  } catch (err) {
    if (controller.signal.aborted || S.navGen !== gen || S.target !== T) return;
    if (T) {
      T.layoutError = err.message;
      renderWorkspaceConnection();
    } else if (!quiet) flash(err.message, true);
    return;
  } finally {
    if (layoutRequest === controller) {
      layoutRequest = null;
      if (T?.layoutRefreshing === gen) T.layoutRefreshing = null;
    }
  }
  if (S.navGen !== gen || S.target !== T || controller.signal.aborted) return;
  if (T) {
    T.layoutError = "";
    renderWorkspaceConnection();
  }
  return apply(layout);
}

function visitActivePane() {
  const pane = activeTargetPane();
  const session = paneSession(pane);
  if (!session || isNonAgentPane(session)) return;
  if (effectivePaneMode(pane) === "surface") {
    const st = ensurePaneTurnState(pane);
    if (!st.loaded) {
      st.pendingVisit = session;
      return;
    }
  }
  return acknowledgeSession(session);
}

export async function openLocationTerminal(loc, label, extra = {}) {
  if (!loc) return;
  closeWorkspace(false);
  S.lastEntered = { kind: "location", loc: serializeLocation(loc), label, paneId: extra.paneId || "", harness: extra.harness || "shell" };

  return fetchLayout(opts => ax.targetLayout(loc, opts), (layout) => {
    if (layout.closed) { flash("Location is closed", true); return; }
    const wantedPane = stripCompositeJS(extra.paneId || "");
    const hasWanted = !!wantedPane && (layout.panes || []).some((p) => p.pane_id === wantedPane);
    if (layout.mux === "rex" && (locCacheKey(loc) !== locCacheKey(layout.location) || (wantedPane && !hasWanted))) {
      flash("Rex Location or block changed. Choose it again.", true);
      return;
    }
    const activePane = hasWanted ? wantedPane : layout.active_pane_id;
    S.target = createTargetState(layout, { preferPaneId: activePane });
    $("shell").inert = true;
    cacheTargetLayout(layout);
    syncBrowserURL(targetRouteURL(layout.location || loc, activePane), !!extra.fromURL || !!extra.replaceURL);
    $("term-overlay").hidden = false;
    renderTargetCanvas();
    startTargetPoll();
    if (extra.harness === "shell" && !hasWanted) return;
    return visitActivePane();
  });
}

export function applyNewTargetLayout(layout, opts = {}) {
  const T = S.target;
  if (!T || !layout) return;
  if (layout.closed) {
    closeWorkspace(true);
    return;
  }
  if (opts.preserveActive && JSON.stringify(T.layout) === JSON.stringify(layout)) return;
  const prevActive = T.activePaneId;
  const prevPane = activeTargetPane();
  let prevKey = sessionKey(paneSession(prevPane));
  const next = opts.sessionTarget && layout.managed && layout.panes[0]?.session;
  if (next && sessionKey(next) !== prevKey && next.managed_launch_id === sessionID({ key: prevKey })) {
    const current = paneSession(prevPane);
    const latest = S.snap?.sessions?.find(s => sessionKey(s) === sessionKey(next));
    if (sessionHost(current) !== sessionHost(next) ||
        (prevPane.session?.managed_run_id && prevPane.session.managed_run_id !== next.managed_run_id) ||
        (latest && latest.managed_run_id !== next.managed_run_id)) {
      T.layoutError = "Session changed. Open it again from Sessions.";
      renderWorkspaceConnection();
      return;
    }
    clearInspection(T);
    stopChat(T);
    disposePanePTY(prevActive);
    upgradePaneSessionIdentity(prevPane, sessionKey(next), next);
    prevKey = sessionKey(next);
    if (T.openingSession) T.openingSession.key = prevKey;
  }
  if (!layout.live && layout.mux === "composite" && rexHistory(paneSession(prevPane))) {
    layout = { ...layout, mux: "rex" };
  }
  const from = T.layout.location, to = layout.location;
  const previousStream = T.ptyMap[prevActive];
  // The live inventory can arrive before the resume socket confirms its run.
  // Do not transfer keyboard input to an unconfirmed generation.
  if (layout.managed && previousStream?.resuming && previousStream.status === "connecting") return;
  const resumedRun = previousStream?.resumedRun;
  const wasManaged = managedPane(prevPane) || !!resumedRun;
  const followSession = wasManaged || layout.managed || (layout.mux === "rex" && layout.live);
  if (followSession && (T.openingSession || opts.preserveActive) && prevKey) {
    const pinned = opts.sessionTarget ? layout.panes.find(p => p.pane_id === layout.active_pane_id)
      : layout.panes.find(p => paneSessionKey(p) === prevKey);
    if (!pinned) {
      Object.keys(T.ptyMap).forEach(disposePanePTY);
      T.layoutError = "Session changed. Open it again from Sessions.";
      renderWorkspaceConnection();
      return;
    }
    layout.active_pane_id = pinned.pane_id;
    if (wasManaged && T.paneModes[prevActive] === "pty") {
      delete T.paneModes[prevActive];
      if (layout.live && pinned.session?.managed_run_id && pinned.session.managed_run_id === (resumedRun || prevPane.session?.managed_run_id)) {
        T.paneModes[pinned.pane_id] = "pty";
      }
    }
  }
  if (from?.window_id && to?.window_id && (from.window_id !== to.window_id || from.session_id !== to.session_id || from.instance !== to.instance)) {
    Object.entries(T.paneTurns || {}).forEach(([pid, st]) => parkConversation(st, T.tileEls[pid]));
    Object.keys(T.ptyMap).forEach(disposePanePTY);
    Object.values(T.tileEls).forEach((el) => el.remove());
    T.tileEls = {};
    T.paneTurns = {};
    T.dormantSession = null;
  }
  if (prevPane && prevKey && T.dormantSession && !from?.window_id) {
    const nextPane = layout.panes?.find((p) => sessionKey(p.session) === prevKey || p.session_id === prevKey);
    const nextID = nextPane?.pane_id;
    if (nextID && nextID !== prevActive && !T.tileEls[nextID] && T.tileEls[prevActive] && !T.ptyMap[prevActive]) {
      const tile = T.tileEls[prevActive];
      tile.dataset.paneId = nextID;
      T.tileEls[nextID] = tile;
      delete T.tileEls[prevActive];
      if (T.paneTurns[prevActive]) {
        T.paneTurns[nextID] = T.paneTurns[prevActive];
        delete T.paneTurns[prevActive];
      }
      if (T.paneModes[prevActive]) {
        T.paneModes[nextID] = T.paneModes[prevActive];
        delete T.paneModes[prevActive];
      }
      Object.assign(prevPane, nextPane);
      layout.panes[layout.panes.indexOf(nextPane)] = prevPane;
    }
  }
  for (const pane of layout.panes) {
    const previous = targetPaneById(pane.pane_id);
    if (previous && (T.ptyMap[pane.pane_id]?.resumedRun || previous.session?.managed_run_id) !== pane.session?.managed_run_id) {
      disposePanePTY(pane.pane_id);
      delete T.paneModes[pane.pane_id];
    }
    if (previous && (layout.mux === "rex" || managedPane(previous) || managedPane(pane, layout)) &&
        previous.session_id !== pane.session_id) {
      disposePanePTY(pane.pane_id);
      delete T.paneModes[pane.pane_id];
      // A new occupant cannot inherit a previous occupant’s draft or listeners.
      parkConversation(T.paneTurns[pane.pane_id], T.tileEls[pane.pane_id]);
      delete T.paneTurns[pane.pane_id];
      T.tileEls[pane.pane_id]?.remove();
      delete T.tileEls[pane.pane_id];
    }
  }
  T.layout = layout;
  cacheTargetLayout(layout);
  if (!opts.sessionTarget && opts.preserveActive && prevActive && (layout.panes || []).some(p => p.pane_id === prevActive &&
      (!followSession || !prevKey || paneSessionKey(p) === prevKey))) {
    T.activePaneId = prevActive;
  } else if (layout.active_pane_id && (layout.panes || []).some((p) => p.pane_id === layout.active_pane_id)) {
    T.activePaneId = layout.active_pane_id;
  } else if (layout.panes && layout.panes.length) {
    T.activePaneId = layout.panes[0].pane_id;
  }
  const activeAfter = activeTargetPane();
  if (activeAfter?.session && T.dormantSession && sessionKey(activeAfter.session) && sessionKey(activeAfter.session) !== sessionKey(T.dormantSession)) {
    T.dormantSession = activeAfter.session;
  }
  const current = paneSession(activeAfter);
  // The first successful lookup can also be a retry after reconnect.
  const opening = T.openingSession;
  T.openingSession = null;
  let explainPTY = false;
  if (opening?.forceTerminal || opening?.requestPTY) {
    const reason = ptyUnavailable(activeAfter);
    if (sessionKey(current) !== opening.key ||
        (opening.runID && opening.runID !== current?.managed_run_id)) {
      flash(`Session changed; ${terminalLabel()} canceled`, true);
    } else if (reason) {
      if (opening.requestPTY) explainPTY = true;
      else flash(reason);
    } else if (opening.fromURL && !opening.requestPTY && !layout.live) {
      flash("Session is stopped — switch to PTY manually to resume");
    } else if (activeAfter) {
      if (opening.requestPTY && stoppedAgent(activeAfter, layout, current)) T.resumeKey = opening.key;
      T.paneModes[activeAfter.pane_id] = "pty";
    }
  }
  if (!managedPane(activeAfter) && layout.controllable && to?.session_id && to.window_id && !sessionHost(current)) {
    S.lastEntered = { kind: "location", loc: layout.location, label: layout.label || "", paneId: T.activePaneId };
  } else if (current && sessionKey(current)) {
    S.lastEntered = { kind: "session", key: sessionKey(current) };
  }
  renderTargetCanvas();
  syncTargetURL(true);
  if (explainPTY && !S.modal) openMobileTargetMenu();
  if (opts.visit || (!opts.preserveActive && sessionKey(current) !== prevKey)) return visitActivePane();
}

export function isPaneResizing(T = S.target) {
  if (!T) return false;
  const rs = T.resizeState;
  return !!(T.resizeHold || (rs && (rs.inFlight || rs.dx !== 0 || rs.dy !== 0)));
}

export async function refreshTargetLayout(preserveActive = true) {
  const T = S.target;
  if (!T) return;
  if (isPaneResizing(T)) {
    T.resizeDirty = true;
    return;
  }
  if (T.layoutRefreshing === S.navGen) return;
  const startResizeEpoch = T.resizeState ? T.resizeState.epoch : 0;
  const loc = T.layout?.location;
  const pane = activeTargetPane();
  const sess = pane?.session?.managed_launch_id && pane.session.managed_launch_id === sessionID(pane.session)
    ? pane.session : paneSession(pane);
  // Follow the Session across viewer moves, not another occupant of its old Target.
  const useLocation = !!T.layout?.controllable && loc?.session_id && loc.window_id && !sessionHost(sess) &&
    !T.layout.managed && !(T.layout.mux === "rex" && sess && !isNonAgentPane(sess) && !sess.managed);
  if (document.hidden) return;
  const read = useLocation ? opts => ax.targetLayout(loc, opts) : sess && sessionKey(sess)
    ? opts => ax.sessionTarget(sess, opts)
    : loc?.session_id && loc.window_id && !sessionHost(T.dormantSession)
      ? opts => ax.targetLayout(loc, opts)
      : null;
  if (read) {
    return fetchLayout(read, (next) => {
      if (isPaneResizing(T)) {
        T.resizeDirty = true;
        return;
      }
      if (T.resizeState && T.resizeState.epoch !== startResizeEpoch) {
        refreshTargetLayout(preserveActive);
        return;
      }
      return applyNewTargetLayout(next, { preserveActive, sessionTarget: !useLocation && !!sessionKey(sess) });
    }, true);
  }
}

function spanCovers(group, min, max, posKey, sizeKey) {
  const sorted = Array.from(group).sort((a, b) => a[posKey] - b[posKey]);
  let cursor = min;
  for (const q of sorted) {
    if (q[posKey] !== cursor) return false;
    cursor = q[posKey] + q[sizeKey] + 1;
  }
  return cursor - 1 === max;
}

function sharesInteriorCut(groupA, groupB, max, posKey, sizeKey) {
  if (groupA.size < 2 || groupB.size < 2) return false;
  const cutsA = new Set();
  for (const q of groupA) {
    const end = q[posKey] + q[sizeKey];
    if (end < max) cutsA.add(end);
  }
  for (const q of groupB) {
    const end = q[posKey] + q[sizeKey];
    if (end < max && cutsA.has(end)) return true;
  }
  return false;
}

export function applyOptimisticPaneResize(layout, paneId, direction, amount) {
  if (!layout || layout.zoomed || !Array.isArray(layout.panes) || layout.panes.length < 2 || amount <= 0) return false;
  const panes = layout.panes;
  const pane = panes.find((p) => p.pane_id === paneId) || panes.find((p) => p.active);
  if (!pane) return false;
  const horiz = direction === "left" || direction === "right";
  const vert = direction === "up" || direction === "down";
  if (!horiz && !vert) return false;
  const MIN_SIZE = 2;
  const pos = horiz ? "left" : "top";
  const size = horiz ? "width" : "height";
  const crossPos = horiz ? "top" : "left";
  const crossSize = horiz ? "height" : "width";
  const span = Math.max(1, horiz ? (layout.window_width || 120) : (layout.window_height || 40));

  let sep = -1;
  if (pane[pos] + pane[size] < span) sep = pane[pos] + pane[size];
  else if (pane[pos] > 0) sep = pane[pos] - 1;
  else return false;

  let cMin = pane[crossPos];
  let cMax = pane[crossPos] + pane[crossSize];
  const beforeGroup = new Set();
  const afterGroup = new Set();
  let grew = true;
  while (grew) {
    grew = false;
    for (const q of panes) {
      const qStart = q[crossPos], qEnd = q[crossPos] + q[crossSize];
      if (qEnd <= cMin || qStart >= cMax) continue;
      const target = q[pos] + q[size] === sep ? beforeGroup : (q[pos] === sep + 1 ? afterGroup : null);
      if (target && !target.has(q)) {
        target.add(q);
        if (qStart < cMin) { cMin = qStart; grew = true; }
        if (qEnd > cMax) { cMax = qEnd; grew = true; }
      }
    }
  }
  if (!beforeGroup.size || !afterGroup.size) return false;
  if (!spanCovers(beforeGroup, cMin, cMax, crossPos, crossSize) || !spanCovers(afterGroup, cMin, cMax, crossPos, crossSize)) return false;
  if (sharesInteriorCut(beforeGroup, afterGroup, cMax, crossPos, crossSize)) return false;
  const hasCrossJunction = panes.some((q) => {
    if (beforeGroup.has(q) || afterGroup.has(q)) return false;
    const touchesSep = q[pos] + q[size] === sep || q[pos] === sep + 1;
    return touchesSep && (q[crossPos] === cMax + 1 || q[crossPos] + q[crossSize] === cMin - 1);
  });
  if (hasCrossJunction) return false;

  let delta = (direction === "right" || direction === "down") ? amount : -amount;
  if (delta > 0) {
    for (const q of afterGroup) delta = Math.min(delta, Math.max(0, q[size] - MIN_SIZE));
  } else {
    for (const q of beforeGroup) delta = -Math.min(-delta, Math.max(0, q[size] - MIN_SIZE));
  }
  if (delta === 0) return false;
  for (const q of beforeGroup) q[size] += delta;
  for (const q of afterGroup) { q[pos] += delta; q[size] -= delta; }
  return true;
}

export function updatePaneGeometryDOM() {
  const T = S.target;
  if (!T || !T.layout) return;
  const layout = T.layout;
  const panes = layout.panes || [];
  const singlePane = layout.zoomed || isMobile();
  const winW = Math.max(1, layout.window_width || 120);
  const winH = Math.max(1, layout.window_height || 40);
  const denomX = winW + 1;
  const denomY = winH + 1;
  const canvas = $("target-canvas");
  const seamByKey = new Map();
  if (canvas) {
    canvas.querySelectorAll(".canvas-seam[data-seam-pane]").forEach((el) => {
      seamByKey.set(`${el.dataset.seamPane}:${el.dataset.seamAxis}`, el);
    });
  }
  for (const pane of panes) {
    const pid = pane.pane_id;
    const tile = T.tileEls[pid];
    if (!tile) continue;
    const isActive = pid === T.activePaneId;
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
      const seamV = seamByKey.get(`${pid}:v`);
      if (seamV) {
        seamV.style.left = (((pane.left + pane.width + 1) / denomX) * 100).toFixed(4) + "%";
        seamV.style.top = topPct.toFixed(4) + "%";
        seamV.style.height = heightPct.toFixed(4) + "%";
      }
      const seamH = seamByKey.get(`${pid}:h`);
      if (seamH) {
        seamH.style.left = leftPct.toFixed(4) + "%";
        seamH.style.top = (((pane.top + pane.height + 1) / denomY) * 100).toFixed(4) + "%";
        seamH.style.width = widthPct.toFixed(4) + "%";
      }
    }
  }
}

function reconcileResizeLayout(T, nextLayout) {
  if (!T || S.target !== T || !nextLayout) return;
  if (nextLayout.closed) {
    applyNewTargetLayout(nextLayout, { preserveActive: true });
    return;
  }
  const curPanes = T.layout?.panes || [];
  const nextPanes = nextLayout.panes || [];
  const sameShape = !T.layout?.zoomed === !nextLayout.zoomed
    && curPanes.length === nextPanes.length
    && curPanes.every((p, i) => p.pane_id === nextPanes[i]?.pane_id && p.session_id === nextPanes[i].session_id);
  if (sameShape) {
    T.layout = nextLayout;
    updatePaneGeometryDOM();
  } else {
    applyNewTargetLayout(nextLayout, { preserveActive: true });
  }
}

function resetResizeQueue(T) {
  if (!T || !T.resizeState) return;
  T.resizeState.gen++;
  T.resizeState.dx = 0;
  T.resizeState.dy = 0;
  T.resizeState.lastLayout = null;
}

async function flushPendingResize(T) {
  const rs = T && T.resizeState;
  if (!rs || rs.inFlight) return;
  rs.inFlight = true;
  const myNavGen = S.navGen;
  const myGen = rs.gen;
  let lastLayout = null;
  let lastEpoch = rs.epoch;
  try {
    while (S.target === T && S.navGen === myNavGen && rs.gen === myGen && (rs.dx !== 0 || rs.dy !== 0)) {
      let direction = "";
      let amount = 0;
      if (rs.dx !== 0) {
        const step = Math.min(50, Math.abs(rs.dx));
        direction = rs.dx > 0 ? "right" : "left";
        amount = step;
        rs.dx += rs.dx > 0 ? -step : step;
      } else {
        const step = Math.min(50, Math.abs(rs.dy));
        direction = rs.dy > 0 ? "down" : "up";
        amount = step;
        rs.dy += rs.dy > 0 ? -step : step;
      }
      lastEpoch = rs.epoch;
      const ap = targetPaneById(rs.paneId);
      if (!ap) return;
      const loc = (T.layout && T.layout.location) || {};
      const sess = paneSession(ap);
      if (T.layout.mux === "rex" && rs.sessionKey !== sessionKey(sess)) {
        resetResizeQueue(T);
        return;
      }
      const body = {
        location: serializeLocation(loc),
        session_id: sessionKey(sess),
        pane_id: rs.paneId || (ap ? ap.pane_id : ""),
        action: "resize_pane",
        direction,
        amount,
      };
      lastLayout = await callTargetActionAPI(T, body);
      if (S.target === T && S.navGen === myNavGen && rs.gen === myGen && T.resizeHold && !rs.predicted && lastLayout) {
        reconcileResizeLayout(T, lastLayout);
      }
    }
  } catch (err) {
    if (rs.gen === myGen) {
      rs.dx = 0;
      rs.dy = 0;
      rs.lastLayout = null;
    }
    if (S.target === T && S.navGen === myNavGen && rs.gen === myGen) {
      flash(err.message, true);
      rs.inFlight = false;
      refreshTargetLayout(true);
      return;
    }
  } finally {
    rs.inFlight = false;
  }
  if (S.target !== T) return;
  if (rs.gen !== myGen || S.navGen !== myNavGen) {
    if (rs.gen === myGen) {
      rs.dx = 0;
      rs.dy = 0;
      rs.lastLayout = null;
    }
    if (rs.dx !== 0 || rs.dy !== 0) {
      flushPendingResize(T);
    }
    return;
  }
  if (rs.dx !== 0 || rs.dy !== 0) {
    flushPendingResize(T);
    return;
  }
  if (lastLayout) {
    if (T.resizeHold) {
      if (!rs.predicted) reconcileResizeLayout(T, lastLayout);
      else rs.lastLayout = lastLayout;
    } else if (rs.epoch === lastEpoch) {
      rs.lastLayout = null;
      reconcileResizeLayout(T, lastLayout);
    }
  }
  if (!T.resizeHold && T.resizeDirty) {
    T.resizeDirty = false;
    refreshTargetLayout(true);
  }
}

export function queuePaneResize(direction, amount, paneId = "") {
  const T = S.target;
  if (!T || S.readOnly || !T.layout?.controllable || hasManagedClient(T.layout)) return;
  const ap = paneId ? targetPaneById(paneId) : activeTargetPane();
  if (!ap) return;
  const sess = paneSession(ap);
  if (sess && !(T.layout.mux === "rex" && isNonAgentPane(sess) && !sessionHost(sess)) && !canMutateLocalSession(sess)) return;
  const pid = paneId || (ap ? ap.pane_id : "");
  if (!pid || !amount) return;

  const moved = T.layout.mux !== "rex" && applyOptimisticPaneResize(T.layout, pid, direction, amount);
  if (moved) updatePaneGeometryDOM();

  const rs = T.resizeState || (T.resizeState = { inFlight: false, paneId: "", dx: 0, dy: 0, epoch: 0, gen: 0, predicted: true, lastLayout: null });
  if (rs.paneId && (rs.paneId !== pid || rs.sessionKey !== sessionKey(sess))) {
    rs.gen++;
    rs.dx = 0;
    rs.dy = 0;
    rs.lastLayout = null;
  }
  rs.paneId = pid;
  rs.sessionKey = sessionKey(sess);
  rs.predicted = moved;
  rs.epoch++;
  if (direction === "right") rs.dx += amount;
  else if (direction === "left") rs.dx -= amount;
  else if (direction === "down") rs.dy += amount;
  else if (direction === "up") rs.dy -= amount;

  flushPendingResize(T);
}

export function stopResizeHold(code = "", key = "") {
  const T = S.target;
  if (!T || !T.resizeHold) return;
  if (code || key) {
    const matchCode = code && T.resizeHold.code === code;
    const matchKey = key && T.resizeHold.key.toLowerCase() === key.toLowerCase();
    if (!matchCode && !matchKey) return;
  }
  clearTimeout(T.resizeHold.delayTimer);
  clearInterval(T.resizeHold.tickTimer);
  T.resizeHold = null;
  const rs = T.resizeState;
  if (rs && !rs.inFlight && rs.dx === 0 && rs.dy === 0) {
    if (rs.lastLayout) {
      const lay = rs.lastLayout;
      rs.lastLayout = null;
      reconcileResizeLayout(T, lay);
    }
    if (T.resizeDirty) {
      T.resizeDirty = false;
      refreshTargetLayout(true);
    }
  }
}

export function startResizeHold(code, key, direction, step, extendResizeUntil = false) {
  const T = S.target;
  if (!T) return;
  stopResizeHold();
  queuePaneResize(direction, step);
  if (extendResizeUntil) T.resizeUntil = Date.now() + 750;
  const hold = {
    code: code || "",
    key: key || "",
    delayTimer: null,
    tickTimer: null,
  };
  T.resizeHold = hold;
  hold.delayTimer = setTimeout(() => {
    if (S.target !== T || T.resizeHold !== hold) return;
    hold.tickTimer = setInterval(() => {
      if (S.target !== T || T.resizeHold !== hold) {
        clearInterval(hold.tickTimer);
        return;
      }
      if (extendResizeUntil) T.resizeUntil = Date.now() + 750;
      queuePaneResize(direction, step);
    }, 40);
  }, 140);
}

const ADJACENT_SPECS = {
  left: ["left", "width", "top", "height", -1],
  right: ["left", "width", "top", "height", 1],
  up: ["top", "height", "left", "width", -1],
  down: ["top", "height", "left", "width", 1],
};

export function findAdjacentPane(layout, paneId, direction) {
  const panes = layout?.panes || [];
  const spec = ADJACENT_SPECS[direction];
  if (panes.length < 2 || !spec) return null;
  const cur = panes.find((p) => p.pane_id === paneId) || panes.find((p) => p.active);
  if (!cur) return null;
  const [pos, size, crossPos, crossSize, sign] = spec;
  const cStart = cur[pos], cEnd = cur[pos] + cur[size];
  const cCrossStart = cur[crossPos], cCrossEnd = cur[crossPos] + cur[crossSize];
  let minDist = Infinity;
  let atMin = [];
  for (const p of panes) {
    if (p.pane_id === cur.pane_id) continue;
    const dist = sign < 0
      ? (p[pos] + p[size] < cStart ? cStart - (p[pos] + p[size]) : -1)
      : (p[pos] > cEnd ? p[pos] - cEnd : -1);
    const overlap = Math.min(cCrossEnd, p[crossPos] + p[crossSize]) - Math.max(cCrossStart, p[crossPos]);
    if (dist < 0 || overlap <= 0) continue;
    if (dist < minDist) {
      minDist = dist;
      atMin = [p];
    } else if (dist === minDist) {
      atMin.push(p);
    }
  }
  return atMin.length === 1 ? atMin[0] : null;
}

const targetProgress = {
  new_target: "Creating Location…", split_h: "Splitting pane…", split_v: "Splitting pane…",
  close_pane: "Closing pane…", swap_pane: "Swapping panes…", next_layout: "Changing layout…",
  zoom_pane: "Updating zoom…",
};

export function runTargetAction(action, extra = {}) {
  const T = S.target;
  const label = targetProgress[action];
  if (!T || S.readOnly || !label) return performTargetAction(action, extra);
  const paneId = extra.pane_id || activeTargetPane()?.pane_id || "";
  const key = JSON.stringify([action, locCacheKey(T.layout?.location), sessionKey(paneSession(targetPaneById(paneId))), paneId, extra.direction]);
  return runAction(key, label, () => performTargetAction(action, extra));
}

async function performTargetAction(action, extra) {
  const T = S.target;
  if (!T || S.readOnly) return;
  if (hasManagedClient(T.layout)) {
    flash("This Location contains a managed client. Open its Session in AX.", true);
    return;
  }
  if (T.layout.mux === "rex" && (!T.layout.controllable || action === "next_layout")) {
    flash("This layout action is unavailable in Rex", true);
    return;
  }
  if (action === "resize_pane") {
    queuePaneResize(extra.direction || "", extra.amount || 2, extra.pane_id || "");
    return;
  }
  stopResizeHold();
  resetResizeQueue(T);
  const ap = extra.pane_id ? targetPaneById(extra.pane_id) : activeTargetPane();
  if (!ap) return;
  if (action === "focus_pane" && extra.direction && !T.layout?.zoomed) {
    const neighbor = findAdjacentPane(T.layout, extra.pane_id || (ap ? ap.pane_id : ""), extra.direction);
    if (neighbor) {
      const done = selectTargetPane(neighbor.pane_id, true);
      focusActivePaneInputOrPTY(true);
      return done;
    }
  }
  if (T.layout.mux !== "rex" && (action === "next_target" || action === "prev_target")) {
    const sibs = T.layout?.siblings || [];
    if (sibs.length > 1) {
      const curIdx = Math.max(0, sibs.findIndex((sb) => sb.active));
      const delta = action === "prev_target" ? -1 : 1;
      const nextSib = sibs[(curIdx + delta + sibs.length) % sibs.length];
      if (nextSib?.location) {
        return switchTargetSibling(nextSib.location);
      }
    }
  }
  const loc = (T.layout && T.layout.location) || {};
  const sess = paneSession(ap);
  if (sess && !(T.layout.mux === "rex" && isNonAgentPane(sess) && !sessionHost(sess)) && !canMutateLocalSession(sess)) return;
  if (action === "close_pane" && sess && !isNonAgentPane(sess) && !canInteractSession(sess, "kill")) return;
  const prevZoomed = !!T.layout?.zoomed;
  const optimisticZoom = action === "zoom_pane" && !!T.layout?.controllable && (T.layout.panes || []).length > 1;
  if (optimisticZoom) {
    T.layout.zoomed = !prevZoomed;
    updatePaneGeometryDOM();
    renderTargetBar();
  }
  S.navGen++;
  const gen = S.navGen;
  const body = {
    location: serializeLocation(loc),
    session_id: sessionKey(sess),
    pane_id: extra.pane_id || (ap ? ap.pane_id : ""),
    action,
    direction: extra.direction || "",
    amount: extra.amount || 0,
    dir: extra.dir || (ap && ap.cwd) || "",
    harness: extra.harness || "",
  };
  T.layoutRefreshing = gen;
  try {
    const next = await callTargetActionAPI(T, body);
    if (!next || (!next.closed && !next.panes?.length)) throw new Error("Location layout has no panes");
    if (S.navGen !== gen || S.target !== T) return;
    applyNewTargetLayout(next);
    focusActivePaneInputOrPTY(["split_h", "split_v", "focus_pane", "new_target"].includes(action));
  } catch (err) {
    if (S.navGen === gen && S.target === T) {
      if (optimisticZoom && T.layout) {
        T.layout.zoomed = prevZoomed;
        updatePaneGeometryDOM();
        renderTargetBar();
      }
      flash(err.message, true);
    }
  } finally {
    if (T.layoutRefreshing === gen) T.layoutRefreshing = null;
  }
}

export async function switchTargetSibling(loc) {
  const T = S.target;
  if (!T || !loc) return;
  stopResizeHold();
  resetResizeQueue(T);
  const k = locCacheKey(loc);
  const cached = k ? targetLayoutCache.get(k) : null;
  if (cached && cached.panes?.length) {
    const copy = {
      ...cached,
      siblings: (T.layout?.siblings || cached.siblings || []).map((sb) => ({
        ...sb,
        active: locCacheKey(sb.location) === k,
      })),
    };
    applyNewTargetLayout(copy, { visit: false });
  } else if (T.layout?.mux !== "rex" && T.layout?.siblings?.length) {
    T.layout.siblings = T.layout.siblings.map((sb) => ({
      ...sb,
      active: locCacheKey(sb.location) === k,
    }));
    renderTargetBar();
  }
  S.navGen++;
  const gen = S.navGen;
  T.layoutRefreshing = gen;
  try {
    const next = await runAction(Symbol(), "Switching Location…", () => callTargetLayoutAPI(T, loc));
    if (!next || (!next.closed && !next.panes?.length)) throw new Error("Location layout has no panes");
    if (S.navGen === gen && S.target === T) {
      applyNewTargetLayout(next);
    }
  } catch (err) {
    if (S.navGen === gen && S.target === T) flash(err.message, true);
  } finally {
    if (T.layoutRefreshing === gen) T.layoutRefreshing = null;
  }
}

export function focusActivePaneInputOrPTY(shouldFocusPTY = false) {
  const T = S.target;
  if (!T) return;
  const ap = activeTargetPane();
  if (!ap) return;
  if (effectivePaneMode(ap) === "pty") {
    const ptySt = T.ptyMap[ap.pane_id];
    if (shouldFocusPTY && ptySt?.status === "connected") {
      requestAnimationFrame(() => {
        if (S.target === T && T.ptyMap[ap.pane_id] === ptySt && ptySt.status === "connected") ptySt.xterm.focus();
      });
    }
  }
}

export function togglePaneMode(paneId) {
  const T = S.target;
  const pane = targetPaneById(paneId);
  if (!pane) return;
  if (T.openingSession) {
    T.openingSession.requestPTY = true;
    renderTargetBar();
    if (T.layoutError) refreshTargetLayout();
    return;
  }
  if (ptyUnavailable(pane)) return openMobileTargetMenu();
  const sess = paneSession(pane);
  const cur = effectivePaneMode(pane);
  const next = cur === "surface" ? "pty" : "surface";
  if (next === "surface" && pane.kind === "shell" && !pane.session_id) {
    flash("shell pane has no Pretty view", true);
    return;
  }
  stopResizeHold();
  resetResizeQueue(T);
  S.navGen++;
  T.resumeKey = next === "pty" && stoppedAgent(pane, T.layout, sess) ? sessionKey(sess) : "";
  T.paneModes[paneId] = next;
  if (next === "surface") {
    disposePanePTY(paneId);
  }
  renderTargetCanvas();
  syncTargetURL(true);
  // Keep touch focus on the switch without raising the keyboard over the terminal.
  if (T.activePaneId === paneId && (isMobile() || next === "surface")) {
    const control = isMobile() ? $("tb-mob-pretty") : T.tileEls[paneId]?.querySelector('[data-act="flip"]');
    control?.focus({ preventScroll: true });
  }
}

export function toggleActivePaneMode() {
  const ap = activeTargetPane();
  if (ap) togglePaneMode(ap.pane_id);
}

export function setTargetModalChord(chord) {
  const T = S.target;
  if (!T) return;
  if (T.modalChord === "resize" && chord !== "resize") stopResizeHold();
  T.modalChord = chord || "";
  renderTargetBar();
  renderWhichKey();
}

export function renderWhichKey() {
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
        ["w", "Location"],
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
        ["v / \\ / %", "Split right"],
        ["s / - / \"", "Split down"],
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
    target: {
      title: "Location",
      hint: "Esc close",
      items: [
        ["c", "New Location"],
        ["n", "Next Location"],
        ["p", "Prev Location"],
        ["l", "Cycle layout"],
      ],
    },
  };
  if (T.layout.mux === "rex" || hasManagedClient(T.layout)) {
    menus.root.items = [["a", "Sessions"]];
    if (T.layout.controllable && !S.readOnly && !hasManagedClient(T.layout)) {
      menus.root.items.unshift(["p", "Pane"], ["w", "Location"]);
      menus.target.items = menus.target.items.filter(([key]) => key !== "l");
      menus.pane.items = menus.pane.items.filter(([key]) => key !== "t");
    } else {
      delete menus.target;
      delete menus.pane;
      delete menus.resize;
    }
    if (!ptyUnavailable()) menus.root.items.push(["t", `Chat / ${terminalLabel()}`]);
  }
  const m = menus[chord];
  if (!m) { el.hidden = true; return; }
  el.hidden = false;
  el.innerHTML = `<div class="wk-head"><span>${esc(m.title)}</span><span class="c-dim" style="font-weight:400;font-size:11px">${esc(m.hint)}</span></div>
    <div class="wk-grid">${m.items.map(([k, lbl]) => `<div class="wk-item"><span class="wk-key">${esc(k)}</span><span>${esc(lbl)}</span></div>`).join("")}</div>`;
}

export async function selectTargetPane(paneId, syncMux = true) {
  const T = S.target;
  if (!T || !paneId) return;
  if (T.modalChord) setTargetModalChord("");
  const pane = targetPaneById(paneId);
  if (!pane) return;
  const sess = paneSession(pane);
  const focusMux = syncMux && T.layout.controllable && !S.readOnly && !sessionHost(sess) && !managedPane(pane);
  const changed = T.activePaneId !== paneId;
  if (changed || focusMux) {
    stopResizeHold();
    resetResizeQueue(T);
    S.navGen++;
  }
  const myNavGen = S.navGen;
  if (changed) {
    T.activePaneId = paneId;
    const singlePane = isMobile() || !!(T.layout && T.layout.zoomed);
    Object.entries(T.tileEls).forEach(([pid, el]) => {
      el.classList.toggle("active", pid === paneId);
      if (singlePane) el.hidden = pid !== paneId;
    });
    if (singlePane) renderTargetCanvas();
    else renderTargetBar();
    T.paneTurns[paneId]?.draftSync?.sync(true);
    syncTargetURL(true);
    const ptySt = T.ptyMap && T.ptyMap[paneId];
    if (ptySt && ptySt.syncSize) {
      requestAnimationFrame(() => { try { ptySt.syncSize(); } catch {} });
    }
  }
  if (focusMux) {
    const prevQueue = T.focusQueue || Promise.resolve();
    const run = prevQueue.catch(() => {}).then(async () => {
      if (S.target !== T || S.navGen !== myNavGen) return;
      try {
        const nextLayout = await callTargetActionAPI(T, {
          location: serializeLocation(T.layout.location),
          session_id: sessionKey(sess),
          pane_id: paneId,
          action: "focus_pane",
        });
        if (S.target === T && S.navGen === myNavGen && nextLayout) {
          applyNewTargetLayout(nextLayout, { preserveActive: false });
        }
      } catch (err) {
        if (S.target === T && S.navGen === myNavGen) {
          flash(err.message, true);
          refreshTargetLayout(false);
        }
      }
    });
    T.focusQueue = run;
    await run;
    if (S.target !== T || S.navGen !== myNavGen) return;
  }
  if (changed && S.target === T && T.activePaneId === paneId) return visitActivePane();
}

function canRefreshHistory(session, st, layout) {
  if (st.outbox.length) return true;
  if (st.error && !st.turns.length) return false;
  if (session?.state && session.state !== "live" && (st.loaded || st.error)) return false;
  // Unlinked histories still grow, but don't restart empty or failed recovery.
  if (!session?.state && !layout.live && (st.error || (st.loaded && !st.turns.length))) return false;
  return true;
}

export function startTargetPoll() {
  const T = S.target;
  if (!T) return;
  if (T.pollTimer) clearInterval(T.pollTimer);
  if (T.elapsedTimer) clearInterval(T.elapsedTimer);
  T.elapsedTimer = setInterval(() => {
    if (!document.hidden) tickPaneElapsedTimers();
  }, 1000);
  T.pollTimer = setInterval(() => {
    if (S.target !== T || !T.layout || document.hidden || navigator.onLine === false) return;
    const now = Date.now();
    const row = activeTargetPane()?.session;
    if (T.layoutError || (row?.managed_launch_id && row.managed_launch_id === sessionID(row)) ||
        (T.layout.controllable && now - (T.lastLayout || 0) > 10000)) {
      refreshTargetLayout(true);
    }
    for (const pane of T.layout.panes || []) {
      if (!visiblePane(pane) || effectivePaneMode(pane) !== "surface" || !pane.session_id) continue;
      const session = paneSession(pane);
      // A peer launch can return before the first inventory includes its
      // Target. Resolve the same Session once the Location arrives, without
      // polling every remote layout or replacing an active PTY.
      if (!T.layout.location?.window_id && sessionHost(session) && session?.state === "live" &&
          session.location_key && T.resolvingLocation !== session.location_key && T.layoutRefreshing == null) {
        T.resolvingLocation = session.location_key;
        refreshTargetLayout(true);
      }
      const st = ensurePaneTurnState(pane);
      if (!canRefreshHistory(session, st, T.layout)) continue;
      if (st.chat?.healthy && !st.error) {
        // A silent harness can leave acknowledged rows without an echo.
        if (st.outbox.length && reconcileOutgoing(st.outbox, st.turns, st.liveStatus, session)) {
          renderPaneOutbox(T.tileEls[pane.pane_id]?.querySelector(".surf-wrap"), st);
        }
        continue;
      }
      const idle = !st.outbox.length && !isSessionActiveWorking(session, st.liveStatus) && S.conn === "live";
      const interval = st.error ? 6000 : idle ? 15000 : 2000;
      if (!st.inFlight && now - (st.lastRead || 0) >= interval) loadPaneTurns(pane, false);
    }
  }, 2000);
}

export function formatLiveElapsed(startedAt, nowMs = Date.now()) {
  if (!startedAt) return "";
  const ms = typeof startedAt === "number" ? startedAt : Date.parse(startedAt);
  if (!Number.isFinite(ms) || ms <= 0) return "";
  const sec = Math.max(0, Math.floor((nowMs - ms) / 1000));
  if (sec < 60) return `${sec}s`;
  const mins = Math.floor(sec / 60);
  const remSec = sec % 60;
  if (mins < 60) return remSec ? `${mins}m ${remSec}s` : `${mins}m`;
  const hrs = Math.floor(mins / 60);
  const remMin = mins % 60;
  return remMin ? `${hrs}h ${remMin}m` : `${hrs}h`;
}

function tickPaneElapsedTimers() {
  const T = S.target;
  if (!T || !T.tileEls) return;
  const now = Date.now();
  Object.values(T.tileEls).forEach((tile) => {
    const el = tile?.querySelector(".surf-live-elapsed[data-since]");
    if (!el) return;
    const since = Number(el.dataset.since);
    if (!Number.isFinite(since) || since <= 0) return;
    const next = formatLiveElapsed(since, now);
    if (next && el.textContent !== next) el.textContent = next;
  });
}

export function isSessionActiveWorking(sess, liveStatus, live) {
  if (sess && sess.state && sess.state !== "live") return false;
  if (live) return live.phase === "working" || live.phase === "tool";
  if (sess && sess.state === "live" && sess.activity === "working") return true;
  const ph = liveStatus?.phase || "";
  return ph === "working" || ph === "thinking";
}

export function ensurePaneTurnState(pane) {
  const T = S.target;
  if (!T) return null;
  let st = T.paneTurns[pane.pane_id];
  const session = paneSession(pane);
  const key = sessionKey(session);
  const run = session?.managed_run_id || (session?.state ? "" : undefined);
  if (!st || st.key !== key) {
    if (st) parkConversation(st, T.tileEls[pane.pane_id]);
    st = recentChats.get(key);
    if (st) recentChats.delete(key);
    if (st?.draftSync && !st.draftSync.current()) {
      st.draftSync.dispose();
      revokeAttachmentBlobs(st);
      drafts.delete(key);
      st = null;
    }
    if (!st) st = {
      key, run,
      turns: [],
      historyResponse: {},
      traceSummary: false,
      sig: "",
      liveStatus: null,
      statusSig: "",
      stepsExpanded: false,
      liveGutsOpen: false,
      openLiveItems: new Set(),
      closedLiveItems: new Set(),
      openTraces: new Set(),
      closedTraces: new Set(),
      traceExpandAll: false,
      outbox: [],
      workingSince: 0,
      loaded: false,
      inFlight: false,
      reqSeq: 0,
      pendingVisit: null,
      loading: false,
      error: "",
      searchOpen: false,
      searchQuery: "",
      searchIdx: -1,
      stickToBottom: true,
      draft: drafts.get(key) || "",
      attachments: [],
      uploads: [],
      uploadSends: [],
      uploadError: "",
    };
    T.paneTurns[pane.pane_id] = st;
  }
  // A URL stub gains its first generation when the roster or layout arrives.
  // The host and Session are unchanged, so keep its canonical read in flight.
  if (st.run !== undefined && st.run !== run) {
    cancelTurnRead(st);
    st.historyResponse = {};
    st.liveStatus = null;
    st.workingSince = 0;
    st.lastRead = 0;
    st.loaded = false;
    st.error = "";
  }
  st.run = run;
  return st;
}

function upgradePaneSessionIdentity(pane, resolvedKey, confirmed) {
  const T = S.target;
  if (!T || !pane || !resolvedKey) return;
  const curSess = paneSession(pane);
  const prevKey = sessionKey(curSess);
  if (!resolvedKey || resolvedKey === prevKey) return;
  const snapMatch = confirmed || (S.snap?.sessions || []).find((x) => sessionKey(x) === resolvedKey);
  const nextHost = sessionHost({ key: resolvedKey });
  const nextRawId = sessionID({ key: resolvedKey });
  const nextSess = snapMatch ? { ...snapMatch } : {
    ...(curSess || {}),
    id: nextRawId,
    key: resolvedKey,
    host: nextHost,
  };
  pane.session_id = resolvedKey;
  if (pane.session_key) pane.session_key = resolvedKey;
  pane.session = nextSess;
  if (T.dormantSession && sessionKey(T.dormantSession) === prevKey) {
    T.dormantSession = nextSess;
  }
  const st = T.paneTurns[pane.pane_id];
  if (st) {
    drafts.delete(st.key);
    changeDraftOwner(st, resolvedKey, st.key === prevKey ? confirmed?.managed_run_id : undefined);
    if (confirmed) {
      cancelTurnRead(st);
      st.historyResponse = {};
      st.lastRead = 0;
      st.loaded = false;
      st.liveStatus = null;
      st.run = confirmed.managed_run_id;
    }
  }
  const tile = T.tileEls[pane.pane_id];
  const body = tile?.querySelector(".pane-body");
  if (body && body.dataset.mode === "surface") {
    body.dataset.sessKey = resolvedKey;
    bindComposerDraft(body, pane, st);
  }
  if (S.lastEntered?.kind === "session" && S.lastEntered.key === prevKey) {
    S.lastEntered = { kind: "session", key: resolvedKey };
    try { sessionStorage.setItem("ax_last_entered_id", resolvedKey); } catch {}
  }
  // Layout promotion renders and reinspects once, after the new pane ID
  // is installed. Never start a check on the outgoing launch tile.
  if (confirmed) return;
  if (tile) renderPaneFoot(tile, pane, effectivePaneMode(pane), (T.layout?.panes || []).length);
  renderTargetBar();
  syncTargetURL(true);
}

export function reconcileTargetPanesFromSnapshot(removedKey = "") {
  const T = S.target;
  if (!T?.layout) return;
  let redraw = false;
  for (const pane of T.layout.panes || []) {
    const updated = paneSession(pane);
    const managed = managedPane(pane, T.layout, updated);
    const removed = managed && removedKey && removedKey === pane.session_id;
    // Keep the last layout's generation until the owner resolves it again.
    if (!managed && updated && sessionKey(updated) === sessionKey(pane.session)) pane.session = updated;
    if (removed) pane.session = pane.session?.managed_launch_id === sessionID(updated)
      ? { ...pane.session, state: "stopped" } : { ...updated, managed_run_id: "" };
    const stream = T.ptyMap[pane.pane_id];
    if (!removed && stream?.resuming && (stream.status === "connecting" ||
        (stream.resumedRun && stream.resumedRun === updated?.managed_run_id))) continue;
    if (stream && (removed || paneTerminalRoute(pane, T)?.key !== stream.transportKey)) {
      disposePanePTY(pane.pane_id);
      if (managed || stream.managed) {
        delete T.paneModes[pane.pane_id];
        redraw = true;
      }
    }
    if (!visiblePane(pane)) continue;
    const tile = T.tileEls[pane.pane_id];
    const mode = effectivePaneMode(pane);
    // Conversely a fresh layout can precede the roster's live state.
    if (managed && mode === "pty" && !stream) redraw = true;
    if (tile) renderPaneFoot(tile, pane, mode, T.layout.panes.length);
    if (mode === "surface") renderPaneSurface(pane);
  }
  if (redraw) {
    renderTargetCanvas();
    syncTargetURL(true);
  } else renderTargetBar();
}

function renderWorkspaceConnection() {
  const banner = $("workspace-connection");
  const T = S.target;
  const pane = activeTargetPane();
  if (!banner || !T || !pane) return;
  const host = sessionHost(paneSession(pane));
  const st = T.paneTurns?.[pane.pane_id];
  const peer = S.snap?.peer_status?.[host];
  let error = "";
  if (S.conn === "offline") error = "Offline";
  else if (host && peer === "offline") error = `${host} is offline`;
  else if (effectivePaneMode(pane) === "surface" && st?.error && st.turns.length) error = st.error;
  else if (T.layoutError) error = T.layout.mux === "rex" ? T.layoutError : "Couldn’t load the terminal layout";
  else if (S.conn === "reconnecting") error = "Reconnecting to AgentSwitch…";
  const check = T.inspection;
  const retryInspection = !error && check?.retryable && !check.stale && check.pid === pane.pane_id;
  if (retryInspection) error = check.info ? "Session input isn’t ready" : "Couldn’t verify Session input";
  else if (!error && st?.chat?.reconnecting) error = "Reconnecting to live chat…";
  banner.hidden = !error;
  $("workspace-error").textContent = error;
  $("workspace-error").classList.toggle("ax-busy", S.conn === "reconnecting" || !!(st?.error && st.inFlight));
  const retry = $("workspace-retry");
  retry.onclick = () => {
    if (S.target !== T) return;
    if (retryInspection) {
      if (T.inspection !== check || check.epoch !== S.authEpoch || check.stale || T.activePaneId !== check.pid) return;
      clearInspection(T);
      renderTargetBar();
      return;
    }
    $("workspace-error").textContent = "Retrying…";
    $("workspace-error").classList.add("ax-busy");
    if (T.chat?.reconnecting) stopChat(T);
    resumeWorkspace(true);
    if (S.conn !== "live") connectSSE();
    if (peer === "offline") refreshSnapshot();
  };
}

function validHistory(turns) {
  let visible = !turns.length;
  for (const t of turns) {
    const role = t?.Role || t?.role;
    const text = t?.Text ?? t?.text ?? "";
    if (!role || typeof role !== "string" || typeof text !== "string") return false;
    if (role === "trace") {
      const items = t.trace || t.Trace;
      if (!Array.isArray(items) || !items.length || items.some(item => !item || typeof item !== "object")) return false;
      visible = true;
    } else if (!visible && text.trim()) visible = true;
  }
  return visible;
}

function setPaneHistory(st, turns) {
  if (st.turns === turns) return;
  const signature = turnsSignature(turns);
  if (signature !== st.historySignature) st.historyRevision = (st.historyRevision || 0) + 1;
  st.historySignature = signature;
  st.turns = turns;
}

// Several SSE events can describe one write. Collapse the burst, but retain
// a trailing read if it happened during an earlier request. Explicit reads
// (send, search, retry) take priority over this timer.
export function schedulePaneUpdate(pane, journal = false) {
  const T = S.target;
  if (!T || document.hidden || !visiblePane(pane) || !pane.session_id) return;
  const st = ensurePaneTurnState(pane);
  const session = paneSession(pane);
  const localStream = st.chat?.healthy && !sessionHost(session);
  // A relay journal hint can beat the remote stream's next history read
  // by seconds. Let it wake this pane through the same burst coalescer.
  if (journal && ((localStream && !st.error) || !canRefreshHistory(session, st, T.layout))) return;
  if (st.eventTimer) return;
  st.eventTimer = setTimeout(() => {
    st.eventTimer = null;
    if (S.target === T && T.paneTurns[pane.pane_id] === st && !document.hidden) {
      loadPaneTurns(targetPaneById(pane.pane_id), false, true);
    }
  }, localStream && session?.harness === "omp" ? 16 : 80);
}

export async function loadPaneTurns(pane, showSpinner = false, updated = false, fresh = false) {
  const T = S.target;
  if (!pane?.session_id || !visiblePane(pane) || effectivePaneMode(pane) !== "surface") return;
  const st = ensurePaneTurnState(pane);
  if (st.inFlight) {
    if (updated) st.refreshPending = true;
    return;
  }
  fresh ||= !!st.freshPending;
  st.freshPending = false;
  clearTimeout(st.eventTimer);
  st.eventTimer = null;
  const seq = ++st.reqSeq;
  const auth = S.authEpoch;
  const controller = new AbortController();
  const current = () => S.authEpoch === auth && S.target === T && T.paneTurns[pane.pane_id] === st && st.reqSeq === seq;
  fresh ||= !!st.error;
  const readHistory = async (params, initial = false) => {
    // A fresh read can seed the next revalidation, but must not consult either cache.
    const revalidate = initial ? undefined : fresh ? {} : st.historyResponse;
    const data = await ax.turns(paneSession(pane), params, {
      signal: controller.signal, timeoutMs: initial ? 8000 : 20000, revalidate,
      cache: fresh ? "no-store" : "default",
    });
    if (!current()) return null;
    const turns = data?.turns === null ? [] : data?.turns;
    if (!Array.isArray(turns) || (turns !== st.turns && !validHistory(turns)) ||
        (data.resolved_id && typeof data.resolved_id !== "string") ||
        (data.live_status?.queued != null && !Array.isArray(data.live_status.queued))) {
      throw new Error("Invalid conversation history");
    }
    if (data.resolved_id && data.resolved_id !== sessionKey(paneSession(pane))) {
      if (managedPane(pane) || T.openingSession || S.snap?.sessions?.some(s => sessionKey(s) === data.resolved_id && managedSession(s))) {
        refreshTargetLayout(true);
        return null;
      }
      upgradePaneSessionIdentity(pane, data.resolved_id);
    }
    if (!turns.length) {
      if (initial) return data; // Keep the loader until the full window arrives.
      if (st.turns.length || (!fresh && !st.loaded)) throw new Error("Missing conversation history");
    }
    if (revalidate) st.historyResponse = revalidate;
    setPaneHistory(st, turns);
    reconcileOutgoing(st.outbox, st.turns, data.live_status, paneSession(pane));
    st.traceSummary = data.trace_summary === true;
    st.loading = false;
    st.error = "";
    return data;
  };
  st.readController = controller;
  st.inFlight = true;
  st.lastRead = Date.now();
  if (showSpinner && !st.turns.length) {
    st.error = "";
    st.loading = true;
    renderPaneSurface(pane);
  }
  try {
    const wantsDetails = () => st.traceExpandAll || st.searchQuery.trim() || T.tileEls?.[pane.pane_id]?.querySelector(".surf-trace[open]");
    let summary, data;
    const readFull = () => {
      summary = !wantsDetails();
      const session = paneSession(pane);
      const watch = (!session?.state || session.state === "live") && (!session?.harness || session.harness === "omp") &&
        (!st.chat?.healthy || !!sessionHost(session));
      return readHistory({ limit: 80, tools: summary ? "summary" : true, watch });
    };
    try {
      if (!fresh && !st.loaded && !st.turns.length) {
        if (!await readHistory({ limit: 24, tools: false, status: false }, true)) return;
        if (st.turns.length) renderPaneSurface(pane);
      }
      data = await readFull();
    } catch (err) {
      if (!current()) return;
      // WebKit can reject a cancelled fetch with TypeError before pagehide.
      // Retry only if this document paints again and still owns the read.
      if (err instanceof TypeError) {
        await new Promise(requestAnimationFrame);
        if (!current()) return;
      }
      if (fresh || navigator.onLine === false || (err.httpStatus >= 400 && err.httpStatus < 500)) throw err;
      // One unconditional read also handles a 304 without a usable body.
      fresh = true;
      data = await readFull();
    }
    if (!data || !current()) return;
    const sess = paneSession(pane);
    st.liveStatus = data.live_status || null;
    if (isSessionActiveWorking(sess, st.liveStatus, st.chat?.live)) {
      const parsedStart = st.liveStatus?.started_at ? Date.parse(st.liveStatus.started_at) : NaN;
      if (Number.isFinite(parsedStart) && parsedStart > 0) {
        st.workingSince = parsedStart;
      } else if (!st.workingSince) {
        st.workingSince = Date.now();
      }
    } else {
      st.workingSince = 0;
    }
    st.loaded = true;
    st.loading = false;
    st.error = "";
    st.chat?.historyLoaded();
    renderPaneSurface(pane);
    if (summary && st.traceSummary && wantsDetails()) st.refreshPending = true;
    const pending = st.pendingVisit;
    st.pendingVisit = null;
    if (pending && T.activePaneId === pane.pane_id) return acknowledgeSession(paneSession(pane) || pending);
  } catch (err) {
    if (!current() || controller.signal.aborted) return;
    st.loading = false;
    st.historyResponse = {};
    const message = st.turns.length ? "Couldn’t refresh this conversation" : "Couldn’t load this conversation";
    st.error = err.httpStatus && !isTransientFetchErr(err) ? `${message}: ${err.message}` : message;
    renderPaneSurface(pane);
  } finally {
    if (current()) {
      st.inFlight = false;
      st.readController = null;
      if (st.error) renderWorkspaceConnection();
      st.lastRead = Date.now();
      if (st.refreshPending) {
        st.refreshPending = false;
        loadPaneTurns(targetPaneById(pane.pane_id));
      }
    }
  }
}

export function targetPaneActions(T, pane = activeTargetPane(), modeOverride) {
  const layout = T?.layout || {};
  const panes = layout.panes || [];
  const sess = pane ? paneSession(pane) : T?.dormantSession;
  const nonAgent = isNonAgentPane(sess);
  const mode = modeOverride || (pane ? effectivePaneMode(pane) : "surface");
  const host = sessionHost(sess);
  const st = pane ? T?.paneTurns?.[pane.pane_id] : null;
  const isLive = !sess || !sess.state || sess.state === "live";
  const working = !nonAgent && isSessionActiveWorking(sess, isLive ? st?.liveStatus : null, isLive && st?.chat?.live);
  const native = !S.readOnly && !hasManagedClient(layout);
  const controllable = !!layout.controllable && native;
  const canMultiPane = panes.length > 1 && controllable && !!pane;
  return {
    pane,
    sess,
    host,
    nonAgent,
    mode,
    st,
    working,
    canSend: !nonAgent && allows(sess, "send"),
    canStop: !nonAgent && allows(sess, "interrupt") && !!sess && sess.state === "live" && working && !!pane,
    canFork: !nonAgent && !S.readOnly && !!sess && !!sess.id && !sess.live_pane,
    canYolo: !nonAgent && !!sess && pane?.kind === "agent" && allows(sess, "permissions"),
    canAttachPTY: mode === "pty" && !S.readOnly && !!pane && (!pinnedTerminal(pane) || T?.ptyMap?.[pane.pane_id]?.status === "connected"),
    canSurfaceTools: !nonAgent && mode === "surface" && !!pane,
    canEditMeta: !nonAgent && !S.readOnly && !!sess && !sess.live_pane,
    canMove: !nonAgent && allows(sess, "move") && !!sess && !host && !!(S.snap?.mux_active || (S.snap?.active_muxes || []).length > 0),
    canFocusHost: !S.readOnly && canFocusHost(sess) && !managedPane(pane, layout, sess),
    canRestoreTarget: !nonAgent && !S.readOnly && !!sess && sess.state !== "live" && !host && !!sess.location_key && !rexHistory(sess),
    canKill: !nonAgent && allows(sess, "kill") && !!sess && sess.state === "live",
    canSplit: (layout.controllable || (!layout.live && layout.mux !== "rex")) && native,
    canZoom: (layout.zoomed || panes.length > 1) && controllable && !!pane,
    canMultiPane,
    canCycleLayout: canMultiPane && layout.mux !== "rex",
    canClosePane: canMultiPane && (!sess || nonAgent || allows(sess, "kill")),
  };
}

const TARGET_ICON_PATHS = {
  back: { sw: 1.8, join: true, d: `<path d="M10 3.5L5.5 8 10 12.5"/>` },
  plus: { sw: 2, join: false, d: `<path d="M8 3v10M3 8h10"/>` },
  splitV: { sw: 1.5, join: true, d: `<rect x="2" y="2.5" width="12" height="11" rx="1.5"/><path d="M8 2.5v11"/>` },
  splitH: { sw: 1.5, join: true, d: `<rect x="2" y="2.5" width="12" height="11" rx="1.5"/><path d="M2 8h12"/>` },
  fork: { sw: 1.65, join: true, d: `<circle cx="5" cy="3.5" r="1.75"/><circle cx="11" cy="3.5" r="1.75"/><circle cx="8" cy="12.5" r="1.75"/><path d="M5 5.25v1.4c0 1.4 3 1.7 3 3.35v.75M11 5.25v1.4c0 1.4-3 1.7-3 3.35"/>` },
  search: { sw: 1.6, join: false, d: `<circle cx="7" cy="7" r="4.5"/><path d="M10.4 10.4L14 14"/>` },
  trace: { sw: 1.6, join: true, d: `<path d="M3 4.5h10M3 8h7M3 11.5h10"/>` },
  zoom: { sw: 1.5, join: true, d: `<path d="M9.5 2.5h4v4M6.5 13.5h-4v-4M13.5 2.5L9 7M2.5 13.5L7 9"/>` },
};

function targetIcon(name, size) {
  const spec = TARGET_ICON_PATHS[name];
  return `<svg width="${size}" height="${size}" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="${spec.sw}" stroke-linecap="round"${spec.join ? ' stroke-linejoin="round"' : ""} aria-hidden="true">${spec.d}</svg>`;
}

export function renderTargetBar() {
  const T = S.target;
  if (!T || !T.layout) return;
  syncInspection(T);
  syncChat(T);
  const layout = T.layout;
  const loc = layout.location || {};
  renderWorkspaceConnection();
  renderMobilePaneStrip();
  const parentName = rexLabel(loc.session || loc.session_id || "");
  const siblings = layout.siblings || [];
  const acts = targetPaneActions(T);
  const ap = acts.pane;
  const activeSess = acts.sess;
  const activeHost = acts.host;

  const backSvg = targetIcon("back", 16);
  const plusSvg = targetIcon("plus", 12);
  const splitVSvg = targetIcon("splitV", 14);
  const splitHSvg = targetIcon("splitH", 14);
  const forkSvg = targetIcon("fork", 13);

  const label = rexLabel(layout.label || "Location");
  const reloadBtn = S.needsReload
    ? `<button type="button" class="tb-action-btn" id="tb-reload" title="Load the updated AgentSwitch interface">Reload</button>`
    : "";

  if (isMobile()) {
    const activeNonAgent = acts.nonAgent;
    const activeMode = acts.mode;
    const mobTitle = (activeSess ? displayName(activeSess) : "") || (ap && (ap.title || ap.cmd)) || label;
    const harness = activeNonAgent
      ? (activeSess?.cmd || ap?.cmd || "pane")
      : ((activeSess && activeSess.harness) || (ap && ap.harness) || (ap && ap.kind === "shell" ? "shell" : ""));
    const isWorking = acts.working;
    const yoloPend = !activeNonAgent && activeSess ? yoloPendingMode(activeSess) : "";

    let stateWord = "";
    if (activeMode === "pty") {
      const ps = T.ptyMap?.[ap?.pane_id];
      if (ps?.status === "connecting") stateWord = "connecting";
      else if (ps?.exited || ps?.status === "closed") stateWord = "closed";
      else stateWord = terminalLabel();
    } else if (activeNonAgent) {
      stateWord = "snapshot";
    } else if (activeSess) {
      if (activeSess.waiting === "auth") stateWord = "auth needed";
      else if (activeSess.waiting === "input") stateWord = "needs input";
      else if (isWorking) stateWord = "working";
    }

    const model = !activeNonAgent && activeSess && harness !== "shell" ? sessionModelLabel(activeSess) : "";
    const subTokens = [harness && `<span>${esc(harness)}</span>`,
      model && `<span class="mob-head-model">${esc(model)}</span>`,
      activeHost && `<span class="mob-head-host">${esc(activeHost)}</span>`].filter(Boolean);
    const yoloMark = !activeNonAgent && activeSess && (activeSess.yolo || yoloPend)
      ? `<span class="mob-head-yolo${yoloPend ? " is-pending" : ""}" aria-label="YOLO mode">${yoloIconSVG("yolo-svg")}</span>`
      : "";
    const subHTML = `<span class="mob-head-sub-txt">${subTokens.join(`<span class="mob-head-sep" aria-hidden="true">·</span>`)}</span>${yoloMark}`;
    const stateHTML = stateWord && !["working", terminalLabel()].includes(stateWord) ? `<span class="mob-head-state${stateWord === "connecting" ? " ax-busy" : ""}">${esc(stateWord)}</span>` : "";

    const left = $("term-bar-left");
    const leftHTML = [
      `<button type="button" class="mob-icon-btn" id="tb-detach" aria-label="Return to Sessions">${backSvg}</button>`,
      `<button type="button" class="mob-head-title-btn" id="tb-mob-title" aria-label="${esc([mobTitle, harness, model, activeHost, stateWord].filter(Boolean).join(", "))}">
        <span class="mob-nav-title mob-head-title">${esc(mobTitle)}</span>
        <span class="mob-head-sub">${subHTML}${stateHTML}</span>
      </button>`,
    ].join("");
    if (left && left._lastHTML !== leftHTML) {
      left._lastHTML = leftHTML;
      left.innerHTML = leftHTML;
      $("tb-detach")?.addEventListener("click", () => closeWorkspace(true));
      $("tb-mob-title")?.addEventListener("click", openMobileTargetMenu);
    }

    const terminal = activeMode === "pty";
    const searchBtn = acts.canSurfaceTools ? `<button type="button" class="mob-icon-btn" id="tb-mob-search" aria-label="Search transcript"><svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" aria-hidden="true"><circle cx="7" cy="7" r="4.5"/><path d="M10 10l4 4"/></svg></button>` : "";
    const reason = ptyUnavailable();
    const view = terminal ? (activeNonAgent ? "Snapshot" : "Chat") : terminalLabel() + (T.openingSession?.requestPTY ? "…" : "");
    const prettyBtn = hasViewChoice(ap) ? `<button type="button" class="mob-new-fab" id="tb-mob-pretty" aria-label="${reason ? `Why ${view} is unavailable` : `Switch to ${view}`}"${reason ? ' aria-haspopup="dialog"' : ""}>${view}${reason ? "?" : ""}</button>` : "";
    const menuBtn = `<button type="button" class="mob-icon-btn" id="tb-mob-menu" aria-label="Session menu">${MORE_DOTS_SVG}</button>`;
    const rightEl = $("term-bar-right");
    const rightHTML = [searchBtn, prettyBtn, menuBtn].filter(Boolean).join("");
    if (rightEl && rightEl._lastHTML !== rightHTML) {
      const refocus = rightEl.contains(document.activeElement) && document.activeElement.id;
      rightEl._lastHTML = rightHTML;
      rightEl.innerHTML = rightHTML;
      if (refocus) $(refocus)?.focus({ preventScroll: true });
      $("tb-mob-pretty")?.addEventListener("click", () => {
        const cur = activeTargetPane();
        if (cur) togglePaneMode(cur.pane_id);
      });
      $("tb-mob-search")?.addEventListener("click", () => openPaneSearch(activeTargetPane()));
      $("tb-mob-menu")?.addEventListener("click", openMobileTargetMenu);
    }
    return;
  }

  const newTarget = layout.controllable && acts.canSplit && siblings.length
    ? `<button type="button" class="tb-tab-add" id="tb-new-target" title="New Location in ${esc(parentName)} (Ctrl-s c)" aria-label="New Location">${plusSvg}</button>` : "";
  const hostPill = activeHost ? `<span class="tb-host-pill" title="Remote host: ${esc(activeHost)}">${esc(activeHost)}</span>` : "";
  let tabsHTML = `<div class="tb-crumb">${hostPill}<span class="target-label" title="${esc(label)}">${esc(label)}</span></div>`;
  if (siblings.length) {
    const tabs = siblings.map((sb, idx) => {
      const cnt = sb.agents > 0 ? `<span class="tab-cnt" title="${sb.agents} agent Session${sb.agents === 1 ? "" : "s"} in this Location">${sb.agents}</span>` : "";
      const sbTip = `${sb.active ? "Active Location" : "Switch to Location"}: ${sb.label}${sb.agents > 0 ? ` (${sb.agents} Session${sb.agents === 1 ? "" : "s"})` : ""} · Ctrl-s n/p`;
      return `<button type="button" class="target-tab${sb.active ? " active" : ""}" data-sib-idx="${idx}" title="${esc(sbTip)}">${esc(rexLabel(sb.label))}${cnt}</button>`;
    }).join("");
    tabsHTML = `<div class="tb-crumb">
      ${hostPill}
      <span class="target-parent-lbl" title="Location: ${esc(parentName)}">${esc(parentName)}</span>
      <span class="target-sep" aria-hidden="true">›</span>
      <div class="target-tabs">${tabs}</div>
      ${newTarget}
    </div>`;
  }

  const left = $("term-bar-left");
  const leftHTML = [
    `<button type="button" class="tb-back-btn" id="tb-detach" aria-label="Return to Sessions" title="Return to Sessions (Ctrl-s a or Esc)">${backSvg}<span>Sessions</span></button>`,
    `<span class="brand-ver">${esc(axVersion())}</span>`,
    `<span class="tb-sep" aria-hidden="true"></span>`,
    tabsHTML,
  ].join("");

  if (left._lastHTML !== leftHTML || left._siblings !== siblings) {
    left._lastHTML = leftHTML;
    left._siblings = siblings;
    left.innerHTML = leftHTML;
    $("tb-detach")?.addEventListener("click", () => closeWorkspace(true));
    $("tb-new-target")?.addEventListener("click", () => runTargetAction("new_target"));
    left.querySelectorAll(".target-tab[data-sib-idx]").forEach((btn) => {
      btn.addEventListener("click", () => {
        const sb = siblings[Number(btn.dataset.sibIdx)];
        if (sb && sb.location && !sb.active) switchTargetSibling(sb.location);
      });
    });
  }

  const resizing = T.modalChord === "resize" || Date.now() < (T.resizeUntil || 0);
  const prefBadge = T.prefix
    ? `<span class="mode-badge" style="background:var(--yellow-soft);color:var(--yellow)" title="Terminal prefix active — press Space for menu, \\ or % to split right, - or &quot; to split down, h/j/k/l to navigate, a for Sessions">Ctrl-s …</span>`
    : T.modalChord === "resize"
      ? `<span class="mode-badge" style="background:var(--row-sel);color:var(--cyan)" title="Resize mode active — press h/j/k/l or arrows to resize active pane, Esc to finish">Resize h/j/k/l · Esc done</span>`
      : T.modalChord
        ? `<span class="mode-badge" style="background:var(--yellow-soft);color:var(--yellow)" title="Modal command menu active (Esc to cancel)">${esc(T.modalChord)} …</span>`
        : resizing
          ? `<span class="mode-badge" style="background:var(--row-sel);color:var(--cyan)" title="Quick resize active — tap H/J/K/L to continue resizing">Resize H/J/K/L</span>`
          : "";
  const forkBtn = acts.canFork
    ? `<button type="button" class="tb-action-btn" id="tb-fork" title="Fork Session to any host, harness, or model (F)" aria-label="Fork Session">${forkSvg}<span>Fork</span></button>`
    : "";
  const deskSt = acts.st;
  const traceBtn = acts.canSurfaceTools
    ? `<button type="button" class="tb-action-btn${deskSt?.traceExpandAll ? " is-accent" : ""}" id="tb-traces" title="${deskSt?.traceExpandAll ? "Collapse execution traces (e)" : "Expand execution traces (e)"}">${deskSt?.traceExpandAll ? "Hide traces" : "Traces"}</button>`
    : "";
  const zoomBadge = acts.canZoom
    ? `<button type="button" class="tb-action-btn${layout.zoomed ? " is-accent" : ""}" id="tb-unzoom" title="${layout.zoomed ? "Unzoom active pane (Ctrl-s z)" : "Zoom active pane (Ctrl-s z)"}">${layout.zoomed ? "Zoomed" : "Zoom"}</button>`
    : "";
  const layoutBtn = acts.canCycleLayout
    ? `<button type="button" class="tb-action-btn" id="tb-layout" title="Cycle pane layout (Ctrl-s Space l)">Layout</button>`
    : "";
  const splitBtns = acts.canSplit
    ? `<div class="tb-btn-group" role="group" aria-label="Split pane">` +
      `<button type="button" class="target-icon-btn" id="tb-split-h" title="Split active pane side-by-side (Ctrl-s \\ or %)" aria-label="Split side-by-side">${splitVSvg}</button>` +
      `<button type="button" class="target-icon-btn" id="tb-split-v" title="Split active pane top/bottom (Ctrl-s - or &quot;)" aria-label="Split top and bottom">${splitHSvg}</button>` +
      `</div>`
    : "";
  const moreDeskBtn = !!activeSess || (layout.mux === "rex" && layout.controllable)
    ? `<button type="button" class="target-icon-btn" id="tb-sess-more" title="Session & Location actions" aria-label="Session and Location actions">⋯</button>`
    : "";
  const settingsBtn = `<button type="button" class="target-icon-btn tb-settings-btn" id="tb-settings" title="Settings" aria-label="Settings">${settingsIconSVG()}</button>`;

  const hasTools = !!(forkBtn || traceBtn || splitBtns || zoomBadge || layoutBtn || moreDeskBtn);
  const rightEl = $("term-bar-right");
  const rightHTML = [
    prefBadge,
    forkBtn,
    traceBtn,
    zoomBadge,
    layoutBtn,
    splitBtns,
    moreDeskBtn,
    hasTools ? `<span class="tb-sep" aria-hidden="true"></span>` : "",
    settingsBtn,
    reloadBtn,
  ].filter(Boolean).join("");
  if (rightEl && rightEl._lastHTML !== rightHTML) {
    rightEl._lastHTML = rightHTML;
    rightEl.innerHTML = rightHTML;
    $("tb-fork")?.addEventListener("click", () => openForkSessionModal(paneSession(activeTargetPane()) || S.target?.dormantSession));
    $("tb-traces")?.addEventListener("click", () => toggleAllPaneTraces());
    $("tb-layout")?.addEventListener("click", () => runTargetAction("next_layout"));
    $("tb-sess-more")?.addEventListener("click", openMobileTargetMenu);
    $("tb-reload")?.addEventListener("click", () => location.reload());
    $("tb-settings")?.addEventListener("click", openSettingsModal);
    $("tb-unzoom")?.addEventListener("click", () => runTargetAction("zoom_pane"));
    $("tb-split-h")?.addEventListener("click", () => runTargetAction("split_h"));
    $("tb-split-v")?.addEventListener("click", () => runTargetAction("split_v"));
  }
}

export function openMobileTargetMenu() {
  const T = S.target;
  if (!T || !T.layout) return;
  const layout = T.layout;
  const acts = targetPaneActions(T);
  const { pane: ap, sess, host, nonAgent, mode, st } = acts;
  const harness = nonAgent
    ? (sess?.cmd || ap?.cmd || "pane")
    : ((sess && sess.harness) || (ap && ap.harness) || (ap && ap.kind === "shell" ? "shell" : ""));
  const title = (sess ? displayName(sess) : "") || (ap && (ap.title || ap.cmd)) || layout.label || "Session";
  const cwd = (sess && sess.dir) || (ap && ap.cwd) || "";
  const model = !nonAgent && (sess?.model || sess?.model_provider) ? sessionModelLabel(sess) : "";
  const hasCtx = !nonAgent && hasSessionCtx(sess);
  const ctxPct = (sess && sess.ctx_pct) || 0;
  const ctxCls = ctxPct >= 85 ? "crit" : ctxPct >= 60 ? "warn" : "";
  const yoloPend = sess ? yoloPendingMode(sess) : "";
  const openedTarget = T;
  const opening = T.openingSession;
  const openedLocKey = locCacheKey(layout.location);
  const openedPaneId = ap ? ap.pane_id : "";
  const openedSessKey = sessionKey(sess);
  const openedRun = sess?.managed_run_id;
  const wantYoloMode = sess?.yolo ? "off" : "on";
  const wantArchived = sess && !sessionArchived(sess);

  const sheetRow = (act, lbl, { icon = "", iconCls = "", pill = "", pillCls = "", dim = "", danger = false, attrs = "" } = {}) =>
    `<button type="button" class="mob-sheet-row${danger ? " is-danger" : ""}" data-mt-act="${act}"${attrs}>` +
    `${icon ? `<span class="mob-sheet-ico${iconCls ? " " + iconCls : ""}">${icon}</span>` : ""}` +
    `<span class="mob-sheet-lbl">${esc(lbl)}</span>` +
    `${pill ? `<span class="mob-sheet-pill${pillCls}">${esc(pill)}</span>` : ""}` +
    `${dim ? `<span class="mob-sheet-dim">${dim}</span>` : ""}` +
    `</button>`;

  const sections = [];
  if (hasViewChoice(ap)) {
    const reason = ptyUnavailable();
    sections.push(`<div class="mob-seg" role="group" aria-label="View mode">
      <button type="button" class="mob-seg-btn${mode === "surface" ? " active" : ""}" data-mt-act="mode-surface" aria-pressed="${mode === "surface"}">${nonAgent ? "Snapshot" : "Chat"}</button>
      <button type="button" class="mob-seg-btn${mode === "pty" ? " active" : ""}" data-mt-act="mode-pty" aria-pressed="${mode === "pty"}"${reason ? ' disabled aria-describedby="pty-reason"' : ""}>${terminalLabel()}</button>
    </div>`);
    if (reason) sections.push(`<div id="pty-reason">${esc(reason)}</div>`);
  }

  const metaBits = [];
  if (nonAgent) {
    if (harness) metaBits.push(`<span class="mob-meta-item">${esc(harness)}</span>`);
    if (cwd) metaBits.push(`<span class="mob-meta-dir mono">${esc(tildeTail(cwd, 0))}</span>`);
  } else {
    if (model) metaBits.push(`<span class="mob-sheet-model">${esc(model)}</span>`);
    if (hasCtx) {
      metaBits.push(`<span class="mob-meta-item"><span class="chat-ctx-bar"><span>${ctxPct}%</span><span class="chat-ctx-track"><span class="chat-ctx-fill ${ctxCls}" style="width:${Math.min(100, ctxPct)}%"></span></span></span></span>`);
    }
    if (sess && (sess.in_tok || sess.out_tok)) {
      metaBits.push(`<span class="mob-meta-item">${humanTok(sess.in_tok)} in / ${humanTok(sess.out_tok)} out</span>`);
    }
    if (sess && sess.has_cost) metaBits.push(`<span class="mob-meta-item">${esc(costStr(sess))}</span>`);
    if (cwd) metaBits.push(`<span class="mob-meta-dir mono">${esc(tildeTail(cwd, 0))}</span>`);
    if (sess && sess.id) metaBits.push(`<span class="mob-meta-dir mono">${esc(sess.id)}</span>`);
  }
  const tagsHTML = !nonAgent && (sess?.labels || []).length
    ? `<div class="mob-sheet-tags">${sess.labels.map((l) => `<span class="pv-tag-chip">${esc(l)}</span>`).join("")}</div>`
    : "";
  if (metaBits.length || tagsHTML) {
    sections.push(`<details class="mob-details"><summary>${nonAgent ? "Pane details" : "Session details"}</summary><div class="mob-sheet-meta">${metaBits.join("")}${tagsHTML}</div></details>`);
  }

  const actionRows = [];
  if (acts.canYolo) {
    actionRows.push(sheetRow("yolo", "YOLO Mode", {
      icon: yoloIconSVG("yolo-svg"),
      iconCls: sess.yolo || yoloPend ? "is-yolo" : "",
      pill: yoloPend ? (yoloPend === "off" ? "Disabling…" : "Enabling…") : (sess.yolo ? "On" : "Off"),
      pillCls: yoloPend ? " is-pending" : (sess.yolo ? " is-on" : ""),
    }));
  }
  if (acts.canStop) actionRows.push(sheetRow("stop", "Stop active turn", { icon: STOP_SQUARE_SVG, danger: true }));
  if (acts.canAttachPTY) actionRows.push(sheetRow("pty-attach", "Attach file", { icon: ATTACH_CLIP_SVG }));
  if (acts.canSurfaceTools) {
    actionRows.push(sheetRow("search", "Search transcript", { icon: targetIcon("search", 15) }));
    actionRows.push(sheetRow("traces", st?.traceExpandAll ? "Collapse execution traces" : "Expand execution traces", { icon: targetIcon("trace", 15) }));
  }
  if (acts.canFork) actionRows.push(sheetRow("fork", "Fork Session…", { icon: targetIcon("fork", 15) }));
  if (!nonAgent && sess && !host && !sess.observed_only && (sess.managed || localHistory(sess))) actionRows.push(sheetRow("clients", "Clients"));
  if (preferredTarget(sess, S.snap?.locations)) actionRows.push(sheetRow("go-target", "Go to Location"));
  if (acts.canEditMeta && canSetProject(sess)) actionRows.push(sheetRow("project", "Project…"));
  if (acts.canEditMeta) {
    actionRows.push(sheetRow("rename-sess", "Rename Session…"));
    actionRows.push(sheetRow("tag-sess", "Edit Tags…"));
    if (acts.canMove) actionRows.push(sheetRow("move-sess", managedSession(sess) ? "Prefer Location…" : "Move to Location…"));
  }
  if (!nonAgent && sess && sess.id) actionRows.push(sheetRow("copy-id", "Copy Session ID"));
  if (acts.canFocusHost) actionRows.push(sheetRow("focus-host", "Focus on host"));
  if (acts.canRestoreTarget) actionRows.push(sheetRow("restore-target", "Restore Location"));
  if (!nonAgent && !S.readOnly && openedSessKey) {
    const saving = S.archiveEdits.get(openedSessKey)?.saving;
    actionRows.push(sheetRow("archive-sess", saving ? "Saving…" : wantArchived ? "Archive Session" : "Unarchive Session", {
      attrs: saving ? ' disabled aria-busy="true"' : "",
    }));
  }
  if (acts.canKill) actionRows.push(sheetRow("kill-sess", "Stop Session", { danger: true }));
  if (actionRows.length) sections.push(`<div class="mob-sheet-group">${actionRows.join("")}</div>`);

  const layoutRows = [];
  if (acts.canZoom) layoutRows.push(sheetRow("zoom", layout.zoomed ? "Unzoom pane" : "Zoom pane", { icon: targetIcon("zoom", 15) }));
  if (acts.canMultiPane) {
    layoutRows.push(sheetRow("swap-next", "Swap with next pane", { icon: "⇄" }));
    if (acts.canCycleLayout) layoutRows.push(sheetRow("next-layout", "Cycle pane layout", { icon: "▦" }));
  }
  if (acts.canSplit) {
    layoutRows.push(sheetRow("split-h", "Split side-by-side", { icon: targetIcon("splitV", 15) }));
    layoutRows.push(sheetRow("split-v", "Split top & bottom", { icon: targetIcon("splitH", 15) }));
  }
  if (acts.canClosePane) layoutRows.push(sheetRow("close-pane", "Close pane", { icon: "×", danger: true }));
  if (isMobile() && layout.mux === "rex" && layout.controllable && acts.canSplit) {
    layoutRows.push(sheetRow("new-target", "New Location"));
    if (layout.siblings?.length > 1) {
      layoutRows.push(`<div class="mob-seg" role="group" aria-label="Switch Location">
        <button type="button" class="mob-seg-btn" data-mt-act="prev-target">Previous Location</button>
        <button type="button" class="mob-seg-btn" data-mt-act="next-target">Next Location</button>
      </div>`);
    }
    if (acts.canMultiPane && !layout.zoomed) {
      layoutRows.push(`<div class="mob-seg resize-pane" role="group" aria-label="Resize pane">
        <span class="mob-sheet-lbl">Resize</span>
        ${["left", "up", "down", "right"].map((dir, i) => `<button type="button" class="mob-seg-btn" data-mt-act="resize-${dir}" aria-label="Resize ${dir}">${"←↑↓→"[i]}</button>`).join("")}
      </div>`);
    }
  }
  if (layoutRows.length) {
    sections.push(`<div class="mob-sheet-sec">
      <div class="mob-sheet-sec-lbl">Layout</div>
      <div class="mob-sheet-group">${layoutRows.join("")}</div>
    </div>`);
  }

  sections.push(`<div class="mob-sheet-group">${sheetRow("settings", "Settings", { icon: settingsIconSVG(), dim: "›" })}</div>`);

  const sub = [harness, model, host, layout.mux === "rex" && "Rex"].filter(Boolean).join(" · ");
  S.modal = { type: "plain" };
  showModal(title, sub, `<div class="mob-target-sheet">${sections.join("")}</div>`, "", 460, "", { sessionHeader: true });
  const box = $("modal-backdrop")?.querySelector(".modal-box");
  box?.classList.add("is-mob-sheet");

  const bd = $("modal-backdrop");
  bd?.querySelectorAll("[data-mt-act]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const act = btn.dataset.mtAct;
      closeModal();
      if (act === "settings") { openSettingsModal(); return; }
      const switching = act === "mode-surface" || act === "mode-pty";
      const resolved = switching && opening && !openedTarget.openingSession;
      if (S.target !== openedTarget || (!resolved && locCacheKey(S.target.layout?.location) !== openedLocKey)) {
        flash("Location changed; action canceled", true);
        return;
      }
      const cur = resolved ? activeTargetPane() : targetPaneById(openedPaneId);
      if (openedPaneId && !cur) {
        flash("Pane is no longer open", true);
        return;
      }
      const curSess = cur ? paneSession(cur) : openedTarget.dormantSession;
      if (sessionKey(curSess) !== openedSessKey || (switching && cur !== activeTargetPane()) ||
          ((act === "yolo" || act === "kill-sess") && curSess?.managed_run_id !== openedRun)) {
        flash("Session changed; action canceled", true);
        return;
      }
      const splitOpts = () => (cur ? { pane_id: cur.pane_id, dir: cur.cwd || "" } : {});
      const dispatch = {
        "mode-surface": () => {
          if (T.openingSession) { T.openingSession.forceTerminal = T.openingSession.requestPTY = false; renderTargetBar(); }
          else if (cur && effectivePaneMode(cur) !== "surface") togglePaneMode(cur.pane_id);
        },
        "mode-pty": () => { if (cur && effectivePaneMode(cur) !== "pty") togglePaneMode(cur.pane_id); },
        yolo: () => curSess && toggleYoloBySession(curSess, wantYoloMode),
        stop: () => cur && interruptPane(cur),
        "pty-attach": () => cur && openedTarget.tileEls?.[cur.pane_id]?.querySelector(".pane-file-in")?.click(),
        search: () => cur && openPaneSearch(cur),
        traces: () => cur && toggleAllPaneTraces(cur),
        fork: () => curSess && openForkSessionModal(curSess),
        clients: () => curSess && openClientsModal(curSess),
        project: () => curSess && openProjectModal(curSess),
        "go-target": () => curSess && goToTarget(sess),
        "rename-sess": () => curSess && openRenameSessionModal(curSess),
        "tag-sess": () => curSess && openTagSessionModal([curSess]),
        "move-sess": () => curSess && openMoveSessionModal([curSess]),
        "copy-id": () => curSess && yankSessionID(curSess),
        "focus-host": () => curSess && focusHostSession(curSess),
        "restore-target": () => curSess && restoreTarget(curSess),
        "archive-sess": () => curSess && toggleArchiveSelected([curSess], wantArchived),
        "kill-sess": () => curSess && confirmKillSelected([curSess]),
        zoom: () => cur && runTargetAction("zoom_pane", { pane_id: cur.pane_id }),
        "swap-next": () => cur && runTargetAction("swap_pane", { pane_id: cur.pane_id, direction: "down" }),
        "next-layout": () => runTargetAction("next_layout"),
        "split-h": () => runTargetAction("split_h", splitOpts()),
        "split-v": () => runTargetAction("split_v", splitOpts()),
        "close-pane": () => cur && runTargetAction("close_pane", { pane_id: cur.pane_id }),
      };
      if (dispatch[act]) dispatch[act]();
      else if (act === "new-target" || act === "prev-target" || act === "next-target") runTargetAction(act.replace("-", "_"), { pane_id: cur.pane_id });
      else if (act.startsWith("resize-")) runTargetAction("resize_pane", { pane_id: cur.pane_id, direction: act.slice(7), amount: 25 });
    });
  });
}

function openPaneSearch(pane) {
  if (!pane || effectivePaneMode(pane) !== "surface") return;
  ensurePaneTurnState(pane).searchOpen = true;
  renderPaneSurface(pane);
  S.target.tileEls[pane.pane_id]?.querySelector(".surf-search-in")?.focus();
}

export function renderMobilePaneStrip() {
  const strip = $("mobile-pane-strip");
  if (!strip) return;
  const T = S.target;
  const panes = (T && T.layout && T.layout.panes) || [];
  if (!isMobile() || panes.length <= 1) {
    strip.hidden = true;
    return;
  }
  strip.hidden = false;
  const html = panes.map((p, idx) => {
    const act = p.pane_id === T.activePaneId ? " active" : "";
    const sess = paneSession(p);
    const lbl = sess ? displayName(sess) : (p.title || p.cmd || `Pane ${idx + 1}`);
    const h = (sess && sess.harness) || p.harness || (p.kind === "shell" ? "shell" : "");
    // Hidden panes may retain a stale working phase after the Session stops.
    const indicator = sess ? sessionIndicatorHTML(sess) : "";
    return `<button type="button" class="mob-pane-tab${act}" data-mpid="${esc(p.pane_id)}">${indicator}${h ? `<span class="mob-pane-h ${harnessClass(h)}">${esc(h)}</span>` : ""}<span class="mob-pane-lbl">${esc(lbl)}</span></button>`;
  }).join("");
  if (strip._lastHTML === html) return;
  strip._lastHTML = html;
  strip.innerHTML = html;
  syncSpinGlyphs(strip);
  strip.querySelector(".mob-pane-tab.active")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  strip.querySelectorAll(".mob-pane-tab[data-mpid]").forEach((btn) => {
    btn.addEventListener("click", () => selectTargetPane(btn.dataset.mpid, true));
  });
}

export function renderTargetCanvas() {
  const T = S.target;
  if (!T || !T.layout) return;
  renderTargetBar();

  const canvas = $("target-canvas");
  const layout = T.layout;
  const panes = layout.panes || [];
  const liveIds = new Set(panes.map((p) => p.pane_id));
  const singlePane = layout.zoomed || isMobile();

  // Dispose tiles & PTY sockets for panes that were closed.
  Object.keys(T.tileEls).forEach((pid) => {
    if (!liveIds.has(pid)) {
      disposePanePTY(pid);
      parkConversation(T.paneTurns[pid], T.tileEls[pid]);
      T.tileEls[pid].querySelector(".surf-scroll")?._ro?.disconnect();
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
    if (singlePane && !isActive) {
      if (tile) tile.hidden = true;
      if (T.ptyMap[pid] && T.ptyMap[pid].transportKey !== paneTerminalRoute(pane, T)?.key) disposePanePTY(pid);
      cancelTurnRead(T.paneTurns[pid]);
      continue;
    }
    if (!tile) {
      tile = document.createElement("section");
      tile.className = "ax-pane";
      tile.dataset.paneId = pid;
      tile.innerHTML = `<div class="pane-body"></div><div class="pane-foot"></div><input type="file" class="pane-file-in" multiple hidden><div class="pane-drop-overlay" hidden><div class="pane-drop-card"><svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="17 8 12 3 7 8"/><line x1="12" y1="3" x2="12" y2="15"/></svg><span>Drop files to attach &amp; insert path</span></div></div>`;
      const paneFileIn = tile.querySelector(".pane-file-in");
      paneFileIn?.addEventListener("change", () => {
        const p = targetPaneById(tile.dataset.paneId);
        const picked = Array.from(paneFileIn.files || []);
        paneFileIn.value = "";
        if (p && picked.length) uploadPaneFiles(p, picked);
      });
      tile.addEventListener("mousedown", () => selectTargetPane(tile.dataset.paneId, true));
      bindPaneDropAndPaste(tile);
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
    if (layout.controllable && !singlePane && panes.length > 1 && !S.readOnly && !hasManagedClient(layout)) {
      const addSeam = (axis) => {
        const isX = axis === "x";
        const seam = document.createElement("div");
        seam.className = `canvas-seam canvas-seam-${isX ? "v" : "h"}`;
        seam.dataset.seamPane = pid;
        seam.dataset.seamAxis = isX ? "v" : "h";
        seam.style.left = isX ? (((pane.left + pane.width + 1) / denomX) * 100).toFixed(4) + "%" : leftPct.toFixed(4) + "%";
        seam.style.top = isX ? topPct.toFixed(4) + "%" : (((pane.top + pane.height + 1) / denomY) * 100).toFixed(4) + "%";
        if (isX) seam.style.height = heightPct.toFixed(4) + "%";
        else seam.style.width = widthPct.toFixed(4) + "%";
        seam.title = isX
          ? "Drag to resize split width (or Ctrl-s r / Ctrl-s Space p r then hold h/l)"
          : "Drag to resize split height (or Ctrl-s r / Ctrl-s Space p r then hold j/k)";
        seam.addEventListener("mousedown", (ev) => ev.stopPropagation());
        seam.addEventListener("pointerdown", (ev) => startPaneEdgeResize(ev, targetPaneById(pid) || pane, axis, seam));
        canvas.appendChild(seam);
      };
      if (pane.left + pane.width < winW) addSeam("x");
      if (pane.top + pane.height < winH) addSeam("y");
    }

    const mode = effectivePaneMode(pane);
    renderPaneFoot(tile, pane, mode, panes.length);

    const body = tile.querySelector(".pane-body");
    const prevMode = body.dataset.mode || "";
    if (mode === "pty") {
      cancelTurnRead(T.paneTurns[pid]);
      const wantTransport = paneTerminalRoute(pane, T)?.key;
      const curPTY = T.ptyMap[pid];
      if (prevMode !== "pty") {
        const sc = body.querySelector(".surf-scroll");
        if (sc) {
          stopFollowing(sc);
          sc._ro?.disconnect();
          if (sc.clientHeight && T.paneTurns[pid]) T.paneTurns[pid].scrollTop = sc.scrollTop;
        }
        body.dataset.mode = "pty";
        body.innerHTML = `<div class="pane-pty-shell"><div class="pane-pty-wrap"></div><div class="pty-reconnect-bar" hidden><span class="c-dim">Terminal disconnected</span><button type="button" class="term-btn sm primary" data-pty-reconnect>Reconnect</button></div><div class="pty-touch-bar" role="group" aria-label="Terminal keys" data-pty-pid="${esc(pid)}">
          <button type="button" class="pty-key" data-pty-fit hidden aria-pressed="false">Fit</button>
          <button type="button" class="pty-key" data-seq="esc">Esc</button>
          <button type="button" class="pty-key" data-seq="tab">Tab</button>
          <button type="button" class="pty-key" data-seq="ctrl-c" aria-label="Control C">^C</button>
          <button type="button" class="pty-key" data-seq="ctrl-d" aria-label="Control D">^D</button>
          <button type="button" class="pty-key arrow" data-seq="left" aria-label="Left">←</button>
          <button type="button" class="pty-key arrow" data-seq="up" aria-label="Up">↑</button>
          <button type="button" class="pty-key arrow" data-seq="down" aria-label="Down">↓</button>
          <button type="button" class="pty-key arrow" data-seq="right" aria-label="Right">→</button>
          <button type="button" class="pty-key primary" data-seq="enter" aria-label="Enter">↵</button>
        </div></div>`;
        body.querySelector("[data-pty-reconnect]")?.addEventListener("click", () => {
          S.target?.ptyMap?.[pid]?.reconnect?.();
        });
        const touchBar = body.querySelector(".pty-touch-bar");
        touchBar.querySelector("[data-pty-fit]")?.addEventListener("click", () => {
          const terminal = T.ptyMap[pid];
          if (!terminal?.syncSize) return;
          terminal.fitFixed = !terminal.fitFixed;
          terminal.syncSize();
        });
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
        touchBar?.addEventListener("mousedown", (ev) => ev.preventDefault());
        touchBar?.addEventListener("click", (ev) => {
          const btn = ev.target.closest(".pty-key[data-seq]");
          if (!btn) return;
          ev.preventDefault();
          ev.stopPropagation();
          const seq = TOUCH_SEQS[btn.dataset.seq];
          const st = S.target && S.target.ptyMap && S.target.ptyMap[pid];
          if (!seq || !st?.sendBytes || st.status !== "connected") return flash("Terminal isn’t connected yet", true);
          const bytes = st.xterm.modes.applicationCursorKeysMode ? seq.replace(/^\x1b\[/, "\x1bO") : seq;
          st.sendBytes(new TextEncoder().encode(bytes));
          if (!isMobile()) st.xterm.focus();
        });
        mountPanePTY(pane, body.querySelector(".pane-pty-wrap"));
      } else if (!curPTY || curPTY.transportKey !== wantTransport) {
        mountPanePTY(pane, body.querySelector(".pane-pty-wrap"));
      } else if (curPTY.syncSize && !tile.hidden) {
        // Rex rectangles are fractions of the window, not terminal cells.
        if (curPTY.nativeSize && layout.mux !== "rex" && !isPaneResizing(T) && pane.width > 0 && pane.height > 0) {
          curPTY.serverCols = pane.width;
          curPTY.serverRows = pane.height;
        }
        requestAnimationFrame(() => {
          try { T.ptyMap[pid]?.syncSize(); } catch {}
        });
      }
    } else {
      if (T.ptyMap[pid]) disposePanePTY(pid);
      const st = ensurePaneTurnState(pane);
      const curSessKey = sessionKey(paneSession(pane));
      const remounted = prevMode !== "surface" || body.dataset.sessKey !== curSessKey || !body.querySelector(".surf-scroll");
      if (remounted) {
        body.dataset.mode = "surface";
        body.dataset.sessKey = curSessKey;
        buildPaneSurfaceDOM(body, pane);
        if (st) {
          st.sig = "";
          st.statusSig = "";
        }
      }
      const missing = !remounted && st.turns.length && !mountedHistory(body.querySelector(".surf-turns"));
      renderPaneSurface(pane);
      if (pane.session_id && ((!st.loaded && !st.loading && !st.error) || remounted || missing)) {
        loadPaneTurns(pane, !st.turns.length, false, missing || (st.loaded && !st.turns.length));
      }
    }
  }
}

export function startPaneEdgeResize(e, pane, axis, seamEl) {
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

  const openedTarget = S.target;
  const isX = axis === "x";
  const span = isX ? winW : winH;
  const rectSpan = Math.max(1, isX ? rect.width : rect.height);
  const deltaFor = (cx, cy) => Math.round((((isX ? cx - startX : cy - startY)) / rectSpan) * span);
  const deltaLabel = (delta) => layout.mux === "rex"
    ? `${(100 * delta / (span + 1)).toFixed(1)}%`
    : `${delta} ${isX ? "cols" : "rows"}`;
  const positionGuide = (cx, cy) => {
    const pos = isX
      ? Math.max(40, Math.min(rect.width - 40, cx - rect.left))
      : Math.max(40, Math.min(rect.height - 40, cy - rect.top));
    guide.style.left = isX ? (pos - 1.5) + "px" : ((pane.left / (winW + 1)) * 100) + "%";
    guide.style.top = isX ? ((pane.top / (winH + 1)) * 100) + "%" : (pos - 1.5) + "px";
    guide.style.width = isX ? "3px" : (((pane.width + 1) / (winW + 1)) * 100) + "%";
    guide.style.height = isX ? (((pane.height + 1) / (winH + 1)) * 100) + "%" : "3px";
    if (badge) {
      const delta = deltaFor(cx, cy);
      const arrow = isX ? "↔︎" : "↕︎";
      badge.textContent = delta === 0 ? `${arrow} Drag to resize` : `${arrow} ${delta > 0 ? "+" : ""}${deltaLabel(delta)}`;
      badge.style.left = Math.max(12, Math.min(rect.width - 120, isX ? pos + 10 : cx - rect.left + 12)) + "px";
      badge.style.top = Math.max(12, Math.min(rect.height - 34, isX ? cy - rect.top - 12 : pos - 28)) + "px";
    }
  };
  positionGuide(startX, startY);

  startDrag({
    captureEl: e.currentTarget,
    pointerId: e.pointerId,
    cursor: isX ? "col-resize" : "row-resize",
    onMove: (ev) => {
      lastX = ev.clientX;
      lastY = ev.clientY;
      positionGuide(lastX, lastY);
    },
    onEnd: () => {
      if (seamEl) seamEl.classList.remove("dragging");
      guide.hidden = true;
      if (badge) badge.hidden = true;
      if (S.target !== openedTarget || targetPaneById(pane.pane_id)?.session_id !== pane.session_id) return;
      const delta = deltaFor(lastX, lastY);
      if (Math.abs(delta) >= 1) {
        runTargetAction("resize_pane", {
          pane_id: pane.pane_id,
          direction: delta > 0 ? (isX ? "right" : "down") : (isX ? "left" : "up"),
          amount: Math.abs(delta),
        });
      }
    },
  });
}

export function renderPaneFoot(tile, pane, mode, paneCount) {
  const foot = tile.querySelector(".pane-foot");
  if (!foot) return;
  const acts = targetPaneActions(S.target, pane, mode);
  const { sess, nonAgent } = acts;
  const harness = nonAgent
    ? (pane.cmd || sess?.cmd || "pane")
    : ((sess && sess.harness) || pane.harness || (pane.kind === "shell" ? (pane.cmd || "shell") : ""));
  const title = (sess ? displayName(sess) : "") || pane.title || pane.cmd || pane.pane_id;
  const cwd = (sess && sess.dir) || pane.cwd || "";
  const details = [harness, !nonAgent && (sess?.model || sess?.model_provider) && sessionModelLabel(sess),
    sess && (sessionHost(sess) || "local"), tildeTail(cwd, 0)].filter(Boolean).join(" · ");

  let statusLabel = "";
  if (mode === "pty" && S.target && S.target.ptyMap[pane.pane_id]) {
    const ps = S.target.ptyMap[pane.pane_id];
    if (ps.status === "connecting") statusLabel = `<span class="c-yellow ax-busy">connecting</span>`;
    else if (ps.exited || ps.status === "closed") statusLabel = `<span class="c-red" style="font-size:11px" title="${terminalLabel(pane)} disconnected — press r to reconnect">closed</span>`;
  } else if (sess) {
    statusLabel = `<span title="${nonAgent ? "Live non-agent pane" : `Session status: ${esc(cellPlainText("status", sess) || "inactive")}`}">${statusHTML(sess, "pane")}</span>`;
  }

  const hasCtx = !nonAgent && hasSessionCtx(sess);
  const ctxPct = (sess && sess.ctx_pct) || 0;
  const ctxCls = ctxPct >= 85 ? "crit" : ctxPct >= 60 ? "warn" : "";
  const ctxDetail = sess && sess.ctx_tok && sess.ctx_window ? ` (${humanTok(sess.ctx_tok)} / ${humanTok(sess.ctx_window)} tokens)` : "";
  const ctxWidget = hasCtx
    ? `<span class="chat-ctx-bar" title="Context window usage: ${ctxPct}%${esc(ctxDetail)}"><span>${ctxPct}%</span><span class="chat-ctx-track"><span class="chat-ctx-fill ${ctxCls}" style="width:${Math.min(100, ctxPct)}%"></span></span></span>`
    : "";
  const sessYoloPending = !nonAgent && sess ? yoloPendingMode(sess) : "";
  const yoloBtn = acts.canYolo
    ? `<button type="button" class="pane-chip yolo-icon-btn${sessYoloPending ? " is-pending" : (sess.yolo ? " active-yolo" : "")}" data-act="yolo" title="${sessYoloPending ? yoloPendingLabel(sessYoloPending) : (sess.yolo ? "YOLO enabled — click or press Y to turn off" : "YOLO off — click or press Y to enable")}" aria-label="Toggle YOLO mode">${yoloIconSVG("yolo-svg yolo-svg-btn")}</button>`
    : "";
  const surfaceLabel = nonAgent ? "Snapshot" : S.target?.layout.mux === "rex" ? "Chat" : "Pretty";
  let modeBtn = "";
  if (!isMobile() && hasViewChoice(pane)) {
    const reason = ptyUnavailable(pane);
    const label = terminalLabel(pane);
    const title = reason || (mode === "surface" ? `Switch to ${label === "Screen" ? "live Rex screen" : "raw PTY terminal"} (Ctrl-s t or t)` : `Return pane to ${surfaceLabel} view (Ctrl-s t)`);
    modeBtn = `<button type="button" class="pane-chip${mode === "pty" ? " on" : ""}" data-act="flip" title="${esc(title)}">${mode === "surface" ? label + (reason ? "?" : "") : surfaceLabel}</button>`;
  }
  const attachBtn = acts.canAttachPTY
    ? `<button type="button" class="pane-chip" data-act="pty-attach" title="Attach files or images (inserts path into ${terminalLabel(pane)})" aria-label="Attach files">${ATTACH_CLIP_SVG}</button>`
    : "";
  const closeBtn = paneCount > 1 && acts.canClosePane
    ? `<button type="button" class="pane-chip danger" data-act="close" aria-label="Close pane" title="Close this pane (Ctrl-s x)">×</button>`
    : "";

  foot.innerHTML = `<div class="pane-foot-left">
      <div class="pane-identity">
        <span class="pane-title" title="${esc(title)}">${esc(title)}</span>
        ${details ? `<span class="pane-cwd" title="${esc(details)}">${esc(details)}</span>` : ""}
      </div>
      ${statusLabel}
    </div>
    <div class="pane-foot-right">
      ${ctxWidget}
      ${yoloBtn}
      ${attachBtn}
      ${modeBtn}
      ${closeBtn}
    </div>`;

  foot.querySelector('[data-act="yolo"]')?.addEventListener("click", (e) => {
    e.stopPropagation();
    if (sess) toggleYoloBySession(sess);
  });
  foot.querySelector('[data-act="pty-attach"]')?.addEventListener("click", (e) => {
    e.stopPropagation();
    if (!S.readOnly) tile.querySelector(".pane-file-in")?.click();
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

function syncSurfacePosition(sc, st) {
  if (!sc.clientHeight) return;
  const gap = sc.scrollHeight - sc.scrollTop - sc.clientHeight;
  st.stickToBottom = gap <= 48;
  sc.parentElement.querySelector(".surf-jump-btn").inert = st.stickToBottom;
}

function stopFollowing(sc) {
  if (sc._followFrame) cancelAnimationFrame(sc._followFrame);
  sc._followFrame = 0;
}

function pinSurfaceBottom(sc, st, smooth = false) {
  st.stickToBottom = true;
  sc.parentElement.querySelector(".surf-jump-btn").inert = true;
  if (sc._followFrame) return;
  const from = sc.scrollTop;
  const gap = sc.scrollHeight - sc.clientHeight - from;
  // Never scroll through a whole newly opened history or animate when the
  // reader opted out. Only follow short additions at the live edge.
  if (!smooth || gap < 4 || gap > sc.clientHeight * 0.75 || window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
    sc.scrollTop = sc.scrollHeight;
    sc._pinnedTop = sc.scrollTop;
    return;
  }
  const start = performance.now();
  const step = now => {
    sc._followFrame = 0;
    if (!sc.isConnected || !st.stickToBottom || st.searchQuery.trim()) return;
    const t = Math.max(0, Math.min(1, (now - start) / 150));
    sc.scrollTop = from + (sc.scrollHeight - sc.clientHeight - from) * (1 - (1 - t) ** 3);
    if (t < 1) sc._followFrame = requestAnimationFrame(step);
    else sc._pinnedTop = sc.scrollTop;
  };
  sc._followFrame = requestAnimationFrame(step);
}

const ATTACH_CLIP_SVG = `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M21.44 11.05l-9.19 9.19a6 6 0 0 1-8.49-8.49l9.19-9.19a4 4 0 0 1 5.66 5.66l-9.2 9.19a2 2 0 0 1-2.83-2.83l8.49-8.48"/></svg>`;
const ATTACH_PLUS_SVG = `<svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" aria-hidden="true"><path d="M8 3.25v9.5M3.25 8h9.5"/></svg>`;
const MORE_DOTS_SVG = `<svg width="18" height="18" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><circle cx="3.2" cy="8" r="1.25"/><circle cx="8" cy="8" r="1.25"/><circle cx="12.8" cy="8" r="1.25"/></svg>`;
const ATTACH_FILE_SVG = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 2.5h5.5L13 6v7.5a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-10a1 1 0 0 1 1-1z"/><path d="M9.5 2.5V6H13"/></svg>`;
const SEND_ARROW_SVG = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M8 13V3.5M4 7.5L8 3.5l4 4"/></svg>`;
const QUEUE_ARROW_SVG = `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M3.5 3.5v4.5a2 2 0 0 0 2 2h7"/><path d="M9.5 7l3 3-3 3"/></svg>`;
const STOP_SQUARE_SVG = `<svg width="10" height="10" viewBox="0 0 12 12" fill="currentColor" aria-hidden="true"><rect x="2" y="2" width="8" height="8" rx="1.5"/></svg>`;

function syncComposerButtons(wrap) {
  if (!wrap) return;
  const ta = wrap.querySelector(".surf-cmd-in");
  const sendBtn = wrap.querySelector(".surf-send-btn");
  const mobStopBtn = wrap.querySelector(".surf-mob-stop-btn");
  const hasText = !!(ta && ta.value.trim()) || wrap.dataset.uploading === "1";
  if (sendBtn) sendBtn.classList.toggle("is-empty", !hasText);
  const showMobStop = wrap.dataset.canStop === "1" && !hasText;
  if (mobStopBtn) mobStopBtn.hidden = !showMobStop;
  if (sendBtn) sendBtn.classList.toggle("mob-hidden", showMobStop);
}

export function removeQuotedToken(text, token) {
  const src = String(text || "");
  const tok = String(token || "");
  if (!tok) return src;
  const idx = src.indexOf(tok);
  if (idx < 0) return src;
  let start = idx;
  let end = idx + tok.length;
  if (end < src.length && src[end] === " ") {
    end++;
  } else if (start > 0 && src[start - 1] === " ") {
    start--;
  }
  return src.slice(0, start) + src.slice(end);
}

const MAX_ATTACHMENT_BYTES = 50 * 1024 * 1024;

function renderPaneAttachments(pane) {
  const T = S.target;
  if (!T || !pane) return;
  const tile = T.tileEls[pane.pane_id];
  if (!tile) return;
  const strip = tile.querySelector(".surf-attach-strip");
  if (!strip) return;
  const st = ensurePaneTurnState(pane);
  const items = st.attachments || [];
  const wrap = tile.querySelector(".surf-wrap");
  if (wrap) {
    wrap.dataset.uploading = st.uploads.length ? "1" : "0";
    syncComposerButtons(wrap);
    st.draftSync?.paint();
    const waiting = wrap.querySelector(".surf-upload-send");
    if (waiting) {
      const first = st.uploadSends.find(job => !job.sending);
      waiting.hidden = !first;
      const pending = first?.jobs.find(job => job.pct < 100);
      const pct = pending && pending.pct >= 0 ? ` ${pending.pct}%` : "";
      const label = pending ? `Sending after upload${pct}` : first?.jobs.length ? "Saving attachment before send" : "Waiting to send";
      const message = first ? `${label} · ${first.text.trim() || first.jobs[0]?.label || "Attachment"}` : "";
      if (waiting.textContent !== message) waiting.textContent = message;
    }
  }
  const upErr = st.uploadError;
  const attachBtn = tile.querySelector('[data-act="attach"]');
  if (attachBtn) attachBtn.classList.toggle("is-busy", !!st.uploads.length);
  if (!items.length && !st.uploads.length && !upErr) {
    strip.hidden = true;
    strip.innerHTML = "";
    return;
  }
  strip.hidden = false;
  const parts = [];
  for (const prog of st.uploads) {
    const pctText = prog.pct >= 0 ? `${prog.pct}%` : "";
    const bytesText = prog.total > 0 ? `${humanBytes(prog.loaded)} / ${humanBytes(prog.total)}` : "";
    const detail = [pctText, bytesText].filter(Boolean).join(" · ");
    parts.push(`<div class="attach-chip attach-progress">
      <span class="spin-glyph surf-live-spin" aria-hidden="true">${SPINNER[S.frame % SPINNER.length]}</span>
      <span class="attach-meta">
        <span class="attach-name">${prog.pct === 100 ? "Saving" : "Uploading"} ${esc(prog.label)}</span>
        <span class="attach-size">${esc(detail || "starting…")}</span>
      </span>
    </div>`);
  }
  if (upErr) {
    parts.push(`<div class="attach-chip attach-err" role="alert">
      <span class="attach-meta">
        <span class="attach-name">${esc(upErr)}</span>
      </span>
      <button type="button" class="attach-rm" data-att-err-clr="1" title="Dismiss upload error" aria-label="Dismiss upload error">×</button>
    </div>`);
  }
  items.forEach((att, idx) => {
    const thumbSrc = att.blobURL || att.preview_url || "";
    const thumb = att.kind === "image" && thumbSrc
      ? `<button type="button" class="attach-thumb-btn" data-media-open="1" data-media-src="${esc(att.preview_url || thumbSrc)}" data-media-path="${esc(att.path)}" data-media-kind="image" data-media-name="${esc(att.name)}" title="Preview ${esc(att.name)}"><img src="${esc(thumbSrc)}" alt="${esc(att.name)}"></button>`
      : `<span class="attach-file-ico">${ATTACH_FILE_SVG}</span>`;
    parts.push(`<div class="attach-chip" data-att-idx="${idx}">
      ${thumb}
      <button type="button" class="attach-meta" data-copy-path="${esc(att.path)}" title="Click to copy path: ${esc(att.path)}">
        <span class="attach-name">${esc(att.name)}</span>
        <span class="attach-size">${esc(humanBytes(att.size))}</span>
      </button>
      <button type="button" class="attach-rm" data-att-rm="${idx}" title="Remove attachment" aria-label="Remove attachment">×</button>
    </div>`);
  });
  strip.innerHTML = parts.join("");

  strip.querySelector("[data-att-err-clr]")?.addEventListener("click", (e) => {
    e.stopPropagation();
    st.uploadError = "";
    st.draftSync?.schedule();
    renderPaneAttachments(pane);
  });
  strip.querySelectorAll("[data-att-rm]").forEach((btn) => {
    btn.addEventListener("click", (e) => {
      e.stopPropagation();
      const idx = Number(btn.dataset.attRm);
      const removed = (st.attachments || []).splice(idx, 1)[0];
      if (removed) {
        if (removed.blobURL) { try { URL.revokeObjectURL(removed.blobURL); } catch {} }
        const ta = tile.querySelector(".surf-cmd-in");
        if (ta && removed.quoted) {
          ta.value = removeQuotedToken(ta.value, removed.quoted);
          st.draft = ta.value;
          ta.style.height = "auto";
          ta.style.height = ta.scrollHeight + "px";
          syncComposerButtons(tile.querySelector(".surf-wrap"));
        } else if (removed.quoted && st.draft) {
          st.draft = removeQuotedToken(st.draft, removed.quoted);
        }
        st.draftSync?.edit();
      }
      renderPaneAttachments(pane);
    });
  });
}

function insertPathsIntoTextarea(ta, quotedPaths) {
  if (!ta || !quotedPaths.length) return;
  const snippet = quotedPaths.join(" ");
  const start = typeof ta.selectionStart === "number" ? ta.selectionStart : ta.value.length;
  const end = typeof ta.selectionEnd === "number" ? ta.selectionEnd : ta.value.length;
  const before = ta.value.slice(0, start);
  const after = ta.value.slice(end);
  const lead = before && !/\s$/.test(before) ? " " : "";
  const trail = after && !/^\s/.test(after) ? " " : " ";
  ta.value = before + lead + snippet + trail + after;
  const nextPos = before.length + lead.length + snippet.length + 1;
  try { ta.setSelectionRange(nextPos, nextPos); } catch {}
  ta.style.height = "auto";
  ta.style.height = ta.scrollHeight + "px";
  ta.focus();
}

export async function uploadPaneFiles(pane, fileList) {
  const T = S.target;
  if (!T || !pane || S.readOnly) {
    if (S.readOnly) flash("read-only mode", true);
    return;
  }
  const st = ensurePaneTurnState(pane);
  const rawFiles = Array.from(fileList || []).filter(Boolean);
  if (!rawFiles.length) return;
  const files = rawFiles.filter((f) => f.size > 0);
  const setUploadErr = (msg) => {
    st.uploadError = msg;
    renderPaneAttachments(pane);
    flash(msg, true);
  };
  if (files.length !== rawFiles.length) {
    setUploadErr("Selected file is empty or not downloaded locally");
    return;
  }
  if (files.length > 10) {
    setUploadErr("Attach at most 10 files at a time");
    return;
  }
  const totalBytes = files.reduce((sum, f) => sum + (f.size || 0), 0);
  if (totalBytes > MAX_ATTACHMENT_BYTES) {
    setUploadErr(`Upload exceeds ${Math.round(MAX_ATTACHMENT_BYTES / (1024 * 1024))} MiB limit (${humanBytes(totalBytes)})`);
    return;
  }
  const sess = paneSession(pane);
  const sessKeyBefore = sessionKey(sess);
  const locBeforeKey = locCacheKey(T.layout?.location);
  const mode = effectivePaneMode(pane);
  const pinStream = mode === "pty" && pinnedTerminal(pane);
  const screen = pinStream ? T.ptyMap[pane.pane_id] : null;
  if (pinStream && screen?.status !== "connected") {
    flash(`Wait for ${terminalLabel(pane)} before attaching files.`, true);
    return;
  }
  if (mode === "surface" && !canInteractSession(sess)) return;
  const auth = S.authEpoch;
  const controller = new AbortController();
  activeUploadControllers.add(controller);
  const label = files.length === 1 ? (files[0].name || "file") : `${files.length} files`;
  const job = { label, loaded: 0, total: totalBytes, pct: 0, mode, owner: sessKeyBefore, controller };
  st.uploadError = "";
  st.uploads.push(job);
  renderPaneAttachments(pane);
  let lastProgressRender = 0;
  job.promise = ax.upload(sessKeyBefore ? sess : null, files, (loaded, total) => {
    if (auth !== S.authEpoch || controller.signal.aborted) return;
    const now = Date.now();
    const pct = total > 0 ? Math.min(100, Math.round(loaded / total * 100)) : -1;
    if (pct < 100 && now - lastProgressRender < 120) return;
    lastProgressRender = now;
    Object.assign(job, { loaded, total: total || totalBytes, pct });
    const current = uploadPane(st, sessKeyBefore);
    if (current) renderPaneAttachments(current);
  }, { signal: controller.signal }).then(list => {
    return list.map((a, i) => ({ ...a, quoted: quotePathForPrompt(a.path), file: files[i] }));
  });
  let uploaded;
  try {
    uploaded = await job.promise;
  } catch (err) {
    if (job.claimed || auth !== S.authEpoch || controller.signal.aborted) return; // The submitted message owns recovery or login changed.
    st.uploadError = err.message || "Upload failed";
    if (uploadPane(st, sessKeyBefore)) flash(st.uploadError, true);
  } finally {
    activeUploadControllers.delete(controller);
    st.uploads = st.uploads.filter(j => j !== job);
  }
  if (job.claimed || auth !== S.authEpoch || controller.signal.aborted) return;
  const curPane = uploadPane(st, sessKeyBefore);
  if (uploaded && !curPane && mode === "surface" && recentChats.get(sessKeyBefore) === st) {
    st.attachments.push(...uploaded.map(previewAttachment));
    st.draft = [st.draft, ...uploaded.map(a => a.quoted)].filter(Boolean).join(" ") + " ";
    if (!st.draftSync) drafts.set(st.key, st.draft);
    return;
  }
  if (!uploaded || !curPane || effectivePaneMode(curPane) !== mode || (mode === "pty" && (S.target !== T || locCacheKey(T.layout.location) !== locBeforeKey || curPane.pane_id !== pane.pane_id))) {
    if (uploaded) st.uploadError = "Session changed. Reattach the file before sending.";
    if (curPane) renderPaneAttachments(curPane);
    return;
  }
  const quoted = uploaded.map(a => a.quoted);
  // A clipboard permission request must never hold up attaching or sending.
  try { navigator.clipboard?.writeText(uploaded.map(a => a.path).join("\n")).catch(() => {}); } catch {}
  if (mode === "pty") {
    const ptySt = T.ptyMap[pane.pane_id];
    if (ptySt?.status === "connected" && (!screen || ptySt === screen) && !ptySt.exited && ptySt.ws?.open) {
      const encoder = new TextEncoder();
      ptySt.sendBytes(encoder.encode(quoted.join(" ") + " "));
      try { ptySt.xterm?.focus(); } catch {}
      flash(`attached & pasted ${uploaded.length === 1 ? uploaded[0].path : `${uploaded.length} paths`}`);
    } else {
      flash(`Uploaded ${label} (${terminalLabel(pane)} not connected)`, true);
    }
    return;
  }

  st.attachments.push(...uploaded.map(previewAttachment));
  const tile = S.target.tileEls[curPane.pane_id];
  const ta = tile?.querySelector(".surf-cmd-in");
  if (ta && ta.isConnected) {
    insertPathsIntoTextarea(ta, quoted);
    st.draft = ta.value;
  } else {
    st.draft = [st.draft, ...quoted].filter(Boolean).join(" ") + " ";
  }
  renderPaneAttachments(curPane);
}

function previewAttachment({ file, ...att }) {
  return { ...att, blobURL: att.kind === "image" ? URL.createObjectURL(file) : "" };
}

function uploadPane(st, key) {
  const T = S.target;
  return T?.layout?.panes?.find(p => T.paneTurns[p.pane_id] === st && sessionKey(paneSession(p)) === key);
}

function hasFilePayload(dt) {
  if (!dt) return false;
  if (dt.files && dt.files.length > 0) return true;
  if (dt.types && Array.from(dt.types).includes("Files")) return true;
  return false;
}

function bindPaneDropAndPaste(tile) {
  let dragDepth = 0;
  const overlay = tile.querySelector(".pane-drop-overlay");
  const showOverlay = (on) => {
    if (overlay) overlay.hidden = !on;
    tile.classList.toggle("drop-active", !!on);
  };
  tile.addEventListener("dragenter", (e) => {
    if (S.readOnly || !hasFilePayload(e.dataTransfer)) return;
    e.preventDefault();
    dragDepth++;
    showOverlay(true);
  });
  tile.addEventListener("dragover", (e) => {
    if (S.readOnly || !hasFilePayload(e.dataTransfer)) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = "copy";
    showOverlay(true);
  });
  tile.addEventListener("dragleave", (e) => {
    if (!dragDepth) return;
    dragDepth = Math.max(0, dragDepth - 1);
    if (dragDepth === 0) showOverlay(false);
  });
  tile.addEventListener("drop", (e) => {
    dragDepth = 0;
    showOverlay(false);
    if (S.readOnly || !hasFilePayload(e.dataTransfer)) return;
    e.preventDefault();
    e.stopPropagation();
    selectTargetPane(tile.dataset.paneId, false);
    const pane = targetPaneById(tile.dataset.paneId);
    if (pane && e.dataTransfer.files?.length) uploadPaneFiles(pane, e.dataTransfer.files);
  });
  tile.addEventListener("paste", (e) => {
    if (S.readOnly) return;
    const files = e.clipboardData?.files;
    if (!files || !files.length) return;
    e.preventDefault();
    e.stopPropagation();
    const pane = targetPaneById(tile.dataset.paneId);
    if (pane) uploadPaneFiles(pane, files);
  }, true);
}

function bindComposerDraft(body, pane, st) {
  const session = paneSession(pane);
  if (!st?.key || !S.authIdentity?.draft_scope || S.readOnly || isNonAgentPane(session)) return;
  const sync = st.draftSync ??= new SharedDraft(st, session);
  const wrap = body.querySelector(".surf-wrap");
  const ta = wrap.querySelector(".surf-cmd-in");
  const box = wrap.querySelector(".surf-draft");
  const button = name => box.querySelector(`[data-draft="${name}"]`);
  const current = () => {
    const p = targetPaneById(pane.pane_id);
    return p && ta.isConnected && S.target.paneTurns[p.pane_id] === st && sessionKey(paneSession(p)) === st.key ? p : null;
  };
  const view = sync.view = {
    box, mine: button("mine"), shared: button("shared"), retry: button("retry"), stage: button("stage"),
    setStaging(staging) {
      const p = current();
      if (p) wrap.querySelector(".surf-send-btn").disabled = staging || !allows(paneSession(p), "send");
    },
    sensitive: () => paneSession(current())?.waiting === "auth" || st.liveStatus?.phase === "waiting_auth",
    canSync: () => {
      const cur = paneSession(current());
      if (isFocusedInspectionStale(cur)) return false;
      const info = focusedInspection(cur);
      return !info || inspectionAllows(info, "draft");
    },
    stageProof() {
      const p = current(), session = paneSession(p);
      if (!p || p !== activeTargetPane() || !session?.managed_run_id || !allows(session, "stage") || ptyUnavailable(p) ||
          session.waiting || st.liveStatus?.phase?.startsWith("waiting_")) return null;
      return { session, info: focusedInspection(session) };
    },
    apply() {
      if (!current() || ta.value === st.draft) return;
      ta.value = st.draft;
      autoSizeTextarea(ta);
      syncComposerButtons(wrap);
    },
    recover: () => renderSendRecovery(st, wrap),
  };
  view.mine.onclick = () => sync.resolve(false);
  view.shared.onclick = () => sync.resolve(true);
  view.retry.onclick = () => sync.sync(true);
  view.stage.onclick = () => sync.stage();
  if (pane === activeTargetPane()) sync.sync(true);
  sync.paint();
}

export function buildPaneSurfaceDOM(body, pane) {
  body.querySelector(".surf-scroll")?._ro?.disconnect();
  body.innerHTML = `<div class="surf-wrap">
    <div class="surf-search" hidden>
      <span class="c-cyan-b">/</span>
      <input class="surf-search-in" type="text" title="Search output in this pane (Enter next match, Esc close)" placeholder="Find in chat" aria-label="Find in chat" autocomplete="off" spellcheck="false">
      <span class="surf-search-cnt c-dim mono" style="font-size:11px"></span>
      <button type="button" class="surf-search-nav" data-search-step="-1" aria-label="Previous match" title="Previous match (N)">↑</button>
      <button type="button" class="surf-search-nav" data-search-step="1" aria-label="Next match" title="Next match (n)">↓</button>
      <button type="button" class="surf-search-close" aria-label="Close search" title="Close search (Esc)">×</button>
    </div>
    <div class="surf-alert" hidden></div>
    <div class="surf-permission" role="status" hidden></div>
    <div class="surf-body">
      <div class="surf-scroll">
        <div class="surf-turns"></div>
        <div class="surf-stream surf-transient" hidden>
          <div class="surf-output" hidden></div>
          <div class="pv-turn turn-error" role="alert" hidden>
            <div class="pv-turn-head"><span class="pv-role c-red">Request failed</span></div>
            <div class="pv-turn-body"></div>
          </div>
        </div>
        <div class="surf-status-dock" hidden></div>
        <div class="surf-stream surf-outbox" role="status" hidden></div>
      </div>
      <button type="button" class="surf-jump-btn" title="Jump to latest output" inert>↓ Latest</button>
    </div>
    <div class="surf-failed" role="status" hidden></div>
    <div class="surf-failed surf-draft" role="status" style="flex-wrap:wrap;background:transparent" hidden>
      <span class="c-dim"></span>
      <button type="button" class="term-btn sm" data-draft="mine" hidden>Keep mine</button>
      <button type="button" class="term-btn sm" data-draft="shared" hidden>Use shared</button>
      <button type="button" class="term-btn sm" data-draft="retry" hidden>Retry sync</button>
      <button type="button" class="term-btn sm" data-draft="stage" title="Append the saved draft to the managed terminal without Enter" hidden>Stage in PTY</button>
    </div>
    <div class="surf-upload-send ax-busy" role="status" hidden></div>
    <div class="surf-dock"${S.readOnly ? " hidden" : ""}>
      <div class="surf-composer-wrap">
        <form class="surf-cmd"${S.readOnly ? " hidden" : ""}>
          <div class="surf-composer-card">
            <div class="surf-attach-strip" hidden></div>
            <textarea class="surf-cmd-in" rows="1" aria-label="Message agent" title="Send a message to this Session (Enter sends · Shift+Enter newline · Drop or paste files)" placeholder="Message agent…" autocomplete="off"></textarea>
            <input type="file" class="surf-file-in" multiple hidden>
            <div class="surf-composer-bar">
              <div class="surf-composer-left">
                <button type="button" class="surf-tool-btn" data-act="attach" title="Attach files or images (or drag &amp; drop / paste)" aria-label="Attach files"><span class="surf-attach-desk">${ATTACH_CLIP_SVG}<span>Attach</span></span><span class="surf-attach-mob">${ATTACH_PLUS_SVG}</span></button>
                <span class="surf-composer-hint">Enter send · Shift+Enter newline · drop or paste files</span>
              </div>
              <div class="surf-composer-right">
                <button type="button" class="surf-mob-stop-btn" data-act="mob-stop" aria-label="Stop active turn" title="Stop active turn (Ctrl-C)" hidden>${STOP_SQUARE_SVG}</button>
                <button type="submit" class="surf-send-btn is-empty" aria-label="Send message" title="Send message (Enter)">${SEND_ARROW_SVG}<span>Send</span></button>
              </div>
            </div>
          </div>
        </form>
      </div>
    </div>
  </div>`;

  const sc = body.querySelector(".surf-scroll");
  const jumpBtn = body.querySelector(".surf-jump-btn");

  let observedHeight = sc.clientHeight;
  for (const event of ["touchstart", "wheel", "pointerdown", "keydown"]) {
    sc.addEventListener(event, () => stopFollowing(sc), { passive: true });
  }
  const syncStickyFromScroll = () => {
    if (sc._followFrame || (sc._ro && sc.clientHeight !== observedHeight)) return;
    const p = targetPaneById(pane.pane_id);
    if (p) syncSurfacePosition(sc, ensurePaneTurnState(p));
  };
  sc.addEventListener("scroll", () => {
    // A scroll from our own write can arrive after content grew again, before
    // ResizeObserver. A larger gap at the same position isn't a reader scroll.
    if (jumpBtn.inert && sc.scrollTop === sc._pinnedTop) return;
    syncStickyFromScroll();
  }, { passive: true });
  sc.addEventListener("toggle", (ev) => {
    const det = ev.target;
    const tk = det?.dataset?.traceKey;
    const p = tk && !sc._rendering && targetPaneById(pane.pane_id);
    if (!p) return syncStickyFromScroll();
    const st = ensurePaneTurnState(p);
    const rows = det.open && sc._traceRows?.get(tk);
    if (rows) {
      det.querySelector(".surf-trace-list").innerHTML = rows();
      sc._traceRows.delete(tk);
    }
    if (det.open) {
      hydrateMermaid(det, {
        scrollEl: sc,
        scopeId: `trace:${pane.pane_id}`,
        isPinnedBottom: () => st.stickToBottom !== false && !(st.searchQuery || "").trim(),
      });
    }
    if (st.searchQuery.trim()) return syncStickyFromScroll();
    const opened = det.open && !st.openTraces.has(tk);
    recordToggleState(det.open, tk, st.openTraces, st.closedTraces);
    if (opened && det.dataset.turnKey && st.traceSummary) {
      st.stickToBottom = false;
      if (!st.inFlight) loadPaneTurns(p);
    } else {
      syncStickyFromScroll();
    }
  }, true);
  jumpBtn.addEventListener("click", () => {
    const p = targetPaneById(pane.pane_id);
    if (p) pinSurfaceBottom(sc, ensurePaneTurnState(p));
  });
  if (typeof ResizeObserver === "function") {
    const ro = new ResizeObserver(() => {
      if (!sc.isConnected) { ro.disconnect(); return; }
      observedHeight = sc.clientHeight;
      const p = targetPaneById(pane.pane_id);
      if (!p) return;
      const st = ensurePaneTurnState(p);
      if (st.stickToBottom && !st.searchQuery.trim()) {
        pinSurfaceBottom(sc, st);
      } else {
        syncSurfacePosition(sc, st);
      }
    });
    ro.observe(sc);
    // History, live activity and the outbox reflow independently of the viewport.
    for (const child of sc.children) ro.observe(child);
    sc._ro = ro;
  }

  const searchIn = body.querySelector(".surf-search-in");
  searchIn.addEventListener("input", () => {
    const p = targetPaneById(pane.pane_id);
    if (!p) return;
    const st = ensurePaneTurnState(p);
    st.searchQuery = searchIn.value;
    st.searchIdx = 0;
    renderPaneSurface(p);
    if (st.traceSummary && st.searchQuery.trim() && !st.inFlight) loadPaneTurns(p);
  });
  body.querySelectorAll(".surf-search-nav[data-search-step]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const p = targetPaneById(pane.pane_id);
      if (!p) return;
      const st = ensurePaneTurnState(p);
      const hits = sc.querySelectorAll("mark.pv-hit");
      if (!hits.length) return;
      hits.forEach((h) => h.classList.remove("cur"));
      const delta = Number(btn.dataset.searchStep) || 1;
      st.searchIdx = ((st.searchIdx + delta) % hits.length + hits.length) % hits.length;
      hits[st.searchIdx].classList.add("cur");
      hits[st.searchIdx].scrollIntoView({ block: "center" });
      const cntEl = body.querySelector(".surf-search-cnt");
      if (cntEl) cntEl.textContent = `${st.searchIdx + 1}/${hits.length}`;
    });
  });
  body.querySelector(".surf-search-close")?.addEventListener("click", () => {
    const p = targetPaneById(pane.pane_id);
    if (!p) return;
    const st = ensurePaneTurnState(p);
    st.searchOpen = false;
    st.searchQuery = "";
    st.searchIdx = -1;
    searchIn.value = "";
    renderPaneSurface(p);
  });

  const wrapEl = body.querySelector(".surf-wrap");
  const ta = body.querySelector(".surf-cmd-in");
  const syncSendEmpty = () => syncComposerButtons(wrapEl);
  const autoSize = () => autoSizeTextarea(ta);
  const initSt = ensurePaneTurnState(pane);
  renderSendRecovery(initSt, wrapEl);
  if (initSt && initSt.draft) {
    ta.value = initSt.draft;
    autoSize();
  }
  syncSendEmpty();
  bindComposerDraft(body, pane, initSt);
  ta.addEventListener("input", () => {
    const p = targetPaneById(pane.pane_id);
    if (!p || S.target.paneTurns[p.pane_id] !== initSt || initSt.key !== sessionKey(paneSession(p))) return;
    initSt.draft = ta.value;
    initSt.draftSync?.edit();
    autoSize();
    syncSendEmpty();
  });
  // A touch submission can immediately replace Send with Stop in the same
  // spot. Do not convert the second tap of a double tap into an interrupt.
  let lastSubmit = -Infinity;
  body.querySelector('[data-act="mob-stop"]')?.addEventListener("click", (e) => {
    e.preventDefault();
    e.stopPropagation();
    if (e.detail && performance.now() - lastSubmit < 350) return;
    const p = targetPaneById(pane.pane_id);
    if (p) interruptPane(p);
  });
  ta.addEventListener("focus", () => {
    selectTargetPane(pane.pane_id, true);
    initSt.draftSync?.sync(true);
    requestAnimationFrame(() => { if (ta.isConnected) autoSize(); });
  });
  ta.addEventListener("blur", () => {
    setTimeout(() => { if (ta.isConnected) autoSize(); }, 150);
  });
  let composing = false;
  ta.addEventListener("compositionstart", () => { composing = true; });
  ta.addEventListener("compositionend", () => { composing = false; });
  ta.addEventListener("keydown", (e) => {
    if (e.key === "Escape") {
      e.preventDefault();
      ta.blur();
    } else if (e.key === "Enter" && !e.shiftKey && !composing && !e.isComposing && e.keyCode !== 229) {
      e.preventDefault();
      if (!e.repeat) body.querySelector(".surf-cmd").requestSubmit();
    }
  });

  // Keep the keyboard and caret in place when tapping Send. Submission still
  // goes through the form for touch, keyboard and assistive technology alike.
  body.querySelector(".surf-send-btn").addEventListener("pointerdown", (e) => {
    if (e.button === 0 && document.activeElement === ta) e.preventDefault();
  });
  body.querySelector(".surf-cmd").addEventListener("submit", (e) => {
    e.preventDefault();
    const text = ta.value;
    if (composing || S.readOnly || (!text.trim() && wrapEl.dataset.uploading !== "1")) return;
    const p = targetPaneById(pane.pane_id);
    if (!p || !p.session_id || S.target.paneTurns[p.pane_id] !== initSt || initSt.key !== sessionKey(paneSession(p))) return;
    lastSubmit = performance.now();
    void sendPaneCommand(p, text, ta, autoSize);
  });

  const fileIn = body.querySelector(".surf-file-in");
  body.querySelector('[data-act="attach"]')?.addEventListener("click", () => {
    if (!S.readOnly) fileIn?.click();
  });
  fileIn?.addEventListener("change", () => {
    const p = targetPaneById(pane.pane_id);
    const picked = Array.from(fileIn.files || []);
    fileIn.value = "";
    if (p && picked.length) uploadPaneFiles(p, picked);
  });

  const statusDock = body.querySelector(".surf-status-dock");
  statusDock?.addEventListener("click", (e) => {
    const stopBtn = e.target.closest('[data-act="int"]');
    if (stopBtn) {
      e.stopPropagation();
      const p = targetPaneById(pane.pane_id);
      if (p) interruptPane(p);
      return;
    }
    if (e.target.closest(".chat-code-copy")) return;
    const toggleBtn = e.target.closest('[data-act="toggle-live-guts"]');
    if (toggleBtn) {
      e.stopPropagation();
      const p = targetPaneById(pane.pane_id);
      if (!p) return;
      const st = ensurePaneTurnState(p);
      st.liveGutsOpen = !st.liveGutsOpen;
      st.stepsExpanded = st.liveGutsOpen;
      renderPaneStatusDock(body.querySelector(".surf-wrap"), p, paneSession(p), st);
      const next = statusDock.querySelector('[data-act="toggle-live-guts"]');
      if (e.detail === 0) next?.focus({ preventScroll: true });
      if (st.liveGutsOpen) {
        stopFollowing(sc);
        st.stickToBottom = false;
        next?.scrollIntoView({ block: "nearest" });
      }
    }
  });
  statusDock?.addEventListener("toggle", (ev) => {
    if (statusDock._rendering) return;
    const det = ev.target;
    const lk = det && det.dataset ? det.dataset.liveKey : "";
    if (!lk) return;
    const p = targetPaneById(pane.pane_id);
    if (!p) return;
    const st = ensurePaneTurnState(p);
    recordToggleState(det.open, lk, st.openLiveItems, st.closedLiveItems);
  }, true);
  renderPaneAttachments(pane);
}

function renderSendRecovery(st, wrap) {
  const box = wrap?.querySelector(".surf-failed");
  if (!box) return;
  const failed = st.failedDrafts?.[0];
  box.hidden = !failed;
  if (!failed) return;
  box.innerHTML = `<span>${failed.uncertain ? "Delivery unconfirmed" : "Message unsent"}</span><button type="button" class="term-btn">Restore draft</button>`;
  box.querySelector("button").onclick = () => {
    if (st.uploads.length) return flash("Finish attaching files to your current draft first.", true);
    const ta = wrap.querySelector(".surf-cmd-in");
    st.failedDrafts.shift();
    if (ta.value || st.attachments.length) {
      st.failedDrafts.push({ text: ta.value, attachments: st.attachments, uploadError: st.uploadError, draft: true });
    }
    st.attachments = failed.attachments;
    st.uploadError = failed.uploadError || "";
    ta.value = failed.text;
    ta.dispatchEvent(new window.Event("input", { bubbles: true }));
    renderPaneAttachments(targetPaneById(wrap.closest(".ax-pane").dataset.paneId));
    renderSendRecovery(st, wrap);
    ta.focus();
  };
  if (failed.draft) box.querySelector("span").textContent = "Saved draft";
}

function renderPaneOutbox(wrap, st) {
  if (!renderOutgoing(wrap?.querySelector(".surf-outbox"), st.outbox)) return;
  const sc = wrap.querySelector(".surf-scroll");
  if (st.stickToBottom && !st.searchQuery.trim()) pinSurfaceBottom(sc, st);
}

export async function sendPaneCommand(pane, text, ta, autoSize) {
  const T = S.target;
  if (!T || !pane || !pane.session_id) return;
  const sess = paneSession(pane);
  if (!canInteractSession(sess)) return;
  const st = ensurePaneTurnState(pane);
  const sync = st.draftSync;
  if (sync && !sync.current()) return flash("Login changed. Reopen this Session.", true);
  if (st.uploadError) return flash("Reattach the file or dismiss the upload error before sending.", true);
  if (!st.uploads.length && isSendPending(sess, text)) return flash("This message is still sending");
  if (st.uploads.some(job => job.mode !== "surface" || job.owner !== st.key)) return flash("Wait for the previous upload to finish", true);
  if (!text.trim() && !st.uploads.length) return;
  const claim = claimPromptInput(st.key, sess.managed_run_id);
  if (!claim) return flash("Staging in PTY. Check the prompt before sending.", true);
  // Claim just the files selected at submit time. A later draft must never
  // acquire their paths, or be overwritten when this upload completes.
  const jobs = st.uploads.splice(0);
  for (const job of jobs) job.claimed = true;
  const owner = sessionKey(sess);
  const prior = st.uploadSends.at(-1);
  const priorSend = st.sendTail;
  const auth = S.authEpoch;
  const scope = sync?.scope ?? S.authIdentity?.draft_scope;
  let release, releaseSend;
  const submission = { text, jobs };
  if (jobs.length || prior) {
    submission.finished = new Promise(resolve => { release = resolve; });
    st.uploadSends.push(submission);
  }
  const sendTurn = { stopQueue: false };
  sendTurn.finished = new Promise(resolve => { releaseSend = resolve; });
  st.sendTail = sendTurn;
  st.stickToBottom = true;
  const prevAttachments = Array.isArray(st.attachments) ? st.attachments : [];
  st.attachments = [];
  st.draft = "";
  drafts.delete(st.key);
  sync?.submitted();
  if (ta) {
    ta.value = "";
    autoSize?.();
    syncComposerButtons(T.tileEls[pane.pane_id]?.querySelector(".surf-wrap"));
  }
  renderPaneAttachments(pane);
  const gen = S.navGen;
  const currentPane = () => uploadPane(st, claim.key);
  const currentOwner = () => auth === S.authEpoch && (!sync || sync.current() || claim.promoted(st));
  let keptOnFailure = false, item, activeSess = sess;
  try {
    if (jobs.length || prior || priorSend) {
      // Preserve submit order across both uploads and rapid text sends.
      const [, , results] = await Promise.all([
        prior?.finished,
        priorSend?.finished,
        Promise.allSettled(jobs.map(j => j.promise)),
      ]);
      if (!currentOwner()) return;
      submission.sending = true;
      const live = currentPane();
      if (live) renderPaneAttachments(live);
      if (st.key !== claim.key || (!live && recentChats.get(claim.key) !== st)) {
        drafts.set(owner, text);
        flash("Session changed. Message not sent. Reattach the file in the original Session.", true);
        return;
      }
      const done = results.flatMap(r => r.status === "fulfilled" ? r.value : []);
      prevAttachments.push(...done.map(previewAttachment));
      if (done.length) text = [text.trimEnd(), ...done.map(a => a.quoted)].filter(Boolean).join(" ");
      const failed = results.find(r => r.status === "rejected");
      const latest = live ? paneSession(live) : S.snap?.sessions?.find(s => sessionKey(s) === owner);
      const changed = claim.key !== owner || (latest && (latest.managed_run_id !== sess.managed_run_id || isFocusedInspectionStale(latest) || !allows(latest, "send")));
      if (priorSend?.stopQueue || failed || changed || S.readOnly || isSendPending(sess, text)) {
        if (priorSend?.stopQueue) sendTurn.stopQueue = true;
        const reason = failed
          ? `Upload failed: ${failed.reason.message}. Reattach before sending.`
          : priorSend?.stopQueue
            ? "Earlier message did not complete. Check the chat before sending."
            : "Message not sent. Check this Session.";
        if (failed && !st.draft && !st.uploads.length) st.uploadError = reason;
        throw Object.assign(new Error(reason), { code: "not_sent", delivery: "rejected" });
      }
      if (latest) activeSess = latest;
    }
    const live = currentPane();
    const queuedSend = isSessionActiveWorking(activeSess, st.liveStatus, st.chat?.live);
    item = beginOutgoing(st.outbox, text, st.loaded ? st.turns : null, st.liveStatus, queuedSend);
    if (live) renderPaneOutbox(S.target.tileEls[live.pane_id]?.querySelector(".surf-wrap"), st);
    await sendSessionText(activeSess, text, item, scope);
    if (!currentOwner()) return;
    finishOutgoing(st.outbox, item);
    const livePane = currentPane();
    if (!livePane) return;
    renderPaneOutbox(S.target.tileEls[livePane.pane_id]?.querySelector(".surf-wrap"), st);
    if (st.outbox.includes(item)) loadPaneTurns(livePane, false, true);
    if (activeSess.state !== "live" && S.navGen === gen) refreshTargetLayout(false);
  } catch (err) {
    if (err.code === "run_changed" || isUncertainSendErr(err)) sendTurn.stopQueue = true;
    const livePane = currentPane();
    const retained = livePane || recentChats.get(st.key) === st;
    if (!retained || !currentOwner()) return;
    if (err.code === "run_changed") {
      markFocusedInspectionStale(activeSess);
      if (S.navGen === gen) refreshTargetLayout(true);
    }
    if (item?.confirmed && isUncertainSendErr(err)) return;
    if (item) finishOutgoing(st.outbox, item, true);
    const liveWrap = livePane && S.target.tileEls[livePane.pane_id]?.querySelector(".surf-wrap");
    renderPaneOutbox(liveWrap, st);
    keptOnFailure = true;
    const uncertain = !!item && isUncertainSendErr(err);
    const liveTa = liveWrap?.querySelector(".surf-cmd-in");
    const currentDraft = liveTa?.value ?? st.draft;
    if (currentDraft || st.attachments.length || st.uploads.length || uncertain || claim.promoted(st)) {
      st.failedDrafts ??= [];
      st.failedDrafts.push({ text, attachments: prevAttachments, uploadError: !item ? err.message : "", uncertain });
      renderSendRecovery(st, liveWrap);
      if (uncertain && livePane) loadPaneTurns(livePane, false, true);
    } else {
      st.attachments = prevAttachments;
      st.draft = text;
      if (!sync) drafts.set(st.key, text);
      else if (!liveTa) sync.edit();
      if (livePane) renderPaneAttachments(livePane);
      if (liveTa) {
        liveTa.value = text;
        liveTa.dispatchEvent(new window.Event("input", { bubbles: true }));
        renderPaneAttachments(livePane);
      }
    }
    flash(!err.httpStatus && !err.code ? "Delivery unconfirmed. Check the chat before retrying." : err.message, true);
  } finally {
    if (st.sendTail === sendTurn) st.sendTail = null;
    releaseSend();
    if (release) {
      st.uploadSends = st.uploadSends.filter(x => x !== submission);
      release();
      const live = currentPane();
      if (live) renderPaneAttachments(live);
    }
    claim.release();
    if (!keptOnFailure) revokeBlobList(prevAttachments);
  }
}

export async function interruptPane(pane) {
  const sess = paneSession(pane);
  if (!canInteractSession(sess, "interrupt")) return;
  const gen = S.navGen;
  try {
    await interruptSession(sess, { progress: "Interrupting Session…" });
    flash("Stop requested (Ctrl-C)");
    const T = S.target;
    const st = T && T.paneTurns[pane.pane_id];
    if (st) {
      setTimeout(() => {
        if (S.target === T && T.paneTurns[pane.pane_id] === st) loadPaneTurns(pane, false);
      }, 600);
    }
  } catch (err) {
    if (err.code === "run_changed" && S.navGen === gen) refreshTargetLayout(true);
    flash(err.message, true);
  }
}

function stepGlyphHTML(status) {
  switch (status) {
    case "done":
      return `<span class="surf-step-ico is-done" aria-label="done">✓</span>`;
    case "in_progress":
      return `<span class="surf-step-ico is-active spin-glyph" aria-label="in progress">${SPINNER[S.frame % SPINNER.length]}</span>`;
    case "failed":
      return `<span class="surf-step-ico is-failed" aria-label="failed">×</span>`;
    default:
      return `<span class="surf-step-ico is-pending" aria-label="pending">○</span>`;
  }
}

function encodeCopyB64(str) {
  try {
    return btoa(unescape(encodeURIComponent(String(str || ""))));
  } catch {
    return "";
  }
}

export function formatTraceDuration(ms) {
  const n = Number(ms || 0);
  if (!Number.isFinite(n) || n <= 0) return "";
  if (n < 1000) return `${Math.round(n)}ms`;
  const sec = n / 1000;
  if (sec < 60) return sec < 10 ? `${sec.toFixed(1)}s` : `${Math.round(sec)}s`;
  const m = Math.floor(sec / 60);
  const s = Math.round(sec % 60);
  return `${m}m ${s}s`;
}

function renderStepRowHTML(status, titleHTML) {
  return `<div class="surf-step-row is-${esc(status || "pending")}">${stepGlyphHTML(status)}<span class="surf-step-title">${titleHTML}</span></div>`;
}

function resolveToggleOpen(key, openSet, closedSet, defaultOpen) {
  if (openSet?.has(key)) return true;
  if (closedSet?.has(key)) return false;
  return defaultOpen;
}

function recordToggleState(open, key, openSet, closedSet) {
  if (open) {
    openSet.add(key);
    closedSet.delete(key);
  } else {
    openSet.delete(key);
    closedSet.add(key);
  }
}

const TRACE_CAT_LABELS = { cmd: "run", read: "read", edit: "edit", write: "write", search: "find", web: "web" };
const TRACE_INPUT_LABELS = { cmd: "Command", edit: "Patch", write: "File", read: "Target", search: "Query" };

function traceCategoryLabel(cat, kind) {
  if (kind === "thought") return "think";
  if (kind === "plan") return "plan";
  if (kind === "subagent" || cat === "subagent") return "agent";
  return TRACE_CAT_LABELS[cat] || "tool";
}

function traceInputLabel(cat, kind) {
  if (kind === "subagent" || cat === "subagent") return "Prompt";
  return TRACE_INPUT_LABELS[cat] || "Input";
}

export function traceItemMatches(it, q) {
  if (!it || !q) return false;
  const ql = q.toLowerCase();
  const hay = [it.summary, it.text, it.name, it.input, it.output];
  if (Array.isArray(it.steps)) {
    for (const s of it.steps) hay.push(s.title);
  }
  for (const h of hay) {
    if (h && String(h).toLowerCase().includes(ql)) return true;
  }
  return false;
}

function isDiffText(cat, raw) {
  if (cat === "edit") return true;
  if (!raw) return false;
  return raw.includes("*** Begin Patch") || (/^- /m.test(raw) && /^\+ /m.test(raw));
}

function renderTracePreBody(raw, diffLike, q) {
  const text = String(raw || "");
  if (!diffLike) return applyHighlight(text, q);
  return text.split("\n").map((ln) => {
    if (ln.startsWith("+") && !ln.startsWith("+++")) {
      return `<span class="md-diff-add">${applyHighlight(ln, q)}</span>`;
    }
    if (ln.startsWith("-") && !ln.startsWith("---")) {
      return `<span class="md-diff-del">${applyHighlight(ln, q)}</span>`;
    }
    if (ln.startsWith("@@") || ln.startsWith("*** ")) {
      return `<span class="md-diff-hunk">${applyHighlight(ln, q)}</span>`;
    }
    return applyHighlight(ln, q);
  }).join("\n");
}

function traceLineMeta(raw) {
  const s = String(raw || "");
  if (!s) return "";
  const lines = s.split("\n").length;
  if (lines > 1) return `${lines} lines`;
  return `${s.length} chars`;
}

export function renderTraceItemHTML(item, itemKey, opts = {}) {
  if (!item) return "";
  const q = opts.q || "";
  const sess = opts.sess || null;
  const open = !!opts.open;
  const allowRunning = opts.allowRunning !== false;
  const keyAttr = opts.liveAttr ? `data-live-key="${esc(itemKey)}"` : `data-trace-key="${esc(itemKey)}"`;
  const kind = item.kind || "tool";
  const cat = item.category || (kind === "subagent" ? "subagent" : "tool");
  const rawStatus = item.status || "done";
  const st = rawStatus === "running" && !allowRunning ? "done" : rawStatus;

  if (kind === "thought") {
    const bodyText = item.text || item.summary || "";
    const meta = traceLineMeta(bodyText);
    const copyBtn = bodyText
      ? `<button type="button" class="chat-code-copy surf-tr-copy surf-thought-copy" data-copy-b64="${encodeCopyB64(bodyText)}" title="Copy reasoning text">Copy</button>`
      : "";
    return `<details class="surf-tr-item is-thought" ${keyAttr}${open ? " open" : ""}>
      <summary class="surf-tr-head">
        <span class="surf-tr-chev" aria-hidden="true">▸</span>
        <span class="surf-tr-cat">think</span>
        <span class="surf-tr-sum">${applyHighlight(item.summary || "Reasoning", q)}</span>
        ${meta ? `<span class="surf-tr-meta">${esc(meta)}</span>` : ""}
      </summary>
      <div class="surf-tr-body is-thought-wrap">
        ${copyBtn}
        <div class="surf-thought-body">${renderMarkdown(bodyText, q, sess)}</div>
      </div>
    </details>`;
  }

  if (kind === "plan") {
    const steps = Array.isArray(item.steps) ? item.steps : [];
    const done = steps.filter((s) => s.status === "done").length;
    const rows = steps.map((s) => renderStepRowHTML(s.status, applyHighlight(s.title || "", q))).join("");
    return `<details class="surf-tr-item is-plan" ${keyAttr}${open ? " open" : ""}>
      <summary class="surf-tr-head">
        <span class="surf-tr-chev" aria-hidden="true">▸</span>
        <span class="surf-tr-cat">plan</span>
        <span class="surf-tr-sum">${applyHighlight(item.summary || `${done}/${steps.length} steps`, q)}</span>
        <span class="surf-tr-meta">${done}/${steps.length}</span>
      </summary>
      <div class="surf-tr-body">
        <div class="surf-tr-plan">${rows || `<div class="surf-tr-empty">No plan steps recorded.</div>`}</div>
      </div>
    </details>`;
  }

  let statusMark = "";
  if (st === "running") statusMark = `<span class="surf-tr-state is-running spin-glyph" aria-label="running">${SPINNER[S.frame % SPINNER.length]}</span>`;
  else if (st === "error") statusMark = `<span class="surf-tr-state is-error" aria-label="error">×</span>`;

  const catLbl = traceCategoryLabel(cat, kind);
  const durStr = formatTraceDuration(item.duration_ms);

  const traceSec = (lbl, dimMeta, copyVal, copyTitle, preBody, isErr = false) =>
    `<div class="surf-tr-sec${isErr ? " is-err" : ""}">
      <div class="surf-tr-sec-head">
        <span class="surf-tr-sec-lbl">${esc(lbl)}${dimMeta ? ` <span class="surf-tr-sec-dim">· ${esc(dimMeta)}</span>` : ""}</span>
        <button type="button" class="chat-code-copy surf-tr-copy" data-copy-b64="${encodeCopyB64(copyVal)}" title="${esc(copyTitle)}">Copy</button>
      </div>
      <pre class="surf-tr-pre${isErr ? " is-err" : ""}">${preBody}</pre>
    </div>`;

  const sections = [];
  if (item.input) {
    const inLbl = traceInputLabel(cat, kind);
    sections.push(traceSec(inLbl, item.name, item.input, `Copy ${inLbl.toLowerCase()}`, renderTracePreBody(item.input, isDiffText(cat, item.input), q)));
  }
  if (item.output) {
    const isErr = st === "error";
    sections.push(traceSec(isErr ? "Error" : "Output", traceLineMeta(item.output), item.output, "Copy output", applyHighlight(item.output, q), isErr));
  } else if (st === "running") {
    sections.push(`<div class="surf-tr-running"><span class="spin-glyph">${SPINNER[S.frame % SPINNER.length]}</span><span>Executing ${esc(item.name || "tool")}…</span></div>`);
  }
  if (!sections.length) {
    sections.push(`<div class="surf-tr-empty">No captured arguments or output.</div>`);
  }

  return `<details class="surf-tr-item is-${esc(kind)} is-st-${esc(st)}" ${keyAttr}${open ? " open" : ""}>
    <summary class="surf-tr-head">
      <span class="surf-tr-chev" aria-hidden="true">▸</span>
      <span class="surf-tr-cat">${esc(catLbl)}</span>
      <span class="surf-tr-sum">${applyHighlight(item.summary || item.name || "Action", q)}</span>
      ${statusMark}
      ${durStr ? `<span class="surf-tr-dur">${esc(durStr)}</span>` : ""}
    </summary>
    <div class="surf-tr-body surf-tr-io">${sections.join("")}</div>
  </details>`;
}

export function summarizeTraceCluster(items, allowRunning = true) {
  let thoughts = 0, tools = 0, plans = 0, errors = 0, totalDur = 0;
  let running = null;
  let latestPlan = null;
  for (const it of items || []) {
    if (!it) continue;
    if (it.kind === "thought") {
      thoughts++;
    } else if (it.kind === "plan") {
      plans++;
      latestPlan = it;
    } else {
      tools++;
      if (allowRunning && it.status === "running") running = it;
      if (it.status === "error") errors++;
      if (it.duration_ms > 0) totalDur += it.duration_ms;
    }
  }
  let headline = "";
  if (running) {
    headline = running.summary || `Running ${running.name || "tool"}…`;
  } else if ((items || []).length === 1) {
    const only = items[0];
    if (only.kind === "thought") headline = only.summary || "Reasoning";
    else if (only.kind === "plan") headline = `Plan · ${only.summary || ""}`;
    else headline = only.summary || only.name || "1 action";
  } else {
    const bits = [];
    if (thoughts) bits.push(`${thoughts} ${thoughts === 1 ? "thought" : "thoughts"}`);
    if (tools) bits.push(`${tools} ${tools === 1 ? "action" : "actions"}`);
    if (latestPlan && Array.isArray(latestPlan.steps) && latestPlan.steps.length) {
      const done = latestPlan.steps.filter((s) => s.status === "done").length;
      bits.push(`${done}/${latestPlan.steps.length} steps`);
    } else if (plans) {
      bits.push("plan");
    }
    headline = bits.join(" · ") || "Execution trace";
  }
  const pills = [];
  if (errors > 0) pills.push({ cls: "is-err", text: `${errors} ${errors === 1 ? "error" : "errors"}` });
  const durStr = formatTraceDuration(totalDur);
  if (durStr) pills.push({ cls: "is-dur", text: durStr });
  return { headline, pills, running, errors, thoughts, tools, plans, totalDur };
}

export function renderTraceClusterHTML(items, clusterKey, opts = {}) {
  if (!Array.isArray(items) || !items.length) return "";
  const q = opts.q || "";
  const sess = opts.sess || null;
  const omp = sess?.harness === "omp";
  // Older connectors can include private thinking blocks, even in summaries.
  if (omp && items.some(it => it.kind === "thought")) {
    items = items.filter(it => it.kind !== "thought");
    if (!items.length) return "";
  }
  const openSet = opts.openSet || null;
  const closedSet = opts.closedSet || null;
  const expandAll = !!opts.expandAll;
  const allowRunning = opts.allowRunning !== false;
  const info = summarizeTraceCluster(items, allowRunning);
  if (omp && info.tools) {
    const count = `${info.tools} ${info.tools === 1 ? "action" : "actions"}`;
    if (opts.activityInDock) {
      // The dock already shows the current action and recent progress.
      info.headline = count;
      info.running = null;
    } else if (info.tools > 1) {
      const latest = info.running || items.findLast(it => it.summary && it.kind !== "plan");
      if (latest?.summary) {
        info.headline = latest.summary;
        info.pills.unshift({ cls: "is-count", text: count });
      }
    }
  }

  const anyMatch = q ? items.some((it) => traceItemMatches(it, q)) : false;
  const clusterOpen = q ? anyMatch : resolveToggleOpen(clusterKey, openSet, closedSet, expandAll);

  const pillHTML = info.pills.map((p) => `<span class="surf-trace-pill ${p.cls}">${esc(p.text)}</span>`).join("");
  const leadIco = info.running
    ? `<span class="spin-glyph surf-trace-spin" aria-hidden="true">${SPINNER[S.frame % SPINNER.length]}</span>`
    : `<span class="surf-trace-chev" aria-hidden="true">▸</span>`;

  const renderRows = () => items.map((it, idx) => {
    const ik = it.id ? `${clusterKey}:id:${it.id}` : `${clusterKey}:i:${idx}`;
    const itemOpen = q ? traceItemMatches(it, q)
      : resolveToggleOpen(ik, openSet, closedSet, expandAll || (items.length === 1 && (clusterOpen || !!opts.deferred)));
    return renderTraceItemHTML(it, ik, { q, sess, open: itemOpen, allowRunning });
  }).join("");
  let rowsHTML = "";
  if (opts.summaryOnly) {
    rowsHTML = `<div class="surf-tr-empty${opts.failed ? "" : " ax-busy"}" role="status">${opts.failed ? "Couldn’t load details" : "Loading details…"}</div>`;
  } else if (!clusterOpen && opts.deferred) {
    opts.deferred.set(clusterKey, renderRows);
  } else {
    rowsHTML = renderRows();
  }

  return `<details class="surf-trace${info.running ? " is-live" : ""}${info.errors ? " is-err" : ""}" data-turn-key="${esc(clusterKey)}" data-trace-key="${esc(clusterKey)}"${clusterOpen ? " open" : ""}>
    <summary class="surf-trace-head" title="Click to inspect thoughts, tool inputs, outputs, and plans (press e to toggle all)">
      ${leadIco}
      <span class="surf-trace-label">${applyHighlight(info.headline, q)}</span>
      ${pillHTML ? `<span class="surf-trace-pills">${pillHTML}</span>` : ""}
    </summary>
    <div class="surf-trace-list">${rowsHTML}</div>
  </details>`;
}

export function toggleAllPaneTraces(ap = activeTargetPane()) {
  if (!ap || effectivePaneMode(ap) !== "surface") return;
  const st = ensurePaneTurnState(ap);
  if (!st) return;
  st.traceExpandAll = !st.traceExpandAll;
  st.openTraces.clear();
  st.closedTraces.clear();
  renderPaneSurface(ap);
  if (st.traceExpandAll && st.traceSummary && !st.inFlight) loadPaneTurns(ap);
  flash(st.traceExpandAll ? "Expanded execution traces" : "Collapsed execution traces");
}

function renderAssistantMetaHTML(turn) {
  const model = turn.model || turn.Model || "";
  const tok = turn.tokens || turn.Tokens || null;
  const parts = [];
  if (model) parts.push(`<span class="surf-meta-model">${esc(model)}</span>`);
  if (tok && (tok.in > 0 || tok.out > 0)) {
    const tokBits = [];
    if (tok.in > 0) tokBits.push(`${humanTok(tok.in)} in`);
    if (tok.out > 0) tokBits.push(`${humanTok(tok.out)} out`);
    if (tok.cache_read > 0) tokBits.push(`${humanTok(tok.cache_read)} cached`);
    parts.push(`<span class="surf-meta-tok">${esc(tokBits.join(" · "))}</span>`);
  }
  if (!parts.length) return "";
  return `<div class="surf-out-meta">${parts.join(`<span class="surf-meta-dot" aria-hidden="true">·</span>`)}</div>`;
}

function ompProgress(items, summary) {
  const rows = [];
  // Keep a pending background action visible even after more recent results.
  for (const running of [true, false]) {
    for (let i = items.length - 1; i >= 0 && rows.length < 2; i--) {
      const it = items[i];
      if ((it.status === "running") !== running || !it.summary || it.summary === summary ||
          rows.some(row => row.summary === it.summary)) continue;
      rows.push(it);
    }
  }
  return rows.reverse().map(it => {
    const status = it.status === "running" ? "in_progress" : it.status === "error" ? "failed" : "done";
    return renderStepRowHTML(status, esc(it.summary));
  }).join("");
}

export function renderPaneStatusDock(wrap, pane, sess, st) {
  if (!wrap || !st) return;
  const dockWrap = wrap.querySelector(".surf-dock");
  const statusEl = wrap.querySelector(".surf-status-dock");
  const sendBtn = wrap.querySelector(".surf-send-btn");
  const ta = wrap.querySelector(".surf-cmd-in");

  const isLive = !sess || !sess.state || sess.state === "live";
  const ls = isLive ? (st.liveStatus || null) : null;
  const live = isLive && st.chat?.live;
  const working = isSessionActiveWorking(sess, ls, live);
  // A cropped screen echo isn't a receipt. Keep the full outbox bubble
  // without showing the same prompt twice or confirming it from a prefix.
  const queued = (ls?.queued || []).map(q => String(q || "").trim()).filter(q => q &&
    !(q.endsWith("…") && q.length > 15 && st.outbox?.some(m => m.queued && m.key.startsWith(q.slice(0, -1))))).slice(0, 8);
  const steps = Array.isArray(ls?.steps) ? ls.steps : [];
  const omp = sess?.harness === "omp";
  let activeItems = Array.isArray(ls?.active) ? ls.active : [];
  if (omp) {
    if (activeItems.some(it => it.kind === "thought")) activeItems = activeItems.filter(it => it.kind !== "thought");
    // A large tool result can displace its call from the short live tail.
    const tail = st.turns?.at(-1);
    const trace = tail?.trace || tail?.Trace;
    if (working && !activeItems.length && (tail?.role || tail?.Role) === "trace" && Array.isArray(trace)) {
      activeItems = trace.slice(-12).filter(it => it.kind !== "thought");
    }
  }
  const liveThinking = omp ? "" : String(ls?.thinking || "").trim();
  const phase = live?.phase || ls?.phase || (working ? "working" : "");
  const waitingPhase = phase === "waiting_input" || phase === "waiting_auth";
  const showActiveBar = working || (!live && !!ls?.summary && !waitingPhase);
  const showDock = showActiveBar || queued.length > 0;
  const hasGuts = showActiveBar && (!!liveThinking || activeItems.length > 0 || steps.length > 0);

  const acts = targetPaneActions(S.target, pane);
  const canStop = acts.canStop;
  wrap.dataset.canStop = canStop ? "1" : "0";
  if (sendBtn) {
    const writable = acts.canSend;
    sendBtn.disabled = !writable || !!st.draftSync?.staging;
    const attach = wrap.querySelector('[data-act="attach"]');
    if (attach) attach.disabled = !writable;
    const hint = wrap.querySelector(".surf-composer-hint");
    if (hint) hint.hidden = !writable;
    const mode = working ? "queue" : "send";
    if (sendBtn.dataset.mode !== mode) {
      sendBtn.dataset.mode = mode;
      sendBtn.classList.toggle("is-queue", working);
      sendBtn.innerHTML = working ? `${QUEUE_ARROW_SVG}<span>Queue</span>` : `${SEND_ARROW_SVG}<span>Send</span>`;
      sendBtn.title = working ? "Queue follow-up message (Enter)" : "Send message (Enter)";
      sendBtn.setAttribute("aria-label", working ? "Queue follow-up message" : "Send message");
    }
  }
  syncComposerButtons(wrap);
  if (ta) {
    const ph = working ? "Queue a follow-up…" : "Message agent…";
    if (ta.placeholder !== ph) ta.placeholder = ph;
  }

  const nonAgentDock = isNonAgentPane(sess) || (pane?.kind === "shell" && (!sess || isNonAgentPane(sess)));
  if (dockWrap) dockWrap.hidden = !!S.readOnly || nonAgentDock;
  if (!statusEl) return;
  const sc = wrap.querySelector(".surf-scroll");
  if (!showDock) {
    const wasVisible = !statusEl.hidden;
    statusEl.hidden = true;
    if (statusEl.innerHTML) statusEl.innerHTML = "";
    st.statusSig = "";
    if (wasVisible && sc && st.stickToBottom && !st.searchQuery.trim()) pinSurfaceBottom(sc, st);
    return;
  }

  statusEl.hidden = false;

  let summary = ls?.summary || (working ? "Working…" : "");
  let prefix = "";
  if (omp) {
    const current = activeItems.findLast(it => it.status === "running");
    const latest = current || activeItems.at(-1);
    if (latest?.summary) {
      summary = latest.summary;
      if (!current) prefix = latest.status === "error" ? "Failed: " : "Last: ";
    } else if (ls?.thinking) summary = "Thinking…";
  }
  if (live?.phase === "tool") {
    summary = live.tool ? `Running ${live.tool}` : "Running tool…";
    prefix = "";
  }
  let sinceMs = 0;
  if (showActiveBar) {
    const parsed = ls?.started_at ? Date.parse(ls.started_at) : NaN;
    if (Number.isFinite(parsed) && parsed > 0) sinceMs = parsed;
    else if (st.workingSince > 0) sinceMs = st.workingSince;
  }
  const gutsOpen = hasGuts && !!(st.liveGutsOpen || st.stepsExpanded);

  const sig = JSON.stringify([
    showActiveBar ? 1 : 0,
    phase,
    summary,
    sinceMs ? Math.floor(sinceMs / 1000) : 0,
    canStop ? 1 : 0,
    gutsOpen ? 1 : 0,
    liveThinking.length,
    liveThinking.slice(-32),
    activeItems.map((it) => `${it.kind || ""}:${it.status || ""}:${(it.input || "").length}:${(it.output || "").length}:${it.summary || ""}`),
    steps.map((s) => `${s.status || ""}:${s.title || ""}`),
    queued,
  ]);
  if (sig === st.statusSig) return;
  st.statusSig = sig;

  const parts = [];
  if (showActiveBar) {
    const doneCount = steps.filter((s) => s.status === "done").length;
    const activity = hasGuts ? "button" : "div";
    const controls = hasGuts ? ` type="button" data-act="toggle-live-guts" aria-expanded="${gutsOpen}" title="${gutsOpen ? "Hide" : "Show"} activity details"` : "";
    const elapsedText = sinceMs ? formatLiveElapsed(sinceMs) : "";
    const elapsedEl = sinceMs
      ? `<span class="surf-live-elapsed" data-since="${sinceMs}" title="Elapsed turn time">${esc(elapsedText)}</span>`
      : "";
    const stopBtn = canStop
      ? `<button type="button" class="surf-stop-btn" data-act="int" title="Stop active turn (sends Ctrl-C)" aria-label="Stop active turn">${STOP_SQUARE_SVG}<span>Stop</span></button>`
      : "";
    if (omp && working && !gutsOpen) {
      const progress = ompProgress(activeItems, summary);
      if (progress) parts.push(`<div class="surf-omp-progress">${progress}</div>`);
    }
    parts.push(`<div class="surf-live-bar${gutsOpen ? " is-open" : ""}${omp ? " is-omp" : ""}">
      <${activity} class="surf-live-main"${controls}>
        <span class="spin-glyph surf-live-spin" aria-hidden="true">${SPINNER[S.frame % SPINNER.length]}</span>
        <span class="surf-live-summary" title="${esc(summary)}">${prefix}${esc(summary)}</span>
        ${elapsedEl}
        ${hasGuts ? `<span class="surf-trace-chev" aria-hidden="true">▸</span>` : ""}
      </${activity}>
      ${stopBtn}
    </div>`);

    if (gutsOpen) {
      const gutsSec = (lbl, right, content) =>
        `<div class="surf-guts-sec"><div class="surf-guts-head"><span class="surf-guts-lbl">${lbl}</span>${right}</div>${content}</div>`;
      const gutsSections = [];
      if (liveThinking) {
        gutsSections.push(gutsSec(
          "Train of thought",
          `<button type="button" class="chat-code-copy surf-tr-copy" data-copy-b64="${encodeCopyB64(liveThinking)}" title="Copy reasoning text">Copy</button>`,
          `<div class="surf-thought-body surf-live-thought">${renderMarkdown(liveThinking, "", sess)}</div>`,
        ));
      }
      const actionItems = activeItems.filter((it) => !(it.kind === "thought" && liveThinking && (it.text || "").trim() === liveThinking));
      if (actionItems.length) {
        const rows = actionItems.map((it, idx) => {
          const lk = it.id ? `live:id:${it.id}` : `live:i:${idx}:${it.name || it.kind}`;
          const itemOpen = resolveToggleOpen(lk, st.openLiveItems, st.closedLiveItems, it.status === "running");
          return renderTraceItemHTML(it, lk, { sess, open: itemOpen, liveAttr: true, allowRunning: working });
        }).join("");
        gutsSections.push(gutsSec(
          "Current turn",
          `<span class="surf-guts-cnt">${actionItems.length} ${actionItems.length === 1 ? "step" : "steps"}</span>`,
          `<div class="surf-trace-list surf-live-trace-list">${rows}</div>`,
        ));
      }
      if (steps.length) {
        const rows = steps.map((s) => renderStepRowHTML(s.status, esc(s.title))).join("");
        gutsSections.push(gutsSec(
          "Plan",
          `<span class="surf-guts-cnt">${doneCount}/${steps.length}</span>`,
          `<div class="surf-tr-plan">${rows}</div>`,
        ));
      }
      if (gutsSections.length) {
        parts.push(`<div class="surf-live-guts">${gutsSections.join("")}</div>`);
      }
    }
  }
  if (queued.length) {
    const qRows = queued.map((q) => `<div class="surf-queue-row" title="${esc(q)}"><span class="surf-queue-badge">↳ Queued</span><span class="surf-queue-text">${esc(q)}</span></div>`).join("");
    parts.push(`<div class="surf-queue-list">${qRows}</div>`);
  }
  statusEl._rendering = true;
  statusEl.innerHTML = parts.join("");
  hydrateMermaid(statusEl, {
    scrollEl: sc,
    scopeId: `live:${pane.pane_id}`,
    isPinnedBottom: () => st.stickToBottom !== false && !(st.searchQuery || "").trim(),
  });
  statusEl._rendering = false;
  if (sc) {
    if (st.stickToBottom !== false && !(st.searchQuery || "").trim()) {
      pinSurfaceBottom(sc, st);
    } else {
      syncSurfacePosition(sc, st);
    }
  }
}

function readingAnchor(sc) {
  const top = sc.getBoundingClientRect().top;
  for (const el of sc.querySelectorAll("[data-turn-key]")) {
    const rect = el.getBoundingClientRect();
    if (rect.bottom > top) return { key: el.dataset.turnKey, offset: rect.top - top };
  }
  return null;
}

function mountedHistory(turnsEl) {
  const stream = turnsEl?.querySelector(".surf-stream");
  return stream?.childElementCount && stream.childElementCount === stream._keyedMap?.size;
}

export function renderPaneSurface(pane) {
  const T = S.target;
  if (!T || !pane) return;
  const tile = T.tileEls[pane.pane_id];
  if (!tile) return;
  let wrap = tile.querySelector(".surf-wrap");
  if (!wrap?.querySelector(".surf-scroll")) {
    const body = tile.querySelector('.pane-body[data-mode="surface"]');
    if (!body) return;
    buildPaneSurfaceDOM(body, pane);
    wrap = body.querySelector(".surf-wrap");
  }

  const sess = paneSession(pane);
  const st = ensurePaneTurnState(pane);
  if (pane.pane_id === T.activePaneId) renderWorkspaceConnection();
  st.draftSync?.paint();

  // Waiting prompt escalation strip
  const alertEl = wrap.querySelector(".surf-alert");
  const phase = st.chat?.live?.phase;
  const needs = sess?.waiting === "auth" ? "auth" :
    phase === "waiting" || sess?.waiting === "input" ? "input" : "";
  renderPermission(wrap, sess, st, needs === "input");
  if (needs) {
    alertEl.hidden = false;
    const waiting = isMobile() ? (needs === "auth" ? "Authentication required" : "Input required")
      : `⚑ Waiting for interactive ${needs} (approval, login, or TUI prompt).`;
    const html = `<span>${waiting}</span>
      ${!ptyUnavailable(pane) ? `<button type="button" class="term-btn sm primary" data-act="open-pty" title="Switch to ${terminalLabel(pane)} to answer this prompt (t)">Open ${terminalLabel(pane)}${isMobile() ? "" : " (t)"}</button>` : managedPane(pane) ? "" : T.layout.mux === "tern" ? "Respond in Tern." : T.layout.mux === "rex" ? "Respond in Rex." : ""}`;
    if (alertEl._waiting !== html) {
      alertEl._waiting = html;
      alertEl.innerHTML = html;
      alertEl.querySelector('[data-act="open-pty"]')?.addEventListener("click", () => togglePaneMode(pane.pane_id));
    }
  } else if (st.error && st.turns.length && pane.pane_id !== T.activePaneId) {
    alertEl.hidden = false;
    alertEl._waiting = null;
    alertEl.textContent = st.error;
  } else {
    alertEl.hidden = true;
  }

  // In-pane search bar
  const sb = wrap.querySelector(".surf-search");
  const sin = wrap.querySelector(".surf-search-in");
  sb.hidden = !st.searchOpen;
  if (st.searchOpen && document.activeElement !== sin) sin.value = st.searchQuery;

  // Live status, steps, queued follow-ups, and Send/Queue composer state
  renderChatTail(wrap, st);
  renderPaneStatusDock(wrap, pane, sess, st);
  renderPaneOutbox(wrap, st);

  const sc = wrap.querySelector(".surf-scroll");
  const q = (st.searchQuery || "").trim();
  // Only a trailing trace renders differently when the live phase changes.
  const tail = st.turns[st.turns.length - 1];
  const activeWorking = (tail?.Role || tail?.role) === "trace" && isSessionActiveWorking(sess, st.liveStatus, st.chat?.live);
  const sig = [
    sessionKey(sess),
    st.loading ? "L" : "",
    st.error || "",
    activeWorking ? "W1" : "W0",
    sess?.harness,
    st.loaded ? "ready" : "",
    st.traceSummary ? "summary" : "full",
    st.historyRevision,
    st.traceExpandAll ? "E1" : "E0",
    q,
    st.searchIdx,
  ].join("|");

  let turnsEl = sc.querySelector(".surf-turns");
  if (!turnsEl) {
    turnsEl = document.createElement("div");
    turnsEl.className = "surf-turns";
    sc.prepend(turnsEl);
  }
  // A matching payload doesn't prove the old DOM survived a remount.
  if (sig === st.sig && (st.turns.length ? mountedHistory(turnsEl) : turnsEl.firstElementChild)) return;

  const shouldStick = st.stickToBottom !== false;
  const prevTop = st.scrollTop ?? sc.scrollTop;
  delete st.scrollTop;
  const anchor = !shouldStick && !q ? readingAnchor(sc) : null;

  sc._traceRows = new Map();
  const stream = turnsEl.querySelector(".surf-stream") || document.createElement("div");
  const hadHistory = stream.isConnected;
  // The fast text preview is not an append. Land directly at the bottom of
  // the first full window, even if its remaining gap happens to be small.
  const animateFollow = hadHistory && stream._historyReady;
  stream._historyReady = st.loaded;
  const entries = [];
  let streamHTML = "";
  if (st.loading && !st.turns.length) {
    streamHTML = `<div class="c-dim ax-busy" role="status" style="padding:12px 4px">Loading output…</div>`;
  } else if (st.error && !st.turns.length) {
    streamHTML = `<div class="surf-history-error" role="alert"><span>${esc(st.error)}</span><button type="button" class="term-btn primary" data-retry-history>Retry</button></div>`;
  } else if (!st.turns.length) {
    streamHTML = st.loaded ? `<div class="empty-state">No messages yet</div>` : "";
  } else {
    // Reconcile individual turns, not the entire transcript. Stable DOM
    // preserves loaded media, text selection, and expanded trace details.
    const cached = stream._keyedMap;
    const addBlock = (key, html, source) => {
      const prev = cached?.get(key);
      const arriving = hadHistory && !q && (!prev || (source && prev._source?.text !== source.text));
      entries.push({ key, html, sync(node) {
        node._source = source;
        if (arriving && node !== prev) {
          if (!prev) node.classList.add("turn-arriving");
          else if (source?.text.startsWith(prev._source?.text || "")) fadeAddedText(prev, node);
        }
      } });
    };
    let toolBatch = [];
    const occurrences = new Map();
    const traceKey = (ts, firstID = "") => {
      const base = JSON.stringify([ts, firstID]);
      const n = occurrences.get(base) || 0;
      occurrences.set(base, n + 1);
      return `c:${n}:${base}`;
    };
    const flushTools = () => {
      if (!toolBatch.length) return;
      const legacyItems = toolBatch.map((it, idx) => ({
        kind: "tool",
        id: `legacy_${idx}`,
        category: "tool",
        summary: (it.text || "").split("\n")[0].slice(0, 76) || "Tool output",
        output: it.text || "",
        status: "done",
      }));
      const ck = traceKey(toolBatch[0].ts);
      addBlock(ck, renderTraceClusterHTML(legacyItems, ck, {
        q,
        sess,
        deferred: sc._traceRows,
        openSet: st.openTraces,
        closedSet: st.closedTraces,
        expandAll: st.traceExpandAll,
      }));
      toolBatch = [];
    };

    let prevDay = "";
    for (let ti = 0; ti < st.turns.length; ti++) {
      const t = st.turns[ti];
      const role = t.Role || t.role || "?";
      const text = t.Text || t.text || "";
      const ts = t.Time || t.time || "";
      const traceItems = Array.isArray(t.trace || t.Trace) ? (t.trace || t.Trace) : null;
      if (role === "trace" && traceItems && traceItems.length) {
        flushTools();
        const ck = traceKey(ts, traceItems[0].id);
        const isLiveTrailing = activeWorking && ti === st.turns.length - 1;
        addBlock(ck, renderTraceClusterHTML(traceItems, ck, {
          q,
          sess,
          summaryOnly: st.traceSummary,
          failed: !!st.error,
          deferred: sc._traceRows,
          openSet: st.openTraces,
          closedSet: st.closedTraces,
          expandAll: st.traceExpandAll,
          allowRunning: isLiveTrailing,
          activityInDock: isLiveTrailing,
        }));
        continue;
      }
      if (role === "tool" || role === "toolResult") {
        toolBatch.push({ role, text, ts });
        continue;
      }
      flushTools();
      const stamped = formatTurnStamp(ts, prevDay);
      const stamp = stamped.stamp;
      prevDay = stamped.day;
      const base = `${role}:${ts}`;
      const n = occurrences.get(base) || 0;
      occurrences.set(base, n + 1);
      const turnKey = n ? `${base}:${n}` : base;
      const key = esc(turnKey);
      if (role === "error") {
        addBlock(turnKey, turnErrorHTML(text, q, stamp, turnKey));
      } else if (role === "screen" && terminalMode(pane, T.layout, sess) === "screen" && pane.kind !== "shell") {
        const button = ptyUnavailable(pane) ? "" : '<button type="button" class="term-btn" data-show-terminal>Open Screen</button>';
        addBlock(turnKey, `<div class="empty-state">No saved conversation is available.${button}</div>`);
      } else if (role === "screen" && !["tern", "rex"].includes(T.layout.mux) && (!sess?.harness || sess.harness === "pi")) {
        addBlock(turnKey, `<div class="empty-state">${sess?.harness ? "Pi hasn’t linked a saved conversation." : "Finding conversation…"}${!ptyUnavailable(pane) && sess?.harness ? '<button type="button" class="term-btn" data-show-terminal>Open PTY</button>' : ""}</div>`);
      } else if (role === "screen") {
        addBlock(turnKey, `<div class="surf-screen" data-turn-key="${key}"><div class="surf-screen-head">Terminal snapshot</div><pre>${applyHighlight(text, q)}</pre></div>`);
      } else if (role === "user" || role === "assistant") {
        const old = cached?.get(turnKey)?._source;
        const source = old && old.text === text && old.q === q && old.owner === st.key
          ? old : { text, q, owner: st.key, html: renderMarkdown(text, q, sess) };
        if (role === "user") {
          addBlock(turnKey, `<div class="surf-prompt" data-turn-key="${key}">
            <span class="surf-prompt-glyph">›</span>
            <div class="surf-prompt-body">${source.html}</div>
            ${stamp ? `<span class="surf-stamp">${esc(stamp)}</span>` : ""}
          </div>`, source);
        } else {
          addBlock(turnKey, `<div class="surf-output" data-turn-key="${key}">${source.html}${renderAssistantMetaHTML(t)}</div>`, source);
        }
      } else {
        addBlock(turnKey, `<div class="surf-output c-dim" data-turn-key="${key}"><pre>${applyHighlight(text, q)}</pre></div>`);
      }
    }
    flushTools();
  }

  const focusedTrace = document.activeElement?.tagName === "SUMMARY" && turnsEl.contains(document.activeElement)
    ? document.activeElement.parentElement?.dataset.traceKey : "";
  sc._rendering = true;
  if (entries.length) {
    if (!hadHistory) {
      stream.className = "surf-stream turn-arriving";
      turnsEl.replaceChildren(stream);
    }
    patchKeyedList(stream, entries);
    hydrateMermaid(turnsEl, {
      scrollEl: sc,
      scopeId: `pane:${pane.pane_id}`,
      isPinnedBottom: () => st.stickToBottom !== false && !(st.searchQuery || "").trim(),
    });
  } else {
    turnsEl.innerHTML = streamHTML;
    const retry = turnsEl.querySelector("[data-retry-history]");
    if (retry) retry.onclick = () => {
      if (S.target !== T || T.paneTurns[pane.pane_id] !== st) return;
      loadPaneTurns(targetPaneById(pane.pane_id), true);
    };
  }
  st.sig = sig;
  if (focusedTrace) {
    const trace = Array.from(turnsEl.querySelectorAll("[data-trace-key]")).find(el => el.dataset.traceKey === focusedTrace);
    trace?.querySelector("summary")?.focus({ preventScroll: true });
  }
  const showTerminal = turnsEl.querySelector("[data-show-terminal]");
  if (showTerminal) showTerminal.onclick = () => togglePaneMode(pane.pane_id);
  sc._rendering = false;

  const cntEl = wrap.querySelector(".surf-search-cnt");
  if (q) {
    const hits = sc.querySelectorAll("mark.pv-hit");
    if (cntEl) {
      cntEl.classList.toggle("ax-busy", !!st.traceSummary && !st.error);
      cntEl.textContent = st.traceSummary ? (st.error ? "Incomplete" : "Searching…") : hits.length ? `${Math.max(1, st.searchIdx + 1)}/${hits.length}` : "0/0";
    }
    if (hits.length) {
      st.searchIdx = ((st.searchIdx % hits.length) + hits.length) % hits.length;
      hits[st.searchIdx].classList.add("cur");
      hits[st.searchIdx].scrollIntoView({ block: "center" });
    }
  } else {
    if (cntEl) cntEl.textContent = "";
    if (shouldStick) {
      pinSurfaceBottom(sc, st, animateFollow);
    } else {
      const same = anchor && Array.from(sc.querySelectorAll("[data-turn-key]")).find(el => el.dataset.turnKey === anchor.key);
      if (same) sc.scrollTop += same.getBoundingClientRect().top - sc.getBoundingClientRect().top - anchor.offset;
      else sc.scrollTop = prevTop;
      syncSurfacePosition(sc, st);
    }
  }
}

export function paneTerminalRoute(pane, T = S.target) {
  const sess = paneSession(pane);
  const resume = T.resumeKey === sessionKey(sess) ? T.termOpts || {} : null;
  return terminalRoute(pane, T.layout, sess, terminalAccess(), focusedInspection(sess), resume);
}

const TERMINAL_PROBE_REPLY_RE = /\x1b\[\?[0-9;]*c|\x1b\[>[0-9;]*c|\x1bP!\|[0-9A-Fa-f]*\x1b\\|\x1bP[01][\$+]r[^\x1b]*\x1b\\|\x1b\[[03]n|\x1b\[\??[0-9;]*\$y|\x1b\](?:4|10|11|12|17|19);[^\x07\x1b]*(?:\x07|\x1b\\)|\x1bP>\|[^\x1b]*\x1b\\|\x1b\[\?[0-9]+u|\x1b\[[48];[0-9;]*t/g;
const TERMINAL_CPR_REPLY_RE = /\x1b\[\??[0-9]+;[0-9]+R/g;

export function stripTerminalProbeReplies(data, allowCPR = false) {
  const s = String(data || "");
  if (!s || !s.includes("\x1b")) return s;
  let out = s.replace(TERMINAL_PROBE_REPLY_RE, "");
  if (allowCPR && out.includes("\x1b")) {
    out = out.replace(TERMINAL_CPR_REPLY_RE, "");
  }
  return out;
}

function bytesContainCPRProbe(buf) {
  const u8 = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
  for (let i = 0; i + 3 < u8.length; i++) {
    if (u8[i] !== 0x1b || u8[i + 1] !== 0x5b) continue;
    if (u8[i + 2] === 0x36 && u8[i + 3] === 0x6e) return true;
    if (i + 4 < u8.length && u8[i + 2] === 0x3f && u8[i + 3] === 0x36 && u8[i + 4] === 0x6e) return true;
  }
  return false;
}

export function clampTerminalSize(size) {
  if (!size || !(size.cols > 0) || !(size.rows > 0)) return null;
  return {
    cols: Math.max(20, Math.min(400, Math.floor(size.cols))),
    rows: Math.max(5, Math.min(200, Math.floor(size.rows))),
  };
}

export function planResizableSync(state, proposed, wsOpen, fallbackCols = 100, fallbackRows = 32) {
  const targetCols = Math.max(20, state.serverCols || fallbackCols);
  const targetRows = Math.max(5, state.serverRows || fallbackRows);
  let send = null;
  if (state.serverResizable) {
    const prop = clampTerminalSize(proposed);
    if (prop && wsOpen && (prop.cols !== state.lastCols || prop.rows !== state.lastRows)) {
      if (!state.inFlightSizes) state.inFlightSizes = new Set();
      if (!state.pendingResize && state.serverCols > 0 && state.serverRows > 0) {
        state.inFlightSizes.add(`${state.serverCols}x${state.serverRows}`);
      }
      state.lastCols = prop.cols;
      state.lastRows = prop.rows;
      state.resizeSeq = (state.resizeSeq || 0) + 1;
      state.pendingResize = { cols: prop.cols, rows: prop.rows, seq: state.resizeSeq };
      state.inFlightSizes.add(`${prop.cols}x${prop.rows}`);
      send = state.pendingResize;
    }
    const pending = state.pendingResize;
    const shouldResizeXterm = !pending || (targetCols === pending.cols && targetRows === pending.rows);
    return { send, targetCols, targetRows, shouldResizeXterm };
  }
  state.pendingResize = null;
  state.inFlightSizes?.clear();
  return { send: null, targetCols, targetRows, shouldResizeXterm: true };
}

export function applyTerminalSizeMessage(state, msg) {
  if (typeof msg.resizable === "boolean") {
    state.serverResizable = msg.resizable;
  }
  if (!(msg.cols > 0 && msg.rows > 0)) {
    if (!state.serverResizable) {
      state.pendingResize = null;
      state.inFlightSizes?.clear();
    }
    return true;
  }
  if (msg.type === "meta") {
    state.serverCols = msg.cols;
    state.serverRows = msg.rows;
    state.lastCols = msg.cols;
    state.lastRows = msg.rows;
    state.pendingResize = null;
    state.inFlightSizes?.clear();
    return true;
  }
  if (state.serverResizable && msg.seq > 0 && msg.seq < (state.resizeSeq || 0)) {
    return false;
  }
  const pending = state.pendingResize;
  if (pending && state.serverResizable) {
    if (msg.seq > 0) {
      if (msg.seq < pending.seq) return false;
      state.serverCols = msg.cols;
      state.serverRows = msg.rows;
      state.pendingResize = null;
      state.inFlightSizes?.clear();
      return true;
    }
    const key = `${msg.cols}x${msg.rows}`;
    if (msg.cols === pending.cols && msg.rows === pending.rows) {
      state.serverCols = msg.cols;
      state.serverRows = msg.rows;
      state.lastCols = msg.cols;
      state.lastRows = msg.rows;
      state.pendingResize = null;
      state.inFlightSizes?.clear();
      return true;
    }
    if (state.inFlightSizes?.has(key)) {
      return false;
    }
    state.serverCols = msg.cols;
    state.serverRows = msg.rows;
    state.pendingResize = null;
    state.inFlightSizes?.clear();
    return true;
  }
  state.serverCols = msg.cols;
  state.serverRows = msg.rows;
  state.lastCols = msg.cols;
  state.lastRows = msg.rows;
  state.pendingResize = null;
  state.inFlightSizes?.clear();
  return true;
}

export function computeFittedFontSize(availW, availH, cols, rows, baseSize = 13, minSize = 9.5) {
  if (!availW || !availH || !cols || !rows) return baseSize;
  const maxByW = availW / (cols * 0.61);
  const maxByH = availH / (rows * 1.24);
  const ideal = Math.min(baseSize, maxByW, maxByH);
  const clamped = Math.max(minSize, Math.min(baseSize, ideal));
  return Math.floor(clamped * 2) / 2;
}

const terminalAssets = new Map();

function loadTerminalAsset(file) {
  if (terminalAssets.has(file)) return terminalAssets.get(file);
  const pending = new Promise((resolve, reject) => {
    const url = new URL(file, $("ax-ui-css").href).href;
    const style = file.endsWith(".css");
    const tag = document.createElement(style ? "link" : "script");
    if (style) {
      tag.rel = "stylesheet";
      tag.href = url;
    } else {
      tag.src = url;
    }
    const timer = setTimeout(() => tag.onerror(), 12000);
    tag.onload = () => {
      clearTimeout(timer);
      resolve();
    };
    tag.onerror = () => {
      clearTimeout(timer);
      terminalAssets.delete(file);
      tag.remove();
      reject(new Error("Couldn’t load Terminal"));
    };
    document.head.appendChild(tag);
  });
  terminalAssets.set(file, pending);
  return pending;
}

// Fade only an appended text suffix. Wrapping text nodes (not serialized
// Markdown) keeps escaping, links, code and media semantics intact.
function fadeAddedText(prev, node) {
  if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  const old = prev.textContent;
  if (!old || !node.textContent.startsWith(old)) return;
  let skip = old.length;
  const walker = document.createTreeWalker(node, NodeFilter.SHOW_TEXT);
  const added = [];
  for (let part; (part = walker.nextNode());) {
    if (skip >= part.length) { skip -= part.length; continue; }
    added.push([part, skip]);
    skip = 0;
  }
  for (const [part, offset] of added) {
    const span = document.createElement("span");
    span.className = "turn-arriving";
    const tail = offset ? part.splitText(offset) : part;
    tail.replaceWith(span);
    span.append(tail);
  }
}

// xterm handles normal scrollback itself but deliberately ignores touch
// when a full-screen program or tmux owns the mouse. Route vertical swipes
// through its own wheel encoder so protocol, coordinates and mode stay native.
function bindTerminalScroll(mount, term) {
  let start, remainder = 0;
  const begin = ev => {
    start = ev.touches.length === 1 ? ev.touches[0] : null;
    remainder = 0;
  };
  const move = ev => {
    if (!start || ev.touches.length !== 1 || term.modes.mouseTrackingMode === "none") return;
    const point = ev.touches[0];
    const dy = start.clientY - point.clientY;
    if (Math.abs(dy) < Math.abs(start.clientX - point.clientX)) return;
    // A fixed-size viewport must first pan to the edge of the actual grid.
    const end = mount.scrollHeight - mount.clientHeight;
    if (end > 1 && (dy > 0 ? mount.scrollTop < end - 1 : mount.scrollTop > 1)) return;
    ev.preventDefault();
    start = point;
    const rect = term.element.querySelector(".xterm-screen").getBoundingClientRect();
    remainder += dy;
    const step = Math.max(16, rect.height / term.rows);
    const n = Math.trunc(remainder / step);
    remainder -= n * step;
    for (let i = 0; i < Math.min(6, Math.abs(n)); i++) {
      term.element.dispatchEvent(new WheelEvent("wheel", {
        bubbles: true, cancelable: true, deltaY: Math.sign(n), deltaMode: 1,
        clientX: Math.max(rect.left + 1, Math.min(rect.right - 1, point.clientX)),
        clientY: Math.max(rect.top + 1, Math.min(rect.bottom - 1, point.clientY)),
      }));
    }
  };
  mount.addEventListener("touchstart", begin, { passive: true });
  mount.addEventListener("touchmove", move, { passive: false });
  return () => {
    mount.removeEventListener("touchstart", begin);
    mount.removeEventListener("touchmove", move);
  };
}

export async function mountPanePTY(pane, mount, attempt = 0) {
  const T = S.target;
  if (!T || !mount) return;
  const sess = paneSession(pane);
  const pid = pane.pane_id;
  disposePanePTY(pid);
  const route = paneTerminalRoute(pane, T);
  const touchBar = mount.parentElement.querySelector(".pty-touch-bar");
  touchBar.inert = true;
  if (!route || ptyUnavailable(pane)) {
    mount.textContent = ptyUnavailable(pane) || "Pane is no longer available. Refresh the Location.";
    return;
  }
  const { nativeSize, managed, resuming } = route;
  const rex = route.mode === "screen";
  const waitForReady = rex || managed || resuming;
  const sameRoute = () => {
    const currentPane = targetPaneById(pid);
    return currentPane && paneTerminalRoute(currentPane, T)?.key === route.key;
  };
  const pending = T.ptyMap[pid] = {
    status: "connecting",
    managed,
    transportKey: route.key,
    reconnect: () => {
      if (!current()) return;
      if (!sameRoute()) return refreshTargetLayout(true);
      mountPanePTY(targetPaneById(pid), mount);
    },
  };
  const current = () => S.target === T && T.ptyMap[pid] === pending && mount.isConnected;
  const reconnectBar = mount.parentElement.querySelector(".pty-reconnect-bar");
  reconnectBar.hidden = true;
  mount.innerHTML = '<span class="ax-busy" role="status">Loading terminal…</span>';
  try {
    await Promise.all([loadTerminalAsset("xterm.css"), loadTerminalAsset("xterm.js"), loadTerminalAsset("addon-fit.js")]);
  } catch (err) {
    if (!current()) return;
    pending.status = "closed";
    mount.textContent = err.message;
    reconnectBar.hidden = false;
    renderTargetBar();
    return;
  }
  if (!current()) return;
  if (!sameRoute()) {
    disposePanePTY(pid);
    mount.textContent = "Session changed. Refresh the Location.";
    return;
  }
  const readingSize = () => isMobile() ? parseFloat(getComputedStyle(document.documentElement).fontSize) || 16 : 13;
  const fitButton = mount.parentElement.querySelector("[data-pty-fit]");

  mount.innerHTML = waitForReady ? `<span class="screen-status ax-busy" role="status">Connecting to ${rex ? "Rex" : "PTY"}…</span>` : "";
  const screenStatus = mount.firstElementChild;
  const th = xtermTheme();
  mount.style.background = th.background;

  // FitAddon measures the parent's computed content size. Exclude the
  // gutter so the broker's cursor-following viewport fits edge to edge.
  mount.classList.toggle("managed-terminal", !!(managed || resuming));
  const cellGrid = route.mode === "pane";
  const initCols = cellGrid && pane.width > 0 ? pane.width : 100;
  const initRows = cellGrid && pane.height > 0 ? pane.height : 32;

  const xterm = new window.Terminal({
    disableStdin: waitForReady,
    cursorBlink: false,
    macOptionIsMeta: true,
    cols: initCols,
    rows: initRows,
    fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono").trim() || "monospace",
    fontSize: readingSize(),
    lineHeight: 1.2,
    scrollback: 5000,
    theme: th,
    allowProposedApi: false,
  });
  const fit = new window.FitAddon.FitAddon();
  xterm.loadAddon(fit);
  xterm.open(mount);
  if (waitForReady) xterm.element.inert = true;
  else touchBar.inert = false;

  const fitViewer = () => {
    const size = clampTerminalSize(fit.proposeDimensions());
    if (!size || !mount.clientWidth || !mount.clientHeight) return;
    // Keep the local grid identical to the WebSocket's accepted range,
    // including browser zoom and when the mobile keyboard leaves only a few visible rows.
    if (xterm.cols !== size.cols || xterm.rows !== size.rows) xterm.resize(size.cols, size.rows);
  };
  let reqCols = initCols;
  let reqRows = initRows;
  if (nativeSize) {
    try {
      const prop = clampTerminalSize(fit.proposeDimensions());
      if (prop) {
        reqCols = prop.cols;
        reqRows = prop.rows;
      }
    } catch {}
  } else {
    try { fitViewer(); } catch {}
    reqCols = Math.max(20, Math.min(400, xterm.cols || 100));
    reqRows = Math.max(5, Math.min(200, xterm.rows || 32));
  }

  if (resuming) T.resumeKey = "";
  const ws = ax.openTerminal(route, reqCols, reqRows);

  const encoder = new TextEncoder();
  const pState = {
    paneId: pid,
    transportKey: route.key,
    managed, resuming,
    nativeSize,
    xterm, fit, ws, ro: null, roRaf: 0,
    cleanupMouse: null,
    reconnect: (next = 0) => {
      if (S.target !== T || T.ptyMap[pid] !== pState) return;
      const currentPane = targetPaneById(pid);
      if (!currentPane || pState.resumedRun || !sameRoute()) {
        disposePanePTY(pid);
        refreshTargetLayout(true);
        return;
      }
      mountPanePTY(currentPane, mount, next);
    },
    status: "connecting",
    exited: false,
    exitCode: 0,
    inFlightWrites: 0,
    lastCols: reqCols,
    lastRows: reqRows,
    resizeSeq: 0,
    pendingResize: null,
    inFlightSizes: new Set(),
    serverCols: initCols,
    serverRows: initRows,
    serverResizable: false,
    lastCPRProbeAt: 0,
    sendBytes: (bytes) => {
      if (S.target === T && T.ptyMap[pid] === pState && pState.status === "connected" && !pState.exited && !S.readOnly && ws.open) ws.write(bytes);
    },
    syncSize: () => {
      if (!mount.isConnected || ((managed || resuming) && (!visiblePane(pane) || S.readOnly))) return;
      const pan = isMobile() && nativeSize && !pState.serverResizable && !pState.fitFixed;
      if (fitButton) {
        fitButton.hidden = !nativeSize || pState.serverResizable;
        fitButton.setAttribute("aria-pressed", String(!!pState.fitFixed));
      }
      mount.classList.toggle("pan-terminal", pan);
      if (!nativeSize || pState.serverResizable || pan) {
        const size = readingSize();
        if (xterm.options.fontSize !== size) xterm.options.fontSize = size;
      }
      if (!nativeSize) {
        try {
          fitViewer();
          if (waitForReady && pState.status !== "connected") return;
          if (ws.open && (xterm.cols !== pState.lastCols || xterm.rows !== pState.lastRows)) {
            pState.lastCols = xterm.cols;
            pState.lastRows = xterm.rows;
            ws.resize(xterm.cols, xterm.rows);
          }
        } catch {}
        return;
      }
      let proposed = null;
      if (pState.serverResizable) {
        try { proposed = fit.proposeDimensions(); } catch {}
      }
      const plan = planResizableSync(pState, proposed, ws.open, initCols, initRows);
      if (plan.send) ws.resize(plan.send.cols, plan.send.rows, plan.send.seq);
      if (!pState.serverResizable && !pan) {
        const cs = getComputedStyle(mount);
        const padX = (parseFloat(cs.paddingLeft) || 0) + (parseFloat(cs.paddingRight) || 0);
        const padY = (parseFloat(cs.paddingTop) || 0) + (parseFloat(cs.paddingBottom) || 0);
        const availW = Math.max(0, mount.clientWidth - padX - 4);
        const availH = Math.max(0, mount.clientHeight - padY - 2);
        if (availW > 0 && availH > 0) {
          const nextFont = computeFittedFontSize(availW, availH, plan.targetCols, plan.targetRows, readingSize(), isMobile() ? 3 : 9.5);
          if (xterm.options.fontSize !== nextFont) xterm.options.fontSize = nextFont;
        }
      }
      if (plan.shouldResizeXterm && (xterm.cols !== plan.targetCols || xterm.rows !== plan.targetRows)) {
        try { xterm.resize(plan.targetCols, plan.targetRows); } catch {}
      }
    },
  };
  T.ptyMap[pid] = pState;
  pState.syncSize();
  pState.connectTimer = setTimeout(() => {
    if (pState.status === "connecting") ws.close();
  }, 10000);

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
  const unbindScroll = bindTerminalScroll(mount, xterm);
  pState.cleanupMouse = () => {
    if (waitForReady) touchBar.inert = true;
    unbindScroll();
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
    if (managed && ev.ctrlKey && !ev.metaKey && !ev.altKey && !ev.shiftKey && ev.key === "]") {
      ev.preventDefault();
      if (!ev.repeat && S.target === T && T.ptyMap[pid] === pState) togglePaneMode(pid);
      return false;
    }
    if (pState.exited || pState.status === "closed") {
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
    if (pState.exited) return;
    const allowCPR = pState.lastCPRProbeAt > 0 && (Date.now() - pState.lastCPRProbeAt) < 1000;
    const out = nativeSize ? stripTerminalProbeReplies(data, allowCPR) : data;
    if (out) pState.sendBytes(encoder.encode(out));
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
      pState.syncSize();
    });
  });
  ro.observe(mount);
  pState.ro = ro;

  const updateFoot = (message = "") => {
    if (waitForReady) {
      const ready = pState.status === "connected";
      if (!ready) xterm.blur();
      xterm.options.disableStdin = !ready;
      xterm.element.inert = touchBar.inert = !ready;
      screenStatus.hidden = ready;
      if (message) {
        screenStatus.classList.remove("ax-busy");
        screenStatus.textContent = message;
      }
    }
    const tile = S.target && S.target.tileEls[pid];
    const curPane = targetPaneById(pid) || pane;
    if (tile && curPane) {
      renderPaneFoot(tile, curPane, effectivePaneMode(curPane), (S.target.layout.panes || []).length);
      const rbar = tile.querySelector(".pty-reconnect-bar");
      if (rbar) rbar.hidden = !(pState.exited || pState.status === "closed" || pState.status === "exited");
    }
    if (S.target && S.target.activePaneId === pid) renderTargetBar();
  };

  const connected = () => {
    if (S.target !== T || T.ptyMap[pid] !== pState || !ws.open ||
        pState.status !== "connecting" || !mount.isConnected) return;
    clearTimeout(pState.connectTimer);
    pState.status = "connected";
    updateFoot();
    pState.syncSize();
    // Never take keyboard focus halfway through a command typed while a
    // screen was unavailable. A Rex screen needs a fresh click or focus.
    if (!rex && !attempt && !isMobile() && T.activePaneId === pid && !S.modal) xterm.focus();
  };
  if (waitForReady) updateFoot();
  else ws.onopen = connected;
  ws.ondata = chunk => {
    if (!S.target || S.target.ptyMap[pid] !== pState) return;
    if (managed && pState.status !== "connected") {
      ws.close();
      return;
    }
    attempt = 0;
    if (nativeSize && bytesContainCPRProbe(chunk)) {
      pState.lastCPRProbeAt = Date.now();
    }
    pState.inFlightWrites++;
    xterm.write(chunk, () => {
      pState.inFlightWrites = Math.max(0, pState.inFlightWrites - 1);
      // WS OPEN and size metadata both precede the first live Rex frame.
      if (rex && chunk.length && pState.status === "connecting") connected();
    });
  };
  const termLbl = rex ? "Screen" : "PTY";
  ws.onmessage = msg => {
    if (!S.target || S.target.ptyMap[pid] !== pState) return;
    if (msg.type === "meta" || msg.type === "pane_size") {
      if (managed && msg.type === "meta") {
        if (!(msg.mode === "managed" || msg.managed === true) ||
            msg.managed_run_id !== sess.managed_run_id || !sameRoute()) {
          pState.exited = true;
          pState.status = "closed";
          updateFoot("Session changed. Open it again from Sessions.");
          ws.close();
          return;
        }
      } else if (resuming && msg.type === "meta" && msg.managed && msg.managed_run_id) {
        // A manual stopped resume can start a supervisor during upgrade.
        // Only carry PTY mode across to that exact confirmed generation.
        pState.resumedRun = msg.managed_run_id;
        refreshSnapshot();
        refreshTargetLayout(true);
      }
      const shouldSync = applyTerminalSizeMessage(pState, msg);
      if ((managed || resuming) && msg.type === "meta") connected();
      else if (shouldSync) pState.syncSize();
    } else if (msg.type === "layout_changed") {
      refreshTargetLayout(true);
    } else if (msg.type === "exit") {
      pState.exited = true;
      pState.exitCode = msg.code || 0;
      pState.status = "exited";
      if (!waitForReady) xterm.write(`\r\n\x1b[2m[pane closed — press r to reconnect, or Ctrl-s a for Sessions]\x1b[0m\r\n`);
      updateFoot(`${termLbl} closed.`);
      refreshTargetLayout(true);
    } else if (msg.type === "error") {
      pState.exited = true;
      pState.status = "closed";
      if (!waitForReady) xterm.write(`\r\n\x1b[31m[PTY error: ${msg.message || "unknown"}]\x1b[0m\r\n`);
      updateFoot(`${termLbl} error: ${msg.message || "unknown"}`);
    }
  };
  ws.onerror = () => {
    if (!S.target || S.target.ptyMap[pid] !== pState) return;
    if (!pState.exited) { pState.status = "closed"; updateFoot(`${termLbl} disconnected.`); }
  };
  ws.onclose = () => {
    if (!S.target || S.target.ptyMap[pid] !== pState) return;
    clearTimeout(pState.connectTimer);
    pState.inFlightWrites = 0;
    if (!pState.exited) {
      if (attempt < 3 && visiblePane(pane) && navigator.onLine !== false) {
        pState.reconnectTimer = setTimeout(() => {
          if (visiblePane(pane) && navigator.onLine !== false) pState.reconnect(attempt + 1);
        }, 800 * (2 ** attempt));
      }
      pState.status = "closed";
      if (!waitForReady) xterm.write("\r\n\x1b[2m[disconnected — press r to reconnect]\x1b[0m\r\n");
      updateFoot(`${termLbl} disconnected.`);
    }
  };
}

import { $, COL_BY_KEY, GROUP_CYCLE, S, SPINNER, STATE_CYCLE, TABULAR_COLS, activeThemeProfile, ageOf, allows, applyHighlight, applyResolvedTheme, ax, axVersion, canInteractSession, canMutateLocalSession, canMutateSession, canonicalGroupBy, cellHTML, cellPlainText, cellTooltip, colLabel, colWidth, colWidthPx, costShort, costStr, displayName, esc, flash, formatTurnStamp, groupLabel, harnessClass, hasSessionCtx, humanTok, initialStateFilter, isMobile, isNonAgentPane, keyFor, patchKeyedList, pickRandomBuiltInTheme, reconcileYoloPending, renderMarkdown, requireWritable, rexLabel, saveColumnsPrefs, saveGroupPrefs, saveLayoutPref, saveLocCollapsed, saveLocGroupBy, saveNonAgentPref, saveSidebarPrefs, saveSortPref, saveSplits, saveWebThemePref, scrollItemIntoView, sessionArchived, sessionEventTime, sessionModelLabel, setMobileDrawer, settingsIconSVG, stateLabel, statusHTML, statusRank, tildeTail, turnsSignature, yoloIconSVG, yoloPendingLabel, yoloPendingMode } from "./state.js";
import { preferredTarget, sessionHost, sessionKey } from "./client-api.js";
import { canFocusHost, managedSession, stripCompositeJS } from "./client-session.js";
import { isTransientFetchErr } from "./client.js";
import { acceptSnapshot, boot, connectSSE, scheduleLiveRecompute } from "./events.js";
import { reconcileOutgoing, renderOutgoing } from "./outbox.js";
import { availableLocGroups, buildLocationRows, canActOnLocation, canMoveLocation, cycleLocGroup, fitSidebarWidth, globalLocationState, localHistory, locGroupKey, locGroupLabel, locIndex, locSelection, locationControls, locationMuxName, locationOwner, matchesMux, mobileLocationKey, muxLabel, renderLocations, rexHistory, selectLocByIndex, selectedLocRow, setAllLocParentsCollapsed, startLocationFilter, toggleClosedHistory, toggleLocGroupFold, toggleLocParentFold, toggleLocations, unusedClosedLocations } from "./locations.js";
import { applyTermTheme, closeWorkspace, openLocationTerminal, openSessionWorkspace, renderMobilePaneStrip, renderTargetBar, renderTargetCanvas, renderTraceClusterHTML, syncTargetArchive } from "./target.js";
import { applyMermaidTheme, hydrateMermaid } from "./diagrams.js";
import { canSetProject, clientSummary, closeModal, confirmKillSelected, confirmLocationCloseOrForget, openBackupModal, openClientsModal, openColumnsModal, openCreateLocationModal, openForkSessionModal, openHelpModal, openMoveOrSwapLocationModal, openMoveSessionModal, openNewSessionModal, openProjectModal, openRenameLocationModal, openRenameSessionModal, openRestoreModal, openResumeArgsModal, openSettingsModal, openTagSessionModal, showModal } from "./modals.js";

const LIFECYCLE_LABELS = {
  "live-working": "working-live",
  "live-waiting": "waiting-live",
  "live-done-resident": "done-resident",
  live: "live",
  crashed: "crashed",
  concluded: "concluded",
  dormant: "dormant",
};

const GROUP_BUCKETS = {
  host: (s) => {
    const h = sessionHost(s);
    return [h || "\x00local", h || "local"];
  },
  harness: (s, na) => na ? ["\xffnonagent", "Non-agent panes"] : [s.harness || "\x00unknown", s.harness || "(unknown)"],
  dir: (s) => [s.dir || "\x00nodir", tildeTail(s.dir, 0) || "(no dir)"],
  location: (s, _na, membership) => {
    const place = membership.get(sessionKey(s))?.[0];
    if (s.location_key || place) {
      const k = s.location_key || place.key;
      return [k, rexLabel(s.location_path || place?.display_path || s.locator || k)];
    }
    const loc = s.location_path || s.locator || "";
    return [loc || "\x00noloc", loc || "(no location)"];
  },
  mux: (s, _na, membership) => {
    const places = membership.get(sessionKey(s)) || [];
    const mx = s.mux || (places[0] ? locationMuxName(places[0]) : "");
    return [mx || "\x00nomux", mx ? muxLabel(mx) : "(no Client)"];
  },
  model: (s, na) => na ? ["\xffnonagent", "Non-agent panes"] : [s.model || "\x00nomodel", s.model || "(unknown model)"],
  run: (s, na) => na ? ["\xffnonagent", "Non-agent panes"] : [s.group || ("\x00solo:" + sessionKey(s)), s.group || "(no run)"],
  state: (s, na) => {
    if (na) return ["5:pane", "Non-agent panes"];
    const stopped = s.state !== "live";
    if (!stopped && (s.waiting === "input" || s.waiting === "auth" || s.waiting === "done")) return ["0:needs", "Needs you"];
    if (!stopped && (s.activity === "working" || s.waiting === "children")) return ["1:working", "Working"];
    if (s.state === "live") return ["2:live", "Live"];
    if (s.state === "crash") return ["3:crash", "Crash"];
    return ["4:stopped", "Stopped"];
  },
  status: (s, na) => {
    if (na) return ["11:pane", "Non-agent panes"];
    if (s.waiting === "input") return ["0:needs_you", "Needs you"];
    if (s.waiting === "auth") return ["1:needs_auth", "Needs auth"];
    if (s.waiting === "done") return ["2:review", "Review"];
    if (s.waiting === "children") return ["3:waiting", "Waiting"];
    if (s.failed) return ["4:failed", "Failed"];
    if (s.done) return ["5:done", "Done"];
    if (s.activity === "working") return ["6:working", "Working"];
    if (s.detached && s.state === "live") return ["7:detached", "Detached"];
    if (s.state === "live") return ["8:idle", "Idle"];
    if (s.state === "crash") return ["9:crash", "Crash"];
    return ["10:inactive", "Inactive"];
  },
  lifecycle: (s, na) => {
    if (na) return ["pane", "Non-agent panes"];
    const life = s.display_phase || s.lifecycle || "";
    return life ? [life, LIFECYCLE_LABELS[life] || life] : ["\x00unknown", "(unknown)"];
  },
  activity: (s, na) => {
    if (na) return ["4:pane", "Non-agent panes"];
    if (s.waiting) return ["0:waiting", "Waiting"];
    if (s.activity === "working") return ["1:working", "Working"];
    if (s.activity === "idle" || s.state === "live") return ["2:idle", "Idle"];
    return ["3:inactive", "Inactive"];
  },
  effort: (s, na) => {
    if (na) return ["\xffnonagent", "Non-agent panes"];
    const eff = (s.effort || "").trim();
    return eff ? [eff, eff] : ["\x00unset", "(unset)"];
  },
  yolo: (s, na) => na ? ["2:pane", "Non-agent panes"] : (s.yolo || yoloPendingMode(s)) ? ["0:yolo", "YOLO"] : ["1:standard", "Standard"],
  archived: (s, na) => na ? ["2:pane", "Non-agent panes"] : sessionArchived(s) ? ["1:archived", "Archived"] : ["0:active", "Active"],
};

function groupBucket(groupBy, s, membership) {
  const fn = GROUP_BUCKETS[groupBy];
  if (fn) return fn(s, isNonAgentPane(s), membership);
  if (groupBy.startsWith("tag:")) {
    const tk = groupBy.slice(4);
    const match = (s.labels || []).find((l) => l.startsWith(tk + "="));
    return match ? [match.slice(tk.length + 1), match] : ["\x00untagged", "(untagged)"];
  }
  return ["", "(none)"];
}

// --- Sessions Filtering, Sorting & Grouping ---
// Delegation labels affect the picker only, not the harness relationship.
function pickerChild(s) {
  return !!s.subagent || !!s.labels?.some(label => /^ax\.parent=\s*\S/.test(label));
}

// Explicit unambiguous Session ID (or >=8 char prefix) in all-fields search can
// reveal a non-archived worker hidden by State, without bypassing host,
// location, mux or permissions.
function findExplicitWorkerReveal(candidates, q) {
  if (!q || /\s/.test(q) || S.stateFilter === "Archived") return null;
  const slash = q.indexOf("/");
  let qHost = "", qID = q;
  if (slash >= 0) {
    if (q.indexOf("/", slash + 1) >= 0) return null;
    qHost = q.slice(0, slash);
    qID = q.slice(slash + 1);
    if (!qHost || !qID) return null;
  }
  const exact = [], prefix = [];
  for (const cand of candidates) {
    if (cand.isArchived) continue;
    if (qHost && (sessionHost(cand.s) || "local").toLowerCase() !== qHost) continue;
    const id = String(cand.s.id || "").toLowerCase();
    if (!id) continue;
    if (id === qID) exact.push(cand);
    else if (qID.length >= 8 && id.startsWith(qID)) prefix.push(cand);
  }
  const hit = exact.length === 1 ? exact[0] : (exact.length === 0 && prefix.length === 1 ? prefix[0] : null);
  return hit && hit.child && !hit.matches[S.stateFilter] ? hit : null;
}

// On phones the two global drawer rows and the State bar are two entry
// points to one choice. A named Location remains an explicit, removable scope.
export function recomputeRows(enterLocation = false) {
  const mobile = isMobile();
  if (mobile && !S.locQuery && ["__all__", "__live__"].includes(S.locSelectedKey)) {
    S.locSelectedKey = mobileLocationKey(S.stateFilter);
  }
  const counts = S.scopeCounts = Object.fromEntries(STATE_CYCLE.map(state => [state, 0]));
  S.hiddenWorkerCount = 0;
  const membership = buildLocationRows();
  const all = S.snap?.sessions || [];
  reconcileYoloPending(all);
  const selected = selectedLocRow();
  const selLoc = mobile && selected.kind === "live" ? { kind: "all" } : selected;

  if (selLoc.kind === "empty") {
    S.rows = [];
    S.cursor = 0;
    S.selectedSessionKey = "";
    return;
  }

  const activeFilterMode = S.mode !== "normal" ? S.mode : S.committedMode;
  const q = S.query.trim().toLowerCase();

  let list = [];
  const archived = [];
  const subagents = [];
  const scopedAgents = [];
  const scopedWorkers = [];
  for (const s of all) {
    const key = sessionKey(s);
    const isNonAgent = isNonAgentPane(s);
    if (isNonAgent && S.hideNonAgentPanes) continue;
    const places = membership.get(key) || [];
    const stopped = !isNonAgent && s.state !== "live";
    if (selLoc.members && !selLoc.members.has(s)) continue;
    const historyDim = !selLoc.members && !isNonAgent && stopped && ["live", "parent", "target", "group"].includes(selLoc.kind);
    if (historyDim && S.locHideClosed) continue;
    if (selLoc.kind === "none" && (isNonAgent || places.length)) continue;
    if (selLoc.kind === "group" && !selLoc.members) {
      const ok = selLoc.groupDim === "host"
        ? (places.some((l) => (l.remote ? (l.host || "remote") : "local") === selLoc.groupName) || (!stopped && (sessionHost(s) || "local") === selLoc.groupName))
        : (places.some((l) => locationMuxName(l) === selLoc.groupName) || (isNonAgent && s.mux === selLoc.groupName));
      if (!ok) continue;
    }
    if (selLoc.kind === "parent" && !places.some((l) => l.parent_key === selLoc.parentKey)) continue;
    if (selLoc.kind === "target" && !places.some((l) => l.key === selLoc.locKey)) continue;
    const liveWithoutTarget = !isNonAgent && !stopped && !S.muxFilter && (s.managed || sessionHost(s));
    if (selLoc.kind === "live" && !liveWithoutTarget) {
      const liveInLoc = places.some((l) => l.live && l.window_id && (!S.muxFilter || locationOwner(l) === S.muxFilter));
      const nonAgentNoLocs = isNonAgent && !places.length && !(S.snap?.locations?.length) && (!S.muxFilter || s.mux === S.muxFilter);
      if (!liveInLoc && !nonAgentNoLocs) continue;
    }
    if (selLoc.kind !== "none" && !matchesMux(s, places)) continue;
    if (S.hostFilter && (s.host || "local") !== S.hostFilter) {
      if (!enterLocation) continue;
      S.hostFilter = "";
    }
    const isWorking = !isNonAgent && !stopped && (s.activity === "working" || s.waiting === "children");
    const isNeedsYou = !isNonAgent && !stopped && (s.waiting === "input" || s.waiting === "auth" || s.waiting === "done");
    const isArchived = !isNonAgent && sessionArchived(s);
    const child = !isNonAgent && pickerChild(s);
    const matches = isNonAgent ? {
      All: true,
      Live: true,
      "All + subagents": true,
      "Live + subagents": true,
    } : {
      All: !isArchived && !child,
      Live: !isArchived && !stopped && !child,
      "Needs you": !isArchived && isNeedsYou,
      Working: !isArchived && isWorking,
      Idle: !isArchived && !stopped && !isWorking && !isNeedsYou,
      "All + subagents": !isArchived,
      "Live + subagents": !isArchived && !stopped,
      Subagents: !isArchived && child,
      Archived: isArchived,
    };
    if (!isNonAgent) scopedAgents.push({ s, key, historyDim, child, isArchived, matches });
    // Explicit marks span States. Only a pending visual range belongs to this list.
    if (S.visual?.keys.has(key) && !matches[S.stateFilter] && !enterLocation) S.visual = null;
    // Count from the same Location, host, mux and search as the results.
    if (q) {
      if (activeFilterMode === "search") {
        if (isNonAgent) continue;
        if (S.searchHits && !S.searchHits.has(key)) continue;
      } else if (activeFilterMode === "filter_col" && S.filterColKey) {
        if (!cellPlainText(S.filterColKey, s).toLowerCase().includes(q)) continue;
      } else if (activeFilterMode === "filter") {
        const hay = [
          s.harness, s.cmd, s.mux, s.name, s.title, s.dir, s.model, s.model_provider, key,
          s.locator, s.pane_id, s.location_path, s.location_key, s.group, (s.labels || []).join(" "), s.host
        ].join(" ").toLowerCase();
        if (!hay.includes(q) && !places.some(l => [l.display_path, l.key, locationMuxName(l), rexLabel(l.display_path)]
          .some(v => v?.toLowerCase().includes(q)))) continue;
      }
    }
    if (!isNonAgent) {
      for (const state of STATE_CYCLE) if (matches[state]) counts[state]++;
      if (!isArchived && child) scopedWorkers.push({ key, matches });
    }
    if (!matches[S.stateFilter]) {
      if (!isNonAgent && enterLocation && isArchived) archived.push({ s, historyDim });
      else if (enterLocation && S.stateFilter === "All" && child) subagents.push({ s, historyDim });
      continue;
    }
    list.push({ s, historyDim });
  }
  // Enter on a specific Target reveals its workers even alongside a shell
  // or a top-level Session. A broader Location only expands if necessary.
  if (subagents.length && (selLoc.kind === "target" || !counts.All)) {
    S.stateFilter = "All + subagents";
    list = list.length ? list.concat(subagents) : subagents;
  } else if (!list.length && archived.length) {
    S.stateFilter = "Archived";
    list = archived;
  } else if (activeFilterMode === "filter" && q) {
    const revealed = findExplicitWorkerReveal(scopedAgents, q);
    if (revealed && !list.some(it => sessionKey(it.s) === revealed.key)) {
      list.push({ s: revealed.s, historyDim: revealed.historyDim });
    }
  }
  const revealState = S.stateFilter === "Live" ? "Live + subagents" : S.stateFilter === "All" ? "All + subagents" : "";
  if (revealState && scopedWorkers.length) {
    const shownKeys = new Set(list.map(it => sessionKey(it.s)));
    S.hiddenWorkerCount = scopedWorkers.filter(w => w.matches[revealState] && !shownKeys.has(w.key)).length;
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
      case "archived": return sessionArchived(s) ? 0 : 1;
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
    return c || sessionKey(a.s).localeCompare(sessionKey(b.s));
  });

  // Optional grouping
  const groupBy = canonicalGroupBy(S.groupBy);
  if (groupBy === "none") {
    S.rows = list.map((it) => ({ kind: "session", s: it.s, historyDim: it.historyDim }));
  } else {
    const groups = new Map();
    for (const it of list) {
      const [gKey, gLabel] = groupBucket(groupBy, it.s, membership);
      const bucket = groups.get(gKey) || { key: gKey, label: gLabel, members: [] };
      bucket.members.push(it);
      groups.set(gKey, bucket);
    }
    const out = [];
    for (const bucket of groups.values()) {
      const { key: groupKey, label, members } = bucket;
      let working = 0, waiting = 0, live = 0, panes = 0, cost = 0, latest = 0;
      for (const it of members) {
        if (isNonAgentPane(it.s)) {
          panes++;
        } else {
          if (it.s.waiting) waiting++;
          else if (it.s.activity === "working") working++;
          if (it.s.state === "live") live++;
          if (it.s.has_cost) cost += it.s.cost;
        }
        const t = new Date(it.s.last || it.s.created || 0).getTime();
        if (t > latest) latest = t;
      }
      const collapsed = S.collapsedGroups.has(groupKey);
      out.push({ kind: "group", groupKey, label, count: members.length, panes, working, waiting, live, cost, latest, collapsed });
      for (const it of members) {
        const mustSurface = !isNonAgentPane(it.s) && (it.s.waiting === "input" || it.s.waiting === "auth" || it.s.waiting === "children");
        if (!collapsed || mustSurface) {
          out.push({ kind: "session", s: it.s, historyDim: it.historyDim });
        }
      }
    }
    S.rows = out;
  }

  // Preserve cursor on previously selected session if still visible
  if (S.selectedSessionKey) {
    const idx = S.rows.findIndex((r) => r.kind === "session" && sessionKey(r.s) === S.selectedSessionKey);
    if (idx >= 0) S.cursor = idx;
  }
  S.cursor = Math.max(0, Math.min(S.rows.length - 1, S.cursor));
  if (subagents.length && !counts.All && (!currentSession() || isNonAgentPane(currentSession()))) {
    const idx = S.rows.findIndex(r => r.kind === "session" && !isNonAgentPane(r.s));
    if (idx >= 0) S.cursor = idx;
  }
  S.selectedSessionKey = sessionKey(currentSession());
}

export function currentRow() {
  return S.rows[S.cursor] || null;
}

export function currentSession() {
  const r = currentRow();
  return r && r.kind === "session" ? r.s : null;
}

export function selectedSessionKeys() {
  const keys = new Set(S.marks);
  if (S.visual) S.visual.keys.forEach((key) => keys.add(key));
  else if (!keys.size && currentSession()) keys.add(sessionKey(currentSession()));
  return [...keys];
}

function archiveSelectionLabel() {
  // Marks can span filters; a visual range is always in the current list.
  if (!S.marks.size) return S.stateFilter === "Archived" ? "Unarchive" : "Archive";
  let archived = false, active = false;
  for (const s of S.snap?.sessions || []) {
    const key = sessionKey(s);
    if (!S.marks.has(key) && !S.visual?.keys.has(key)) continue;
    if (sessionArchived(s)) archived = true;
    else active = true;
    if (archived && active) return "Toggle archive";
  }
  return archived ? "Unarchive" : "Archive";
}

function checkedSelection(pred) {
  const keys = new Set(selectedSessionKeys());
  const selected = (S.snap?.sessions || []).filter((s) => keys.has(sessionKey(s)));
  if (selected.length !== keys.size) {
    flash("Selection changed. Clear it and select Sessions again.", true);
    return null;
  }
  return selected.length && selected.every(pred) ? selected : null;
}

export function mutableSelection() {
  return checkedSelection(canMutateSession);
}

export function localMutableSelection() {
  return checkedSelection(canMutateLocalSession);
}

function rowKey(r) {
  return r.kind === "session" ? "s:" + sessionKey(r.s) : "g:" + (r.groupKey || r.label);
}

function scrollSessionRowIntoView(curEl) {
  const hdr = $("col-header");
  const hdrH = (!isMobile() && hdr && hdr.offsetParent) ? hdr.getBoundingClientRect().height : 0;
  scrollItemIntoView($("table-scroll"), curEl, S.cursor, S.rows.length, hdrH);
}

function updateVisualRange() {
  const anchor = S.rows.findIndex((r) => rowKey(r) === S.visual.anchorKey);
  if (anchor < 0) return;
  S.visual.keys.clear();
  for (let i = Math.min(anchor, S.cursor); i <= Math.max(anchor, S.cursor); i++) {
    const s = S.rows[i].s;
    if (s) S.visual.keys.add(sessionKey(s));
  }
}

// Keep the native picker and its current option mounted during live updates.
function syncMobileChoice(id, options, value, caption) {
  const select = $(id);
  for (let i = 0; i < options.length; i++) {
    const [key, text] = options[i];
    const opt = select.options[i];
    if (!opt) select.add(new Option(text, key));
    else {
      if (opt.value !== key) opt.value = key;
      if (opt.text !== text) opt.text = text;
    }
  }
  if (select.length > options.length) select.length = options.length;
  if (select.value !== value) select.value = value;
  const label = $(id + "-value");
  if (label.textContent !== caption) label.textContent = caption;
}

// Both directions are explicit: choosing the current option again doesn't
// fire a native change event. Keep a desktop-only sort available on rotation.
const mobileSorts = [
  ["age", "Recent"], ["name", "Name"], ["harness", "Harness"],
  ["ctx", "Context %"], ["cost", "Cost"], ["host", "Host"],
];

function scopeCount(state) {
  return state === "Archived" && !S.archiveLoaded ? undefined : S.scopeCounts?.[state];
}

function scopeLabel(state) {
  const label = stateLabel(state);
  const count = scopeCount(state);
  return count == null ? label : `${label} (${count})`;
}

function renderMobileChoices() {
  const states = STATE_CYCLE.map(state => [state, scopeLabel(state)]);
  syncMobileChoice("mobile-state", states, S.stateFilter, stateLabel(S.stateFilter));
  const badge = $("mobile-state-count");
  const number = String(scopeCount(S.stateFilter) ?? "");
  if (badge.textContent !== number) badge.textContent = number;

  const dims = availableGroupDims();
  const groupBy = canonicalGroupBy(S.groupBy);
  if (!dims.includes(groupBy)) dims.push(groupBy);
  syncMobileChoice("mobile-group", dims.map(key => [key, groupLabel(key)]), groupBy, groupLabel(groupBy));

  const sorts = [...mobileSorts];
  const key = S.sortColKey;
  if (!sorts.some(([k]) => k === key)) sorts.push([key, COL_BY_KEY[key]?.label || colLabel(key) || key]);
  const choices = sorts.flatMap(([k, label]) => {
    if (k === "age") return [["-age", "Newest first", "Newest"], ["age", "Oldest first", "Oldest"]];
    const numeric = k === "cost" || k === "ctx";
    const asc = [k, `${label} · ${numeric ? "Low to high" : "Ascending"}`, `${label} ↑`];
    const desc = ["-" + k, `${label} · ${numeric ? "High to low" : "Descending"}`, `${label} ↓`];
    return numeric ? [desc, asc] : [asc, desc];
  });
  const sort = (S.sortDesc ? "-" : "") + key;
  syncMobileChoice("mobile-sort", choices, sort, choices.find(([k]) => k === sort)[2]);
}

function hiddenWorkersInfo() {
  return {
    nextState: S.stateFilter === "Live" ? "Live + subagents" : "All + subagents",
    word: S.hiddenWorkerCount === 1 ? "subagent" : "subagents",
  };
}

function restoreCountLabel(items, { bold = false, deadWord = true, dimSub = false } = {}) {
  const subN = items.filter((e) => e.subagent).length;
  const regN = items.length - subN;
  const num = (n) => bold ? `<b>${n}</b>` : String(n);
  if (regN > 0 && subN > 0) {
    const tail = dimSub ? `<span class="c-dim">(+${subN} sub)</span>` : `(+${subN} sub)`;
    return `${num(regN)} ${regN === 1 ? "session" : "sessions"} ${tail}`;
  }
  if (regN === 0 && subN > 0) {
    return `${num(subN)} ${subN === 1 ? "subagent" : "subagents"}`;
  }
  return `${num(regN)}${deadWord ? " dead" : ""} ${regN === 1 ? "session" : "sessions"}`;
}

export function renderMobileFilterBar() {
  const bar = $("mobile-filter-bar");
  if (!bar) return;
  const mob = isMobile();
  bar.hidden = !mob;
  if (!mob) return;

  renderMobileChoices();
  const hasNonAgent = (S.snap?.sessions || []).some(isNonAgentPane);
  const hostHTML = S.hostFilter
    ? `<button type="button" class="mob-chip mob-host-chip active" data-mhost="${esc(S.hostFilter)}" aria-label="Clear host filter ${esc(S.hostFilter)}">${esc(S.hostFilter)} ×</button>`
    : "";
  const panesHTML = (hasNonAgent || S.hideNonAgentPanes)
    ? `<button type="button" class="mob-chip${S.hideNonAgentPanes ? "" : " active"}" id="mob-panes-toggle" data-toggle-panes aria-pressed="${!S.hideNonAgentPanes}" aria-label="${S.hideNonAgentPanes ? "Show live non-agent panes" : "Hide live non-agent panes"}">Panes: ${S.hideNonAgentPanes ? "Hidden" : "Shown"}</button>`
    : "";
  const { nextState: nextSubState, word: workerWord } = hiddenWorkersInfo();
  const hiddenWorkersHTML = S.hiddenWorkerCount > 0
    ? `<button type="button" class="mob-chip" id="mob-hidden-workers" data-show-subagents="${esc(nextSubState)}" aria-label="Show ${S.hiddenWorkerCount} hidden ${workerWord}">+${S.hiddenWorkerCount} ${workerWord} hidden</button>`
    : "";

  const host = $("mobile-filter-pills");
  const html = hostHTML + (S.muxFilter ? `<button type="button" class="mob-chip active" data-clear-mux aria-label="Clear Client filter">${esc(muxLabel(S.muxFilter))} ×</button>` : "") + hiddenWorkersHTML + panesHTML;
  if (host._lastHTML !== html) {
    host.hidden = !html;
    host.innerHTML = host._lastHTML = html;
  }

  const wrap = $("mobile-search-wrap");
  const showSearch = !!(S.mobSearchOpen || S.query);
  if (wrap) wrap.hidden = !showSearch;
  const modeBtn = $("mobile-search-mode");
  if (modeBtn) {
    const isFull = S.mobSearchMode === "search";
    modeBtn.textContent = isFull ? "Messages" : "Sessions";
    modeBtn.setAttribute("aria-label", isFull ? "Search messages, switch to sessions" : "Search sessions, switch to messages");
    modeBtn.classList.toggle("is-active", isFull);
    modeBtn.setAttribute("aria-pressed", isFull ? "true" : "false");
  }
  const inp = $("mobile-search-input");
  const clr = $("mobile-search-clear");
  if (inp) {
    const ph = S.mobSearchMode === "search" ? "Search messages" : "Search sessions";
    inp.setAttribute("aria-label", ph);
    if (inp.placeholder !== ph) inp.placeholder = ph;
    if (document.activeElement !== inp) inp.value = S.query;
  }
  if (clr) clr.hidden = !S.query;

  const restBar = $("mobile-restore-bar");
  const restItems = !S.readOnly && Array.isArray(S.restorePlan?.restorable) ? S.restorePlan.restorable : [];
  const restoreN = restItems.length;
  if (restBar) {
    restBar.hidden = restoreN <= 0;
    const label = restoreCountLabel(restItems, { bold: true, deadWord: true });
    const rHTML = restoreN > 0
      ? `<button type="button" class="mob-restore-btn" id="mob-restore-trigger"><span>↺ Restore ${label}</span><span class="c-dim">›</span></button>`
      : "";
    if (restBar._lastHTML !== rHTML) {
      restBar._lastHTML = rHTML;
      restBar.innerHTML = rHTML;
      $("mob-restore-trigger")?.addEventListener("click", () => openRestoreModal());
    }
  }

  const selBar = $("mobile-select-bar");
  if (selBar) {
    const showSel = !S.readOnly && S.mobSelectMode;
    selBar.hidden = !showSel;
    if (showSel) {
      const cnt = S.marks.size;
      const dis = cnt === 0 ? " disabled" : "";
      const picked = S.snap?.sessions?.filter(s => S.marks.has(sessionKey(s))) || [];
      const prefer = picked.some(managedSession);
      const move = cnt && picked.length === cnt && picked.every(s => allows(s, "move") && managedSession(s) === prefer);
      const sHTML = `<span class="mob-sel-cnt">${cnt} selected</span>
        <div class="mob-sel-acts">
          <button type="button" class="mob-sel-btn" data-msel="tag"${dis}>Tag</button>
          ${move ? `<button type="button" class="mob-sel-btn" data-msel="move">${prefer ? "Prefer" : "Move"}</button>` : ""}
          <button type="button" class="mob-sel-btn" data-msel="archive"${dis}>${archiveSelectionLabel()}</button>
          <button type="button" class="mob-sel-btn is-danger" data-msel="stop"${dis}>Stop</button>
          <button type="button" class="mob-sel-btn is-done" data-msel="done">Done</button>
        </div>`;
      if (selBar._lastHTML !== sHTML) {
        selBar._lastHTML = sHTML;
        selBar.innerHTML = sHTML;
        selBar.querySelectorAll("[data-msel]").forEach((btn) => {
          btn.addEventListener("click", () => {
            const act = btn.dataset.msel;
            if (act === "done") {
              S.mobSelectMode = false;
              S.marks.clear();
              S.visual = null;
              recomputeAndRender();
              return;
            }
            if (!S.marks.size) return;
            if (act === "tag") openTagSessionModal();
            else if (act === "move") openMoveSessionModal();
            else if (act === "archive") toggleArchiveSelected();
            else if (act === "stop") confirmKillSelected();
          });
        });
      }
    }
  }
}

export function openMobileListMenu() {
  const snap = S.snap || {};
  const hostList = availableHosts();
  const activeMuxes = (snap.active_muxes || []).filter(Boolean);
  const restItems = !S.readOnly && Array.isArray(S.restorePlan?.restorable) ? S.restorePlan.restorable : [];
  const hasFilters = !!(S.query || S.committedMode || S.stateFilter !== "All" || S.muxFilter || S.hostFilter || S.locSelectedKey !== "__all__");

  const radioSection = (summary, attr, values, activeVal, labelFn) => {
    const rows = ["", ...values].map((v) => {
      const active = activeVal === v;
      return `<button type="button" class="mob-sheet-row${active ? " is-active" : ""}" ${attr}="${esc(v)}">
        <span class="mob-sheet-lbl">${esc(labelFn(v))}</span>
        ${active ? `<span class="mob-sheet-check">✓</span>` : ""}
      </button>`;
    });
    return `<details class="mob-details"><summary>${esc(summary)}</summary><div class="mob-sheet-group">${rows.join("")}</div></details>`;
  };

  const sections = [];
  if (hostList.length > 1) {
    sections.push(radioSection(`Host · ${S.hostFilter || "All"}`, "data-ml-host", hostList, S.hostFilter, (h) => h || "All hosts"));
  }
  if (activeMuxes.length > 1) {
    sections.push(radioSection(`Client · ${muxLabel(S.muxFilter) || "All"}`, "data-ml-mux", activeMuxes, S.muxFilter, (m) => muxLabel(m) || "All Clients"));
  }

  const appRows = [];
  if (S.groupBy !== "none") {
    appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="collapse-groups"><span class="mob-sheet-lbl">Collapse all groups</span></button>`);
    appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="expand-groups"><span class="mob-sheet-lbl">Expand all groups</span></button>`);
  }
  appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="toggle-panes" aria-pressed="${!S.hideNonAgentPanes}">
    <span class="mob-sheet-lbl">Show non-agent panes</span>
    <span class="mob-sheet-pill${S.hideNonAgentPanes ? "" : " is-on"}">${S.hideNonAgentPanes ? "Off" : "On"}</span>
  </button>`);
  if (!S.readOnly) {
    appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="toggle-select">
      <span class="mob-sheet-ico">☑</span>
      <span class="mob-sheet-lbl">${S.mobSelectMode ? "Exit multi-select" : "Select Sessions…"}</span>
    </button>`);
  }
  if (hasFilters) {
    appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="reset-view">
      <span class="mob-sheet-ico">↺</span>
      <span class="mob-sheet-lbl">Reset all filters</span>
    </button>`);
  }
  if (restItems.length > 0) {
    appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="restore">
      <span class="mob-sheet-ico">↺</span>
      <span class="mob-sheet-lbl">Restore ${restoreCountLabel(restItems)}</span>
    </button>`);
  }
  if (snap.backups_available) appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="backups">
    <span class="mob-sheet-ico" aria-hidden="true">▤</span>
    <span class="mob-sheet-lbl">Session Backups</span>
    <span class="mob-sheet-dim">›</span>
  </button>`);
  appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="settings">
    <span class="mob-sheet-ico">${settingsIconSVG()}</span>
    <span class="mob-sheet-lbl">Settings</span>
    <span class="mob-sheet-dim">›</span>
  </button>`);
  if (S.needsReload) appRows.push(`<button type="button" class="mob-sheet-row" data-ml-act="reload">Reload AgentSwitch to update</button>`);
  sections.unshift(`<div class="mob-sheet-group">${appRows.join("")}</div>`);

  S.modal = { type: "plain" };
  showModal("View and settings", "", `<div class="mob-target-sheet">${sections.join("")}</div>`, "", 460);
  $("modal-backdrop")?.querySelector(".modal-box")?.classList.add("is-mob-sheet");

  const bd = $("modal-backdrop");
  bd?.querySelectorAll("[data-ml-host]").forEach((btn) => {
    btn.addEventListener("click", () => { closeModal(); setHostFilter(btn.dataset.mlHost || ""); });
  });
  bd?.querySelectorAll("[data-ml-mux]").forEach((btn) => {
    btn.addEventListener("click", () => { closeModal(); setMuxFilter(btn.dataset.mlMux || ""); });
  });
  const menuActions = {
    restore: openRestoreModal,
    backups: openBackupModal,
    settings: openSettingsModal,
    reload: () => location.reload(),
    "collapse-groups": () => { S.focus = "sessions"; collapseAllGroups(true); },
    "expand-groups": () => { S.focus = "sessions"; collapseAllGroups(false); },
    "reset-view": resetView,
    "toggle-panes": toggleNonAgentPanes,
    "toggle-select": () => {
      S.mobSelectMode = !S.mobSelectMode;
      if (!S.mobSelectMode) { S.marks.clear(); S.visual = null; }
      recomputeAndRender();
    },
  };
  bd?.querySelectorAll("[data-ml-act]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const fn = menuActions[btn.dataset.mlAct];
      closeModal();
      fn?.();
    });
  });
}

function pickerChoice(id, label, values, selected, defaultValue, title, display = value => value || "All") {
  const options = values.map(value => `<option value="${esc(value)}"${value === selected ? " selected" : ""}>${esc(display(value))}</option>`);
  return `<label class="nav-pill ax-choice${selected !== defaultValue ? " active-filter" : ""}" title="${esc(title)}">
    <span class="c-dim">${label}</span><select id="${id}" aria-label="${label}">${options.join("")}</select>
  </label>`;
}

function updatePickerControls(bar, html) {
  // A native select can emit change on each arrow press. Keep keyboard focus
  // on that field when updating the surrounding counts and actions.
  const focused = bar.querySelector("select:focus")?.id;
  bar.innerHTML = bar._lastHTML = html;
  if (focused) $(focused)?.focus({ preventScroll: true });
}

export function renderNavbar() {
  const snap = S.snap || {};
  const activeMuxes = (snap.active_muxes || []).filter(Boolean);
  if (S.muxFilter && !activeMuxes.includes(S.muxFilter)) S.muxFilter = "";

	const primaryMux = (snap.host_mux && activeMuxes.includes(snap.host_mux))
    ? snap.host_mux
    : (activeMuxes[0] || (snap.mux && snap.mux !== "composite" ? snap.mux : ""));

  if (isMobile()) {
    const curLoc = selectedLocRow();
    const locFiltered = curLoc && !["all", "live"].includes(curLoc.kind);
    const scope = curLoc?.kind === "empty" ? S.locQuery : curLoc?.label;
    const drawerSvg = `<svg width="18" height="18" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" aria-hidden="true"><path d="M2.5 5h11M2.5 11h7.5"/></svg>`;
    const searchSvg = `<svg width="17" height="17" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" aria-hidden="true"><circle cx="7" cy="7" r="4.5"/><path d="M10.4 10.4L14 14"/></svg>`;
    const plusSvg = `<svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" aria-hidden="true"><path d="M8 3.25v9.5M3.25 8h9.5"/></svg>`;
    const moreSvg = `<svg width="18" height="18" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><circle cx="3.2" cy="8" r="1.25"/><circle cx="8" cy="8" r="1.25"/><circle cx="12.8" cy="8" r="1.25"/></svg>`;
    const titleBtn = locFiltered
      ? `<button type="button" class="mob-nav-title" id="nav-mob-loc" aria-label="Clear Location filter: ${esc(curLoc.path || scope)}">${esc(scope)} ×</button>`
      : `<span class="mob-nav-title">Sessions</span>`;
    const left = [
      `<button type="button" class="mob-icon-btn" id="nav-drawer-btn" aria-label="Locations" title="Locations">${drawerSvg}</button>`,
      `<div class="mob-nav-heading">${titleBtn}<span class="brand-ver">AgentSwitch ${esc(axVersion())}</span></div>`,
    ].filter(Boolean).join("");

    const connection = $("list-connection");
    if (connection) {
      connection.hidden = !S.snap || S.conn === "live" || S.conn === "connecting";
      connection.classList.toggle("ax-busy", S.conn === "reconnecting");
      connection.textContent = S.conn === "offline" ? "Offline · Retry" : "Reconnecting…";
    }
    const restoreN = !S.readOnly && Array.isArray(S.restorePlan?.restorable) ? S.restorePlan.restorable.length : 0;
    const menuDot = restoreN > 0 || S.muxFilter || S.needsReload ? `<span class="mob-btn-dot" aria-hidden="true"></span>` : "";
    const searchActive = !!(S.mobSearchOpen || S.query);
    const right = [
      `<button type="button" class="mob-icon-btn${searchActive ? " is-active" : ""}" id="nav-mob-search" aria-label="Search" title="Search">${searchSvg}</button>`,
      !S.readOnly ? `<button type="button" class="mob-new-fab" id="nav-new" title="New Session" aria-label="New Session">${plusSvg}</button>` : "",
      `<button type="button" class="mob-icon-btn" id="nav-mob-menu" title="View & Settings" aria-label="View and Settings">${moreSvg}${menuDot}</button>`,
    ].filter(Boolean).join("");

    if ($("nav-drawer-btn") && $("nav-left")._phone === left && $("nav-right")._phone === right) {
      renderMobileFilterBar();
      return;
    }
    // The desktop controls share these nodes. Invalidate their render cache
    // so rotating back to desktop also reinstalls the right listeners.
    $("nav-left")._lastHTML = $("nav-right")._lastHTML = null;
    $("nav-left").innerHTML = $("nav-left")._phone = left;
    $("nav-right").innerHTML = $("nav-right")._phone = right;
    $("nav-drawer-btn")?.addEventListener("click", () => setMobileDrawer(!S.mobileDrawerOpen));
    $("nav-mob-loc")?.addEventListener("click", () => {
      S.locQuery = "";
      S.locSelectedKey = "__all__";
      S.marks.clear();
      S.visual = null;
      recomputeAndRender();
    });
    $("nav-mob-search")?.addEventListener("click", () => {
      if (S.mobSearchOpen && !S.query) {
        S.mobSearchOpen = false;
        renderNavbar();
        return;
      }
      S.mobSearchOpen = true;
      renderNavbar();
      const inp = $("mobile-search-input");
      inp?.focus();
    });
    $("nav-new")?.addEventListener("click", () => openNewSessionModal(false));
    $("nav-mob-menu")?.addEventListener("click", openMobileListMenu);
    renderMobileFilterBar();
    return;
  }

  renderMobileFilterBar();

  const topOnly = S.stateFilter === "All" || S.stateFilter === "Live";
  const archivedOnly = S.stateFilter === "Archived";
  let total = 0, liveN = 0, needN = 0, totalCost = 0;
  for (const s of snap.sessions || []) {
    if (isNonAgentPane(s)) continue;
    const archived = sessionArchived(s);
    const live = s.state === "live";
    if (!archived && live && (s.waiting === "input" || s.waiting === "auth" || s.waiting === "done")) needN++;
    if (archived !== archivedOnly) continue;
    if (topOnly && pickerChild(s)) continue;
    if (S.stateFilter === "Subagents" && !pickerChild(s)) continue;
    total++;
    if (live) liveN++;
    if (s.has_cost) totalCost += s.cost;
  }
  let visSessions = 0, visPanes = 0;
  for (const row of S.rows) {
    if (row.kind !== "session") continue;
    if (isNonAgentPane(row.s)) visPanes++;
    else visSessions++;
  }
  const settingsIcon = settingsIconSVG();
  let modeBadge = "";
  if (S.mode !== "normal" || S.locTyping) modeBadge = `<span class="mode-badge mode-insert" title="Typing in filter or search input (Enter to commit, Esc to exit)">INSERT</span>`;
  else if (S.visual || S.locVisualAnchor) modeBadge = `<span class="mode-badge mode-visual" title="Visual range selection active (v to mark range, Esc to clear)">VISUAL</span>`;

  const hostList = availableHosts();
  if (S.hostFilter && !hostList.includes(S.hostFilter)) S.hostFilter = "";
  const hostFilterPill = (hostList.length > 1 || S.hostFilter)
    ? pickerChoice("nav-host-flt", "Host", ["", ...hostList], S.hostFilter, "", `Filter by host (${keyFor("machines", "m")})`)
    : "";

  let muxControlPill = "";
  if (activeMuxes.length > 1 || S.muxFilter) {
    muxControlPill = pickerChoice("nav-mux-flt", "Client", ["", ...activeMuxes], S.muxFilter, "",
      `Filter by Client type (${keyFor("mux_filter", "X")}) · Active: ${activeMuxes.map(muxLabel).join(", ")}`, m => muxLabel(m) || "All");
  } else if (primaryMux) {
    muxControlPill = `<span class="nav-pill muted mono" title="Active Client: ${esc(muxLabel(primaryMux))}"><span class="c-dim">Client</span> <b>${esc(muxLabel(primaryMux))}</b></span>`;
  }

  // Global Scope Bar (narrows both Locations & Sessions): Host, Mux, attention, and selection state.
  const parts = [
    `<span class="brand-mark" title="AgentSwitch — Agent Session and Location switcher"><span class="ax-tile">AgentSwitch</span><span class="brand-ver">${esc(axVersion())}</span></span>`,
    `<span class="bar-sep"></span>`,
    modeBadge,
    hostFilterPill,
    muxControlPill,
  ];
  if (needN > 0) {
    parts.push(`<span class="nav-pill alert" id="nav-need" title="${needN} session${needN === 1 ? "" : "s"} waiting for your input — click to filter">⚑ ${needN} need${needN === 1 ? "s" : ""} you</span>`);
  }
  if (S.visual) {
    parts.push(`<span class="nav-pill active-filter" title="Visual range active — press v to mark, Esc to clear">${selectedSessionKeys().length} in range</span>`);
  }
  if (S.marks.size > 0) {
    parts.push(`<span class="nav-pill" style="color:var(--magenta);border-color:color-mix(in srgb,var(--magenta) 40%,transparent)" title="${S.marks.size} marked session${S.marks.size === 1 ? "" : "s"} for batch actions (Esc to clear)">${S.marks.size} marked</span>`);
  }
  const navLeft = $("nav-left");
  const navLeftHTML = parts.filter(Boolean).join("");
  if (navLeft && navLeft._lastHTML !== navLeftHTML) {
    updatePickerControls(navLeft, navLeftHTML);
    $("nav-host-flt")?.addEventListener("change", (e) => setHostFilter(e.target.value));
    $("nav-mux-flt")?.addEventListener("change", (e) => setMuxFilter(e.target.value));
    $("nav-need")?.addEventListener("click", () => { S.stateFilter = "Needs you"; recomputeAndRender(); });
  }

  const denom = Math.max(total, visSessions);
  const countStr = visSessions !== denom ? `${visSessions}/${denom} sessions` : `${visSessions} sessions`;
  const liveStr = liveN > 0 ? ` · ${liveN} live` : "";
  const paneStr = visPanes > 0 ? ` · ${visPanes} pane${visPanes === 1 ? "" : "s"}` : "";
  const costPart = totalCost > 0 && S.columns.includes("cost") ? ` · ${costShort(totalCost)}` : "";
  const connWarn = S.conn !== "live"
    ? `<button type="button" id="nav-reconnect" class="nav-pill${S.conn === "offline" ? "" : " ax-busy"}" title="Retry live updates">${S.conn === "offline" ? "Offline · Retry" : esc(S.conn) + "…"}</button>`
    : "";
  const right = [
    `<span class="nav-pill muted mono" title="${visSessions} visible of ${total} ${archivedOnly ? "archived" : "non-archived"} sessions (${liveN} live${visPanes ? `, ${visPanes} non-agent panes` : ""})">${esc(countStr + liveStr + paneStr + costPart)}</span>`,
    S.readOnly ? `<span class="nav-pill" style="color:var(--yellow);cursor:default" title="Read-only server mode (mutations disabled)">Read-only</span>` : "",
    connWarn,
    `<span class="bar-sep"></span>`,
    !S.readOnly ? `<button type="button" class="term-btn sm nav-new-btn" id="nav-new" title="New Session (c)"><svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round"><path d="M8 3v10M3 8h10"/></svg>New</button>` : "",
    S.snap?.backups_available ? `<button type="button" class="nav-pill icon-btn" id="nav-backups" title="Session Backups (W)" aria-label="Session Backups"><svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M4 6h16v4H4z"/><path d="M6 10v9a1 1 0 0 0 1 1h10a1 1 0 0 0 1-1v-9"/><path d="M10 14h4"/></svg></button>` : "",
    `<button type="button" class="nav-pill icon-btn" id="nav-settings" title="Settings" aria-label="Settings">${settingsIcon}</button>`,
  ];
  const navRight = $("nav-right");
  const navRightHTML = right.filter(Boolean).join("");
  if (navRight && navRight._lastHTML !== navRightHTML) {
    navRight._lastHTML = navRightHTML;
    navRight.innerHTML = navRightHTML;
    $("nav-new")?.addEventListener("click", () => openNewSessionModal(false));
    $("nav-backups")?.addEventListener("click", openBackupModal);
    $("nav-settings")?.addEventListener("click", openSettingsModal);
    $("nav-reconnect")?.addEventListener("click", connectSSE);
  }
  renderSessionsToolbar();
}

export function renderSessionsToolbar() {
  const bar = $("sessions-toolbar");
  if (!bar) return;
  if (isMobile()) {
    if (bar._lastHTML !== "") {
      bar._lastHTML = "";
      bar.innerHTML = "";
    }
    return;
  }
  const dims = availableGroupDims();
  S.groupBy = canonicalGroupBy(S.groupBy);
  if (S.groupBy !== "none" && !dims.includes(S.groupBy)) {
    if (S.groupBy.startsWith("tag:") && S.groupBy.length > 4) dims.push(S.groupBy);
    else S.groupBy = "none";
  }

  const hasNonAgent = (S.snap?.sessions || []).some(isNonAgentPane);
  const panesKey = keyFor("toggle_panes", "p");
  const panesBtn = (hasNonAgent || S.hideNonAgentPanes || S.snap?.mux_active)
    ? `<button type="button" class="nav-pill pane-toggle-btn${S.hideNonAgentPanes ? " is-off" : ""}" id="nav-panes-toggle" aria-pressed="${!S.hideNonAgentPanes}" title="${S.hideNonAgentPanes ? "Show" : "Hide"} live non-agent panes${panesKey ? ` (${esc(panesKey)})` : ""}"><span class="c-dim">Panes</span> <b>${S.hideNonAgentPanes ? "Off" : "On"}</b></button>`
    : "";
  const { nextState: nextSubState, word: workerWord } = hiddenWorkersInfo();
  const hiddenWorkersBtn = S.hiddenWorkerCount > 0
    ? `<button type="button" class="nav-pill muted" id="nav-hidden-workers" title="Show ${S.hiddenWorkerCount} filtered-out ${workerWord} (${esc(nextSubState)})">+${S.hiddenWorkerCount} ${workerWord} hidden</button>`
    : "";
  const left = [
    pickerChoice("nav-state", "State", STATE_CYCLE, S.stateFilter, initialStateFilter(S.snap), "Filter Sessions by state (t)", scopeLabel),
    hiddenWorkersBtn,
    pickerChoice("nav-group", "Group", dims, S.groupBy, "none", "Group Sessions by (b)", groupLabel),
    panesBtn,
  ].filter(Boolean);
  if (S.committedMode === "filter" && S.query) {
    left.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active Session filter — click or press Esc to clear">filter: ${esc(S.query)} ×</span>`);
  } else if (S.committedMode === "filter_col" && S.query) {
    left.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active column filter on ${esc(colLabel(S.filterColKey))} — click or press Esc to clear">${esc(colLabel(S.filterColKey))}: ${esc(S.query)} ×</span>`);
  } else if (S.committedMode === "search" && S.query) {
    left.push(`<span class="nav-pill active-filter" id="nav-clear-flt" title="Active transcript search — click or press Esc to clear">search: ${esc(S.query)} ×</span>`);
  }
  const curLoc = selectedLocRow();
  const right = [];
  const restItems = !S.readOnly && Array.isArray(S.restorePlan?.restorable) ? S.restorePlan.restorable : [];
  const restoreN = restItems.length;
  if (restoreN > 0) {
    const subN = restItems.filter((e) => e.subagent).length;
    const regN = restoreN - subN;
    const rKey = (S.actionToKeys?.restore && S.actionToKeys.restore[0]) || "r";
    const label = restoreCountLabel(restItems, { bold: true, deadWord: false, dimSub: true });
    const tip = regN > 0 && subN > 0
      ? `Restore dead sessions (${regN} regular, ${subN} subagents — press ${rKey})`
      : `Restore ${restoreN} dead ${regN === 0 ? "subagents" : (restoreN === 1 ? "session" : "sessions")} (press ${rKey})`;
    right.push(`<span class="nav-pill restore-pill" id="toolbar-restore-btn" title="${esc(tip)}">↺ Restore ${label}? <span class="c-dim">(${esc(rKey)})</span></span>`);
  }
  if (curLoc && !["all", "live", "empty"].includes(curLoc.kind)) {
    right.push(`<span class="nav-pill muted" id="toolbar-loc-clr" title="Filtered by Location ${esc(curLoc.path)} — click to show All Locations"><span class="c-dim">in</span> <b>${esc(curLoc.path)}</b> <span class="c-dim">×</span></span>`);
  }
  const barHTML = `<div class="toolbar-left">${left.join("")}</div><div class="toolbar-right">${right.join("")}</div>`;
  if (bar._lastHTML !== barHTML) {
    updatePickerControls(bar, barHTML);
    $("nav-state")?.addEventListener("change", (e) => { S.stateFilter = e.target.value; recomputeAndRender(); });
    $("nav-hidden-workers")?.addEventListener("click", () => { S.stateFilter = nextSubState; recomputeAndRender(); });
    $("nav-group")?.addEventListener("change", (e) => setGroup(e.target.value));
    $("nav-panes-toggle")?.addEventListener("click", () => toggleNonAgentPanes());
    $("nav-clear-flt")?.addEventListener("click", () => clearFilter());
    $("toolbar-restore-btn")?.addEventListener("click", () => openRestoreModal());
    $("toolbar-loc-clr")?.addEventListener("click", () => {
      S.locSelectedKey = "__all__";
      recomputeAndRender();
    });
  }
}


export function syncSpinGlyphs(root) {
  if (!root) return;
  const glyph = SPINNER[S.frame % SPINNER.length];
  const nodes = root.querySelectorAll(".spin-glyph");
  for (let i = 0; i < nodes.length; i++) nodes[i].textContent = glyph;
}

export function renderColumnsHeader() {
  const selCol = S.focus === "sessions" ? S.selCol : -1;
  const arrow = S.sortDesc ? "▾" : "▴";
  let html = `<span class="col-gutter-h" title="Session selection"></span>`;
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
      <span class="col-h-sep" data-resize-col="${i}" title="Drag to resize ${esc(lab || key)} column · double-click to auto-fit ([ / ])"></span>
    </span>`;
  });
  const hdr = $("col-header");
  if (hdr._lastHTML !== html) {
    hdr._lastHTML = html;
    hdr.innerHTML = html;
  }
}

// Render harness failures as plain text, not assistant Markdown or a
// transient send error. They belong to the saved history in both views.
export function turnErrorHTML(text, q, stamp, key = "") {
  return `<div class="pv-turn turn-error"${key ? ` data-turn-key="${esc(key)}"` : ""}>
    <div class="pv-turn-head"><span class="pv-role c-red">Request failed</span>${stamp ? `<span class="pv-stamp">${esc(stamp)}</span>` : ""}</div>
    <div class="pv-turn-body">${applyHighlight(text, q)}</div>
  </div>`;
}

// Cards and tabs have no columns. Use the same unread / working signal as
// the desktop indicator column, never a separate dot for a live Session.
export function sessionIndicatorHTML(s) {
  const signal = cellHTML("spin", s);
  if (!signal) return "";
  const label = esc(cellTooltip("spin", s));
  return `<span class="session-indicator" role="img" aria-label="${label}" title="${label}">${signal}</span>`;
}

// Capture the current visual position (including an interrupted glide), not
// an old row index. Skip geometry reads entirely on ordinary status updates.
function prepareRowGlide(list, entries) {
  const map = list._keyedMap;
  if (!map?.size || S.target || S.pointerDown || document.hidden ||
      !entries.some((e, i) => map.has(e.key) && map.get(e.key) !== list.children[i]) ||
      window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;
  // The list itself spans the entire inventory, not just the visible rows.
  const bounds = $("table-scroll").getBoundingClientRect();
  if (!bounds.height) return;
  const positions = new Map();
  for (const [key, el] of map) {
    if (el.scrollLeft > 0 && el.classList.contains("sess-card")) return;
    positions.set(key, el.getBoundingClientRect().top);
  }
  for (const el of map.values()) el._glide?.cancel();
  return () => {
    const moves = [];
    for (const [key, el] of map) {
      const before = positions.get(key);
      if (before == null || !el.animate) continue;
      const { top, bottom } = el.getBoundingClientRect();
      if (bottom <= bounds.top || top >= bounds.bottom || Math.abs(before - top) < 1) continue;
      moves.push([el, Math.max(-bounds.height, Math.min(bounds.height, before - top))]);
    }
    for (const [el, dy] of moves) {
      el._glide = el.animate([{ transform: `translateY(${dy}px)` }, { transform: "translateY(0)" }],
        { duration: 230, easing: "cubic-bezier(.2,.76,.26,1)" });
    }
  };
}

export function renderSessions() {
  const mob = isMobile();
  if (!mob) renderColumnsHeader();
  const list = $("sessions-list");
  const searching = (S.mode === "search" || S.committedMode === "search") && S.query.trim();
  const waitingForList = !S.snap || (S.stateFilter === "Archived" && S.archiveRequested && !S.archiveLoaded);
  if (waitingForList || (searching && (S.searchPending || S.searchError))) {
    const error = waitingForList ? S.snapshotError : S.searchError;
    const pending = waitingForList ? "Loading sessions…" : "Searching messages…";
    const markup = `<div class="empty-state" role="status"><div${error ? "" : ' class="ax-busy"'}>${esc(error || pending)}</div>${error ? '<button type="button" id="list-retry" class="term-btn">Retry</button>' : ""}</div>`;
    if (list._lastHTML !== markup) {
      list._keyedMap = null;
      list._lastHTML = markup;
      list.innerHTML = markup;
      $("list-retry")?.addEventListener("click", () => {
        if (!waitingForList) return runTranscriptSearch(S.query);
        S.snapshotError = "";
        renderSessions();
        if (!S.bootId) boot();
        else refreshSnapshot();
      });
    }
    return;
  }
  if (!S.rows.length) {
    const hasActiveFilter = !!(S.query || S.committedMode || S.stateFilter !== "All" || S.muxFilter);
    const { nextState: nextSubState, word: workerWord } = hiddenWorkersInfo();
    const emptyHTML = `<div class="empty-state">
      <div role="status">${searching ? "No matching messages" : hasActiveFilter ? "No matching sessions" : "No sessions"}</div>
      <div style="display:flex;align-items:center;gap:8px">
        ${S.hiddenWorkerCount > 0 ? `<button type="button" class="term-btn sm" id="empty-show-subagents" data-show-subagents="${nextSubState}">Show ${S.hiddenWorkerCount} hidden ${workerWord}</button>` : ""}
        ${hasActiveFilter ? `<button type="button" class="term-btn sm" id="empty-reset" title="Reset active filters (Ctrl-r)">Clear filters</button>` : ""}
        ${!S.readOnly ? `<button type="button" class="term-btn sm primary" id="empty-new" title="Launch new Session (${esc(keyFor("new", "c"))})">New Session${mob ? "" : ` (${esc(keyFor("new", "c"))})`}</button>` : ""}
      </div>
    </div>`;
    if (list._lastHTML !== emptyHTML || list._keyedMap) {
      list._keyedMap = null;
      list._lastHTML = emptyHTML;
      list.innerHTML = emptyHTML;
      $("empty-show-subagents")?.addEventListener("click", e => { S.stateFilter = e.currentTarget.dataset.showSubagents; recomputeAndRender(); });
      $("empty-reset")?.addEventListener("click", resetView);
      $("empty-new")?.addEventListener("click", () => openNewSessionModal(false));
    }
    return;
  }

  list._lastHTML = null;
  const usedKeys = new Set();
  const uniqueEntryKey = (k, i) => {
    const out = usedKeys.has(k) ? `${k}#${i}` : k;
    usedKeys.add(out);
    return out;
  };
  const entries = S.rows.map((r, i) => {
    const rk = rowKey(r);
    const isCur = i === S.cursor;
    if (r.kind === "group") {
      const cls = isCur ? (S.focus === "sessions" ? "selected-focus" : "selected-blur") : "";
      const arr = r.collapsed ? "▸" : "▾";
      const panesN = r.panes || 0;
      const agentN = r.count - panesN;
      const countBits = [];
      if (agentN > 0 || panesN === 0) countBits.push(`${agentN} session${agentN === 1 ? "" : "s"}`);
      if (panesN > 0) countBits.push(`${panesN} pane${panesN === 1 ? "" : "s"}`);
      const countSummary = countBits.join(" · ");
      const info = [countSummary];
      const ph = [];
      if (r.working) ph.push(`<span class="c-green">${r.working} working</span>`);
      if (r.waiting) ph.push(`<span class="c-red">${r.waiting} waiting</span>`);
      if (ph.length) info.push(ph.join(" · "));
      else if (r.live) info.push(`${r.live} live`);
      if (r.cost > 0 && S.columns.includes("cost")) info.push(costShort(r.cost));
      if (r.latest) info.push(ageOf(new Date(r.latest).toISOString()));
      const html = `<div class="group-row ${cls}" data-row-key="${esc(rk)}" title="${r.collapsed ? "Expand" : "Collapse"} group ${esc(r.label)} (${countSummary} · Space)">
        <span class="group-row-title"><span class="group-arrow">${arr}</span>${esc(r.label)}</span>
        <span class="c-dimmer mono" style="font-size:11px">${mob ? countSummary : info.join(" · ")}</span>
      </div>`;
      return {
        key: uniqueEntryKey(rk, i),
        html,
        sync: (el) => { if (el.dataset.ri !== String(i)) el.dataset.ri = String(i); },
      };
    }

    const s = r.s;
    const key = sessionKey(s);
    const nonAgent = isNonAgentPane(s);
    const marked = !nonAgent && (S.marks.has(key) || S.visual?.keys.has(key));
    const selCls = isCur ? (S.focus === "sessions" ? "selected-focus" : "selected-blur") : (marked ? "marked" : "");
    const archived = !nonAgent && sessionArchived(s);
    const extraCls = (archived ? " archived" : "") + (r.historyDim ? " history-dim" : "") + (nonAgent ? " non-agent-pane" : "");

    const mark = marked ? `<span class="c-mag-b" title="Marked for batch action">+</span>` : "";
    const indicator = !nonAgent && (mob || !S.columns.includes("spin")) ? sessionIndicatorHTML(s) : "";

    if (mob) {
      const ts = s.last || s.created;
      const age = ageOf(ts) || "";
      const hostName = sessionHost(s);
      const model = nonAgent || s.harness === "shell" ? "" : sessionModelLabel(s);
      const yoloPend = nonAgent ? "" : yoloPendingMode(s);
      const yoloMark = nonAgent ? "" : (yoloPend
        ? `<span class="c-yolo-inline is-pending" title="${yoloPendingLabel(yoloPend)}">${yoloIconSVG("yolo-svg yolo-svg-inline")}</span>`
        : (s.yolo ? `<span class="c-yolo-inline" title="YOLO mode enabled">${yoloIconSVG("yolo-svg yolo-svg-inline")}</span>` : ""));
      const actBtn = S.mobSelectMode
        ? (nonAgent ? "" : `<span class="mob-sel-check${marked ? " is-on" : ""}" aria-hidden="true">${marked ? "✓" : ""}</span>`)
        : `<button type="button" class="mob-card-more" data-mob-act="" title="${nonAgent ? "Pane actions" : "Session actions"}" aria-label="${nonAgent ? "Pane actions" : "Session actions"}">⋯</button>`;
      let stateTag = "";
      if (!nonAgent && s.state === "live") {
        if (s.waiting === "input") stateTag = `<span class="mob-state-pill is-warn">Needs input</span>`;
        else if (s.waiting === "auth") stateTag = `<span class="mob-state-pill is-warn">Sign in</span>`;
        else if (s.waiting === "done") stateTag = `<span class="mob-state-pill">Review</span>`;
        else if (s.waiting === "children") stateTag = `<span class="mob-state-pill">Waiting</span>`;
      }
      const metaBits = [];
      if (nonAgent) {
        metaBits.push(`<span class="mob-card-h h-pane">${esc(s.cmd || "pane")}</span>`);
        if (s.mux) metaBits.push(`<span>${esc(muxLabel(s.mux))}</span>`);
        if (s.location_path) metaBits.push(`<span>${esc(rexLabel(s.location_path))}</span>`);
      } else if (s.harness) {
        metaBits.push(`<span class="mob-card-h ${harnessClass(s.harness)}">${esc(s.harness)}</span>`);
        if (s.mux === "rex") {
          metaBits.push("<span>Rex</span>");
          if (s.location_path) metaBits.push(`<span>${esc(rexLabel(s.location_path))}</span>`);
        }
      }
      if (hostName) metaBits.push(`<span>${esc(hostName)}</span>`);
      const saving = S.archiveEdits.get(key)?.saving;
      const swipe = nonAgent || S.readOnly || S.mobSelectMode ? "" : `<div class="sess-swipe" data-swipe-key="${esc(key)}">
        <button type="button" data-swipe="rename" aria-label="Rename Session">${actionIcon("rename")}Rename</button>
        <button type="button" data-swipe="copy-id" aria-label="Copy Session ID">${actionIcon("copy-id")}Copy ID</button>
        ${allows(s, "permissions") ? `<button type="button" data-swipe="yolo" data-run="${esc(s.managed_run_id || "")}" data-mode="${s.yolo ? "off" : "on"}" aria-label="${s.yolo ? "Disable" : "Enable"} YOLO"${yoloPend ? ' disabled aria-busy="true"' : ""}>${actionIcon("yolo")}${yoloPend ? "Saving…" : s.yolo ? "YOLO off" : "YOLO on"}</button>` : ""}
        <button type="button" class="sess-swipe-archive" data-swipe="archive" data-archive-key="${esc(key)}" data-archive-value="${!archived}"${saving ? ' disabled aria-busy="true"' : ""}>${actionIcon("archive")}${saving ? "Saving…" : archived ? "Unarchive" : "Archive"}</button>
      </div>`;
      const html = `<div class="sess-card ${selCls}${extraCls}" data-row-key="${esc(rk)}">
        <div class="sess-card-face">
        <button type="button" class="sess-card-body" data-session-open="${esc(key)}"${S.mobSelectMode ? ` aria-pressed="${marked}"` : ""}>
          <span class="sess-card-top">
            ${mark}
            <span class="sess-card-title">${esc(displayName(s))}</span>
            ${yoloMark}
            ${stateTag}
            ${indicator}
          </span>
          <span class="sess-card-sub">${metaBits.join(`<span class="mob-sub-sep" aria-hidden="true">·</span>`)}${age ? `<span class="mob-card-age">${esc(age)}</span>` : ""}</span>
          ${model ? `<span class="mob-card-model">${esc(model)}</span>` : ""}
        </button>
        ${actBtn}
        </div>
        ${swipe}
      </div>`;
      return {
        key: uniqueEntryKey(`m:${rk}`, i),
        html,
        sync: (el) => {
          const si = String(i);
          if (el.dataset.ri !== si) el.dataset.ri = si;
          const mb = el.querySelector("[data-mob-act]");
          if (mb && mb.dataset.mobAct !== si) mb.dataset.mobAct = si;
        },
      };
    }

    const cells = S.columns.map((ck) => {
      const w = colWidth(ck);
      const wPx = colWidthPx(ck);
      const cls = [
        "sess-cell",
        TABULAR_COLS.has(ck) ? "mono-cell" : "",
        ck === "name" ? "name-cell" : "",
        ck === "yolo" ? "yolo-cell" : "",
        ck === "spin" ? "center" : "",
      ].filter(Boolean).join(" ");
      const tip = cellTooltip(ck, s);
      return `<span class="${cls}" style="width:${wPx}px;flex:0 0 ${wPx}px"${tip ? ` title="${esc(tip)}"` : ""}><span class="cell-clip">${cellHTML(ck, s, w)}</span></span>`;
    }).join("");

    const html = `<div class="sess-row ${selCls}${extraCls}" data-row-key="${esc(rk)}">
      <span class="sess-gutter">${mark}${indicator}</span>${cells}
    </div>`;
    return {
      key: uniqueEntryKey(rk, i),
      html,
      sync: (el) => { if (el.dataset.ri !== String(i)) el.dataset.ri = String(i); },
    };
  });

  const glide = prepareRowGlide(list, entries);
  if (patchKeyedList(list, entries)) syncSpinGlyphs(list);
  glide?.();

  const curRow = S.rows[S.cursor];
  const curRowKey = curRow ? rowKey(curRow) : "";
  if (!S.target && (S.forceScrollCursor || (!mob && curRowKey !== S.lastScrolledRowKey))) {
    S.forceScrollCursor = false;
    S.lastScrolledCursor = S.cursor;
    S.lastScrolledRowKey = curRowKey;
    const curEl = list.children[S.cursor] || list.querySelector(`[data-ri="${S.cursor}"]`);
    if (curEl) scrollSessionRowIntoView(curEl);
  }
}

export function renderPromptAndHints() {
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
  } else if (S.locTyping) {
    add(left, "enter", "keep filter", () => {
      S.locTyping = false;
      $("loc-filter-input")?.blur();
      recomputeAndRender();
    });
    add(left, "esc", "clear", () => {
      S.locTyping = false;
      S.locQuery = "";
      $("loc-filter-input")?.blur();
      recomputeAndRender();
    });
    add(left, "↑/↓", "Locations", () => selectLocByIndex(locIndex() + 1));
  } else if (S.focus === "locations") {
    const locSel = locSelection();
    if (locSel.length > 0) {
      add(left, "x", `forget ${locSel.length}`, confirmLocationCloseOrForget);
      add(left, "esc", "clear selection", clearSelection);
      add(left, keyFor("visual", "v"), S.locVisualAnchor ? "mark range" : "select", toggleVisual);
      add(left, keyFor("mark", "V"), "mark", toggleMarkAndAdvance);
      add(left, "j/k", "↓/↑", () => selectLocByIndex(locIndex() + 1));
      add(right, keyFor("help", "?"), "help", openHelpModal);
    } else {
      const r = selectedLocRow();
      const canAct = !S.readOnly && canActOnLocation(r.loc);
      const ctrl = locationControls(r.loc);
      if (r.kind === "group") {
        add(left, "enter", r.collapsed ? "expand" : "collapse", () => toggleLocGroupFold(r.groupKey));
      } else if (r.kind === "target" && r.live && r.shellOnly && canAct) {
        add(left, "enter", "focus", activateLocationEnter);
      } else {
        add(left, "enter", "show Sessions", activateLocationEnter);
      }
      if (canAct && (r.kind === "all" || r.kind === "live" || ((r.kind === "parent" || r.kind === "target") && r.live))) {
        const createLbl = (r.kind === "all" || r.kind === "live")
          ? `new ${ctrl.parent}`
          : `new ${ctrl.child} in ${r.kind === "parent" ? r.label : rexLabel(r.loc.session || r.loc.session_id)}`;
        add(left, "t", createLbl, openCreateLocationModal);
      }
      if (!S.readOnly && unusedClosedLocations().length > 0) {
        add(left, "x", "forget unused", confirmLocationCloseOrForget);
      }
      if (!S.readOnly) add(left, keyFor("new", "c"), "new Session", () => openNewSessionModal(false));
      if (!S.locQuery.trim() && ((r.kind === "parent" && r.childCount > 0) || r.kind === "target")) {
        add(left, keyFor("fold", "space"), r.kind === "parent" && r.collapsed ? "expand" : "collapse", toggleFold);
      }
      if (((S.snap && S.snap.active_muxes) || []).length > 1 || S.muxFilter) {
        add(left, keyFor("mux_filter", "X"), `Client:${S.muxFilter || "all"}`, cycleMuxFilter);
      }
      const locGrpDims = availableLocGroups();
      if (locGrpDims.length > 1) {
        const activeLocGrp = locGrpDims.includes(S.locGroupBy) ? S.locGroupBy : "none";
        add(left, keyFor("group_by", "b"), `group:${locGroupLabel(activeLocGrp).toLowerCase()}`, cycleLocGroup);
      }
      add(left, [keyFor("search", "/"), keyFor("filter", "i")].filter(Boolean).join("/"), "filter Locations", startLocationFilter);
      const hasFoldable = (S.allLocRows || []).some((row) => row.kind === "parent" && row.childCount > 0);
      if (hasFoldable && !S.locQuery.trim()) {
        const ck = keyFor("collapse_all", "-");
        const ek = keyFor("expand_all", "=");
        if (ck || ek) add(left, [ck, ek].filter(Boolean).join("/"), "fold all", () => setAllLocParentsCollapsed(true));
      }
      if (r.kind === "parent" || r.kind === "target") {
        add(left, keyFor("visual", "v"), "select", toggleVisual);
        add(left, keyFor("mark", "V"), "mark", toggleMarkAndAdvance);
      }
      if (canAct && (r.kind === "parent" || r.kind === "target")) {
        add(left, "x", r.closed ? "forget" : "close", confirmLocationCloseOrForget);
        if (!r.closed) add(left, "R", "rename", openRenameLocationModal);
        if (r.kind === "target" && !r.closed && canMoveLocation(r.loc, ctrl)) {
          add(left, "M", ctrl.reorder ? "reorder" : "move", () => openMoveOrSwapLocationModal("move"));
          if (ctrl.swap) add(left, "S", "swap", () => openMoveOrSwapLocationModal("swap"));
        }
      }
      add(left, keyFor("toggle_closed", "o"), S.locHideClosed ? "show closed" : "hide closed", toggleClosedHistory);
      add(left, "g/G", "all/end", () => { S.locQuery = ""; selectLocByIndex(0); });
      const nw = keyFor("col_narrow", "["), ww = keyFor("col_widen", "]");
      if (nw || ww) add(left, [nw, ww].filter(Boolean).join("/"), "width", () => adjustSelectedColWidth(3));
      add(left, keyFor("col_expand", "z"), "fit", fitSidebarWidth);
      add(left, "s", "sort", () => { S.locDesc = !S.locDesc; saveSidebarPrefs(); recomputeAndRender(); });
      add(left, keyFor("locations", "B"), "hide", toggleLocations);
      add(right, keyFor("help", "?"), "help", openHelpModal);
    }
  } else if (S.focus === "preview") {
    add(left, "j/k", "scroll", () => scrollPreview(24));
    add(left, "d/u", "half page", () => scrollPreview(Math.max(120, $("preview-scroll").clientHeight / 2)));
    add(left, "g/G", "top/bottom", () => { $("preview-scroll").scrollTop = 0; });
    const cur = currentSession();
    if (cur && cur.state === "live" && allows(cur, "send")) add(left, ":", "send", openSendBar);
    add(left, "esc", "Sessions", () => { S.focus = "sessions"; render(); });
    add(right, keyFor("help", "?"), "help", openHelpModal);
  } else {
    const dk = keyFor("down", "j"), uk = keyFor("up", "k");
    if (dk || uk) add(left, [dk, uk].filter(Boolean).join("/"), "↓/↑", () => moveSessionCursor(S.cursor + 1));
    const pk = keyFor("col_prev", "h"), nk = keyFor("col_next", "l");
    if (pk || nk) add(left, [pk, nk].filter(Boolean).join("/"), "←/→", () => selectColDelta(1));
    add(left, keyFor("visual", "v"), "select", toggleVisual);
    const curRow = currentRow();
    const cur = currentSession();
    const curNonAgent = isNonAgentPane(cur);
    if (S.visual) {
      add(left, "enter", "mark selection", activateSessionEnter);
    } else if (curRow && curRow.kind === "group") {
      add(left, "enter", curRow.collapsed ? "expand group" : "collapse group", activateSessionEnter);
    } else if (curNonAgent) {
      add(left, "enter", "open pane", activateSessionEnter);
    } else {
      add(left, "enter", "open", activateSessionEnter);
    }
    if (S.visual || S.marks.size > 0) {
      add(left, "esc", "clear selection", clearSelection);
    } else if (S.committedMode) {
      add(left, "esc", "clear filter", clearFilter);
    }
    add(left, keyFor("filter", "i"), "filter", () => startPrompt("filter"));
    add(left, keyFor("search", "/"), "search", () => startPrompt("search"));
    if (!S.readOnly) {
      add(left, keyFor("new", "c"), "new session", () => openNewSessionModal(false));
      if (allows(cur, "move")) add(left, keyFor("move", "M"), managedSession(cur) ? "prefer location" : "move to location", openMoveSessionModal);
    }
    add(left, keyFor("group_by", "b"), "group", cycleGroup);
    add(left, keyFor("scope", "t"), "state", cycleState);
    if (availableHosts().length > 1 || S.hostFilter) {
      add(left, keyFor("machines", "m"), `host:${S.hostFilter || "all"}`, cycleHostFilter);
    }
    if (((S.snap && S.snap.active_muxes) || []).length > 1 || S.muxFilter) {
      add(left, keyFor("mux_filter", "X"), `Client:${S.muxFilter || "all"}`, cycleMuxFilter);
    }
    add(left, keyFor("toggle_closed", "o"), S.locHideClosed ? "show closed" : "hide closed", toggleClosedHistory);
    if ((S.snap?.sessions || []).some(isNonAgentPane) || S.hideNonAgentPanes) {
      add(left, keyFor("toggle_panes", "p"), S.hideNonAgentPanes ? "show panes" : "hide panes", toggleNonAgentPanes);
    }
    if (!S.readOnly && !curNonAgent) {
      add(left, keyFor("toggle_archived", "D"), archiveSelectionLabel().toLowerCase(), toggleArchiveSelected);
      if (allows(cur, "permissions")) add(left, keyFor("permissions", "Y"), "yolo", toggleYoloCurrent);
    }
    add(right, keyFor("layout", "|"), "layout", toggleLayout);
    add(right, keyFor("columns", "\\"), "columns", openColumnsModal);
    add(right, keyFor("quit", "q"), "back", returnToLastOrLatestSession);
    add(right, keyFor("help", "?"), "help", openHelpModal);
  }

  renderHintItems($("hints-left"), left, "hi", toggleArchiveSelected);
  renderHintItems($("hints-right"), right, "hi", toggleArchiveSelected);
}

function renderHintItems(el, items, attr, skipDblClickFn = null) {
  if (!el) return;
  el._hintItems = items;
  if (!el._hintBound) {
    el._hintBound = true;
    el.addEventListener("click", (ev) => {
      const node = ev.target.closest(`.hint-item[data-${attr}]`);
      if (!node || !el._hintItems) return;
      const item = el._hintItems[Number(node.dataset[attr])];
      if (skipDblClickFn && item?.fn === skipDblClickFn && ev.detail > 1) return;
      if (item && typeof item.fn === "function") item.fn();
    });
  }
  const html = items.map((it, i) =>
    `<span class="hint-item" data-${attr}="${i}" title="${esc(`Shortcut ${it.key} — ${it.lbl}`)}"><kbd class="kbd">${esc(it.key)}</kbd><span class="hint-lbl">${esc(it.lbl)}</span></span>`
  ).join("");
  if (el._lastHTML !== html) {
    el._lastHTML = html;
    el.innerHTML = html;
  }
}


export function renderPreview() {
  const headHost = $("pv-head-host");
  const sc = $("preview-scroll");
  const s = currentSession();
  const div = $("pane-divider");
  div.className = (S.layout === "side-by-side" ? "v-divider" : "h-divider") + (S.focus === "preview" ? " active" : "");

  if (!s) {
    const emptyHTML = `<div class="empty-state">Select a Session to preview its conversation.</div>`;
    if (sc._emptyHTML !== emptyHTML) {
      headHost._lastHTML = null;
      headHost.replaceChildren();
      sc._emptyHTML = emptyHTML;
      sc.innerHTML = emptyHTML;
    }
    $("send-bar").hidden = true;
    renderFooter();
    return;
  }
  sc._emptyHTML = null;

  let bodyHost = sc.querySelector("#pv-body-host");
  if (!bodyHost) {
    sc.innerHTML = `<div id="pv-body-host" class="pv-body"></div><div id="pv-outbox" class="pv-body" role="status" hidden></div>`;
    bodyHost = sc.querySelector("#pv-body-host");
  }

  const nonAgent = isNonAgentPane(s);
  const q = ((S.mode === "search" || S.committedMode === "search") ? S.query.trim() : "");
  const title = esc(displayName(s));
  const hPill = nonAgent
    ? `<span class="h-badge h-pane" title="Live non-agent process: ${esc(s.cmd || "pane")}">${esc(s.cmd || "pane")}</span>`
    : `<span class="h-badge ${harnessClass(s.harness)}" title="Harness: ${esc(s.harness || "")}">${esc(s.harness)}</span>`;
  const model = !nonAgent && (s.model || s.model_provider) ? sessionModelLabel(s) : "";
  const yoloPend = nonAgent ? "" : yoloPendingMode(s);
  const yoloChip = nonAgent ? "" : (yoloPend
    ? `<span class="pv-yolo-chip is-pending" title="${yoloPendingLabel(yoloPend)}"><span class="c-yolo-inline">${yoloIconSVG("yolo-svg yolo-svg-inline")}</span> YOLO…</span>`
    : (s.yolo ? `<span class="pv-yolo-chip" title="YOLO permission bypass enabled (press Y to toggle)"><span class="c-yolo-inline">${yoloIconSVG("yolo-svg yolo-svg-inline")}</span> YOLO</span>` : ""));
  const tagChips = nonAgent ? "" : (s.labels || []).map((l) => `<span class="pv-tag-chip" title="Tag: ${esc(l)} (press T to edit tags)">${esc(l)}</span>`).join("");

  const lastAge = ageOf(s.last || s.created);
  const lastStr = !lastAge ? "no output yet" : (lastAge === "now" ? "active now" : `last ${lastAge} ago`);
  const metaItems = (nonAgent ? [
    { txt: "non-agent pane", tip: "Live non-agent process pane (not an AgentSwitch Session)" },
    s.mux ? { txt: muxLabel(s.mux), tip: `Client: ${muxLabel(s.mux)}` } : null,
    { txt: sessionHost(s) || "local", tip: "Host" },
    s.location_path ? { txt: rexLabel(s.location_path), tip: `Location: ${s.location_path}` } : null,
    s.dir ? { txt: tildeTail(s.dir, 0), tip: `Working directory: ${s.dir}` } : null,
    lastAge ? { txt: lastStr, tip: `Last output: ${new Date(s.last).toLocaleString()}` } : null,
  ] : [
    model && { txt: model, tip: `Configured model: ${model}` },
    { txt: sessionHost(s) || "local", tip: "Session host" },
    { txt: lastStr, tip: (s.last || s.created) ? `Last activity: ${new Date(s.last || s.created).toLocaleString()}` : "No output yet" },
    { txt: `in ${humanTok(s.in_tok)} / out ${humanTok(s.out_tok)}`, tip: `Tokens: ${(s.in_tok || 0).toLocaleString()} input / ${(s.out_tok || 0).toLocaleString()} output` },
    hasSessionCtx(s) ? { txt: `ctx ${s.ctx_pct || 0}%`, tip: `Context window usage: ${s.ctx_pct || 0}%${s.ctx_tok && s.ctx_window ? ` (${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)})` : ""}` } : null,
    s.has_cost ? { txt: costStr(s), tip: `Estimated session cost: $${s.cost.toFixed(4)}` } : null,
    s.location_path ? { txt: rexLabel(s.location_path), tip: `Location: ${s.location_path}` } : null,
    s.dir ? { txt: tildeTail(s.dir, 0), tip: `Working directory: ${s.dir}` } : null,
    { txt: (s.id || "").slice(0, 12), tip: `Full session ID: ${s.id || ""} (press y to copy)` },
  ]).filter(Boolean).map((m) => `<span title="${esc(m.tip)}">${esc(m.txt)}</span>`).join("");

  const history = localHistory(s);
  const preferred = preferredTarget(s, S.snap?.locations);
  const navigation = `${preferred ? `<button type="button" class="term-btn sm ghost" id="pv-target-btn" title="Show ${esc(preferred.display_path)} in Locations">Go to Location</button>` : ""}
    ${history || (!sessionHost(s) && s.managed && !s.observed_only) ? `<button type="button" class="term-btn sm ghost" id="pv-clients-btn">Clients</button>` : ""}`;
  const quickBtns = nonAgent ? `<div class="pv-head-actions">
    <button type="button" class="term-btn sm primary" id="pv-enter-btn" title="Open live pane view (Enter)">Open Pane</button>
    ${!S.readOnly && canFocusHost(s) ? `<button type="button" class="term-btn sm ghost" id="pv-focus-host-btn" title="Focus pane in the host Client (f)">Focus Host</button>` : ""}
  </div>` : S.readOnly ? `<div class="pv-head-actions">
    ${navigation}
    <button type="button" class="term-btn sm ghost" id="pv-copy-id-btn" title="Copy Session ID (y)">Copy ID</button>
  </div>` : `<div class="pv-head-actions">
    <button type="button" class="term-btn sm primary" id="pv-enter-btn" title="Open Location for this Session (Enter)">Open Session</button>
    ${!s.live_pane ? `<button type="button" class="term-btn sm ghost" id="pv-fork-btn" title="Fork Session to any host, harness, or model (F)">Fork</button>` : ""}
    ${allows(s, "permissions") ? `<button type="button" class="term-btn sm ghost yolo-icon-btn${yoloPend ? " is-pending" : (s.yolo ? " active-yolo" : "")}" id="pv-yolo-btn" title="${yoloPend ? yoloPendingLabel(yoloPend) : (s.yolo ? "YOLO enabled — click or press Y to turn off" : "YOLO off — click or press Y to enable")}" aria-label="Toggle YOLO mode">${yoloIconSVG("yolo-svg yolo-svg-btn")}</button>` : ""}
    <button type="button" class="term-btn sm ghost" id="pv-rename-btn" title="Rename this Session (R)">Rename</button>
    <button type="button" class="term-btn sm ghost" id="pv-tag-btn" title="Edit tags (T)">Tags</button>
    ${canSetProject(s) ? `<button type="button" class="term-btn sm ghost" id="pv-project-btn">Project</button>` : ""}
    ${navigation}
    <button type="button" class="term-btn sm ghost" id="pv-copy-id-btn" title="Copy Session ID (y)">Copy ID</button>
    ${s.state !== "live" && !s.live_pane ? `<button type="button" class="term-btn sm ghost" id="pv-args-btn" title="Resume with extra CLI flags (E)">Args</button>` : ""}
    ${s.state === "live" && allows(s, "kill") ? `<button type="button" class="term-btn sm ghost ghost-danger" id="pv-stop-btn" title="Stop live Session (x)">Stop</button>` : ""}
  </div>`;

  const headHTML = `<div class="pv-head-bar">
    <div class="pv-head-main">
      <div class="pv-title-row"><span class="pv-title" title="${title}">${title}</span>${yoloChip}${tagChips}</div>
      <div class="pv-meta-line">${hPill}${metaItems}</div>
      ${history ? `<div class="pv-meta-line"><span>${esc(clientSummary(history))}</span></div>` : ""}
    </div>
    ${quickBtns}
  </div>`;

  // An unrelated Session update or tap can refresh the picker. Don't parse
  // the whole preview's Markdown and tool traces again on that path.
  const pvActive = s.state === "live" && s.activity === "working";
  const previewing = S.previewKey === sessionKey(s) && S.previewTurns.length > 0;
  const cached = bodyHost._preview;
  let turnsHTML = "";
  if (previewing && cached?.turns === S.previewTurns && cached.key === S.previewKey &&
      cached.q === q && cached.active === pvActive && cached.harness === s.harness) {
    turnsHTML = bodyHost._lastHTML;
  } else if (S.previewLoading && S.previewKey === sessionKey(s) && !S.previewTurns.length) {
    turnsHTML = `<div class="c-dim ax-busy" role="status">Loading conversation…</div>`;
  } else if (S.previewError && S.previewKey === sessionKey(s) && !S.previewTurns.length) {
    turnsHTML = `<div class="c-red" role="alert">${esc(S.previewError)} <button type="button" class="term-btn" data-preview-retry>Retry</button></div>`;
  } else if (previewing) {
    let prevDay = "";
    let pvTraceIdx = 0;
    turnsHTML = S.previewTurns.map((t, ti) => {
      const role = t.Role || t.role || "?";
      const text = t.Text || t.text || "";
      const ts = t.Time || t.time || "";
      const traceItems = Array.isArray(t.trace || t.Trace) ? (t.trace || t.Trace) : null;
      if (role === "trace" && traceItems && traceItems.length) {
        return `<div class="pv-trace-wrap">${renderTraceClusterHTML(traceItems, `pv:${pvTraceIdx++}`, { q, sess: s, allowRunning: pvActive && ti === S.previewTurns.length - 1 })}</div>`;
      }
      let whoLbl = role, whoCls = "c-dim", turnCls = "";
      if (role === "user") { whoLbl = "You"; whoCls = "c-bold"; turnCls = "user"; }
      else if (role === "assistant") { whoLbl = "Agent"; whoCls = "c-bold"; turnCls = "assistant"; }
      else if (role === "screen" && !isNonAgentPane(s) && (s.mux === "rex" || rexHistory(s))) return '<div class="empty-state">No saved conversation is available.</div>';
      else if (role === "screen" && s.harness === "pi" && s.mux !== "tern" && !S.snap?.locations?.some(l => l.key === s.location_key && locationMuxName(l) === "tern")) return '<div class="empty-state">Pi hasn’t linked a saved conversation.</div>';
      else if (role === "screen") { whoLbl = "Terminal snapshot"; whoCls = "c-dim"; turnCls = "pv-screen"; }
      else if (role === "tool" || role === "toolResult") { whoLbl = "Tool"; whoCls = "c-dim"; turnCls = "pv-tool"; }
      const stamped = formatTurnStamp(ts, prevDay);
      const stamp = stamped.stamp;
      prevDay = stamped.day;
      if (role === "error") return turnErrorHTML(text, q, stamp);
      const formatted = (turnCls === "pv-tool" || turnCls === "pv-screen") ? applyHighlight(text, q) : renderMarkdown(text, q, s);
      return `<div class="pv-turn ${turnCls}">
        <div class="pv-turn-head"><span class="pv-role ${whoCls}">${esc(whoLbl)}</span>${stamp ? `<span class="pv-stamp">${esc(stamp)}</span>` : ""}</div>
        <div class="pv-turn-body">${formatted}</div>
      </div>`;
    }).join("");
  } else {
    turnsHTML = `<div class="c-dim">No transcript turns recorded yet.</div>`;
  }

  bodyHost._preview = previewing ? { turns: S.previewTurns, key: S.previewKey, q, active: pvActive, harness: s.harness } : null;
  const bodyChanged = bodyHost._lastHTML !== turnsHTML;
  const headChanged = headHost._lastHTML !== headHTML;
  const sessionSwitched = bodyHost._sessionKey !== sessionKey(s);
  const changed = headChanged || bodyChanged || sessionSwitched;
  const prevTop = changed ? sc.scrollTop : 0;
  const wasAtBottom = changed && prevTop + sc.clientHeight >= sc.scrollHeight - 24;
  bodyHost._sessionKey = sessionKey(s);

  if (headChanged) {
    headHost._lastHTML = headHTML;
    headHost.innerHTML = headHTML;
  }
  if (sessionSwitched) headHost.scrollTop = headHost.scrollLeft = 0;
  renderOutgoing($("pv-outbox"), S.previewKey === sessionKey(s) ? S.previewOutbox : [], true);
  if (bodyChanged) {
    bodyHost._lastHTML = turnsHTML;
    bodyHost.innerHTML = turnsHTML;
    bodyHost.querySelector("[data-preview-retry]")?.addEventListener("click", () => loadPreview(currentSession(), true));
    hydrateMermaid(bodyHost, {
      scrollEl: sc,
      scopeId: `pv:${sessionKey(s)}`,
      isPinnedBottom: () => !q && sc.scrollTop + sc.clientHeight >= sc.scrollHeight - 24,
    });
  }

  if (q) {
    const hits = sc.querySelectorAll("mark.pv-hit");
    if (hits.length) {
      if (S.matchIdx < 0 || S.matchIdx >= hits.length) S.matchIdx = 0;
      hits[S.matchIdx].classList.add("cur");
      if (bodyChanged || sessionSwitched) hits[S.matchIdx].scrollIntoView({ block: "center" });
    }
  } else if (changed) {
    if (sessionSwitched || wasAtBottom) {
      sc.scrollTop = sc.scrollHeight;
    } else {
      sc.scrollTop = prevTop;
    }
  }

  $("send-bar").hidden = !(S.sendOpen === sessionKey(s) && allows(s, "send") && !nonAgent && s.state === "live");
  renderFooter();
}

export function renderFooter() {
  const fl = $("footer-left");
  const fr = $("footer-right");
  let flHTML = "";
  const curSess = currentSession();
  if (curSess) {
    const age = ageOf(curSess.last || curSess.created);
    if (isNonAgentPane(curSess)) {
      const outStr = age ? (age === "now" ? " · last output just now" : ` · last output ${age} ago`) : "";
      flHTML = `<span title="Live non-agent pane">${statusHTML(curSess, "preview")}<span class="c-dim">${esc(outStr)}</span></span>`;
    } else {
      const outStr = !age ? "no output yet" : (age === "now" ? "last output just now" : `last output ${age} ago`);
      flHTML = `<span title="${esc(cellTooltip("status", curSess) || outStr)}">${statusHTML(curSess, "preview")}<span class="c-dim"> · ${esc(outStr)}</span></span>`;
    }
  }
  if (fl && fl._lastHTML !== flHTML) {
    fl._lastHTML = flHTML;
    fl.innerHTML = flHTML;
  }

  const s = currentSession();
  if (!fr) return;
  if (!s || S.readOnly || S.focus === "locations") {
    renderHintItems(fr, [], "fa");
    return;
  }
  const acts = [];
  if (isNonAgentPane(s)) {
    if (canFocusHost(s)) acts.push({ key: "f", lbl: "focus host", fn: () => focusHostSession(s) });
  } else {
    if (s.state === "live") {
      if (allows(s, "send")) acts.push({ key: ":", lbl: "send", fn: openSendBar });
      if (canFocusHost(s)) acts.push({ key: "f", lbl: "focus host", fn: () => focusHostSession(s) });
      const kk = keyFor("kill", "x");
      if (kk && allows(s, "kill")) acts.push({ key: kk, lbl: "stop", fn: confirmKillSelected });
    } else {
      const ok = keyFor("open_target", "O");
      if (ok && !rexHistory(s)) acts.push({ key: ok, lbl: "restore Location", fn: () => restoreTarget(s) });
    }
    const yk = keyFor("permissions", "Y");
    if (yk && allows(s, "permissions")) {
      const yp = yoloPendingMode(s);
      acts.push({ key: yk, lbl: yp ? "yolo:…" : (s.yolo ? "yolo:on" : "yolo:off"), fn: toggleYoloCurrent });
    }
    const rk = keyFor("rename", "R");
    if (rk) acts.push({ key: rk, lbl: "rename", fn: openRenameSessionModal });
    const tk = keyFor("label", "T");
    if (tk) acts.push({ key: tk, lbl: "tag", fn: openTagSessionModal });
  }
  renderHintItems(fr, acts, "fa");
}

export function applyLayoutDOM() {
  const ws = $("workspace");
  ws.className = S.layout === "side-by-side" ? "side-by-side" : "stacked";
  $("sessions-area").style.flex = isMobile()
    ? "1 1 0"
    : (S.layout === "side-by-side"
        ? `0 0 ${S.sideSplit}%`
        : `0 0 ${S.stackedSplit}%`);
  $("pane-divider").className = (S.layout === "side-by-side" ? "v-divider" : "h-divider") + (S.focus === "preview" ? " active" : "");
}

export function render() {
  applyLayoutDOM();
  renderNavbar();
  renderLocations();
  renderSessions();
  if (isMobile()) return;
  renderPromptAndHints();
  renderPreview();
}

export function recomputeAndRender(enterLocation = false) {
  if (S.stateFilter === "Archived" && !S.archiveRequested && S.es) {
    S.archiveRequested = true;
    S.snapshotError = "";
    connectSSE();
  }
  recomputeRows(enterLocation);
  if (enterLocation) {
    const r = selectedLocRow();
    const hasAgentRows = S.rows.some((row) => row.kind === "session" && !isNonAgentPane(row.s));
    S.focus = r.shellOnly && r.live && canActOnLocation(r.loc) && !S.readOnly && !hasAgentRows ? "locations" : "sessions";
  }
  render();
  if (isMobile() || S.target || document.hidden) return;
  const cur = currentSession();
  if (cur && sessionKey(cur) !== S.previewKey) {
    if (!S.previewKey || enterLocation) loadPreview(cur);
    else scheduleLoadPreview(cur, 65);
  } else if (!cur) { S.previewKey = ""; S.previewTurns = []; renderPreview(); }
}


let previewDebounceTimer = null;
let previewAbortCtrl = null;
let previewInFlightKey = "";
let previewRefreshKey = "";

export function abortPreviewRequest(keepKey = "") {
  clearTimeout(previewDebounceTimer);
  previewDebounceTimer = null;
  if (!keepKey) previewRefreshKey = "";
  if (previewAbortCtrl && (!keepKey || previewInFlightKey !== keepKey)) {
    try { previewAbortCtrl.abort(); } catch {}
    previewAbortCtrl = null;
    previewInFlightKey = "";
  }
}

function clearPreviewState() {
  abortPreviewRequest();
  S.previewKey = "";
  S.previewTurns = [];
  S.previewLoading = false;
  S.previewError = "";
  renderPreview();
}

export function scheduleLoadPreview(s, delayMs = 75) {
  if (isMobile() || S.target || document.hidden) return;
  const key = sessionKey(s);
  if (!key) return;
  if (S.previewKey === key && (S.previewTurns.length || previewDebounceTimer || previewInFlightKey === key)) return;
  abortPreviewRequest(key);
  if (S.previewKey !== key) S.previewOutbox = [];
  S.previewKey = key;
  S.previewTurns = [];
  S.sendOpen = false;
  S.previewLoading = true;
  S.previewError = "";
  S.matchIdx = -1;
  renderPreview();
  previewDebounceTimer = setTimeout(() => {
    previewDebounceTimer = null;
    if (S.previewKey === key) loadPreview(s, true, false);
  }, delayMs);
}

export async function loadPreview(s, force = false, silent = false, attempt = 0) {
  if (isMobile() || S.target || document.hidden) return;
  const key = sessionKey(s);
  if (!key) return;
  if (!force && S.previewKey === key && S.previewTurns.length) return;
  clearTimeout(previewDebounceTimer);
  previewDebounceTimer = null;
  const switched = S.previewKey !== key;
  if (!switched && previewInFlightKey === key) {
    if (force && silent) previewRefreshKey = key;
    return;
  }
  previewRefreshKey = "";
  if (switched && previewAbortCtrl) {
    try { previewAbortCtrl.abort(); } catch {}
    previewAbortCtrl = null;
    previewInFlightKey = "";
  }
  const ctrl = typeof AbortController === "function" ? new AbortController() : null;
  const auth = S.authEpoch;
  previewAbortCtrl = ctrl;
  previewInFlightKey = key;
  S.previewKey = key;
  if (switched) {
    S.previewOutbox = [];
    S.previewTurns = [];
    S.sendOpen = false;
  }
  if (!silent || switched) {
    S.previewLoading = true;
    S.previewError = "";
    S.matchIdx = -1;
    renderPreview();
  }
  try {
    const opts = { signal: ctrl?.signal, timeoutMs: 10000 };
    if (switched || !S.previewTurns.length) {
      const first = await ax.turns(s, { limit: 24, tools: false, status: false }, opts);
      if (auth !== S.authEpoch || S.previewKey !== key || previewAbortCtrl !== ctrl) return;
      S.previewTurns = first.turns || [];
      reconcileOutgoing(S.previewOutbox, S.previewTurns, null, s);
      S.previewLoading = false;
      renderPreview();
    }
    const data = await ax.turns(s, { limit: 24, tools: true, status: false }, opts);
    if (previewAbortCtrl !== ctrl) return;
    previewAbortCtrl = null;
    previewInFlightKey = "";
    if (auth !== S.authEpoch || S.previewKey !== key) return;
    const nextTurns = data.turns || [];
    const outboxChanged = reconcileOutgoing(S.previewOutbox, nextTurns, null, s);
    const historyChanged = turnsSignature(nextTurns) !== turnsSignature(S.previewTurns);
    const changed = outboxChanged || switched || S.previewLoading || S.previewError || historyChanged;
    if (historyChanged) S.previewTurns = nextTurns;
    S.previewLoading = false;
    S.previewError = "";
    if (changed) renderPreview();
  } catch (err) {
    if (previewAbortCtrl !== ctrl) return;
    previewAbortCtrl = null;
    previewInFlightKey = "";
    if (auth !== S.authEpoch || (err && err.name === "AbortError")) return;
    if (S.previewKey !== key) return;
    S.previewLoading = false;
    if (S.previewTurns.length > 0) {
      return;
    }
    if (isTransientFetchErr(err) && attempt === 0 && navigator.onLine !== false) {
      S.previewLoading = true;
      renderPreview();
      setTimeout(() => {
        if (auth === S.authEpoch && S.previewKey === key && S.previewLoading && !S.previewTurns.length) loadPreview(s, true, true, 1);
      }, 900);
      return;
    }
    S.previewError = err.message;
    renderPreview();
  } finally {
    if (auth === S.authEpoch && previewRefreshKey === key && S.previewKey === key && !previewInFlightKey) {
      previewRefreshKey = "";
      loadPreview(s, true, true);
    }
  }
}

// --- Navigation & View Actions ---
export function syncRowSelectionInPlace(prevCursor = -1, forceScroll = false) {
  const list = $("sessions-list");
  if (!list || S.visual) return false;
  const kids = list.children;
  if (!kids || kids.length !== S.rows.length) return false;
  const focusCls = S.focus === "sessions" ? "selected-focus" : "selected-blur";
  let prevEl = (prevCursor >= 0 && prevCursor < kids.length) ? kids[prevCursor] : null;
  if (prevEl && Number(prevEl.dataset.ri) !== prevCursor) prevEl = null;
  if (!prevEl) prevEl = list.querySelector(".selected-focus, .selected-blur");
  const curEl = kids[S.cursor];
  if (!curEl || Number(curEl.dataset.ri) !== S.cursor) return false;
  if (prevEl && prevEl !== curEl) {
    prevEl.classList.remove("selected-focus", "selected-blur");
    const pri = Number(prevEl.dataset.ri);
    const pr = S.rows[pri];
    if (pr && pr.kind === "session" && S.marks.has(sessionKey(pr.s))) prevEl.classList.add("marked");
    prevEl._keyedHTML = "";
  }
  curEl.classList.remove("marked", "selected-focus", "selected-blur");
  curEl.classList.add(focusCls);
  curEl._keyedHTML = "";
  list._lastHTML = null;
  const curRow = S.rows[S.cursor];
  const curRowKey = curRow ? rowKey(curRow) : "";
  if (forceScroll || S.forceScrollCursor || S.cursor !== S.lastScrolledCursor || curRowKey !== S.lastScrolledRowKey) {
    S.forceScrollCursor = false;
    S.lastScrolledCursor = S.cursor;
    S.lastScrolledRowKey = curRowKey;
    scrollSessionRowIntoView(curEl);
  }
  const locList = $("locations-list");
  if (locList) {
    const activeLoc = locList.querySelector(".loc-row.selected-focus, .loc-row.selected-blur");
    if (activeLoc) {
      const wantLocCls = S.focus === "locations" ? "selected-focus" : "selected-blur";
      if (!activeLoc.classList.contains(wantLocCls)) {
        activeLoc.classList.remove("selected-focus", "selected-blur");
        activeLoc.classList.add(wantLocCls);
        activeLoc._keyedHTML = "";
        locList._lastHTML = null;
      }
    }
  }
  const hdr = $("col-header");
  if (hdr && hdr.children) {
    const wantIdx = S.focus === "sessions" ? S.selCol : -1;
    const targetCol = wantIdx >= 0 ? hdr.children[wantIdx + 1] : null;
    if ((wantIdx >= 0 && (!targetCol || !targetCol.classList.contains("selected"))) || wantIdx < 0) {
      const curSel = hdr.querySelector(".col-h.selected");
      if (curSel && curSel !== targetCol) curSel.classList.remove("selected");
      if (targetCol) targetCol.classList.add("selected");
      hdr._lastHTML = null;
    }
  }
  return true;
}

export function moveSessionCursor(idx, marksChanged = false, immediatePreview = false) {
  if (!S.rows.length) return;
  const prev = S.cursor;
  S.cursor = Math.max(0, Math.min(S.rows.length - 1, idx));
  S.forceScrollCursor = true;
  const cur = currentSession();
  S.selectedSessionKey = sessionKey(cur);
  if (S.visual && S.cursor !== prev) updateVisualRange();
  if (isMobile()) {
    // Touch selection changes a single checkmark. Keep the card mounted,
    // and don't start a hidden desktop preview or rebuild the whole picker.
    if (!syncRowSelectionInPlace(prev, true)) renderSessions();
    else if (marksChanged) {
      const card = $("sessions-list").children[S.cursor];
      const check = card.querySelector(".mob-sel-check");
      if (check && cur && S.mobSelectMode) {
        const marked = S.marks.has(sessionKey(cur));
        check.classList.toggle("is-on", marked);
        check.textContent = marked ? "✓" : "";
        card.querySelector("[data-session-open]").setAttribute("aria-pressed", String(marked));
      } else renderSessions();
    }
    if (marksChanged) renderMobileFilterBar();
    return;
  }
  const syncPreviewAfterMove = (updateFooter) => {
    if (cur && S.selectedSessionKey !== S.previewKey) {
      if (immediatePreview) loadPreview(cur);
      else scheduleLoadPreview(cur, 75);
    } else if (!cur) {
      clearPreviewState();
    } else if (updateFooter) {
      renderFooter();
    }
  };
  if (!marksChanged && syncRowSelectionInPlace(prev, true)) {
    renderPromptAndHints();
    syncPreviewAfterMove(true);
    return;
  }
  render();
  syncPreviewAfterMove(false);
}

export function pageRowsCount() {
  const sc = $("table-scroll");
  return Math.max(3, Math.floor((sc.clientHeight - 29) / 30 / 2));
}

export function selectColDelta(delta) {
  if (!S.columns.length) return;
  const next = S.selCol + delta;
  if (next < 0 && !S.sidebarHidden) {
    S.focus = "locations";
    render();
    return;
  }
  const clamped = Math.max(0, Math.min(S.columns.length - 1, next));
  if (clamped === S.selCol && S.focus === "sessions") return;
  const prevCol = S.selCol;
  S.selCol = clamped;
  const hdr = $("col-header");
  if (hdr && hdr.children && S.focus === "sessions") {
    const prevEl = hdr.children[prevCol + 1];
    const nextEl = hdr.children[S.selCol + 1];
    if (nextEl && Number(nextEl.dataset.col) === S.selCol) {
      if (prevEl && prevEl.classList.contains("selected")) prevEl.classList.remove("selected");
      else hdr.querySelector(".col-h.selected")?.classList.remove("selected");
      nextEl.classList.add("selected");
      nextEl.scrollIntoView({ block: "nearest", inline: "nearest" });
      hdr._lastHTML = null;
      return;
    }
  }
  render();
  const h = hdr?.children?.[S.selCol + 1] || hdr?.querySelector(`.col-h[data-col="${S.selCol}"]`);
  if (h) h.scrollIntoView({ block: "nearest", inline: "nearest" });
}

export function sortBySelectedCol() {
  const key = S.columns[S.selCol];
  if (key) setSort(key, S.sortColKey === key ? !S.sortDesc : !!COL_BY_KEY[key]?.desc);
}

export function setSort(key, desc) {
  S.sortColKey = key;
  S.sortDesc = desc;
  saveSortPref();
  recomputeAndRender();
}

export function adjustSelectedColWidth(delta) {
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
  S.colWidths[key] = Math.max(key === "spin" ? 1 : 2, Math.min(90, colWidth(key) + delta));
  saveColumnsPrefs(180);
  renderSessions();
}

export function snapColWidth(ci) {
  const key = S.columns[ci];
  if (!key) return;
  if (S.colSnapPrev[key]) {
    S.colWidths[key] = S.colSnapPrev[key];
    delete S.colSnapPrev[key];
  } else {
    S.colSnapPrev[key] = colWidth(key);
    if (key === "spin") {
      S.colWidths[key] = 1;
    } else if (key === "yolo") {
      S.colWidths[key] = 4;
    } else {
      let maxLen = colLabel(key).length + 2;
      for (const r of S.rows) {
        if (r.kind === "session") maxLen = Math.max(maxLen, cellPlainText(key, r.s).length + 1);
      }
      S.colWidths[key] = Math.max(4, Math.min(80, maxLen));
    }
  }
  saveColumnsPrefs();
  renderSessions();
}

export function snapSelectedColWidth() {
  if (S.focus === "locations") { fitSidebarWidth(); return; }
  snapColWidth(S.selCol);
}

export function toggleNonAgentPanes() {
  S.hideNonAgentPanes = !S.hideNonAgentPanes;
  if (S.hideNonAgentPanes) {
    for (const s of (S.snap?.sessions || [])) {
      if (isNonAgentPane(s)) S.marks.delete(sessionKey(s));
    }
    S.visual = null;
  }
  saveNonAgentPref();
  recomputeAndRender();
  flash(S.hideNonAgentPanes ? "Non-agent panes hidden" : "Non-agent panes shown");
}

export function availableGroupDims() {
  const dims = [...GROUP_CYCLE];
  const activeMuxes = (S.snap?.active_muxes || []).filter(Boolean);
  if ((activeMuxes.length > 1 || canonicalGroupBy(S.groupBy) === "mux") && !dims.includes("mux")) {
    const locIdx = dims.indexOf("location");
    dims.splice(locIdx >= 0 ? locIdx + 1 : dims.length, 0, "mux");
  }
  const tagKeys = new Set();
  for (const col of (S.columns || [])) {
    if (typeof col === "string" && col.startsWith("tag:") && col.length > 4) {
      tagKeys.add(col.slice(4));
    }
  }
  for (const s of (S.snap?.sessions || [])) {
    for (const lbl of (s.labels || [])) {
      const eq = lbl.indexOf("=");
      if (eq > 0) tagKeys.add(lbl.slice(0, eq));
    }
  }
  for (const k of [...tagKeys].sort()) dims.push("tag:" + k);
  return dims;
}

export function toggleLayout() {
  S.layout = S.layout === "side-by-side" ? "stacked" : "side-by-side";
  saveLayoutPref();
  render();
}

export function cycleState() {
  const i = STATE_CYCLE.indexOf(S.stateFilter);
  S.stateFilter = STATE_CYCLE[(i + 1) % STATE_CYCLE.length];
  recomputeAndRender();
}

export function cycleGroup() {
  const dims = availableGroupDims();
  const i = dims.indexOf(S.groupBy);
  setGroup(dims[(i + 1) % dims.length]);
}

export function setGroup(group) {
  S.groupBy = canonicalGroupBy(group);
  S.collapsedGroups.clear();
  saveGroupPrefs();
  recomputeAndRender();
}

let cachedHostsSnap = null;
let cachedHostsGen = -1;
let cachedHostsList = null;

export function availableHosts() {
  if (cachedHostsSnap === S.snap && cachedHostsGen === S.snapGen && cachedHostsList) {
    return cachedHostsList;
  }
  const peerStatus = S.snap?.peer_status || {};
  const suppressed = (name) => peerStatus[name] === "self" || peerStatus[name] === "duplicate";
  const hosts = new Set(["local"]);
  for (const s of S.snap?.sessions || []) if (s.host && !suppressed(s.host)) hosts.add(s.host);
  for (const h of S.snap?.hosts || []) {
    const name = typeof h === "string" ? h : h?.name;
    if (name && !suppressed(name)) hosts.add(name);
  }
  cachedHostsSnap = S.snap;
  cachedHostsGen = S.snapGen;
  cachedHostsList = [...hosts];
  return cachedHostsList;
}

export function cycleHostFilter() {
  const hosts = availableHosts();
  if (hosts.length < 2) {
    if (S.hostFilter) {
      S.hostFilter = "";
      recomputeAndRender();
    }
    flash("Only one host available");
    return;
  }
  const order = ["", ...hosts];
  setHostFilter(order[(order.indexOf(S.hostFilter) + 1) % order.length]);
  flash(S.hostFilter ? `Host: ${S.hostFilter}` : "Host: All");
}

function setHostFilter(host) {
  S.hostFilter = host;
  S.marks.clear();
  S.visual = null;
  recomputeAndRender();
}

export function cycleMuxFilter() {
  const activeMuxes = ((S.snap && S.snap.active_muxes) || []).filter(Boolean);
  if (activeMuxes.length < 2) {
    if (S.muxFilter) {
      S.muxFilter = "";
      recomputeAndRender();
    }
    flash(activeMuxes.length === 1 ? `Only one Client active (${muxLabel(activeMuxes[0])})` : "No active Clients");
    return;
  }
  const order = ["", ...activeMuxes];
  setMuxFilter(order[(order.indexOf(S.muxFilter) + 1) % order.length]);
  flash(S.muxFilter ? `Client: ${muxLabel(S.muxFilter)}` : `Client: All (${activeMuxes.map(muxLabel).join(" + ")})`);
}

function setMuxFilter(mux) {
  S.muxFilter = mux;
  S.marks.clear();
  S.visual = null;
  const curLoc = selectedLocRow();
  if (S.muxFilter && (curLoc.kind === "parent" || curLoc.kind === "target")) {
    if (locationOwner(curLoc.loc) !== S.muxFilter) S.locSelectedKey = "__live__";
  }
  recomputeAndRender();
}


export function toggleFold() {
  if (S.focus === "locations") {
    const r = selectedLocRow();
    if (r.kind === "group" && r.groupKey) {
      toggleLocGroupFold(r.groupKey);
    } else if (r.kind === "parent" && r.childCount > 0) {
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
  const gk = r.groupKey ?? r.label;
  if (S.collapsedGroups.has(gk)) S.collapsedGroups.delete(gk);
  else S.collapsedGroups.add(gk);
  saveGroupPrefs();
  recomputeAndRender();
}

export function collapseAllGroups(collapse) {
  if (S.focus === "locations") {
    setAllLocParentsCollapsed(collapse);
    return;
  }
  if (S.groupBy === "none") return;
  if (!collapse) S.collapsedGroups.clear();
  else {
    for (const r of S.rows) if (r.kind === "group") S.collapsedGroups.add(r.groupKey ?? r.label);
  }
  saveGroupPrefs();
  recomputeAndRender();
}

export function toggleVisual() {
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
  const curRow = currentRow();
  if (!S.visual && curRow && curRow.kind === "group") {
    const gk = curRow.groupKey ?? curRow.label;
    const members = [];
    for (let i = S.cursor + 1; i < S.rows.length; i++) {
      if (S.rows[i].kind === "group") break;
      if (S.rows[i].s) members.push(sessionKey(S.rows[i].s));
    }
    if (members.length) {
      const allMarked = members.every((k) => S.marks.has(k));
      for (const k of members) {
        if (allMarked) S.marks.delete(k);
        else S.marks.add(k);
      }
      render();
      flash(`${allMarked ? "unmarked" : "marked"} ${members.length} session${members.length === 1 ? "" : "s"} in ${curRow.label || gk}`);
      return;
    }
  }
  if (S.visual) {
    S.visual.keys.forEach((key) => S.marks.add(key));
    S.visual = null;
  } else if (curRow) {
    S.visual = { anchorKey: rowKey(curRow), keys: new Set() };
    updateVisualRange();
  }
  render();
}

export function toggleMarkAndAdvance() {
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
    const key = sessionKey(cur);
    if (S.marks.has(key)) S.marks.delete(key); else S.marks.add(key);
  }
  moveSessionCursor(S.cursor + 1, true);
}

export function clearSelection() {
  S.visual = null;
  S.marks.clear();
  S.locVisualAnchor = "";
  S.locMarks.clear();
  render();
}

export function clearFilter({ enterLocation = false } = {}) {
  S.mode = "normal";
  S.committedMode = "";
  S.query = "";
  resetSearch();
  S.matchIdx = -1;
  recomputeAndRender(enterLocation);
}

export function resetView() {
  S.stateFilter = "All";
  S.hostFilter = "";
  S.groupBy = "none";
  S.muxFilter = "";
  S.locGroupBy = "none";
  saveLocGroupBy();
  S.collapsedGroups.clear();
  saveGroupPrefs();
  S.locQuery = "";
  S.locTyping = false;
  S.locSelectedKey = "__all__";
  clearSelection();
  clearFilter();
  refreshSnapshot();
  flash("view reset");
}

function commitThemeChange(persist) {
  applyResolvedTheme();
  if (persist !== undefined) saveWebThemePref(persist);
  applyTermTheme();
  applyMermaidTheme();
  renderNavbar();
  if (S.target) renderTargetBar();
}

export function selectThemeProfile(id, persist = true) {
  const profiles = S.webTheme?.profiles || [];
  const prof = profiles.find((p) => p.id === id);
  S.themeAuto = false;
  S.themeRandom = false;
  S.randomThemeId = "";
  if (prof) {
    S.themeId = prof.id;
    if (prof.appearance === "light") S.themeLight = prof.id;
    else S.themeDark = prof.id;
  } else {
    S.themeId = id === "light" ? "light" : "dark";
    S.theme = S.themeId;
  }
  commitThemeChange(persist);
}

export function setThemeAutoMode(enabled, opts = {}, persist = true) {
  const profiles = S.webTheme?.profiles || [];
  if (opts.darkId) S.themeDark = opts.darkId;
  if (opts.lightId) S.themeLight = opts.lightId;
  if (opts.darkId || opts.lightId) {
    S.themeRandom = false;
    S.randomThemeId = "";
  }
  const nextAuto = !!enabled;
  if (!nextAuto && S.themeAuto && !S.themeRandom) {
    const current = activeThemeProfile();
    if (current) S.themeId = current.id;
  } else if (nextAuto && !S.themeAuto) {
    if (S.themeRandom) {
      S.randomThemeId = "";
    } else {
      const current = activeThemeProfile();
      if (current) {
        if (current.appearance === "light" && !opts.lightId && !profiles.some((p) => p.id === S.themeLight)) {
          S.themeLight = current.id;
        } else if (current.appearance !== "light" && !opts.darkId && !profiles.some((p) => p.id === S.themeDark)) {
          S.themeDark = current.id;
        }
      }
    }
  }
  S.themeAuto = nextAuto;
  commitThemeChange(persist);
}

export function setThemeRandomMode(enabled, persist = true) {
  const nextRandom = !!enabled;
  const current = activeThemeProfile();
  if (nextRandom) {
    S.themeRandom = true;
    pickRandomBuiltInTheme(S.webTheme?.profiles || [], current?.id || "", S.themeAuto);
  } else {
    S.themeRandom = false;
    S.randomThemeId = "";
    if (!S.themeAuto && current) S.themeId = current.id;
  }
  commitThemeChange(persist);
}

export function rollRandomTheme() {
  if (!S.themeRandom) return;
  const current = activeThemeProfile();
  pickRandomBuiltInTheme(S.webTheme?.profiles || [], current?.id || "", S.themeAuto);
  commitThemeChange(undefined);
}

// --- Prompts (Filter / Column Filter / Transcript Search / Location Filter) ---
export function startPrompt(mode) {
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

export function commitPrompt() {
  S.committedMode = S.query.trim() ? S.mode : "";
  S.mode = "normal";
  $("prompt-input").blur();
  recomputeAndRender();
}

export function cancelPrompt() {
  S.mode = "normal";
  S.committedMode = "";
  S.query = "";
  resetSearch();
  $("prompt-input").value = "";
  $("prompt-input").blur();
  recomputeAndRender();
}


let searchController;

export function resetSearch() {
  clearTimeout(S.searchTimer);
  searchController?.abort();
  S.searchSeq++;
  S.searchPending = false;
  S.searchError = "";
  S.searchHits = null;
}

export function runTranscriptSearch(q) {
  resetSearch();
  const seq = S.searchSeq;
  const trimmed = q.trim();
  if (!trimmed) {
    recomputeAndRender();
    return;
  }
  S.searchPending = true;
  S.searchHits = new Set();
  recomputeAndRender();
  S.searchTimer = setTimeout(async () => {
    searchController = new AbortController();
    try {
      const res = await ax.search(trimmed, 120, { signal: searchController.signal });
      if (seq !== S.searchSeq || S.query.trim() !== trimmed) return;
      S.searchHits = new Set((res.hits || []).map(sessionKey));
      S.matchIdx = 0;
    } catch (err) {
      if (seq !== S.searchSeq || err.name === "AbortError") return;
      S.searchError = "Couldn’t search messages";
    } finally {
      if (seq === S.searchSeq) {
        S.searchPending = false;
        recomputeAndRender();
      }
    }
  }, 160);
}

export function jumpMatch(delta) {
  const hits = $("preview-scroll").querySelectorAll("mark.pv-hit");
  if (!hits.length) return;
  hits.forEach((h) => h.classList.remove("cur"));
  S.matchIdx = (S.matchIdx + delta + hits.length) % hits.length;
  hits[S.matchIdx].classList.add("cur");
  hits[S.matchIdx].scrollIntoView({ block: "center" });
  flash(`match ${S.matchIdx + 1}/${hits.length}`);
}

export function scrollPreview(deltaPx) {
  const sc = $("preview-scroll");
  sc.scrollTop += deltaPx;
}

// --- Server Actions ---
let snapshotController;

export async function refreshSnapshot() {
  snapshotController?.abort();
  const controller = new AbortController();
  snapshotController = controller;
  const es = S.es;
  const archived = S.archiveRequested;
  try {
    const snap = await ax.sessions(archived, { signal: controller.signal });
    if (controller.signal.aborted || S.es !== es) return;
    acceptSnapshot(snap, archived);
  } catch (err) {
    if (controller.signal.aborted || S.es !== es) return;
    S.snapshotError = "Couldn’t load sessions";
    if (S.snap && (S.stateFilter !== "Archived" || S.archiveLoaded)) flash(S.snapshotError, true);
    else renderSessions();
  }
}

export function goToTarget(s) {
  const key = sessionKey(s);
  const matches = S.snap?.sessions?.filter(row => sessionKey(row) === key) || [];
  const current = matches.length === 1 ? matches[0] : null;
  const loc = preferredTarget(current, S.snap?.locations);
  if (!loc || current.managed_run_id !== s.managed_run_id || current.preferred_location_key !== s.preferred_location_key ||
      (S.hostFilter && (loc.host || "local") !== S.hostFilter) || !matchesMux(current, [loc])) {
    flash("No exact preferred Location in scope. Check Host and Client.", true);
    return;
  }
  if (S.target) closeWorkspace();
  S.locQuery = "";
  S.locTyping = false;
  S.locCollapsed.delete(loc.parent_key);
  if (S.locGroupBy === "host") S.locCollapsed.delete(locGroupKey("host", loc.host || "local"));
  if (S.locGroupBy === "mux") S.locCollapsed.delete(locGroupKey("mux", locationMuxName(loc)));
  S.sidebarHidden = false;
  S.focus = "locations";
  S.locSelectedKey = "loc:" + loc.key;
  S.selectedSessionKey = key;
  S.forceScrollLoc = S.forceScrollCursor = true;
  S.visual = null;
  if (isMobile()) setMobileDrawer(true);
  recomputeAndRender();
}

export async function activateLocationEnter() {
  const cur = selectedLocRow();
  if (cur.kind === "group" && cur.groupKey) {
    toggleLocGroupFold(cur.groupKey);
    return;
  }
  if (cur.kind === "all" || cur.kind === "live") {
    S.focus = "sessions";
    render();
    return;
  }
  S.stateFilter = globalLocationState("__all__", S.stateFilter);
  clearFilter({ enterLocation: true });
  const r = selectedLocRow();
  if (S.focus !== "locations" || r.key !== cur.key || r.kind !== "target" || !r.live || !r.loc?.window_id) return;
  if (S.readOnly || !canActOnLocation(r.loc)) return;
  if (S.terminalEnabled && !r.loc.remote && (locationMuxName(r.loc) === "rex" ||
      (stripCompositeJS(r.loc.session_id).startsWith("$") && stripCompositeJS(r.loc.window_id).startsWith("@")))) {
    return openLocationTerminal(r.loc, r.path);
  }
  try {
    await ax.focusLocation(r.loc, { progress: "Focusing Location…" });
    flash(`focused ${r.path}`);
  } catch (err) {
    flash(err.message, true);
  }
}

export async function acknowledgeSession(s) {
  const key = sessionKey(s);
  if (!key) return;
  const eventTime = sessionEventTime(s) || Date.now();
  if (!S.readOnly) {
    try {
      await ax.visit(s);
    } catch (err) {
      flash(`Could not record Session visit: ${err.message}`, true);
      return;
    }
  }
  S.ackedAt[key] = Math.max(S.ackedAt[key] || 0, eventTime);
  if (S.target) {
    if (isMobile()) renderMobilePaneStrip();
    S.pendingRecompute = true;
    return;
  }
  buildLocationRows();
  renderLocations();
  renderSessions();
}

export async function activateSessionEnter() {
  if (S.visual) {
    toggleVisual();
    return;
  }
  const r = currentRow();
  if (!r) return;
  if (r.kind === "group") { toggleFold(); return; }
  return openSessionWorkspace(r.s);
}

export async function focusHostSession(s) {
  if (!canFocusHost(s)) return;
  const current = S.snap?.sessions?.filter(row => sessionKey(row) === sessionKey(s));
  if (current?.length !== 1 || !canFocusHost(current[0])) return;
  if (isNonAgentPane(s)) {
    if (!requireWritable()) return;
    if (sessionHost(s)) { flash("This action is only available for local panes", true); return; }
  } else if (!canMutateLocalSession(s)) {
    return;
  }
  try {
    await ax.focus(s, { progress: isNonAgentPane(s) ? "Focusing pane…" : "Focusing Session…" });
    flash(`focused ${displayName(s)} on host`);
    if (!isNonAgentPane(s)) await acknowledgeSession(s);
  } catch (err) {
    flash(err.message, true);
  }
}


export async function toggleYoloBySession(s, explicitMode = "") {
  if (!canInteractSession(s, "permissions")) return;
  if (yoloPendingMode(s)) return flash("Permission change already pending");
  const key = sessionKey(s);
  const mode = (explicitMode === "on" || explicitMode === "off") ? explicitMode : (s.yolo ? "off" : "on");
  if ((explicitMode === "on" || explicitMode === "off") && (mode === "on") === !!s.yolo) return;
  const pending = S.yoloPending[key] = { mode, startedAt: Date.now(), until: Date.now() + 65000 };
  const renderPermission = () => {
    if (S.target) {
      S.pendingRecompute = true;
      renderTargetCanvas();
    } else {
      renderSessions();
      if (!isMobile()) renderPreview();
    }
  };
  renderPermission();
  try {
    await ax.permissions(s, mode, { progress: "Updating permissions…" });
    if (S.yoloPending[key] !== pending) return;
    pending.until = Date.now() + 15000;
    setTimeout(() => {
      if (S.yoloPending[key] !== pending) return;
      const latest = S.snap?.sessions?.find(x => sessionKey(x) === key);
      if (latest?.yolo_pending) return flash("Permission change queued until the active turn finishes");
      delete S.yoloPending[key];
      renderPermission();
      flash("Permission change unconfirmed. Check the Session before retrying.", true);
    }, 15000);
    await refreshSnapshot();
    if (S.target) renderTargetCanvas();
  } catch (err) {
    if (S.yoloPending[key] !== pending) return;
    delete S.yoloPending[key];
    renderPermission();
    flash(err.message, true);
  }
}

export function returnToLastOrLatestSession() {
  if (!requireWritable()) return;
  const all = ((S.snap && S.snap.sessions) || []).filter((s) => !isNonAgentPane(s) && !sessionArchived(s));
  if (S.lastEntered && S.lastEntered.kind === "location" && S.lastEntered.loc) {
    openLocationTerminal(S.lastEntered.loc, S.lastEntered.label, {
      paneId: S.lastEntered.paneId || "",
      harness: S.lastEntered.harness || "shell",
    });
    return;
  }
  let prevKey = S.lastEntered?.kind === "session" ? S.lastEntered.key : "";
  if (!prevKey) {
    try { prevKey = sessionStorage.getItem("ax_last_entered_id") || ""; } catch {}
  }
  let target = prevKey ? all.find((s) => sessionKey(s) === prevKey) : null;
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
  S.selectedSessionKey = sessionKey(target);
  openSessionWorkspace(target);
}

export async function resumeSession(s, options) {
  if (!canMutateSession(s)) return false;
  const gen = S.navGen;
  try {
    await ax.resume(s, options, { progress: "Resuming Session…" });
    return S.navGen === gen;
  } catch (err) {
    flash(err.message, true);
    return false;
  }
}

export async function restoreTarget(s = currentSession()) {
  if (isNonAgentPane(s)) { flash("Not an agent Session", true); return; }
  if (s?.state === "live") return focusHostSession(s);
  if (rexHistory(s)) return flash("Rex cannot restore a closed Location. Use Move to Location instead.", true);
  if (await resumeSession(s, { restore_target: true })) {
    return openSessionWorkspace(s);
  }
}

export function toggleYoloCurrent() {
  return toggleYoloBySession(currentSession());
}

// A successful PATCH can beat the peer's next inventory. Protect it from
// stale snapshots until the stream agrees, with a bounded fallback for a
// missing event. In-flight edits always win over list re-renders.
export function reconcileArchives(sessions) {
  if (!S.archiveEdits.size) return;
  for (const s of sessions) {
    const key = sessionKey(s);
    const edit = S.archiveEdits.get(key);
    if (edit && !edit.saving && !!s.archived === edit.archived) S.archiveEdits.delete(key);
  }
}

export async function archiveSessions(changes, clearMarks = false) {
  const edits = S.archiveEdits;
  const pending = [];
  // An action sheet can outlive an inventory refresh. Apply only the
  // displayed action to the current owner-qualified row.
  const rows = new Map((S.snap?.sessions || []).map(s => [sessionKey(s), s]));
  for (const { s, nextArchived } of changes) {
    const key = sessionKey(s);
    const row = rows.get(key) || (S.target ? s : null);
    const prior = edits.get(key);
    if (!canMutateSession(row) || prior?.saving || sessionArchived(row) === nextArchived) continue;
    const edit = { archived: nextArchived, saving: true };
    edits.set(key, edit);
    pending.push({ s: row, key, edit, prior });
    if (clearMarks) S.marks.delete(key);
  }
  if (!pending.length) return;
  if (clearMarks) S.visual = null;
  const results = pending.map(async ({ s, key, edit, prior }) => {
    try {
      await ax.updateSession(s, { archived: edit.archived }, {
        progress: edit.archived ? "Archiving Session…" : "Unarchiving Session…",
      });
    } catch (err) {
      if (S.archiveEdits === edits && edits.get(key) === edit) {
        // A reversal may fail while the stream still predates the first
        // successful PATCH. Restore its protection, not a fresh timeout.
        if (prior && !prior.expired) edits.set(key, prior);
        else edits.delete(key);
        scheduleLiveRecompute();
      }
      throw err;
    }
    if (S.archiveEdits !== edits || edits.get(key) !== edit) return;
    edit.saving = false;
    const current = S.snap?.sessions?.find(row => sessionKey(row) === key);
    if (current && !!current.archived === edit.archived) edits.delete(key);
    else {
      if (current) current.archived = edit.archived;
      setTimeout(() => {
        edit.expired = true;
        if (S.archiveEdits !== edits || edits.get(key) !== edit) return;
        edits.delete(key);
        scheduleLiveRecompute();
      }, 10000);
    }
    s.archived = edit.archived;
    syncTargetArchive(key, edit.archived);
    const showingArchived = S.stateFilter === "Archived";
    if (showingArchived === edit.archived) scheduleLiveRecompute();
  });
  if (S.target || document.hidden) S.pendingRecompute = true;
  else recomputeAndRender();
  const settled = await Promise.allSettled(results);
  if (S.archiveEdits !== edits) return;
  const failures = settled.filter(result => result.status === "rejected");
  if (failures.length) {
    const err = failures[0].reason;
    const detail = err.name === "TimeoutError" ? "Timed out. Check the Session before retrying." : err.message;
    const action = pending[0].edit.archived ? "archive" : "unarchive";
    const message = pending.length === 1 ? `Couldn’t ${action} Session` : `${failures.length} of ${pending.length} archive changes failed`;
    flash(`${message}: ${detail}`, true);
    return;
  }
  const archived = pending.filter(({ edit }) => edit.archived).length;
  const unarchived = pending.length - archived;
  if (archived && unarchived) return flash(`${archived} archived, ${unarchived} unarchived`);
  const verb = archived ? "archived" : "unarchived";
  flash(pending.length === 1 ? `Session ${verb}` : `${pending.length} Sessions ${verb}`);
}

export async function toggleArchiveSelected(explicitSessions = null, nextArchived) {
  const explicit = Array.isArray(explicitSessions);
  const selected = explicit ? explicitSessions : mutableSelection();
  if (!selected?.length || (explicit && !selected.every(canMutateSession))) return;
  if (selected.some(s => S.archiveEdits.get(sessionKey(s))?.saving)) return flash("Archive change already in progress");
  const changes = selected.map(s => ({ s, nextArchived: nextArchived ?? !sessionArchived(s) }));
  return archiveSessions(changes, !explicit);
}

export async function yankSessionID(explicitSess = null) {
  const s = explicitSess || currentSession();
  if (!s || !s.id) return;
  if (isNonAgentPane(s)) { flash("Not an agent Session", true); return; }
  try {
    await navigator.clipboard.writeText(s.id);
    flash(`copied ${s.id.slice(0, 12)}`);
  } catch {
    flash(s.id);
  }
}

// The picker shares one input across previews. Esc hides it without
// discarding the draft; archiving the row can change the selection.
export function selectPreviewDraft(input, key) {
  const previous = input.dataset.sessionKey;
  if (previous === key) return;
  if (previous && input.value) S.previewDrafts.set(previous, input.value);
  input.value = S.previewDrafts.get(key) || "";
  S.previewDrafts.delete(key);
  input.dataset.sessionKey = key;
}

export function openSendBar() {
  const s = currentSession();
  if (s && !canInteractSession(s)) return;
  if (!s || s.state !== "live") {
    flash("select a live session to send input", true);
    return;
  }
  const key = sessionKey(s);
  if (S.previewKey !== key) loadPreview(s);
  const input = $("send-input");
  selectPreviewDraft(input, key);
  S.sendOpen = key;
  renderPreview();
  input.focus();
}


const actionPaths = {
  open: "M4 4h16v13H9l-5 4z M8 9h8m-8 4h5",
  rename: "M4 16l12-12 4 4-12 12H4z M13 7l4 4",
  archive: "M3 4h18v5H3z M5 9v11h14V9m-9 4h4",
  fork: "M6 4v4q0 4 6 4t6-4V4m-6 8v8M3 7l3-3 3 3m6 0 3-3 3 3",
  tag: "M3 3h9l9 9-9 9-9-9z M8 8h.1",
  project: "M3 6h7l2 2h9v12H3z",
  clients: "M3 4h18v12H3z M12 16v4m-5 0h10",
  target: "M3 4h18v16H3z M3 9h18 M9 9v11",
  "copy-id": "M8 8h12v13H8z M4 16V3h12",
  stop: "M5 5h14v14H5z",
  args: "M4 6l6 6-6 6m9 0h7",
  "restore-target": "M3 5v6h6M3 11a9 9 0 1 1 3 8",
  focus: "M9 4H4v5m11-5h5v5M4 15v5h5m11-5v5h-5 M10 10h4v4h-4z",
  move: "M4 12h16m-6-6 6 6-6 6",
};
function actionIcon(id) {
  if (id === "yolo") return yoloIconSVG();
  return `<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="${actionPaths[id]}"/></svg>`;
}

export function openMobileSessionActions(ri) {
  const r = S.rows[ri];
  if (!r || r.kind !== "session") return;
  moveSessionCursor(ri);
  const s = r.s;
  const sKey = sessionKey(s);
  const nonAgent = isNonAgentPane(s);
  const isRemote = !!sessionHost(s);
  const openedRun = s.managed_run_id;
  const wantYoloMode = s.yolo ? "off" : "on";
  const wantArchived = !sessionArchived(s);
  const canMove = !nonAgent && allows(s, "move") && !isRemote && !!(S.snap?.mux_active || (S.snap?.active_muxes || []).length > 0);
  const acts = nonAgent ? [
    { id: "open", label: "Open Pane", cls: "primary", fn: (cur) => openSessionWorkspace(cur) },
    ...(!S.readOnly && canFocusHost(s) ? [{ id: "focus", label: "Focus on host", cls: "", fn: (cur) => focusHostSession(cur) }] : []),
  ] : [
    { id: "open", label: "Open Session", cls: "primary", fn: (cur) => openSessionWorkspace(cur) },
    ...(canSetProject(s) ? [{ id: "project", label: "Project…", cls: "", fn: openProjectModal }] : []),
    ...(localHistory(s) || (!isRemote && s.managed && !s.observed_only) ? [{ id: "clients", label: "Clients", cls: "", fn: openClientsModal }] : []),
    ...(preferredTarget(s, S.snap?.locations) ? [{ id: "target", label: "Go to Location", cls: "", fn: () => goToTarget(s) }] : []),
    ...(!S.readOnly && s.state !== "live" && !s.live_pane ? [
      { id: "args", label: "Resume with args…", cls: "", fn: (cur) => openResumeArgsModal(cur) },
      ...(curHasRestoreTarget(s) ? [{ id: "restore-target", label: "Restore Location", cls: "", fn: (cur) => restoreTarget(cur) }] : []),
    ] : []),
    ...(!S.readOnly && !s.live_pane ? [{ id: "fork", label: "Fork Session…", cls: "", fn: (cur) => openForkSessionModal(cur) }] : []),
    ...(!S.readOnly ? [
      ...(allows(s, "permissions") ? [{ id: "yolo", label: s.yolo ? "Disable YOLO" : "Enable YOLO", cls: "", fn: (cur) => toggleYoloBySession(cur, wantYoloMode) }] : []),
      { id: "rename", label: "Rename Session…", cls: "", fn: (cur) => openRenameSessionModal(cur) },
      { id: "tag", label: "Edit Tags…", cls: "", fn: (cur) => openTagSessionModal([cur]) },
      ...(canMove ? [{ id: "move", label: managedSession(s) ? "Prefer Location…" : "Move to Location…", cls: "", fn: (cur) => openMoveSessionModal([cur]) }] : []),
    ] : []),
    ...(s.id ? [{ id: "copy-id", label: "Copy Session ID", cls: "", fn: (cur) => yankSessionID(cur) }] : []),
    ...(!S.readOnly && canFocusHost(s) ? [{ id: "focus", label: "Focus on host", cls: "", fn: (cur) => focusHostSession(cur) }] : []),
    ...(!S.readOnly ? [
      { id: "archive", label: wantArchived ? "Archive Session" : "Unarchive Session", cls: "", fn: (cur) => toggleArchiveSelected([cur], wantArchived) },
    ] : []),
    ...(allows(s, "kill") && s.state === "live" ? [
      { id: "stop", label: "Stop Session", cls: "danger", fn: (cur) => confirmKillSelected([cur]) },
    ] : []),
  ];
  const metaBits = [];
  const model = !nonAgent && s.harness !== "shell" ? sessionModelLabel(s) : "";
  if (nonAgent) {
    if (s.cmd) metaBits.push(`<span class="mob-meta-item">${esc(s.cmd)}</span>`);
    if (s.mux) metaBits.push(`<span class="mob-meta-item">${esc(muxLabel(s.mux))}</span>`);
    if (s.location_path) metaBits.push(`<span class="mob-meta-dir mono">${esc(rexLabel(s.location_path))}</span>`);
    if (s.dir) metaBits.push(`<span class="mob-meta-dir mono">${esc(tildeTail(s.dir, 0))}</span>`);
  } else {
    if (s.id) metaBits.push(`<span class="mob-meta-dir mono">${esc(s.id)}</span>`);
    if (localHistory(s)) metaBits.push(`<span class="mob-meta-item">${esc(clientSummary(localHistory(s)))}</span>`);
    if (hasSessionCtx(s)) {
      metaBits.push(`<span class="mob-meta-item">ctx ${s.ctx_pct || 0}%</span>`);
    }
    if (s.in_tok || s.out_tok) metaBits.push(`<span class="mob-meta-item">${humanTok(s.in_tok)} in / ${humanTok(s.out_tok)} out</span>`);
    if (s.has_cost) metaBits.push(`<span class="mob-meta-item">${esc(costStr(s))}</span>`);
    if (s.dir) metaBits.push(`<span class="mob-meta-dir mono">${esc(tildeTail(s.dir, 0))}</span>`);
  }
  const tagHTML = !nonAgent && (s.labels || []).length
    ? `<div class="mob-sheet-tags">${s.labels.map((l) => `<span class="pv-tag-chip">${esc(l)}</span>`).join("")}</div>`
    : "";
  const metaHTML = (metaBits.length || tagHTML)
    ? `<details class="mob-details"><summary>${nonAgent ? "Pane details" : "Session details"}</summary><div class="mob-sheet-meta">${metaBits.join("")}${tagHTML}</div></details>`
    : "";
  S.modal = { type: "plain" };
  const order = ["open", "rename", "fork", "copy-id", "tag", "project", "clients", "target", "yolo", "focus", "move", "args", "restore-target", "archive", "stop"];
  const rank = (a) => order.includes(a.id) ? order.indexOf(a.id) : order.length;
  acts.sort((a, b) => rank(a) - rank(b));
  const btns = acts.map((a, idx) => {
    const busy = a.id === "yolo" ? yoloPendingMode(s) : a.id === "archive" && S.archiveEdits.get(sKey)?.saving;
    const label = a.label.replace(" Session", "").replace("…", "");
    return `<button type="button" class="mob-action-card ${a.cls}" data-mact="${idx}" aria-label="${esc(a.label)}"${busy ? ' disabled aria-busy="true"' : ""}>${actionIcon(a.id)}<span>${busy ? "Saving…" : esc(label)}</span></button>`;
  }).join("");
  const sub = nonAgent
    ? [s.cmd || "pane", s.mux ? muxLabel(s.mux) : "", rexLabel(s.location_path), sessionHost(s)].filter(Boolean).join(" · ")
    : [s.harness, model, sessionHost(s), s.mux === "rex" && "Rex"].filter(Boolean).join(" · ");
  showModal(displayName(s), sub, `<div class="mob-target-sheet"><div class="mob-action-grid">${btns}</div>${metaHTML}</div>`, "", 440, "", { sessionHeader: true });
  $("modal-backdrop")?.querySelector(".modal-box")?.classList.add("is-mob-sheet");
  $("modal-backdrop").querySelectorAll("[data-mact]").forEach((btn) => {
    btn.addEventListener("click", () => {
      const act = acts[Number(btn.dataset.mact)];
      closeModal();
      const cur = (S.snap?.sessions || []).find((x) => sessionKey(x) === sKey);
      if (!cur) return flash("Session is no longer available", true);
      if ((act?.id === "yolo" || act?.id === "stop") && cur.managed_run_id !== openedRun) {
        return flash("Session changed; action canceled", true);
      }
      if (act) act.fn(cur);
    });
  });
}

function curHasRestoreTarget(s) {
  return !!(s && !sessionHost(s) && s.location_key && !rexHistory(s));
}

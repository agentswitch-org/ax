import { $, LOC_ICONS, S, attentionLevel, esc, flash, isMobile, patchKeyedList, saveLocCollapsed, saveLocGroupBy, saveSidebarPrefs, saveSplits, sessionArchived, sessionKey } from "./state.js";
import { recomputeAndRender, renderNavbar, renderPromptAndHints } from "./sessions.js";

const GROUP_CHEV_SVG = `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4.5 6.25L8 9.75l3.5-3.5"/></svg>`;
const FOLD_CHEV_SVG = `<svg width="11" height="11" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4.5 6.25L8 9.75l3.5-3.5"/></svg>`;

export function locGroupKey(dim, name) {
  return `group:${dim}:${name}`;
}

export function toggleLocParentFold(parentKey) {
  if (!parentKey) return;
  if (S.locCollapsed.has(parentKey)) S.locCollapsed.delete(parentKey);
  else S.locCollapsed.add(parentKey);
  saveLocCollapsed();
  recomputeAndRender();
}

export function toggleLocGroupFold(groupKey) {
  if (!groupKey) return;
  if (S.locCollapsed.has(groupKey)) S.locCollapsed.delete(groupKey);
  else S.locCollapsed.add(groupKey);
  saveLocCollapsed();
  recomputeAndRender();
}

export function setAllLocParentsCollapsed(collapse) {
  if (!collapse) {
    S.locCollapsed.clear();
  } else {
    for (const r of (S.allLocRows || [])) {
      if (r.kind === "group" && r.groupKey) S.locCollapsed.add(r.groupKey);
      if (r.kind === "parent" && r.childCount > 0) S.locCollapsed.add(r.parentKey);
    }
  }
  saveLocCollapsed();
  recomputeAndRender();
}


// --- Locations Model (matching internal/finder/locations.go) ---
export function locationOwner(loc) {
  if (loc?.remote) return "";
  return loc?.instance?.includes("::") ? loc.instance.split("::")[0] : S.snap?.mux || "";
}

// Grouping spans hosts. Keep it separate from locationOwner, which gates
// local controls. Older snapshots wrap a composite as host::mux::instance.
export function locationMuxName(loc) {
  if (loc.mux) return loc.mux;
  if (loc.instance?.startsWith("tern:")) return "tern";
  if (!loc.remote) {
    const owner = locationOwner(loc);
    if (owner && owner !== "none" && owner !== "composite") return owner;
  } else if (loc.host && loc.instance?.startsWith(loc.host + "::")) {
    const native = loc.instance.slice(loc.host.length + 2);
    if (native.startsWith("tern:")) return "tern";
    const sep = native.indexOf("::");
    if (sep > 0) return native.slice(0, sep);
  }
  return "Unknown mux";
}

export function muxLabel(name) {
  if (name === "tern") return "Tern";
  return name === "herdr-app" ? "Herdr Desktop" : name === "herdr" ? "Herdr" : name;
}

export function canActOnLocation(loc) {
  return !loc?.remote || !!loc.relay_actions;
}

export function locationControls(loc) {
  const owner = loc ? locationMuxName(loc) : S.muxFilter || S.snap?.mux;
  if (owner === "tern") return { parent: "Tern session", child: "tab", reorder: false, swap: false };
  const ctrl = S.snap?.mux_controls?.[owner] || (owner === S.snap?.mux && S.snap?.controls) || {};
  return {
    parent: (ctrl.parent_name || ctrl.ParentName || "Location").replace(/^tmux /, ""),
    child: ctrl.child_name || ctrl.ChildName || "Target",
    reorder: ctrl.can_reorder ?? ctrl.reorder ?? ctrl.Reorder ?? false,
    swap: ctrl.can_swap ?? ctrl.swap ?? ctrl.Swap ?? false,
  };
}

export function locGroupLabel(g) {
  if (g === "host") return "Host";
  if (g === "mux") return "Mux";
  return "None";
}

export function availableLocGroups() {
  const locs = (S.snap && S.snap.locations) || [];
  const peerStatus = S.snap?.peer_status || {};
  const suppressed = (name) => peerStatus[name] === "self" || peerStatus[name] === "duplicate";
  const hosts = new Set();
  let hasMux = (!S.hostFilter || S.hostFilter === "local") && !!S.snap?.active_muxes?.length;
  for (const h of (S.snap?.hosts || [])) {
    const name = typeof h === "string" ? h : h?.name;
    if (name && !suppressed(name)) hosts.add(name);
  }
  let hasRemoteLoc = false;
  for (const l of locs) {
    if (!l.session_id) continue;
    const h = l.remote ? (l.host || "remote") : "local";
    if (l.remote) hasRemoteLoc = true;
    hosts.add(h);
    if (S.hostFilter && h !== S.hostFilter) continue;
    if (!S.locHideClosed || l.live) hasMux = true;
  }
  const dims = ["none"];
  if (hosts.size > 1 || hasRemoteLoc) dims.push("host");
  // Keep the grouping available when a filter or live update leaves one backend.
  if (hasMux || S.locGroupBy === "mux") dims.push("mux");
  return dims;
}

export function setLocGroup(group) {
  if (group === S.locGroupBy || !availableLocGroups().includes(group)) return;
  S.locGroupBy = group;
  saveLocGroupBy();
  recomputeAndRender();
}

export function cycleLocGroup() {
  const dims = availableLocGroups();
  const i = Math.max(0, dims.indexOf(S.locGroupBy));
  setLocGroup(dims[(i + 1) % dims.length]);
  if (dims.length > 1) flash(`Locations group: ${locGroupLabel(S.locGroupBy)}`);
}

export function buildLocationRows() {
  const snap = S.snap;
  const locs = (snap && snap.locations) || [];
  const sessions = (snap && snap.sessions) || [];

  const dims = availableLocGroups();
  const activeLocGroup = dims.includes(S.locGroupBy) ? S.locGroupBy : "none";

  const byKey = new Map(locs.map((l) => [l.key, l]));
  // Project closed Targets from prior mux server instances onto matching live
  // resurrected Targets so toggling `o` reveals dim pre-crash history in Live
  // Locations, live Parents, and live resurrected Targets.
  const liveTargets = locs.filter((l) => l.live && l.window_id && l.instance && !l.remote);
  const sharesDir = (a, b) => {
    if (!Array.isArray(a) || !Array.isArray(b) || !a.length || !b.length) return false;
    const setB = new Set(b);
    return a.some((d) => setB.has(d));
  };
  const resurrectedLiveByClosedKey = new Map();
  for (const l of locs) {
    if (l.live || !l.window_id || !l.instance || l.remote) continue;
    const owner = locationOwner(l);
    const byName = liveTargets.filter((lt) =>
      lt.instance !== l.instance &&
      locationOwner(lt) === owner &&
      lt.session && lt.session === l.session &&
      lt.window && lt.window === l.window
    );
    if (byName.length === 1) {
      resurrectedLiveByClosedKey.set(l.key, byName[0]);
      continue;
    }
    if (byName.length > 1) {
      resurrectedLiveByClosedKey.set(l.key, byName.find((lt) => lt.window_index === l.window_index) || byName[0]);
      continue;
    }
    if (l.session && Array.isArray(l.dirs) && l.dirs.length) {
      const byIdx = liveTargets.filter((lt) =>
        lt.instance !== l.instance &&
        locationOwner(lt) === owner &&
        lt.session === l.session &&
        (lt.window_index || 0) === (l.window_index || 0) &&
        ((l.window_index || 0) > 0 || (Array.isArray(lt.dirs) && lt.dirs.length > 0)) &&
        sharesDir(l.dirs, lt.dirs)
      );
      if (byIdx.length === 1) {
        resurrectedLiveByClosedKey.set(l.key, byIdx[0]);
      }
    }
  }
  const latest = new Map(), history = new Map(), membership = new Map();
  for (const l of locs) {
    for (const [ids, index] of [[l.latest, latest], [l.agents, history]]) {
      for (const id of ids || []) {
        const key = l.host && !id.includes("/") ? sessionKey({ host: l.host, id }) : id;
        if (!index.has(key)) index.set(key, []);
        index.get(key).push(l);
      }
    }
  }
  const occupied = new Set(), attnByLoc = new Map(), attnByParent = new Map();
  for (const s of sessions) {
    const key = sessionKey(s);
    const current = byKey.get(s.location_key);
    if (s.non_agent) {
      const places = current?.live && current.session_id && current.window_id ? [current] : [];
      membership.set(key, places);
      continue;
    }
    let places = s.state === "live"
      ? (current?.live && current.session_id && current.window_id ? [current] : [])
      : latest.get(key) || history.get(key) || (current ? [current] : []);
    if (s.state !== "live" && places.length) {
      const expanded = [];
      const seenKeys = new Set();
      for (const l of places) {
        if (!seenKeys.has(l.key)) {
          seenKeys.add(l.key);
          expanded.push(l);
        }
        const liveMatch = resurrectedLiveByClosedKey.get(l.key);
        if (liveMatch && !seenKeys.has(liveMatch.key)) {
          seenKeys.add(liveMatch.key);
          expanded.push(liveMatch);
        }
      }
      places = expanded;
    }
    membership.set(key, places);
    const level = sessionArchived(s) ? 0 : attentionLevel(s);
    for (const l of places) {
      if (s.state === "live" || !S.locHideClosed) occupied.add(l.key);
      if (!level) continue;
      attnByLoc.set(l.key, Math.max(attnByLoc.get(l.key) || 0, level));
      attnByParent.set(l.parent_key, Math.max(attnByParent.get(l.parent_key) || 0, level));
    }
  }

  const parents = new Map();
  const children = new Map();
  for (const l of locs) {
    if (!l.session_id) continue;
    if (S.locHideClosed && !l.live) continue;
    const hostName = l.remote ? (l.host || "") : "local";
    if (S.hostFilter && hostName !== S.hostFilter) continue;
    if (S.muxFilter && (l.remote || locationOwner(l) !== S.muxFilter)) continue;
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
        host: l.host || "", remote: !!l.remote, mux: l.mux, relay_actions: l.relay_actions,
      });
    }
  }

  const groupHeaderFor = (loc) => {
    if (activeLocGroup === "host") return loc.remote ? (loc.host || "remote") : "local";
    if (activeLocGroup === "mux") return locationMuxName(loc);
    return "";
  };

  const cmpLoc = (a, b) => {
    if (activeLocGroup === "host" || activeLocGroup === "mux") {
      const ga = groupHeaderFor(a), gb = groupHeaderFor(b);
      if (ga !== gb) {
        if (activeLocGroup === "host") {
          if (ga === "local") return -1;
          if (gb === "local") return 1;
        }
        return ga < gb ? -1 : 1;
      }
    }
    if (!!a.live !== !!b.live) return a.live ? -1 : 1;
    if (activeLocGroup === "none") {
      if (!!a.remote !== !!b.remote) return a.remote ? 1 : -1;
      if (a.host !== b.host) return (a.host || "") < (b.host || "") ? -1 : 1;
    }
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
  const peerStatus = S.snap?.peer_status || {};
  if (activeLocGroup !== "none") {
    const buckets = [];
    const byBucket = new Map();
    for (const p of sortedParents) {
      const sec = groupHeaderFor(p);
      let b = byBucket.get(sec);
      if (!b) {
        b = { name: sec, parents: [] };
        byBucket.set(sec, b);
        buckets.push(b);
      }
      b.parents.push(p);
    }
    buckets.forEach((bucket, bIdx) => {
      const gk = locGroupKey(activeLocGroup, bucket.name);
      const grpCollapsed = S.locCollapsed.has(gk);
      let leafCount = 0;
      let grpAttn = 0;
      let anyLive = false;
      for (const p of bucket.parents) {
        const kids = children.get(p.parent_key) || [];
        leafCount += Math.max(1, kids.length);
        grpAttn = Math.max(grpAttn, attnByParent.get(p.parent_key) || 0);
        if (p.live) anyLive = true;
      }
      let hostState = "";
      if (activeLocGroup === "host") {
        if (bucket.name === "local") hostState = "local";
        else hostState = peerStatus[bucket.name] || (anyLive ? "online" : "offline");
      }
      rows.push({
        kind: "group",
        key: "grp:" + gk,
        groupKey: gk,
        groupDim: activeLocGroup,
        groupName: bucket.name,
        label: activeLocGroup === "mux" ? muxLabel(bucket.name) : bucket.name,
        path: bucket.name,
        live: true,
        collapsed: grpCollapsed,
        count: leafCount,
        attn: grpAttn,
        hostState,
        firstGroup: bIdx === 0,
      });
      for (const p of bucket.parents) {
        const kids = (children.get(p.parent_key) || []).sort(cmpLoc);
        const collapsed = kids.length > 0 && S.locCollapsed.has(p.parent_key);
        rows.push({
          kind: "parent", key: "parent:" + p.parent_key, parentKey: p.parent_key,
          groupKey: gk, inGroup: true,
          label: p.session || p.session_id, path: p.session || p.session_id,
          live: p.live, closed: !p.live, loc: p, attn: attnByParent.get(p.parent_key) || 0,
          childCount: kids.length, collapsed, groupHeader: bucket.name,
          hiddenByFold: grpCollapsed,
        });
        kids.forEach((k, idx) => {
          rows.push({
            kind: "target", key: "loc:" + k.key, locKey: k.key, parentKey: k.parent_key,
            groupKey: gk, inGroup: true,
            label: k.window || k.window_id, path: k.display_path,
            live: k.live, closed: !k.live, origin: !!k.origin, shellOnly: !!k.shell_only && !occupied.has(k.key),
            lastChild: idx === kids.length - 1, loc: k, attn: attnByLoc.get(k.key) || 0,
            hiddenByFold: grpCollapsed || collapsed,
          });
        });
      }
    });
  } else {
    for (const p of sortedParents) {
      const kids = (children.get(p.parent_key) || []).sort(cmpLoc);
      const collapsed = kids.length > 0 && S.locCollapsed.has(p.parent_key);
      rows.push({
        kind: "parent", key: "parent:" + p.parent_key, parentKey: p.parent_key,
        label: p.session || p.session_id, path: p.session || p.session_id,
        live: p.live, closed: !p.live, loc: p, attn: attnByParent.get(p.parent_key) || 0,
        childCount: kids.length, collapsed, groupHeader: "",
      });
      kids.forEach((k, idx) => {
        rows.push({
          kind: "target", key: "loc:" + k.key, locKey: k.key, parentKey: k.parent_key,
          label: k.window || k.window_id, path: k.display_path,
          live: k.live, closed: !k.live, origin: !!k.origin, shellOnly: !!k.shell_only && !occupied.has(k.key),
          lastChild: idx === kids.length - 1, loc: k, attn: attnByLoc.get(k.key) || 0,
          hiddenByFold: collapsed,
        });
      });
    }
  }
  rows.push({ kind: "none", key: "__none__", label: "No Location", path: "No Location", live: true });

  S.allLocRows = rows;
  const q = S.locQuery.trim().toLowerCase();
  S.locRows = q
    ? rows.filter((r) => {
        if (r.kind === "group") return false;
        const mux = r.loc && locationMuxName(r.loc);
        return [r.path, r.label, r.loc?.host, mux, muxLabel(mux)].some(v => v?.toLowerCase().includes(q));
      })
    : rows.filter((r) => !r.hiddenByFold);
  if (S.locRows.length && !S.locRows.some((r) => r.key === S.locSelectedKey)) {
    const prevKey = S.locSelectedKey;
    const hidden = rows.find((r) => r.key === S.locSelectedKey);
    if (hidden && hidden.parentKey && S.locRows.some((r) => r.key === "parent:" + hidden.parentKey)) {
      S.locSelectedKey = "parent:" + hidden.parentKey;
    } else if (hidden && hidden.groupKey && S.locRows.some((r) => r.key === "grp:" + hidden.groupKey)) {
      S.locSelectedKey = "grp:" + hidden.groupKey;
    } else {
      S.locSelectedKey = S.locRows[0].key;
    }
    if (S.locSelectedKey !== prevKey) {
      S.marks.clear();
      S.visual = null;
      S.forceScrollCursor = true;
    }
  }
  return membership;
}

export function selectedLocRow() {
  if (!S.locRows.length) {
    if (S.locQuery.trim()) return { kind: "empty", key: "__empty__" };
    return { kind: "all", key: "__all__" };
  }
  return S.locRows.find((r) => r.key === S.locSelectedKey) || S.locRows[0];
}

// Resolve committed Location marks plus any pending visual range by stable keys
// against S.allLocRows so filtering never silently drops or mis-targets rows.
export function locSelection() {
  const keys = new Set(S.locMarks);
  if (S.locVisualAnchor && S.locRows.length) {
    const a = S.locRows.findIndex((x) => x.key === S.locVisualAnchor);
    const b = locIndex();
    if (a >= 0) {
      for (let i = Math.min(a, b); i <= Math.max(a, b); i++) {
        const row = S.locRows[i];
        if (row && (row.kind === "parent" || row.kind === "target")) keys.add(row.key);
      }
    }
  }
  if (!keys.size) return [];
  const all = S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows;
  return all.filter((r) => keys.has(r.key) && r.loc);
}

// Closed non-remote Locations with no recorded Sessions (for `g` then `x` cleanup).
export function unusedClosedLocations() {
  if (S.locHideClosed || locSelection().length > 0) return [];
  const cur = selectedLocRow();
  if (cur.kind !== "all") return [];
  const all = S.allLocRows && S.allLocRows.length ? S.allLocRows : S.locRows;
  const parentsWithSessions = new Set();
  for (const r of all) {
    if (r.kind === "target" && r.loc && (((r.loc.agents || []).length > 0) || ((r.loc.latest || []).length > 0))) {
      parentsWithSessions.add(r.parentKey);
    }
  }
  return all.filter((r) => {
    if (!r.closed || !r.loc || r.loc.remote) return false;
    const hasSess = ((r.loc.agents || []).length > 0) || ((r.loc.latest || []).length > 0);
    if (r.kind === "target") return !hasSess;
    if (r.kind === "parent") return !hasSess && !parentsWithSessions.has(r.parentKey);
    return false;
  });
}

export function locIndex() {
  const i = S.locRows.findIndex((r) => r.key === S.locSelectedKey);
  return i >= 0 ? i : 0;
}

function scrollLocationRowIntoView(list, activeEl, idx) {
  if (!list || !activeEl) return;
  const maxTop = Math.max(0, list.scrollHeight - list.clientHeight);
  if (idx <= 0) {
    list.scrollTop = 0;
    return;
  }
  if (idx >= S.locRows.length - 1) {
    list.scrollTop = maxTop;
    return;
  }
  const listRect = list.getBoundingClientRect();
  const visTop = listRect.top;
  const visBottom = listRect.top + list.clientHeight;
  const rowRect = activeEl.getBoundingClientRect();
  if (rowRect.top < visTop) {
    list.scrollTop = Math.max(0, list.scrollTop - Math.ceil(visTop - rowRect.top));
  } else if (rowRect.bottom > visBottom) {
    list.scrollTop = Math.min(maxTop, list.scrollTop + Math.ceil(rowRect.bottom - visBottom));
  }
}

export function selectLocByIndex(idx) {
  if (!S.locRows.length) return;
  idx = Math.max(0, Math.min(S.locRows.length - 1, idx));
  const nextKey = S.locRows[idx].key;
  if (isMobile() && (nextKey === "__all__" || nextKey === "__live__")) {
    S.locQuery = "";
    S.stateFilter = nextKey === "__live__" ? "Live" : "All";
    S.marks.clear();
    S.visual = null;
  }
  if (nextKey !== S.locSelectedKey) {
    S.marks.clear();
    S.visual = null;
    S.forceScrollCursor = true;
  }
  S.locSelectedKey = nextKey;
  S.forceScrollLoc = true;
  recomputeAndRender();
}


export function renderLocations() {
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
  const histBtn = $("loc-history-btn");
  if (histBtn) {
    const showingClosed = !S.locHideClosed;
    histBtn.classList.toggle("is-active", showingClosed);
    histBtn.setAttribute("aria-pressed", showingClosed ? "true" : "false");
    histBtn.title = showingClosed ? "Hide closed Locations history (o)" : "Show closed Locations history (o)";
  }
  const sortBtn = $("loc-sort-btn");
  if (sortBtn) {
    sortBtn.textContent = S.locDesc ? "↓" : "↑";
    sortBtn.classList.toggle("active-filter", !!S.locDesc);
    sortBtn.title = S.locDesc ? "Locations sorted Z→A (click or press s for A→Z)" : "Locations sorted A→Z (click or press s for Z→A)";
  }
  const group = $("loc-group");
  const grpDims = availableLocGroups();
  const activeLocGroup = grpDims.includes(S.locGroupBy) ? S.locGroupBy : "none";
  if (group) {
    const control = $("loc-group-control");
    control.hidden = grpDims.length <= 1;
    control.classList.toggle("active-filter", activeLocGroup !== "none");
    const options = grpDims.join("|");
    if (group.dataset.options !== options) {
      group.replaceChildren(...grpDims.map(dim => new Option(locGroupLabel(dim), dim)));
      group.dataset.options = options;
    }
    if (group.value !== activeLocGroup) group.value = activeLocGroup;
  }
  const hostBar = $("loc-host-bar");
  if (hostBar) {
    hostBar.hidden = !S.hostFilter;
    const hHTML = S.hostFilter
      ? `<button type="button" class="loc-host-clear-btn" id="loc-host-clear" title="Filtered to host ${esc(S.hostFilter)} — click to show all hosts"><span>Host: <b>${esc(S.hostFilter)}</b></span><span class="c-dim">×</span></button>`
      : "";
    if (hostBar._lastHTML !== hHTML) {
      hostBar._lastHTML = hHTML;
      hostBar.innerHTML = hHTML;
      $("loc-host-clear")?.addEventListener("click", () => {
        S.hostFilter = "";
        S.marks.clear();
        S.visual = null;
        recomputeAndRender();
      });
    }
  }
  filterRow.classList.toggle("active", !!(S.locTyping || S.locQuery));
  if (filterClr) filterClr.hidden = !S.locQuery;
  if (document.activeElement !== filterIn) {
    filterIn.value = S.locQuery;
  }

  const filtering = !!S.locQuery.trim();
  const list = $("locations-list");
  const idx = locIndex();
  const selectedKeys = new Set(locSelection().map((x) => x.key));
  const entries = [];
  for (let i = 0; i < S.locRows.length; i++) {
    const r = S.locRows[i];
    const sel = i === idx;
    const marked = S.locMarks.has(r.key) || selectedKeys.has(r.key);

    if (r.kind === "none" || (i === 2 && (r.kind === "parent" || r.kind === "group"))) {
      entries.push({ key: `__sep__:${r.key}`, html: `<div class="loc-sep"></div>` });
    }

    if (r.kind === "group") {
      if (!r.firstGroup) {
        entries.push({ key: `__gsep__:${r.key}`, html: `<div class="loc-group-sep"></div>` });
      }
      const gCls = [
        "loc-row",
        "is-group",
        r.collapsed ? "is-collapsed" : "is-expanded",
        r.firstGroup ? "is-first-group" : "",
        sel ? (S.focus === "locations" ? "selected-focus" : "selected-blur") : "",
      ].filter(Boolean).join(" ");
      const hostWarning = r.hostState === "offline" || r.hostState === "checking"
        ? `<span class="loc-mux-tag">${esc(r.hostState)}</span>`
        : "";
      let gAttn = "";
      if (r.collapsed && r.attn === 2) gAttn = `<span class="attn-dot red" title="Session needs your attention"></span>`;
      else if (r.collapsed && r.attn === 1) gAttn = `<span class="attn-dot yellow" title="Updated Session"></span>`;
      const tip = `${r.label} (${r.count} Location${r.count === 1 ? "" : "s"} · click or Space to ${r.collapsed ? "expand" : "collapse"})`;
      const rowIdx = i;
      const html = `<div class="${gCls}" role="button" aria-expanded="${!r.collapsed}" title="${esc(tip)}">
        <span class="loc-group-chev" aria-hidden="true">${GROUP_CHEV_SVG}</span>
        <span class="loc-group-name">${esc(r.label)}</span>
        ${hostWarning}
        <span class="loc-group-right">
          ${gAttn}
          <span class="loc-group-cnt">${r.count}</span>
        </span>
      </div>`;
      entries.push({
        key: r.key,
        html,
        sync: (el) => {
          const si = String(rowIdx);
          if (el.dataset.i !== si) el.dataset.i = si;
        },
      });
      continue;
    }

    const cls = [
      "loc-row",
      r.kind === "parent" ? "is-parent" : "",
      r.kind === "target" ? "is-child" : "",
      r.inGroup && !filtering ? "in-group" : "",
      sel ? (S.focus === "locations" ? "selected-focus" : "selected-blur") : "",
      marked ? "marked" : "",
    ].filter(Boolean).join(" ");

    const icon = LOC_ICONS[r.kind] || LOC_ICONS.target;
    const isRemote = !!(r.loc && r.loc.remote);
    const closedTag = r.closed ? `<span class="loc-closed-tag" title="Closed mux Location (history)">closed</span>` : "";
    const multiMux = ((S.snap && S.snap.active_muxes) || []).length > 1;
    const peerHostTag = isRemote && activeLocGroup !== "host" && r.kind === "parent" && r.loc.host
      ? `<span class="loc-mux-tag" title="Peer host: ${esc(r.loc.host)}">${esc(r.loc.host)}</span>`
      : "";
    // Text filtering flattens the tree, including folded groups. Keep the
    // backend visible on matches even when their heading is hidden.
    const showMux = filtering || (activeLocGroup !== "mux" && (isRemote || multiMux) && r.kind === "parent");
    const mux = showMux && !S.muxFilter && r.loc && locationMuxName(r.loc);
    const muxOwner = mux
      ? `<span class="loc-mux-tag" title="Multiplexer: ${esc(muxLabel(mux))}">${esc(muxLabel(mux))}</span>`
      : "";
    const lblCls = r.closed ? "c-dim" : "";

    const foldBtn = r.kind === "parent" && !filtering
      ? (r.childCount > 0
          ? `<button type="button" class="loc-fold-btn${r.collapsed ? " is-collapsed" : ""}" data-fold-i="" aria-expanded="${!r.collapsed}" aria-label="${r.collapsed ? "Expand" : "Collapse"} ${esc(r.label)}" title="${r.collapsed ? `Expand ${r.childCount} Target${r.childCount === 1 ? "" : "s"} (Space / l)` : `Collapse ${r.childCount} Target${r.childCount === 1 ? "" : "s"} (Space / h)`}">${FOLD_CHEV_SVG}</button>`
          : `<span class="loc-fold-spacer"></span>`)
      : "";
    const countTag = r.kind === "parent" && r.collapsed && r.childCount > 0 && !filtering
      ? `<button type="button" class="loc-count-tag" data-fold-i="" title="Expand ${r.childCount} collapsed Target${r.childCount === 1 ? "" : "s"}">${r.childCount}</button>`
      : "";

    let suffix = "";
    if (r.origin) suffix += `<span class="c-cyan mono" style="font-size:11px" title="Origin Target">←</span>`;
    if (r.attn === 2) suffix += `<span class="attn-dot red" title="Session needs your attention"></span>`;
    else if (r.attn === 1) suffix += `<span class="attn-dot yellow" title="Updated Session"></span>`;

    let rowTip = r.path || r.label || "";
    const hostPrefix = isRemote && r.loc.host ? `Peer ${r.loc.host} · ` : "";
    if (r.kind === "all") rowTip = "Show Sessions across all Locations";
    else if (r.kind === "live") rowTip = "Show live Sessions in active Locations";
    else if (r.kind === "none") rowTip = "Show Sessions without a mux Location";
    else if (r.kind === "parent") {
      rowTip = `${hostPrefix}${r.path} · ${r.live ? "Live Location" : "Closed Location"}${r.childCount ? ` (${r.childCount} Target${r.childCount === 1 ? "" : "s"} · Space to ${r.collapsed ? "expand" : "collapse"})` : ""}`;
    } else if (r.kind === "target") {
      rowTip = `${hostPrefix}${r.path} · ${r.live ? (r.shellOnly && !isRemote ? "Live shell Target (Enter or double-click to open)" : "Live Target (click to filter Sessions)") : "Closed Target (history)"}`;
    }

    const showMore = !S.readOnly && (r.kind === "parent" || r.kind === "target") && !!r.loc;
    const moreBtn = showMore
      ? `<button type="button" class="loc-more-btn" data-loc-act="" aria-label="Location actions" title="Location actions">⋯</button>`
      : "";
    const rowIdx = i;
    const html = `<div class="${cls}" title="${esc(rowTip)}">
      ${foldBtn}
      <span class="loc-icon">${marked ? `<span class="c-mag-b">+</span>` : icon}</span>
      <span class="loc-label ${lblCls}">${esc(mob && r.kind === "live" ? "Live Sessions" : mob && r.kind === "all" ? "All Sessions" : r.label)}</span>
      ${countTag}
      ${peerHostTag}
      ${muxOwner}
      ${closedTag}
      ${suffix ? `<span class="loc-suffix">${suffix}</span>` : ""}
      ${moreBtn}
    </div>`;
    entries.push({
      key: r.key,
      html,
      sync: (el) => {
        const si = String(rowIdx);
        if (el.dataset.i !== si) el.dataset.i = si;
        const folds = el.querySelectorAll("[data-fold-i]");
        for (let k = 0; k < folds.length; k++) {
          if (folds[k].dataset.foldI !== si) folds[k].dataset.foldI = si;
        }
        const acts = el.querySelectorAll("[data-loc-act]");
        for (let k = 0; k < acts.length; k++) {
          if (acts[k].dataset.locAct !== si) acts[k].dataset.locAct = si;
        }
      },
    });
  }

  if (!entries.length) {
    const emptyHTML = `<div class="loc-row c-dim">No matching Locations</div>`;
    if (list._lastHTML !== emptyHTML || list._keyedMap) {
      list._keyedMap = null;
      list._lastHTML = emptyHTML;
      list.innerHTML = emptyHTML;
    }
  } else {
    list._lastHTML = null;
    patchKeyedList(list, entries);
  }

  if (S.forceScrollLoc || S.locSelectedKey !== S.lastScrolledLocKey) {
    S.forceScrollLoc = false;
    S.lastScrolledLocKey = S.locSelectedKey;
    const activeEl = list._keyedMap ? list._keyedMap.get(S.locSelectedKey) : list.querySelector(`.loc-row[data-i="${idx}"]`);
    if (activeEl) scrollLocationRowIntoView(list, activeEl, idx);
  }
}


export function fitSidebarWidth() {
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

export function toggleLocations() {
  S.sidebarHidden = !S.sidebarHidden;
  if (S.sidebarHidden) {
    S.focus = "sessions";
    S.locSelectedKey = "__all__";
  }
  saveSidebarPrefs();
  recomputeAndRender();
}


export function toggleClosedHistory() {
  S.locHideClosed = !S.locHideClosed;
  S.marks.clear();
  S.visual = null;
  S.locMarks.clear();
  S.locVisualAnchor = "";
  saveSidebarPrefs();
  recomputeAndRender();
}


export function startLocationFilter() {
  S.focus = "locations";
  S.locTyping = true;
  renderLocations();
  renderNavbar();
  renderPromptAndHints();
  const inp = $("loc-filter-input");
  inp.value = S.locQuery;
  inp.focus();
}

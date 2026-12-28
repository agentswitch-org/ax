import { $, S, activeThemeProfile, ax, axVersion, esc, flash, isMobile, isSafeAuthURL, isStatelessGateway, isValidCSSColor, keyFor, profileForAppearance, randomEligibleProfiles, saveLayoutPref, systemAppearance, tildeTail } from "./state.js";
import { sessionHost } from "./client-api.js";
import { render, renderNavbar, renderSessions, rollRandomTheme, selectThemeProfile, setThemeAutoMode, setThemeRandomMode } from "./sessions.js";
import { closeModal, openColumnsModal, openHelpModal, showModal } from "./modals.js";
import { connectSSE, resetAuthClientState, showAuthGate, syncAuthHealth } from "./events.js";

const sections = { general: "General", connections: "Connections", appearance: "Appearance", about: "About" };
const paths = {
  general: "M3 7h4m4 0h10M3 17h10m4 0h4M7 5h4v4H7zM13 15h4v4h-4z",
  connections: "M4 4h16v12H4zM8 20h8m-4-4v4",
  appearance: "M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18Z",
  about: "M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18Zm0 8v5m0-9v.5",
  columns: "M3 4h18v16H3zM9 4v16m6-16v16",
  help: "M2 5h20v14H2zM6 9h.1M10 9h.1M14 9h.1M18 9h.1M6 12h.1M10 12h.1M14 12h.1M18 12h.1M8 15h8",
  next: "m9 6 6 6-6 6", external: "M6 18 18 6M7 6h11v11", check: "m4 12 5 5L20 6",
  refresh: "M20 10a8 8 0 0 0-14-3L4 10m0-6v6h6m-6 4a8 8 0 0 0 14 3l2-3m0 6v-6h-6",
  stacked: "M3 4h18v16H3zM3 10h18", side: "M3 4h18v16H3zM10 4v16",
};
function icon(name) {
  return `<svg aria-hidden="true" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="${paths[name]}"/>${name === "appearance" ? '<path fill="currentColor" d="M12 3a9 9 0 0 0 0 18Z"/>' : ""}</svg>`;
}

// The picker has no transport metadata, and may exclude archived Sessions.
// Use it for a quick first paint, never to guess a connection type or total.
function snapshotConnections() {
  const snap = S.snap || {}, peers = snap.peer_status || {};
  const list = [{ name: "local", kind: "local", status: isStatelessGateway() ? "gateway" : "online" }];
  for (const name of new Set([...(snap.hosts || []), ...Object.keys(peers)])) {
    if (!name || name === "local" || ["self", "duplicate"].includes(peers[name])) continue;
    list.push({ name, status: peers[name] || "checking" });
  }
  for (const c of list) {
    c.live_sessions = (snap.sessions || []).filter(s => (sessionHost(s) || "local") === c.name && s.state === "live").length;
  }
  return list;
}

export function openSettingsModal(initialTab = "general") {
  const tab = typeof initialTab === "string" && Object.hasOwn(sections, initialTab) ? initialTab : "general";
  const m = S.modal = {
    type: "settings", tab, connections: snapshotConnections(), checks: new Map(), scroll: {}, disclosures: new Set(),
    requests: new AbortController(), onClose() { this.requests.abort(); },
  };
  refreshSettingsConnections(m, true);
}

export async function refreshSettingsConnections(m, opening = false) {
  if (S.modal !== m) return;
  if (m.loading) { m.refreshAgain = true; return; }
  m.loading = true;
  m.loadError = false;
  // Supersede completed checks only after a successful refresh. Keep in-flight
  // checks keyed to their computer so a redraw can't cause a duplicate probe.
  const completed = new Map([...m.checks].filter(([, check]) => !check.loading));
  if (opening || m.tab === "connections") renderSettingsModal();
  try {
    const data = await ax.hosts({ signal: m.requests.signal });
    if (S.modal !== m) return;
    if (!Array.isArray(data?.connections)) throw new Error("Missing connection list");
    for (const [name, check] of m.checks) {
      const c = data.connections.find(item => item.name === name);
      if (!c || completed.get(name) === check || (check.node && c.node_id && check.node !== c.node_id) ||
          (check.kind && check.kind !== c.kind)) m.checks.delete(name);
    }
    m.connections = data.connections;
    m.connectEnabled = !!data.relay_enabled;
    m.updated = new Date().toLocaleTimeString();
  } catch {
    if (S.modal !== m) return;
    m.loadError = true;
    if (!m.updated) m.connections = snapshotConnections();
  }
  m.loading = false;
  if (m.refreshAgain) { m.refreshAgain = false; return refreshSettingsConnections(m); }
  // Don't replace a theme picker or keyboard focus when a background read finishes.
  if (m.tab === "connections" || m.tab === "about" || (isMobile() && m.tab === "general")) renderSettingsModal();
}

function checkFailure(error) {
  if (/timed? out|deadline exceeded/i.test(error)) return "The check timed out. Try again.";
  if (/not installed/i.test(error)) return "Install ax on this computer, then try again.";
  if (/invalid JSON/i.test(error)) return "AgentSwitch couldn’t read the reply. Check the installed version of ax.";
  return "No reply. Check the connection and try again.";
}

async function checkConnection(m, c) {
  if (S.modal !== m || m.checks.get(c.name)?.loading) return;
  const check = { loading: true, node: c.node_id, kind: c.kind };
  m.checks.set(c.name, check);
  renderSettingsModal();
  try {
    const res = await ax.checkHost(c.name, { signal: m.requests.signal });
    if (res?.online === true && res.host === c.name) {
      const current = m.connections.find(item => item.name === c.name);
      if (current?.node_id && res.node_id && current.node_id !== res.node_id) {
        check.error = "The computer changed. Refresh connections and try again.";
      } else {
        check.node = res.node_id || check.node;
        check.latency = res.latency_ms;
        check.os = res.os;
      }
    } else check.error = checkFailure(res?.error);
  } catch (err) {
    check.error = err.name === "TimeoutError" ? checkFailure(err.message) : "Couldn’t run the check. Try again.";
  }
  check.time = new Date();
  check.loading = false;
  // A new inventory or a different dialog supersedes this result.
  if (S.modal !== m || m.checks.get(c.name) !== check) return;
  if (m.tab === "connections" || (isMobile() && m.tab === "general")) renderSettingsModal();
}

function statusOf(c, check) {
  if (check?.error) return "Check failed";
  if (check?.time && c.status !== "stale") return "Online";
  switch (c.status) {
    case "online": return "Online";
    case "offline": return "Offline";
    case "checking": return "Waiting for status";
    case "stale": return "Incompatible version";
    default: return "Unknown";
  }
}

function computerSummary(m) {
  const computers = m.connections.filter(c => c.status !== "gateway");
  if (m.loading && !m.updated) return "Loading computers…";
  if (!computers.length) return m.loadError ? "Couldn’t load computers" : "No computers connected";
  const online = computers.filter(c => statusOf(c, m.checks.get(c.name)) === "Online").length;
  return `${online} of ${computers.length} online`;
}

function systemName(os) {
  return ({ darwin: "macOS", linux: "Linux", windows: "Windows", freebsd: "FreeBSD", android: "Android" })[os] || os;
}

function dateLabel(value) {
  if (!value || !Number.isFinite(Date.parse(value))) return "";
  return new Date(value).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}

function facts(rows) {
  return `<dl class="set-facts">${rows.filter(([, v]) => v || v === 0).map(([k, v]) =>
    `<div><dt>${esc(k)}</dt><dd>${esc(v)}</dd></div>`).join("")}</dl>`;
}

function computerRow(m, c) {
  const name = c.kind === "local" ? "This server" : c.name;
  const id = encodeURIComponent(c.name);
  const check = m.checks.get(c.name);
  const status = check?.loading ? "Checking…" : statusOf(c, check);
  const online = status === "Online";
  const details = [systemName(check?.os || c.os)];
  const showCounts = c.status === "online" && !check?.error;
  if (showCounts && Number.isInteger(c.live_sessions)) {
    details.push(`${c.live_sessions} live Session${c.live_sessions === 1 ? "" : "s"}`);
  } else if (!online && c.last_seen) details.push(`Last seen ${dateLabel(c.last_seen)}`);
  const via = { ssh: "SSH from the server", relay: `${name} connects to the server`, local: "Runs on this server", custom: "Custom command on the server" }[c.kind];
  const agents = { claude: "Claude Code", pi: "Pi", codex: "Codex", opencode: "OpenCode", grok: "Grok", agy: "Antigravity", antigravity: "Antigravity" };
  const info = facts([
    ["Connection", via], ["AgentSwitch", c.ax_version],
    ["Total Sessions", showCounts ? c.sessions : null], ["Live Locations", showCounts ? c.locations : null],
    ["Configured agents", c.harnesses?.map(h => Object.hasOwn(agents, h) ? agents[h] : h).join(", ")],
    ["Connected since", dateLabel(c.connected_at)], ["Last seen", online && dateLabel(c.last_seen)],
    ["Last check", dateLabel(check?.time)],
  ]);
  const tag = online ? "ok" : check?.error || ["offline", "stale"].includes(c.status) ? "err" : "";
  const action = check?.error ? "Retry" : "Check";
  const result = check?.time && !check.error ? (check.latency > 0 ? `${check.latency} ms` : "Checked") : "";
  return `<div class="conn-row">
    <details id="conn-${esc(id)}">
      <summary id="conn-info-${esc(id)}">${icon("next")}<span class="set-text"><strong>${esc(name)}</strong><span>${esc(details.filter(Boolean).join(" · "))}</span></span>
        <span class="conn-status ${tag}" role="status">${status}${result ? `<small>${esc(result)}</small>` : ""}</span>
        ${check?.error ? `<span class="set-error" role="alert">${esc(check.error)}</span>` : ""}
      </summary>
      ${m.updated ? info : `<div class="set-note">${m.loading ? "Loading details…" : "Refresh to load details."}</div>`}
    </details>
    <button type="button" id="conn-check-${esc(id)}" class="term-btn ghost" data-check-host="${esc(c.name)}" aria-label="${action} connection to ${esc(name)}" aria-disabled="${!!check?.loading}" aria-busy="${!!check?.loading}">${check?.loading ? '<span class="ax-busy"></span>' : action}</button>
  </div>`;
}

function connectionSetup(m) {
  if (!m.updated) return "";
  const origin = ["localhost", "127.0.0.1", "[::1]"].includes(window.location.hostname) ? "https://your-server" : window.location.origin;
  const cmd = `ax connect ${origin} --name laptop --token-file ~/.config/ax/peer.token`;
  return `<details class="set-more" id="set-setup"><summary id="set-setup-heading">${icon("next")}Add a computer</summary>
    ${m.connectEnabled ? `<div class="set-setup-row"><strong>From the new computer</strong><button type="button" class="term-btn ghost" id="set-copy-connect">Copy command</button></div>
      <p>Use the name and token assigned to this computer. Replace <code>laptop</code> and the token file path in this example.</p>
      <code class="conn-cmd" id="set-connect-cmd">${esc(cmd)}</code>` : ""}
    <strong>From the server with SSH</strong>
    <p>Install <code>ax</code> on the new computer. In the server’s <code>config.toml</code>, add a <code>[[host]]</code> entry with its name and SSH command.</p>
  </details>`;
}

function connectionsPane(m) {
  const list = m.connections.filter(c => c.status !== "gateway");
  return `<div class="set-heading"><span class="set-text" role="status"><strong>${computerSummary(m)}</strong>
      ${m.updated ? `<span>Updated ${esc(m.updated)}</span>` : ""}</span>
    <button type="button" class="term-btn ghost" id="set-conn-refresh" aria-disabled="${!!m.loading}" aria-busy="${!!m.loading}">${m.loading ? '<span class="ax-busy"></span>Refreshing…' : icon("refresh") + "Refresh"}</button></div>
    ${m.loadError ? `<div class="set-error" role="alert">Couldn’t update connections. ${list.length ? "Showing the last known status. " : ""}Try Refresh.</div>` : ""}
    ${list.map(c => computerRow(m, c)).join("")}${connectionSetup(m)}`;
}

function linkRow(id, glyph, title, sub = "", key = "", tab = "") {
  return `<button type="button" class="set-row" id="${id}"${tab ? ` data-set-tab="${tab}"` : ""}>${icon(glyph)}
    <span class="set-text"><strong>${title}</strong>${sub ? `<span>${esc(sub)}</span>` : ""}</span>
    ${key ? `<kbd class="kbd">${esc(key)}</kbd>` : ""}${icon("next")}</button>`;
}

function accountSection(m) {
  if (!S.authRequired) return "";
  const { provider, subject } = S.authIdentity || {};
  const method = { password: "Password", header: "Signed in through your server", oidc: "Single sign-on" }[provider];
  const name = provider === "token" ? "Signed in with a token" : subject || "Signed in";
  return `<h3>Account</h3><div class="set-row"><span class="set-text"><strong>${esc(name)}</strong>
    ${method ? `<span>${esc(method)}</span>` : ""}</span>
    ${S.canLogout ? `<button type="button" class="term-btn ghost ghost-danger" id="set-logout-btn" aria-disabled="${!!m.signingOut}">${m.signingOut ? "Signing out…" : "Sign out"}</button>` : ""}</div>`;
}

function generalPane(m) {
  const mobile = isMobile();
  const theme = activeThemeProfile();
  const current = theme?.name || theme?.id || (S.theme === "light" ? "Light" : "Dark");
  const mode = [S.themeAuto && "System", S.themeRandom && "Random", current].filter(Boolean).join(" · ");
  const layout = (value, glyph, label) => `<button type="button" id="set-layout-${glyph}" data-layout="${value}" aria-pressed="${S.layout === value}"${S.readOnly ? " disabled" : ""}>${icon(glyph)}${label}</button>`;
  return `${mobile ? linkRow("set-jump-conns", "connections", "Connections", computerSummary(m), "", "connections") +
      linkRow("set-jump-appearance", "appearance", "Appearance", mode, "", "appearance") :
    `<h3>Picker layout</h3><div class="set-layout" role="group" aria-label="Picker layout">${layout("stacked", "stacked", "Stacked")}${layout("side-by-side", "side", "Side by side")}</div>
      ${S.readOnly ? '<div class="set-note">Layout is read-only.</div>' : ""}
      ${linkRow("set-open-cols", "columns", "Session columns", "", keyFor("columns", "\\"))}`}
    ${linkRow("set-open-help", "help", "Keyboard shortcuts", "", mobile ? "" : keyFor("help", "?"))}
    ${mobile ? linkRow("set-jump-about", "about", "About AgentSwitch", axVersion(), "", "about") : ""}
    ${accountSection(m)}`;
}

function swatches(profile) {
  const c = profile?.colors || {};
  return `<span class="theme-swatches" aria-hidden="true">${[c.bg, c.surface_1, c.accent, c.fg].filter(isValidCSSColor).map(v => `<i style="background:${esc(v)}"></i>`).join("")}</span>`;
}
function themeSwitch(id, title, enabled) {
  return `<button type="button" id="set-theme-${id}" class="set-row" role="switch" aria-checked="${enabled}"><strong>${title}</strong>
    <span class="ns-switch${enabled ? " on" : ""}"><span class="ns-toggle-pill"></span></span></button>`;
}
function appearancePane() {
  const { profiles = [], themes_dir } = S.webTheme || {};
  const current = activeThemeProfile();
  const name = p => esc((p.name || p.id) + (p.built_in ? "" : " (custom)"));
  const choices = ["dark", "light"].map(mode => {
    const label = mode === "dark" ? "Dark" : "Light";
    const group = profiles.filter(p => p.appearance === mode);
    if (!group.length) return "";
    if (S.themeAuto) {
      const chosen = profileForAppearance(mode === "dark" ? S.themeDark : S.themeLight, mode, profiles);
      return `<label class="theme-auto-row"><strong>${label}</strong>${swatches(chosen)}
        <select class="theme-auto-select" id="set-theme-${mode}" aria-label="${label} theme">${group.map(p => `<option value="${esc(p.id)}"${chosen.id === p.id ? " selected" : ""}>${name(p)}</option>`).join("")}</select></label>`;
    }
    return `<h3>${label}</h3><div class="theme-grid">${group.map(p => {
      const selected = p.id === current?.id;
      return `<button type="button" class="theme-card" id="theme-${esc(p.id)}" data-theme-id="${esc(p.id)}" aria-pressed="${selected}">
        ${swatches(p)}<span>${name(p)}</span>${selected ? icon("check") : ""}</button>`;
    }).join("")}</div>`;
  }).join("");
  return `${themeSwitch("auto", "Match device appearance", S.themeAuto)}
    ${themeSwitch("random", "Random theme on reload", S.themeRandom)}
    ${!current ? '<p class="set-note">No themes available.</p>' : S.themeRandom ?
      `<h3>Current theme</h3><div class="set-row">${swatches(current)}<strong>${name(current)}</strong>
       ${randomEligibleProfiles().length > 1 ? `<button type="button" class="term-btn ghost" id="set-theme-roll">Shuffle</button>` : ""}</div>` :
      (S.themeAuto ? `<h3>Device is in ${systemAppearance()} mode</h3>` : "") + choices}
    ${themes_dir ? `<details class="set-more" id="set-custom"><summary id="set-custom-heading">${icon("next")}Custom themes</summary>
      <p>Save theme files ending in <code>.toml</code> in this folder on the server:</p><code class="conn-cmd">${esc(tildeTail(themes_dir, 0))}</code></details>` : ""}`;
}

function aboutPane(m) {
  const server = m.connections.find(c => c.kind === "local");
  const repo = "https://github.com/agentswitch-org/ax";
  const link = (label, href) => `<a class="set-row" href="${href}" target="_blank" rel="noopener noreferrer">${label}${icon("external")}</a>`;
  return `<div class="set-brand"><img alt="" width="44" height="44" src="${esc(new URL("../icon.svg", import.meta.url).href)}">
    <div class="set-text"><strong>AgentSwitch</strong><span>${esc(axVersion())}</span></div></div>
    ${facts([["Server", window.location.host], ["Operating system", systemName(server?.os)],
      ["Update", S.updateNotice?.message || ""],
      ["Session access", S.readOnly ? "Read only" : "View and manage"], ["Where Sessions run", server?.status === "gateway" ? "On other computers" : ""]])}
    ${link("agentswitch.org", "https://agentswitch.org")}${link("Source on GitHub", repo)}${link("MIT License", `${repo}/blob/master/LICENSE`)}`;
}

async function signOut(m) {
  if (m.signingOut) return;
  m.signingOut = true;
  renderSettingsModal();
  try {
    const res = await ax.logout({ progress: "Signing out…" });
    if (res?.logout_url && isSafeAuthURL(res.logout_url)) {
      resetAuthClientState();
      S.authIdentity = null;
      location.assign(res.logout_url);
      return;
    }
    const h = await ax.health({ progress: "Checking sign-out…" });
    S.authMethods = h.auth_methods || S.authMethods;
    if (!h.authenticated) {
      S.authRequired = !!h.auth_required;
      S.canLogout = !!h.can_logout;
      showAuthGate(S.authMethods);
      return;
    }
    const changed = syncAuthHealth(h);
    if (changed) {
      if (h.boot_id) S.bootId = h.boot_id;
      renderNavbar();
      renderSessions();
      if (!document.hidden) connectSSE();
      flash("Signed in under a different account.", true);
      return;
    }
    flash("You’re still signed in through your browser or server.", true);
  } catch (err) {
    flash(err.message, true);
  } finally {
    m.signingOut = false;
    if (S.modal === m) renderSettingsModal();
  }
}

export function renderSettingsModal() {
  const m = S.modal;
  if (m?.type !== "settings") return;
  const bd = $("modal-backdrop");
  const mobile = isMobile();
  const oldPane = bd.querySelector(".set-pane");
  if (oldPane) m.scroll[oldPane.dataset.tab] = oldPane.scrollTop;
  for (const details of bd.querySelectorAll(".set-pane details")) {
    if (details.open) m.disclosures.add(details.id); else m.disclosures.delete(details.id);
  }
  const nav = mobile ? "" : `<nav class="set-nav" aria-label="Settings">${Object.entries(sections).map(([id, title]) =>
    `<button type="button" id="set-tab-${id}" data-set-tab="${id}"${m.tab === id ? ' aria-current="page"' : ""}>${icon(id)}${title}</button>`).join("")}</nav>`;
  const pane = { general: generalPane, connections: connectionsPane, appearance: appearancePane, about: aboutPane }[m.tab];
  const title = sections[m.tab];
  const body = `<div class="set-shell">${nav}<section class="set-pane" data-tab="${m.tab}" aria-label="${title}">
    ${mobile ? "" : `<h2>${title}</h2>`}${pane(m)}</section></div>`;
  const nested = mobile && m.tab !== "general";
  const onBack = nested ? () => {
    const tab = m.tab;
    m.tab = "general";
    renderSettingsModal();
    $(tab === "connections" ? "set-jump-conns" : `set-jump-${tab}`)?.focus({ preventScroll: true });
  } : null;
  showModal(nested ? title : "Settings", "", body, "", 744, "", { hideVersion: true, onBack, backLabel: "Settings" });
  for (const el of bd.querySelectorAll(".set-pane details")) el.open = m.disclosures.has(el.id);
  const paneEl = bd.querySelector(".set-pane");
  paneEl.scrollTop = m.scroll[m.tab] || 0;
  bd.querySelector(".set-shell").addEventListener("click", async e => {
    const disclosure = e.target.closest("summary")?.parentElement;
    if (disclosure) {
      // Reveal new content without scrolling the rest of the app or jumping on refresh.
      requestAnimationFrame(() => {
        if (!disclosure.isConnected || !disclosure.open) return;
        const rect = disclosure.getBoundingClientRect(), view = paneEl.getBoundingClientRect();
        paneEl.scrollTop += Math.max(0, Math.min(rect.bottom - view.bottom, rect.top - view.top));
      });
      return;
    }
    const btn = e.target.closest("button");
    if (!btn || btn.getAttribute("aria-disabled") === "true" || S.modal !== m) return;
    const { setTab, layout, checkHost, themeId } = btn.dataset;
    const childOptions = { onBack: () => openSettingsModal(), backLabel: "Settings" };
    if (setTab) {
      if (m.tab === setTab) return;
      m.tab = setTab;
    } else if (checkHost) {
      const c = m.connections.find(item => item.name === checkHost);
      if (c) return checkConnection(m, c);
    } else if (layout) {
      if (S.readOnly || S.layout === layout) return;
      S.layout = layout;
      saveLayoutPref();
      render();
    } else if (themeId) selectThemeProfile(themeId, !S.readOnly);
    else switch (btn.id) {
      case "set-theme-auto": setThemeAutoMode(!S.themeAuto, {}, !S.readOnly); break;
      case "set-theme-random": setThemeRandomMode(!S.themeRandom, !S.readOnly); break;
      case "set-theme-roll": rollRandomTheme(); break;
      case "set-conn-refresh": return refreshSettingsConnections(m);
      case "set-logout-btn": return signOut(m);
      case "set-open-cols": m.requests.abort(); return openColumnsModal(childOptions);
      case "set-open-help": m.requests.abort(); return openHelpModal(childOptions);
      case "set-copy-connect":
        try {
          await navigator.clipboard.writeText($("set-connect-cmd").textContent);
          flash("Command copied");
        } catch { flash("Select the command text to copy it.", true); }
        return;
      default: return;
    }
    renderSettingsModal();
  });
  for (const mode of ["dark", "light"]) {
    $(`set-theme-${mode}`)?.addEventListener("change", e => {
      setThemeAutoMode(true, { [mode + "Id"]: e.target.value }, !S.readOnly);
      renderSettingsModal();
    });
  }
}

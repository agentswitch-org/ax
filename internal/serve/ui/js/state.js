import { showAuthGate } from "./events.js";
import { runAction } from "./actions.js";
import { createClient, thumbnailURL } from "./client.js";
import { SessionError, canPinRunInput, matchesInspection, requestID, requiresPinnedRunInput, sessionHost, sessionID, sessionKey } from "./client-api.js";
import { isStopped, sessionAllows } from "./client-session.js";

export const ax = createClient({ track: runAction, unauthorized: () => showAuthGate(S.authMethods), webClientID });

export const $ = (id) => document.getElementById(id);

export const COL_REGISTRY = [];
export const COL_BY_KEY = Object.create(null);

export function applyColumnRegistry(registry) {
  if (!Array.isArray(registry) || !registry.length) return;
  COL_REGISTRY.splice(0, COL_REGISTRY.length, ...registry);
  for (const k of Object.keys(COL_BY_KEY)) delete COL_BY_KEY[k];
  for (const c of COL_REGISTRY) COL_BY_KEY[c.key] = c;
}

export function yoloIconSVG(cls = "yolo-svg") {
  return `<svg class="${cls}" viewBox="0 0 24 24" fill="currentColor" aria-hidden="true"><path fill-rule="evenodd" d="M12 2.2C8.2 2.2 5.4 4.8 5.4 8.3c0 1.9.8 3.4 2 4.3v1.9c0 .7.5 1.2 1.2 1.2h.9v-1.6h1v1.6h1v-1.6h1v1.6h1v-1.6h1v1.6h.9c.7 0 1.2-.5 1.2-1.2v-1.9c1.2-.9 2-2.4 2-4.3 0-3.5-2.8-6.1-6.6-6.1zM9.3 10.6a1.45 1.45 0 1 1 0-2.9 1.45 1.45 0 0 1 0 2.9zm5.4 0a1.45 1.45 0 1 1 0-2.9 1.45 1.45 0 0 1 0 2.9zM12 10.9l-1 1.8h2l-1-1.8z"/><path d="M5.2 16.4L18.8 20.6M18.8 16.4L5.2 20.6" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round"/><circle cx="4.4" cy="15.6" r="1.15"/><circle cx="4" cy="17.1" r="1.15"/><circle cx="19.6" cy="19.9" r="1.15"/><circle cx="20" cy="21.4" r="1.15"/><circle cx="19.6" cy="15.6" r="1.15"/><circle cx="20" cy="17.1" r="1.15"/><circle cx="4.4" cy="19.9" r="1.15"/><circle cx="4" cy="21.4" r="1.15"/></svg>`;
}

export const DEFAULT_KEYS = {
  locations: ["B"], focus_locations: ["H"], go_to_target: ["L"], layout: ["|"], reset_view: ["ctrl-r"],
  down: ["j"], up: ["k"], top: ["g"], bottom: ["G"], half_down: ["d"], half_up: ["u"],
  preview_down: ["J"], preview_up: ["K"], preview_half_down: ["ctrl-d"], preview_half_up: ["ctrl-u"],
  preview_top: ["ctrl-g"], preview_bottom: ["ctrl-e"], next_match: ["n"], prev_match: ["N"],
  col_prev: ["h", "left"], col_next: ["l", "right"], sort: ["s"], col_expand: ["z"],
  col_narrow: ["["], col_widen: ["]"], scope: ["t"], machines: ["m"], group_by: ["b"], columns: ["\\"],
  fold: ["space"], collapse_all: ["-"], expand_all: ["="], filter: ["i"], filter_col: ["I"],
  yank: ["y"], search: ["/"], mark: ["V"], visual: ["v"], label: ["T"], rename: ["R"],
  toggle_archived: ["D"], move: ["M"], toggle_closed: ["o"], toggle_panes: ["p"], mux_filter: ["X"], open_target: ["O"],
  open_args: ["E"], kill: ["x"], permissions: ["Y"], fork: ["F"], restore: ["r"], new: ["c"], new_args: ["C"],
  quit: ["q"], help: ["?"],
};

export const STATE_CYCLE = [
  "All", "Live", "Needs you", "Working", "Idle",
  "All + subagents", "Live + subagents", "Subagents", "Archived",
];
export function stateLabel(state) {
  if (state === "All") return "Top-level";
  if (state === "Live") return "Live top-level";
  return state || "Top-level";
}
export const GROUP_CYCLE = [
  "none", "host", "dir", "harness", "location", "model", "run", "state",
  "status", "lifecycle", "activity", "effort", "yolo", "archived",
];
export function canonicalGroupBy(g) {
  const v = String(g || "").trim();
  if (!v) return "none";
  const low = v.toLowerCase();
  if (low === "none") return "none";
  if (low === "win" || low === "location") return "location";
  if (low === "group" || low === "run") return "run";
  if (v.startsWith("tag:") && v.length > 4) return v;
  return low;
}
const GROUP_LABELS = {
  none: "None", dir: "Directory", host: "Host", harness: "Harness", location: "Location",
  mux: "Client", model: "Model", run: "Run", state: "State", status: "Status",
  lifecycle: "Lifecycle", activity: "Activity", effort: "Effort", yolo: "YOLO", archived: "Archived",
};
export function groupLabel(g) {
  const c = canonicalGroupBy(g);
  if (c.startsWith("tag:")) return "Tag: " + c.slice(4);
  return GROUP_LABELS[c] || g || "None";
}
export const SPINNER = ["⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"];

function storageKey(key) {
  return installedApp && key.startsWith("ax_ui_") ? `standalone:${key}` : key;
}

function readStore(key, fallback = "") {
  try { return localStorage.getItem(storageKey(key)) ?? fallback; } catch { return fallback; }
}

function writeStore(key, val) {
  try { localStorage.setItem(storageKey(key), val); } catch {}
}

// Attribution only. Do not reuse login, draft or request identifiers.
let installation;
function webClientID() {
  if (installation) return installation;
  const key = "ax_ui_client_id";
  const saved = readStore(key);
  if (/^[0-9a-f]{32}$/.test(saved)) return installation = saved;
  if (!globalThis.crypto?.getRandomValues) return undefined;
  installation = requestID();
  writeStore(key, installation);
  return installation;
}

// Home-screen apps can share origin storage with a browser tab. Keep an explicit
// choice separate from the last server defaults cached by that tab.
export const installedApp = typeof window !== "undefined" &&
  (window.navigator?.standalone || window.matchMedia?.("(display-mode: standalone)").matches);
let deviceTheme = null;
if (installedApp) {
  try {
    const saved = JSON.parse(readStore("ax_app_theme", "null"));
    if (typeof saved?.themeId === "string" && saved.themeId) deviceTheme = saved;
  } catch { /* Ignore incomplete or invalid storage. */ }
}

export const MOBILE_MQ = (typeof window !== "undefined" && typeof window.matchMedia === "function")
  ? window.matchMedia("(max-width: 768px), (max-height: 520px) and (pointer: coarse) and (max-width: 1024px)")
  : { matches: false, addEventListener() {} };
export const isMobile = () => MOBILE_MQ.matches;

export function initialStateFilter(snap) {
  if (isMobile()) return "Live + subagents";
  return snap?.default_location === "all" ? "All" : "All + subagents";
}

export const S = {
  authEpoch: 0,
  snap: null,
  snapGen: 0,
  archiveRequested: false,
  archiveLoaded: false,
  archiveEdits: new Map(),
  snapshotError: "",
  pickerPosition: null,
  readOnly: false,
  terminalEnabled: false,
  relayTerminalEnabled: false,
  bootId: "",
  wasConnected: false,
  conn: "connecting",
  es: null,
  frame: 0,
  theme: deviceTheme?.theme || readStore("ax_ui_theme", "dark") || "dark",
  themeId: deviceTheme?.themeId || readStore("ax_ui_theme_id") || readStore("ax_ui_theme", "dark") || "dark",
  themeAuto: deviceTheme ? !!deviceTheme.themeAuto : readStore("ax_ui_theme_auto") === "1",
  themeRandom: deviceTheme ? !!deviceTheme.themeRandom : readStore("ax_ui_theme_random") === "1",
  randomThemeId: "",
  themeDark: deviceTheme?.themeDark || readStore("ax_ui_theme_dark") || readStore("ax_ui_last_dark") || "dark",
  themeLight: deviceTheme?.themeLight || readStore("ax_ui_theme_light") || readStore("ax_ui_last_light") || "light",
  muxFilter: "", // "" = all active muxes, or specific mux name

  // Multi-pane Mux Target state (Pretty / PTY panes)
  target: null, // { layout, activePaneId, paneModes, paneTurns, ptyMap, tileEls, prefix, prefixTimer, resizeUntil, pollTimer, layoutRefreshing, dormantSession }
  navGen: 0,
  lastEntered: null,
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
  columns: [],
  colOrder: [],
  colWidths: {},
  colSnapPrev: {},
  selCol: 0,
  sortColKey: "age",
  sortDesc: true,
  prefsSig: "",
  prefsPending: 0,
  prefsInFlight: false,
  webTheme: null,
  webThemeSig: "",

  // Locations state
  locRows: [],
  restorePlan: null,
  restorePlanAt: 0,
  restorePlanInFlight: false,
  allLocRows: [],
  locSelectedKey: "__live__",
  locHideClosed: false,
  hideNonAgentPanes: false,
  locDesc: false,
  locGroupBy: "none",
  locQuery: "",
  locTyping: false,
  locMarks: new Set(),
  locVisualAnchor: "",
  locCollapsed: new Set(),

  // Sessions state
  rows: [], // { kind: "group", ... } | { kind: "session", s, historyDim }
  cursor: 0,
  selectedSessionKey: "",
  ackedAt: Object.create(null),
  lastScrolledCursor: -1,
  lastScrolledRowKey: "",
  forceScrollCursor: false,
  lastScrolledLocKey: "",
  forceScrollLoc: false,
  lastSessClick: { key: "", at: 0 },
  lastLocClick: { key: "", at: 0 },
  pointerDown: false,
  pointerHoldUntil: 0,
  pendingRecompute: false,
  pendingRecomputeTimer: null,
  stateFilter: initialStateFilter(),
  hiddenWorkerCount: 0,
  hostFilter: "",
  groupBy: "none",
  collapsedGroups: new Set(),
  marks: new Set(),
  visual: null,

  // Filter / Content Search
  mode: "normal", // "normal" | "filter" | "filter_col" | "search"
  committedMode: "", // "" | "filter" | "filter_col" | "search"
  mobSearchMode: "filter",
  mobSelectMode: false,
  authRequired: false,
  authIdentity: null,
  canLogout: false,
  updateNotice: null,
  filterColKey: "",
  query: "",
  searchHits: null,
  searchTimer: null,
  searchSeq: 0,
  searchPending: false,
  searchError: "",
  keysFromServer: false,

  // Preview & matches
  previewKey: "",
  previewTurns: [],
  previewOutbox: [],
  previewDrafts: new Map(),
  previewLoading: false,
  previewError: "",
  matchIdx: -1,
  sendOpen: false,

  // Transient toast / notice
  flashText: "",
  flashIsErr: false,
  flashTimer: null,
  yoloPending: Object.create(null),

  // Active modal
  modal: null, // { type, ... }

  // Resolved keymap (normKey -> action)
  keyToAction: {},
  actionToKeys: {},
};

export const COLOR_SCHEME_MQ = (typeof window !== "undefined" && typeof window.matchMedia === "function")
  ? window.matchMedia("(prefers-color-scheme: light)")
  : { matches: false, addEventListener() {} };
export const systemAppearance = () => (COLOR_SCHEME_MQ.matches ? "light" : "dark");

export function profileForAppearance(wantId, appearance, profiles = S.webTheme?.profiles || []) {
  if (!profiles.length) return null;
  const wantLight = appearance === "light";
  return profiles.find((p) => p.id === wantId && (p.appearance === "light") === wantLight)
    || profiles.find((p) => p.id === (wantLight ? "light" : "dark") && (p.appearance === "light") === wantLight)
    || profiles.find((p) => (p.appearance === "light") === wantLight)
    || profiles[0];
}

export function randomEligibleProfiles(profiles = S.webTheme?.profiles || [], matchSystem = S.themeAuto) {
  if (!Array.isArray(profiles) || !profiles.length) return [];
  const valid = profiles.filter(Boolean);
  if (!valid.length) return [];
  if (matchSystem) {
    const wantLight = systemAppearance() === "light";
    const builtInMatched = valid.filter((p) => p.built_in && (p.appearance === "light") === wantLight);
    if (builtInMatched.length) return builtInMatched;
    const anyMatched = valid.filter((p) => (p.appearance === "light") === wantLight);
    if (anyMatched.length) return anyMatched;
  }
  const builtIn = valid.filter((p) => p.built_in);
  return builtIn.length ? builtIn : valid;
}

export function pickRandomBuiltInTheme(profiles = S.webTheme?.profiles || [], excludeId = "", matchSystem = S.themeAuto) {
  const pool = randomEligibleProfiles(profiles, matchSystem);
  if (!pool.length) return null;
  const avoid = excludeId || readStore("ax_ui_last_random", "");
  const filtered = pool.length > 1 && avoid ? pool.filter((p) => p.id !== avoid) : pool;
  const list = filtered.length ? filtered : pool;
  const chosen = list[Math.floor(Math.random() * list.length)];
  if (chosen) {
    S.randomThemeId = chosen.id;
    writeStore("ax_ui_last_random", chosen.id);
  }
  return chosen || null;
}

export function activeThemeProfile() {
  const profiles = S.webTheme?.profiles || [];
  if (!profiles.length) return null;
  if (S.themeRandom) {
    const pool = randomEligibleProfiles(profiles, S.themeAuto);
    let prof = S.randomThemeId ? pool.find((p) => p.id === S.randomThemeId) : null;
    if (!prof) prof = pickRandomBuiltInTheme(profiles, "", S.themeAuto);
    if (prof) return prof;
  }
  if (S.themeAuto) {
    const mode = systemAppearance();
    return profileForAppearance(mode === "light" ? S.themeLight : S.themeDark, mode, profiles);
  }
  return profiles.find((p) => p.id === S.themeId)
    || profiles.find((p) => p.id === S.webTheme?.active)
    || profiles[0];
}

export function syncThemeMeta(prof = activeThemeProfile()) {
  const meta = $("meta-theme-color");
  if (!meta) return;
  const fallback = S.theme === "light" ? "#f3f5f8" : "#161920";
  const c = prof?.colors?.surface_1;
  meta.setAttribute("content", isValidCSSColor(c) ? c : fallback);
}

const HEX_COLOR_RE = /^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$/;
const RGBA_COLOR_RE = /^rgba?\(\s*(\d{1,3})\s*,\s*(\d{1,3})\s*,\s*(\d{1,3})(?:\s*,\s*(0|1|0?\.\d+|1\.0+))?\s*\)$/;

export function isValidCSSColor(raw) {
  if (typeof raw !== "string") return false;
  const v = raw.trim();
  if (!v || v.length > 64) return false;
  if (HEX_COLOR_RE.test(v)) return true;
  const m = v.match(RGBA_COLOR_RE);
  if (!m) return false;
  const r = Number(m[1]), g = Number(m[2]), b = Number(m[3]);
  if (r > 255 || g > 255 || b > 255) return false;
  if (m[4] === undefined) return !v.startsWith("rgba(");
  return v.startsWith("rgba(") && Number(m[4]) >= 0 && Number(m[4]) <= 1;
}

export function parseRGB(raw) {
  const s = String(raw || "").trim();
  if (!s) return null;
  if (s.startsWith("#")) {
    const h = s.slice(1);
    if (/^[0-9a-f]{3,4}$/i.test(h)) {
      const ch = (i) => parseInt(h[i] + h[i], 16);
      return [ch(0), ch(1), ch(2), h.length === 4 ? ch(3) / 255 : 1];
    }
    if (/^[0-9a-f]{6}(?:[0-9a-f]{2})?$/i.test(h)) {
      const ch = (i) => parseInt(h.slice(i, i + 2), 16);
      return [ch(0), ch(2), ch(4), h.length === 8 ? ch(6) / 255 : 1];
    }
    return null;
  }
  const m = s.match(/^rgba?\(\s*(\d+(?:\.\d+)?)\s*[\s,]\s*(\d+(?:\.\d+)?)\s*[\s,]\s*(\d+(?:\.\d+)?)(?:\s*[,/]\s*(\d*(?:\.\d+)?%?))?\s*\)$/i);
  if (!m) return null;
  const clamp = (v, hi = 255) => Math.max(0, Math.min(hi, v));
  let a = 1;
  if (m[4]) {
    a = m[4].endsWith("%") ? parseFloat(m[4]) / 100 : parseFloat(m[4]);
    a = Number.isFinite(a) ? clamp(a, 1) : 1;
  }
  return [clamp(Math.round(Number(m[1]))), clamp(Math.round(Number(m[2]))), clamp(Math.round(Number(m[3]))), a];
}

export function luminance(raw) {
  const rgb = parseRGB(raw);
  if (!rgb) return 0.5;
  const lin = (c) => {
    const n = c / 255;
    return n <= 0.03928 ? n / 12.92 : ((n + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * lin(rgb[0]) + 0.7152 * lin(rgb[1]) + 0.0722 * lin(rgb[2]);
}

const SOFT_MIX_SPECS = [
  ["cyan", "--cyan-soft", "24%", "14%"],
  ["green", "--green-soft", "10%", "13%"],
  ["red", "--red-soft", "9%", "13%"],
  ["yellow", "--yellow-soft", "10%", "13%"],
  ["magenta", "--magenta-soft", "10%", "14%"],
];

export function applyThemeProfile(profile, tokens = null) {
  if (!profile || !profile.colors) return;
  const isLight = profile.appearance === "light";
  S.theme = isLight ? "light" : "dark";
  if (!S.themeAuto && !S.themeRandom) {
    S.themeId = profile.id;
    writeStore("ax_ui_theme_id", S.themeId);
  }
  writeStore("ax_ui_theme", S.theme);
  if (typeof document !== "undefined" && document.documentElement) {
    if (isLight) document.documentElement.setAttribute("data-theme", "light");
    else document.documentElement.removeAttribute("data-theme");
  }
  if (typeof document === "undefined" || !document.head) {
    syncThemeMeta();
    return;
  }
  const specList = Array.isArray(tokens) && tokens.length ? tokens : (S.webTheme?.tokens || []);
  const keyToVar = new Map();
  for (const t of specList) {
    if (t && t.key && t.css_var && /^--[a-z0-9-]+$/.test(t.css_var)) {
      keyToVar.set(t.key, t.css_var);
    }
  }
  const colors = profile.colors;
  const valid = (k) => colors[k] && isValidCSSColor(colors[k]);
  const lines = [];
  for (const [k, raw] of Object.entries(colors)) {
    const cssVar = keyToVar.get(k);
    if (cssVar && isValidCSSColor(raw)) lines.push(`  ${cssVar}: ${raw.trim()};`);
  }
  if (valid("accent")) {
    const darkAccent = luminance(colors.accent) < 0.35;
    lines.push(
      `  --accent-soft: color-mix(in srgb, var(--accent) ${isLight ? (darkAccent ? "12%" : "24%") : "11%"}, transparent);`,
      `  --row-sel: color-mix(in srgb, var(--accent) ${isLight ? (darkAccent ? "9%" : "15%") : "7.5%"}, transparent);`,
      `  --hl-focus-bg: color-mix(in srgb, var(--accent) ${isLight ? (darkAccent ? "14%" : "24%") : "11%"}, transparent);`,
    );
    if (isLight) lines.push(`  --accent-border: color-mix(in srgb, var(--accent) 76%, #000000);`);
  }
  for (const [k, outVar, refVar] of [["border_focus", "--hl-focus-rail", "--border-focus"], ["bright", "--hl-focus-fg", "--bright"], ["fg", "--hl-blur-fg", "--fg"]]) {
    if (valid(k)) lines.push(`  ${outVar}: var(${refVar});`);
  }
  for (const [k, outVar, lightPct, darkPct] of SOFT_MIX_SPECS) {
    if (valid(k)) lines.push(`  ${outVar}: color-mix(in srgb, var(--${k}) ${isLight ? lightPct : darkPct}, transparent);`);
  }
  if (valid("yellow")) {
    lines.push(`  --bright-yellow: ${isLight ? "var(--yellow)" : "color-mix(in srgb, var(--yellow) 84%, #ffffff)"};`);
  }
  if (valid("magenta")) {
    lines.push(`  --hl-mark-bg: color-mix(in srgb, var(--magenta) ${isLight ? "10%" : "15%"}, transparent);`);
  }
  const selector = isLight ? `html[data-theme="light"]` : `:root`;
  const css = lines.length ? `${selector} {\n${lines.join("\n")}\n}\n` : "";
  let styleEl = document.getElementById("ax-palette-style");
  if (!styleEl) {
    styleEl = document.createElement("style");
    styleEl.id = "ax-palette-style";
    document.head.appendChild(styleEl);
  }
  if (styleEl.textContent !== css) styleEl.textContent = css;
  syncThemeMeta(profile);
}

export function applyResolvedTheme(tokens = null) {
  const prof = activeThemeProfile();
  if (prof) {
    applyThemeProfile(prof, tokens || S.webTheme?.tokens);
    return prof;
  }
  const isLight = S.themeAuto ? systemAppearance() === "light" : S.theme === "light";
  S.theme = isLight ? "light" : "dark";
  writeStore("ax_ui_theme", S.theme);
  if (typeof document !== "undefined" && document.documentElement) {
    if (isLight) document.documentElement.setAttribute("data-theme", "light");
    else document.documentElement.removeAttribute("data-theme");
  }
  syncThemeMeta();
  return null;
}

export function saveWebThemePref(persist = true) {
  if (installedApp) {
    const { theme, themeId, themeAuto, themeRandom, themeDark, themeLight } = S;
    // Save synchronously: iOS can suspend the app before the PATCH finishes.
    // Cache only the chosen palette for startup, never the entire snapshot.
    const profile = activeThemeProfile();
    deviceTheme = { theme, themeId, themeAuto, themeRandom, themeDark, themeLight,
      palette: profile && { id: profile.id, appearance: profile.appearance, colors: profile.colors },
      tokens: S.webTheme?.tokens };
    writeStore("ax_app_theme", JSON.stringify(deviceTheme));
  }
  writeStore("ax_ui_theme_auto", S.themeAuto ? "1" : "0");
  writeStore("ax_ui_theme_random", S.themeRandom ? "1" : "0");
  writeStore("ax_ui_theme_dark", S.themeDark || "dark");
  writeStore("ax_ui_theme_light", S.themeLight || "light");
  writeStore("ax_ui_theme_id", S.themeId || "dark");
  writeStore("ax_ui_theme", S.theme || "dark");
  if (S.readOnly) {
    writeStore("ax_ui_theme_ro_override", "1");
    return;
  }
  if (persist) {
    persistUIPrefs({
      webTheme: S.themeId || "dark",
      webThemeAuto: !!S.themeAuto,
      webThemeRandom: !!S.themeRandom,
      webThemeDark: S.themeDark || "dark",
      webThemeLight: S.themeLight || "light",
    });
  }
}

export function syncWebThemeFromSnapshot(snap, force = false) {
  if (!snap || !snap.web_theme || !Array.isArray(snap.web_theme.profiles)) return false;
  const prefs = snap.ui_prefs || {};
  const sig = JSON.stringify({
    web_theme: snap.web_theme,
    webTheme: prefs.webTheme || "",
    webThemeAuto: !!prefs.webThemeAuto,
    webThemeRandom: !!prefs.webThemeRandom,
    webThemeDark: prefs.webThemeDark || "",
    webThemeLight: prefs.webThemeLight || "",
  });
  const local = deviceTheme || (S.readOnly && readStore("ax_ui_theme_ro_override") === "1");
  const canApplyPrefs = !local && S.prefsPending === 0 && !S.prefsInFlight;
  if (!force && sig === S.webThemeSig && (local || canApplyPrefs)) return false;
  S.webTheme = snap.web_theme;
  if (canApplyPrefs) {
    const profiles = snap.web_theme.profiles;
    const manualId = prefs.webTheme || snap.web_theme.active || S.themeId || "dark";
    const manualProf = profiles.find((p) => p.id === manualId);
    S.themeId = manualProf ? manualProf.id : (profiles[0]?.id || "dark");
    S.themeAuto = !!prefs.webThemeAuto;
    const nextRandom = !!prefs.webThemeRandom;
    if (!nextRandom) S.randomThemeId = "";
    S.themeRandom = nextRandom;
    const fallbackDark = manualProf && manualProf.appearance !== "light" ? manualProf.id : "dark";
    const fallbackLight = manualProf && manualProf.appearance === "light" ? manualProf.id : "light";
    S.themeDark = profileForAppearance(prefs.webThemeDark || fallbackDark, "dark", profiles)?.id || "dark";
    S.themeLight = profileForAppearance(prefs.webThemeLight || fallbackLight, "light", profiles)?.id || "light";
    writeStore("ax_ui_theme_auto", S.themeAuto ? "1" : "0");
    writeStore("ax_ui_theme_random", S.themeRandom ? "1" : "0");
    writeStore("ax_ui_theme_dark", S.themeDark);
    writeStore("ax_ui_theme_light", S.themeLight);
    writeStore("ax_ui_theme_id", S.themeId);
    S.webThemeSig = sig;
  } else if (local) {
    // Keep the device choice, but always use up-to-date server profiles.
    if (deviceTheme) S.themeId = deviceTheme.themeId;
    S.webThemeSig = sig;
  } else {
    deferredPrefsSnap = snap;
  }
  applyResolvedTheme(snap.web_theme.tokens);
  return true;
}


export function setMobileDrawer(open) {
  S.mobileDrawerOpen = !!open && isMobile();
  const pane = $("locations-pane");
  const bd = $("loc-drawer-backdrop");
  if (pane) pane.classList.toggle("drawer-open", S.mobileDrawerOpen);
  if (bd) bd.hidden = !S.mobileDrawerOpen;
}

let vvBaseHeight = 0;
let vvBaseWidth = 0;
let vvWasShrunk = false;
let vvSuppressedEl = null;
let vvSyncTimer1 = 0;
let vvSyncTimer2 = 0;

function hasMobileEditableFocus() {
  if (!isMobile()) return false;
  const el = document.activeElement;
  if (!el || el === vvSuppressedEl) return false;
  if (el.classList?.contains("xterm-helper-textarea")) return false;
  if (el.isContentEditable) return true;
  const tag = el.tagName;
  if (tag === "TEXTAREA") return !el.readOnly && !el.disabled;
  if (tag === "INPUT") {
    if (el.readOnly || el.disabled) return false;
    const t = (el.type || "text").toLowerCase();
    return !["button", "submit", "reset", "checkbox", "radio", "file", "range", "color", "image", "hidden"].includes(t);
  }
  return false;
}

export function syncVisualViewport() {
  const style = document.documentElement.style;
  if (!isMobile()) {
    vvBaseHeight = 0;
    vvBaseWidth = 0;
    vvWasShrunk = false;
    vvSuppressedEl = null;
    style.removeProperty("--vvh");
    style.removeProperty("--vv-top");
    document.body?.classList.remove("kb-open");
    return;
  }
  const vv = window.visualViewport;
  if (vv && Math.abs(vv.scale - 1) > 0.02) return;
  const w = Math.round(vv ? vv.width : window.innerWidth);
  const h = Math.round(vv ? vv.height : window.innerHeight);
  const layoutH = Math.max(window.innerHeight || 0, document.documentElement.clientHeight || 0);
  const focused = hasMobileEditableFocus();
  if (w > 0 && Math.abs(w - vvBaseWidth) > 20) {
    vvBaseWidth = w;
    vvBaseHeight = focused ? 0 : Math.max(h, layoutH);
    vvWasShrunk = false;
  } else if (!focused && Math.max(h, layoutH) > vvBaseHeight) {
    vvBaseHeight = Math.max(h, layoutH);
  } else if (vvBaseHeight === 0 && !focused) {
    vvBaseHeight = Math.max(h, layoutH);
  }
  if (h > 0) style.setProperty("--vvh", h + "px");
  const top = vv ? Math.max(0, Math.round(vv.offsetTop)) : 0;
  style.setProperty("--vv-top", top + "px");
  const prevKb = !!document.body?.classList.contains("kb-open");
  const shrunk = (layoutH - h) > 90 || (vvBaseHeight > 0 && (vvBaseHeight - h) > 90);
  if (shrunk) {
    vvWasShrunk = true;
    vvSuppressedEl = null;
  } else if (vvWasShrunk) {
    vvWasShrunk = false;
    if (document.activeElement && document.activeElement !== document.body) {
      vvSuppressedEl = document.activeElement;
    }
  }
  const kbOpen = shrunk || (focused && document.activeElement !== vvSuppressedEl);
  document.body?.classList.toggle("kb-open", kbOpen);
  if (prevKb !== kbOpen) {
    document.querySelectorAll(".surf-cmd-in").forEach(autoSizeTextarea);
  }
  if (kbOpen && top === 0 && window.scrollY > 0) {
    window.scrollTo(0, 0);
  }
}

function scheduleVisualViewportSync(immediate = true) {
  if (immediate) {
    syncVisualViewport();
    requestAnimationFrame(syncVisualViewport);
  }
  clearTimeout(vvSyncTimer1);
  clearTimeout(vvSyncTimer2);
  vvSyncTimer1 = setTimeout(syncVisualViewport, 120);
  vvSyncTimer2 = setTimeout(syncVisualViewport, 340);
}

let prefsPatchQueue = {};
let prefsPatchTimer = null;
let deferredPrefsSnap = null;
let onDeferredPrefsReplay = null;

export function setOnDeferredPrefsReplay(fn) {
  onDeferredPrefsReplay = typeof fn === "function" ? fn : null;
}

export function clearPendingPrefs() {
  clearTimeout(prefsPatchTimer);
  prefsPatchTimer = null;
  prefsPatchQueue = {};
  deferredPrefsSnap = null;
  S.prefsPending = 0;
  S.prefsInFlight = false;
}

function flushUIPrefs() {
  clearTimeout(prefsPatchTimer);
  prefsPatchTimer = null;
  if (S.prefsInFlight) return;
  const body = prefsPatchQueue;
  prefsPatchQueue = {};
  if (S.readOnly || !Object.keys(body).length) {
    S.prefsPending = 0;
    return;
  }
  S.prefsInFlight = true;
  const auth = S.authEpoch;
  ax.updatePreferences(body)
    .catch(() => {
      if (auth === S.authEpoch) flash("Couldn’t save view preferences. Check the connection and try again.", true);
    })
    .finally(() => {
      if (auth !== S.authEpoch) return;
      S.prefsInFlight = false;
      S.prefsPending = Object.keys(prefsPatchQueue).length;
      if (S.prefsPending > 0) {
        if (!prefsPatchTimer) prefsPatchTimer = setTimeout(flushUIPrefs, 60);
        return;
      }
      if (deferredPrefsSnap) {
        const replay = deferredPrefsSnap;
        deferredPrefsSnap = null;
        const prevThemeSig = S.webThemeSig;
        const changed = syncUIPrefsFromSnapshot(replay, false);
        if ((changed || S.webThemeSig !== prevThemeSig) && onDeferredPrefsReplay) {
          onDeferredPrefsReplay(S.webThemeSig !== prevThemeSig);
        }
      }
    });
}

export function persistUIPrefs(patch, debounceMs = 0) {
  if (S.readOnly || !patch || typeof patch !== "object") return;
  Object.assign(prefsPatchQueue, patch);
  S.prefsPending = Object.keys(prefsPatchQueue).length;
  clearTimeout(prefsPatchTimer);
  if (S.prefsInFlight) return;
  if (debounceMs > 0) {
    prefsPatchTimer = setTimeout(flushUIPrefs, debounceMs);
  } else {
    flushUIPrefs();
  }
}

export function buildColumnPrefs() {
  const seen = new Set();
  const order = [];
  for (const k of [...S.colOrder, ...S.columns, ...COL_REGISTRY.map((c) => c.key)]) {
    if (!k || seen.has(k)) continue;
    seen.add(k);
    order.push(k);
  }
  S.colOrder = order;
  const visible = new Set(S.columns);
  return order.map((key) => ({ key, visible: visible.has(key), width: colWidth(key) }));
}

export function saveColumnsPrefs(debounceMs = 0) {
  persistUIPrefs({ columns: buildColumnPrefs() }, debounceMs);
}

export function saveSplits() {
  persistUIPrefs({
    stackedPreviewPercent: Math.max(10, Math.min(90, Math.round(100 - S.stackedSplit))),
    sidePreviewPercent: Math.max(10, Math.min(90, Math.round(100 - S.sideSplit))),
    locationsWidth: Math.max(14, Math.min(80, Math.round(S.sidebarWidthCh))),
  }, 180);
}

export function saveLocCollapsed() {
  persistUIPrefs({ collapsedLocations: Array.from(S.locCollapsed).sort() });
}

export function saveLocGroupBy() {
  persistUIPrefs({ locationsGroupBy: S.locGroupBy || "none" });
}

export function saveSidebarPrefs() {
  persistUIPrefs({
    hideLocations: !!S.sidebarHidden,
    hideClosedLocations: !!S.locHideClosed,
    locationsDescending: !!S.locDesc,
  });
}

export function saveNonAgentPref() {
  persistUIPrefs({
    hideNonAgentPanes: !!S.hideNonAgentPanes,
  });
}

export function saveGroupPrefs() {
  persistUIPrefs({
    groupBy: canonicalGroupBy(S.groupBy),
    collapsed: Array.from(S.collapsedGroups).sort(),
    expanded: [],
  });
}

export function saveLayoutPref() {
  persistUIPrefs({ layout: S.layout });
}

export function saveSortPref() {
  persistUIPrefs({ sortCol: S.sortColKey || "age", sortDesc: !!S.sortDesc });
}

export function syncUIPrefsFromSnapshot(snap, force = false) {
  if (!snap) return false;
  syncWebThemeFromSnapshot(snap, force);
  applyColumnRegistry(snap.column_registry);
  const sig = JSON.stringify({
    layout: snap.layout || "",
    columns: snap.columns || [],
    col_widths: snap.col_widths || {},
    column_settings: snap.column_settings || [],
    ui_prefs: snap.ui_prefs || {},
  });
  if (!force && (S.prefsPending > 0 || S.prefsInFlight)) {
    deferredPrefsSnap = snap;
    return false;
  }
  if (!force && sig === S.prefsSig) return false;
  S.prefsSig = sig;
  const alias = (k) => k === "updated" ? "age" : k === "group" ? "run" : k;
  const prefs = snap.ui_prefs || {};
  if (snap.layout === "side-by-side" || snap.layout === "stacked") S.layout = snap.layout;
  if (Array.isArray(snap.column_settings) && snap.column_settings.length) {
    S.colOrder = snap.column_settings.map((c) => alias(c.key)).filter(Boolean);
    S.columns = snap.column_settings.filter((c) => c.visible).map((c) => alias(c.key)).filter((c) => COL_BY_KEY[c] || c.startsWith("tag:"));
    S.colWidths = {};
    for (const c of snap.column_settings) {
      const ck = alias(c.key);
      if (typeof c.width === "number" && c.width > 0) S.colWidths[ck] = c.width;
    }
  } else {
    if (Array.isArray(snap.columns) && snap.columns.length) {
      S.columns = snap.columns.map(alias).filter((c) => COL_BY_KEY[c] || c.startsWith("tag:"));
    }
    if (snap.col_widths && typeof snap.col_widths === "object") {
      S.colWidths = {};
      for (const [k, w] of Object.entries(snap.col_widths)) {
        const ck = alias(k);
        if (typeof w === "number" && w > 0) S.colWidths[ck] = w;
      }
    }
    S.colOrder = [...S.columns, ...COL_REGISTRY.map((c) => c.key).filter((k) => !S.columns.includes(k))];
  }
  if (!S.columns.length && COL_REGISTRY.length) {
    S.columns = COL_REGISTRY.filter((c) => c.default_visible).map((c) => c.key);
  }
  S.selCol = Math.max(0, Math.min(S.selCol, Math.max(0, S.columns.length - 1)));
  S.groupBy = prefs.groupBy ? canonicalGroupBy(prefs.groupBy) : "dir";
  S.collapsedGroups = new Set(Array.isArray(prefs.collapsed) ? prefs.collapsed : []);
  S.locGroupBy = !prefs.locationsGroupBy || prefs.locationsGroupBy === "none" ? "none" : prefs.locationsGroupBy;
  S.locCollapsed = new Set(Array.isArray(prefs.collapsedLocations) ? prefs.collapsedLocations.filter((k) => typeof k === "string" && !k.includes("\uFFFD")) : []);
  S.locHideClosed = !!prefs.hideClosedLocations;
  S.hideNonAgentPanes = !!prefs.hideNonAgentPanes;
  S.sidebarHidden = !!prefs.hideLocations;
  S.locDesc = !!prefs.locationsDescending;
  S.sidebarWidthCh = prefs.locationsWidth > 0 ? Math.max(14, Math.min(60, prefs.locationsWidth)) : 27;
  S.stackedSplit = prefs.stackedPreviewPercent > 0 ? Math.max(15, Math.min(85, 100 - prefs.stackedPreviewPercent)) : 45;
  S.sideSplit = prefs.sidePreviewPercent > 0 ? Math.max(20, Math.min(80, 100 - prefs.sidePreviewPercent)) : 55;
  if (prefs.sortCol) {
    const sk = alias(prefs.sortCol);
    S.sortColKey = sk;
    S.sortDesc = typeof prefs.sortDesc === "boolean" ? prefs.sortDesc : !!(COL_BY_KEY[sk] && COL_BY_KEY[sk].desc);
  } else if (force) {
    S.sortColKey = "age";
    S.sortDesc = true;
  }
  return true;
}

export function settingsIconSVG() {
  return `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-4 0v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1 0-4h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9c.26.6.85 1 1.51 1H21a2 2 0 0 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z"/></svg>`;
}

// --- Utilities ---
export function esc(s) {
  return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({
    "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
  }[c]));
}

export function normKeyEvent(e) {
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

export function buildKeymap(serverKeys) {
  const hasServer = !!(serverKeys && typeof serverKeys === "object" && Object.keys(serverKeys).length > 0);
  S.keysFromServer = hasServer;
  const src = hasServer ? serverKeys : DEFAULT_KEYS;
  const k2a = {};
  const a2k = {};
  for (const [act, ks] of Object.entries(src)) {
    if (!Array.isArray(ks)) continue;
    const action = act === "open_window" ? "open_target" : act;
    a2k[action] = ks;
    for (const k of ks) {
      const nk = k === " " ? "space" : k;
      k2a[nk] = action;
    }
  }
  S.keyToAction = k2a;
  S.actionToKeys = a2k;
}

export function keyFor(act, fallback = "") {
  const ks = S.actionToKeys[act];
  if (ks !== undefined) return ks.length ? ks[0] : "";
  return S.keysFromServer ? "" : fallback;
}

export function clearFlash() {
  clearTimeout(S.flashTimer);
  S.flashTimer = null;
  const alert = $("flash-error");
  if (alert) {
    alert.innerHTML = "";
    alert.classList.remove("is-err", "is-info");
  }
  S.flashText = "";
  S.flashIsErr = false;
}

function scheduleFlashClear(delayMs) {
  clearTimeout(S.flashTimer);
  S.flashTimer = setTimeout(() => {
    const sel = typeof window !== "undefined" && window.getSelection ? String(window.getSelection() || "") : "";
    if (S.flashHover || sel.length > 0) {
      scheduleFlashClear(1500);
      return;
    }
    clearFlash();
  }, delayMs);
}

export function flash(msg, isErr = false) {
  const alert = $("flash-error");
  if (alert) {
    if (msg) {
      alert.classList.toggle("is-err", !!isErr);
      alert.classList.toggle("is-info", !isErr);
      alert.setAttribute("role", isErr ? "alert" : "status");
      alert.innerHTML = `<span class="flash-dot" aria-hidden="true"></span><span class="flash-msg">${esc(msg)}</span><button type="button" class="flash-close" aria-label="Dismiss notification" title="Dismiss">×</button>`;
      alert.querySelector(".flash-close")?.addEventListener("click", (e) => {
        e.stopPropagation();
        S.flashHover = false;
        clearFlash();
      });
    } else {
      alert.innerHTML = "";
      alert.classList.remove("is-err", "is-info");
    }
  }
  S.flashText = msg;
  S.flashIsErr = isErr;
  if (msg) {
    scheduleFlashClear(isErr ? 8000 : 2800);
  } else {
    clearTimeout(S.flashTimer);
    S.flashTimer = null;
  }
}

export function yoloPendingMode(s) {
  if (!s) return "";
  if (s.yolo_pending) return s.yolo_pending;
  const k = sessionKey(s);
  const local = S.yoloPending && S.yoloPending[k];
  if (local) {
    if (Date.now() < local.until) return local.mode;
    delete S.yoloPending[k];
  }
  return "";
}

export function reconcileYoloPending(sessions = S.snap?.sessions || []) {
  const pending = S.yoloPending;
  if (!pending) return;
  const keys = Object.keys(pending);
  if (!keys.length) return;
  const byKey = new Map();
  for (const s of sessions) byKey.set(sessionKey(s), s);
  const now = Date.now();
  for (const k of keys) {
    const req = pending[k];
    const s = byKey.get(k);
    if (!s) {
      if (now >= req.until) delete pending[k];
      continue;
    }
    if (s.yolo_pending) {
      req.until = Math.max(req.until, now + 15000);
      continue;
    }
    if (s.yolo_error) {
      delete pending[k];
      flash(`Permissions: ${s.yolo_error}`, true);
      continue;
    }
    const wantOn = req.mode === "on";
    if (!!s.yolo === wantOn) {
      delete pending[k];
      flash(wantOn ? "YOLO mode activated" : "YOLO mode disabled");
      continue;
    }
    if (now >= req.until) {
      delete pending[k];
    }
  }
}

export function colWidth(key) {
  if (S.colWidths[key]) return S.colWidths[key];
  return (COL_BY_KEY[key] || { width: 12 }).width;
}

export function colLabel(key) {
  if (key.startsWith("tag:")) return key.slice(4);
  const c = COL_BY_KEY[key];
  if (!c) return key;
  if (key === "opened" && colWidth(key) < 12) return "Opened";
  return c.header !== undefined ? c.header : c.label;
}

export function humanTok(n) {
  if (!n) return "0";
  if (n >= 1e6) return (n / 1e6).toFixed(1) + "M";
  if (n >= 1e3) return Math.round(n / 1e3) + "K";
  return String(n);
}

export function costStr(s) {
  if (!s.has_cost || s.cost <= 0) return "-";
  if (s.cost >= 1000) return "$" + (s.cost / 1000).toFixed(1) + "k";
  if (s.cost >= 10) return "$" + s.cost.toFixed(0);
  return "$" + s.cost.toFixed(2);
}

export function costShort(c) {
  if (c >= 1000) return "$" + (c / 1000).toFixed(1) + "k";
  if (c >= 1) return "$" + c.toFixed(0);
  return "$" + c.toFixed(2);
}

export function ageOf(iso) {
  if (!iso || iso === "0001-01-01T00:00:00Z") return "";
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

export function ageClass(iso) {
  if (!iso) return "c-dimmer";
  const ms = Date.now() - new Date(iso).getTime();
  if (ms < 3600 * 1000) return "";
  if (ms < 86400 * 1000) return "c-dim";
  return "c-dimmer";
}

export function axVersion() {
  return $("ax-version")?.textContent || S.snap?.version || "";
}

export function sessionModelLabel(s) {
  const model = s?.model?.trim() || "Model unknown";
  return s?.model_provider ? `${s.model_provider} / ${model}` : model;
}

export function tildeTail(dir, maxLen) {
  if (!dir) return "";
  let d = dir.replace(/^\/Users\/[^/]+/, "~").replace(/^\/home\/[^/]+/, "~");
  if (maxLen && d.length > maxLen) {
    d = "…" + d.slice(d.length - maxLen + 1);
  }
  return d;
}

// Keep the snapshot authoritative while a reversible edit is in flight.
// On failure, removing the overlay reveals the latest live data, not a
// stale copy of the Session taken at tap time.
export function sessionArchived(s) {
  if (!S.archiveEdits.size) return !!s.archived;
  return S.archiveEdits.get(sessionKey(s))?.archived ?? !!s.archived;
}

export function isFocusedInspectionStale(s) {
  const check = S.target?.inspection;
  if (!s || !check || check.epoch !== S.authEpoch || check.key !== sessionKey(s)) return false;
  if (check.stale) return true;
  if (s.managed_run_id && check.run && check.run !== s.managed_run_id) return true;
  if (check.info && !matchesInspection(s, check.info)) return true;
  return false;
}

export function focusedInspection(s) {
  if (isFocusedInspectionStale(s)) return null;
  const check = S.target?.inspection;
  return check && check.epoch === S.authEpoch && check.key === sessionKey(s) &&
    check.info && matchesInspection(s, check.info) ? check.info : null;
}

export function markFocusedInspectionStale(s) {
  const check = S.target?.inspection;
  if (!s || !check || check.epoch !== S.authEpoch || check.key !== sessionKey(s) || check.run !== s.managed_run_id) return;
  check.stale = true;
  check.info = null;
}

export function allows(s, operation) {
  if (S.readOnly || isFocusedInspectionStale(s)) return false;
  const info = focusedInspection(s);
  if ((operation === "send" || operation === "interrupt") && requiresPinnedRunInput(s)) {
    const check = S.target?.inspection;
    if (check && check.epoch === S.authEpoch && check.key === sessionKey(s)) {
      return canPinRunInput(info, operation) && s.capabilities?.[operation] !== false;
    }
  }
  return sessionAllows(s, operation, info);
}

export function isUncertainSendErr(err) {
  if (!err) return false;
  if (err.code === "delivery_unknown" || err.code === "text_staged") return true;
  if (err.delivery === "unknown" || err.delivery === "staged") return true;
  if (err.delivery === "rejected") return false;
  return !err.httpStatus || err.httpStatus >= 500;
}

function isBlockedUncertainErr(err) {
  if (!err) return false;
  return err.code === "delivery_unknown" || err.code === "text_staged" ||
    err.delivery === "staged" ||
    (err.delivery === "unknown" && !!err.httpStatus && err.httpStatus < 500);
}

function staleRunError() {
  const err = new SessionError("run_changed", "Session run changed. Refresh and verify before trying again.", 409);
  err.delivery = "rejected";
  return err;
}

function missingInspectionError() {
  const err = new SessionError("input_unavailable", "Inspect the live local managed run before sending");
  err.delivery = "rejected";
  return err;
}

function needsAsyncInspection(s, explicitInspection, fetchIfMissing) {
  if (explicitInspection !== undefined || !s || isStopped(s) || isFocusedInspectionStale(s)) return false;
  const check = S.target?.inspection;
  if (check && check.epoch === S.authEpoch && check.key === sessionKey(s)) return !!check.pending;
  return !!(fetchIfMissing && requiresPinnedRunInput(s));
}

function resolveSyncInspection(s, explicitInspection) {
  if (explicitInspection !== undefined) return explicitInspection;
  if (!s || isStopped(s)) return null;
  if (isFocusedInspectionStale(s)) throw staleRunError();
  const check = S.target?.inspection;
  if (check && check.epoch === S.authEpoch && check.key === sessionKey(s)) {
    if (check.info) return check.info;
    if (requiresPinnedRunInput(s)) throw missingInspectionError();
    if (check.unsupported) return null;
  } else if (requiresPinnedRunInput(s)) {
    throw missingInspectionError();
  }
  return null;
}

export async function resolveInputInspection(s, explicitInspection, { fetchIfMissing = false } = {}) {
  if (!needsAsyncInspection(s, explicitInspection, fetchIfMissing)) {
    return resolveSyncInspection(s, explicitInspection);
  }
  const check = S.target?.inspection;
  const key = sessionKey(s), run = s.managed_run_id || "";
  if (check && check.epoch === S.authEpoch && check.key === key && check.pending) {
    try {
      const info = await check.pending;
      if (S.target?.inspection !== check || check.epoch !== S.authEpoch || check.stale ||
          !matchesInspection(s, info) || (run && info.run_id !== run)) {
        check.stale = true;
        check.info = null;
        throw staleRunError();
      }
      return info;
    } catch (err) {
      if (err?.code === "session_changed" || err?.code === "run_changed") {
        check.stale = true;
        check.info = null;
        throw staleRunError();
      }
      if (requiresPinnedRunInput(s)) throw missingInspectionError();
      if (err?.httpStatus === 404) return null;
      return null;
    }
  }
  const auth = S.authEpoch;
  try {
    const info = await ax.inspect(s, { timeoutMs: 8000, scope: S.authIdentity?.draft_scope });
    if (auth !== S.authEpoch || !matchesInspection(s, info) || (run && info.run_id !== run)) throw staleRunError();
    return info;
  } catch (err) {
    if (auth !== S.authEpoch || err?.code === "session_changed" || err?.code === "run_changed") throw staleRunError();
    if (requiresPinnedRunInput(s)) throw missingInspectionError();
    if (err?.httpStatus === 404) return null;
    throw missingInspectionError();
  }
}

function receiptOwner(s, info) {
  return JSON.stringify([sessionKey(s), s?.managed_run_id || info?.run_id || focusedInspection(s)?.run_id || ""]);
}

const uncertainSends = new Map();

export function clearSendReceipts() {
  uncertainSends.clear();
}

// A disconnect or uncertain receipt can precede the echo. Keep the request
// identity until the owning Session confirms delivery (or the run changes).
export function reconcileSendReceipts(s, echoed) {
  if (!s || !uncertainSends.size) return;
  const sk = sessionKey(s), run = s.managed_run_id || "";
  for (const [key, request] of uncertainSends) {
    if (request.sessionKey === sk && (!request.runID || !run || request.runID === run) &&
        request.failedItem && echoed(request.failedItem)) {
      uncertainSends.delete(key);
    }
  }
}

export function isSendPending(s, text) {
  const key = JSON.stringify([receiptOwner(s), text]);
  return !!uncertainSends.get(key)?.pending;
}

export function sendSessionText(s, text, item, scope, opts = {}) {
  const owner = receiptOwner(s, opts.inspection);
  const now = Date.now();
  for (const [key, prior] of uncertainSends) {
    if (!prior.pending && prior.expires <= now) uncertainSends.delete(key);
  }
  const key = JSON.stringify([owner, text]);
  const existing = uncertainSends.get(key);
  if (existing?.pending) return existing.pending;
  if (existing?.blockedError) {
    if (!existing.failedItem && item) existing.failedItem = item;
    if (item) {
      item.onEcho = () => {
        if (uncertainSends.get(key) === existing) uncertainSends.delete(key);
      };
    }
    return Promise.reject(existing.blockedError);
  }
  const request = existing || {
    owner,
    sessionKey: sessionKey(s),
    id: requestID(),
    hadUncertain: false,
    pinned: false,
    runID: s?.managed_run_id || opts.inspection?.run_id || focusedInspection(s)?.run_id || "",
  };
  uncertainSends.set(key, request);
  // A transcript echo can beat the POST response. Retire only its receipt,
  // never a later identical message's request or a genuinely uncertain retry.
  const release = () => {
    if (uncertainSends.get(key) === request) uncertainSends.delete(key);
  };
  if (item) item.onEcho = release;
  const dispatch = (info) => {
    if (request.pinned) {
      if (!canPinRunInput(info, "send") || info.run_id !== request.runID) {
        const err = staleRunError();
        err.requestID = request.id;
        return Promise.reject(err);
      }
    } else if (info && canPinRunInput(info, "send")) {
      request.pinned = true;
      request.runID = info.run_id;
    }
    return ax.send(s, text, {
      requestID: request.id,
      scope,
      inspection: info,
      requirePin: request.pinned,
    });
  };
  let work;
  if (needsAsyncInspection(s, opts.inspection, opts.fetchIfMissing)) {
    work = resolveInputInspection(s, opts.inspection, { fetchIfMissing: !!opts.fetchIfMissing }).then(dispatch);
  } else {
    try {
      work = dispatch(resolveSyncInspection(s, opts.inspection));
    } catch (err) {
      err.requestID ??= request.id;
      err.delivery ??= "rejected";
      work = Promise.reject(err);
    }
  }
  request.pending = work.then((receipt) => {
    release();
    return receipt;
  }, (err) => {
    if (uncertainSends.get(key) !== request) throw err;
    if (err?.code === "run_changed") {
      markFocusedInspectionStale(s);
      uncertainSends.delete(key);
    } else if (isBlockedUncertainErr(err)) {
      request.hadUncertain = true;
      request.blockedError = err;
      request.failedItem ||= item;
      request.expires = Date.now() + 240000;
    } else if (isUncertainSendErr(err)) {
      request.hadUncertain = true;
      request.failedItem ||= item;
      request.expires = Date.now() + 240000;
    } else if (!request.hadUncertain) {
      uncertainSends.delete(key);
    }
    throw err;
  }).finally(() => { request.pending = null; });
  return request.pending;
}

export async function interruptSession(s, opts = {}) {
  const info = await resolveInputInspection(s, opts.inspection, { fetchIfMissing: !!opts.fetchIfMissing });
  try {
    return await ax.interrupt(s, { ...opts, inspection: info, requirePin: !!(info && canPinRunInput(info, "interrupt")) });
  } catch (err) {
    if (err?.code === "run_changed") markFocusedInspectionStale(s);
    throw err;
  }
}

export function sessionRouteURL(s, mode = "") {
  const peer = sessionHost(s);
  const rawId = sessionID(s);
  if (!rawId) return "/";
  const base = peer
    ? `/s/${encodeURIComponent(peer)}/${encodeURIComponent(rawId)}`
    : `/s/${encodeURIComponent(rawId)}`;
  return mode === "pty" ? `${base}?mode=pty` : base;
}

export function targetRouteURL(loc, paneId = "") {
  if (!loc || (!loc.session_id && !loc.window_id)) return "/";
  const q = new URLSearchParams();
  if (loc.instance) q.set("instance", String(loc.instance));
  if (loc.session_id) q.set("session_id", String(loc.session_id));
  if (loc.window_id) q.set("window_id", String(loc.window_id));
  if (paneId) q.set("pane", String(paneId));
  return `/target?${q.toString()}`;
}

export function parseRouteURL(locObj = typeof window !== "undefined" ? window.location : null) {
  if (!locObj) return { kind: "picker" };
  const pathname = String(locObj.pathname || "/");
  const params = new URLSearchParams(String(locObj.search || ""));
  if (pathname.startsWith("/s/")) {
    const parts = pathname.slice(3).split("/").filter(Boolean).map((seg) => {
      try { return decodeURIComponent(seg); } catch { return seg; }
    });
    if (parts.some(part => /[/\\\x00\r\n]/.test(part)) || (parts.length === 2 && parts[0] === "local")) return { kind: "picker" };
    if (parts.length === 1) {
      return { kind: "session", host: "", id: parts[0], key: parts[0], mode: params.get("mode") || "" };
    }
    if (parts.length === 2) {
      const [host, id] = parts;
      return { kind: "session", host, id, key: sessionKey({ host, id }), mode: params.get("mode") || "" };
    }
  }
  if (pathname === "/target") {
    const session_id = params.get("session_id") || "";
    const window_id = params.get("window_id") || "";
    if (session_id && window_id) {
      return {
        kind: "target",
        location: {
          instance: params.get("instance") || "",
          session_id,
          window_id,
        },
        paneId: params.get("pane") || "",
      };
    }
  }
  return { kind: "picker" };
}

export function syncBrowserURL(url, replace = false) {
  if (typeof window === "undefined" || !window.history || !window.location) return;
  const target = url || "/";
  const current = window.location.pathname + window.location.search;
  if (current === target) return;
  try {
    if (replace) window.history.replaceState(null, "", target);
    else window.history.pushState(null, "", target);
  } catch {}
}

// An ordinary host can have no detected mux and still run supervised agents.
export function isStatelessGateway() {
  return S.snap?.mux === "none" && !S.snap.headless_launch;
}

export function autoSizeTextarea(ta) {
  if (!ta) return;
  if (!ta.value) {
    ta.style.height = "";
    return;
  }
  ta.style.height = "auto";
  ta.style.height = ta.scrollHeight + "px";
}

export function requireWritable() {
  if (!S.readOnly) return true;
  flash("read-only mode", true);
  return false;
}

export function hasSessionCtx(s) {
  return Boolean(s && (s.has_ctx || s.ctx_pct > 0 || (s.ctx_tok > 0 && s.ctx_window > 0)));
}

export function yoloPendingLabel(mode) {
  return mode === "off" ? "Disabling YOLO mode…" : "Activating YOLO mode…";
}

export function scrollItemIntoView(list, activeEl, idx, count, topOffset = 0) {
  if (!list || !activeEl) return;
  const maxTop = Math.max(0, list.scrollHeight - list.clientHeight);
  if (idx <= 0) {
    list.scrollTop = 0;
    return;
  }
  if (idx >= count - 1) {
    list.scrollTop = maxTop;
    return;
  }
  const listRect = list.getBoundingClientRect();
  const visTop = listRect.top + topOffset;
  const visBottom = listRect.top + list.clientHeight;
  const rowRect = activeEl.getBoundingClientRect();
  if (rowRect.top < visTop) {
    list.scrollTop = Math.max(0, list.scrollTop - Math.ceil(visTop - rowRect.top));
  } else if (rowRect.bottom > visBottom) {
    list.scrollTop = Math.min(maxTop, list.scrollTop + Math.ceil(rowRect.bottom - visBottom));
  }
}

export function formatTurnStamp(ts, prevDay) {
  if (!ts || ts === "0001-01-01T00:00:00Z") return { stamp: "", day: prevDay };
  const d = new Date(ts);
  if (isNaN(d.getTime())) return { stamp: "", day: prevDay };
  const day = d.toISOString().slice(0, 10);
  const hm = d.toTimeString().slice(0, 5);
  return { stamp: day !== prevDay ? `${day.slice(5)} ${hm}` : hm, day };
}

export function isNonAgentPane(s) {
  return !!(s && s.non_agent);
}

export function canInteractSession(s, operation = "send") {
  if (!canMutateSession(s)) return false;
  if (allows(s, operation)) return true;
  flash("This Session does not allow this action", true);
  return false;
}

export function canMutateSession(s) {
  if (!sessionKey(s)) return false;
  if (isNonAgentPane(s)) {
    flash("Not an agent Session", true);
    return false;
  }
  if (S.readOnly) {
    flash("read-only mode", true);
    return false;
  }
  return true;
}

export function canMutateLocalSession(s) {
  if (!sessionKey(s)) return false;
  if (isNonAgentPane(s)) flash("Not an agent Session", true);
  else if (S.readOnly) flash("read-only mode", true);
  else if (sessionHost(s)) flash("This action is only available for local Sessions", true);
  else return true;
  return false;
}

export function sessionEventTime(s) {
  return Math.max(Date.parse(s.last) || 0, Date.parse(s.stopped_at) || 0, Date.parse(s.terminal_at) || 0);
}

export function attentionLevel(s) {
  if (isNonAgentPane(s)) return 0;
  const needs = s.waiting === "input" || s.waiting === "auth";
  if (!needs && s.activity === "working") return 0;
  if (s.unread === false) return 0;
  if (!needs && s.unread !== true && !(s.done || s.failed || s.waiting === "done")) return 0;
  const ack = S.ackedAt[sessionKey(s)];
  const last = sessionEventTime(s);
  if (ack && ack >= last && (last > 0 || s.unread !== true)) return 0;
  if (s.unread === true) return needs ? 2 : 1;
  if (Date.parse(s.last_opened) >= last) return 0;
  return needs ? 2 : 1;
}

// Rex uses typed UUIDs, including in unnamed Locations and composite
// locators. Shorten only the displayed text, never a route or action value.
export function rexLabel(text) {
  return text?.replace(/\b(?:rex::?)?(session|window|block):[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}([0-9a-f]{8})\b/gi,
    (_, kind, suffix) => `${kind} ${suffix}`);
}

export function sessionLocationLabel(s) {
  if (s.mux === "rex" || s.location_key?.startsWith("rex:") || s.locator?.startsWith("rex:block:")) {
    return rexLabel(s.location_path || s.locator || "");
  }
  return isNonAgentPane(s) ? s.location_path || s.locator || "" : s.locator || s.location_path || "";
}

export function displayName(s) {
  const title = s.name || s.title || "(no title)";
  return s.mux === "rex" && s.non_agent ? rexLabel(title) : title;
}

export function harnessClass(h) {
  const k = (h || "").toLowerCase();
  if (["claude", "pi", "codex", "opencode", "grok", "agy", "antigravity"].includes(k)) return "h-" + k;
  return "c-cyan";
}

export function statusRank(s) {
  if (isNonAgentPane(s)) return 7;
  if (s.waiting) return 0;
  if (s.failed) return 1;
  if (s.done) return 2;
  if (s.activity === "working") return 3;
  if (s.state === "live") return 4;
  if (s.state === "crash") return 5;
  return 6;
}

export function statusHTML(s, context = "row") {
  const forFooter = context !== "row";
  if (isNonAgentPane(s)) return `<span class="c-dimmer">${forFooter ? "non-agent pane" : "pane"}</span>`;
  if (s.waiting === "input") return `<span class="c-red-b">${forFooter ? "needs input" : "needs you"}</span>`;
  if (s.waiting === "auth") return `<span class="c-yellow-b">needs auth</span>`;
  if (s.waiting === "done") return `<span class="c-green">${forFooter ? "✓ review ready" : "✓ review"}</span>`;
  if (s.waiting === "children") return `<span class="c-dim">waiting</span>`;
  if (s.failed) return `<span class="c-red-b">${forFooter ? "failed" : "✗ failed"}</span>`;
  if (s.done) return `<span class="c-dim">${forFooter ? "done" : "✓ done"}</span>`;
  if (s.activity === "working") {
    const sp = context === "pane" ? `<span class="spin-glyph">${SPINNER[S.frame]}</span> ` : "";
    return `<span class="c-green">${sp}working</span>`;
  }
  if (s.state === "live") return `<span class="c-dimmer">idle</span>`;
  if (s.state === "crash") return `<span class="${forFooter ? "c-red-b" : "c-yellow-b"}">${forFooter ? "crashed" : "crash"}</span>`;
  return forFooter ? `<span class="c-dim">inactive</span>` : "";
}

export function cellPlainText(colKey, s) {
  const nonAgent = isNonAgentPane(s);
  switch (colKey) {
    case "host": return s.host || "";
    case "name": return displayName(s);
    case "dir": return tildeTail(s.dir, 0);
    case "win": return sessionLocationLabel(s);
    case "id": return (s.id || "").slice(0, 8);
    case "title": return nonAgent ? (s.title || s.cmd || "pane") : (s.title || "(no title)");
    case "age": return nonAgent ? (s.last ? ageOf(s.last) : "") : ageOf(s.last || s.created);
    case "harness": return nonAgent ? (s.cmd || "pane") : (s.store ? s.harness + "·" + s.store : (s.harness || ""));
    case "status": return nonAgent ? "pane" : (s.waiting || (s.failed ? "failed" : s.done ? "done" : s.activity === "working" ? "working" : s.state === "live" ? "idle" : s.state || ""));
    case "lifecycle": return nonAgent ? "pane" : (s.display_phase || "");
    case "state": return nonAgent ? "pane" : (s.state || "");
    default: if (nonAgent) return "";
  }
  switch (colKey) {
    case "archived": return sessionArchived(s) ? "yes" : "";
    case "spin": return cellTooltip("spin", s);
    case "activity": return s.waiting || s.activity || "";
    case "yolo": return (s.yolo || yoloPendingMode(s)) ? "yolo bypass" : "";
    case "run": return s.group || "";
    case "tags": return (s.labels || []).join(" ");
    case "model": return sessionModelLabel(s);
    case "effort": return s.effort || "";
    case "opened": return s.last_opened ? ageOf(s.last_opened) : "?";
    case "ctx": return hasSessionCtx(s) ? (s.ctx_pct || 0) + "%" : "";
    case "ctx_ratio": return (s.ctx_tok && s.ctx_window) ? `${humanTok(s.ctx_tok)}/${humanTok(s.ctx_window)}` : "";
    case "cost": return costStr(s);
    case "tokens": return (s.in_tok || s.out_tok) ? `${humanTok(s.in_tok)}/${humanTok(s.out_tok)}` : "-";
    default:
      if (colKey.startsWith("tag:")) {
        const key = colKey.slice(4);
        const hit = (s.labels || []).find((l) => l.startsWith(key + "=") || l.startsWith(key + ":"));
        return hit ? hit.slice(key.length + 1) : "";
      }
      return "";
  }
}

export function cellHTML(colKey, s, w) {
  const nonAgent = isNonAgentPane(s);
  switch (colKey) {
    case "host": return `<span class="c-dim">${esc(s.host || "")}</span>`;
    case "name": return esc(displayName(s));
    case "dir": {
      const d = tildeTail(s.dir, w);
      return s.dir && s.dir_exists === false ? `<span class="c-yellow-b">!${esc(d)}</span>` : `<span class="c-dim">${esc(d)}</span>`;
    }
    case "win": return `<span class="c-dim">${esc(sessionLocationLabel(s))}</span>`;
    case "id": return `<span class="c-dim">${esc((s.id || "").slice(0, 8))}</span>`;
    case "title": return esc(nonAgent ? (s.title || s.cmd || "") : (s.title || ""));
    case "status": return nonAgent ? `<span class="c-dimmer">pane</span>` : statusHTML(s);
    case "lifecycle": {
      if (nonAgent) return `<span class="c-dimmer">pane</span>`;
      const p = s.display_phase || "";
      const cls = p.includes("working") ? "c-green" : p.includes("waiting") ? "c-yellow" : p === "crashed" ? "c-yellow-b" : "c-dim";
      return `<span class="${cls}">${esc(p)}</span>`;
    }
    case "state":
      if (nonAgent) return `<span class="c-dimmer">pane</span>`;
      return s.state === "live" ? `<span class="c-green">live</span>` : s.state === "crash" ? `<span class="c-yellow-b">crash</span>` : "";
    case "harness":
      if (nonAgent) return `<span class="h-badge h-pane"><span class="h-name">${esc(s.cmd || "pane")}</span></span>`;
      return `<span class="h-badge ${harnessClass(s.harness)}"><span class="h-name">${esc(s.harness || "")}</span>${s.store ? `<span class="h-store">·${esc(s.store)}</span>` : ""}</span>`;
    case "age": {
      if (nonAgent) return s.last ? `<span class="c-dimmer">${esc(ageOf(s.last))}</span>` : "";
      const ts = s.last || s.created;
      return `<span class="${ageClass(ts)}">${esc(ageOf(ts) || "?")}</span>`;
    }
    default: if (nonAgent) return "";
  }
  switch (colKey) {
    case "archived": return sessionArchived(s) ? `<span class="c-dim">yes</span>` : "";
    case "spin": {
      const level = attentionLevel(s);
      if (level) return `<span class="attn-dot ${level === 2 ? "red" : "yellow"}"></span>`;
      // The shared animation clock updates mounted glyphs. Keep the keyed
      // markup stable so an animation frame alone never replaces a row.
      return s.activity === "working" ? `<span class="c-green-b spin-glyph">${SPINNER[0]}</span>` : "";
    }
    case "activity": return statusHTML(s);
    case "yolo": {
      const pending = yoloPendingMode(s);
      if (pending) return `<span class="c-yolo is-pending">${yoloIconSVG("yolo-svg yolo-svg-cell")}</span>`;
      return s.yolo ? `<span class="c-yolo">${yoloIconSVG("yolo-svg yolo-svg-cell")}</span>` : "";
    }
    case "run": return esc(s.group || "");
    case "tags": return (s.labels || []).map((l) => `<span class="pv-tag-chip">${esc(l)}</span>`).join(" ");
    case "model": {
      const m = sessionModelLabel(s);
      return m === "?" ? `<span class="c-dimmer">?</span>` : `<span class="c-dim">${esc(m)}</span>`;
    }
    case "effort": return esc(s.effort || "");
    case "opened": return `<span class="c-dim">${esc(s.last_opened ? ageOf(s.last_opened) : "?")}</span>`;
    case "ctx": {
      if (!hasSessionCtx(s)) return "";
      const pct = s.ctx_pct || 0;
      const cls = pct >= 85 ? "c-red-b" : pct >= 60 ? "c-yellow" : "";
      return `<span class="${cls}">${pct}%</span>`;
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
    default:
      return colKey.startsWith("tag:") ? esc(cellPlainText(colKey, s)) : "";
  }
}


export const TABULAR_COLS = new Set(["age", "opened", "ctx", "ctx_ratio", "cost", "tokens", "id"]);
export const LOC_ICONS = {
  all: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="6"/><path d="M2 8h12M8 2a9 9 0 0 1 0 12M8 2a9 9 0 0 0 0 12"/></svg>`,
  live: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"><path d="M1 8h3l2-5 4 10 2-5h3"/></svg>`,
  parent: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2" y="2.5" width="12" height="11" rx="2"/><path d="M2 6h12M7 6v7.5"/></svg>`,
  target: `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><rect x="2.5" y="3" width="11" height="10" rx="2"/><path d="M5 7l2 1.8L5 10.6M8.5 10.6h2.5"/></svg>`,
  none: `<svg width="13" height="13" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5"><circle cx="8" cy="8" r="5.5" stroke-dasharray="2.5 2.5"/></svg>`,
};

export function colWidthPx(key) {
  return Math.round(colWidth(key) * 7.8 + 16);
}

export function cellTooltip(colKey, s) {
  if (isNonAgentPane(s)) {
    switch (colKey) {
      case "harness": return `Live non-agent process: ${s.cmd || "pane"}`;
      case "status":
      case "state":
      case "lifecycle": return "Live non-agent pane (not an agent Session)";
      case "win": return (s.location_path || s.locator) ? `Location: ${s.location_path || s.locator}` : "";
      case "dir": return s.dir ? `Working directory: ${s.dir}` : "";
      case "name": return displayName(s);
      default: return "";
    }
  }
  switch (colKey) {
    case "host": return s.host ? `Host: ${s.host}` : "Local host";
    case "status": {
      const st = cellPlainText("status", s);
      return `Status: ${st || "inactive"}`;
    }
    case "lifecycle": return s.display_phase ? `Lifecycle phase: ${s.display_phase}` : "";
    case "archived": return sessionArchived(s) ? "Archived session (D to restore)" : "Active session";
    case "harness": return `Agent harness: ${s.harness || "unknown"}${s.store ? ` (store: ${s.store})` : ""}`;
    case "state": return `Session state: ${s.state || "stopped"}`;
    case "spin": {
      const level = attentionLevel(s);
      if (level === 2) return s.waiting === "auth" ? "Needs authorization" : "Needs your input";
      if (level === 1) return s.failed ? "Unread failure" : "Unread update";
      return s.activity === "working" ? "Agent is actively working" : "";
    }
    case "activity": return `Activity: ${cellPlainText("activity", s) || "idle"}`;
    case "yolo": {
      const pending = yoloPendingMode(s);
      if (pending) return yoloPendingLabel(pending);
      return s.yolo ? "YOLO permission bypass enabled (press Y to toggle)" : "Standard permissions (press Y to toggle YOLO)";
    }
    case "name": return displayName(s) + (s.title && s.name && s.title !== s.name ? `\nTitle: ${s.title}` : "");
    case "run": return s.group ? `Run group: ${s.group}` : "";
    case "tags": return (s.labels && s.labels.length) ? `Tags: ${s.labels.join(", ")}` : "";
    case "model": return s.model_provider || s.model ? sessionModelLabel(s) : "Model unknown";
    case "effort": return s.effort ? `Reasoning effort: ${s.effort}` : "";
    case "opened": return s.last_opened ? `Last opened: ${new Date(s.last_opened).toLocaleString()}` : "Never opened via AgentSwitch";
    case "age": {
      const ts = s.last || s.created;
      return ts ? `Last activity: ${new Date(ts).toLocaleString()}` : "";
    }
    case "ctx":
    case "ctx_ratio": {
      const hasCtx = hasSessionCtx(s);
      if (!hasCtx && !s.ctx_tok) return "";
      const pct = hasCtx ? `${s.ctx_pct || 0}%` : "";
      return `Context window: ${pct}${s.ctx_tok && s.ctx_window ? ` (${humanTok(s.ctx_tok)} / ${humanTok(s.ctx_window)} tokens)` : ""}`.trim();
    }
    case "cost": return s.has_cost ? `Total cost: $${s.cost.toFixed(4)}` : "No cost reported";
    case "tokens": return (s.in_tok || s.out_tok) ? `Tokens: ${s.in_tok.toLocaleString()} in / ${s.out_tok.toLocaleString()} out` : "No token usage reported";
    case "dir": return s.dir ? `Directory: ${s.dir}${s.dir_exists === false ? " (missing on disk)" : ""}` : "";
    case "win": return (s.location_path || s.locator) ? `Location: ${s.location_path || s.locator}` : "No active Location";
    case "title": return s.title || "(no title)";
    case "id": return `Session ID: ${s.id || ""} (press y to copy)`;
    default: {
      const txt = cellPlainText(colKey, s);
      return txt ? `${colLabel(colKey)}: ${txt}` : "";
    }
  }
}


const MEDIA_COPY_SVG = `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="5.5" y="5.5" width="8" height="8" rx="1.2"/><path d="M10.5 5.5V3.7a1.2 1.2 0 0 0-1.2-1.2H3.7a1.2 1.2 0 0 0-1.2 1.2v5.6a1.2 1.2 0 0 0 1.2 1.2h1.8"/></svg>`;
const MEDIA_EXPAND_SVG = `<svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.5 2.5h4v4M6.5 13.5h-4v-4M13.5 2.5L9 7M2.5 13.5L7 9"/></svg>`;
const MEDIA_PDF_SVG = `<svg width="18" height="18" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 2h5.5L13 5.5V13a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z"/><path d="M9.5 2V5.5H13"/><path d="M5.5 9.5h5M5.5 11.5h3.2"/></svg>`;

function renderMediaGallery(mediaRefs, sess, inlineSeen) {
  const refs = [...mediaRefs.values()].filter(r => !inlineSeen.has(r.path));
  if (!refs.length) return "";
  const cards = refs.map((r) => {
    const url = ax.mediaURL(sess, r.path);
    if (!url) return "";
    const ep = esc(r.path), en = esc(r.name), eu = esc(url);
    const openAttrs = `data-media-open="1" data-media-src="${eu}" data-media-path="${ep}" data-media-kind="${r.kind}" data-media-name="${en}"`;
    const copyBtn = `<button type="button" class="media-copy-btn" data-copy-path="${ep}" title="Copy path: ${ep}" aria-label="Copy path">${MEDIA_COPY_SVG}</button>`;
    const bar = (extra = "") => `<div class="media-card-bar"><span class="media-card-name" title="${ep}">${en}</span>${extra}${copyBtn}</div>`;
    let inner = "";
    if (r.kind === "image") {
      inner = `<button type="button" class="media-thumb-btn" ${openAttrs} title="Preview ${en}"><img class="media-thumb-img" src="${esc(thumbnailURL(url))}" alt="${en}" loading="lazy" decoding="async"></button>${bar()}`;
    } else if (r.kind === "video") {
      const expandBtn = `<button type="button" class="media-copy-btn" ${openAttrs} title="Expand video" aria-label="Expand">${MEDIA_EXPAND_SVG}</button>`;
      inner = `<button type="button" class="media-thumb-btn media-video-thumb" ${openAttrs} aria-label="Play ${en}"><video class="media-video" src="${eu}#t=0.1" muted playsinline loading="lazy" preload="metadata" aria-hidden="true"></video><svg class="media-play" width="36" height="36" viewBox="0 0 36 36" aria-hidden="true"><circle cx="18" cy="18" r="17" fill="rgba(0,0,0,.65)"/><path d="M14 10l12 8-12 8z" fill="white"/></svg></button>${bar(expandBtn)}`;
    } else if (r.kind === "audio") {
      inner = `${bar()}<audio class="media-audio" src="${eu}" controls preload="metadata"></audio>`;
    } else if (r.kind === "pdf") {
      inner = `<button type="button" class="media-pdf-btn" ${openAttrs} title="Preview PDF: ${en}">${MEDIA_PDF_SVG}<span class="media-pdf-meta"><span class="media-card-name">${en}</span><span class="c-dimmer" style="font-size:10.5px">PDF · preview</span></span></button>${copyBtn}`;
    } else {
      return "";
    }
    return `<div class="media-card media-card-${r.kind === "image" ? "img" : r.kind}" data-media-card="1" data-media-path="${ep}" data-media-name="${en}">${inner}</div>`;
  }).filter(Boolean);
  return cards.length ? `<div class="media-gallery">${cards.join("")}</div>` : "";
}

export function renderMarkdown(raw, highlightQ, sess = null) {
  if (window.AXMarkdown && typeof window.AXMarkdown.render === "function") {
    const opts = sess && sessionKey(sess)
      ? { mediaURL: p => ax.mediaURL(sess, p), thumbnailURL, inlineSeen: new Set(), mediaRefs: new Map() }
      : null;
    const html = window.AXMarkdown.render(raw, highlightQ || "", opts);
    const gallery = opts ? renderMediaGallery(opts.mediaRefs, sess, opts.inlineSeen) : "";
    return html + gallery;
  }
  return `<p class="md-p">${applyHighlight(String(raw || ""), highlightQ)}</p>`;
}

export function applyHighlight(text, q) {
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


export function turnsSignature(turns) {
  if (!turns || !turns.length) return "0";
  return JSON.stringify(turns);
}


export function patchKeyedList(container, entries) {
  if (!container) return false;
  if (!container._keyedMap) {
    container._keyedMap = new Map();
    container.innerHTML = "";
  }
  const map = container._keyedMap;
  const nextKeys = new Set();
  for (let i = 0; i < entries.length; i++) nextKeys.add(entries[i].key);
  let mutated = false;
  for (const [k, node] of map) {
    if (!nextKeys.has(k)) {
      node.remove();
      map.delete(k);
      mutated = true;
    }
  }
  for (let i = 0; i < entries.length; i++) {
    const entry = entries[i];
    const { key, html } = entry;
    let node = map.get(key);
    if (!node) {
      const tpl = document.createElement("template");
      tpl.innerHTML = html;
      node = tpl.content.firstElementChild;
      if (!node) continue;
      node._keyedHTML = html;
      map.set(key, node);
      mutated = true;
    } else if (node._keyedHTML !== html) {
      const tpl = document.createElement("template");
      tpl.innerHTML = html;
      const fresh = tpl.content.firstElementChild;
      if (fresh) {
        fresh._keyedHTML = html;
        const offset = node.scrollLeft;
        node.replaceWith(fresh);
        if (offset) fresh.scrollLeft = offset;
        node = fresh;
        map.set(key, node);
        mutated = true;
      }
    }
    if (entry.sync) entry.sync(node);
    const cur = container.children[i];
    if (cur !== node) {
      container.insertBefore(node, cur || null);
      mutated = true;
    }
  }
  return mutated;
}

export function isSafeAuthURL(u) {
  const s = String(u || "").trim();
  return /^https?:\/\//i.test(s) || /^\/(?!\/)/.test(s);
}

export function initThemeAndViewport(onMobileChange, onThemeChange) {
  const palette = deviceTheme?.palette;
  if (palette?.colors && !S.themeRandom && (!S.themeAuto || palette.appearance === systemAppearance())) {
    applyThemeProfile(palette, deviceTheme.tokens);
  } else {
    applyResolvedTheme();
  }
  syncVisualViewport();
  // Keyboard animations can fire both viewport and window events per frame.
  let frame = 0;
  const updateViewport = () => {
    if (frame) return;
    frame = requestAnimationFrame(() => { frame = 0; syncVisualViewport(); });
  };
  window.visualViewport?.addEventListener("resize", updateViewport);
  window.visualViewport?.addEventListener("scroll", updateViewport, { passive: true });
  window.addEventListener("resize", updateViewport);
  window.addEventListener("orientationchange", () => scheduleVisualViewportSync(true));
  document.addEventListener("focusin", () => {
    vvSuppressedEl = null;
    vvWasShrunk = false;
    if (hasMobileEditableFocus()) scheduleVisualViewportSync(true);
  });
  document.addEventListener("focusout", () => {
    vvSuppressedEl = null;
    if (isMobile()) scheduleVisualViewportSync(false);
  });
  MOBILE_MQ.addEventListener("change", () => {
    syncVisualViewport();
    setMobileDrawer(false);
    const sl = $("sessions-list");
    if (sl) sl._lastHTML = null;
    if (onMobileChange) onMobileChange();
  });
  COLOR_SCHEME_MQ.addEventListener("change", () => {
    if (!S.themeAuto) return;
    if (S.themeRandom) S.randomThemeId = "";
    applyResolvedTheme();
    if (onThemeChange) onThemeChange();
  });
}


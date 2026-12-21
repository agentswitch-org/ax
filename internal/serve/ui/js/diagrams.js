import { S, activeThemeProfile, isValidCSSColor } from "./state.js";

const MAX_SVG_CACHE = 128;
const MAX_PREF_CACHE = 256;

const svgCache = new Map();
const inFlight = new Map();
const sourceViewPrefs = new Set();

let mermaidLoadPromise = null;
let mermaidOverride = null;
let renderQueue = Promise.resolve();
let renderSeq = 0;
let mountSeq = 0;
let lastInitThemeSig = "";

const FORBIDDEN_TAGS = new Set([
  "script", "iframe", "frame", "frameset", "object", "embed", "applet",
  "base", "meta", "link", "form", "input", "button", "textarea", "select",
  "img", "picture", "audio", "video", "source", "track", "animate", "set",
  "animatetransform", "animatemotion", "handler", "listener",
]);

const URL_ATTRS = new Set(["href", "xlink:href", "src", "data", "poster"]);
const STRIP_ATTRS = new Set(["srcdoc", "formaction", "action", "ping"]);

export function decodeMermaidB64(b64) {
  if (!b64) return "";
  try {
    const bin = atob(b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    if (typeof TextDecoder === "function") {
      return new TextDecoder().decode(bytes);
    }
    return decodeURIComponent(escape(bin));
  } catch {
    return "";
  }
}

export function clearMermaidCacheForTest() {
  svgCache.clear();
  inFlight.clear();
  sourceViewPrefs.clear();
  lastInitThemeSig = "";
  renderSeq = 0;
  mountSeq = 0;
}

export function setMermaidEngineForTest(engine) {
  mermaidOverride = engine || null;
  if (!engine) {
    mermaidLoadPromise = null;
    lastInitThemeSig = "";
  }
}

export function mermaidCacheStatsForTest() {
  return { size: svgCache.size, inFlight: inFlight.size };
}

// --- Color parsing & theme variable construction ---

function parseRGB(raw) {
  const s = String(raw || "").trim();
  if (!s) return null;
  if (s.startsWith("#")) {
    const h = s.slice(1);
    if (/^[0-9a-f]{3}$/i.test(h)) {
      return [
        parseInt(h[0] + h[0], 16),
        parseInt(h[1] + h[1], 16),
        parseInt(h[2] + h[2], 16),
        1,
      ];
    }
    if (/^[0-9a-f]{4}$/i.test(h)) {
      return [
        parseInt(h[0] + h[0], 16),
        parseInt(h[1] + h[1], 16),
        parseInt(h[2] + h[2], 16),
        parseInt(h[3] + h[3], 16) / 255,
      ];
    }
    if (/^[0-9a-f]{6}$/i.test(h)) {
      return [
        parseInt(h.slice(0, 2), 16),
        parseInt(h.slice(2, 4), 16),
        parseInt(h.slice(4, 6), 16),
        1,
      ];
    }
    if (/^[0-9a-f]{8}$/i.test(h)) {
      return [
        parseInt(h.slice(0, 2), 16),
        parseInt(h.slice(2, 4), 16),
        parseInt(h.slice(4, 6), 16),
        parseInt(h.slice(6, 8), 16) / 255,
      ];
    }
    return null;
  }
  const m = s.match(/^rgba?\(\s*(\d+(?:\.\d+)?)\s*[\s,]\s*(\d+(?:\.\d+)?)\s*[\s,]\s*(\d+(?:\.\d+)?)(?:\s*[,/]\s*(\d*(?:\.\d+)?%?))?\s*\)$/i);
  if (!m) return null;
  const r = Math.max(0, Math.min(255, Math.round(Number(m[1]))));
  const g = Math.max(0, Math.min(255, Math.round(Number(m[2]))));
  const b = Math.max(0, Math.min(255, Math.round(Number(m[3]))));
  let a = 1;
  if (m[4] !== undefined && m[4] !== "") {
    a = m[4].endsWith("%") ? parseFloat(m[4]) / 100 : parseFloat(m[4]);
    if (!Number.isFinite(a)) a = 1;
    a = Math.max(0, Math.min(1, a));
  }
  return [r, g, b, a];
}

function rgbToHex(r, g, b) {
  const ch = (v) => Math.max(0, Math.min(255, Math.round(v))).toString(16).padStart(2, "0");
  return `#${ch(r)}${ch(g)}${ch(b)}`;
}

function solidHex(raw, bgHex, fallbackHex) {
  const rgba = parseRGB(raw);
  if (!rgba) return fallbackHex;
  const [r, g, b, a] = rgba;
  if (a >= 0.999) return rgbToHex(r, g, b);
  const bg = parseRGB(bgHex) || [17, 19, 24, 1];
  return rgbToHex(
    r * a + bg[0] * (1 - a),
    g * a + bg[1] * (1 - a),
    b * a + bg[2] * (1 - a),
  );
}

function mixHex(c1, c2, weight) {
  const a = parseRGB(c1);
  const b = parseRGB(c2);
  if (!a) return c2;
  if (!b) return c1;
  const w = Math.max(0, Math.min(1, weight));
  return rgbToHex(
    a[0] * w + b[0] * (1 - w),
    a[1] * w + b[1] * (1 - w),
    a[2] * w + b[2] * (1 - w),
  );
}

function luminance(hex) {
  const rgb = parseRGB(hex);
  if (!rgb) return 0.5;
  const lin = (c) => {
    const n = c / 255;
    return n <= 0.03928 ? n / 12.92 : ((n + 0.055) / 1.055) ** 2.4;
  };
  return 0.2126 * lin(rgb[0]) + 0.7152 * lin(rgb[1]) + 0.0722 * lin(rgb[2]);
}

function contrastInk(hex) {
  return luminance(hex) > 0.36 ? "#0f131a" : "#f4f6fa";
}

function readCSSVar(cs, name) {
  if (!cs || typeof cs.getPropertyValue !== "function") return "";
  const v = cs.getPropertyValue(name);
  return typeof v === "string" ? v.trim() : "";
}

export function buildMermaidThemeConfig() {
  const prof = activeThemeProfile();
  const isLight = prof ? prof.appearance === "light" : S.theme === "light";
  const d = prof?.colors || {};
  let cs = null;
  if (typeof window !== "undefined" && typeof window.getComputedStyle === "function" &&
      typeof document !== "undefined" && document.documentElement) {
    try { cs = window.getComputedStyle(document.documentElement); } catch {}
  }

  const defaults = isLight ? {
    bg: "#ffffff",
    codeBg: "#f5f7fa",
    surface1: "#f3f5f8",
    surface2: "#e8ecf2",
    surface3: "#dde2ec",
    fg: "#1d232e",
    bright: "#0f131a",
    dim: "#525d70",
    borderStrong: "rgba(15, 23, 42, 0.15)",
    borderFocus: "#5ba83a",
    accent: "#b2e986",
    accentInk: "#132100",
    green: "#167a3e",
    red: "#b92b27",
    yellow: "#945800",
    magenta: "#6e249c",
    claude: "#a84e00",
    pi: "#672399",
    codex: "#167a3e",
    opencode: "#13539d",
    grok: "#b02441",
    agy: "#0b6b6b",
  } : {
    bg: "#111318",
    codeBg: "#0d1016",
    surface1: "#161920",
    surface2: "#1d212b",
    surface3: "#262b38",
    fg: "#dce1ea",
    bright: "#f4f6fa",
    dim: "#949eae",
    borderStrong: "rgba(203, 213, 225, 0.15)",
    borderFocus: "#b2e986",
    accent: "#b2e986",
    accentInk: "#132100",
    green: "#52d282",
    red: "#f47272",
    yellow: "#f2c464",
    magenta: "#cfa3ff",
    claude: "#f0a868",
    pi: "#c69ef5",
    codex: "#72d488",
    opencode: "#7cb9f2",
    grok: "#f08989",
    agy: "#62d8cf",
  };

  const pick = (cssVar, profKey, fb, bgRef = defaults.bg) => {
    const fromCSS = readCSSVar(cs, cssVar);
    if (fromCSS && parseRGB(fromCSS)) return solidHex(fromCSS, bgRef, fb);
    const fromProf = d[profKey];
    if (fromProf && isValidCSSColor(fromProf) && parseRGB(fromProf)) {
      return solidHex(fromProf, bgRef, fb);
    }
    return solidHex(fb, bgRef, fb);
  };

  const bg = pick("--bg", "bg", defaults.bg, defaults.bg);
  const codeBg = pick("--code-bg", "code_bg", defaults.codeBg, bg);
  const surface1 = pick("--surface-1", "surface_1", defaults.surface1, codeBg);
  const surface2 = pick("--surface-2", "surface_2", defaults.surface2, codeBg);
  const surface3 = pick("--surface-3", "surface_3", defaults.surface3, codeBg);
  const fg = pick("--fg", "fg", defaults.fg, codeBg);
  const bright = pick("--bright", "bright", defaults.bright, codeBg);
  const dim = pick("--dim", "dim", defaults.dim, codeBg);
  const borderStrong = pick("--border-strong", "border_strong", defaults.borderStrong, codeBg);
  const borderFocus = pick("--border-focus", "border_focus", defaults.borderFocus, codeBg);
  const accent = pick("--accent", "accent", defaults.accent, codeBg);
  const green = pick("--green", "green", defaults.green, codeBg);
  const red = pick("--red", "red", defaults.red, codeBg);
  const yellow = pick("--yellow", "yellow", defaults.yellow, codeBg);
  const magenta = pick("--magenta", "magenta", defaults.magenta, codeBg);
  const hClaude = pick("--h-claude", "h_claude", defaults.claude, codeBg);
  const hPi = pick("--h-pi", "h_pi", defaults.pi, codeBg);
  const hCodex = pick("--h-codex", "h_codex", defaults.codex, codeBg);
  const hOpencode = pick("--h-opencode", "h_opencode", defaults.opencode, codeBg);
  const hGrok = pick("--h-grok", "h_grok", defaults.grok, codeBg);
  const hAgy = pick("--h-agy", "h_agy", defaults.agy, codeBg);

  const borderSolid = mixHex(fg, codeBg, isLight ? 0.24 : 0.26);
  const primaryBorder = mixHex(borderFocus, borderSolid, isLight ? 0.68 : 0.62);
  const lineColor = mixHex(fg, dim, isLight ? 0.45 : 0.55);
  const noteBkg = mixHex(yellow, codeBg, isLight ? 0.14 : 0.18);
  const noteBorder = mixHex(yellow, borderSolid, 0.55);
  const activeBkg = mixHex(accent, surface2, isLight ? 0.30 : 0.22);
  const taskBkg = mixHex(accent, surface2, isLight ? 0.36 : 0.28);
  const activeTaskBkg = mixHex(hOpencode, surface2, isLight ? 0.28 : 0.28);
  const critBkg = mixHex(red, surface2, isLight ? 0.25 : 0.32);

  const series = [accent, hOpencode, hPi, hClaude, hAgy, hGrok, yellow, hCodex];
  const fontFamily = readCSSVar(cs, "--sans") ||
    '-apple-system, BlinkMacSystemFont, "Inter", "Segoe UI", Roboto, Helvetica, Arial, system-ui, sans-serif';

  const themeVariables = {
    darkMode: !isLight,
    background: codeBg,
    fontFamily,
    fontSize: "13px",
    primaryColor: surface2,
    primaryTextColor: bright,
    primaryBorderColor: primaryBorder,
    secondaryColor: surface1,
    secondaryTextColor: fg,
    secondaryBorderColor: borderSolid,
    tertiaryColor: surface3,
    tertiaryTextColor: fg,
    tertiaryBorderColor: borderSolid,
    lineColor,
    textColor: fg,
    mainBkg: surface2,
    nodeBorder: primaryBorder,
    clusterBkg: surface1,
    clusterBorder: borderSolid,
    defaultLinkColor: lineColor,
    titleColor: bright,
    edgeLabelBackground: codeBg,
    labelColor: fg,
    altBackground: surface1,
    nodeTextColor: bright,
    noteBkgColor: noteBkg,
    noteTextColor: bright,
    noteBorderColor: noteBorder,
    actorBkg: surface2,
    actorBorder: primaryBorder,
    actorTextColor: bright,
    actorLineColor: borderSolid,
    signalColor: lineColor,
    signalTextColor: fg,
    labelBoxBkgColor: surface1,
    labelBoxBorderColor: borderSolid,
    labelTextColor: fg,
    loopTextColor: fg,
    activationBkgColor: activeBkg,
    activationBorderColor: primaryBorder,
    sequenceNumberColor: contrastInk(lineColor),
    classText: bright,
    attributeBackgroundColorOdd: surface1,
    attributeBackgroundColorEven: surface2,
    sectionBkgColor: surface1,
    altSectionBkgColor: codeBg,
    sectionBkgColor2: surface2,
    taskBorderColor: primaryBorder,
    taskBkgColor: taskBkg,
    taskTextColor: bright,
    taskTextOutsideColor: fg,
    taskTextLightColor: bright,
    taskTextDarkColor: bright,
    activeTaskBorderColor: hOpencode,
    activeTaskBkgColor: activeTaskBkg,
    doneTaskBkgColor: surface3,
    doneTaskBorderColor: borderSolid,
    critBkgColor: critBkg,
    critBorderColor: red,
    todayLineColor: red,
    gridColor: borderSolid,
    errorBkgColor: mixHex(red, codeBg, 0.2),
    errorTextColor: bright,
    pie1: series[0],
    pie2: series[1],
    pie3: series[2],
    pie4: series[3],
    pie5: series[4],
    pie6: series[5],
    pie7: series[6],
    pie8: series[7],
    pieTitleTextColor: bright,
    pieSectionTextColor: contrastInk(series[0]),
    pieLegendTextColor: fg,
    pieStrokeColor: codeBg,
    pieOuterStrokeColor: borderStrong,
    git0: series[0],
    git1: series[1],
    git2: series[2],
    git3: series[3],
    git4: series[4],
    git5: series[5],
    git6: series[6],
    git7: series[7],
    gitBranchLabel0: contrastInk(series[0]),
    gitBranchLabel1: contrastInk(series[1]),
    gitBranchLabel2: contrastInk(series[2]),
    gitBranchLabel3: contrastInk(series[3]),
    gitBranchLabel4: contrastInk(series[4]),
    gitBranchLabel5: contrastInk(series[5]),
    gitBranchLabel6: contrastInk(series[6]),
    gitBranchLabel7: contrastInk(series[7]),
    commitLabelColor: fg,
    commitLabelBackground: surface1,
    tagLabelColor: bright,
    tagLabelBackground: surface2,
    tagLabelBorder: borderSolid,
    cScale0: surface2,
    cScale1: mixHex(accent, surface2, 0.22),
    cScale2: mixHex(hOpencode, surface2, 0.22),
    cScale3: mixHex(magenta, surface2, 0.22),
    cScale4: mixHex(green, surface2, 0.22),
    cScale5: mixHex(yellow, surface2, 0.22),
    cScale6: mixHex(red, surface2, 0.22),
    cScale7: surface3,
  };

  const config = {
    startOnLoad: false,
    securityLevel: "strict",
    suppressErrorRendering: true,
    dompurifyConfig: {
      FORBID_TAGS: [
        "style", "script", "img", "image", "iframe", "frame", "frameset",
        "object", "embed", "link", "meta", "base", "form", "input", "button",
        "textarea", "select", "audio", "video", "source", "track", "picture",
        "svg", "math",
      ],
      FORBID_ATTR: [
        "onerror", "onload", "onclick", "onmouseover", "onfocus", "onblur",
        "src", "srcset", "poster", "formaction", "action", "srcdoc",
      ],
    },
    theme: "base",
    themeVariables,
    flowchart: { useMaxWidth: true },
    sequence: { useMaxWidth: true },
    gantt: { useMaxWidth: true },
    er: { useMaxWidth: true },
    class: { useMaxWidth: true },
    state: { useMaxWidth: true },
    journey: { useMaxWidth: true },
    pie: { useMaxWidth: true },
    gitGraph: { useMaxWidth: true },
  };

  const themeSig = JSON.stringify([isLight ? "light" : "dark", prof?.id || S.theme, themeVariables]);
  return { themeSig, config };
}

// --- XSS & external-resource sanitization ---

function sanitizeStyleText(cssText) {
  let s = String(cssText || "");
  s = s.replace(/@import\b[^;]*(?:;|$)/gi, "");
  s = s.replace(/expression\s*\([^)]*\)/gi, "");
  s = s.replace(/behavior\s*:[^;]*(?:;|$)/gi, "");
  s = s.replace(/-moz-binding\s*:[^;]*(?:;|$)/gi, "");
  s = s.replace(/javascript\s*:/gi, "");
  // Allow only internal fragment url(#...) references (markers, clips, gradients).
  s = s.replace(/url\s*\(\s*(['"]?)([^)]*?)\1\s*\)/gi, (_m, q, target) => {
    const clean = String(target || "").replace(/[\u0000-\u001f\s]+/g, "");
    if (/^#[A-Za-z0-9_.:-]+$/.test(clean)) return `url(${q}${clean}${q})`;
    return "none";
  });
  return s;
}

function isSafeLinkHref(raw, tagName) {
  const clean = String(raw || "").replace(/[\u0000-\u001f\u007f]+/g, "").trim();
  if (!clean) return false;
  if (clean.startsWith("#")) return true;
  // Never permit external URLs on non-anchor elements (prevents remote image/use fetches).
  if (tagName !== "a") return false;
  return /^https?:\/\//i.test(clean);
}

function parseViewBoxDims(viewBox, widthAttr, heightAttr) {
  if (typeof viewBox === "string" && viewBox.trim()) {
    const parts = viewBox.trim().split(/[\s,]+/).map(Number);
    if (parts.length === 4 && parts[2] > 0 && parts[3] > 0 && parts.every(Number.isFinite)) {
      return { width: Math.ceil(parts[2]), height: Math.ceil(parts[3]) };
    }
  }
  const w = parseFloat(String(widthAttr || ""));
  const h = parseFloat(String(heightAttr || ""));
  return {
    width: Number.isFinite(w) && w > 0 ? Math.ceil(w) : 0,
    height: Number.isFinite(h) && h > 0 ? Math.ceil(h) : 0,
  };
}

function stripInlineMaxWidth(styleText) {
  return String(styleText || "")
    .replace(/(?:^|;)\s*max-width\s*:[^;]*/gi, "")
    .replace(/^;\s*/, "")
    .trim();
}

export function sanitizeMermaidSVG(svgMarkup) {
  const raw = String(svgMarkup || "").trim();
  if (!raw) throw new Error("Empty SVG output");

  if (typeof DOMParser === "function" && typeof XMLSerializer === "function") {
    const parser = new DOMParser();
    let doc = parser.parseFromString(raw, "image/svg+xml");
    let root = doc?.documentElement;
    if (!root || root.localName.toLowerCase() !== "svg" || doc.querySelector("parsererror")) {
      // Mermaid htmlLabels can emit HTML5 void elements (e.g. <br>) inside
      // <foreignObject>; parse via inert HTML5 SVG foreign-content mode, then
      // sanitize and re-serialize to strict well-formed XML.
      const htmlDoc = parser.parseFromString(raw, "text/html");
      const candidate = htmlDoc?.body?.firstElementChild;
      if (!candidate || candidate.localName.toLowerCase() !== "svg") {
        throw new Error("Invalid SVG output");
      }
      root = candidate;
    }

    const walk = (el) => {
      const children = Array.from(el.children || []);
      for (const child of children) {
        const tag = (child.localName || child.tagName || "").toLowerCase();
        if (FORBIDDEN_TAGS.has(tag)) {
          child.remove();
          continue;
        }
        if (tag === "style") {
          child.textContent = sanitizeStyleText(child.textContent);
        }
        const attrs = Array.from(child.attributes || []);
        for (const attr of attrs) {
          const name = attr.name.toLowerCase();
          if (name.startsWith("on") || STRIP_ATTRS.has(name)) {
            child.removeAttribute(attr.name);
            continue;
          }
          if (name === "style") {
            const safeStyle = sanitizeStyleText(attr.value);
            if (safeStyle) child.setAttribute("style", safeStyle);
            else child.removeAttribute("style");
            continue;
          }
          if (URL_ATTRS.has(name)) {
            if (!isSafeLinkHref(attr.value, tag)) {
              child.removeAttribute(attr.name);
            }
          }
        }
        if (tag === "a") {
          const href = child.getAttribute("href") || child.getAttribute("xlink:href");
          child.removeAttribute("target");
          if (href && /^https?:\/\//i.test(href.trim())) {
            child.setAttribute("rel", "noopener noreferrer");
          } else if (!href) {
            // Neutralize inert anchors left after stripping javascript: links.
            child.removeAttribute("rel");
            child.style?.removeProperty?.("cursor");
          }
        }
        walk(child);
      }
    };

    // Sanitize root <svg> attributes too.
    for (const attr of Array.from(root.attributes || [])) {
      const name = attr.name.toLowerCase();
      if (name.startsWith("on") || STRIP_ATTRS.has(name)) {
        root.removeAttribute(attr.name);
      } else if (name === "style") {
        const cleaned = stripInlineMaxWidth(sanitizeStyleText(attr.value));
        if (cleaned) root.setAttribute("style", cleaned);
        else root.removeAttribute("style");
      }
    }

    walk(root);

    const dims = parseViewBoxDims(
      root.getAttribute("viewBox"),
      root.getAttribute("width"),
      root.getAttribute("height"),
    );
    if (dims.width > 0 && dims.height > 0) {
      root.setAttribute("width", String(dims.width));
      root.setAttribute("height", String(dims.height));
    }
    const baseId = root.getAttribute("id") || "";
    const serialized = new XMLSerializer().serializeToString(root);
    return { svg: serialized, width: dims.width, height: dims.height, baseId };
  }

  // Fallback sanitizer for non-DOM test environments (Node ui_test.mjs).
  let s = raw;
  if (!/^<svg\b/i.test(s)) throw new Error("Invalid SVG output");
  const pairedRe = new RegExp(`<(${Array.from(FORBIDDEN_TAGS).join("|")})\\b[^>]*>[\\s\\S]*?<\\/\\1\\s*>`, "gi");
  const selfRe = new RegExp(`<(${Array.from(FORBIDDEN_TAGS).join("|")})\\b[^>]*\\/?>`, "gi");
  let prev;
  do {
    prev = s;
    s = s.replace(pairedRe, "").replace(selfRe, "");
  } while (s !== prev);

  s = s.replace(/<style\b([^>]*)>([\s\S]*?)<\/style\s*>/gi, (_m, attrs, css) => `<style${attrs}>${sanitizeStyleText(css)}</style>`);
  s = s.replace(/\s+on[a-z0-9_-]+\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)/gi, "");
  s = s.replace(/\s+(?:srcdoc|formaction|action|ping|target)\s*=\s*(?:"[^"]*"|'[^']*'|[^\s>]+)/gi, "");
  s = s.replace(/\s+style\s*=\s*("([^"]*)"|'([^']*)')/gi, (_m, _q, dq, sq) => {
    const cleaned = sanitizeStyleText(dq !== undefined ? dq : sq);
    return cleaned ? ` style="${cleaned.replace(/"/g, "&quot;")}"` : "";
  });
  s = s.replace(/<([a-zA-Z][\w:-]*)([^>]*)>/g, (match, tag, attrs) => {
    const lowTag = tag.toLowerCase();
    const cleanedAttrs = attrs.replace(/\s+((?:xlink:)?href|src|data|poster)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))/gi, (am, attrName, dq, sq, bare) => {
      const val = dq !== undefined ? dq : (sq !== undefined ? sq : bare);
      if (!isSafeLinkHref(val, lowTag)) return "";
      return ` ${attrName}="${val.replace(/"/g, "&quot;")}"`;
    });
    return `<${tag}${cleanedAttrs}>`;
  });

  const openTag = s.match(/^<svg\b([^>]*)>/i)?.[1] || "";
  const vb = openTag.match(/\bviewBox\s*=\s*["']([^"']+)["']/i)?.[1] || "";
  const wAttr = openTag.match(/\bwidth\s*=\s*["']([^"']+)["']/i)?.[1] || "";
  const hAttr = openTag.match(/\bheight\s*=\s*["']([^"']+)["']/i)?.[1] || "";
  const baseId = openTag.match(/\bid\s*=\s*["']([^"']+)["']/i)?.[1] || "";
  const dims = parseViewBoxDims(vb, wAttr, hAttr);
  return { svg: s, width: dims.width, height: dims.height, baseId };
}

function instantiateSVG(svgMarkup, baseId) {
  if (!baseId) return svgMarkup;
  const instId = `${baseId}-i${++mountSeq}`;
  const escaped = baseId.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  return svgMarkup.replace(new RegExp(`${escaped}(?![0-9])`, "g"), instId);
}

export function mountMermaidSVG(container, svgMarkup, baseId, dims = null) {
  if (!container || !svgMarkup) return false;
  const inst = instantiateSVG(svgMarkup, baseId);
  if (dims && dims.width > 0 && dims.height > 0 && container.style?.setProperty) {
    container.style.setProperty("--mmd-w", `${dims.width}px`);
    container.style.setProperty("--mmd-h", `${dims.height}px`);
  }
  if (typeof DOMParser === "function" && typeof document !== "undefined" && typeof document.importNode === "function") {
    const doc = new DOMParser().parseFromString(inst, "image/svg+xml");
    const root = doc?.documentElement;
    if (!root || root.localName.toLowerCase() !== "svg" || doc.querySelector("parsererror")) {
      return false;
    }
    const imported = document.importNode(root, true);
    container.replaceChildren(imported);
    return true;
  }
  // Test-only lightweight container fallback without DOMParser.
  container._svgMarkup = inst;
  if ("textContent" in container) container.textContent = "";
  return true;
}

// --- Lazy vendor loader ---

export function loadMermaid() {
  if (mermaidOverride) return Promise.resolve(mermaidOverride);
  if (typeof globalThis !== "undefined" && globalThis.mermaid && typeof globalThis.mermaid.render === "function") {
    return Promise.resolve(globalThis.mermaid);
  }
  if (mermaidLoadPromise) return mermaidLoadPromise;
  mermaidLoadPromise = new Promise((resolve, reject) => {
    const cssLink = typeof document !== "undefined" ? document.getElementById("ax-ui-css") : null;
    if (!cssLink || !cssLink.href || !document.head) {
      mermaidLoadPromise = null;
      reject(new Error("Mermaid asset loader unavailable"));
      return;
    }
    const url = new URL("mermaid.min.js", cssLink.href).href;
    const tag = document.createElement("script");
    tag.src = url;
    const timer = setTimeout(() => tag.onerror(), 20000);
    tag.onload = () => {
      clearTimeout(timer);
      const api = globalThis.mermaid;
      if (api && typeof api.render === "function") {
        resolve(api);
      } else {
        mermaidLoadPromise = null;
        tag.remove();
        reject(new Error("Mermaid bundle did not initialize"));
      }
    };
    tag.onerror = () => {
      clearTimeout(timer);
      mermaidLoadPromise = null;
      tag.remove();
      reject(new Error("Failed to load Mermaid renderer"));
    };
    document.head.appendChild(tag);
  });
  return mermaidLoadPromise;
}

// --- Cache & serialized rendering ---

function cacheKey(source, themeSig) {
  return `${themeSig}\0${source}`;
}

function getCachedEntry(source, themeSig) {
  const key = cacheKey(source, themeSig);
  if (!svgCache.has(key)) return null;
  const val = svgCache.get(key);
  svgCache.delete(key);
  svgCache.set(key, val);
  return val;
}

function setCachedEntry(source, themeSig, val) {
  const key = cacheKey(source, themeSig);
  if (svgCache.has(key)) svgCache.delete(key);
  svgCache.set(key, val);
  if (svgCache.size > MAX_SVG_CACHE) {
    const oldest = svgCache.keys().next().value;
    if (oldest !== undefined) svgCache.delete(oldest);
  }
}

function formatMermaidError(err) {
  const raw = String(err?.str || err?.message || err || "").replace(/\r\n?/g, "\n").trim();
  if (!raw) return "Mermaid diagram syntax error.";
  const firstLine = raw.split("\n").map((l) => l.trim()).find(Boolean) || "Mermaid diagram syntax error.";
  const compact = firstLine.replace(/\s+/g, " ");
  return compact.length > 180 ? compact.slice(0, 177) + "…" : compact;
}

function cleanupStrayMermaidNodes(renderId, sandbox) {
  try { sandbox?.remove?.(); } catch {}
  if (typeof document === "undefined" || typeof document.getElementById !== "function") return;
  for (const strayId of [renderId, `d${renderId}`]) {
    try {
      const node = document.getElementById(strayId);
      if (node && (!node.closest || !node.closest(".md-mermaid-stage, .lb-svg-wrap"))) {
        node.remove();
      }
    } catch {}
  }
}

export function renderMermaidSource(source, themeInfo = buildMermaidThemeConfig()) {
  const { themeSig, config } = themeInfo;
  const cached = getCachedEntry(source, themeSig);
  if (cached) return Promise.resolve(cached);

  const key = cacheKey(source, themeSig);
  if (inFlight.has(key)) return inFlight.get(key);

  const job = (async () => {
    const api = await loadMermaid();
    const result = await (renderQueue = renderQueue.catch(() => {}).then(async () => {
      const again = getCachedEntry(source, themeSig);
      if (again) return again;

      const renderId = `ax-mmd-${++renderSeq}`;
      let sandbox = null;
      try {
        if (lastInitThemeSig !== themeSig && typeof api.initialize === "function") {
          api.initialize(config);
          lastInitThemeSig = themeSig;
        }
        if (typeof document !== "undefined" && document.body && typeof document.createElement === "function") {
          sandbox = document.createElement("div");
          // Provide a realistic layout width so container-sized diagrams (e.g. Gantt)
          // compute crisp dimensions instead of collapsing to 1px.
          sandbox.style.cssText = "position:fixed;left:-99999px;top:0;width:784px;visibility:hidden;pointer-events:none;";
          sandbox.setAttribute("aria-hidden", "true");
          document.body.appendChild(sandbox);
        }
        const out = sandbox ? await api.render(renderId, source, sandbox) : await api.render(renderId, source);
        const svgStr = typeof out === "string" ? out : out?.svg;
        const sanitized = sanitizeMermaidSVG(svgStr);
        const entry = {
          ok: true,
          svg: sanitized.svg,
          width: sanitized.width,
          height: sanitized.height,
          baseId: sanitized.baseId || renderId,
        };
        setCachedEntry(source, themeSig, entry);
        return entry;
      } catch (err) {
        const entry = { ok: false, error: formatMermaidError(err) };
        setCachedEntry(source, themeSig, entry);
        return entry;
      } finally {
        cleanupStrayMermaidNodes(renderId, sandbox);
      }
    }));
    return result;
  })();

  const tracked = job.catch((err) => ({ ok: false, error: formatMermaidError(err) })).finally(() => {
    inFlight.delete(key);
  });
  inFlight.set(key, tracked);
  return tracked;
}

// --- Block state management & scroll-stable hydration ---

function rememberSourcePref(prefKey, showSource) {
  if (!prefKey) return;
  if (showSource) {
    sourceViewPrefs.delete(prefKey);
    sourceViewPrefs.add(prefKey);
    if (sourceViewPrefs.size > MAX_PREF_CACHE) {
      const oldest = sourceViewPrefs.values().next().value;
      if (oldest !== undefined) sourceViewPrefs.delete(oldest);
    }
  } else {
    sourceViewPrefs.delete(prefKey);
  }
}

function blockPrefKey(block, occ, scopeId) {
  const b64 = block?.dataset?.mermaidB64 || "";
  return b64 ? `${scopeId}:${occ}:${b64}` : "";
}

function applyBlockEntry(block, entry, themeSig, showSource) {
  const stage = block.querySelector(".md-mermaid-stage");
  const srcEl = block.querySelector(".md-mermaid-src");
  const errEl = block.querySelector(".md-mermaid-err");
  const toggleBtn = block.querySelector("[data-mermaid-toggle]");
  const expandBtn = block.querySelector("[data-mermaid-expand]");

  block.dataset.mermaidTheme = themeSig;

  if (!entry || !entry.ok) {
    block.classList?.add("is-error");
    block.classList?.remove("is-rendered", "is-source");
    block._mermaidEntry = null;
    if (errEl) {
      errEl.textContent = entry?.error || "Mermaid diagram error.";
      errEl.hidden = false;
    }
    if (stage) {
      stage.hidden = true;
      stage.replaceChildren?.();
    }
    if (srcEl) srcEl.hidden = false;
    if (toggleBtn) toggleBtn.hidden = true;
    if (expandBtn) expandBtn.hidden = true;
    return;
  }

  block.classList?.remove("is-error");
  block.classList?.add("is-rendered");
  block._mermaidEntry = entry;
  if (errEl) {
    errEl.hidden = true;
    errEl.textContent = "";
  }
  if (stage) {
    mountMermaidSVG(stage, entry.svg, entry.baseId, entry);
  }
  if (toggleBtn) toggleBtn.hidden = false;
  if (expandBtn) expandBtn.hidden = false;
  setMermaidBlockView(block, showSource, false);
}

export function setMermaidBlockView(block, showSource, persist = true) {
  if (!block) return;
  const stage = block.querySelector(".md-mermaid-stage");
  const srcEl = block.querySelector(".md-mermaid-src");
  const toggleBtn = block.querySelector("[data-mermaid-toggle]");
  const sourceMode = !!showSource;
  block.dataset.mermaidView = sourceMode ? "source" : "diagram";
  block.classList?.toggle("is-source", sourceMode);
  if (stage) stage.hidden = sourceMode;
  if (srcEl) srcEl.hidden = !sourceMode;
  if (toggleBtn) {
    toggleBtn.textContent = sourceMode ? "Diagram" : "Source";
    toggleBtn.setAttribute?.("aria-pressed", String(sourceMode));
  }
  if (persist && block.dataset.mermaidPrefKey) {
    rememberSourcePref(block.dataset.mermaidPrefKey, sourceMode);
  }
}

export function toggleMermaidBlockView(block) {
  if (!block || !block._mermaidEntry?.ok) return;
  const currentlySource = block.dataset.mermaidView === "source";
  setMermaidBlockView(block, !currentlySource, true);
}

export function collectMermaidLightboxItems(clickedBlock) {
  if (!clickedBlock || !clickedBlock._mermaidEntry?.ok) return null;
  const scope = clickedBlock.closest?.(".surf-stream, #preview-scroll, .surf-live-guts") || clickedBlock;
  const nodes = scope === clickedBlock
    ? [clickedBlock]
    : Array.from(scope.querySelectorAll?.('.md-mermaid-block[data-mermaid="1"]') || []);
  const items = [];
  let startIdx = 0;
  for (const el of nodes) {
    const entry = el._mermaidEntry;
    if (!entry?.ok) continue;
    if (el === clickedBlock) startIdx = items.length;
    items.push({
      kind: "mermaid",
      svg: entry.svg,
      width: entry.width,
      height: entry.height,
      baseId: entry.baseId,
      source: decodeMermaidB64(el.dataset.mermaidB64 || ""),
      name: "Mermaid diagram",
    });
  }
  if (!items.length) return null;
  return { items, index: startIdx };
}

function adjustScrollAfterMutate(scrollEl, block, opts, mutate) {
  if (!scrollEl || !block) {
    mutate();
    return;
  }
  const pinned = typeof opts?.isPinnedBottom === "function"
    ? opts.isPinnedBottom()
    : (scrollEl.scrollTop + scrollEl.clientHeight >= scrollEl.scrollHeight - 24);
  const blockRect = !pinned && typeof block.getBoundingClientRect === "function" ? block.getBoundingClientRect() : null;
  const scRect = !pinned && typeof scrollEl.getBoundingClientRect === "function" ? scrollEl.getBoundingClientRect() : null;
  const prevHeight = blockRect ? blockRect.height : 0;
  const aboveViewport = !!(blockRect && scRect && blockRect.top < scRect.top + 8);

  mutate();

  if (pinned) {
    scrollEl.scrollTop = scrollEl.scrollHeight;
  } else if (aboveViewport) {
    const nextHeight = block.getBoundingClientRect().height;
    const delta = nextHeight - prevHeight;
    if (delta) scrollEl.scrollTop += delta;
  }
}

export function hydrateMermaid(root, opts = {}) {
  if (!root || typeof root.querySelectorAll !== "function") return [];
  const blocks = Array.from(root.querySelectorAll('.md-mermaid-block[data-mermaid="1"]'));
  if (!blocks.length) return [];

  const themeInfo = buildMermaidThemeConfig();
  const { themeSig } = themeInfo;
  const scopeId = opts.scopeId || root.id || root.closest?.("[data-pane-id]")?.dataset?.paneId || "doc";
  const occCounts = new Map();
  const pending = [];

  for (const block of blocks) {
    if (block.dataset.mermaidClosed !== "1") continue;
    const b64 = block.dataset.mermaidB64 || "";
    const source = decodeMermaidB64(b64);
    if (!source.trim()) continue;

    const occ = occCounts.get(b64) || 0;
    occCounts.set(b64, occ + 1);
    const prefKey = blockPrefKey(block, occ, scopeId);
    block.dataset.mermaidPrefKey = prefKey;

    const hasSearchHit = !!block.querySelector?.("pre mark.pv-hit");
    const wantSource = block.dataset.mermaidView === "source"
      ? true
      : (block.dataset.mermaidView === "diagram"
        ? false
        : (sourceViewPrefs.has(prefKey) || hasSearchHit));

    if (block.dataset.mermaidTheme === themeSig && (block._mermaidEntry || block.classList?.contains("is-error"))) {
      continue;
    }

    const cached = getCachedEntry(source, themeSig);
    if (cached) {
      applyBlockEntry(block, cached, themeSig, wantSource);
      continue;
    }

    const reqToken = `${themeSig}:${++mountSeq}`;
    block._mermaidReqToken = reqToken;
    const scrollEl = opts.scrollEl || block.closest?.(".surf-scroll, #preview-scroll") || null;

    const p = renderMermaidSource(source, themeInfo).then((entry) => {
      if (block.isConnected === false || block._mermaidReqToken !== reqToken) return;
      const latestWantSource = block.dataset.mermaidView === "source"
        ? true
        : (block.dataset.mermaidView === "diagram" ? false : wantSource);
      adjustScrollAfterMutate(scrollEl, block, opts, () => {
        applyBlockEntry(block, entry, themeSig, latestWantSource);
      });
    });
    pending.push(p);
  }
  return pending;
}

export function applyMermaidTheme() {
  if (typeof document === "undefined" || typeof document.querySelectorAll !== "function") return [];
  const tasks = [];
  const scopes = new Set();
  for (const block of document.querySelectorAll('.md-mermaid-block[data-mermaid="1"][data-mermaid-closed="1"]')) {
    const scope = block.closest?.("#pv-body-host, .surf-turns, .surf-status-dock") || document.body || document.documentElement;
    if (scope) scopes.add(scope);
  }
  for (const scope of scopes) {
    tasks.push(...hydrateMermaid(scope));
  }

  // Re-render open Mermaid lightbox diagram if active.
  const lbWrap = document.getElementById?.("modal-backdrop")?.querySelector?.('[data-mermaid-lightbox="1"]');
  const activeItem = S.modal?.type === "media" ? S.modal.items?.[S.modal.index] : null;
  if (lbWrap && activeItem?.kind === "mermaid" && activeItem.source) {
    const themeInfo = buildMermaidThemeConfig();
    const p = renderMermaidSource(activeItem.source, themeInfo).then((entry) => {
      if (!entry?.ok || !lbWrap.isConnected) return;
      activeItem.svg = entry.svg;
      activeItem.width = entry.width;
      activeItem.height = entry.height;
      activeItem.baseId = entry.baseId;
      mountMermaidSVG(lbWrap, entry.svg, entry.baseId, entry);
    });
    tasks.push(p);
  }
  return tasks;
}

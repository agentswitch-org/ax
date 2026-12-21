(function(root) {
  "use strict";

  function esc(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    }[c]));
  }

  function highlight(text, q) {
    const str = String(text == null ? "" : text);
    if (!q) return esc(str);
    const low = str.toLowerCase();
    const ql = q.toLowerCase();
    if (!ql) return esc(str);
    let res = "";
    let pos = 0;
    let idx;
    while ((idx = low.indexOf(ql, pos)) !== -1) {
      res += esc(str.slice(pos, idx)) + `<mark class="pv-hit">${esc(str.slice(idx, idx + ql.length))}</mark>`;
      pos = idx + ql.length;
    }
    return res + esc(str.slice(pos));
  }

  function base64UTF8(str) {
    try {
      return btoa(unescape(encodeURIComponent(str)));
    } catch {
      return "";
    }
  }

  const FILE_ICON_SVG = `<svg class="md-file-ico" width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4 2.5h5.5L13 6v7.5a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-10a1 1 0 0 1 1-1z"/><path d="M9.5 2.5V6H13"/></svg>`;

  const MEDIA_EXT_KIND = {
    png: "image", jpg: "image", jpeg: "image", gif: "image", webp: "image", avif: "image", bmp: "image", ico: "image", svg: "image",
    mp4: "video", m4v: "video", webm: "video", mov: "video",
    mp3: "audio", wav: "audio", ogg: "audio", m4a: "audio", flac: "audio",
    pdf: "pdf",
  };

  let activeRenderOpts = null;

  function normalizeMediaPath(raw) {
    let s = String(raw || "").trim();
    if (!s || /[\x00-\x1f]/.test(s)) return "";
    // Markdown destinations can be bracketed, escaped, and followed by a title.
    s = s.replace(/\s+(?:"[^"\n]*"|'[^'\n]*')$/, "").replace(/\\([() ])/g, "$1");
    if ((s.startsWith("\"") && s.endsWith("\"")) || (s.startsWith("'") && s.endsWith("'")) || (s.startsWith("<") && s.endsWith(">"))) {
      s = s.slice(1, -1).trim();
    }
    if (/^https?:\/\//i.test(s)) {
      try {
        const u = new URL(s);
        return !u.username && !u.password ? u.href : "";
      } catch { return ""; }
    }
    s = s.replace(/^file:\/\/(?:localhost)?(?=\/)/i, "").replace(/^sandbox:(?=\/)/i, "");
    s = s.split(/[?#]/, 1)[0];
    try { s = decodeURIComponent(s); } catch {}
    if (/^[a-z][\w+.-]*:/i.test(s) && !/^[A-Za-z]:[\\/]/.test(s)) return "";
    if (/^[\\/]{2}|[\x00-\x1f]/.test(s)) return "";
    return s.trim();
  }

  function mediaKindForCleanPath(clean) {
    if (!clean) return "";
    const base = clean.split(/[\\/]/).pop() || "";
    const dot = base.lastIndexOf(".");
    if (dot <= 0 || dot === base.length - 1) return "";
    const ext = base.slice(dot + 1).toLowerCase();
    return Object.hasOwn(MEDIA_EXT_KIND, ext) ? MEDIA_EXT_KIND[ext] : "";
  }

  function mediaRef(raw, imageSyntax = false) {
    const path = normalizeMediaPath(raw);
    if (!path) return null;
    const external = /^https?:\/\//i.test(path);
    let file = path, origin = "", kind = "";
    if (external) {
      const u = new URL(path);
      // The viewport only permits HTTPS media. Keep insecure URLs as
      // ordinary links rather than rendering a guaranteed broken player.
      if (u.protocol !== "https:") return null;
      origin = u.host;
      file = u.searchParams.get("filename") || u.pathname;
      try { file = decodeURIComponent(file); } catch {}
      kind = mediaKindForCleanPath(file) || mediaKindForCleanPath("x." + u.searchParams.get("format")) || (imageSyntax ? "image" : "");
      if (kind !== "image" && kind !== "video") return null;
    } else {
      kind = mediaKindForCleanPath(file);
    }
    if (!kind) return null;
    const name = file.split(/[\\/]/).filter(Boolean).pop() || origin || path;
    return { path, kind, name, origin };
  }

  function mediaKindForPath(raw) {
    return mediaRef(raw)?.kind || "";
  }

  function mediaTarget(raw, imageSyntax = false) {
    if (!activeRenderOpts?.mediaURL) return null;
    const ref = mediaRef(raw, imageSyntax);
    if (!ref) return null;
    // Never proxy external links through a Session owner. Only the explicit
    // lightbox action can contact the origin, not rendering the transcript.
    const url = ref.origin ? ref.path : activeRenderOpts.mediaURL(ref.path);
    if (!url) return null;
    const refs = activeRenderOpts.mediaRefs;
    if (refs && !ref.origin && refs.size < 12) refs.set(ref.path, ref);
    const attrs = `data-media-open="1" data-media-src="${esc(url)}" data-media-path="${esc(ref.path)}" data-media-kind="${ref.kind}" data-media-name="${esc(ref.name)}"`;
    return { ...ref, url, attrs };
  }

  function mediaLink(ref, label) {
    const site = ref.origin ? `<span class="md-file-line">${esc(ref.origin)}</span>` : "";
    return `<button type="button" class="md-file-link md-media-link" ${ref.attrs} title="Preview ${esc(ref.name)}">${FILE_ICON_SVG}<span>${label}</span>${site}</button>`;
  }

  function extractMediaRefs(rawText) {
    const refs = new Map();
    render(rawText, "", { mediaURL: path => path, mediaRefs: refs });
    return [...refs.values()];
  }

  function renderPlain(text, q) {
    if (!activeRenderOpts?.mediaURL || !text.includes(".")) return highlight(text, q);
    let result = "", pos = 0;
    // Match only whole path tokens, never pieces of a larger URL or code block.
    const tokens = /(?:^|[\s([{"'<])([^\s<>"'`()[\]{}]+\.[a-z0-9]{2,5})(?=$|[\s)>\]}"'.,;:!?])/gi;
    for (const m of text.matchAll(tokens)) {
      const ref = mediaTarget(m[1]);
      if (!ref || ref.origin || !["image", "video"].includes(ref.kind)) continue;
      const end = m.index + m[0].length;
      result += highlight(text.slice(pos, end - m[1].length), q) + mediaLink(ref, highlight(m[1], q));
      pos = end;
    }
    return result + highlight(text.slice(pos), q);
  }

  // A filename used as a link label is not another media destination.
  // Keep its formatting without injecting buttons into the enclosing link.
  function renderLabel(text, q) {
    const prev = activeRenderOpts;
    activeRenderOpts = null;
    try { return renderInline(text, q); }
    finally { activeRenderOpts = prev; }
  }

  function renderImage(altRaw, srcRaw, q, destination = null) {
    const src = srcRaw.trim();
    const norm = normalizeMediaPath(src);
    const base = norm.split(/[\\/]/).filter(Boolean).pop() || norm;
    const alt = altRaw.trim() || destination?.name || base;
    const thumb = mediaTarget(src, true);
    const ref = destination || thumb;
    if (ref && (ref.kind === "image" || ref.kind === "video")) {
      if (thumb?.kind === "image" && !thumb.origin) {
        activeRenderOpts.inlineSeen?.add(thumb.path);
        activeRenderOpts.inlineSeen?.add(ref.path);
        return `<button type="button" class="md-inline-media" ${ref.attrs} title="Preview ${esc(ref.name)}"><img src="${esc(thumb.url)}&amp;thumbnail=1" alt="${esc(alt)}" loading="lazy" decoding="async"><span class="md-inline-media-cap">${ref.kind === "video" ? "Play · " : ""}${highlight(alt, q)}${ref.origin ? ` · ${esc(ref.origin)}` : ""}</span></button>`;
      }
      return mediaLink(ref, highlight(altRaw.trim() || ref.name, q));
    }
    if (norm && !/^(https?:|data:|javascript:)/i.test(src)) {
      return `<button type="button" class="md-file-link" data-copy-path="${esc(norm)}" title="Click to copy path: ${esc(norm)}">${FILE_ICON_SVG}<span>${highlight(alt, q)}</span></button>`;
    }
    if (/^https?:\/\//i.test(src)) {
      return `<a class="md-link" href="${esc(src)}" target="_blank" rel="noopener noreferrer" title="${esc(src)}">${highlight(alt || src, q)}</a>`;
    }
    return highlight(alt, q);
  }

  function parseFileHref(href) {
    let rest = href.slice("file://".length);
    let hash = "";
    const hashIdx = rest.indexOf("#");
    if (hashIdx >= 0) {
      hash = rest.slice(hashIdx + 1);
      rest = rest.slice(0, hashIdx);
    }
    try { rest = decodeURIComponent(rest); } catch {}
    let lineRange = "";
    const lm = hash.match(/^L(\d+)(?:-L?(\d+))?$/i);
    if (lm) {
      lineRange = lm[2] ? `${lm[1]}-${lm[2]}` : lm[1];
    }
    const copyTarget = lineRange ? `${rest}:${lineRange}` : rest;
    const base = rest.split("/").filter(Boolean).pop() || rest;
    return { path: rest, lineRange, copyTarget, base };
  }

  function renderLink(labelRaw, hrefRaw, q) {
    const href = hrefRaw.trim();
    const ref = mediaTarget(href);
    if (ref && (ref.kind === "image" || ref.kind === "video")) {
      const label = labelRaw.trim();
      const thumb = label.startsWith("![") && parseLinkAt(label, 1);
      if (thumb && thumb.end === label.length) return renderImage(thumb.label, thumb.href, q, ref);
      return mediaLink(ref, highlight(label || ref.name, q));
    }
    if (/^file:\/\//i.test(href)) {
      const info = parseFileHref(href);
      const labelText = labelRaw.trim() || info.base;
      const showLine = info.lineRange && !labelText.includes(":" + info.lineRange) && !labelText.includes("#L" + info.lineRange);
      return `<button type="button" class="md-file-link" data-copy-path="${esc(info.copyTarget)}" title="Click to copy path: ${esc(info.copyTarget)}">${FILE_ICON_SVG}<span>${renderLabel(labelText, q)}</span>${showLine ? `<span class="md-file-line">:${esc(info.lineRange)}</span>` : ""}</button>`;
    }
    if (/^(https?:\/\/|mailto:)/i.test(href)) {
      return `<a class="md-link" href="${esc(href)}" target="_blank" rel="noopener noreferrer" title="${esc(href)}">${renderLabel(labelRaw, q)}</a>`;
    }
    // Reject unsafe schemes (javascript:, data:, etc.) safely to plain text.
    return renderLabel(labelRaw, q);
  }

  // Find matching delimiter outside backtick code spans.
  function findClosingDelim(s, start, delim) {
    const n = s.length;
    const dlen = delim.length;
    let i = start;
    while (i < n) {
      if (s[i] === "\\" && i + 1 < n) {
        i += 2;
        continue;
      }
      if (s[i] === "`") {
        let ticks = 0;
        while (i + ticks < n && s[i + ticks] === "`") ticks++;
        const close = findClosingTicks(s, i + ticks, ticks);
        if (close >= 0) {
          i = close + ticks;
          continue;
        }
        i += ticks;
        continue;
      }
      if (s.startsWith(delim, i)) {
        // Closing delimiter cannot follow whitespace for emphasis markers.
        if (i > start && !/\s/.test(s[i - 1])) {
          // For single * or _, avoid matching inside ** or __ unless exact match.
          if (dlen === 1 && s[i + 1] === delim) {
            i += 2;
            continue;
          }
          return i;
        }
      }
      i++;
    }
    return -1;
  }

  function findClosingTicks(s, start, count) {
    const n = s.length;
    let i = start;
    while (i < n) {
      if (s[i] === "`") {
        let run = 0;
        while (i + run < n && s[i + run] === "`") run++;
        if (run === count) return i;
        i += run;
        continue;
      }
      i++;
    }
    return -1;
  }

  function parseLinkAt(s, start) {
    const n = s.length;
    if (s[start] !== "[") return null;
    let i = start + 1;
    let depth = 1;
    while (i < n && depth > 0) {
      if (s[i] === "\\" && i + 1 < n) { i += 2; continue; }
      if (s[i] === "`") {
        let ticks = 0;
        while (i + ticks < n && s[i + ticks] === "`") ticks++;
        const close = findClosingTicks(s, i + ticks, ticks);
        if (close >= 0) { i = close + ticks; continue; }
        i += ticks;
        continue;
      }
      if (s[i] === "[") depth++;
      else if (s[i] === "]") depth--;
      i++;
    }
    if (depth !== 0) return null;
    const labelEnd = i - 1;
    if (s[i] !== "(") return null;
    i++;
    let parenDepth = 1;
    const urlStart = i;
    while (i < n && parenDepth > 0) {
      if (s[i] === "\\" && i + 1 < n) { i += 2; continue; }
      if (s[i] === "\n") return null;
      if (s[i] === "(") parenDepth++;
      else if (s[i] === ")") parenDepth--;
      i++;
    }
    if (parenDepth !== 0) return null;
    const urlEnd = i - 1;
    return {
      label: s.slice(start + 1, labelEnd),
      href: s.slice(urlStart, urlEnd),
      end: i,
    };
  }

  function isWordChar(ch) {
    return !!ch && /[A-Za-z0-9_]/.test(ch);
  }

  function renderInline(text, q) {
    const s = String(text == null ? "" : text);
    const n = s.length;
    let out = "";
    let plain = "";
    let i = 0;

    const flush = () => {
      if (plain) {
        out += renderPlain(plain, q);
        plain = "";
      }
    };

    while (i < n) {
      const ch = s[i];

      // 1. Backslash escape
      if (ch === "\\" && i + 1 < n && /[\\`*_{}\[\]()#+\-.!~|<>]/.test(s[i + 1])) {
        plain += s[i + 1];
        i += 2;
        continue;
      }

      // 2. Inline code span (`...` or ``...``)
      if (ch === "`") {
        let ticks = 0;
        while (i + ticks < n && s[i + ticks] === "`") ticks++;
        const close = findClosingTicks(s, i + ticks, ticks);
        if (close >= 0) {
          flush();
          let code = s.slice(i + ticks, close);
          if (code.length >= 2 && code[0] === " " && code[code.length - 1] === " " && /[^ ]/.test(code)) {
            code = code.slice(1, -1);
          }
          const formatted = `<code class="md-code">${highlight(code, q)}</code>`;
          const ref = code.length <= 2048 && mediaTarget(code);
          out += ref && (ref.kind === "image" || ref.kind === "video") ? mediaLink(ref, formatted) : formatted;
          i = close + ticks;
          continue;
        }
        plain += s.slice(i, i + ticks);
        i += ticks;
        continue;
      }

      // 3. Markdown image ![alt](src)
      if (ch === "!" && s[i + 1] === "[") {
        const img = parseLinkAt(s, i + 1);
        if (img) {
          flush();
          out += renderImage(img.label, img.href, q);
          i = img.end;
          continue;
        }
      }

      // 4. Markdown link [label](href)
      if (ch === "[") {
        const link = parseLinkAt(s, i);
        if (link) {
          flush();
          out += renderLink(link.label, link.href, q);
          i = link.end;
          continue;
        }
      }

      // 4. Bare URL autolink https://... or http://...
      if ((ch === "h" || ch === "H") && /^https?:\/\/[^\s<>()]+/i.test(s.slice(i))) {
        const prev = i > 0 ? s[i - 1] : "";
        if (!isWordChar(prev)) {
          const m = s.slice(i).match(/^https?:\/\/[^\s<>()]+/i);
          if (m) {
            let url = m[0];
            while (/[.,;:!?]$/.test(url)) url = url.slice(0, -1);
            flush();
            const ref = mediaTarget(url);
            out += ref ? mediaLink(ref, highlight(ref.name, q))
              : `<a class="md-link" href="${esc(url)}" target="_blank" rel="noopener noreferrer" title="${esc(url)}">${highlight(url, q)}</a>`;
            i += url.length;
            continue;
          }
        }
      }

      // 5. Bold + Italic (***...***)
      if (s.startsWith("***", i) && i + 3 < n && !/\s/.test(s[i + 3])) {
        const close = findClosingDelim(s, i + 3, "***");
        if (close > i + 3) {
          flush();
          out += `<strong><em>${renderInline(s.slice(i + 3, close), q)}</em></strong>`;
          i = close + 3;
          continue;
        }
      }

      // 6. Strong (**...** or __...__)
      if (s.startsWith("**", i) && i + 2 < n && !/\s/.test(s[i + 2])) {
        const close = findClosingDelim(s, i + 2, "**");
        if (close > i + 2) {
          flush();
          out += `<strong>${renderInline(s.slice(i + 2, close), q)}</strong>`;
          i = close + 2;
          continue;
        }
      }
      if (s.startsWith("__", i) && i + 2 < n && !/\s/.test(s[i + 2]) && !isWordChar(s[i - 1])) {
        const close = findClosingDelim(s, i + 2, "__");
        if (close > i + 2 && !isWordChar(s[close + 2])) {
          flush();
          out += `<strong>${renderInline(s.slice(i + 2, close), q)}</strong>`;
          i = close + 2;
          continue;
        }
      }

      // 7. Strikethrough (~~...~~)
      if (s.startsWith("~~", i) && i + 2 < n && !/\s/.test(s[i + 2])) {
        const close = findClosingDelim(s, i + 2, "~~");
        if (close > i + 2) {
          flush();
          out += `<del>${renderInline(s.slice(i + 2, close), q)}</del>`;
          i = close + 2;
          continue;
        }
      }

      // 8. Emphasis (*...* or _..._)
      if (ch === "*" && s[i + 1] !== "*" && i + 1 < n && !/\s/.test(s[i + 1])) {
        const close = findClosingDelim(s, i + 1, "*");
        if (close > i + 1) {
          flush();
          out += `<em>${renderInline(s.slice(i + 1, close), q)}</em>`;
          i = close + 1;
          continue;
        }
      }
      if (ch === "_" && s[i + 1] !== "_" && i + 1 < n && !/\s/.test(s[i + 1]) && !isWordChar(s[i - 1])) {
        const close = findClosingDelim(s, i + 1, "_");
        if (close > i + 1 && !isWordChar(s[close + 1])) {
          flush();
          out += `<em>${renderInline(s.slice(i + 1, close), q)}</em>`;
          i = close + 1;
          continue;
        }
      }

      plain += ch;
      i++;
    }
    flush();
    return out;
  }

  // --- Lightweight Token-Based Syntax Highlighter (Zero External Deps, Zero XSS) ---
  const LANG_KEYWORDS = {
    go: new Set(["break","case","chan","const","continue","default","defer","else","fallthrough","for","func","go","goto","if","import","interface","map","package","range","return","select","struct","switch","type","var","true","false","nil","iota"]),
    js: new Set(["async","await","break","case","catch","class","const","continue","debugger","default","delete","do","else","export","extends","finally","for","from","function","if","import","in","instanceof","let","new","of","return","static","super","switch","this","throw","try","typeof","var","void","while","yield","true","false","null","undefined","interface","type","enum","implements","readonly","as"]),
    py: new Set(["and","as","assert","async","await","break","class","continue","def","del","elif","else","except","finally","for","from","global","if","import","in","is","lambda","nonlocal","not","or","pass","raise","return","try","while","with","yield","True","False","None"]),
    sh: new Set(["if","then","else","elif","fi","for","do","done","while","until","case","esac","in","function","local","export","unset","return","exit","shift","set","readonly","true","false"]),
    rust: new Set(["as","async","await","break","const","continue","crate","dyn","else","enum","extern","false","fn","for","if","impl","in","let","loop","match","mod","move","mut","pub","ref","return","self","Self","static","struct","super","trait","true","type","unsafe","use","where","while"]),
    sql: new Set(["SELECT","FROM","WHERE","INSERT","INTO","VALUES","UPDATE","SET","DELETE","CREATE","TABLE","ALTER","DROP","INDEX","JOIN","LEFT","RIGHT","INNER","OUTER","ON","GROUP","BY","ORDER","LIMIT","OFFSET","AS","AND","OR","NOT","NULL","IS","IN","EXISTS","DISTINCT","UNION","HAVING","CASE","WHEN","THEN","ELSE","END"]),
    c: new Set(["auto","break","case","char","const","continue","default","do","double","else","enum","extern","float","for","goto","if","inline","int","long","register","return","short","signed","sizeof","static","struct","switch","typedef","union","unsigned","void","volatile","while","bool","true","false","nullptr","class","namespace","template","typename","public","private","protected"]),
  };

  const LANG_TYPES = {
    go: new Set(["string","bool","byte","rune","error","any","int","int8","int16","int32","int64","uint","uint8","uint16","uint32","uint64","uintptr","float32","float64","make","len","cap","append","copy","delete","close","new","panic","recover","min","max","clear"]),
    js: new Set(["Array","Object","String","Number","Boolean","Map","Set","Promise","Date","Error","RegExp","JSON","Math","console","window","document","Symbol","BigInt"]),
    py: new Set(["int","str","float","bool","list","dict","set","tuple","bytes","object","len","range","print","open","enumerate","zip","map","filter","sorted","isinstance","Exception"]),
    rust: new Set(["String","Vec","Option","Result","Some","None","Ok","Err","Box","Arc","Rc","HashMap","HashSet","u8","u16","u32","u64","usize","i8","i16","i32","i64","isize","f32","f64","bool","str","char"]),
  };

  function normalizeLang(raw) {
    const l = String(raw || "").trim().toLowerCase().split(/\s+/)[0];
    if (l === "golang") return "go";
    if (["javascript","typescript","ts","tsx","jsx","mjs","cjs"].includes(l)) return "js";
    if (["python","py3"].includes(l)) return "py";
    if (["bash","zsh","shell","console","terminal"].includes(l)) return "sh";
    if (["rs"].includes(l)) return "rust";
    if (["yml","yaml","toml","ini","conf"].includes(l)) return "config";
    if (["json","jsonc"].includes(l)) return "json";
    if (["diff","patch"].includes(l)) return "diff";
    if (["c++","cpp","cc","cxx","h","hpp"].includes(l)) return "c";
    if (["html","xml","svg"].includes(l)) return "html";
    if (["css","scss"].includes(l)) return "css";
    return l;
  }

  function tokSpan(cls, text, q) {
    return `<span class="${cls}">${highlight(text, q)}</span>`;
  }

  function highlightLine(line, lang, q) {
    if (lang === "diff") {
      if (line.startsWith("+++") || line.startsWith("---")) return tokSpan("tok-cmt", line, q);
      if (line.startsWith("@@")) return tokSpan("md-diff-hunk", line, q);
      if (line.startsWith("+")) return `<span class="md-diff-add">${highlight(line, q)}</span>`;
      if (line.startsWith("-")) return `<span class="md-diff-del">${highlight(line, q)}</span>`;
      return highlight(line, q);
    }

    if (lang === "config") {
      const mCmt = line.match(/^(\s*)(#.*)$/);
      if (mCmt) return highlight(mCmt[1], q) + tokSpan("tok-cmt", mCmt[2], q);
      const mSec = line.match(/^(\s*)(\[+[^\]]+\]+)(.*)$/);
      if (mSec) return highlight(mSec[1], q) + tokSpan("tok-kw", mSec[2], q) + highlight(mSec[3], q);
      const mKv = line.match(/^(\s*)([A-Za-z0-9_.-]+)(\s*[:=]\s*)(.*)$/);
      if (mKv) {
        return highlight(mKv[1], q) + tokSpan("tok-key", mKv[2], q) + highlight(mKv[3], q) + highlightCodeTokens(mKv[4], "json", q);
      }
      return highlight(line, q);
    }

    if (lang === "html") {
      return line.replace(/(<!--.*?--!?>)|(<\/?[A-Za-z0-9:-]+)|(\/?>)|("[^"]*"|'[^']*')/g, (m, cmt, tag, end, str) => {
        if (cmt) return tokSpan("tok-cmt", cmt, q);
        if (tag) return tokSpan("tok-kw", tag, q);
        if (end) return tokSpan("tok-kw", end, q);
        if (str) return tokSpan("tok-str", str, q);
        return highlight(m, q);
      });
    }

    if (lang === "css") {
      const mProp = line.match(/^(\s*)([a-zA-Z-]+)(\s*:\s*)(.*)$/);
      if (mProp && !line.trim().startsWith("/*")) {
        return highlight(mProp[1], q) + tokSpan("tok-key", mProp[2], q) + highlight(mProp[3], q) + highlightCodeTokens(mProp[4], "js", q);
      }
    }

    if (lang === "json" || LANG_KEYWORDS[lang]) {
      return highlightCodeTokens(line, lang, q);
    }
    return highlight(line, q);
  }

  function highlightCodeTokens(line, lang, q) {
    const kws = LANG_KEYWORDS[lang] || null;
    const types = LANG_TYPES[lang] || null;
    const hashComments = lang === "py" || lang === "sh";
    const dashComments = lang === "sql";
    const slashComments = !hashComments && !dashComments && lang !== "json";
    const n = line.length;
    let out = "";
    let plain = "";
    let i = 0;

    const flush = () => {
      if (plain) { out += highlight(plain, q); plain = ""; }
    };

    while (i < n) {
      const ch = line[i];

      // Line comments
      if (slashComments && ch === "/" && line[i + 1] === "/") {
        flush();
        out += tokSpan("tok-cmt", line.slice(i), q);
        return out;
      }
      if (hashComments && ch === "#" && (i === 0 || /\s/.test(line[i - 1]))) {
        flush();
        out += tokSpan("tok-cmt", line.slice(i), q);
        return out;
      }
      if (dashComments && ch === "-" && line[i + 1] === "-") {
        flush();
        out += tokSpan("tok-cmt", line.slice(i), q);
        return out;
      }
      // Inline /* ... */ comment
      if (slashComments && ch === "/" && line[i + 1] === "*") {
        const end = line.indexOf("*/", i + 2);
        flush();
        if (end >= 0) {
          out += tokSpan("tok-cmt", line.slice(i, end + 2), q);
          i = end + 2;
          continue;
        }
        out += tokSpan("tok-cmt", line.slice(i), q);
        return out;
      }

      // Strings ("...", '...', `...`)
      if (ch === '"' || ch === "'" || (ch === "`" && (lang === "go" || lang === "js"))) {
        let j = i + 1;
        while (j < n) {
          if (line[j] === "\\" && ch !== "`") { j += 2; continue; }
          if (line[j] === ch) { j++; break; }
          j++;
        }
        flush();
        const tok = line.slice(i, j);
        // JSON object key vs string value
        if (lang === "json" && ch === '"' && /^\s*:/.test(line.slice(j))) {
          out += tokSpan("tok-key", tok, q);
        } else {
          out += tokSpan("tok-str", tok, q);
        }
        i = j;
        continue;
      }

      // Numbers
      if (/[0-9]/.test(ch) && (i === 0 || !/[A-Za-z0-9_$]/.test(line[i - 1]))) {
        const m = line.slice(i).match(/^(?:0x[0-9a-fA-F_]+|\d[\d_]*(?:\.\d[\d_]*)?(?:[eE][+-]?\d+)?)/);
        if (m) {
          flush();
          out += tokSpan("tok-num", m[0], q);
          i += m[0].length;
          continue;
        }
      }

      // Identifiers & Keywords
      if (/[A-Za-z_$]/.test(ch)) {
        let j = i + 1;
        while (j < n && /[A-Za-z0-9_$]/.test(line[j])) j++;
        const word = line.slice(i, j);
        const lookup = lang === "sql" ? word.toUpperCase() : word;
        if (lang === "json" && (word === "true" || word === "false" || word === "null")) {
          flush();
          out += tokSpan("tok-kw", word, q);
        } else if (kws && kws.has(lookup)) {
          flush();
          out += tokSpan("tok-kw", word, q);
        } else if (types && types.has(word)) {
          flush();
          out += tokSpan("tok-type", word, q);
        } else {
          plain += word;
        }
        i = j;
        continue;
      }

      plain += ch;
      i++;
    }
    flush();
    return out;
  }

  function renderMermaidBlock(codeLines, q, closed) {
    const rawCode = codeLines.join("\n");
    const b64 = base64UTF8(rawCode);
    const lineCount = codeLines.length;
    const body = codeLines.map((l) => highlightLine(l, "text", q)).join("\n");
    const isClosed = closed !== false;
    const meta = isClosed ? `${lineCount} line${lineCount === 1 ? "" : "s"}` : "streaming…";
    const cls = isClosed ? "md-code-block md-mermaid-block" : "md-code-block md-mermaid-block is-streaming";
    return `<div class="${cls}" data-mermaid="1" data-mermaid-closed="${isClosed ? "1" : "0"}" data-mermaid-b64="${b64}">` +
      `<div class="md-code-bar md-mermaid-bar">` +
      `<span class="md-code-lang">mermaid</span>` +
      `<span class="md-code-meta md-mermaid-meta">${meta}</span>` +
      `<div class="md-mermaid-actions">` +
      `<button type="button" class="chat-code-copy md-mermaid-toggle" data-mermaid-toggle="1" aria-pressed="false" title="Toggle Mermaid source and diagram" hidden>Source</button>` +
      `<button type="button" class="chat-code-copy md-mermaid-expand" data-mermaid-expand="1" title="Expand diagram" hidden>Expand</button>` +
      `<button type="button" class="chat-code-copy" data-copy-b64="${b64}" title="Copy Mermaid source to clipboard">Copy</button>` +
      `</div>` +
      `</div>` +
      `<div class="md-mermaid-err" role="alert" hidden></div>` +
      `<div class="md-mermaid-stage" data-mermaid-stage="1" tabindex="0" role="button" aria-label="Expand Mermaid diagram" hidden></div>` +
      `<pre class="md-mermaid-src"><code>${body}</code></pre>` +
      `</div>`;
  }

  function renderCodeBlock(codeLines, langRaw, q, closed = true) {
    const label = (langRaw || "").trim().split(/\s+/)[0] || "text";
    if (label.toLowerCase() === "mermaid") {
      return renderMermaidBlock(codeLines, q, closed);
    }
    const lang = normalizeLang(langRaw);
    const rawCode = codeLines.join("\n");
    const b64 = base64UTF8(rawCode);
    const lineCount = codeLines.length;
    const body = codeLines.map((l) => highlightLine(l, lang, q)).join("\n");
    return `<div class="md-code-block"><div class="md-code-bar"><span class="md-code-lang">${esc(label)}</span><span class="md-code-meta">${lineCount} line${lineCount === 1 ? "" : "s"}</span><button type="button" class="chat-code-copy" data-copy-b64="${b64}" title="Copy code block to clipboard">Copy</button></div><pre><code>${body}</code></pre></div>`;
  }

  // --- GFM Table Detection & Rendering ---
  function splitTableRow(line) {
    let s = line.trim();
    if (s.startsWith("|")) s = s.slice(1);
    if (s.endsWith("|")) s = s.slice(0, -1);
    const cells = [];
    let cur = "";
    let inTick = false;
    for (let i = 0; i < s.length; i++) {
      if (s[i] === "\\" && i + 1 < s.length && s[i + 1] === "|") { cur += "|"; i++; continue; }
      if (s[i] === "`") { inTick = !inTick; cur += "`"; continue; }
      if (s[i] === "|" && !inTick) { cells.push(cur.trim()); cur = ""; continue; }
      cur += s[i];
    }
    cells.push(cur.trim());
    return cells;
  }

  function parseTableDelim(line) {
    if (!line || !line.includes("|") || !line.includes("-")) return null;
    const parts = splitTableRow(line);
    if (!parts.length) return null;
    const aligns = [];
    for (const p of parts) {
      if (!/^:?-{2,}:?$/.test(p)) return null;
      if (p.startsWith(":") && p.endsWith(":")) aligns.push("center");
      else if (p.endsWith(":")) aligns.push("right");
      else aligns.push("left");
    }
    return aligns;
  }

  // --- Block Parser ---
  function isFenceOpen(line) {
    const m = line.match(/^\s*(`{3,}|~{3,})\s*(.*)$/);
    if (!m) return null;
    return { char: m[1][0], len: m[1].length, lang: m[2].trim() };
  }

  function isFenceClose(line, fence) {
    const tr = line.trim();
    if (!tr || tr[0] !== fence.char) return false;
    let count = 0;
    while (count < tr.length && tr[count] === fence.char) count++;
    return count >= fence.len && tr.slice(count).trim() === "";
  }

  function matchListItem(line) {
    const ul = line.match(/^(\s*)([-*+•])\s+(.*)$/);
    if (ul) return { indent: ul[1].replace(/\t/g, "  ").length, tag: "ul", text: ul[3] };
    const ol = line.match(/^(\s*)(\d+)\.\s+(.*)$/);
    if (ol) return { indent: ol[1].replace(/\t/g, "  ").length, tag: "ol", start: Number(ol[2]), text: ol[3] };
    return null;
  }

  function renderListItemText(text, q) {
    const task = text.match(/^\[([ xX])\]\s+(.*)$/);
    if (task) {
      const done = task[1].toLowerCase() === "x";
      return `<span class="md-task ${done ? "done" : ""}">${done ? "✓" : ""}</span>${renderInline(task[2], q)}`;
    }
    return renderInline(text, q);
  }

  function renderBlocks(lines, q) {
    const out = [];
    let i = 0;
    const n = lines.length;

    while (i < n) {
      const line = lines[i];
      const tr = line.trim();

      // Blank line
      if (!tr) { i++; continue; }

      // 1. Fenced code block
      const fence = isFenceOpen(line);
      if (fence) {
        const codeLines = [];
        i++;
        while (i < n && !isFenceClose(lines[i], fence)) {
          codeLines.push(lines[i]);
          i++;
        }
        const closed = i < n;
        if (closed) i++;
        out.push(renderCodeBlock(codeLines, fence.lang, q, closed));
        continue;
      }

      // 2. Horizontal rule
      if (/^(?:---+|\*\*\*+|___+)$/.test(tr)) {
        out.push(`<hr class="md-hr">`);
        i++;
        continue;
      }

      // 3. ATX Heading (# .. ######)
      const hm = tr.match(/^(#{1,6})\s+(.+?)\s*#*$/);
      if (hm) {
        const lvl = Math.min(4, hm[1].length);
        out.push(`<h${lvl} class="md-h${lvl}">${renderInline(hm[2], q)}</h${lvl}>`);
        i++;
        continue;
      }

      // 4. GFM Table
      if (line.includes("|") && i + 1 < n) {
        const aligns = parseTableDelim(lines[i + 1]);
        if (aligns) {
          const headers = splitTableRow(line);
          i += 2;
          const bodyRows = [];
          while (i < n && lines[i].trim() && lines[i].includes("|") && !isFenceOpen(lines[i])) {
            bodyRows.push(splitTableRow(lines[i]));
            i++;
          }
          const ths = headers.map((c, ci) => `<th style="text-align:${aligns[ci] || "left"}">${renderInline(c, q)}</th>`).join("");
          const trs = bodyRows.map((row) => {
            const tds = aligns.map((al, ci) => `<td style="text-align:${al}">${renderInline(row[ci] || "", q)}</td>`).join("");
            return `<tr>${tds}</tr>`;
          }).join("");
          out.push(`<div class="md-table-wrap"><table class="md-table"><thead><tr>${ths}</tr></thead><tbody>${trs}</tbody></table></div>`);
          continue;
        }
      }

      // 5. Blockquote & GitHub alert callouts (> ...)
      if (tr.startsWith(">")) {
        const qLines = [];
        while (i < n && lines[i].trim().startsWith(">")) {
          qLines.push(lines[i].trim().replace(/^>\s?/, ""));
          i++;
        }
        const alertMatch = qLines[0] && qLines[0].match(/^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\]\s*(.*)$/i);
        if (alertMatch) {
          const kind = alertMatch[1].toLowerCase();
          const rest = alertMatch[2] ? [alertMatch[2], ...qLines.slice(1)] : qLines.slice(1);
          out.push(`<div class="md-alert md-alert-${kind}"><div class="md-alert-title">${esc(alertMatch[1].toUpperCase())}</div><div class="md-alert-body">${renderBlocks(rest, q)}</div></div>`);
        } else {
          out.push(`<blockquote class="md-quote">${renderBlocks(qLines, q)}</blockquote>`);
        }
        continue;
      }

      // 6. Nested lists (ul / ol, with embedded fenced code blocks & nested sublists)
      const firstItem = matchListItem(line);
      if (firstItem) {
        const stack = []; // { tag, indent, openLi }
        let listHTML = "";
        const openList = (tag, indent, start) => {
          const startAttr = (tag === "ol" && start && start !== 1) ? ` start="${start}"` : "";
          listHTML += `<${tag} class="md-list"${startAttr}>`;
          stack.push({ tag, indent, openLi: false });
        };
        const closeTopList = () => {
          const top = stack.pop();
          if (!top) return;
          if (top.openLi) listHTML += "</li>";
          listHTML += `</${top.tag}>`;
        };

        openList(firstItem.tag, firstItem.indent, firstItem.start);

        while (i < n) {
          const cur = lines[i];
          const ctr = cur.trim();
          if (!ctr) {
            // Peek ahead: keep list alive only if next non-blank line is a list item or indented block
            let j = i + 1;
            while (j < n && !lines[j].trim()) j++;
            if (j < n && (matchListItem(lines[j]) || (/^\s{2,}/.test(lines[j]) && stack.length))) {
              i++;
              continue;
            }
            break;
          }
          const item = matchListItem(cur);
          if (item) {
            while (stack.length > 1 && item.indent < stack[stack.length - 1].indent) {
              closeTopList();
            }
            let top = stack[stack.length - 1];
            if (item.indent > top.indent) {
              if (!top.openLi) { listHTML += "<li>"; top.openLi = true; }
              openList(item.tag, item.indent, item.start);
              top = stack[stack.length - 1];
            } else if (item.tag !== top.tag) {
              closeTopList();
              openList(item.tag, item.indent, item.start);
              top = stack[stack.length - 1];
            } else if (top.openLi) {
              listHTML += "</li>";
              top.openLi = false;
            }
            listHTML += `<li><div class="md-li-line">${renderListItemText(item.text, q)}</div>`;
            top.openLi = true;
            i++;
            continue;
          }

          // Indented fenced code block inside current list item
          const innerFence = isFenceOpen(cur);
          if (innerFence && stack.length && stack[stack.length - 1].openLi) {
            const baseIndent = cur.match(/^(\s*)/)[1].length;
            const codeLines = [];
            i++;
            while (i < n && !isFenceClose(lines[i], innerFence)) {
              const rawL = lines[i];
              let strip = 0;
              while (strip < baseIndent && strip < rawL.length && rawL[strip] === " ") strip++;
              codeLines.push(rawL.slice(strip));
              i++;
            }
            const closed = i < n;
            if (closed) i++;
            listHTML += renderCodeBlock(codeLines, innerFence.lang, q, closed);
            continue;
          }

          // Indented continuation line of current list item
          if (/^\s{2,}/.test(cur) && stack.length && stack[stack.length - 1].openLi) {
            listHTML += `<div class="md-li-cont">${renderInline(ctr, q)}</div>`;
            i++;
            continue;
          }

          break;
        }

        while (stack.length) closeTopList();
        out.push(listHTML);
        continue;
      }

      // 7. Paragraph (stops before any block construct)
      const para = [];
      while (i < n) {
        const pl = lines[i];
        const ptr = pl.trim();
        if (!ptr) break;
        if (isFenceOpen(pl) || /^(?:---+|\*\*\*+|___+)$/.test(ptr) || /^#{1,6}\s+/.test(ptr) || ptr.startsWith(">") || matchListItem(pl)) {
          break;
        }
        if (pl.includes("|") && i + 1 < n && parseTableDelim(lines[i + 1])) break;
        para.push(renderInline(pl, q));
        i++;
      }
      if (para.length) {
        out.push(`<p class="md-p">${para.join("<br>")}</p>`);
      } else {
        i++;
      }
    }

    return out.join("");
  }

  function render(raw, q, opts) {
    const text = String(raw == null ? "" : raw).replace(/\r\n?/g, "\n");
    if (!text.trim()) return `<p class="md-p c-dim">(empty)</p>`;
    const prev = activeRenderOpts;
    activeRenderOpts = opts || null;
    try {
      const html = renderBlocks(text.split("\n"), q || "");
      return html || `<p class="md-p c-dim">(empty)</p>`;
    } finally {
      activeRenderOpts = prev;
    }
  }

  root.AXMarkdown = {
    render,
    renderInline,
    esc,
    highlight,
    mediaKindForPath,
    normalizeMediaPath,
    extractMediaRefs,
  };
})(typeof window !== "undefined" ? window : globalThis);

import { execFileSync } from 'node:child_process'
import { createHash } from 'node:crypto'
import {
  closeSync,
  constants,
  fstatSync,
  lstatSync,
  mkdirSync,
  openSync,
  readSync,
  realpathSync,
  renameSync,
  rmSync,
  utimesSync,
  writeFileSync,
  writeSync,
} from 'node:fs'
import { homedir } from 'node:os'
import { basename, dirname, extname, isAbsolute, join, relative, resolve, sep } from 'node:path'
import { fileURLToPath } from 'node:url'
import type { ExtensionAPI } from '@oh-my-pi/pi-coding-agent'

const MAX_MEDIA_BYTES = 50 * 1024 * 1024
const MAX_STAGE_FILES = 24
const MAX_STAGE_MS = 2000
const MAX_INLINE_CODE_BYTES = 2048
const PROTECTED_FOLDERS = ['Documents', 'Desktop', 'Downloads'] as const

const MEDIA_EXTS: Record<string, true> = {
  '.png': true, '.jpg': true, '.jpeg': true, '.gif': true, '.webp': true, '.avif': true, '.bmp': true, '.ico': true, '.svg': true,
  '.mp4': true, '.m4v': true, '.webm': true, '.mov': true,
  '.mp3': true, '.wav': true, '.ogg': true, '.m4a': true, '.flac': true,
  '.pdf': true,
}

const RASTER_EXTS: Record<string, true> = {
  '.png': true, '.jpg': true, '.jpeg': true, '.gif': true, '.webp': true,
}

export function sharedMediaKey(sessionId: string, absPath: string): string {
  return createHash('sha256').update(sessionId + '\0' + absPath).digest('hex')
}

function isLocalRel(rel: string): boolean {
  return rel === '' || (rel !== '..' && !rel.startsWith('..' + sep) && !isAbsolute(rel))
}

function isStrictLocalRel(rel: string): boolean {
  return rel !== '' && rel !== '.' && rel !== '..' && !rel.startsWith('..' + sep) && !isAbsolute(rel)
}

function protectedContainsAny(homeClean: string, targetClean: string): boolean {
  const lowTarget = targetClean.toLowerCase()
  for (const folder of PROTECTED_FOLDERS) {
    const base = resolve(homeClean, folder).toLowerCase()
    const rel = relative(base, lowTarget)
    if (isLocalRel(rel)) return true
  }
  return false
}

export function isProtectedMediaDir(home: string, targetPath: string): boolean {
  const h = String(home || '').trim()
  let p = String(targetPath || '').trim()
  if (!h || !p || p === '~') return false
  if (p.startsWith('~/') || p.startsWith('~\\')) p = join(h, p.slice(2))
  if (!isAbsolute(h) || !isAbsolute(p)) return false
  const homeClean = resolve(h)
  const targetClean = resolve(p)
  if (protectedContainsAny(homeClean, targetClean)) return true
  let realHome = ''
  try {
    realHome = realpathSync(homeClean)
    if (realHome && realHome.toLowerCase() !== homeClean.toLowerCase() && protectedContainsAny(realHome, targetClean)) {
      return true
    }
  } catch {}
  const parent = dirname(targetClean)
  if (parent && parent !== targetClean) {
    try {
      const realParent = realpathSync(parent)
      const realTarget = resolve(realParent, basename(targetClean))
      if (realTarget.toLowerCase() !== targetClean.toLowerCase()) {
        if (protectedContainsAny(homeClean, realTarget)) return true
        if (realHome && protectedContainsAny(realHome, realTarget)) return true
      }
    } catch {}
  }
  return false
}

function parseOpeningFence(trimmed: string): { ch: string; len: number } | null {
  if (trimmed.length < 3) return null
  const ch = trimmed[0]
  if (ch !== '`' && ch !== '~') return null
  let n = 0
  while (n < trimmed.length && trimmed[n] === ch) n++
  if (n < 3) return null
  if (ch === '`' && trimmed.indexOf('`', n) >= 0) return null
  return { ch, len: n }
}

function isClosingFence(trimmed: string, fence: { ch: string; len: number }): boolean {
  if (trimmed.length < fence.len || trimmed[0] !== fence.ch) return false
  let n = 0
  while (n < trimmed.length && trimmed[n] === fence.ch) n++
  return n >= fence.len && trimmed.slice(n).trim() === ''
}

function findClosingTicks(s: string, start: number, count: number): number {
  let i = start
  while (i < s.length) {
    if (s[i] === '`') {
      let run = 0
      while (i + run < s.length && s[i + run] === '`') run++
      if (run === count) return i
      i += run
      continue
    }
    i++
  }
  return -1
}

function parseLinkAt(s: string, start: number): { label: string; href: string; end: number } | null {
  if (s[start] !== '[') return null
  let i = start + 1
  let depth = 1
  while (i < s.length && depth > 0) {
    if (s[i] === '\\' && i + 1 < s.length) { i += 2; continue }
    if (s[i] === '`') {
      let ticks = 0
      while (i + ticks < s.length && s[i + ticks] === '`') ticks++
      const close = findClosingTicks(s, i + ticks, ticks)
      if (close >= 0) { i = close + ticks; continue }
      i += ticks
      continue
    }
    if (s[i] === '[') depth++
    else if (s[i] === ']') depth--
    i++
  }
  if (depth !== 0) return null
  const labelEnd = i - 1
  if (s[i] !== '(') return null
  i++
  let parenDepth = 1
  const urlStart = i
  while (i < s.length && parenDepth > 0) {
    if (s[i] === '\\' && i + 1 < s.length) { i += 2; continue }
    if (s[i] === '\n') return null
    if (s[i] === '(') parenDepth++
    else if (s[i] === ')') parenDepth--
    i++
  }
  if (parenDepth !== 0) return null
  return { label: s.slice(start + 1, labelEnd), href: s.slice(urlStart, i - 1), end: i }
}

function normalizeExtractedRef(raw: string): string {
  let s = String(raw || '').trim()
  if (!s || /[\x00-\x1f\x7f]/.test(s)) return ''
  s = s.replace(/\s+(?:"[^"\n]*"|'[^'\n]*')$/, '').replace(/\\([() ])/g, '$1')
  if ((s.startsWith('"') && s.endsWith('"')) || (s.startsWith("'") && s.endsWith("'")) || (s.startsWith('<') && s.endsWith('>'))) {
    s = s.slice(1, -1).trim()
  }
  if (!s || /[\x00-\x1f\x7f]/.test(s)) return ''
  if (/^https?:\/\//i.test(s)) return ''
  if (/^file:\/\//i.test(s)) {
    let rest = s.slice('file://'.length)
    if (/^localhost\//i.test(rest)) rest = rest.slice('localhost'.length)
    if (!rest.startsWith('/')) return ''
    s = rest
  } else if (/^sandbox:\//i.test(s)) {
    s = s.slice('sandbox:'.length)
  }
  s = s.split(/[?#]/, 1)[0]
  try { s = decodeURIComponent(s) } catch {}
  s = s.trim()
  if (!s || /[\x00-\x1f\x7f]/.test(s)) return ''
  if (/^[a-zA-Z][\w+.-]*:/.test(s) && !/^[A-Za-z]:[\\/]/.test(s)) return ''
  if (/^[\\/]{2}/.test(s)) return ''
  const base = s.split(/[\\/]/).pop() || ''
  const dot = base.lastIndexOf('.')
  if (dot <= 0 || dot === base.length - 1) return ''
  const ext = base.slice(dot).toLowerCase()
  if (!Object.hasOwn(MEDIA_EXTS, ext)) return ''
  return s
}

function scanPlainTokens(seg: string, add: (raw: string) => void) {
  if (!seg.includes('.')) return
  const tokens = /(?:^|[\s([{"'<])([^\s<>"'`()[\]{}]+\.[a-z0-9]{2,5})(?=$|[\s)>\]}"'.,;:!?])/gi
  for (const m of seg.matchAll(tokens)) {
    add(m[1])
  }
}

function scanLineRefs(line: string, add: (raw: string) => void) {
  let i = 0
  let plainStart = 0
  const flush = (end: number) => {
    if (end > plainStart) scanPlainTokens(line.slice(plainStart, end), add)
  }
  while (i < line.length) {
    const ch = line[i]
    if (ch === '\\' && i + 1 < line.length && /[\\`*_{}[\]()#+\-.!~|<>]/.test(line[i + 1])) {
      i += 2
      continue
    }
    if (ch === '`') {
      let ticks = 0
      while (i + ticks < line.length && line[i + ticks] === '`') ticks++
      const close = findClosingTicks(line, i + ticks, ticks)
      if (close >= 0) {
        flush(i)
        let code = line.slice(i + ticks, close)
        if (code.length >= 2 && code[0] === ' ' && code[code.length - 1] === ' ' && /[^ ]/.test(code)) {
          code = code.slice(1, -1)
        }
        if (code.length <= MAX_INLINE_CODE_BYTES) add(code)
        i = close + ticks
        plainStart = i
        continue
      }
      i += ticks
      continue
    }
    if (ch === '!' && line[i + 1] === '[') {
      const img = parseLinkAt(line, i + 1)
      if (img) {
        flush(i)
        add(img.href)
        if (img.label.includes('![')) scanLineRefs(img.label, add)
        i = img.end
        plainStart = i
        continue
      }
    }
    if (ch === '[') {
      const link = parseLinkAt(line, i)
      if (link) {
        flush(i)
        add(link.href)
        if (link.label.includes('![')) scanLineRefs(link.label, add)
        i = link.end
        plainStart = i
        continue
      }
    }
    i++
  }
  flush(line.length)
}

export function extractMediaRefs(text: string): string[] {
  if (!text || !text.includes('.')) return []
  const refs: string[] = []
  const seen = new Set<string>()
  const add = (raw: string) => {
    const norm = normalizeExtractedRef(raw)
    if (!norm || seen.has(norm)) return
    seen.add(norm)
    refs.push(norm)
  }
  let fence: { ch: string; len: number } | null = null
  for (const rawLine of text.split(/\r?\n/)) {
    let stripped = rawLine.trim()
    while (stripped.startsWith('>')) stripped = stripped.slice(1).trim()
    if (fence) {
      if (isClosingFence(stripped, fence)) fence = null
      continue
    }
    const opened = parseOpeningFence(stripped)
    if (opened) {
      fence = opened
      continue
    }
    if (rawLine.includes('.')) scanLineRefs(rawLine, add)
  }
  return refs
}

function isValidSVGRoot(head: Buffer): boolean {
  if (head.includes(0)) return false
  let s = head.toString('utf8')
  if (s.startsWith('\uFEFF')) s = s.slice(1)
  let i = 0
  while (i < s.length) {
    while (i < s.length && /\s/.test(s[i])) i++
    if (s.startsWith('<?', i)) {
      const end = s.indexOf('?>', i + 2)
      if (end < 0) return false
      i = end + 2
      continue
    }
    if (s.startsWith('<!--', i)) {
      const end = s.indexOf('-->', i + 4)
      if (end < 0) return false
      i = end + 3
      continue
    }
    if (s.startsWith('<!', i)) {
      const end = s.indexOf('>', i + 2)
      if (end < 0) return false
      i = end + 1
      continue
    }
    break
  }
  return /^<(?:[A-Za-z_][\w.-]*:)?svg(?=[\s/>])/i.test(s.slice(i))
}

function matchesMediaMagic(ext: string, head: Buffer): boolean {
  if (head.length === 0) return false
  switch (ext) {
    case '.png':
      return head.length >= 8 && head[0] === 0x89 && head[1] === 0x50 && head[2] === 0x4e && head[3] === 0x47 &&
        head[4] === 0x0d && head[5] === 0x0a && head[6] === 0x1a && head[7] === 0x0a
    case '.jpg':
    case '.jpeg':
      return head.length >= 3 && head[0] === 0xff && head[1] === 0xd8 && head[2] === 0xff
    case '.gif':
      return head.subarray(0, 6).equals(Buffer.from('GIF87a')) || head.subarray(0, 6).equals(Buffer.from('GIF89a'))
    case '.webp':
      return head.length >= 12 && head.subarray(0, 4).toString('ascii') === 'RIFF' && head.subarray(8, 12).toString('ascii') === 'WEBP'
    case '.avif':
    case '.mp4':
    case '.m4v':
    case '.m4a':
      return head.length >= 12 && head.subarray(4, 8).toString('ascii') === 'ftyp'
    case '.mov': {
      if (head.length < 8) return false
      const box = head.subarray(4, 8).toString('ascii')
      return box === 'ftyp' || box === 'moov' || box === 'mdat' || box === 'wide' || box === 'free'
    }
    case '.bmp':
      return head.length >= 2 && head[0] === 0x42 && head[1] === 0x4d
    case '.ico':
      return head.length >= 4 && head[0] === 0 && head[1] === 0 && (head[2] === 1 || head[2] === 2) && head[3] === 0
    case '.svg':
      return isValidSVGRoot(head)
    case '.webm':
      return head.length >= 4 && head[0] === 0x1a && head[1] === 0x45 && head[2] === 0xdf && head[3] === 0xa3
    case '.mp3':
      return head.subarray(0, 3).toString('ascii') === 'ID3' || (head.length >= 2 && head[0] === 0xff && (head[1] & 0xe0) === 0xe0)
    case '.wav':
      return head.length >= 12 && head.subarray(0, 4).toString('ascii') === 'RIFF' && head.subarray(8, 12).toString('ascii') === 'WAVE'
    case '.ogg':
      return head.subarray(0, 4).toString('ascii') === 'OggS'
    case '.flac':
      return head.subarray(0, 4).toString('ascii') === 'fLaC'
    case '.pdf':
      return head.subarray(0, 5).toString('ascii') === '%PDF-'
    default:
      return false
  }
}

function validateMediaHeader(ext: string, head: Buffer): boolean {
  if (matchesMediaMagic(ext, head)) return true
  if (Object.hasOwn(RASTER_EXTS, ext)) {
    for (const alt of ['.jpg', '.png', '.gif', '.webp']) {
      if (matchesMediaMagic(alt, head)) return true
    }
  }
  return false
}

export function collectMessageTexts(messages: unknown[]): string[] {
  const texts: string[] = []
  for (const msg of messages) {
    if (!msg || typeof msg !== 'object' || !('content' in msg)) continue
    const content = msg.content
    if (typeof content === 'string') {
      if (content) texts.push(content)
      continue
    }
    if (!Array.isArray(content)) continue
    for (const part of content) {
      if (part && typeof part === 'object' && 'type' in part && part.type === 'text' && 'text' in part) {
        if (typeof part.text === 'string' && part.text) texts.push(part.text)
      }
    }
  }
  return texts
}

export interface StageMediaOptions {
  sessionId: string
  cwd: string
  texts: string[]
  home?: string
  stateDir?: string
  platform?: string
  isProtected?: (p: string) => boolean
  maxFiles?: number
  timeoutMs?: number
}

export function stageMediaFromTexts(opts: StageMediaOptions): { staged: number; skipped: number } {
  const res = { staged: 0, skipped: 0 }
  if (!opts.isProtected && (opts.platform ?? process.platform) !== 'darwin') return res
  const sessionId = String(opts.sessionId || '').trim()
  const cwdRaw = String(opts.cwd || '').trim()
  if (!sessionId || /[\\/\x00]/.test(sessionId) || sessionId === '.' || sessionId === '..' || !cwdRaw || !opts.texts.length) {
    return res
  }

  const home = opts.home || homedir()
  const isProtected = opts.isProtected ?? ((p: string) => isProtectedMediaDir(home, p))
  const maxFiles = opts.maxFiles && opts.maxFiles > 0 ? opts.maxFiles : MAX_STAGE_FILES
  const deadline = Date.now() + (opts.timeoutMs && opts.timeoutMs > 0 ? opts.timeoutMs : MAX_STAGE_MS)
  const stateBase = opts.stateDir || process.env.XDG_STATE_HOME || join(home, '.local', 'state')
  const stageDir = join(stateBase, 'ax', 'session-media')
  const uploadsDir = join(stateBase, 'ax', 'uploads')

  const cwdClean = resolve(cwdRaw)
  let realCwd: string
  try {
    realCwd = realpathSync(cwdClean)
  } catch {
    return res
  }

  const rawRefs: string[] = []
  const seenRaw = new Set<string>()
  for (let i = opts.texts.length - 1; i >= 0; i--) {
    for (const ref of extractMediaRefs(opts.texts[i])) {
      if (seenRaw.has(ref)) continue
      seenRaw.add(ref)
      rawRefs.push(ref)
    }
  }
  if (!rawRefs.length) return res

  const seenAbs = new Set<string>()
  const openFlags = constants.O_RDONLY | (constants.O_NOFOLLOW ?? 0)
  const writeFlags = constants.O_CREAT | constants.O_EXCL | constants.O_WRONLY
  const copyBuf = Buffer.allocUnsafe(64 * 1024)
  let dirReady = false

  for (const rawRef of rawRefs) {
    if (res.staged >= maxFiles || Date.now() > deadline) break
    let absPath: string
    if (rawRef.startsWith('~/') || rawRef.startsWith('~\\')) {
      absPath = resolve(join(home, rawRef.slice(2)))
    } else if (isAbsolute(rawRef)) {
      absPath = resolve(rawRef)
    } else {
      absPath = resolve(cwdClean, rawRef)
    }
    if (seenAbs.has(absPath)) continue
    seenAbs.add(absPath)

    if (!isProtected(absPath)) continue
    if (isLocalRel(relative(uploadsDir, absPath)) || isLocalRel(relative(stageDir, absPath))) continue
    if (!isStrictLocalRel(relative(cwdClean, absPath))) continue

    let st
    try {
      st = lstatSync(absPath)
    } catch {
      continue
    }
    if (!st.isFile() || st.size <= 0 || st.size > MAX_MEDIA_BYTES) continue

    let realTarget: string
    try {
      realTarget = realpathSync(absPath)
    } catch {
      continue
    }
    if (!isStrictLocalRel(relative(realCwd, realTarget))) continue

    const key = sharedMediaKey(sessionId, absPath)
    const destPath = join(stageDir, key)
    try {
      const existing = lstatSync(destPath)
      if (existing.isFile() && existing.size === st.size && Math.abs(existing.mtimeMs - st.mtimeMs) <= 1) {
        res.skipped++
        continue
      }
    } catch {}

    let srcFd = -1
    let tmpFd = -1
    let tmpPath = ''
    try {
      srcFd = openSync(absPath, openFlags)
      const fst = fstatSync(srcFd)
      if (!fst.isFile() || fst.size <= 0 || fst.size > MAX_MEDIA_BYTES || fst.size !== st.size) continue

      const headLen = Math.min(4096, fst.size)
      const head = Buffer.allocUnsafe(headLen)
      let headRead = 0
      while (headRead < headLen) {
        const n = readSync(srcFd, head, headRead, headLen - headRead, null)
        if (n <= 0) break
        headRead += n
      }
      const ext = extname(absPath).toLowerCase()
      if (!validateMediaHeader(ext, head.subarray(0, headRead))) continue

      if (!dirReady) {
        mkdirSync(stageDir, { recursive: true, mode: 0o700 })
        dirReady = true
      }
      tmpPath = join(stageDir, `.ax-tmp-${process.pid}-${Date.now()}-${Math.random().toString(16).slice(2)}`)
      tmpFd = openSync(tmpPath, writeFlags, 0o600)

      let written = 0
      if (headRead > 0) {
        writeAllSync(tmpFd, head, headRead)
        written += headRead
      }
      while (written <= MAX_MEDIA_BYTES) {
        const n = readSync(srcFd, copyBuf, 0, copyBuf.length, null)
        if (n <= 0) break
        written += n
        if (written > MAX_MEDIA_BYTES) break
        writeAllSync(tmpFd, copyBuf, n)
      }
      closeSync(tmpFd)
      tmpFd = -1
      if (written !== fst.size || written > MAX_MEDIA_BYTES) {
        try { rmSync(tmpPath, { force: true }) } catch {}
        tmpPath = ''
        continue
      }
      utimesSync(tmpPath, fst.atimeMs / 1000, fst.mtimeMs / 1000)
      renameSync(tmpPath, destPath)
      tmpPath = ''

      const metaTmp = `${destPath}.meta.tmp-${process.pid}`
      try {
        writeFileSync(metaTmp, JSON.stringify({ session_id: sessionId, path: absPath }), { mode: 0o600 })
        renameSync(metaTmp, `${destPath}.meta`)
      } catch {
        try { rmSync(metaTmp, { force: true }) } catch {}
      }
      res.staged++
    } catch {
      // Skip unreadable or racing files without disrupting the harness.
    } finally {
      if (srcFd >= 0) try { closeSync(srcFd) } catch {}
      if (tmpFd >= 0) try { closeSync(tmpFd) } catch {}
      if (tmpPath) try { rmSync(tmpPath, { force: true }) } catch {}
    }
  }
  return res
}

function writeAllSync(fd: number, buf: Buffer, len: number) {
  let off = 0
  while (off < len) {
    off += writeSync(fd, buf, off, len - off)
  }
}

// Installed copies include the absolute AX executable and extension paths.
// Tern preserves --extension but not the original launch environment.
let axInstall: string[] = []

function reopen(dir: string): string | undefined {
  const [exe, path] = axInstall
  try {
    if (!isAbsolute(exe) || !isAbsolute(path) || realpathSync(path) !== fileURLToPath(import.meta.url)) return
    const nonce = execFileSync(exe, ['__ax_omp_reopen'], {
      encoding: 'utf8', timeout: 3000, stdio: ['ignore', 'pipe', 'ignore'],
      env: { ...process.env, XDG_STATE_HOME: dirname(dirname(dir)) },
    })
    if (nonce.length === 36) return nonce
  } catch { /* No verified foreground owner: stay unlinked. */ }
}

export default function route(omp: ExtensionAPI) {
  let launch = process.env.AX_SESSION_ID
  const restore = !launch && !process.env.AX_OMP_ROUTE_DIR && process.env.TERM_PROGRAM === 'tern' && axInstall.length === 2
  const dir = restore ? dirname(axInstall[1]) : process.env.AX_OMP_ROUTE_DIR
  if (!dir || (!launch && !restore)) return
  const file = join(dir, String(process.pid))
  let timer: NodeJS.Timeout | undefined

  function clear() {
    if (!launch) return
    clearInterval(timer)
    timer = undefined
    try { rmSync(file, { force: true }) } catch {}
  }

  function start(_: unknown, ctx: { hasUI: boolean; agent?: { kind: string }; sessionManager: { getSessionId(): string } }) {
    if (!ctx.hasUI || (restore && ctx.agent?.kind !== 'main')) return
    if (!launch) launch = reopen(dirname(file))
    if (!launch) return
    clear()
    const publish = () => {
      try {
        writeFileSync(file + '.tmp', launch + '\t' + ctx.sessionManager.getSessionId(), { mode: 0o600 })
        renameSync(file + '.tmp', file)
      } catch { /* Never interrupt omp for an AX heartbeat. */ }
    }
    publish()
    timer = setInterval(publish, 2000)
    timer.unref()
  }
  omp.on('session_start', start)
  omp.on('session_before_switch', clear)
  omp.on('session_switch', start)
  omp.on('session_shutdown', clear)
  if (process.platform === 'darwin') {
    omp.on('turn_end', (event: { message?: unknown; toolResults?: unknown[] }, ctx: { cwd?: string; sessionManager?: { getSessionId(): string } }) => {
      if (!launch) return
      try {
        const sid = ctx?.sessionManager?.getSessionId?.() || launch
        const cwd = ctx?.cwd || process.cwd()
        const msgs = [event?.message, ...(Array.isArray(event?.toolResults) ? event.toolResults : [])]
        stageMediaFromTexts({ sessionId: sid, cwd, texts: collectMessageTexts(msgs) })
      } catch { /* Media staging must never interrupt omp. */ }
    })
    omp.on('agent_end', (event: { messages?: unknown[] }, ctx: { cwd?: string; sessionManager?: { getSessionId(): string } }) => {
      if (!launch) return
      try {
        const sid = ctx?.sessionManager?.getSessionId?.() || launch
        const cwd = ctx?.cwd || process.cwd()
        const msgs = Array.isArray(event?.messages) ? event.messages.slice(-8) : []
        stageMediaFromTexts({ sessionId: sid, cwd, texts: collectMessageTexts(msgs) })
      } catch { /* Media staging must never interrupt omp. */ }
    })
  }
  process.once('exit', () => {
    if (!launch) return
    clear()
    try { rmSync(file + '.owner', { force: true }) } catch {}
  })
}

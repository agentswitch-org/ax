import { execFileSync } from 'node:child_process'
import * as routeFs from 'node:fs'
import * as routePath from 'node:path'
import { fileURLToPath } from 'node:url'
import type { ExtensionAPI } from '@oh-my-pi/pi-coding-agent'
import { nativeFeed } from '../agentfeed.ts'
import { mediaStage } from '../media_stage.ts'
export const { collectMessageTexts, extractMediaRefs, isProtectedMediaDir, sharedMediaKey, stageMediaFromTexts } = mediaStage

// Installed copies include the absolute AX executable and extension paths.
// Tern preserves --extension but not the original launch environment.
let axInstall: string[] = []

function reopen(dir: string): string | undefined {
  const [exe, path] = axInstall
  try {
    if (!routePath.isAbsolute(exe) || !routePath.isAbsolute(path) || routeFs.realpathSync(path) !== fileURLToPath(import.meta.url)) return
    const nonce = execFileSync(exe, ['__ax_omp_reopen'], {
      encoding: 'utf8', timeout: 3000, stdio: ['ignore', 'pipe', 'ignore'],
      env: { ...process.env, XDG_STATE_HOME: routePath.dirname(routePath.dirname(dir)) },
    })
    if (nonce.length === 36) return nonce
  } catch { /* No verified foreground owner: stay unlinked. */ }
}

export default function route(omp: ExtensionAPI) {
  let launch = process.env.AX_SESSION_ID
  const restore = !launch && !process.env.AX_OMP_ROUTE_DIR && process.env.TERM_PROGRAM === 'tern' && axInstall.length === 2
  const dir = restore ? routePath.dirname(axInstall[1]) : process.env.AX_OMP_ROUTE_DIR
  if (!dir || (!launch && !restore)) return
  const file = routePath.join(dir, String(process.pid))
  const feed = nativeFeed('omp')
  feed?.bind(omp)
  let timer: NodeJS.Timeout | undefined

  function clear() {
    if (!launch) return
    feed?.switchTo('')
    clearInterval(timer)
    timer = undefined
    try { routeFs.rmSync(file, { force: true }) } catch {}
  }

  function start(_: unknown, ctx: {
    hasUI: boolean; agent?: { kind: string }
    sessionManager: { getSessionId(): string; getSessionFile(): string | undefined }
    ui: { getEditorText(): string }
    isIdle(): boolean; hasPendingMessages(): boolean
    getPendingToolApprovals(): unknown[]; getPendingPlanReview(): unknown
    getAsyncJobSnapshot(): { running: unknown[]; delivery: { queued: number; delivering: boolean } }
  }) {
    if (!ctx.hasUI || ((restore || ctx.agent) && ctx.agent?.kind !== 'main')) return
    if (!launch) launch = reopen(routePath.dirname(file))
    if (!launch) return
    clear()
    const publish = () => {
      try {
        routeFs.writeFileSync(file + '.tmp', launch + '\t' + ctx.sessionManager.getSessionId(), { mode: 0o600 })
        routeFs.renameSync(file + '.tmp', file)
        // Sample the native composer only on a permission restart request.
        // Never send editor text, messages, approvals or job details to AX.
        if (ctx.agent?.kind === 'main' && routeFs.existsSync(file + '.check')) {
          const nonce = routeFs.readFileSync(file + '.check', 'utf8')
          const jobs = ctx.getAsyncJobSnapshot()
          const idle = ctx.isIdle() && !ctx.hasPendingMessages() && ctx.ui.getEditorText() === '' &&
            !ctx.getPendingToolApprovals().length && !ctx.getPendingPlanReview() &&
            !jobs.running.length && !jobs.delivery.queued && !jobs.delivery.delivering
          const reply = { nonce, idle, id: ctx.sessionManager.getSessionId(), file: ctx.sessionManager.getSessionFile() }
          routeFs.writeFileSync(file + '.tmp', JSON.stringify(reply), { mode: 0o600 })
          routeFs.renameSync(file + '.tmp', file + '.checked')
        }
      } catch { /* Never interrupt omp for an AX heartbeat. */ }
    }
    publish()
    if (feed && ctx.agent?.kind === 'main') {
      try { feed.switchTo(ctx.sessionManager.getSessionId()) } catch { /* No verified context. */ }
    }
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
    try { routeFs.rmSync(file + '.owner', { force: true }) } catch {}
  })
}

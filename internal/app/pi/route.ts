import * as routeFs from 'node:fs'
import { homedir as routeHomedir } from 'node:os'
import * as routePath from 'node:path'
import type { ExtensionAPI } from '@earendil-works/pi-coding-agent'
import { nativeFeed } from '../agentfeed.ts'
import { mediaStage } from '../media_stage.ts'
export const { collectMessageTexts, extractMediaRefs, isProtectedMediaDir, sharedMediaKey, stageMediaFromTexts } = mediaStage

export default function route(pi: ExtensionAPI) {
  const launch = process.env.AX_SESSION_ID
  if (!launch) return
  const state = process.env.XDG_STATE_HOME || routePath.join(routeHomedir(), '.local', 'state')
  const dir = routePath.join(state, 'ax', 'pi-tui')
  const file = routePath.join(dir, String(process.pid))
  const feed = nativeFeed('pi')
  feed?.bind(pi)
  let timer: NodeJS.Timeout | undefined

  // A missing journal alone cannot distinguish a first launch from a lost
  // transcript. Attest only this managed launch, never a resume or switch.
  const fresh = file + '.fresh'
  let pendingFile: string | undefined
  function clearFresh() {
    pendingFile = undefined
    try { routeFs.rmSync(fresh, { force: true }) } catch {}
  }
  function checkFirstSave() {
    if (!pendingFile) return
    try { routeFs.lstatSync(pendingFile) } catch (err) {
      if ((err as NodeJS.ErrnoException).code === 'ENOENT') return
    }
    clearFresh()
  }
  pi.on('message_end', checkFirstSave)
  pi.on('agent_end', clearFresh)

  function publish(id: string) {
    try {
      routeFs.mkdirSync(dir, { recursive: true, mode: 0o700 })
      routeFs.writeFileSync(file + '.tmp', launch + '\t' + id, { mode: 0o600 })
      routeFs.renameSync(file + '.tmp', file)
    } catch { /* A missed heartbeat must not interrupt Pi. */ }
  }
  pi.on('session_start', (_, ctx) => {
    if (ctx.mode !== 'tui') return
    if (timer) {
      clearInterval(timer)
      timer = undefined
    }
    clearFresh()
    const run = process.env.AX_MANAGED_RUN_ID
    const arg = process.argv.indexOf('--session-id')
    if (run && process.env.AX_AGENT_FEED_PID === String(process.pid) &&
        arg >= 0 && process.argv[arg + 1] === launch && ctx.sessionManager.getSessionId() === launch) {
      try {
        const path = ctx.sessionManager.getSessionFile()
        if (path && routePath.isAbsolute(path) && !ctx.sessionManager.getEntries().some(e => e.type === 'message')) {
          pendingFile = path
          checkFirstSave()
          if (pendingFile) {
            routeFs.writeFileSync(fresh + '.tmp', launch + '\t' + run + '\t' + path, { mode: 0o600 })
            routeFs.renameSync(fresh + '.tmp', fresh)
          }
        }
      } catch { clearFresh() }
    }
    const update = () => {
      checkFirstSave()
      publish(ctx.sessionManager.getSessionId())
    }
    update()
    feed?.switchTo(ctx.sessionManager.getSessionId())
    timer = setInterval(update, 2000)
    timer.unref()
  })
  pi.on('session_shutdown', event => {
    clearFresh()
    feed?.switchTo('')
    if (!timer) return
    clearInterval(timer)
    timer = undefined
    if (event.reason === 'quit') {
      try { routeFs.rmSync(file, { force: true }) } catch {}
      return
    }
    publish('') // Invalidate before /new, /resume, /fork or /reload.
  })
  if (process.platform === 'darwin') {
    pi.on('turn_end', (event, ctx) => {
      try {
        const sid = ctx?.sessionManager?.getSessionId?.() || launch
        const cwd = ctx?.cwd || process.cwd()
        const msgs = [event?.message, ...(Array.isArray(event?.toolResults) ? event.toolResults : [])]
        stageMediaFromTexts({ sessionId: sid, cwd, texts: collectMessageTexts(msgs) })
      } catch { /* Media staging must never interrupt Pi. */ }
    })
    pi.on('agent_end', (event, ctx) => {
      try {
        const sid = ctx?.sessionManager?.getSessionId?.() || launch
        const cwd = ctx?.cwd || process.cwd()
        const msgs = Array.isArray(event?.messages) ? event.messages.slice(-8) : []
        stageMediaFromTexts({ sessionId: sid, cwd, texts: collectMessageTexts(msgs) })
      } catch { /* Media staging must never interrupt Pi. */ }
    })
  }
}

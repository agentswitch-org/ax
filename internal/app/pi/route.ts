// Only loaded by a direct `ax pi` launch. Pi can replace the conversation
// without changing the foreground process, its argv or its environment.
import { mkdirSync, renameSync, rmSync, writeFileSync } from 'node:fs'
import { homedir } from 'node:os'
import { join } from 'node:path'
import type { ExtensionAPI } from '@earendil-works/pi-coding-agent'

export default function route(pi: ExtensionAPI) {
  const launch = process.env.AX_SESSION_ID
  if (!launch) return
  const state = process.env.XDG_STATE_HOME || join(homedir(), '.local', 'state')
  const dir = join(state, 'ax', 'pi-tui')
  const file = join(dir, String(process.pid))
  let timer: ReturnType<typeof setInterval> | undefined

  function publish(id: string) {
    try {
      mkdirSync(dir, { recursive: true, mode: 0o700 })
      writeFileSync(file + '.tmp', launch + '\t' + id, { mode: 0o600 })
      renameSync(file + '.tmp', file)
    } catch { /* A missed heartbeat must not interrupt Pi. */ }
  }
  pi.on('session_start', (_, ctx) => {
    if (ctx.mode !== 'tui') return
    if (timer) {
      clearInterval(timer)
      timer = undefined
    }
    const update = () => publish(ctx.sessionManager.getSessionId())
    update()
    timer = setInterval(update, 2000)
    timer.unref()
  })
  pi.on('session_shutdown', event => {
    if (!timer) return
    clearInterval(timer)
    timer = undefined
    if (event.reason === 'quit') {
      try { rmSync(file, { force: true }) } catch {}
      return
    }
    publish('') // Invalidate before /new, /resume, /fork or /reload.
  })
}

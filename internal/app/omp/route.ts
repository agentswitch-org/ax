import { renameSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import type { ExtensionAPI } from '@oh-my-pi/pi-coding-agent'

export default function route(omp: ExtensionAPI) {
  const launch = process.env.AX_SESSION_ID
  const dir = process.env.AX_OMP_ROUTE_DIR
  if (!launch || !dir) return
  const file = join(dir, String(process.pid))
  let timer: NodeJS.Timeout | undefined

  function clear() {
    clearInterval(timer)
    timer = undefined
    try { rmSync(file, { force: true }) } catch {}
  }

  function start(_: unknown, ctx: { hasUI: boolean; sessionManager: { getSessionId(): string } }) {
    clear()
    if (!ctx.hasUI) return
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
  process.once('exit', () => {
    clear()
    try { rmSync(file + '.owner', { force: true }) } catch {}
  })
}

// OpenCode v2 TUI extension. A client can switch conversations without
// changing its PID, launch arguments or server. Publish only the active ID.
import { Plugin } from "@opencode/plugin/tui"
import { nativeFeed } from '../agentfeed.ts'
import { mkdirSync, renameSync, rmSync, writeFileSync } from "node:fs"
import { homedir } from "node:os"
import { join } from "node:path"

export default Plugin.define({
  id: "agentswitch.ax",
  setup(context) {
    const state = process.env.XDG_STATE_HOME || join(homedir(), ".local", "state")
    const dir = join(state, "ax", "opencode-tui")
    const file = join(dir, String(process.pid))
    const remote = process.argv.some(arg => arg === "--server" || arg.startsWith("--server="))
    const feed = !remote ? nativeFeed('opencode') : undefined
    let step = ''
    let created = 0
    let previous: string | undefined
    let updated = 0
    function publish() {
      try {
        const route = context.ui.router.current()
        const id = !remote && route.type === "session" ? route.sessionID : ""
        if (id === previous && Date.now() - updated < 2000) return
        mkdirSync(dir, { recursive: true, mode: 0o700 })
        writeFileSync(file + ".tmp", id, { mode: 0o600 })
        renameSync(file + ".tmp", file)
        if (id !== previous) {
          step = ''
          created = 0
          feed?.switchTo(id)
        }
        previous = id
        updated = Date.now()
      } catch { /* AX state must never interrupt the TUI. */ }
    }
    publish()
    // The event bus is shared across Sessions. Consult only the active TUI's
    // in-memory message, never the server, a reasoning delta, or a tool body.
    const off = feed && context.data?.listen?.(({ details: event }) => {
      try {
        const route = context.ui.router.current()
        if (!previous || route.type !== 'session' || route.sessionID !== previous) return
        if (!Number.isFinite(event.created) || event.created < created) return
        if (event.type === 'form.created' && event.data.form.sessionID === previous) {
          created = event.created
          feed.update('waiting')
          return
        }
        const data = event.data
        if (!data || typeof data !== 'object' || !('sessionID' in data) || data.sessionID !== previous) return
        if ('assistantMessageID' in data && event.type !== 'session.step.started' && step && step !== data.assistantMessageID) return
        switch (event.type) {
          case 'session.step.started':
            step = event.data.assistantMessageID
            feed.begin()
            break
          case 'session.text.delta':
          case 'session.text.ended': {
            const m = context.data.session.message.get(previous, event.data.assistantMessageID)
            if (m?.type !== 'assistant') return
            const text = feed.visibleText(m.content)
            if (text) feed.update('working', text)
            break
          }
          case 'session.tool.input.started':
            feed.progress('start', event.data.id, event.data.name)
            break
          case 'session.tool.progress':
            feed.progress('update', event.data.id)
            break
          case 'session.tool.success':
          case 'session.tool.failed':
            feed.progress('end', event.data.id)
            break
          case 'permission.asked':
            feed.update('waiting')
            break
          case 'permission.replied':
            feed.update('working')
            break
          case 'session.step.failed':
          case 'session.retry.scheduled':
            feed.fail(event.data.error.message)
            break
          case 'session.idle':
            feed.update('idle')
            break
          default: return
        }
        created = event.created
      } catch { /* Optional native event support must not interrupt the TUI. */ }
    })
    const timer = setInterval(publish, 150)
    timer.unref?.()
    return () => {
      clearInterval(timer)
      off?.()
      feed?.switchTo('')
      try { rmSync(file, { force: true }) } catch {}
    }
  },
})

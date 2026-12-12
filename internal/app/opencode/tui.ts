// OpenCode v2 TUI extension. A client can switch conversations without
// changing its PID, launch arguments or server. Publish only the active ID.
import { Plugin } from "@opencode/plugin/tui"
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
        previous = id
        updated = Date.now()
      } catch { /* AX state must never interrupt the TUI. */ }
    }
    publish()
    const timer = setInterval(publish, 150)
    timer.unref?.()
    return () => {
      clearInterval(timer)
      try { rmSync(file, { force: true }) } catch {}
    }
  },
})

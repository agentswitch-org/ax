import { createConnection, type Socket } from 'node:net'

// Only structured, visible assistant text. Bound both the number of parts
// inspected and the encoded prefix; never retain a provider event or tool args.
const maxText = 16384
function visibleText(parts: unknown): string | undefined {
  if (!Array.isArray(parts)) return
  let text = ''
  for (let i = 0; i < Math.min(parts.length, 128) && text.length < maxText; i++) {
    const part = parts[i]
    if (part?.type !== 'text' || typeof part.text !== 'string' || part.hidden || part.phase === 'analysis') continue
    const room = maxText - text.length
    // A sliced string can pin the entire provider buffer until the next turn.
    text += part.text.length <= room ? part.text : Buffer.from(part.text.slice(0, room)).toString()
  }
  return text
}

function providerCode(value: unknown): string {
  const s = typeof value === 'string' ? value.slice(0, 1024) : ''
  if (/quota|billing|credit|balance|\b402\b/i.test(s)) return 'quota'
  if (/\b40[13]\b|unauth|forbidden|authenticat|api[ _-]?key|access denied/i.test(s)) return 'auth'
  if (/\b429\b|rate[ _-]?limit|too many requests/i.test(s)) return 'rate'
  if (/context[ _-]?(length|window|limit)|too many tokens|prompt is too long/i.test(s)) return 'context'
  if (/\b5\d\d\b|overload|unavailable/i.test(s)) return 'overload'
  if (/timed? ?out|network|connection|fetch failed|econn|enotfound/i.test(s)) return 'network'
  return 'provider'
}

type Phase = 'working' | 'tool' | 'waiting' | 'idle' | 'error'
type FeedMessage = {
  role?: string
  timestamp: number
  content?: unknown
  stopReason?: string
  errorMessage?: unknown
}
type FeedEvent = {
  message?: FeedMessage
  messages?: FeedMessage[]
  assistantMessageEvent?: { type: string; reason?: string; error?: FeedMessage; partial?: FeedMessage }
  errorMessage?: unknown
  finalError?: unknown
  success?: boolean
  willContinue?: boolean
  toolCallId?: string
  toolName?: string
}
type FeedContext = {
  mode?: string
  hasUI?: boolean
  agent?: { kind: string }
  sessionManager: { getSessionId(): string }
}

export function nativeFeed(source: 'omp' | 'pi' | 'opencode') {
  const { AX_AGENT_FEED_SOCKET: path, AX_MANAGED_RUN_ID: run, AX_AGENT_FEED_PID: owner } = process.env
  if (source !== process.env.AX_AGENT_FEED_SOURCE || !run || !/^[a-f0-9]{32}$/.test(run) ||
      !path?.endsWith('/' + run + '.sock') || !path.startsWith('/') ||
      (owner !== String(process.pid) && !(source === 'opencode' && owner === String(process.ppid)))) return

  let id = ''
  let phase: Phase = 'idle'
  let text = '', tool = '', error = ''
  let timer: NodeJS.Timeout | undefined
  let socket: Socket | undefined
  let dirty = false
  let timestamp = 0
  let closed = false
  const tools = new Map<string, string>()

  // At most one in flight and one replaceable state. No promises returned
  // to the harness, no synchronous I/O, and a hard deadline even on connect.
  function schedule() {
    if (!dirty || timer || socket) return
    timer = setTimeout(flush, 75)
    timer.unref()
  }
  function flush() {
    timer = undefined
    if (!dirty || !id) return
    dirty = false
    try {
      let output = text.replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, '')
      if (Buffer.byteLength(output) > maxText) {
        const buf = Buffer.allocUnsafe(maxText)
        output = buf.toString('utf8', 0, buf.write(output))
      }
      const Event = { Source: source, Seq: process.hrtime.bigint().toString(), At: Date.now(), Phase: phase, Text: output, Tool: tool, Error: error }
      const body = JSON.stringify({ Op: 'publish', ID: id, RunID: run, Event })
      const frame = Buffer.allocUnsafe(4 + Buffer.byteLength(body))
      frame.writeUInt32BE(frame.length - 4)
      frame.write(body, 4)
      const connection = createConnection({ path })
      socket = connection
      const expiry = setTimeout(() => connection.destroy(), 500)
      expiry.unref()
      connection.unref()
      connection.on('error', () => connection.destroy())
      connection.once('close', () => {
        clearTimeout(expiry)
        if (socket === connection) socket = undefined
        schedule()
      })
      connection.end(frame)
    } catch { socket?.destroy() }
  }
  function update(next: Phase, value = '') {
    if (!id || (next === 'idle' && phase === 'error')) return
    phase = next
    text = next === 'working' ? value : ''
    tool = next === 'tool' ? value : ''
    error = next === 'error' ? providerCode(value) : ''
    dirty = true
    schedule()
  }
  function switchTo(next: string) {
    clearTimeout(timer)
    timer = undefined
    socket?.destroy()
    dirty = false
    id = typeof next === 'string' && next.length <= 132 ? next : ''
    tools.clear()
    timestamp = 0
    closed = false
    phase = 'idle'
    text = tool = error = ''
    if (id) update('idle')
  }
  function progress(kind: 'start' | 'update' | 'end', key: unknown, name?: unknown) {
    if (typeof key !== 'string' || !key || key.length > 256 || closed) return
    if (kind === 'start' && tools.size < 64 && typeof name === 'string' && /^[a-zA-Z0-9_.:/-]{1,128}$/.test(name)) tools.set(key, name)
    const current = tools.get(key)
    if (!current) return
    if (kind !== 'end') return update('tool', current)
    tools.delete(key)
    const remaining = tools.values().next().value
    if (remaining) update('tool', remaining)
    else update('working')
  }
  function begin() {
    tools.clear()
    closed = false
    update('working')
  }
  function fail(reason: unknown) {
    tools.clear()
    update('error', typeof reason === 'string' ? reason : '')
  }

  // Both Pi APIs dispatch the same assistant/tool events. Gate every event
  // on the native context, not a title, cwd, or the launch ID.
  function bind(api: { on(name: string, fn: (event: FeedEvent, ctx: FeedContext) => void): unknown }) {
    function on(name: string, fn: (event: FeedEvent) => void) {
      api.on(name, (event, ctx) => {
        try {
          if (!id || (source === 'omp' ? !ctx.hasUI || ctx.agent?.kind !== 'main' : ctx.mode !== 'tui')) return
          if (ctx.sessionManager.getSessionId() === id) fn(event)
        } catch { /* Malformed or disposed native context. */ }
      })
    }
    on('agent_start', begin)
    on('turn_start', begin)
    if (source === 'omp') {
      on('auto_retry_start', e => fail(e.errorMessage))
      on('auto_retry_end', e => {
        if (e.success === false && e.finalError) fail(e.finalError)
      })
    }
    function message(event: FeedEvent) {
      if (closed) return
      const part = event?.assistantMessageEvent
      const msg = part?.type === 'error' ? part.error : part?.partial ?? event?.message
      if (msg?.role !== 'assistant' || !Number.isFinite(msg.timestamp) || msg.timestamp < timestamp) return
      if (part?.reason === 'aborted' || msg.stopReason === 'aborted') {
        update('idle')
        return
      }
      if (part?.type === 'error' || msg.stopReason === 'error') {
        timestamp = msg.timestamp
        fail(msg.errorMessage)
        return
      }
      if (part && part.type !== 'text_delta' && part.type !== 'text_end') return
      if (timestamp === msg.timestamp && text.length === maxText) return
      const value = visibleText(msg.content)
      if (value === undefined || (timestamp === msg.timestamp && (value.length < text.length || phase === 'error' || tools.size))) return
      timestamp = msg.timestamp
      update('working', value)
    }
    on('message_update', message)
    on('message_end', message)
    on('turn_end', e => {
      if (e.message?.stopReason === 'error') message(e)
    })
    on('tool_execution_start', e => progress('start', e.toolCallId, e.toolName))
    on('tool_execution_update', e => progress('update', e.toolCallId))
    on('tool_execution_end', e => progress('end', e.toolCallId))
    on('agent_end', e => {
      if (closed) return
      const last = Array.isArray(e?.messages) ? e.messages.at(-1) : undefined
      if (last?.role === 'assistant' && last.stopReason === 'error') fail(last.errorMessage)
      tools.clear()
      if (!e?.willContinue) {
        closed = true
        update('idle')
      }
    })
  }
  return { switchTo, bind, update, progress, fail, begin, visibleText }
}

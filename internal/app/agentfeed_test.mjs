import { strict as assert } from 'node:assert'
import { once } from 'node:events'
import { mkdtempSync, rmSync } from 'node:fs'
import { createServer } from 'node:net'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTimeout as delay } from 'node:timers/promises'
import { nativeFeed } from './agentfeed.ts'

function receiver(t, source, stall = false) {
  const dir = mkdtempSync('/tmp/ax-hook-')
  const run = 'a'.repeat(32)
  const path = join(dir, run + '.sock')
  const old = { ...process.env }
  Object.assign(process.env, { XDG_STATE_HOME: dir, AX_AGENT_FEED_PID: String(process.pid), AX_AGENT_FEED_SOURCE: source, AX_MANAGED_RUN_ID: run, AX_AGENT_FEED_SOCKET: path })
  const frames = []
  const clients = new Set()
  const server = createServer({ allowHalfOpen: stall }, c => {
    clients.add(c)
    c.on('close', () => clients.delete(c))
    let data = Buffer.alloc(0)
    c.on('data', b => { data = Buffer.concat([data, b]) })
    c.on('end', () => {
      assert.equal(data.readUInt32BE(), data.length - 4)
      frames.push(JSON.parse(data.toString('utf8', 4)))
      server.emit('frame')
    })
  })
  t.after(() => {
    server.close()
    for (const c of clients) c.destroy()
    process.env = old
    rmSync(dir, { recursive: true, force: true })
  })
  server.listen(path)
  return { server, frames, async next() {
    if (!frames.length) await once(server, 'frame', { signal: AbortSignal.timeout(2000) })
    return frames.shift()
  } }
}

test('coalesces a burst, recovers from a stalled reader and rejects inherited identity', async t => {
  const r = receiver(t, 'pi', true)
  assert.equal(nativeFeed('omp'), undefined)
  const feed = nativeFeed('pi')
  process.env.AX_AGENT_FEED_PID = String(process.ppid)
  assert.equal(nativeFeed('pi'), undefined)
  const handlers = new Map()
  feed.bind({ on: (name, fn) => handlers.set(name, fn) })
  feed.switchTo('current')
  const ctx = { mode: 'tui', sessionManager: { getSessionId: () => 'current' } }
  const update = handlers.get('message_update')
  const part = { type: 'text', text: 'visible' }
  const partial = { role: 'assistant', timestamp: 1, content: [{ type: 'thinking', thinking: 'private' }, part] }
  const event = { assistantMessageEvent: { type: 'text_delta', partial } }
  const burst = fn => {
    const start = performance.now()
    for (let i = 0; i < 20000; i++) fn(event, ctx)
    return performance.now() - start
  }
  const disabled = burst(() => {})
  const active = burst(update)
  t.diagnostic(`20000 updates: no handler ${disabled.toFixed(2)}ms; enabled ${active.toFixed(2)}ms; ${(active * 1000 / 20000).toFixed(3)}us/update`)
  assert.equal((await r.next()).Event.Text, 'visible')
  part.text = 'visible after a drop'
  burst(update)
  await delay(160)
  assert.equal(r.frames.length, 0)
  assert.equal((await r.next()).Event.Text, part.text)
  feed.switchTo('')
})

test('OMP retry exhaustion survives settle, cancellation is not a provider failure', async t => {
  const r = receiver(t, 'omp')
  const feed = nativeFeed('omp')
  const handlers = new Map()
  feed.bind({ on: (name, fn) => handlers.set(name, fn) })
  feed.switchTo('current')
  const ctx = { hasUI: true, agent: { kind: 'main' }, sessionManager: { getSessionId: () => 'current' } }
  const emit = (name, event = {}) => handlers.get(name)(event, ctx)
  emit('agent_start')
  emit('auto_retry_start', { errorMessage: 'connection failed: token=private' })
  assert.equal((await r.next()).Event.Error, 'network')
  emit('auto_retry_end', { success: false, finalError: 'quota exceeded: private' })
  emit('agent_end')
  assert.equal((await r.next()).Event.Error, 'quota')
  emit('agent_start')
  emit('message_update', { assistantMessageEvent: { type: 'error', reason: 'aborted', error: { role: 'assistant', timestamp: 30, stopReason: 'aborted' } } })
  assert.equal((await r.next()).Event.Phase, 'idle')
  feed.switchTo('')
})

test('OpenCode v2 local TUI uses the selected native assistant, tool, permission and error only', async t => {
  const r = receiver(t, 'opencode')
  const { registerHooks } = await import('node:module')
  const hooks = registerHooks({ resolve(spec, ctx, next) {
    if (spec === '@opencode/plugin/tui') return { shortCircuit: true, url: 'data:text/javascript,export const Plugin={define:x=>x}' }
    return next(spec, ctx)
  } })
  t.after(() => hooks.deregister())
  const plugin = (await import('./opencode/tui.ts')).default
  let listen
  const message = { type: 'assistant', content: [{ type: 'reasoning', text: 'private' }, { type: 'text', text: 'visible' }] }
  const cleanup = plugin.setup({
    ui: { router: { current: () => ({ type: 'session', sessionID: 'ses_current' }) } },
    data: { listen: fn => { listen = fn }, session: { message: { get: () => message } } },
  })
  t.after(cleanup)
  let created = 1
  const emit = (type, data = {}) => listen({ details: { type, created: created++, data: { sessionID: 'ses_current', assistantMessageID: 'a', ...data } } })
  emit('session.step.started')
  emit('session.text.delta', { delta: 'private' })
  emit('session.reasoning.delta', { delta: 'private' })
  emit('session.step.failed', { error: { message: 'private' }, sessionID: 'ses_elsewhere' })
  const first = await r.next()
  assert.equal(first.ID, 'ses_current')
  assert.equal(first.Event.Text, 'visible')
  emit('session.tool.input.started', { id: 'tool', name: 'read' })
  emit('session.tool.progress', { id: 'tool', metadata: { secret: 'private' } })
  assert.equal((await r.next()).Event.Tool, 'read')
  emit('permission.asked')
  assert.equal((await r.next()).Event.Phase, 'waiting')
  emit('session.step.failed', { error: { message: '401 token=private' } })
  emit('session.idle')
  const last = await r.next()
  assert.equal(last.Event.Error, 'auth')
  assert(!JSON.stringify(last).includes('private'))
})

// Runs in a private test PTY as the native extension host. No model requests.
import { createInterface } from 'node:readline'
import { mkdirSync, writeFileSync } from 'node:fs'
import { spawnSync } from 'node:child_process'
import { join } from 'node:path'
import { pathToFileURL } from 'node:url'

const source = process.argv[2]
let id = process.env.AX_SESSION_ID
const ctx = { mode: 'tui', hasUI: true, agent: { kind: 'main' }, sessionManager: { getSessionId: () => id } }
const handlers = new Map()
function emit(type, event = {}, context = ctx) {
  for (const fn of handlers.get(type) ?? []) fn({ type, ...event }, context)
}
function partial(text, timestamp = 10, context = ctx) {
  const message = { role: 'assistant', timestamp, content: [
    { type: 'thinking', thinking: 'private' }, { type: 'text', text },
    { type: 'toolCall', arguments: { secret: 'private' } },
  ] }
  emit('message_update', { message, assistantMessageEvent: { type: 'text_delta', partial: message, delta: 'not cumulative' } }, context)
}
function claude(event, state) {
  const input = JSON.stringify({ session_id: id, hook_event_name: event, notification_type: 'permission_prompt', cwd: process.cwd() })
  const result = spawnSync(process.env.AX_TEST_HOOK_BIN, ['hookstate', state], { input })
  if (result.status !== 0) throw Error(String(result.stderr))
}
if (source === 'claude') {
  const dir = join(process.env.HOME, '.claude', 'sessions')
  mkdirSync(dir, { recursive: true })
  writeFileSync(join(dir, `${process.pid}.json`), JSON.stringify({ pid: process.pid, sessionId: id, startedAt: Date.now() }))
  claude('UserPromptSubmit', 'working')
} else {
  const path = process.argv[process.argv.indexOf('--extension') + 1]
  const { default: route } = await import(pathToFileURL(path))
  route({ on(type, fn) { handlers.set(type, [...(handlers.get(type) ?? []), fn]) } })
  emit('session_start')
  emit('agent_start')
  partial('first')
}
console.log('feed-ready')
for await (const line of createInterface({ input: process.stdin })) {
  if (source === 'claude') {
    if (line === 'wait') claude('Notification', 'blocked')
    if (line === 'stop') claude('Stop', 'stop')
  } else if (line === 'partial') {
    partial('first\nsecond\x1b\x07')
    partial('late', 9)
    partial('short')
    partial('private from another conversation', 12, { ...ctx, sessionManager: { getSessionId: () => 'another' } })
    partial('private from child', 12, { ...ctx, mode: 'rpc', agent: { kind: 'subagent' } })
    emit('message_update', { message: { role: 'user', text: 'private' } })
    emit('message_update', undefined, { get mode() { throw Error('disposed') } })
  } else if (line === 'tool') {
    const tool = { toolCallId: 'run', toolName: 'bash', args: { command: 'private' }, partialResult: 'private' }
    emit('tool_execution_start', tool)
    emit('tool_execution_update', tool)
    emit('tool_execution_end', { toolCallId: 'late' })
  } else if (line === 'fail') {
    emit('tool_execution_end', { toolCallId: 'run' })
    const message = { role: 'assistant', timestamp: 11, stopReason: 'error', errorMessage: '429 rate limit (Authorization: private)' }
    emit('message_end', { message })
    emit('agent_end', { messages: [message] })
    partial('delayed after failure', 12)
  } else if (line.startsWith('switch ')) {
    emit(source === 'pi' ? 'session_shutdown' : 'session_before_switch', { reason: 'new' })
    id = line.slice(7)
    emit(source === 'pi' ? 'session_start' : 'session_switch')
    emit('agent_start')
    partial('界'.repeat(30000), 1)
  } else if (line === 'done') {
    emit('agent_end')
  }
}

import assert from 'node:assert/strict'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'
import route from './pi/route.ts'

test('Pi attests only an empty new managed Session until the first save', () => {
  const root = mkdtempSync(join(tmpdir(), 'ax-pi-fresh-'))
  const dir = join(root, 'ax', 'pi-tui')
  mkdirSync(dir, { recursive: true })
  const file = join(root, 'session.jsonl')
  const marker = join(dir, `${process.pid}.fresh`)
  const events = new Map()
  const id = '12345678-1234-4321-9876-000000000001'
  const ctx = { mode: 'tui', sessionManager: {
    getSessionId: () => id, getSessionFile: () => file, getEntries: () => [{ type: 'model_change' }],
  } }
  const env = process.env
  const argv = process.argv
  try {
    process.env = { XDG_STATE_HOME: root, AX_SESSION_ID: id, AX_AGENT_FEED_PID: String(process.pid), AX_MANAGED_RUN_ID: 'run' }
    process.argv = ['node', 'pi', '--session', file]
    route({ on: (name, fn) => events.set(name, fn) })
    const start = events.get('session_start')
    start({}, ctx)
    assert.equal(existsSync(marker), false, 'resume of a missing file')
    process.argv = ['node', 'pi', '--session-id', id]
    start({}, ctx)
    assert.equal(readFileSync(marker, 'utf8'), `${id}\trun\t${file}`)
    writeFileSync(file, 'saved')
    events.get('message_end')()
    rmSync(file)
    assert.equal(existsSync(marker), false, 'lost file must not resurrect pre-save state')
    ctx.sessionManager.getEntries = () => [{ type: 'message' }]
    start({}, ctx)
    assert.equal(existsSync(marker), false, 'in-memory history without a journal')
    ctx.sessionManager.getEntries = () => []
    start({}, ctx)
    events.get('session_shutdown')({ reason: 'switch' })
    assert.equal(existsSync(marker), false, 'session switch')
  } finally {
    events.get('session_shutdown')?.({ reason: 'quit' })
    process.env = env
    process.argv = argv
    rmSync(root, { recursive: true, force: true })
  }
})

// Run with Node 22.7+: node --test internal/app/route_media_stage_test.mjs
import assert from 'node:assert/strict'
import { lstatSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, symlinkSync, truncateSync, utimesSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'

import piRoute, {
  collectMessageTexts as piCollectMessageTexts,
  extractMediaRefs as piExtractMediaRefs,
  isProtectedMediaDir as piIsProtectedMediaDir,
  sharedMediaKey as piSharedMediaKey,
  stageMediaFromTexts as piStageMediaFromTexts,
} from './pi/route.ts'

import ompRoute, {
  collectMessageTexts as ompCollectMessageTexts,
  extractMediaRefs as ompExtractMediaRefs,
  isProtectedMediaDir as ompIsProtectedMediaDir,
  sharedMediaKey as ompSharedMediaKey,
  stageMediaFromTexts as ompStageMediaFromTexts,
} from './omp/route.ts'

const PNG_BYTES = Buffer.from('\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsample-v1', 'binary')
const JPG_BYTES = Buffer.from([0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00])
const PDF_BYTES = Buffer.from('%PDF-1.7\n1 0 obj\n<<>>\nendobj\n')

const TARGETS = [
  {
    name: 'pi/route.ts',
    route: piRoute,
    sharedMediaKey: piSharedMediaKey,
    isProtectedMediaDir: piIsProtectedMediaDir,
    extractMediaRefs: piExtractMediaRefs,
    collectMessageTexts: piCollectMessageTexts,
    stageMediaFromTexts: piStageMediaFromTexts,
  },
  {
    name: 'omp/route.ts',
    route: ompRoute,
    sharedMediaKey: ompSharedMediaKey,
    isProtectedMediaDir: ompIsProtectedMediaDir,
    extractMediaRefs: ompExtractMediaRefs,
    collectMessageTexts: ompCollectMessageTexts,
    stageMediaFromTexts: ompStageMediaFromTexts,
  },
]

test('SHA-256 key parity with Go sharedMediaKey', () => {
  const expected = '11d71609ec63bad774d27f5bc60718845dd4fc67e5c53d42384946d648772de4'
  for (const t of TARGETS) {
    assert.equal(t.sharedMediaKey('31d0223e', '/Users/alice/Documents/roomba/map.png'), expected, t.name)
  }
})

test('isProtectedMediaDir matches Documents, Desktop, Downloads cleanly', () => {
  const root = mkdtempSync(join(tmpdir(), 'ax-stage-home-'))
  try {
    const home = join(root, 'Alice')
    mkdirSync(join(home, 'Documents', 'proj'), { recursive: true })
    for (const t of TARGETS) {
      assert.equal(t.isProtectedMediaDir(home, join(home, 'Documents')), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'Documents', 'proj', 'map.png')), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'Desktop', 'shot.png')), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'Downloads', 'clip.mp4')), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'DOCUMENTS', 'proj', 'map.png')), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, '~/Documents/proj/map.png'), true, t.name)
      assert.equal(t.isProtectedMediaDir(home, home), false, t.name)
      assert.equal(t.isProtectedMediaDir(home, '~'), false, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'Documents2', 'map.png')), false, t.name)
      assert.equal(t.isProtectedMediaDir(home, join(home, 'src', 'repo', 'map.png')), false, t.name)
    }
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
})

test('extractMediaRefs parity with Go ExtractMediaRefs and markdown.js', () => {
  const md = [
    'Here is ![Plot](charts/plot.png) and [View](<file:///work/art%20(1).png> "title").',
    'Escaped ![Detail](/work/my\\ photo\\ \\(2\\).jpg) and [![Play](poster.jpg)](movie.webm).',
    'Inline `films/final.mp4` and `track.mp3` and [Report](results.pdf).',
    'Plain: file:///work/direct.webp, sandbox:/mnt/data/gen.png, ~/Documents/roomba/map.png.',
    'Ignore https://cdn.example/art.png javascript:bad.png //host/share.png notes.txt .png',
    '```markdown',
    '![Fenced](/work/in-fence.png)',
    '```',
    'After: ok.svg.',
  ].join('\n')

  const want = [
    'charts/plot.png',
    '/work/art (1).png',
    '/work/my photo (2).jpg',
    'movie.webm',
    'poster.jpg',
    'films/final.mp4',
    'track.mp3',
    'results.pdf',
    '/work/direct.webp',
    '/mnt/data/gen.png',
    '~/Documents/roomba/map.png',
    'ok.svg',
  ]
  for (const t of TARGETS) {
    assert.deepEqual(t.extractMediaRefs(md), want, t.name)
  }
})

for (const target of TARGETS) {
  test(`${target.name}: stageMediaFromTexts stages confined regular files, skips escapes and unchanged copies`, () => {
    const root = mkdtempSync(join(tmpdir(), 'ax-stage-fixture-'))
    try {
      const home = join(root, 'home')
      const stateDir = join(root, 'state')
      const outsideDir = join(root, 'outside')
      const docsWork = join(home, 'Documents', 'roomba')
      const chartsDir = join(docsWork, 'charts')
      const srcWork = join(home, 'src', 'repo')
      mkdirSync(chartsDir, { recursive: true })
      mkdirSync(srcWork, { recursive: true })
      mkdirSync(outsideDir, { recursive: true })

      const relPlot = join(chartsDir, 'plot.png')
      const absPhoto = join(docsWork, 'photo.jpg')
      const pdfDoc = join(docsWork, 'report.pdf')
      const fakePng = join(docsWork, 'fake.png')
      const outsidePng = join(outsideDir, 'secret.png')
      const srcPng = join(srcWork, 'local.png')
      const bigPng = join(docsWork, 'huge.png')

      writeFileSync(relPlot, PNG_BYTES)
      writeFileSync(absPhoto, JPG_BYTES)
      writeFileSync(pdfDoc, PDF_BYTES)
      writeFileSync(fakePng, Buffer.from('SECRET=1'))
      writeFileSync(outsidePng, PNG_BYTES)
      writeFileSync(srcPng, PNG_BYTES)
      writeFileSync(bigPng, PNG_BYTES)
      truncateSync(bigPng, 50 * 1024 * 1024 + 1)

      const escapeLink = join(docsWork, 'escape.png')
      const dirEscape = join(docsWork, 'outlink')
      symlinkSync(outsidePng, escapeLink)
      symlinkSync(outsideDir, dirEscape)

      const sessionId = '31d0223e'
      const texts = target.collectMessageTexts([
        {
          role: 'assistant',
          content: [
            {
              type: 'text',
              text: `![Plot](charts/plot.png) [Photo](${absPhoto}) \`report.pdf\` ![Fake](fake.png) ![Big](huge.png) ![Esc](escape.png) ![DirEsc](outlink/secret.png) ${srcPng}`,
            },
          ],
        },
      ])

      // Non-darwin without explicit isProtected must do nothing.
      const noop = target.stageMediaFromTexts({
        sessionId,
        cwd: docsWork,
        texts,
        home,
        stateDir,
        platform: 'linux',
      })
      assert.deepEqual(noop, { staged: 0, skipped: 0 })

      // Darwin stages exactly the 3 valid confined files.
      const first = target.stageMediaFromTexts({
        sessionId,
        cwd: docsWork,
        texts,
        home,
        stateDir,
        platform: 'darwin',
      })
      assert.deepEqual(first, { staged: 3, skipped: 0 })

      const stageDir = join(stateDir, 'ax', 'session-media')
      for (const [abs, expectedBytes] of [
        [relPlot, PNG_BYTES],
        [absPhoto, JPG_BYTES],
        [pdfDoc, PDF_BYTES],
      ]) {
        const key = target.sharedMediaKey(sessionId, abs)
        const dest = join(stageDir, key)
        assert.deepEqual(readFileSync(dest), expectedBytes)
        const origStat = statSync(abs)
        const copyStat = lstatSync(dest)
        assert.equal(copyStat.isFile(), true)
        assert.equal(copyStat.size, origStat.size)
        assert.ok(Math.abs(copyStat.mtimeMs - origStat.mtimeMs) <= 1)
        if (process.platform !== 'win32') {
          assert.equal(copyStat.mode & 0o777, 0o600)
        }
        const meta = JSON.parse(readFileSync(`${dest}.meta`, 'utf8'))
        assert.deepEqual(meta, { session_id: sessionId, path: abs })
      }

      // Blocked targets must never exist in session-media.
      for (const blocked of [fakePng, outsidePng, srcPng, bigPng, escapeLink, join(dirEscape, 'secret.png')]) {
        const dest = join(stageDir, target.sharedMediaKey(sessionId, blocked))
        assert.throws(() => lstatSync(dest))
      }

      // Second call skips all 3 without rewriting.
      const second = target.stageMediaFromTexts({
        sessionId,
        cwd: docsWork,
        texts,
        home,
        stateDir,
        platform: 'darwin',
      })
      assert.deepEqual(second, { staged: 0, skipped: 3 })

      // Updating an original triggers re-staging with the new content.
      const updated = Buffer.from('\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsample-v2-updated', 'binary')
      writeFileSync(relPlot, updated)
      const futureSec = Math.floor(Date.now() / 1000) + 10
      utimesSync(relPlot, futureSec, futureSec)

      const third = target.stageMediaFromTexts({
        sessionId,
        cwd: docsWork,
        texts,
        home,
        stateDir,
        platform: 'darwin',
      })
      assert.deepEqual(third, { staged: 1, skipped: 2 })
      assert.deepEqual(readFileSync(join(stageDir, target.sharedMediaKey(sessionId, relPlot))), updated)
    } finally {
      rmSync(root, { recursive: true, force: true })
    }
  })

  test(`${target.name}: turn_end and agent_end handlers never throw even on broken context`, () => {
    const handlers = new Map()
    const fakeApi = {
      on(event, fn) {
        handlers.set(event, fn)
      },
    }
    const prevSession = process.env.AX_SESSION_ID
    const prevOmpDir = process.env.AX_OMP_ROUTE_DIR
    const dir = mkdtempSync(join(tmpdir(), 'ax-route-dir-'))
    try {
      process.env.AX_SESSION_ID = 'test-session-id'
      process.env.AX_OMP_ROUTE_DIR = dir
      target.route(fakeApi)

      if (process.platform === 'darwin') {
        assert.equal(typeof handlers.get('turn_end'), 'function')
        assert.equal(typeof handlers.get('agent_end'), 'function')
        const brokenCtx = {
          get cwd() { throw new Error('boom') },
          sessionManager: { getSessionId() { throw new Error('boom') } },
        }
        assert.doesNotThrow(() => handlers.get('turn_end')({ message: { content: 'a.png' } }, brokenCtx))
        assert.doesNotThrow(() => handlers.get('agent_end')({ messages: [{ content: 'a.png' }] }, brokenCtx))
        // Must return undefined so Pi boundary handlers never alter turn continuation.
        assert.equal(handlers.get('turn_end')({ message: { content: 'hello' }, toolResults: [] }, { cwd: dir, sessionManager: { getSessionId: () => 's1' } }), undefined)
      }
    } finally {
      if (prevSession === undefined) delete process.env.AX_SESSION_ID
      else process.env.AX_SESSION_ID = prevSession
      if (prevOmpDir === undefined) delete process.env.AX_OMP_ROUTE_DIR
      else process.env.AX_OMP_ROUTE_DIR = prevOmpDir
      rmSync(dir, { recursive: true, force: true })
    }
  })
}


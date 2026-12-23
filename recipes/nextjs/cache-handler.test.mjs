// node --test recipes/nextjs/cache-handler.test.mjs
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

const cache = fs.mkdtempSync(path.join(os.tmpdir(), 'cache-handler-'))
process.env.CACHE_DIR = cache
// Two module instances are two replicas on one volume.
const [one, two] = await Promise.all(['one', 'two'].map((name) => import(`./platform/cache-handler.mjs?${name}`)))
test.after(() => fs.rmSync(cache, { recursive: true, force: true }))

const now = Date.now()
const entry = (text, facts) => ({
  value: new Response(text).body, tags: ['tag'], stale: 300, revalidate: 900, expire: 3600, timestamp: Date.now(), ...facts,
})
const read = async (replica, key, softTags = []) => {
  const found = await replica.useCache.get(key, softTags)
  return found && { text: await new Response(found.value).text(), revalidate: found.revalidate }
}
// The memo of a tag stamp lives one second.
const later = (t) => t.mock.timers.enable({ apis: ['Date'], now: Date.now() + 2000 })

test('a replica reads the entry of another replica', async () => {
  await one.useCache.set('shared', Promise.resolve(entry('line 1\nline 2 é')))
  assert.deepEqual(await read(two, 'shared'), { text: 'line 1\nline 2 é', revalidate: 900 })
  assert.equal(await read(two, 'absent'), undefined)
})

test('an entry past expire is a miss, and an entry with expire 0 is not stored', async () => {
  await one.useCache.set('old', Promise.resolve(entry('old', { timestamp: now - 7200_000 })))
  await one.useCache.set('dynamic', Promise.resolve(entry('dynamic', { expire: 0 })))
  assert.equal(await read(one, 'old'), undefined)
  assert.equal(await read(one, 'dynamic'), undefined)
})

test('a tag without durations expires the entry on each replica', async (t) => {
  await one.useCache.set('expired', Promise.resolve(entry('v', { tags: ['expired'] })))
  await read(one, 'expired')
  await two.useCache.updateTags(['expired'])
  later(t)
  assert.equal(await read(one, 'expired'), undefined)
})

test('a tag with durations makes the entry stale until the tag expires', async (t) => {
  await one.useCache.set('stale', Promise.resolve(entry('v', { tags: ['stale'], expire: 7200 })))
  await two.useCache.updateTags(['stale'], { expire: 3600 })
  later(t)
  assert.deepEqual(await read(one, 'stale'), { text: 'v', revalidate: -1 })
  t.mock.timers.setTime(Date.now() + 3601_000)
  assert.equal(await read(one, 'stale'), undefined)
})

test('a soft tag expires the entry', async () => {
  await one.useCache.set('soft', Promise.resolve(entry('v')))
  await one.useCache.updateTags(['_N_T_/page'])
  assert.equal(await read(one, 'soft', ['_N_T_/page']), undefined)
})

test('a failed render stores nothing and does not throw', async () => {
  await one.useCache.set('failed', Promise.reject(new Error('render')))
  assert.equal(await read(one, 'failed'), undefined)
})

test('a page is cached again after revalidateTag with a profile', async (t) => {
  const handler = new one.default({})
  const page = { kind: 'APP_PAGE', html: 'v1', headers: { 'x-next-cache-tags': 'page' } }
  await handler.set('/page', page, {})
  assert.equal((await handler.get('/page', { kind: 'APP_PAGE' })).value.html, 'v1')
  await handler.revalidateTag('page', { expire: 31536000 })
  assert.equal(await handler.get('/page', { kind: 'APP_PAGE' }), null)
  await new Promise((done) => setTimeout(done, 20))
  await handler.set('/page', { ...page, html: 'v2' }, {})
  assert.equal((await handler.get('/page', { kind: 'APP_PAGE' })).value.html, 'v2')
})

test('the sweep removes an expired entry and keeps the others', async (t) => {
  t.mock.timers.enable({ apis: ['setInterval'] })
  const { default: Handler, useCache } = await import('./platform/cache-handler.mjs?sweep')
  new Handler({})
  await useCache.set('sweep-old', Promise.resolve(entry('old', { timestamp: now - 7200_000 })))
  await useCache.set('sweep-new', Promise.resolve(entry('new')))
  const folder = path.join(cache, 'data', 'default', 'use-cache')
  const expired = () => fs.readdirSync(folder).filter((name) => fs.statSync(path.join(folder, name)).mtimeMs < Date.now())
  assert.notEqual(expired().length, 0)
  t.mock.timers.tick(10 * 60 * 1000)
  for (let i = 0; i < 100 && expired().length; i++) await new Promise((done) => setTimeout(done, 10))
  assert.equal(expired().length, 0)
  assert.equal(await new Response((await useCache.get('sweep-new', [])).value).text(), 'new')
})

test('the wrappers load the store, and the file tracer of Next.js finds no path to it', async () => {
  const app = fs.mkdtempSync(path.join(os.tmpdir(), 'inject-'))
  test.after(() => fs.rmSync(app, { recursive: true, force: true }))
  fs.copyFileSync(new URL('./platform/cache-handler.mjs', import.meta.url), path.join(app, 'deployyy-cache-store.mjs'))
  execFileSync(process.execPath, [fileURLToPath(new URL('./platform/inject-next-config.mjs', import.meta.url))], { cwd: app })
  for (const name of ['deployyy-cache-handler.mjs', 'deployyy-use-cache-handler.mjs']) {
    assert.doesNotMatch(fs.readFileSync(path.join(app, name), 'utf8'), /import\((\/\*.*?\*\/|\s)*["'`]/)
  }
  const { default: wrapper } = await import(path.join(app, 'deployyy-use-cache-handler.mjs'))
  await one.useCache.set('wrapped', Promise.resolve(entry('v')))
  assert.equal(await new Response((await wrapper.get('wrapped', [])).value).text(), 'v')
})

test('revalidateTag notifies the operator edge-purge endpoint when configured', async (t) => {
  const { default: http } = await import('node:http')
  const received = []
  const server = http.createServer((req, res) => {
    let body = ''
    req.on('data', (c) => (body += c))
    req.on('end', () => {
      received.push({ method: req.method, auth: req.headers.authorization, body: JSON.parse(body) })
      res.writeHead(204)
      res.end()
    })
  })
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
  t.after(() => server.close())

  const { port } = server.address()
  process.env.DEPLOYYY_EDGE_PURGE_URL = `http://127.0.0.1:${port}/purge`
  process.env.DEPLOYYY_EDGE_PURGE_TOKEN = 'test-token-123'
  t.after(() => {
    delete process.env.DEPLOYYY_EDGE_PURGE_URL
    delete process.env.DEPLOYYY_EDGE_PURGE_TOKEN
  })

  const handler = new one.default({})
  await handler.revalidateTag(['product-42', 'catalog'])
  assert.equal(received.length, 1)
  assert.equal(received[0].method, 'POST')
  assert.equal(received[0].auth, 'Bearer test-token-123')
  assert.deepEqual(received[0].body.tags, ['product-42', 'catalog'])
  assert.ok(received[0].body.expired > 0)

  // When Bunny Edge Storage Cache is active, page get/set are no-ops (no stale replica disk cache).
  const page = { kind: 'APP_PAGE', html: 'edge-owned', headers: { 'x-next-cache-tags': 'edge' } }
  await handler.set('/edge-page', page, {})
  assert.equal(await handler.get('/edge-page', { kind: 'APP_PAGE' }), null)
})

test('without CACHE_DIR, nothing is written to pod-local .next/cache/shared', async (t) => {
  const prev = process.env.CACHE_DIR
  const cwd = process.cwd()
  const tmpCwd = fs.mkdtempSync(path.join(os.tmpdir(), 'no-cache-dir-'))
  delete process.env.CACHE_DIR
  process.chdir(tmpCwd)
  t.after(() => {
    process.chdir(cwd)
    if (prev !== undefined) process.env.CACHE_DIR = prev
    fs.rmSync(tmpCwd, { recursive: true, force: true })
  })

  const { default: Handler, useCache } = await import('./platform/cache-handler.mjs?no-cache-dir')
  const handler = new Handler({})
  await handler.set('/p', { kind: 'APP_PAGE', html: 'hi' }, {})
  await handler.set('f1', { kind: 'FETCH', data: { body: 'ok' } }, { tags: ['t'] })
  await useCache.set('u1', Promise.resolve(entry('v')))
  assert.equal(await handler.get('/p', { kind: 'APP_PAGE' }), null)
  assert.equal(await handler.get('f1', { kind: 'FETCH' }), null)
  assert.equal(await useCache.get('u1', []), undefined)
  assert.equal(fs.existsSync(path.join(tmpCwd, '.next')), false)
})

test('inject-next-config disables isrFlushToDisk so Next.js does not write .next/cache/images to pod disk', async () => {
  const app = fs.mkdtempSync(path.join(os.tmpdir(), 'inject-cfg-'))
  test.after(() => fs.rmSync(app, { recursive: true, force: true }))
  fs.mkdirSync(path.join(app, 'node_modules', 'next'), { recursive: true })
  fs.writeFileSync(path.join(app, 'node_modules', 'next', 'package.json'), JSON.stringify({ version: '16.5.1' }))
  fs.copyFileSync(new URL('./platform/cache-handler.mjs', import.meta.url), path.join(app, 'deployyy-cache-store.mjs'))
  execFileSync(process.execPath, [fileURLToPath(new URL('./platform/inject-next-config.mjs', import.meta.url))], { cwd: app })
  const { default: buildConfig } = await import(path.join(app, 'next.config.mjs'))
  const cfg = await buildConfig('phase-production-server', { defaultConfig: {} })
  assert.equal(cfg.experimental?.isrFlushToDisk, false)
  assert.equal(cfg.cacheMaxMemorySize, 0)
})

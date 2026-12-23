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
  t.after(() => {
    server.closeAllConnections?.()
    server.close()
  })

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

test('DEPLOYYY_KV_URL shares fetch, useCache, and tag invalidations across replicas with zero disk writes', async (t) => {
  const { default: net } = await import('node:net')
  const store = new Map() // key -> Buffer
  const expectedPass = 'ns-secret-token'

  const encodeBulk = (buf) => (buf == null ? Buffer.from('$-1\r\n') : Buffer.concat([Buffer.from(`$${buf.length}\r\n`), buf, Buffer.from('\r\n')]))

  const sockets = new Set()
  const server = net.createServer((sock) => {
    sockets.add(sock)
    sock.on('close', () => sockets.delete(sock))
    let buf = Buffer.alloc(0)
    let authed = false
    const parseCmd = () => {
      if (buf.length === 0 || buf[0] !== 42) return null
      const nl = buf.indexOf('\r\n')
      if (nl < 0) return null
      const count = parseInt(buf.subarray(1, nl).toString('utf8'), 10)
      let pos = nl + 2
      const args = []
      for (let i = 0; i < count; i++) {
        if (pos >= buf.length || buf[pos] !== 36) return null
        const lenEnd = buf.indexOf('\r\n', pos + 1)
        if (lenEnd < 0) return null
        const len = parseInt(buf.subarray(pos + 1, lenEnd).toString('utf8'), 10)
        const end = lenEnd + 2 + len
        if (end + 2 > buf.length) return null
        args.push(Buffer.from(buf.subarray(lenEnd + 2, end)))
        pos = end + 2
      }
      buf = buf.subarray(pos)
      return args
    }
    sock.on('data', (chunk) => {
      buf = Buffer.concat([buf, chunk])
      let args
      while ((args = parseCmd())) {
        const cmd = args[0].toString('utf8').toUpperCase()
        if (cmd === 'AUTH') {
          if (args[1]?.toString('utf8') === expectedPass) {
            authed = true
            sock.write('+OK\r\n')
          } else {
            sock.write('-ERR invalid password\r\n')
          }
          continue
        }
        if (!authed) {
          sock.write('-NOAUTH\r\n')
          continue
        }
        if (cmd === 'SET') {
          store.set(args[1].toString('utf8'), args[2])
          sock.write('+OK\r\n')
        } else if (cmd === 'GET') {
          sock.write(encodeBulk(store.get(args[1].toString('utf8')) ?? null))
        } else if (cmd === 'MGET') {
          const parts = [Buffer.from(`*${args.length - 1}\r\n`)]
          for (let i = 1; i < args.length; i++) parts.push(encodeBulk(store.get(args[i].toString('utf8')) ?? null))
          sock.write(Buffer.concat(parts))
        } else {
          sock.write('-ERR unknown\r\n')
        }
      }
    })
  })
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve))
  t.after(() => {
    for (const s of sockets) s.destroy()
    server.close()
  })

  const prevDir = process.env.CACHE_DIR
  const prevKV = process.env.DEPLOYYY_KV_URL
  const cwd = process.cwd()
  const tmpCwd = fs.mkdtempSync(path.join(os.tmpdir(), 'kv-only-'))
  delete process.env.CACHE_DIR
  process.env.DEPLOYYY_KV_URL = `redis://:${expectedPass}@127.0.0.1:${server.address().port}`
  process.chdir(tmpCwd)
  t.after(() => {
    process.chdir(cwd)
    if (prevDir !== undefined) process.env.CACHE_DIR = prevDir
    if (prevKV !== undefined) process.env.DEPLOYYY_KV_URL = prevKV
    else delete process.env.DEPLOYYY_KV_URL
    fs.rmSync(tmpCwd, { recursive: true, force: true })
  })

  const [r1, r2] = await Promise.all(['kv-r1', 'kv-r2'].map((q) => import(`./platform/cache-handler.mjs?${q}`)))
  const h1 = new r1.default({})
  const h2 = new r2.default({})

  // Fetch cache shared across replicas with Buffer preservation
  await h1.set('fetch-key', { kind: 'FETCH', data: { body: Buffer.from('hello-kv'), headers: {} } }, { tags: ['cat-1'], revalidate: 120 })
  const gotFetch = await h2.get('fetch-key', { kind: 'FETCH', tags: ['cat-1'] })
  assert.equal(gotFetch.value.data.body.toString('utf8'), 'hello-kv')

  // Pages are no-ops when KV + edge cache mode is active
  await h1.set('/page-kv', { kind: 'APP_PAGE', html: 'nope' }, {})
  assert.equal(await h2.get('/page-kv', { kind: 'APP_PAGE' }), null)

  // Next 16 "use cache" shared across replicas with binary/UTF-8 bytes
  await r1.useCache.set('uc-key', Promise.resolve(entry('binary-line\né-€', { tags: ['cat-1'] })))
  const gotUC = await r2.useCache.get('uc-key', [])
  assert.equal(await new Response(gotUC.value).text(), 'binary-line\né-€')

  // Tag revalidation on replica 2 invalidates both fetch and useCache on replica 1
  await h2.revalidateTag('cat-1')
  later(t)
  assert.equal(await h1.get('fetch-key', { kind: 'FETCH', tags: ['cat-1'] }), null)
  assert.equal(await r1.useCache.get('uc-key', []), undefined)

  // Zero files written to pod-local disk
  assert.equal(fs.existsSync(path.join(tmpCwd, '.next')), false)
})

/**
 * Platform cache handler for Next.js and GraphCommerce projects.
 *
 * Owned by the platform (ho-nl/deployyy). The nextjs recipe copies this file
 * into the build as `deployyy-cache-store.mjs`, and `inject-next-config.mjs`
 * wires `cacheHandler`, `cacheHandlers` (Next 16), `cacheMaxMemorySize: 0`,
 * and `experimental.isrFlushToDisk: false`.
 *
 * Runtime configuration:
 *   DEPLOYYY_KV_URL          — isolated Kvrocks/Redis RESP endpoint
 *                              (`redis://:<token>@host:port`) for shared fetch
 *                              cache, Next 16 `"use cache"`, and tag stamps.
 *   DEPLOYYY_EDGE_PURGE_URL  — operator edge-cache purge endpoint. When set,
 *                              Bunny Edge + StorageZone owns full-page/route
 *                              and `/_next/image` caching, so page get/set are
 *                              no-ops and tag revalidations purge the edge.
 *   CACHE_DIR                — legacy shared directory fallback (tests/local).
 *                              Never falls back to pod-local `.next/cache`.
 *
 * Every fs call carries a turbopackIgnore comment so Turbopack (Next 16) does
 * not trace the workspace into the standalone output.
 */
import fs from 'node:fs/promises'
import { readFileSync } from 'node:fs'
import net from 'node:net'
import path from 'node:path'
import { createHash, randomUUID } from 'node:crypto'

const CACHE_DIR = process.env.CACHE_DIR || ''
const KV_URL = process.env.DEPLOYYY_KV_URL || ''
const edgeCacheActive = () => Boolean(process.env.DEPLOYYY_EDGE_PURGE_URL)
const BUILD_GRACE_MS = 60 * 60 * 1000
const EVICTION_INTERVAL_MS = 10 * 60 * 1000
const SWEEP_INTERVAL_MS = 60 * 60 * 1000
const MAX_KEEP_MS = 365 * 24 * 60 * 60 * 1000
const DEFAULT_TTL_SEC = 30 * 24 * 60 * 60 // 30 days
const MAX_TTL_SEC = 365 * 24 * 60 * 60 // 365 days
const STAMP_MEMO_MS = 1000
const KV_CMD_TIMEOUT_MS = 5000

const dirs = {
  builds: () => path.join(/*turbopackIgnore: true*/ CACHE_DIR, '_builds'),
  tags: () => path.join(/*turbopackIgnore: true*/ CACHE_DIR, '_tags'),
  data: (buildId) => path.join(/*turbopackIgnore: true*/ CACHE_DIR, 'data', buildId),
  fetch: () => path.join(/*turbopackIgnore: true*/ CACHE_DIR, 'fetch'),
  useCache: () => path.join(/*turbopackIgnore: true*/ dirs.data(CacheHandler.buildId), 'use-cache'),
}

function md5(str) {
  return createHash('md5').update(str).digest('hex')
}

function sha256(str) {
  return createHash('sha256').update(str).digest('hex')
}

// -----------------------------------------------------------------------------
// Zero-dependency binary-safe RESP2 client for Kvrocks / Redis (node:net)
// -----------------------------------------------------------------------------

function encodeResp(args) {
  const parts = [Buffer.from(`*${args.length}\r\n`)]
  for (const arg of args) {
    const buf = Buffer.isBuffer(arg) ? arg : Buffer.from(String(arg))
    parts.push(Buffer.from(`$${buf.length}\r\n`), buf, Buffer.from('\r\n'))
  }
  return Buffer.concat(parts)
}

function parseResp(buf, offset = 0) {
  if (offset >= buf.length) return null
  const prefix = buf[offset]
  const crlf = buf.indexOf('\r\n', offset + 1)
  if (crlf === -1) return null

  if (prefix === 43 /* + */) {
    return { value: buf.subarray(offset + 1, crlf).toString('utf8'), next: crlf + 2 }
  }
  if (prefix === 45 /* - */) {
    return { error: new Error(buf.subarray(offset + 1, crlf).toString('utf8')), next: crlf + 2 }
  }
  if (prefix === 58 /* : */) {
    return { value: Number(buf.subarray(offset + 1, crlf).toString('utf8')), next: crlf + 2 }
  }
  if (prefix === 36 /* $ */) {
    const len = parseInt(buf.subarray(offset + 1, crlf).toString('utf8'), 10)
    if (len < 0) return { value: null, next: crlf + 2 }
    const end = crlf + 2 + len
    if (end + 2 > buf.length) return null
    return { value: Buffer.from(buf.subarray(crlf + 2, end)), next: end + 2 }
  }
  if (prefix === 42 /* * */) {
    const count = parseInt(buf.subarray(offset + 1, crlf).toString('utf8'), 10)
    if (count < 0) return { value: null, next: crlf + 2 }
    const arr = []
    let pos = crlf + 2
    for (let i = 0; i < count; i++) {
      const item = parseResp(buf, pos)
      if (!item) return null
      if (item.error) return { error: item.error, next: item.next }
      arr.push(item.value)
      pos = item.next
    }
    return { value: arr, next: pos }
  }
  return { error: new Error(`Invalid RESP byte: ${prefix}`), next: buf.length }
}

class KvClient {
  #host
  #port
  #password
  #socket = null
  #buf = Buffer.alloc(0)
  #queue = []

  constructor(rawUrl) {
    const u = new URL(rawUrl)
    this.#host = u.hostname
    this.#port = Number(u.port) || 6379
    this.#password = decodeURIComponent(u.password || '')
  }

  #failAll(err) {
    const pending = this.#queue.splice(0)
    for (const item of pending) {
      clearTimeout(item.timer)
      item.reject(err)
    }
  }

  #drop(err) {
    if (this.#socket) {
      this.#socket.removeAllListeners()
      this.#socket.destroy()
      this.#socket = null
    }
    this.#buf = Buffer.alloc(0)
    this.#failAll(err || new Error('KV connection closed'))
  }

  #ensureSocket() {
    if (this.#socket && !this.#socket.destroyed) return this.#socket
    const sock = net.createConnection({ host: this.#host, port: this.#port })
    sock.setNoDelay(true)
    sock.setKeepAlive(true, 30_000)
    sock.unref()
    this.#socket = sock
    this.#buf = Buffer.alloc(0)

    sock.on('data', (chunk) => {
      this.#buf = this.#buf.length ? Buffer.concat([this.#buf, chunk]) : chunk
      let offset = 0
      while (offset < this.#buf.length) {
        const parsed = parseResp(this.#buf, offset)
        if (!parsed) break
        offset = parsed.next
        const item = this.#queue.shift()
        if (!item) continue
        clearTimeout(item.timer)
        if (parsed.error) item.reject(parsed.error)
        else item.resolve(parsed.value)
      }
      this.#buf = offset > 0 ? this.#buf.subarray(offset) : this.#buf
    })
    sock.on('error', (err) => this.#drop(err))
    sock.on('close', () => this.#drop(new Error('KV connection closed')))

    if (this.#password) {
      this.#enqueue(['AUTH', this.#password]).catch(() => {})
    }
    return sock
  }

  #enqueue(args) {
    return new Promise((resolve, reject) => {
      const sock = this.#ensureSocket()
      const entry = {
        resolve,
        reject,
        timer: setTimeout(() => {
          const idx = this.#queue.indexOf(entry)
          if (idx >= 0) this.#queue.splice(idx, 1)
          this.#drop(new Error('KV command timeout'))
        }, KV_CMD_TIMEOUT_MS),
      }
      entry.timer.unref()
      this.#queue.push(entry)
      sock.write(encodeResp(args))
    })
  }

  cmd(...args) {
    return this.#enqueue(args)
  }

  close() {
    this.#drop(new Error('KV client closed'))
  }
}

const kv = KV_URL ? new KvClient(KV_URL) : null

// JSON.stringify calls Buffer#toJSON before the replacer: `this[key]` holds the Buffer itself.
function replacer(key, value) {
  const raw = this[key]
  if (raw instanceof Uint8Array) return { __b: Buffer.from(raw.buffer, raw.byteOffset, raw.byteLength).toString('base64') }
  if (value instanceof Map) return { __m: Array.from(value.entries()) }
  return value
}

function reviver(_key, value) {
  if (value && typeof value === 'object') {
    if ('__b' in value) return Buffer.from(value.__b, 'base64')
    if ('__m' in value) return new Map(value.__m)
  }
  return value
}

async function atomicWrite(filePath, data) {
  await fs.mkdir(/*turbopackIgnore: true*/ path.dirname(filePath), { recursive: true })
  const tmp = `${filePath}.${randomUUID()}.tmp`
  await fs.writeFile(/*turbopackIgnore: true*/ tmp, data)
  await fs.rename(/*turbopackIgnore: true*/ tmp, filePath)
}

async function safeReadFile(filePath, encoding) {
  try {
    return await fs.readFile(/*turbopackIgnore: true*/ filePath, encoding)
  } catch (err) {
    if (err.code === 'ENOENT') return null
    throw err
  }
}

// A tag stamp is the text `<expired> <stale>`, both in milliseconds. An entry older than `stale` is regenerated. An entry
// older than `expired` is not served from the moment `expired` on, which lies ahead for revalidateTag(tag, profile).
const stamps = new Map()

function parseStamp(content) {
  const [expired, stale] = (content ?? '').split(' ').map((part) => parseInt(part, 10) || 0)
  return { expired, stale: stale ?? 0 }
}

async function notifyEdgePurge(tags, stamp) {
  const url = process.env.DEPLOYYY_EDGE_PURGE_URL
  const token = process.env.DEPLOYYY_EDGE_PURGE_TOKEN
  if (!url || !token || !tags.length) return
  try {
    const res = await fetch(url, {
      method: 'POST',
      headers: {
        Authorization: `Bearer ${token}`,
        'Content-Type': 'application/json',
      },
      body: JSON.stringify({ tags, expired: stamp.expired, stale: stamp.stale }),
      signal: AbortSignal.timeout(5000),
    })
    if (!res.ok) {
      console.error(`[cache-handler] edge purge returned HTTP ${res.status}`)
    }
  } catch (err) {
    console.error('[cache-handler] edge purge error:', err?.message || err)
  }
}

async function stampTags(tags, durations) {
  const now = Date.now()
  const stamp = durations
    ? { expired: durations.expire === undefined ? 0 : now + durations.expire * 1000, stale: now }
    : { expired: now, stale: 0 }
  const val = `${stamp.expired} ${stamp.stale}`
  const writes = []
  if (kv) {
    for (const tag of tags) {
      writes.push(
        kv
          .cmd('SET', `tag:${md5(tag)}`, val, 'EX', String(DEFAULT_TTL_SEC))
          .then(() => stamps.set(tag, { readAt: Date.now(), stamp }))
          .catch((err) => console.error('[cache-handler] kv tag set error:', err.message)),
      )
    }
  } else if (CACHE_DIR) {
    for (const tag of tags) {
      writes.push(
        atomicWrite(path.join(/*turbopackIgnore: true*/ dirs.tags(), md5(tag)), val).then(() =>
          stamps.set(tag, { readAt: Date.now(), stamp }),
        ),
      )
    }
  }
  await Promise.all([...writes, notifyEdgePurge(tags, stamp)])
}

function readStampFile(tag) {
  const known = stamps.get(tag)
  if (known && Date.now() - known.readAt < STAMP_MEMO_MS) return Promise.resolve(known.stamp)
  if (stamps.size > 10000) stamps.clear()
  const stamp = safeReadFile(path.join(/*turbopackIgnore: true*/ dirs.tags(), md5(tag)), 'utf8').then(parseStamp)
  stamps.set(tag, { readAt: Date.now(), stamp })
  stamp.catch(() => stamps.delete(tag))
  return stamp
}

async function readStampsKV(tags) {
  const now = Date.now()
  const result = new Array(tags.length)
  const missingIdx = []
  const missingKeys = []
  for (let i = 0; i < tags.length; i++) {
    const known = stamps.get(tags[i])
    if (known && now - known.readAt < STAMP_MEMO_MS) {
      result[i] = await known.stamp
    } else {
      missingIdx.push(i)
      missingKeys.push(`tag:${md5(tags[i])}`)
    }
  }
  if (missingKeys.length > 0) {
    if (stamps.size > 10000) stamps.clear()
    const raw = await kv.cmd('MGET', ...missingKeys)
    const readAt = Date.now()
    for (let j = 0; j < missingIdx.length; j++) {
      const idx = missingIdx[j]
      const buf = Array.isArray(raw) ? raw[j] : null
      const parsed = parseStamp(buf ? buf.toString('utf8') : '')
      stamps.set(tags[idx], { readAt, stamp: parsed })
      result[idx] = parsed
    }
  }
  return result
}

/** What the stamps of the tags say about an entry of the moment timestamp: 'expired', 'stale' or 'fresh'. */
async function tagState(tags, timestamp) {
  if (!tags.length) return 'fresh'
  if (!kv && !CACHE_DIR) return 'fresh'
  const found = kv ? await readStampsKV(tags) : await Promise.all(tags.map(readStampFile))
  const now = Date.now()
  const ts = Math.floor(timestamp)
  if (found.some(({ expired }) => expired >= ts && expired <= now)) return 'expired'
  return found.some(({ stale }) => stale >= ts) ? 'stale' : 'fresh'
}

let initialized = false
let evictionTimer = null

export default class CacheHandler {
  static buildId = 'default'
  static revalidatedTags = []

  constructor(ctx) {
    if (ctx?.revalidatedTags) {
      CacheHandler.revalidatedTags = ctx.revalidatedTags
    }

    if (!initialized) {
      initialized = true

      try {
        const distDir = ctx?.serverDistDir || path.join(/*turbopackIgnore: true*/ process.cwd(), '.next', 'server')
        CacheHandler.buildId = readFileSync(/*turbopackIgnore: true*/ path.join(/*turbopackIgnore: true*/ distDir, '..', 'BUILD_ID'), 'utf8').trim()
      } catch {}

      if (!kv && CACHE_DIR) {
        atomicWrite(path.join(/*turbopackIgnore: true*/ dirs.builds(), CacheHandler.buildId), Date.now().toString()).catch(
          () => {},
        )

        if (!evictionTimer) {
          evictionTimer = setInterval(() => this.#evictOldBuilds().catch(() => {}), EVICTION_INTERVAL_MS)
          evictionTimer.unref()
        }
      }
    }
  }

  async #evictOldBuilds() {
    let entries
    try {
      entries = await fs.readdir(/*turbopackIgnore: true*/ dirs.builds())
    } catch {
      return
    }

    const currentMarker = await safeReadFile(path.join(/*turbopackIgnore: true*/ dirs.builds(), CacheHandler.buildId), 'utf8')
    if (!currentMarker) return
    const currentTs = parseInt(currentMarker, 10)

    for (const buildId of entries) {
      if (buildId === CacheHandler.buildId) continue
      try {
        const content = await fs.readFile(/*turbopackIgnore: true*/ path.join(/*turbopackIgnore: true*/ dirs.builds(), buildId), 'utf8')
        const ts = parseInt(content, 10)
        if (ts > currentTs) continue
        if (Date.now() - ts < BUILD_GRACE_MS) continue
        await fs.rm(/*turbopackIgnore: true*/ path.join(/*turbopackIgnore: true*/ CACHE_DIR, 'data', buildId), { recursive: true, force: true })
        await fs.rm(/*turbopackIgnore: true*/ path.join(/*turbopackIgnore: true*/ dirs.builds(), buildId), { force: true })
        await fs.rm(/*turbopackIgnore: true*/ path.join(/*turbopackIgnore: true*/ CACHE_DIR, '_seeded', buildId), { force: true })
      } catch {}
    }
    await this.#sweepUseCache()
  }

  // The mtime of a `use cache` entry is the moment it expires. One replica sweeps per interval.
  async #sweepUseCache() {
    const marker = path.join(/*turbopackIgnore: true*/ dirs.data(CacheHandler.buildId), '_swept')
    const last = parseInt((await safeReadFile(marker, 'utf8')) ?? '0', 10)
    if (Date.now() - last < SWEEP_INTERVAL_MS) return
    await atomicWrite(marker, Date.now().toString())
    for await (const { name } of await fs.opendir(/*turbopackIgnore: true*/ dirs.useCache())) {
      const file = path.join(/*turbopackIgnore: true*/ dirs.useCache(), name)
      try {
        const { mtimeMs } = await fs.stat(/*turbopackIgnore: true*/ file)
        if (mtimeMs < Date.now() - (name.endsWith('.tmp') ? BUILD_GRACE_MS : 0)) await fs.rm(/*turbopackIgnore: true*/ file, { force: true })
      } catch {}
    }
  }

  // ---------------------------------------------------------------------------
  // CacheHandler interface
  // ---------------------------------------------------------------------------

  async get(key, ctx) {
    try {
      if (ctx?.kind === 'IMAGE') return null // Bunny owns image caching at the edge
      if (ctx?.kind === 'FETCH') return await this.#getFetch(key, ctx)
      return await this.#getPage(key)
    } catch (err) {
      if (err.code !== 'ENOENT') console.error('[cache-handler] get error:', err.message)
      return null
    }
  }

  async set(key, data, ctx) {
    if (!data) return
    try {
      if (data.kind === 'IMAGE') return // Bunny owns image caching at the edge
      if (data.kind === 'FETCH') return await this.#setFetch(key, data, ctx)
      return await this.#setPage(key, data)
    } catch (err) {
      console.error('[cache-handler] set error:', err.message)
    }
  }

  async revalidateTag(tags, durations) {
    await stampTags(typeof tags === 'string' ? [tags] : tags, durations)
  }

  resetRequestCache() {}

  // ---------------------------------------------------------------------------
  // Fetch cache (plain JSON, shared across builds and replicas)
  // ---------------------------------------------------------------------------

  async #getFetch(key, ctx) {
    if (kv) {
      const raw = await kv.cmd('GET', `fetch:${md5(key)}`)
      if (!raw) return null
      const parsed = JSON.parse(raw.toString('utf8'), reviver)
      const data = parsed.data
      const ts = parsed.ts
      const combinedTags = [...(data.tags || []), ...(ctx?.tags || []), ...(ctx?.softTags || [])]
      if (combinedTags.some((t) => CacheHandler.revalidatedTags.includes(t))) return null
      if ((await tagState(combinedTags, ts)) !== 'fresh') return null
      return { lastModified: ts, value: data }
    }
    if (!CACHE_DIR) return null
    const filePath = path.join(/*turbopackIgnore: true*/ dirs.fetch(), `${md5(key)}.json`)
    const data = JSON.parse(await fs.readFile(/*turbopackIgnore: true*/ filePath, 'utf8'), reviver)
    const { mtimeMs } = await fs.stat(/*turbopackIgnore: true*/ filePath)

    const combinedTags = [...(data.tags || []), ...(ctx?.tags || []), ...(ctx?.softTags || [])]
    if (combinedTags.some((t) => CacheHandler.revalidatedTags.includes(t))) return null
    if ((await tagState(combinedTags, mtimeMs)) !== 'fresh') return null

    return { lastModified: mtimeMs, value: data }
  }

  async #setFetch(key, data, ctx) {
    const toStore = { ...data, tags: ctx?.tags || data.tags || [] }
    if (kv) {
      const ttl =
        typeof ctx?.revalidate === 'number' && ctx.revalidate > 0
          ? Math.min(Math.ceil(ctx.revalidate), MAX_TTL_SEC)
          : DEFAULT_TTL_SEC
      const payload = JSON.stringify({ ts: Date.now(), data: toStore }, replacer)
      await kv.cmd('SET', `fetch:${md5(key)}`, payload, 'EX', String(ttl))
      return
    }
    if (!CACHE_DIR) return
    await atomicWrite(path.join(/*turbopackIgnore: true*/ dirs.fetch(), `${md5(key)}.json`), JSON.stringify(toStore, replacer))
  }

  // ---------------------------------------------------------------------------
  // Page / route cache (disabled when Bunny Edge Storage Cache is active)
  // ---------------------------------------------------------------------------

  async #getPage(key) {
    if (edgeCacheActive() || kv || !CACHE_DIR) return null
    const filePath = path.join(/*turbopackIgnore: true*/ dirs.data(CacheHandler.buildId), `${md5(key)}.json`)
    const data = JSON.parse(await fs.readFile(/*turbopackIgnore: true*/ filePath, 'utf8'), reviver)
    const { mtimeMs } = await fs.stat(/*turbopackIgnore: true*/ filePath)

    const tagsHeader = data.headers?.['x-next-cache-tags']
    if (typeof tagsHeader === 'string') {
      const cacheTags = tagsHeader.split(',').filter(Boolean)
      if (cacheTags.some((t) => CacheHandler.revalidatedTags.includes(t))) return null
      if ((await tagState(cacheTags, mtimeMs)) !== 'fresh') return null
    }

    return { lastModified: mtimeMs, value: data }
  }

  async #setPage(key, data) {
    if (edgeCacheActive() || kv || !CACHE_DIR) return
    await atomicWrite(
      path.join(/*turbopackIgnore: true*/ dirs.data(CacheHandler.buildId), `${md5(key)}.json`),
      JSON.stringify(data, replacer),
    )
  }
}

// The sets of this process that still run: a get of the same key waits for the entry.
const pendingSets = new Map()

// The arguments of a cached function are part of the key, so the key can hold text of a visitor: sha256.
const useCacheFile = (key) => path.join(/*turbopackIgnore: true*/ dirs.useCache(), sha256(key))
const useCacheKVKey = (key) => `uc:${CacheHandler.buildId}:${sha256(key)}`

/** The `"use cache"` handler. Stores one line of JSON with entry metadata, then raw value bytes. */
export const useCache = {
  async get(key, softTags) {
    if (!kv && !CACHE_DIR) return undefined
    try {
      await pendingSets.get(key)
      const file = kv ? await kv.cmd('GET', useCacheKVKey(key)) : await safeReadFile(useCacheFile(key))
      if (!file) return undefined
      const end = file.indexOf(10)
      if (end < 0) return undefined
      const entry = JSON.parse(file.subarray(0, end).toString('utf8'))
      if (Date.now() > entry.timestamp + entry.expire * 1000) return undefined
      const state = await tagState([...entry.tags, ...softTags], entry.timestamp)
      if (state === 'expired') return undefined
      return {
        ...entry,
        // Next.js serves the entry and regenerates it in the background.
        revalidate: state === 'stale' ? -1 : entry.revalidate,
        value: new ReadableStream({
          start(controller) {
            if (file.length > end + 1) controller.enqueue(new Uint8Array(file.subarray(end + 1)))
            controller.close()
          },
        }),
      }
    } catch (err) {
      console.error('[cache-handler] use cache get error:', err.message)
      return undefined
    }
  },

  async set(key, pendingEntry) {
    if (!kv && !CACHE_DIR) {
      pendingEntry.catch(() => {})
      return
    }
    let resolve
    const promise = new Promise((done) => (resolve = done))
    pendingSets.set(key, promise)
    try {
      const { value, ...entry } = await pendingEntry
      // Next.js regenerates an entry with expire 0 at each read.
      if (entry.expire === 0) return
      const chunks = [Buffer.from(`${JSON.stringify(entry)}\n`)]
      for await (const chunk of value) chunks.push(chunk)
      const payload = Buffer.concat(chunks)
      if (kv) {
        const ttl = Math.min(Math.max(1, Math.ceil(entry.expire || DEFAULT_TTL_SEC)), MAX_TTL_SEC)
        await kv.cmd('SET', useCacheKVKey(key), payload, 'EX', String(ttl))
      } else {
        const file = useCacheFile(key)
        await atomicWrite(file, payload)
        const keepUntil = new Date(Math.min(entry.timestamp + entry.expire * 1000, Date.now() + MAX_KEEP_MS))
        await fs.utimes(/*turbopackIgnore: true*/ file, keepUntil, keepUntil)
      }
    } catch (err) {
      console.error('[cache-handler] use cache set error:', err.message)
    } finally {
      if (pendingSets.get(key) === promise) pendingSets.delete(key)
      resolve()
    }
  },

  // get reads the stamps of the tags and of the soft tags.
  async refreshTags() {},
  async getExpiration() {
    return Infinity
  },
  updateTags: stampTags,
}

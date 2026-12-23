/**
 * Platform ISR cache handler for GraphCommerce projects.
 *
 * This file is owned by the platform (ho-nl/deployyy). The nextjs recipe
 * (recipes/nextjs) copies it into the build as `deployyy-cache-store.mjs`.
 * `inject-next-config.mjs` writes the `cacheHandler` of the project, which
 * imports this file in the Node.js runtime, and sets `cacheMaxMemorySize: 0`. Projects
 * carry NO cache code and NO cache config of their own.
 *
 * Runtime configuration:
 *   CACHE_DIR                — shared cache directory (if mounted). When unset,
 *                              nothing is written to pod-local disk (no private
 *                              `.next/cache/shared` fallback).
 *   DEPLOYYY_EDGE_PURGE_URL  — operator edge-cache purge endpoint. When set,
 *                              Bunny Edge + StorageZone owns full-page/route
 *                              and image caching, so page get/set are no-ops
 *                              and tag revalidations purge the edge cache.
 *
 * Deliberately minimal — each removal is covered elsewhere in the platform:
 *   - no compression: the volume sits on btrfs with transparent zstd
 *     (measured 200MB -> 10.3MB), gzip here would only cost CPU;
 *   - no image caching: Bunny caches /_next/image variants at the edge and
 *     perma-cache persists them, the origin only optimizes on an edge miss;
 *   - no queue/coordination: with actimeo=1 a write is visible on every
 *     replica within ~1s, and Next's stale-while-revalidate semantics
 *     tolerate the last bit of overlap.
 *
 * Every fs call carries a turbopackIgnore comment: the paths are runtime
 * values, and without the comment Turbopack (Next 16) traces the whole
 * project into the standalone output.
 *
 * Page entries are namespaced by build id; a marker per build lets the sweep
 * remove entries of superseded builds one hour after a newer build appeared
 * (old and new pods overlap during a rolling deploy). Fetch entries and tag
 * stamps are shared across builds on purpose.
 *
 * `useCache` is the handler of `"use cache"` and `"use cache: remote"` (Next 16
 * `cacheHandlers`), on the same volume with the same tag stamps.
 */
import fs from 'node:fs/promises'
import { readFileSync } from 'node:fs'
import path from 'node:path'
import { createHash, randomUUID } from 'node:crypto'

const CACHE_DIR = process.env.CACHE_DIR || ''
const edgeCacheActive = () => Boolean(process.env.DEPLOYYY_EDGE_PURGE_URL)
const BUILD_GRACE_MS = 60 * 60 * 1000
const EVICTION_INTERVAL_MS = 10 * 60 * 1000
const SWEEP_INTERVAL_MS = 60 * 60 * 1000
const MAX_KEEP_MS = 365 * 24 * 60 * 60 * 1000
// The attribute cache of the volume (actimeo=1) already delays a stamp of another replica by this time.
const STAMP_MEMO_MS = 1000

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
  const writes = CACHE_DIR
    ? tags.map(async (tag) => {
        await atomicWrite(path.join(/*turbopackIgnore: true*/ dirs.tags(), md5(tag)), `${stamp.expired} ${stamp.stale}`)
        stamps.set(tag, { readAt: Date.now(), stamp })
      })
    : []
  await Promise.all([...writes, notifyEdgePurge(tags, stamp)])
}

function readStamp(tag) {
  if (!CACHE_DIR) return Promise.resolve({ expired: 0, stale: 0 })
  const known = stamps.get(tag)
  if (known && Date.now() - known.readAt < STAMP_MEMO_MS) return known.stamp
  if (stamps.size > 10000) stamps.clear()
  const stamp = safeReadFile(path.join(/*turbopackIgnore: true*/ dirs.tags(), md5(tag)), 'utf8').then((content) => {
    const [expired, stale] = (content ?? '').split(' ').map((part) => parseInt(part, 10) || 0)
    return { expired, stale: stale ?? 0 }
  })
  stamps.set(tag, { readAt: Date.now(), stamp })
  stamp.catch(() => stamps.delete(tag))
  return stamp
}

/** What the stamps of the tags say about an entry of the moment timestamp: 'expired', 'stale' or 'fresh'. */
async function tagState(tags, timestamp) {
  const found = await Promise.all(tags.map(readStamp))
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

      if (CACHE_DIR) {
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
        // The seed Job's once-per-build marker goes with the build.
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
        // A temporary file has the moment of its write.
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
  // Fetch cache (plain JSON, shared across builds)
  // ---------------------------------------------------------------------------

  async #getFetch(key, ctx) {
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
    if (!CACHE_DIR) return
    const toStore = { ...data, tags: ctx?.tags || data.tags || [] }
    await atomicWrite(path.join(/*turbopackIgnore: true*/ dirs.fetch(), `${md5(key)}.json`), JSON.stringify(toStore, replacer))
  }

  // ---------------------------------------------------------------------------
  // Page / route cache (plain JSON, namespaced by build id)
  // ---------------------------------------------------------------------------

  async #getPage(key) {
    if (edgeCacheActive() || !CACHE_DIR) return null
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
    if (edgeCacheActive() || !CACHE_DIR) return
    await atomicWrite(
      path.join(/*turbopackIgnore: true*/ dirs.data(CacheHandler.buildId), `${md5(key)}.json`),
      JSON.stringify(data, replacer),
    )
  }
}

// The sets of this process that still run: a get of the same key waits for the entry.
const pendingSets = new Map()

// The arguments of a cached function are part of the key, so the key can hold text of a visitor: sha256.
const useCacheFile = (key) => path.join(/*turbopackIgnore: true*/ dirs.useCache(), createHash('sha256').update(key).digest('hex'))

/** The `"use cache"` handler. A file holds one line of JSON with the facts of the entry, then the bytes of its value. */
export const useCache = {
  async get(key, softTags) {
    if (!CACHE_DIR) return undefined
    try {
      await pendingSets.get(key)
      const file = await safeReadFile(useCacheFile(key))
      if (!file) return undefined
      const end = file.indexOf(10)
      const entry = JSON.parse(file.toString('utf8', 0, end))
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
    if (!CACHE_DIR) {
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
      const file = useCacheFile(key)
      await atomicWrite(file, Buffer.concat(chunks))
      const keepUntil = new Date(Math.min(entry.timestamp + entry.expire * 1000, Date.now() + MAX_KEEP_MS))
      await fs.utimes(/*turbopackIgnore: true*/ file, keepUntil, keepUntil)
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

/**
 * Platform post-build script for Next.js and GraphCommerce projects, paired
 * with `cache-handler.mjs` (same directory). Converts every
 * route `next build` prerendered into the cache handler's on-disk format and
 * packs them into cache-seed.tar.gz. The build ships the tarball as a
 * separate `<tag>-cache-seed` image; the operator's per-build seed Job
 * (deployyy-operator internal/platform/graphcommerce/seedjob.go) extracts it
 * onto the shared cache volume, so a release starts warm.
 *
 * Runs in the Docker builder stage after `next build`, in the project root.
 *
 * The entry format MUST match cache-handler.mjs:
 *   data/<BUILD_ID>/<md5(key)>.json   plain JSON, no gzip (the volume is
 *                                     btrfs with transparent zstd)
 *   _builds/<BUILD_ID>                build marker; the seed Job reads the
 *                                     build id from this tar entry
 * Buffers are stored as {"__b": base64} and Maps as {"__m": entries}, the
 * handler's own replacer format.
 *
 * The route list comes from .next/prerender-manifest.json, the build's own
 * record of what it prerendered (both concrete `routes` and `dynamicRoutes`
 * fallback shells). Next.js 16.5 scopes response cache keys under
 * `/route-cache/<kind>/<sha256>/$<route>` and records the exact key in
 * `routeCache.key` of each `.meta` file; older versions key by route path.
 * The value shape follows the Next major the project builds with, because Next
 * renamed the cache kinds in 15:
 *   Next 13/14: { kind: 'PAGE', html, pageData }    pageData = JSON (pages
 *               router) or the RSC payload as a string (app router)
 *   Next 15+:   { kind: 'PAGES', html, pageData }   pages router
 *               { kind: 'APP_PAGE', html, rscData, segmentData, ... }
 * A seeded entry with the wrong kind would be worse than no seed, so an
 * unknown Next major seeds nothing and says so.
 *
 * Not seeded: route handlers (APP_ROUTE, cheap to render), fetch cache
 * entries (they fill on first use) and images (the Bunny perma-cache owns
 * /_next/image at the edge).
 */

import { readFileSync, writeFileSync, mkdirSync, statSync, existsSync, rmSync, readdirSync } from 'node:fs'
import { join, dirname, extname, relative, sep } from 'node:path'
import { createHash } from 'node:crypto'
import { createRequire } from 'node:module'
import { execFileSync } from 'node:child_process'

const ROOT = process.cwd()
const NEXT_DIR = join(ROOT, '.next')
const BUILD_ID = readFileSync(join(NEXT_DIR, 'BUILD_ID'), 'utf8').trim()
const OUTPUT_DIR = join(ROOT, 'cache-seed')
const TARBALL = join(ROOT, 'cache-seed.tar.gz')
const EDGE_DIR = join(ROOT, 'edge-seed')
const EDGE_TARBALL = join(ROOT, 'edge-seed.tar.gz')

const MIME_BY_EXT = {
  '.js': 'application/javascript; charset=utf-8',
  '.mjs': 'application/javascript; charset=utf-8',
  '.cjs': 'application/javascript; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.map': 'application/json; charset=utf-8',
  '.woff2': 'font/woff2',
  '.woff': 'font/woff',
  '.ttf': 'font/ttf',
  '.otf': 'font/otf',
  '.eot': 'application/vnd.ms-fontobject',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.jpg': 'image/jpeg',
  '.jpeg': 'image/jpeg',
  '.webp': 'image/webp',
  '.avif': 'image/avif',
  '.gif': 'image/gif',
  '.ico': 'image/x-icon',
  '.txt': 'text/plain; charset=utf-8',
  '.xml': 'application/xml; charset=utf-8',
  '.wasm': 'application/wasm',
}

function packEdgeEnvelope(status, headers, tags, bodyBuf) {
  const meta = JSON.stringify({ status, headers, tags, cachedAt: Date.now() }) + '\n'
  return Buffer.concat([Buffer.from(meta, 'utf8'), bodyBuf])
}

function writeEdgeFile(relPath, buf) {
  const full = join(EDGE_DIR, relPath)
  mkdirSync(dirname(full), { recursive: true })
  writeFileSync(full, buf)
}

function edgeCacheControl(revalidateSeconds) {
  const sMaxAge = typeof revalidateSeconds === 'number' && revalidateSeconds > 0 ? revalidateSeconds : 31536000
  return `public, s-maxage=${sMaxAge}, max-age=0, stale-while-revalidate=86400`
}

function edgeTags(route, rawNextTags) {
  const set = new Set(['deployyy-page', `path:${route}`])
  if (typeof rawNextTags === 'string') {
    for (const t of rawNextTags.split(',')) {
      const clean = t.trim()
      if (clean) set.add(clean)
    }
  }
  const list = Array.from(set)
  return { list, header: `,${list.join(',')},` }
}

function walkDir(dir, base = dir) {
  const out = []
  if (!existsSync(dir)) return out
  for (const entry of readdirSync(dir, { withFileTypes: true })) {
    const full = join(dir, entry.name)
    if (entry.isDirectory()) out.push(...walkDir(full, base))
    else out.push(relative(base, full))
  }
  return out
}

const nextVersion = createRequire(join(ROOT, 'package.json'))('next/package.json').version
const nextMajor = parseInt(nextVersion, 10)

function md5(str) {
  return createHash('md5').update(str).digest('hex')
}

function readJson(path) {
  return existsSync(path) ? JSON.parse(readFileSync(path, 'utf8')) : null
}

const b64 = (buf) => ({ __b: buf.toString('base64') })

/** One prerendered route -> { key, value }, or null when not seedable. */
function entryFor(route) {
  const file = route === '/' ? 'index' : route.slice(1)
  const defaultKey = route === '/' ? '/index' : route
  const appBase = join(NEXT_DIR, 'server', 'app', file)
  const pagesBase = join(NEXT_DIR, 'server', 'pages', file)

  if (existsSync(`${appBase}.html`)) {
    const html = readFileSync(`${appBase}.html`, 'utf8')
    const meta = readJson(`${appBase}.meta`) ?? {}
    const rscPath = `${appBase}.rsc`
    const hasRsc = existsSync(rscPath)
    if (nextMajor >= 15) {
      // Postponed PPR routes and fallback shells write .html + .meta (with
      // `postponed`) and .segments/, without a full .rsc payload.
      if (!hasRsc && meta.postponed == null) return null
      let segmentData
      if (Array.isArray(meta.segmentPaths)) {
        const entries = []
        for (const segmentPath of meta.segmentPaths) {
          const p = join(`${appBase}.segments`, `${segmentPath}.segment.rsc`)
          if (existsSync(p)) entries.push([segmentPath, b64(readFileSync(p))])
        }
        segmentData = { __m: entries }
      }
      return {
        key: meta.routeCache?.key ?? defaultKey,
        value: {
          kind: 'APP_PAGE',
          html,
          rscData: hasRsc ? b64(readFileSync(rscPath)) : undefined,
          postponed: meta.postponed,
          headers: meta.headers,
          status: meta.status,
          segmentData,
        },
      }
    }
    if (!hasRsc) return null
    return {
      key: defaultKey,
      value: {
        kind: 'PAGE',
        html,
        pageData: readFileSync(rscPath, 'utf8'),
        postponed: meta.postponed,
        headers: meta.headers,
        status: meta.status,
      },
    }
  }

  if (existsSync(`${pagesBase}.html`)) {
    const meta = readJson(`${pagesBase}.meta`) ?? {}
    const hasJson = existsSync(`${pagesBase}.json`)
    if (hasJson || (nextMajor >= 15 && meta.routeCache?.isFallback)) {
      return {
        key: meta.routeCache?.key ?? defaultKey,
        value: {
          kind: nextMajor >= 15 ? 'PAGES' : 'PAGE',
          html: readFileSync(`${pagesBase}.html`, 'utf8'),
          pageData: hasJson ? JSON.parse(readFileSync(`${pagesBase}.json`, 'utf8')) : {},
          headers: meta.headers ?? {},
          status: meta.status ?? 200,
        },
      }
    }
  }
  return null
}

rmSync(OUTPUT_DIR, { recursive: true, force: true })
rmSync(EDGE_DIR, { recursive: true, force: true })
const dataDir = join(OUTPUT_DIR, 'data', BUILD_ID)
const buildsDir = join(OUTPUT_DIR, '_builds')
mkdirSync(dataDir, { recursive: true })
mkdirSync(buildsDir, { recursive: true })
writeFileSync(join(buildsDir, BUILD_ID), Date.now().toString())
mkdirSync(EDGE_DIR, { recursive: true })
writeFileSync(join(EDGE_DIR, '_edge_build'), BUILD_ID)

let count = 0
let totalSize = 0
let edgeCount = 0

if (nextMajor < 13 || nextMajor > 16) {
  console.log(
    `::warning::The cache seed supports Next 13 to 16, not Next ${nextVersion}. The release starts with an empty page cache.`,
  )
} else {
  const manifest = readJson(join(NEXT_DIR, 'prerender-manifest.json')) ?? { routes: {} }
  const concreteRoutes = manifest.routes ?? {}
  const routes = new Set([
    ...Object.keys(concreteRoutes),
    ...Object.keys(manifest.dynamicRoutes ?? {}),
  ])
  for (const route of routes) {
    if (route === '/_not-found' || route === '/404' || route === '/500') continue
    const entry = entryFor(route)
    if (!entry) continue
    const json = JSON.stringify(entry.value)
    writeFileSync(join(dataDir, `${md5(entry.key)}.json`), json)
    count++
    totalSize += json.length
    console.log(`  ${entry.key} (${entry.value.kind}) -> ${md5(entry.key)}.json (${(json.length / 1024).toFixed(1)}KB)`)
  }

  // Pack concrete prerendered routes for Bunny Edge Storage Cache (HTML, RSC,
  // and Pages Router /_next/data JSON). Skip dynamicRoutes fallback shells and
  // postponed PPR shells — those need the Next.js server to complete.
  for (const [route, info] of Object.entries(concreteRoutes)) {
    if (route === '/_not-found' || route === '/404' || route === '/500') continue
    const norm = route === '/' ? 'index' : route.replace(/^\/+/, '').replace(/\/+$/, '')
    const cc = edgeCacheControl(info?.initialRevalidateSeconds)
    const appBase = join(NEXT_DIR, 'server', 'app', norm)
    const pagesBase = join(NEXT_DIR, 'server', 'pages', norm)

    if (existsSync(`${appBase}.html`)) {
      const meta = readJson(`${appBase}.meta`) ?? {}
      if (meta.postponed != null) continue
      const status = meta.status ?? 200
      if (status !== 200) continue
      const { list: tags, header: cdnTag } = edgeTags(route, meta.headers?.['x-next-cache-tags'])
      const baseHeaders = {
        'cache-control': cc,
        'cdn-tag': cdnTag,
        vary: 'RSC, Next-Router-State-Tree, Next-Router-Prefetch',
        'x-nextjs-prerender': '1',
      }
      writeEdgeFile(
        `${BUILD_ID}/pages/${norm}.__html`,
        packEdgeEnvelope(status, { 'content-type': 'text/html; charset=utf-8', ...baseHeaders }, tags, readFileSync(`${appBase}.html`)),
      )
      edgeCount++
      if (existsSync(`${appBase}.rsc`)) {
        writeEdgeFile(
          `${BUILD_ID}/pages/${norm}.__rsc`,
          packEdgeEnvelope(status, { 'content-type': 'text/x-component', ...baseHeaders }, tags, readFileSync(`${appBase}.rsc`)),
        )
        edgeCount++
      }
    } else if (existsSync(`${pagesBase}.html`)) {
      const meta = readJson(`${pagesBase}.meta`) ?? {}
      const status = meta.status ?? 200
      if (status !== 200) continue
      const { list: tags, header: cdnTag } = edgeTags(route, meta.headers?.['x-next-cache-tags'])
      const baseHeaders = {
        'cache-control': cc,
        'cdn-tag': cdnTag,
        'x-nextjs-prerender': '1',
      }
      writeEdgeFile(
        `${BUILD_ID}/pages/${norm}.__html`,
        packEdgeEnvelope(status, { 'content-type': 'text/html; charset=utf-8', ...baseHeaders }, tags, readFileSync(`${pagesBase}.html`)),
      )
      edgeCount++
      if (existsSync(`${pagesBase}.json`) && typeof info?.dataRoute === 'string' && info.dataRoute.startsWith('/_next/data/')) {
        const dataRel = info.dataRoute.slice('/_next/data/'.length)
        writeEdgeFile(
          `${BUILD_ID}/data/${dataRel}`,
          packEdgeEnvelope(status, { 'content-type': 'application/json; charset=utf-8', ...baseHeaders }, tags, readFileSync(`${pagesBase}.json`)),
        )
        edgeCount++
      }
    }
  }
}

// Pack immutable /_next/static/* assets (shared across builds under static/).
const staticDir = join(NEXT_DIR, 'static')
for (const rel of walkDir(staticDir)) {
  const posixRel = rel.split(sep).join('/')
  const ct = MIME_BY_EXT[extname(rel).toLowerCase()] || 'application/octet-stream'
  writeEdgeFile(
    `static/${posixRel}`,
    packEdgeEnvelope(200, { 'content-type': ct, 'cache-control': 'public, max-age=31536000, immutable' }, [], readFileSync(join(staticDir, rel))),
  )
  edgeCount++
}

console.log(`\nPacked ${count} routes (${(totalSize / 1024).toFixed(0)}KB) and ${edgeCount} edge objects for build ${BUILD_ID}, Next ${nextVersion}`)

// The tarball itself is gzip-compressed for transport only; the entries it
// holds are plain JSON, as the handler writes them.
execFileSync('tar', ['-czf', TARBALL, '-C', OUTPUT_DIR, '.'])
const tarSize = statSync(TARBALL).size
console.log(`Created cache-seed.tar.gz (${(tarSize / 1024).toFixed(0)}KB)`)

execFileSync('tar', ['-czf', EDGE_TARBALL, '-C', EDGE_DIR, '.'])
const edgeTarSize = statSync(EDGE_TARBALL).size
console.log(`Created edge-seed.tar.gz (${(edgeTarSize / 1024).toFixed(0)}KB)`)

// The seed ships as its own image, so it never slows an app pull. It still
// slows the seed Job and fills the per-env cache volume (20Gi). Warn well
// before that hurts.
const SEED_WARN_MB = parseInt(process.env.CACHE_SEED_WARN_MB || '512', 10)
if (tarSize > SEED_WARN_MB * 1024 * 1024) {
  console.log(
    `::warning::cache-seed.tar.gz is ${(tarSize / 1024 / 1024).toFixed(0)}MB` +
      `, over the ${SEED_WARN_MB}MB limit. Prerender fewer pages in getStaticPaths or ` +
      `generateStaticParams.`,
  )
}

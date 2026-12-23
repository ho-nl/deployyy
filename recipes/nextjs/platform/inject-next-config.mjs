/**
 * Platform build step for Next.js and GraphCommerce projects: wire the shared
 * ISR cache handler into the project's Next config AT BUILD TIME, so a
 * project carries no cache code and no cache config of its own.
 *
 * Runs in the Dockerfile builder stage, in the project root, before
 * `next build`. It renames the project's config file to
 * `next.config.project.<ext>` and writes a wrapper under the original config
 * name that imports it and adds these settings:
 *
 *   cacheHandler        -> <root>/deployyy-cache-handler.mjs, which this
 *                          step writes. Next.js bundles that file also into
 *                          the Edge Runtime, such as middleware.ts, so it
 *                          holds no Node.js API: in the Node.js runtime it
 *                          imports the cache store, <root>/deployyy-cache-store.mjs
 *                          (cache-handler.mjs, copied by the Dockerfile),
 *                          and in the Edge Runtime it caches nothing.
 *   cacheHandlers       -> <root>/deployyy-use-cache-handler.mjs for "use cache"
 *                          and "use cache: remote", on Next.js 16 and later,
 *                          built as the cacheHandler above. A handler of the
 *                          project under the same name stays.
 *   cacheMaxMemorySize  -> 0. Every replica must read the shared store: an
 *                          in-memory layer keeps a stale copy per pod after a
 *                          revalidation on another pod (docs/GC-CACHE.md in
 *                          the operator repo).
 *   output              -> 'standalone' when the project sets no output. The
 *                          runtime image runs `node server.js`.
 *   outputFileTracingRoot -> the root of the workspace, when the app is in a
 *                          folder of a workspace (DEPLOYYY_APP_DIR) and the
 *                          project sets none. The standalone output then
 *                          holds the packages of the workspace, and the
 *                          server is <DEPLOYYY_APP_DIR>/server.js.
 *   experimental.instrumentationHook -> true on Next.js 13 and 14, which
 *                          load the instrumentation file of
 *                          inject-instrumentation.mjs only with this flag.
 *   generateBuildId     -> the commit sha (DEPLOYYY_BUILD_ID), when the
 *                          project sets none. The cache seed and the runtime
 *                          image are two build targets; a fixed build id
 *                          guarantees the seed is keyed on the build id the
 *                          server reads, also when the builder stage runs
 *                          twice.
 *
 * Why a wrapper and not NEXT_CACHE_HANDLER_PATH: Next 14 has no such
 * variable, and no Next version has one for cacheMaxMemorySize.
 *
 * A project that sets its own `cacheHandler` keeps it (with its memory
 * setting and its `cacheHandlers`): the build prints a warning and does not
 * override them. A project
 * that sets `output: 'export'` has no server to run, so the build stops.
 *
 * The wrapper accepts every config shape Next accepts: an object, a promise,
 * or a function of (phase, { defaultConfig }).
 */
import fs from 'node:fs'
import path from 'node:path'

const root = process.cwd()
// The Dockerfile runs this step in DEPLOYYY_APP_DIR below the root of the workspace.
const appDir = path.normalize(process.env.DEPLOYYY_APP_DIR || '.')
const workspaceRoot = appDir === '.' ? null : path.resolve(root, ...appDir.split(path.sep).map(() => '..'))
const HANDLER = 'deployyy-cache-handler.mjs'
const USE_CACHE_HANDLER = 'deployyy-use-cache-handler.mjs'
const STORE = 'deployyy-cache-store.mjs'

if (!fs.existsSync(path.join(root, STORE))) {
  console.error(`FATAL: ${STORE} is missing in ${root}. Copy .platform/cache-handler.mjs to ${STORE} before running inject-next-config.mjs.`)
  process.exit(1)
}

// The Node.js runtime imports the store by its absolute path: the image runs in the directory of the build.
// The file tracer of Next.js evaluates a plain path, then adds each file of `.next` that the store can read to the
// standalone server. Next.js 14 and 15 remove some of these files before the copy, and the build stops.
const importStore = `import(/* webpackIgnore: true */ /* turbopackIgnore: true */ JSON.parse(${JSON.stringify(JSON.stringify(path.join(root, STORE)))}))`
fs.writeFileSync(
  path.join(root, HANDLER),
  `// GENERATED AT BUILD TIME by the deployyy platform build (inject-next-config.mjs).
let Store
export default class CacheHandler {
  #store
  constructor(ctx) {
    if (process.env.NEXT_RUNTIME === 'edge') return
    this.#store = (Store ??= ${importStore}.then((m) => m.default)).then((S) => new S(ctx))
  }
  async get(...args) {
    return this.#store ? (await this.#store).get(...args) : null
  }
  async set(...args) {
    if (this.#store) await (await this.#store).set(...args)
  }
  async revalidateTag(...args) {
    if (this.#store) await (await this.#store).revalidateTag(...args)
  }
  resetRequestCache() {}
}
`,
)
fs.writeFileSync(
  path.join(root, USE_CACHE_HANDLER),
  `// GENERATED AT BUILD TIME by the deployyy platform build (inject-next-config.mjs).
let store
const call = async (name, fallback, args) => {
  if (process.env.NEXT_RUNTIME === 'edge') return fallback
  store ??= ${importStore}.then((m) => m.useCache)
  return (await store)[name](...args)
}
export default {
  get: (...args) => call('get', undefined, args),
  set: (...args) => call('set', undefined, args),
  refreshTags: (...args) => call('refreshTags', undefined, args),
  getExpiration: (...args) => call('getExpiration', 0, args),
  updateTags: (...args) => call('updateTags', undefined, args),
}
`,
)

// Next's own lookup order (next/dist/shared/lib/constants CONFIG_FILES).
const candidates = ['next.config.js', 'next.config.mjs', 'next.config.ts', 'next.config.mts']
const found = candidates.filter((f) => fs.existsSync(path.join(root, f)))
if (found.length > 1) {
  console.log(`::warning::Found several Next config files: ${found.join(', ')}. Next.js loads ${found[0]} only. Delete the others.`)
}
const original = found[0]

const ext = original ? path.extname(original) : null
const isTs = ext === '.ts' || ext === '.mts'
const projectFile = original ? `next.config.project${ext}` : null
if (original) {
  fs.renameSync(path.join(root, original), path.join(root, projectFile))
  // Only Next's first match counts; the others are left as they were.
}

const wrapperName = isTs ? original : 'next.config.mjs'
if (!isTs) {
  for (const f of ['next.config.js', 'next.config.mjs']) {
    if (f !== wrapperName && fs.existsSync(path.join(root, f))) {
      console.error(`FATAL: ${f} and the generated ${wrapperName} both exist. Next.js would load ${f}. Delete ${f}.`)
      process.exit(1)
    }
  }
}

// TypeScript configs are loaded by Next itself (SWC, or Node's own type
// stripping on Next 16), so the wrapper is TS too. The import names the file
// with its extension, which native ESM needs; `@ts-nocheck` keeps the
// project's type check from rejecting that. JS configs get an ESM wrapper; an
// ESM import of a CommonJS config yields module.exports as the default export.
const importLine = projectFile
  ? `import * as project from './${projectFile}'`
  : `const project = { default: {} }`

const body = `${isTs ? '// @ts-nocheck\n' : ''}// GENERATED AT BUILD TIME by the deployyy platform build (inject-next-config.mjs).
// Your own config is in ${projectFile ?? '(none)'}; edit that file, not this one.
${importLine}
import path from 'node:path'
import { createRequire } from 'node:module'
import { fileURLToPath } from 'node:url'

const nextMajor = Number(createRequire(import.meta.url)('next/package.json').version.split('.')[0])
const handler = path.join(path.dirname(fileURLToPath(import.meta.url)), '${HANDLER}')
const useCacheHandler = path.join(path.dirname(handler), '${USE_CACHE_HANDLER}')
const workspaceRoot = ${JSON.stringify(workspaceRoot)}
const loaded${isTs ? ': any' : ''} = (project${isTs ? ' as any' : ''}).default ?? project

export default async function deployyyConfig(phase${isTs ? ': string' : ''}, ctx${isTs ? ': any' : ''}) {
  const base = typeof loaded === 'function' ? await loaded(phase, ctx) : await loaded
  const config = { ...(base ?? {}) }
  if (config.output === 'export') {
    throw new Error("deployyy: output: 'export' produces static files without a server. Remove output: 'export' from your next.config.")
  }
  if (!config.output) config.output = 'standalone'
  if (nextMajor < 15) config.experimental = { ...config.experimental, instrumentationHook: true }
  if (workspaceRoot && nextMajor < 15 && !config.experimental?.outputFileTracingRoot) {
    config.experimental = { ...config.experimental, outputFileTracingRoot: workspaceRoot }
  }
  if (workspaceRoot && nextMajor >= 15 && !config.outputFileTracingRoot) config.outputFileTracingRoot = workspaceRoot
  if (!config.generateBuildId && process.env.DEPLOYYY_BUILD_ID) {
    const buildId = process.env.DEPLOYYY_BUILD_ID
    config.generateBuildId = () => buildId
  }
  if (config.cacheHandler) {
    console.warn('deployyy: next.config sets its own cacheHandler. The shared page cache is not used.')
  } else {
    config.cacheHandler = handler
    config.cacheMaxMemorySize = 0
    config.experimental = { ...config.experimental, isrFlushToDisk: false }
    if (nextMajor >= 16) config.cacheHandlers = { default: useCacheHandler, remote: useCacheHandler, ...config.cacheHandlers }
  }
  return config
}
`

fs.writeFileSync(path.join(root, wrapperName), body)
console.log(
  `Next config: ${original ? `${original} renamed to ${projectFile}` : 'none in the project'}. ` +
    `${wrapperName} adds cacheHandler=${HANDLER}, cacheHandlers=${USE_CACHE_HANDLER} (Next.js 16), cacheMaxMemorySize=0 and output=standalone where unset` +
    `${workspaceRoot ? `, and outputFileTracingRoot=${workspaceRoot} where unset` : ''}.`,
)

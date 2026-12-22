import test from 'node:test'
import assert from 'node:assert/strict'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { execFileSync } from 'node:child_process'
import { fileURLToPath } from 'node:url'

const seedScript = fileURLToPath(new URL('./platform/seed-cache.mjs', import.meta.url))

function makeBuildDir() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'seed-cache-test-'))
  fs.mkdirSync(path.join(dir, 'node_modules/next'), { recursive: true })
  fs.writeFileSync(path.join(dir, 'package.json'), JSON.stringify({ name: 'demo', version: '1.0.0' }))
  fs.writeFileSync(path.join(dir, 'node_modules/next/package.json'), JSON.stringify({ name: 'next', version: '15.3.2' }))
  fs.mkdirSync(path.join(dir, '.next/server/app/products'), { recursive: true })
  fs.mkdirSync(path.join(dir, '.next/server/pages'), { recursive: true })
  fs.mkdirSync(path.join(dir, '.next/static/chunks'), { recursive: true })

  fs.writeFileSync(path.join(dir, '.next/BUILD_ID'), 'build-abc-123\n')
  fs.writeFileSync(
    path.join(dir, '.next/prerender-manifest.json'),
    JSON.stringify({
      version: 4,
      routes: {
        '/': { initialRevalidateSeconds: 3600, dataRoute: '/index.rsc' },
        '/products/shoe': { initialRevalidateSeconds: 600, dataRoute: '/products/shoe.rsc' },
        '/products/ppr': { initialRevalidateSeconds: 600, dataRoute: '/products/ppr.rsc' },
        '/legacy': { initialRevalidateSeconds: false, dataRoute: '/_next/data/build-abc-123/legacy.json' },
      },
      dynamicRoutes: {
        '/products/[slug]': { fallback: null },
      },
    }),
  )

  fs.writeFileSync(path.join(dir, '.next/server/app/index.html'), '<!doctype html><h1>Home</h1>')
  fs.writeFileSync(path.join(dir, '.next/server/app/index.rsc'), '0:["home"]')
  fs.writeFileSync(path.join(dir, '.next/server/app/index.meta'), JSON.stringify({ headers: { 'x-next-cache-tags': '_N_T_/layout' } }))

  fs.writeFileSync(path.join(dir, '.next/server/app/products/shoe.html'), '<!doctype html><h1>Shoe</h1>')
  fs.writeFileSync(path.join(dir, '.next/server/app/products/shoe.rsc'), '0:["shoe"]')
  fs.writeFileSync(
    path.join(dir, '.next/server/app/products/shoe.meta'),
    JSON.stringify({ headers: { 'x-next-cache-tags': 'product-shoe,catalog' } }),
  )

  // Postponed PPR shell must NOT be packed into edge-seed.tar.gz
  fs.writeFileSync(path.join(dir, '.next/server/app/products/ppr.html'), '<!doctype html><h1>Shell</h1>')
  fs.writeFileSync(path.join(dir, '.next/server/app/products/ppr.meta'), JSON.stringify({ postponed: '{"shell":true}' }))

  // Pages Router route
  fs.writeFileSync(path.join(dir, '.next/server/pages/legacy.html'), '<!doctype html><h1>Legacy</h1>')
  fs.writeFileSync(path.join(dir, '.next/server/pages/legacy.json'), JSON.stringify({ pageProps: { ok: true } }))

  // Static assets
  fs.writeFileSync(path.join(dir, '.next/static/chunks/app.js'), 'console.log(1);')
  fs.writeFileSync(path.join(dir, '.next/static/chunks/main.css'), 'body{color:#000}')

  return dir
}

function readEnvelope(filePath) {
  const buf = fs.readFileSync(filePath)
  const nl = buf.indexOf(10)
  assert.ok(nl > 0, `expected newline envelope header in ${filePath}`)
  return {
    meta: JSON.parse(buf.subarray(0, nl).toString('utf8')),
    body: buf.subarray(nl + 1).toString('utf8'),
  }
}

test('seed-cache packs both cache-seed.tar.gz and edge-seed.tar.gz envelopes', (t) => {
  const dir = makeBuildDir()
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }))

  execFileSync(process.execPath, [seedScript], { cwd: dir })

  assert.ok(fs.existsSync(path.join(dir, 'cache-seed.tar.gz')))
  assert.ok(fs.existsSync(path.join(dir, 'edge-seed.tar.gz')))

  const out = path.join(dir, 'extracted')
  fs.mkdirSync(out)
  execFileSync('tar', ['-xzf', path.join(dir, 'edge-seed.tar.gz'), '-C', out])

  assert.equal(fs.readFileSync(path.join(out, '_edge_build'), 'utf8'), 'build-abc-123')

  const homeHtml = readEnvelope(path.join(out, 'build-abc-123/pages/index.__html'))
  assert.equal(homeHtml.meta.status, 200)
  assert.equal(homeHtml.meta.headers['content-type'], 'text/html; charset=utf-8')
  assert.equal(homeHtml.meta.headers['cache-control'], 'public, s-maxage=3600, max-age=0, stale-while-revalidate=86400')
  assert.match(homeHtml.meta.headers['cdn-tag'], /^,.*deployyy-page.*path:\/.*,$/u)
  assert.equal(homeHtml.body, '<!doctype html><h1>Home</h1>')

  const shoeRsc = readEnvelope(path.join(out, 'build-abc-123/pages/products/shoe.__rsc'))
  assert.equal(shoeRsc.meta.headers['content-type'], 'text/x-component')
  assert.ok(shoeRsc.meta.tags.includes('product-shoe'))
  assert.ok(shoeRsc.meta.tags.includes('catalog'))
  assert.match(shoeRsc.meta.headers['cdn-tag'], /,product-shoe,/)
  assert.equal(shoeRsc.body, '0:["shoe"]')

  // Postponed PPR shell excluded
  assert.ok(!fs.existsSync(path.join(out, 'build-abc-123/pages/products/ppr.__html')))

  // Pages Router HTML + _next/data JSON
  const legacyHtml = readEnvelope(path.join(out, 'build-abc-123/pages/legacy.__html'))
  assert.equal(legacyHtml.meta.headers['cache-control'], 'public, s-maxage=31536000, max-age=0, stale-while-revalidate=86400')
  const legacyJson = readEnvelope(path.join(out, 'build-abc-123/data/build-abc-123/legacy.json'))
  assert.equal(legacyJson.meta.headers['content-type'], 'application/json; charset=utf-8')
  assert.equal(legacyJson.body, '{"pageProps":{"ok":true}}')

  // Static assets
  const js = readEnvelope(path.join(out, 'static/chunks/app.js'))
  assert.equal(js.meta.headers['content-type'], 'application/javascript; charset=utf-8')
  assert.equal(js.meta.headers['cache-control'], 'public, max-age=31536000, immutable')
  const css = readEnvelope(path.join(out, 'static/chunks/main.css'))
  assert.equal(css.meta.headers['content-type'], 'text/css; charset=utf-8')
})

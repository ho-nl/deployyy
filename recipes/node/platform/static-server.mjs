// Zero-dependency static file server for Node.js images built with DEPLOYYY_OUTPUT_DIRECTORY.
import fs from 'node:fs'
import http from 'node:http'
import path from 'node:path'

const dir = path.resolve(process.cwd(), process.env.DEPLOYYY_OUTPUT_DIRECTORY || 'dist')
const port = Number(process.env.PORT || 3000)
const host = process.env.HOSTNAME || '0.0.0.0'

const MIME = {
  '.css': 'text/css; charset=utf-8',
  '.gif': 'image/gif',
  '.html': 'text/html; charset=utf-8',
  '.ico': 'image/x-icon',
  '.jpeg': 'image/jpeg',
  '.jpg': 'image/jpeg',
  '.js': 'text/javascript; charset=utf-8',
  '.json': 'application/json; charset=utf-8',
  '.mjs': 'text/javascript; charset=utf-8',
  '.png': 'image/png',
  '.svg': 'image/svg+xml',
  '.txt': 'text/plain; charset=utf-8',
  '.wasm': 'application/wasm',
  '.webp': 'image/webp',
  '.woff': 'font/woff',
  '.woff2': 'font/woff2',
  '.xml': 'application/xml; charset=utf-8',
}

function resolveFile(urlPath) {
  let decoded
  try {
    decoded = decodeURIComponent(urlPath.split('?')[0])
  } catch {
    return null
  }
  const normalized = path.posix.normalize(decoded).replace(/^\/+/, '')
  const candidate = path.resolve(dir, normalized)
  if (candidate !== dir && !candidate.startsWith(dir + path.sep)) return null
  try {
    const stat = fs.statSync(candidate)
    if (stat.isFile()) return { file: candidate, size: stat.size, mtime: stat.mtimeMs }
    if (stat.isDirectory()) {
      const idx = path.join(candidate, 'index.html')
      const idxStat = fs.statSync(idx)
      if (idxStat.isFile()) return { file: idx, size: idxStat.size, mtime: idxStat.mtimeMs }
    }
  } catch {
    // Fall through to SPA / 404 lookup.
  }
  if (!path.extname(normalized)) {
    const htmlFile = candidate + '.html'
    try {
      const stat = fs.statSync(htmlFile)
      if (stat.isFile()) return { file: htmlFile, size: stat.size, mtime: stat.mtimeMs }
    } catch {
      // Ignore missing .html variant.
    }
    const spa = path.join(dir, 'index.html')
    try {
      const stat = fs.statSync(spa)
      if (stat.isFile()) return { file: spa, size: stat.size, mtime: stat.mtimeMs }
    } catch {
      // Ignore missing index.html.
    }
  }
  return null
}

const server = http.createServer((req, res) => {
  if (req.method !== 'GET' && req.method !== 'HEAD') {
    res.writeHead(405, { Allow: 'GET, HEAD' })
    res.end()
    return
  }
  const hit = resolveFile(req.url || '/')
  if (!hit) {
    const notFound = path.join(dir, '404.html')
    if (fs.existsSync(notFound)) {
      res.writeHead(404, { 'Content-Type': 'text/html; charset=utf-8' })
      if (req.method === 'HEAD') res.end()
      else fs.createReadStream(notFound).pipe(res)
      return
    }
    res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' })
    res.end('Not found')
    return
  }
  const type = MIME[path.extname(hit.file).toLowerCase()] || 'application/octet-stream'
  const etag = `W/"${hit.size}-${Math.trunc(hit.mtime)}"`
  if (req.headers['if-none-match'] === etag) {
    res.writeHead(304, { ETag: etag })
    res.end()
    return
  }
  res.writeHead(200, {
    'Content-Type': type,
    'Content-Length': hit.size,
    ETag: etag,
  })
  if (req.method === 'HEAD') res.end()
  else fs.createReadStream(hit.file).pipe(res)
})

for (const sig of ['SIGTERM', 'SIGINT']) {
  process.on(sig, () => {
    server.close(() => process.exit(0))
  })
}

server.listen(port, host, () => {
  console.log(`serving ${dir} on http://${host}:${port}`)
})

/**
 * Platform build step for Next.js and GraphCommerce projects: load the OpenTelemetry SDK of the
 * platform (otel.mjs, bundled into deployyy-otel.mjs) in the Next.js server, so a project carries
 * no tracing package and no tracing code of its own.
 *
 * Runs in the Dockerfile builder stage, in the project root, before `next build`. It writes the
 * instrumentation file of Next.js (`instrumentation.js`, in `src/` when the pages or the app
 * directory is in `src/`). Its `register()` imports deployyy-otel.mjs in the Node.js runtime while
 * OTEL_EXPORTER_OTLP_ENDPOINT is set. The import names an absolute path in the runtime image, and
 * Next.js does not bundle it.
 *
 * A project with its own instrumentation file keeps it: the file is renamed to
 * `instrumentation.project.<ext>`, the generated file under the original name exports each export
 * of it, and its `register()` runs after the SDK of the platform.
 *
 * A project that depends on @vercel/otel or an OpenTelemetry SDK configures OpenTelemetry itself
 * and gets no generated file.
 */
import fs from 'node:fs'
import path from 'node:path'

const root = process.cwd()
// The runtime stage of the Dockerfile copies the bundle to this path.
const BUNDLE = '/usr/local/lib/deployyy/deployyy-otel.mjs'

const pkg = JSON.parse(fs.readFileSync(path.join(root, 'package.json'), 'utf8'))
const dependencies = { ...pkg.dependencies, ...pkg.devDependencies }
const sdk = Object.keys(dependencies).find((name) => name === '@vercel/otel' || name.startsWith('@opentelemetry/sdk-'))
if (sdk) {
  console.log(`Traces: the project depends on ${sdk}. The build adds no instrumentation file.`)
  process.exit(0)
}

const exists = (...parts) => fs.existsSync(path.join(root, ...parts))
// Next.js reads the instrumentation file from src/ when the pages or the app directory is there.
const dir = !exists('pages') && !exists('app') && (exists('src', 'pages') || exists('src', 'app')) ? 'src' : '.'
// The default page extensions of Next.js.
const own = ['ts', 'tsx', 'js', 'jsx'].map((ext) => `instrumentation.${ext}`).find((f) => exists(dir, f))
const ext = own ? path.extname(own) : '.js'
const projectFile = own ? `instrumentation.project${ext}` : null
if (own) fs.renameSync(path.join(root, dir, own), path.join(root, dir, projectFile))

const projectModule = projectFile ? `./${path.basename(projectFile, ext)}` : null
const body = `/* eslint-disable */
${ext.startsWith('.ts') ? '// @ts-nocheck\n' : ''}// GENERATED AT BUILD TIME by the deployyy platform build (inject-instrumentation.mjs).
${projectModule ? `// Your own instrumentation is in ${projectFile}; edit that file, not this one.
import * as project from '${projectModule}'
export * from '${projectModule}'
` : ''}
export async function register() {
  if (process.env.NEXT_RUNTIME === 'nodejs' && process.env.OTEL_EXPORTER_OTLP_ENDPOINT) {
    await import(/* webpackIgnore: true */ /* turbopackIgnore: true */ '${BUNDLE}')
  }
${projectModule ? '  await project.register?.()\n' : ''}}
`

const generated = path.join(dir, `instrumentation${ext}`)
fs.writeFileSync(path.join(root, generated), body)
console.log(`Traces: ${generated} loads the OpenTelemetry SDK of the platform${own ? `, then ${path.join(dir, projectFile)}` : ''}.`)

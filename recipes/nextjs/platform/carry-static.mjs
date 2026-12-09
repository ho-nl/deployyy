/**
 * Platform build step for Next.js and GraphCommerce projects: copies the static
 * files of the previous builds of the branch into `.next/static` of this build.
 * A browser tab of an earlier build asks for its own hashed chunks after a
 * release. Without them the tab gets HTTP 404, and Next.js reloads the page.
 *
 *     node .platform/carry-static.mjs <previous .next> <this .next>
 *
 * Runs in the Dockerfile builder stage after `next build`. The hosted build
 * mounts `.next/static` and `.next/static-releases.json` of the image of the
 * previous build of the branch as the stage `deployyy-previous-static`.
 * `.next/static-releases.json` lists the files of each kept build, newest first.
 * The image keeps the files of RELEASES builds, this build included. A previous
 * directory without files carries nothing: the first build of a branch.
 */
import { copyFile, mkdir, readdir, readFile, stat, writeFile } from 'node:fs/promises'
import path from 'node:path'

const RELEASES = 5
const MANIFEST = 'static-releases.json'

async function filesUnder(root) {
  try {
    const entries = await readdir(root, { recursive: true, withFileTypes: true })
    return entries
      .filter((entry) => entry.isFile())
      .map((entry) => path.relative(root, path.join(entry.parentPath, entry.name)))
      .sort()
  } catch {
    return []
  }
}

async function readManifest(file) {
  try {
    const releases = JSON.parse(await readFile(file, 'utf8'))
    return Array.isArray(releases) ? releases : undefined
  } catch {
    return undefined
  }
}

const [previousNext, thisNext] = process.argv.slice(2)
if (!previousNext || !thisNext) {
  console.error('usage: carry-static.mjs <previous .next> <this .next>')
  process.exit(2)
}

const staticDir = path.join(thisNext, 'static')
const previousStatic = path.join(previousNext, 'static')
const own = await filesUnder(staticDir)
const previousFiles = await filesUnder(previousStatic)
// An image without a manifest counts its whole static directory as one build.
const earlier =
  (await readManifest(path.join(previousNext, MANIFEST))) ??
  (previousFiles.length ? [{ builtAt: '', files: previousFiles }] : [])
const releases = [{ builtAt: new Date().toISOString(), files: own }, ...earlier.slice(0, RELEASES - 1)]

const ownSet = new Set(own)
let carried = 0
for (const file of new Set(releases.slice(1).flatMap((release) => release.files))) {
  if (ownSet.has(file)) continue
  const from = path.join(previousStatic, file)
  if (!(await stat(from).then((s) => s.isFile(), () => false))) continue
  const to = path.join(staticDir, file)
  await mkdir(path.dirname(to), { recursive: true })
  await copyFile(from, to)
  carried += 1
}
await writeFile(path.join(thisNext, MANIFEST), JSON.stringify(releases))
console.log(`Static files: ${carried} files of ${releases.length - 1} earlier builds carried into .next/static.`)

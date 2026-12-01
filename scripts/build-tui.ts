// T17 standalone TUI builder. It compiles apps/tui/src/main.ts with the exact
// OpenTUI Solid Bun plugin for one explicit target and records a machine
// readable native/license inventory.
//
// The script refuses to build when the target's @opentui/core-* native package
// (and its native library) is not installed. It marks every other platform
// package external so a cross target can never silently embed the host native
// library. It performs no download and no global install.
//
// Environment (set by scripts/build/main.go):
//   ROUTER_TUI_TARGET          bun compile target, e.g. bun-darwin-arm64
//   ROUTER_TUI_TUPLE          release tuple, e.g. darwin/arm64
//   ROUTER_TUI_NATIVE_PACKAGE e.g. @opentui/core-darwin-arm64
//   ROUTER_TUI_NATIVE_LIBRARY e.g. libopentui.dylib
//   ROUTER_TUI_ENTRY          entry point (default apps/tui/src/main.ts)
//   ROUTER_TUI_OUTFILE        compiled binary output path
//   ROUTER_TUI_INVENTORY      JSON inventory output path
//   ROUTER_REPO_ROOT          repository root for relative license paths

import solidPlugin from "@opentui/solid/bun-plugin"
import { createHash } from "node:crypto"
import { existsSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs"
import path from "node:path"
import { releaseDefines } from "./build-tui-options"
import { packageRoot as findPackageRoot } from "./build-tui-packages"

type LicenseEntry = {
  package: string
  version: string
  slug: string
  basename: string
  source: string
  archive_path: string
  sha256: string
  size: number
}

type Inventory = {
  schema_version: number
  target: string
  bun_compile_target: string
  version: string
  commit: string
  entry: string
  outfile: string
  binary_sha256: string
  binary_size: number
  bun: string
  opentui_core: string
  opentui_solid: string
  solid_js: string
  native_package: string
  native_version: string
  native_library_source: string
  native_library_sha256: string
  native_library_size: number
  embedded: boolean
  licenses: LicenseEntry[]
}

const repoRoot = process.env.ROUTER_REPO_ROOT ?? process.cwd()
const version = process.env.ROUTER_VERSION ?? ""
const commit = process.env.ROUTER_COMMIT ?? ""
const define = releaseDefines(version, commit)
const target = required("ROUTER_TUI_TARGET")
const tuple = required("ROUTER_TUI_TUPLE")
const nativePackage = required("ROUTER_TUI_NATIVE_PACKAGE")
const nativeLibrary = required("ROUTER_TUI_NATIVE_LIBRARY")
const entry = process.env.ROUTER_TUI_ENTRY ?? "apps/tui/src/main.ts"
const outfile = required("ROUTER_TUI_OUTFILE")
const inventoryPath = required("ROUTER_TUI_INVENTORY")

function required(name: string): string {
  const value = process.env[name]
  if (!value) throw new Error(`${name} is required`)
  return value
}

function sha256File(file: string): { sha256: string; size: number } {
  const bytes = readFileSync(file)
  return { sha256: createHash("sha256").update(bytes).digest("hex"), size: bytes.byteLength }
}

// packageRoot resolves an installed package directory from its name, as seen
// from the package `from` that depends on it. It never falls back to the
// network: a missing package is a hard error.
function packageRoot(name: string, from: string = repoRoot): string {
  return findPackageRoot(repoRoot, name, from)
}

// packageRootOptional is packageRoot for a transitive package: a missing
// optional/peer dependency is skipped rather than failing the whole build.
function packageRootOptional(name: string, from: string): string | null {
  try {
    return packageRoot(name, from)
  } catch {
    return null
  }
}

function packageVersion(dir: string): string {
  const parsed = JSON.parse(readFileSync(path.join(dir, "package.json"), "utf8")) as { version?: string }
  return parsed.version ?? "unknown"
}

// packageSlug turns a package name into a filesystem-safe directory segment.
function packageSlug(name: string): string {
  return name.replace(/^@/, "").replace(/\//g, "-")
}

const LICENSE_RE = /^(licen[cs]e|notice|authors|patents|copying)([-._].*)?$/i

function licenseFiles(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true })
    .filter((entry) => entry.isFile() && LICENSE_RE.test(entry.name))
    .map((entry) => entry.name)
    .sort()
}

// collectLicenses walks the production dependency closure plus installed
// production peers plus the exact target native package and records every
// license/attribution file. Peers are included because OpenTUI resolves a
// peer's WASM asset at bundle time (for example web-tree-sitter). Recursive
// collection is deliberate: omitting an upstream license is worse than carrying
// an extra one. Each dependency is resolved from the package that declares it.
function collectLicenses(roots: Array<{ name: string; from: string }>): LicenseEntry[] {
  type Item = { name: string; from: string; required: boolean }
  const visited = new Set<string>()
  const entries: LicenseEntry[] = []
  const queue: Item[] = roots.map((root) => ({ ...root, required: true }))
  while (queue.length > 0) {
    const { name, from, required } = queue.shift() as Item
    if (visited.has(name)) continue
    visited.add(name)
    const dir = required ? packageRoot(name, from) : packageRootOptional(name, from)
    if (dir === null) continue
    const version = packageVersion(dir)
    const slug = packageSlug(name)
    for (const basename of licenseFiles(dir)) {
      const source = path.join(dir, basename)
      if (statSync(source).size > 1 << 20) {
        throw new Error(`license file ${source} exceeds the 1 MiB package limit`)
      }
      const { sha256, size } = sha256File(source)
      entries.push({
        package: name,
        version,
        slug,
        basename,
        source: path.relative(repoRoot, source).split(path.sep).join("/"),
        archive_path: `licenses/${slug}/${basename}`.split(path.sep).join("/"),
        sha256,
        size,
      })
    }
    const manifest = JSON.parse(readFileSync(path.join(dir, "package.json"), "utf8")) as {
      dependencies?: Record<string, string>
      peerDependencies?: Record<string, string>
    }
    // Traverse declared production dependencies and installed production peers.
    const next = [...Object.keys(manifest.dependencies ?? {}), ...Object.keys(manifest.peerDependencies ?? {})]
    for (const dependency of next) {
      if (!visited.has(dependency)) queue.push({ name: dependency, from: dir, required: false })
    }
  }
  return entries.sort((a, b) => a.archive_path.localeCompare(b.archive_path))
}

// Every @opentui/core platform package except the exact target stays external.
const allPlatforms = [
  "darwin-arm64",
  "darwin-x64",
  "linux-x64",
  "linux-arm64",
  "linux-x64-musl",
  "linux-arm64-musl",
  "win32-x64",
  "win32-arm64",
]
const nativeSuffix = nativePackage.replace(/^@opentui\/core-/, "")
if (!allPlatforms.includes(nativeSuffix)) {
  throw new Error(`unexpected native package suffix ${nativeSuffix} in ${nativePackage}`)
}
const external = allPlatforms
  .filter((suffix) => suffix !== nativeSuffix)
  .map((suffix) => `@opentui/core-${suffix}`)

// Resolve and verify the exact target native package before building. It is an
// optional dependency of @opentui/core, so resolve it from there.
const coreDir = packageRoot("@opentui/core")
const nativeDir = packageRoot(nativePackage, coreDir)
const nativeLibraryPath = path.join(nativeDir, nativeLibrary)
if (!existsSync(nativeLibraryPath)) {
  throw new Error(`native library ${nativeLibrary} is missing from ${nativePackage}; refusing to build a package without it`)
}
const nativeVersion = packageVersion(nativeDir)
const nativeChecksum = sha256File(nativeLibraryPath)

const buildOptions = {
  entrypoints: [path.resolve(repoRoot, entry)],
  target: "bun",
  external,
  define,
  plugins: [solidPlugin],
  compile: { target, outfile, autoloadBunfig: false },
}
// Keep the existing target string narrowing at the Bun build boundary.
const result = await Bun.build(buildOptions as Parameters<typeof Bun.build>[0])
if (!result.success) {
  for (const log of result.logs) console.error(String(log))
  throw new Error(`standalone TUI build failed for ${target}`)
}
if (!existsSync(outfile)) {
  throw new Error(`expected compiled binary ${outfile} was not produced`)
}

const solidDir = packageRoot("@opentui/solid")
const solidJSDir = packageRoot("solid-js")
const inventory: Inventory = {
  schema_version: 1,
  target: tuple,
  bun_compile_target: target,
  version,
  commit,
  entry,
  outfile,
  binary_sha256: sha256File(outfile).sha256,
  binary_size: statSync(outfile).size,
  bun: process.versions.bun ?? "unknown",
  opentui_core: packageVersion(coreDir),
  opentui_solid: packageVersion(solidDir),
  solid_js: packageVersion(solidJSDir),
  native_package: nativePackage,
  native_version: nativeVersion,
  native_library_source: path.relative(repoRoot, nativeLibraryPath).split(path.sep).join("/"),
  native_library_sha256: nativeChecksum.sha256,
  native_library_size: nativeChecksum.size,
  embedded: true,
  licenses: collectLicenses([
    { name: "@opentui/core", from: repoRoot },
    { name: "@opentui/solid", from: repoRoot },
    { name: "solid-js", from: repoRoot },
    { name: nativePackage, from: coreDir },
  ]),
}

writeFileSync(inventoryPath, JSON.stringify(inventory, null, 2) + "\n")
process.stdout.write(
  JSON.stringify({
    built: true,
    target,
    tuple,
    outfile,
    native_package: nativePackage,
    native_library: nativeLibraryPath,
    licenses: inventory.licenses.length,
  }) + "\n",
)

#!/usr/bin/env bun
/**
 * Build the provider-only OpenCode AI companion shipped with the managed
 * switch resource.
 *
 * The published compiled OpenCode 2.4.2 host exposes only `effect`,
 * `effect/*` and `@opencode/plugin` to a file-loaded provider package. It does
 * not expose `@opencode/ai` or its `@opencode/schema` dependency. This script
 * fetches the exact published packages, verifies their npm integrity and
 * SHA-256 pins, bundles only the modules reachable from the five symbols the
 * provider uses, and leaves the host's single Effect instance external.
 *
 * Run explicitly from the repository root:
 *
 *   bun --config=apps/gui/bunfig.toml scripts/build-managed-provider-ai.mjs
 *
 * The generated files are committed so release builds and tests stay offline.
 * Add `--verify` to check the shipped provider and companion offline.
 */

import { createHash } from "node:crypto"
import { execFileSync } from "node:child_process"
import {
  chmodSync,
  copyFileSync,
  cpSync,
  mkdtempSync,
  mkdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs"
import { isBuiltin } from "node:module"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { fileURLToPath } from "node:url"

const REPO = new URL("../", import.meta.url)
const RESOURCE = new URL(
  "apps/gui/src-tauri/resources/opencode-managed-switch/",
  REPO,
)
const OUTPUT = "managed-provider-ai.mjs"
const MANIFEST = "managed-provider-ai.json"
const LICENSE_FILE = "managed-provider-ai.LICENSE.txt"

// Integrity-pinned published packages. The npm SRI values are the registry's
// own sha512 distribution digests; the sha256 values pin the exact tarballs
// this repository's reviewed companion was generated from.
const PACKAGES = {
  "@opencode/ai": {
    version: "2.4.2",
    tarball: "https://registry.npmjs.org/@opencode/ai/-/ai-2.4.2.tgz",
    integrity:
      "sha512-p3tOtq8jewfxMesBDo2ZSsc77ZqoB5qbTZcuUrNcner4KHoex4iwhsNTw0CWkUhxkBwWH7xJjkv3+eXXzxf4+w==",
    sha256: "08969bad251569ce55c81dcfecfbb3375510a0520b1704c38ca2589f63a2b5de",
    license: "MIT",
  },
  "@opencode/schema": {
    version: "2.4.2",
    tarball:
      "https://registry.npmjs.org/@opencode/schema/-/schema-2.4.2.tgz",
    integrity:
      "sha512-/qAbNPjIO4uOvaBB9UcxUZUGXtdp8OeR65gUi8HrVrxSJMxocMg7Yky7U2iiZzGiE9mE4NsQQK9F8cN/2vjkoA==",
    sha256: "3a9146fdd465d0469601a3a7668387d01d94b9c3a75527de263a5628bd5278bf",
    license: "MIT",
  },
}

// These host modules are deliberately not bundled. `effect` must be the one
// public instance already loaded by OpenCode; duplicating it would break
// Effect identity across the host/provider boundary.
const HOST_EXTERNALS = ["effect", "effect/*"]
const REQUIRED_EFFECT_VERSION = "4.1.0"
const GENERATOR_BUN_VERSION = "1.4.2"
const ENTRY = `export { LanguageModel } from "@opencode/ai/effect"
export { Auth, Endpoint, Route } from "@opencode/ai/route"
export { OpenAIResponses } from "@opencode/ai/protocols/openai-responses"
`
const EXPECTED_EXPORTS = [
  "Auth",
  "Endpoint",
  "LanguageModel",
  "OpenAIResponses",
  "Route",
]
const BANNER =
  "/*! @opencode/ai@2.4.2 + @opencode/schema@2.4.2 (MIT), provider-only " +
  "companion for OpenCode 2.4.2. See managed-provider-ai.json and " +
  "THIRD_PARTY_NOTICES.md. */\n"
const LICENSE = `MIT License

Copyright (c) 2025 opencode

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
`

function sha256(bytes) {
  return createHash("sha256").update(bytes).digest("hex")
}

function fileSha256(path) {
  return sha256(readFileSync(path))
}

async function verifyCommitted() {
  const manifestPath = new URL(MANIFEST, RESOURCE)
  const outputPath = new URL(OUTPUT, RESOURCE)
  const manifest = JSON.parse(readFileSync(manifestPath, "utf8"))
  if (manifest.schema_version !== 1 || manifest.kind !== "opencode-ai-provider-companion")
    throw new Error("companion manifest schema is not supported")
  if (manifest.companion?.file !== OUTPUT)
    throw new Error("companion manifest names another output")
  if (manifest.companion?.sha256 !== fileSha256(outputPath))
    throw new Error("companion output does not match its manifest")
  if (manifest.companion?.bytes !== readFileSync(outputPath).length)
    throw new Error("companion output size does not match its manifest")
  for (const [name, pin] of Object.entries(PACKAGES)) {
    const source = manifest.sources?.[name]
    if (Object.entries(pin).some(([key, value]) => source?.[key] !== value))
      throw new Error(`companion manifest source pin changed for ${name}`)
  }
  const licenseHash = fileSha256(new URL(LICENSE_FILE, RESOURCE))
  if (manifest.license_file?.file !== LICENSE_FILE ||
      manifest.license_file.sha256 !== licenseHash || licenseHash !== sha256(LICENSE))
    throw new Error("companion license file does not match its manifest")
  if (manifest.host?.opencode !== PACKAGES["@opencode/ai"].version ||
      manifest.host.effect !== REQUIRED_EFFECT_VERSION || manifest.generator?.bun !== GENERATOR_BUN_VERSION ||
      JSON.stringify(manifest.host.external) !== JSON.stringify(HOST_EXTERNALS) ||
      JSON.stringify(manifest.exports) !== JSON.stringify(EXPECTED_EXPORTS))
    throw new Error("companion manifest host or build contract changed")
  verifyCompanion(readFileSync(outputPath, "utf8"))

  // Leave bare packages external so workspace dependencies cannot mask an
  // import the compiled host cannot resolve. This build is verification only.
  const entry = new URL("managed-provider.mjs", RESOURCE)
  const transpiler = new Bun.Transpiler({ loader: "js" })
  if (!transpiler.scanImports(readFileSync(entry, "utf8")).some(({ path }) => path === `./${OUTPUT}`))
    throw new Error("shipped provider does not load the pinned companion")
  const result = await Bun.build({
    entrypoints: [fileURLToPath(entry)],
    target: "bun",
    packages: "external",
  })
  for (const { path } of transpiler.scanImports(await result.outputs[0].text())) {
    if (!isHostEffect(path) && !isBuiltin(path))
      throw new Error(`shipped provider imports an unavailable module: ${path}`)
  }
  console.log(`verified ${OUTPUT} ${manifest.companion.sha256}`)
}

function isHostEffect(specifier) {
  return specifier === "effect" || specifier.startsWith("effect/")
}

function verifyCompanion(source) {
  const { imports, exports } = new Bun.Transpiler({ loader: "js" }).scan(source)
  for (const { kind, path } of imports) {
    if (kind !== "import-statement" || !isHostEffect(path))
      throw new Error(`companion imports a non-host module: ${path}`)
  }
  if (JSON.stringify(exports.sort()) !== JSON.stringify(EXPECTED_EXPORTS))
    throw new Error("companion exports do not match the provider contract")
  return [...new Set(imports.map(({ path }) => path))]
}

async function download(name, pin) {
  const response = await fetch(pin.tarball)
  if (!response.ok) throw new Error(`download failed for ${name}: ${response.status}`)
  const bytes = Buffer.from(await response.arrayBuffer())
  const [algorithm, encoded] = pin.integrity.split("-", 2)
  if (algorithm !== "sha512") throw new Error(`unsupported integrity for ${name}`)
  const expectedIntegrity = Buffer.from(encoded, "base64")
  const actualIntegrity = createHash("sha512").update(bytes).digest()
  if (!actualIntegrity.equals(expectedIntegrity))
    throw new Error(`npm integrity mismatch for ${name}`)
  if (sha256(bytes) !== pin.sha256) throw new Error(`tarball sha256 mismatch for ${name}`)
  return bytes
}

function unpack(tarball, name) {
  const dir = join(tarball + ".d")
  mkdirSync(dir)
  execFileSync("/usr/bin/tar", ["-xzf", tarball, "-C", dir, "--strip-components=1"])
  const packageJSON = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"))
  if (packageJSON.name !== name || packageJSON.version !== PACKAGES[name].version)
    throw new Error(`unexpected package identity for ${name}`)
  if (packageJSON.license !== PACKAGES[name].license)
    throw new Error(`unexpected package license for ${name}`)
  return dir
}

async function generate() {
  if (Bun.version !== GENERATOR_BUN_VERSION)
    throw new Error(`generate this companion with Bun ${GENERATOR_BUN_VERSION}`)
  const work = mkdtempSync(join(tmpdir(), "managed-provider-ai-"))
  try {
    const modules = join(work, "node_modules", "@opencode")
    mkdirSync(modules, { recursive: true })
    const sourcePins = {}
    for (const [name, pin] of Object.entries(PACKAGES)) {
      const bytes = await download(name, pin)
      const tarball = join(work, `${name.replace("/", "-")}.tgz`)
      writeFileSync(tarball, bytes)
      const packageDir = unpack(tarball, name)
      const target = join(modules, name.split("/")[1])
      cpSync(packageDir, target, { recursive: true })
      sourcePins[name] = {
        version: pin.version,
        tarball: pin.tarball,
        integrity: pin.integrity,
        sha256: pin.sha256,
        license: pin.license,
      }
    }
    writeFileSync(
      join(work, "package.json"),
      JSON.stringify({ name: "managed-provider-ai-build", private: true, type: "module" }),
    )
    writeFileSync(join(work, "entry.mjs"), ENTRY)
    const outfile = join(work, OUTPUT)
    const args = [
      "build",
      join(work, "entry.mjs"),
      "--outfile",
      outfile,
      "--format=esm",
      "--target=node",
      "--minify",
      ...HOST_EXTERNALS.flatMap((value) => ["--external", value]),
    ]
    execFileSync(process.execPath, args, { cwd: work, stdio: "inherit" })
    const body = readFileSync(outfile, "utf8")
    const imports = verifyCompanion(body)
    if (/@opencode\/(?:ai|schema)/.test(body))
      throw new Error("companion still references @opencode modules")
    const source = BANNER + body
    writeFileSync(outfile, source)

    const outputBytes = readFileSync(outfile)
    const manifest = {
      schema_version: 1,
      kind: "opencode-ai-provider-companion",
      host: {
        opencode: "2.4.2",
        external: HOST_EXTERNALS,
        effect: REQUIRED_EFFECT_VERSION,
        exposed_module_surface: ["effect", "effect/*", "@opencode/plugin"],
      },
      exports: EXPECTED_EXPORTS,
      sources: sourcePins,
      companion: {
        file: OUTPUT,
        sha256: sha256(outputBytes),
        bytes: outputBytes.length,
      },
      license_file: {
        file: LICENSE_FILE,
        sha256: sha256(Buffer.from(LICENSE)),
      },
      generator: {
        bun: Bun.version,
        command: "bun scripts/build-managed-provider-ai.mjs",
      },
    }
    copyFileSync(outfile, new URL(OUTPUT, RESOURCE))
    writeFileSync(new URL(MANIFEST, RESOURCE), `${JSON.stringify(manifest, null, 2)}\n`)
    writeFileSync(new URL(LICENSE_FILE, RESOURCE), LICENSE)
    chmodSync(new URL(OUTPUT, RESOURCE), 0o644)
    chmodSync(new URL(MANIFEST, RESOURCE), 0o644)
    chmodSync(new URL(LICENSE_FILE, RESOURCE), 0o644)
    console.log(`wrote ${OUTPUT} ${manifest.companion.sha256}`)
    console.log(`imports ${imports.sort().join(", ")}`)
  } finally {
    rmSync(work, { recursive: true, force: true })
  }
}

if (import.meta.main) {
  if (process.argv.includes("--verify")) await verifyCommitted()
  else await generate()
}

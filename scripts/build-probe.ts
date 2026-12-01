// M0 T01 packaging probe builder. Uses the documented OpenTUI Solid Bun plugin
// so the compiled artifact embeds the native OpenTUI library for the target.
//
//   bun run scripts/build-probe.ts            # current platform
//   PROBE_TARGET=bun-linux-x64 bun run ...    # cross target (requires optional dep)
//
// Compilation alone is not evidence that the TUI starts; run the produced
// binary with a stripped PATH to record real native load results.

import solidPlugin from "@opentui/solid/bun-plugin"
import { resolveProbeTarget } from "./probe-target"

const target = resolveProbeTarget(process.env.PROBE_TARGET)
const outfile = process.env.PROBE_OUTFILE ?? "dist/probe-tui"

// @opentui/core dynamically imports every platform's optional native package.
// Only the host platform package is installed, so mark the others external to
// let the bundler embed just the host native library.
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
const hostSuffix = `${process.platform}-${process.arch}`
const external = allPlatforms
  .filter((suffix) => suffix !== hostSuffix)
  .map((suffix) => `@opentui/core-${suffix}`)

const result = await Bun.build({
  entrypoints: ["./scripts/probe-tui.tsx"],
  target: "bun",
  external,
  plugins: [solidPlugin],
  compile: { target, outfile },
})

if (!result.success) {
  for (const log of result.logs) {
    console.error(String(log))
  }
  process.exit(1)
}

console.log(JSON.stringify({ compiled: true, target, outfile }))

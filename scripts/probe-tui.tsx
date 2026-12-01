// M0 T01 packaging probe: the smallest Solid/OpenTUI screen.
// This is NOT a product view. It exists only to prove that the locked
// Bun + Solid + OpenTUI stack can be compiled and started with its native
// library present. Set PROBE_TUI_SELFTEST=1 to render one frame, print a
// machine-readable load report, and exit.

import { resolveRenderLib } from "@opentui/core"
import { render, useKeyboard, useRenderer } from "@opentui/solid"

const SELFTEST = process.env.PROBE_TUI_SELFTEST === "1"
const EXIT_MS = Number(process.env.PROBE_TUI_EXIT_MS ?? (SELFTEST ? "600" : "0"))

type NativeReport = {
  native_library_loaded: boolean
  native_error?: string
}

function loadNativeLibrary(): NativeReport {
  try {
    const lib = resolveRenderLib()
    if (lib && typeof lib === "object") {
      return { native_library_loaded: true }
    }
    return { native_library_loaded: false, native_error: `unexpected render lib: ${typeof lib}` }
  } catch (error) {
    return { native_library_loaded: false, native_error: String(error) }
  }
}

const nativeReport = loadNativeLibrary()

function emitReport(phase: string) {
  const report = {
    phase,
    platform: process.platform,
    arch: process.arch,
    bun: process.versions.bun,
    opentui_solid: "0.5.11",
    solid_js: "1.9.15",
    ...nativeReport,
  }
  // Write directly to fd 2: OpenTUI owns the alternate screen and console.
  process.stderr.write(`PROBE_TUI_SELFTEST ${JSON.stringify(report)}\n`)
}

if (SELFTEST) {
  emitReport("native-resolved")
}

let activeRenderer: ReturnType<typeof useRenderer> | undefined

function ProbeScreen() {
  activeRenderer = useRenderer()

  useKeyboard((key) => {
    if (key.name === "q" || key.name === "escape") {
      activeRenderer?.destroy()
    }
  })

  return (
    <box flexDirection="column" padding={1} border borderStyle="rounded">
      <text>
        <strong>Sluice</strong> TUI packaging probe
      </text>
      <text>M0 probe screen only — not a product view.</text>
      <text>
        platform: {process.platform}/{process.arch} · bun {process.versions.bun}
      </text>
      <text>tui: @opentui/solid 0.5.11 · solid-js 1.9.15</text>
      <text>native libopentui loaded: {nativeReport.native_library_loaded ? "yes" : "NO"}</text>
      <text>views (placeholders): Overview | Sessions | Settings</text>
      <text>keys: q quit</text>
    </box>
  )
}

await render(() => <ProbeScreen />, { exitOnCtrlC: true })

if (SELFTEST) {
  emitReport("rendered")
  if (EXIT_MS > 0) {
    setTimeout(() => activeRenderer?.destroy(), EXIT_MS)
  }
}

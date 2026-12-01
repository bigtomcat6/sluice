// Exercise the actual standalone builder/entrypoint, not an imported main stub.
// Pipes test startup/protocol only; the native console smoke still owns frame
// observation and terminal-restoration acceptance.
import { expect, test } from "bun:test"
import { spawnSync } from "node:child_process"
import { mkdtempSync, readFileSync, rmSync } from "node:fs"
import { tmpdir } from "node:os"
import path from "node:path"
import { configuredSnapshot } from "../src/state/test-fixtures"

test("packaged executable invokes the explicit entrypoint", async () => {
  const root = mkdtempSync(path.join(tmpdir(), "router-startup 空间-"))
  const repoRoot = path.resolve(import.meta.dir, "../../..")
  const bunfigPath = path.join(repoRoot, "bunfig.toml")
  const bunfig = readFileSync(bunfigPath, "utf8")
  try {
    expect(bunfig).toContain('@opentui/solid/preload')
    // Never inherit provider keys, tokens, runtime options or user config paths.
    const env: Record<string, string> = {
      HOME: root, USERPROFILE: root, APPDATA: root, LOCALAPPDATA: root,
      TMPDIR: root, TEMP: root, TMP: root,
    }
    for (const key of ["PATH", "SystemRoot", "WINDIR"]) {
      if (process.env[key] !== undefined) env[key] = process.env[key]!
    }
    const os = process.platform === "win32" ? "windows" : process.platform
    const libraries: Partial<Record<NodeJS.Platform, string>> = {
      darwin: "libopentui.dylib", linux: "libopentui.so", win32: "opentui.dll",
    }
    const library = libraries[process.platform]
    expect(library).toBeDefined()
    const exe = path.join(root, process.platform === "win32" ? "router-tui.exe" : "router-tui")
    const build = spawnSync(process.execPath, ["scripts/build-tui.ts"], {
      cwd: repoRoot,
      env: {
        ...env,
        ROUTER_VERSION: "0.1.0-registry-readonly",
        ROUTER_COMMIT: "a".repeat(40),
        ROUTER_TUI_TARGET: `bun-${os}-${process.arch}`,
        ROUTER_TUI_TUPLE: `${os}/${process.arch === "x64" ? "amd64" : "arm64"}`,
        ROUTER_TUI_NATIVE_PACKAGE: `@opentui/core-${process.platform}-${process.arch}`,
        ROUTER_TUI_NATIVE_LIBRARY: library!,
        ROUTER_TUI_OUTFILE: exe,
        ROUTER_TUI_INVENTORY: path.join(root, "inventory.json"),
      },
      timeout: 30000, maxBuffer: 1024 * 1024,
    })
    expect(build.error).toBeUndefined()
    expect(build.status).toBe(0)
    const inventory = JSON.parse(readFileSync(path.join(root, "inventory.json"), "utf8"))
    expect(inventory.entry).toBe("apps/tui/src/main.ts")
    expect(inventory.version).toBe("0.1.0-registry-readonly")
    expect(inventory.commit).toBe("a".repeat(40))

    // Keep the clean-cwd check, and reproduce dogfood startup from the real
    // repository with its source preload still present (no wrapper chdir).
    for (const cwd of [root, repoRoot]) {
      const started = performance.now()
      const rendered = spawnSync(exe, [], {
        cwd,
        env: { ...env, ROUTER_TUI_SELFTEST: "1", ROUTER_TUI_EXIT_MS: "1200", ROUTER_VERSION: "runtime-override", ROUTER_COMMIT: "runtime-override" },
        timeout: 15000, maxBuffer: 1024 * 1024,
      })
      expect(rendered.error).toBeUndefined()
      expect(rendered.stderr.toString()).not.toContain("preload not found")
      // Windows requires a native console: redirected output must fail capture
      // before creating a renderer, never fabricate a visible cursor default.
      expect(rendered.status).toBe(process.platform === "win32" ? 1 : 0)
      if (process.platform === "win32") {
        expect(rendered.stdout.length).toBe(0)
        expect(rendered.stderr.toString()).toBe("router-tui: terminal lifecycle failed\n")
      } else {
        const reports = rendered.stderr.toString().trim().split(/\r?\n/).map((line) => {
          expect(line.startsWith("ROUTER_TUI_SELFTEST ")).toBe(true)
          return JSON.parse(line.slice("ROUTER_TUI_SELFTEST ".length))
        })
        expect(reports.map((report) => report.phase)).toEqual(["native-resolved", "rendered"])
        expect(reports.map((report) => report.native_library_loaded)).toEqual([true, true])
        expect(reports.map((report) => report.rendered)).toEqual([false, true])
        expect(reports.map((report) => report.core_build)).toEqual([
          { version: "0.1.0-registry-readonly", commit: "a".repeat(40) },
          { version: "0.1.0-registry-readonly", commit: "a".repeat(40) },
        ])
        expect(performance.now() - started).toBeGreaterThanOrEqual(1200)
        if (process.env.ROUTER_TUI_FIXTURE_RECEIPTS === "1") process.stderr.write(`SYNTHETIC compiled native render cwd=${cwd} (pipe, not console-restoration proof)\n${rendered.stderr.toString()}`)
      }
    }
    expect(readFileSync(bunfigPath, "utf8")).toBe(bunfig)

    // Missing token is rejected without a network request or renderer. A
    // silent zero-exit startup must not pass as a control self-test failure.
    const control = spawnSync(exe, [], {
      cwd: root, env: { ...env, ROUTER_TUI_CONTROL_SELFTEST: "1" },
      timeout: 15000, maxBuffer: 4096,
    })
    expect(control.error).toBeUndefined()
    expect(control.status).toBe(1)
    expect(control.stdout.length).toBe(0)
    expect(control.stderr.length).toBe(0)

    // This is an isolated synthetic API2 server, not live Core/package pairing
    // evidence. The actual compiled entrypoint still uses its real authenticated
    // controller and embedded identity; cwd/home contain no user configuration.
    const s = configuredSnapshot()
    s.core_build = { version: "0.1.0-registry-readonly", commit: "a".repeat(40) }
    const requests: string[] = []
    const server = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch(req) {
      expect(req.method).toBe("GET")
      expect(req.headers.get("Authorization")).toBe("Bearer synthetic-control-token")
      const pathname = new URL(req.url).pathname
      requests.push(pathname)
      if (pathname === "/api/v2/snapshot") return Response.json(s)
      if (pathname === "/api/v2/events") return new Response(`event: snapshot\ndata: ${JSON.stringify(s)}\n\n`, { headers: { "Content-Type": "text/event-stream" } })
      return new Response(null, { status: 404 })
    } })
    const child = Bun.spawn([exe], {
      cwd: root,
      env: { ...env, ROUTER_TUI_CONTROL_SELFTEST: "1", ROUTER_CONTROL_URL: `http://127.0.0.1:${server.port}`, ROUTER_CONTROL_TOKEN: "synthetic-control-token" },
      stdout: "pipe", stderr: "pipe",
    })
    const timer = setTimeout(() => child.kill(), 15000)
    try {
      const [stdout, stderr, code] = await Promise.all([new Response(child.stdout).text(), new Response(child.stderr).text(), child.exited])
      expect(code).toBe(0)
      expect(stdout).toBe("")
      expect(stderr).toBe('ROUTER_TUI_CONTROL_SELFTEST {"connected":true,"phase":"connected","api_version":2,"data_state":"ready"}\n')
      expect(requests).toContain("/api/v2/snapshot")
      expect(requests.every(p => p === "/api/v2/snapshot" || p === "/api/v2/events")).toBe(true)
      if (process.env.ROUTER_TUI_FIXTURE_RECEIPTS === "1") process.stderr.write(`SYNTHETIC compiled control API2 private-cwd same-build\n${stderr}`)
    } finally {
      clearTimeout(timer)
      child.kill()
      server.stop(true)
    }
  } finally {
    rmSync(root, { recursive: true, force: true })
  }
}, 60000)

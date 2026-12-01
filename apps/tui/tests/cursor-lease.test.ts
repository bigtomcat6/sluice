import { expect, test } from "bun:test"
import { createCursorRenderer } from "../src/cursor-lease"
import { createTuiShutdown, installTuiSignals, runSelftest, type AppSource } from "../src/app"
import { emptyState } from "../src/state/store"
import { EventEmitter } from "node:events"
import { spawnSync } from "node:child_process"
import { createTestRenderer, type TestRendererSetup } from "@opentui/core/testing"

function harness(options: { deferred?: boolean; destroyError?: Error; restoreError?: Error; setupError?: Error } = {}) {
  const events: string[] = []
  let complete = () => {}
  const capture = async () => {
    events.push("capture")
    return () => {
      events.push("restore")
      if (options.restoreError) throw options.restoreError
    }
  }
  const create = async (onDestroy: () => void) => {
    events.push("create")
    complete = () => { events.push("native-destroy"); onDestroy() }
    if (options.setupError) {
      if (options.deferred) events.push("terminal-mutation")
      else complete()
      throw options.setupError
    }
    return { destroy() {
      events.push("destroy")
      if (options.destroyError) throw options.destroyError
      if (!options.deferred) complete()
    } }
  }
  const source: AppSource = {
    state: emptyState, subscribe: () => () => {}, refresh: () => {},
    disconnect: () => { events.push("disconnect") },
  }
  return { events, capture, create, source, complete: () => complete() }
}

function manualExceptionalWait() {
  let expire!: () => void
  const deadline = new Promise<void>(resolve => { expire = resolve })
  let calls = 0
  let nativeFinished = false
  const wait = async (nativeDestroyed: Promise<void>) => {
    calls++
    void nativeDestroyed.then(() => { nativeFinished = true })
    await Promise.race([nativeDestroyed, deadline])
  }
  return { wait, expire, calls: () => calls, nativeFinished: () => nativeFinished }
}

const flushCallbacks = () => new Promise<void>(resolve => setImmediate(resolve))

test("captures inherited cursor before renderer creation", async () => {
  const h = harness()
  const lease = await createCursorRenderer(h.create, h.capture)
  expect(h.events).toEqual(["capture", "create"])
  await lease.destroy()
})

test("restore follows actual deferred native destroy, not destroy return", async () => {
  const h = harness({ deferred: true })
  const lease = await createCursorRenderer(h.create, h.capture)
  let finished = false
  const pending = lease.destroy().then(() => { finished = true })
  await Promise.resolve()
  expect(finished).toBe(false)
  expect(h.events).not.toContain("restore")
  h.complete()
  await pending
  expect(h.events).toEqual(["capture", "create", "destroy", "native-destroy", "restore"])
})

test("normal quit disconnects, destroys and restores exactly once", async () => {
  const h = harness()
  const lease = await createCursorRenderer(h.create, h.capture)
  const shutdown = createTuiShutdown(h.source, lease.destroy)
  await shutdown("quit")
  await shutdown("quit")
  expect(h.events).toEqual(["capture", "create", "disconnect", "destroy", "native-destroy", "restore"])
})

test("forced Ctrl+C exits 130 only after deferred restore", async () => {
  const h = harness({ deferred: true })
  const lease = await createCursorRenderer(h.create, h.capture)
  const shutdown = createTuiShutdown(h.source, lease.destroy, code => { h.events.push(`exit-${code}`) })
  const pending = shutdown("ctrl_c_forced")
  expect(h.events).not.toContain("exit-130")
  await Promise.resolve()
  h.complete()
  await pending
  expect(h.events.slice(-2)).toEqual(["restore", "exit-130"])
})

for (const signal of ["SIGINT", "SIGTERM"]) {
  test(`${signal} uses the same coordinated teardown`, async () => {
    const h = harness()
    const lease = await createCursorRenderer(h.create, h.capture)
    const shutdown = createTuiShutdown(h.source, lease.destroy)
    const remove = installTuiSignals(shutdown, () => { throw new Error("unexpected failure") })
    try {
      process.emit(signal)
      await shutdown()
    } finally { remove() }
    expect(h.events.slice(-3)).toEqual(["destroy", "native-destroy", "restore"])
  })
}

test("duplicate signals remain handled until restoration completes", async () => {
  const h = harness({ deferred: true })
  const lease = await createCursorRenderer(h.create, h.capture)
  const shutdown = createTuiShutdown(h.source, lease.destroy)
  const before = process.listenerCount("SIGTERM")
  const remove = installTuiSignals(shutdown)
  try {
    process.emit("SIGTERM")
    await Promise.resolve()
    expect(process.listenerCount("SIGTERM")).toBe(before + 1)
    process.emit("SIGTERM")
    h.complete()
    await shutdown()
    expect(process.listenerCount("SIGTERM")).toBe(before)
    expect(h.events.filter(e => e === "destroy")).toHaveLength(1)
    expect(h.events.filter(e => e === "restore")).toHaveLength(1)
  } finally { remove() }
})

for (const [platform, signal] of [
  ["darwin", "SIGHUP"], ["darwin", "SIGQUIT"],
  ["linux", "SIGHUP"], ["linux", "SIGQUIT"], ["win32", "SIGBREAK"],
] as const) {
  test(`${platform} repeated ${signal} waits for deferred cursor restoration`, async () => {
    const h = harness({ deferred: true })
    const lease = await createCursorRenderer(h.create, h.capture)
    const shutdown = createTuiShutdown(h.source, lease.destroy)
    // Windows signal dispatch is injected on this non-Windows host; the real
    // shared shutdown and lease still determine native-completion ordering.
    const signals = platform === process.platform ? process : new EventEmitter()
    const before = signals.listenerCount(signal)
    const remove = installTuiSignals(shutdown, () => { throw new Error("unexpected failure") }, platform, signals)
    try {
      expect(signals.emit(signal)).toBe(true)
      await Promise.resolve()
      expect(shutdown.started).toBe(true)
      expect(h.events).not.toContain("restore")
      expect(signals.listenerCount(signal)).toBe(before + 1)
      expect(signals.emit(signal)).toBe(true)
      h.complete()
      await shutdown()
      expect(h.events).toEqual(["capture", "create", "disconnect", "destroy", "native-destroy", "restore"])
      expect(signals.listenerCount(signal)).toBe(before)
    } finally { remove(); h.complete(); await lease.destroy() }
  })
}

for (const platform of ["darwin", "linux", "win32"] as const) {
  test(`${platform} preserves only the pinned supported default signal set`, async () => {
    const signals = new EventEmitter()
    const remove = installTuiSignals(async () => {}, () => {}, platform, signals)
    try {
      expect(signals.eventNames()).toEqual(platform === "win32"
        ? ["SIGINT", "SIGTERM", "SIGQUIT", "SIGABRT", "SIGHUP", "SIGPIPE", "SIGBREAK", "SIGBUS"]
        : ["SIGINT", "SIGTERM", "SIGQUIT", "SIGABRT", "SIGHUP", "SIGPIPE", "SIGBUS"])
    } finally { remove() }
    expect(signals.eventNames()).toEqual([])
  })
}

test("signal registration failure is propagated and partially installed listeners are removed", () => {
  const signals = new EventEmitter()
  const failure = new Error("registration failed")
  const host = {
    on: (signal: string, handler: () => void) => {
      if (signal === "SIGBREAK") throw failure
      return signals.on(signal, handler)
    },
    off: (signal: string, handler: () => void) => signals.off(signal, handler),
  }
  let remove: (() => void) | undefined
  try {
    expect(() => { remove = installTuiSignals(async () => {}, () => {}, "win32", host) }).toThrow(failure)
    expect(signals.eventNames()).toEqual([])
  } finally { remove?.() }
})

test("setup failure restores despite no renderer being returned and preserves primary", async () => {
  const primary = new Error("setup primary")
  const h = harness({ setupError: primary, restoreError: new Error("restore secondary") })
  await expect(createCursorRenderer(h.create, h.capture)).rejects.toBe(primary)
  expect(h.events).toEqual(["capture", "create", "native-destroy", "restore"])
})

test("capture failure prevents renderer creation", async () => {
  const h = harness()
  await expect(createCursorRenderer(h.create, async () => { throw new Error("capture failed") })).rejects.toThrow("capture failed")
  expect(h.events).toEqual([])
})

test("selftest render exception still restores while preserving the primary error", async () => {
  const primary = new Error("render primary")
  const h = harness({ restoreError: new Error("restore secondary") })
  await expect(runSelftest({
    captureCursor: h.capture,
    createRenderer: h.create,
    mount: async () => { throw primary },
    wait: async () => {}, exitMs: 0, emit: () => {},
  })).rejects.toBe(primary)
  expect(h.events.slice(-1)).toEqual(["restore"])
})

test("duplicate destroy and completion callbacks cannot restore twice", async () => {
  const h = harness()
  const lease = await createCursorRenderer(h.create, h.capture)
  await Promise.all([lease.destroy(), lease.destroy()])
  h.complete()
  expect(h.events.filter(e => e === "restore")).toHaveLength(1)
  expect(h.events.filter(e => e === "destroy")).toHaveLength(1)
})

for (const operation of ["setup", "destroy"] as const) {
  test(`Windows ${operation} failure waits for the real callback before deadline and preserves primary`, async () => {
    const primary = new Error(`${operation} primary`)
    const h = harness({ deferred: true, restoreError: operation === "setup" ? new Error("restore secondary") : undefined,
      ...(operation === "setup" ? { setupError: primary } : { destroyError: primary }) })
    const grace = manualExceptionalWait()
    let pending: Promise<unknown>
    let lease: Awaited<ReturnType<typeof createCursorRenderer>> | undefined
    if (operation === "setup") pending = createCursorRenderer(h.create, h.capture, "win32", grace.wait)
    else {
      lease = await createCursorRenderer(h.create, h.capture, "win32", grace.wait)
      pending = lease.destroy()
      expect(pending).toBe(lease.destroy())
    }
    let finished = false
    let failure: unknown
    const result = pending.then(() => { finished = true }, error => { finished = true; failure = error })
    try {
      await flushCallbacks()
      expect(h.events).not.toContain("restore")
      expect(finished).toBe(false)
      expect(grace.calls()).toBe(1)
      expect(grace.nativeFinished()).toBe(false)
      if (operation === "setup") expect(h.events).toEqual(["capture", "create", "terminal-mutation"])
      h.complete()
      await result
      expect(failure).toBe(primary)
      expect(h.events.slice(-2)).toEqual(["native-destroy", "restore"])
      expect(grace.nativeFinished()).toBe(true)
      if (lease) await expect(lease.destroy()).rejects.toBe(primary)
      grace.expire()
      h.complete()
      expect(h.events.filter(e => e === "restore")).toHaveLength(1)
      expect(h.events.filter(e => e === "destroy")).toHaveLength(operation === "destroy" ? 1 : 0)
    } finally { grace.expire(); h.complete(); await result }
  })

  for (const callback of ["never", "late"] as const) {
    test(`Windows ${operation} failure with ${callback} callback falls back only after deadline and stays failed`, async () => {
      const primary = new Error(`${operation} primary`)
      const h = harness({ deferred: true, restoreError: callback === "late" ? new Error("restore secondary") : undefined,
        ...(operation === "setup" ? { setupError: primary } : { destroyError: primary }) })
      const grace = manualExceptionalWait()
      let pending: Promise<unknown>
      let shutdown: ReturnType<typeof createTuiShutdown> | undefined
      if (operation === "setup") pending = createCursorRenderer(h.create, h.capture, "win32", grace.wait)
      else {
        const lease = await createCursorRenderer(h.create, h.capture, "win32", grace.wait)
        shutdown = createTuiShutdown(h.source, lease.destroy, code => { h.events.push(`exit-${code}`) })
        pending = shutdown("ctrl_c_forced")
        expect(pending).toBe(shutdown("quit"))
      }
      let finished = false
      let failure: unknown
      const result = pending.then(() => { finished = true }, error => { finished = true; failure = error })
      try {
        await flushCallbacks()
        expect(h.events).not.toContain("restore")
        expect(finished).toBe(false)
        expect(grace.calls()).toBe(1)
        grace.expire()
        await result
        expect(failure).toBe(primary)
        expect(h.events.slice(-1)).toEqual(["restore"])
        expect(grace.nativeFinished()).toBe(false) // fallback is NOT native completion
        if (callback === "late") {
          h.complete()
          h.complete()
          await flushCallbacks()
          expect(grace.nativeFinished()).toBe(true)
          expect(h.events.slice(-1)).toEqual(["native-destroy"])
        }
        if (shutdown) await expect(shutdown("ctrl_c_forced")).rejects.toBe(primary)
        expect(h.events).not.toContain("exit-130")
        expect(h.events.filter(e => e === "restore")).toHaveLength(1)
        expect(h.events.filter(e => e === "destroy")).toHaveLength(operation === "destroy" ? 1 : 0)
      } finally { grace.expire(); await result }
    })
  }
}

test("Windows normal deferred destruction has no exceptional wait or deadline", async () => {
  const h = harness({ deferred: true })
  const grace = manualExceptionalWait()
  const lease = await createCursorRenderer(h.create, h.capture, "win32", grace.wait)
  const pending = lease.destroy()
  await flushCallbacks()
  expect(grace.calls()).toBe(0)
  expect(h.events).not.toContain("restore")
  h.complete()
  await pending
  expect(grace.calls()).toBe(0)
  expect(h.events.slice(-2)).toEqual(["native-destroy", "restore"])
})

for (const platform of ["darwin", "linux"]) {
  for (const operation of ["setup", "destroy"] as const) {
    test(`${platform} ${operation} error remains immediate without a native callback or deadline`, async () => {
      const primary = new Error(`${operation} primary`)
      const h = harness({ deferred: true, restoreError: new Error("restore secondary"),
        ...(operation === "setup" ? { setupError: primary } : { destroyError: primary }) })
      const grace = manualExceptionalWait()
      if (operation === "setup") await expect(createCursorRenderer(h.create, h.capture, platform, grace.wait)).rejects.toBe(primary)
      else {
        const lease = await createCursorRenderer(h.create, h.capture, platform, grace.wait)
        await expect(lease.destroy()).rejects.toBe(primary)
        await expect(lease.destroy()).rejects.toBe(primary)
      }
      expect(grace.calls()).toBe(0)
      expect(h.events.slice(-1)).toEqual(["restore"])
      expect(h.events).not.toContain("native-destroy")
      h.complete()
      expect(h.events.filter(e => e === "restore")).toHaveLength(1)
    })
  }
}

test("restore failure persists across duplicate shutdown and prevents forced success exit", async () => {
  const failure = new Error("restore failed")
  const h = harness({ restoreError: failure })
  const lease = await createCursorRenderer(h.create, h.capture)
  const shutdown = createTuiShutdown(h.source, lease.destroy, code => { h.events.push(`exit-${code}`) })
  await expect(Promise.resolve().then(() => shutdown("ctrl_c_forced"))).rejects.toBe(failure)
  await expect(Promise.resolve().then(() => shutdown("quit"))).rejects.toBe(failure)
  expect(h.events).not.toContain("exit-130")
  expect(h.events.filter(e => e === "restore")).toHaveLength(1)
})

test("public render error event fails selftest and restores without a raw diagnostic", async () => {
  const h = harness()
  const primary = new Error("render event primary")
  const events = new EventEmitter()
  const pending = runSelftest({
    captureCursor: h.capture,
    createRenderer: async onDestroy => Object.assign(events, await h.create(onDestroy)),
    mount: async () => { events.emit("render:error", { error: primary }) },
    wait: async () => {}, exitMs: 0, emit: () => {},
  })
  await expect(pending).rejects.toBe(primary)
  expect(h.events.slice(-1)).toEqual(["restore"])
})

test("render exception has priority even when quit restoration already failed", async () => {
  const primary = new Error("render primary")
  const h = harness({ restoreError: new Error("restore secondary") })
  await expect(runSelftest({
    captureCursor: h.capture, createRenderer: h.create,
    mount: async (_renderer, onQuit) => {
      onQuit("quit")
      await new Promise<void>(resolve => setImmediate(resolve))
      throw primary
    },
    wait: async () => {}, exitMs: 0, emit: () => {},
  })).rejects.toBe(primary)
  expect(h.events.filter(e => e === "restore")).toHaveLength(1)
})

test("successful selftest rendering cannot mask a failed restore", async () => {
  const failure = new Error("restore failed")
  const h = harness({ restoreError: failure })
  await expect(runSelftest({
    captureCursor: h.capture, createRenderer: h.create,
    mount: async () => {}, wait: async () => {}, exitMs: 0, emit: () => {},
  })).rejects.toBe(failure)
})

test("signal during renderer setup restores after creation without mounting", async () => {
  const h = harness()
  let release!: () => void
  const barrier = new Promise<void>(resolve => { release = resolve })
  const pending = runSelftest({
    captureCursor: h.capture,
    createRenderer: async onDestroy => { await barrier; return h.create(onDestroy) },
    mount: async () => { h.events.push("mount") },
    wait: async () => {}, exitMs: 0, emit: () => {},
  })
  await Promise.resolve()
  process.emit("SIGTERM")
  release()
  await pending
  expect(h.events).toEqual(["capture", "create", "destroy", "native-destroy", "restore"])
})

test("control-only selftest never captures or creates a renderer", () => {
  const result = spawnSync(process.execPath, ["apps/tui/src/main.ts"], {
    cwd: process.cwd(), timeout: 15000,
    env: { PATH: process.env.PATH, ROUTER_TUI_CONTROL_SELFTEST: "1" },
  })
  expect(result.status).toBe(1)
  expect(result.stdout.length).toBe(0)
  expect(result.stderr.length).toBe(0)
}, 30000)

test("pinned real renderer onDestroy restores after an in-frame destroy returns", async () => {
  const events: string[] = []
  let setup!: TestRendererSetup
  const lease = await createCursorRenderer(async onDestroy => {
    setup = await createTestRenderer({ width: 80, height: 24, onDestroy: () => {
      events.push("native-destroy")
      onDestroy()
    } })
    return setup.renderer
  }, async () => () => { events.push("restore") })
  setup.renderer.addPostProcessFn(() => {
    events.push("frame")
    void setup.renderer.destroy()
    events.push("destroy-return")
  })
  await setup.renderOnce()
  await lease.destroy()
  expect(events).toEqual(["frame", "destroy-return", "native-destroy", "restore"])
})

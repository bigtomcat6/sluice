import { describe, expect, test } from "bun:test"
import { AuthError, fetchSnapshot, HttpError, type FetchLike, type HttpResponse } from "../api/client"
import { ApiVersionError, CompatibilityError, DecodeError, checkCoreBuild, decodeSnapshot } from "../api/decode"
import { SseFrameParser, SseOverflowError, streamSnapshots } from "../api/events"
import type { CoreBuild, Snapshot } from "../api/schema"
import { createConnectionController, retryDelay, STALE_AFTER_MS, type TimerHandle } from "./connection"
import { applySnapshot, CORE_START_COMMAND, emptyState, type ConnectionState } from "./store"
import { FIXTURE_EPOCH, snapshot, configuredSnapshot } from "./test-fixtures"
import {
  ControlWaitError,
  DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS,
  DEFAULT_CONTROL_URL,
  emitControlSelftest,
  MAX_CONTROL_SELFTEST_TIMEOUT_MS,
  resolveControlSelftestTimeout,
  resolveControlUrl,
  runControlSelftest,
  waitForConnected,
  type AppSource,
} from "../app"

const OTHER_EPOCH = "11111111-1111-4111-8111-111111111111"
const TOKEN = "TEST_ONLY_TOKEN_SENTINEL"
const BASE_URL = "http://127.0.0.1:9999"
const encoder = new TextEncoder()

describe("API2 connection", () => {
  const release = { version: "release-api2", commit: "a".repeat(40) }
  const valid = () => ({ ...configuredSnapshot(), core_build: release })
  test("legacy mode with padding REST acceptance opens SSE without changing control source", async () => {
    const raw = { ...snapshot(FIXTURE_EPOCH, "1"), core_build: release }
    raw.settings.data_addr = "127.0.0.1:8787"; raw.settings.control_addr = "127.0.0.1:8788"
    const timers = new FakeTimers(), live = controlledBody(), paths: string[] = []
    const controller = controllerFor(timers, async (url, init) => {
      paths.push(url)
      expect(init.headers.authorization).toBe(`Bearer ${TOKEN}`)
      return url.endsWith("/snapshot") ? jsonResponse(raw) : { status: 200, ok: true, body: live.stream }
    }, TOKEN, release)
    controller.start(); await flush()
    expect(controller.state().phase).toBe("connected")
    expect(controller.state().snapshot?.settings).toEqual(raw.settings)
    expect(paths).toEqual([BASE_URL + "/api/v2/snapshot", BASE_URL + "/api/v2/events"])
    live.push(`event: snapshot\ndata: ${JSON.stringify({ ...raw, sequence: "2" })}\n\n`)
    await flush()
    expect(controller.state().sequence).toBe("2")
    expect(controller.state().snapshot?.settings.data_addr).toBe("127.0.0.1:8787")
    controller.disconnect(); await flush(); expect(timers.pending()).toBe(0)
  })
  test("real configured REST acceptance opens SSE and accepts an updated epoch", async () => {
    const timers = new FakeTimers(), live = controlledBody(), paths: string[] = []
    const fetchLike: FetchLike = async (url, init) => {
      paths.push(url)
      expect(init.method).toBe("GET")
      expect(init.headers.authorization).toBe(`Bearer ${TOKEN}`)
      return url.endsWith("/snapshot") ? jsonResponse(valid()) : { status: 200, ok: true, body: live.stream }
    }
    const controller = controllerFor(timers, fetchLike, TOKEN, release)
    controller.start(); await flush()
    expect(controller.state().phase).toBe("connected")
    expect(controller.state().snapshot?.endpoints[0]?.id).toBe("deepseek")
    expect(paths).toEqual([BASE_URL + "/api/v2/snapshot", BASE_URL + "/api/v2/events"])
    live.push(`event: snapshot\ndata: ${JSON.stringify({ ...valid(), server_epoch: OTHER_EPOCH, sequence: "2" })}\n\n`)
    await flush()
    expect(controller.state().serverEpoch).toBe(OTHER_EPOCH)
    expect(controller.state().sequence).toBe("2")
    const exposed = controller.state().snapshot!
    exposed.endpoints[0]!.default = "PRIVATE_MUTATION"
    expect(controller.state().snapshot?.endpoints[0]?.default).toBe("a")
    controller.disconnect(); await flush(); expect(timers.pending()).toBe(0)
  })

  for (const phase of ["REST", "SSE"] as const) {
    for (const kind of ["404", "405", "major1", "missingmajor", "missingconfigured", "missingregistry", "build"] as const) {
      test(`${phase} ${kind} stops retries, cancels readers and clears current epoch after 60s`, async () => {
        const timers = new FakeTimers(); let calls = 0, cancelled = 0
        const raw: Record<string, unknown> = { ...valid() }
        if (kind === "major1") raw.api_version = 1
        if (kind === "missingmajor") delete raw.api_version
        if (kind === "missingconfigured") delete raw.endpoints
        if (kind === "missingregistry") delete raw.providers
        if (kind === "build") raw.core_build = { ...release, commit: "other" }
        const body = new ReadableStream<Uint8Array>({ start(c) { if (phase === "SSE" && !["404", "405"].includes(kind)) c.enqueue(encoder.encode(`event: snapshot\ndata: ${JSON.stringify(raw)}\n\n`)) }, cancel() { cancelled++ } })
        const fetchLike: FetchLike = async (url) => {
          calls++
          if (phase === "SSE" && url.endsWith("/snapshot")) return jsonResponse(valid())
          if (kind === "404" || kind === "405") return { status: Number(kind), ok: false, body }
          return phase === "REST" ? jsonResponse(raw) : { status: 200, ok: true, body }
        }
        const controller = controllerFor(timers, fetchLike, TOKEN, release)
        controller.start(); await flush()
        expect(controller.state().phase).toBe("incompatible")
        expect(controller.state().snapshot).toBeNull()
        expect(controller.state().serverEpoch).toBeNull()
        expect(controller.state().sequence).toBeNull()
        expect(timers.pending()).toBe(0)
        if (phase === "SSE" || kind === "404" || kind === "405") expect(cancelled).toBe(1)
        await timers.advance(60000)
        expect(calls).toBe(phase === "REST" ? 1 : 2)
        expect(timers.pending()).toBe(0)
      })
    }
  }
})

describe("registry contract", () => {
  const release = { version: "0.1.0-registry-readonly", commit: "a".repeat(40) }
  test("published client stops for an empty or missing build identity", async () => {
    for (const build of [{ version: "", commit: release.commit }, { version: release.version }]) {
      const timers = new FakeTimers(); let calls = 0
      const controller = controllerFor(timers, async () => { calls++; return jsonResponse(rawSnapshot({ core_build: build })) }, TOKEN, release)
      controller.start(); await flush()
      expect(controller.state().phase).toBe("incompatible")
      expect(timers.pending()).toBe(0)
      await timers.advance(60000); expect(calls).toBe(1)
    }
  })
  test("build check distinguishes development from a release match", () => {
    expect(checkCoreBuild(release, release)).toBe("match")
    expect(checkCoreBuild(release, { version: "dev", commit: "none" })).toBe("unverified")
    expect(() => checkCoreBuild({ version: "dev", commit: "none" }, release)).toThrow(CompatibilityError)
  })
  test("every new known field is required and has a strict type", () => {
    const raw = rawSnapshot()
    const visit = (value: unknown) => {
      if (Array.isArray(value)) { for (const row of value) visit(row); return }
      if (typeof value !== "object" || value === null) return
      const o = value as Record<string, unknown>
      for (const [key, original] of Object.entries(o)) {
        delete o[key]; expect(() => decodeSnapshot(raw)).toThrow(DecodeError); o[key] = original
        o[key] = {}; expect(() => decodeSnapshot(raw)).toThrow(DecodeError); o[key] = original
        visit(original)
      }
      o.additive_unknown = "UNKNOWN_NESTED_SENTINEL"
      expect(JSON.stringify(decodeSnapshot(raw))).not.toContain("UNKNOWN_NESTED_SENTINEL")
      delete o.additive_unknown
    }
    visit(raw.core_build); visit(raw.providers); visit(raw.endpoints)
  })
  test("required display names cannot be empty", () => {
    for (const key of ["name", "model"] as const) {
      const raw = snapshot(FIXTURE_EPOCH, "1"); if (key==="name") raw.providers[0]!.name=""; else raw.providers[0]!.models[0]!.id=""
      expect(() => decodeSnapshot(raw)).toThrow(DecodeError)
    }
  })
  for (const mismatch of ["version", "commit", "legacy"] as const) {
    test(`REST ${mismatch} stops retries with no current snapshot`, async () => {
      const timers = new FakeTimers(); let calls = 0
      const raw = rawSnapshot({ core_build: { ...release, ...(mismatch === "version" ? { version: "other" } : mismatch === "commit" ? { commit: "b".repeat(40) } : {}) } })
      if (mismatch === "legacy") delete raw.core_build
      const controller = controllerFor(timers, async () => { calls++; return jsonResponse(raw) }, TOKEN, release)
      controller.start(); await flush()
      expect(controller.state().phase).toBe("incompatible")
      expect(controller.state().snapshot).toBeNull()
      expect(timers.pending()).toBe(0)
      await timers.advance(60000); expect(calls).toBe(1)
    })
    test(`SSE ${mismatch} cancels reader, clears previous epoch and stops retries`, async () => {
      const timers = new FakeTimers(); let calls = 0; let canceled = 0
      const raw = rawSnapshot({ sequence: "2", server_epoch: OTHER_EPOCH, core_build: { ...release, ...(mismatch === "version" ? { version: "other" } : mismatch === "commit" ? { commit: "b".repeat(40) } : {}) } })
      if (mismatch === "legacy") delete raw.providers
      const body = new ReadableStream<Uint8Array>({
        start(c) { c.enqueue(encoder.encode(`event: snapshot\ndata: ${JSON.stringify(raw)}\n\n`)) },
        cancel() { canceled++ },
      })
      const fetchLike: FetchLike = async (url) => { calls++; return url.endsWith("/snapshot") ? jsonResponse(rawSnapshot({ core_build: release })) : { status: 200, ok: true, body, json: async () => ({}) } }
      const controller = controllerFor(timers, fetchLike, TOKEN, release)
      controller.start(); await flush()
      expect(controller.state().phase).toBe("incompatible")
      expect(controller.state().snapshot).toBeNull()
      expect(controller.state().serverEpoch).toBeNull()
      expect(timers.pending()).toBe(0)
      expect(canceled).toBe(1)
      await timers.advance(60000); expect(calls).toBe(2)
    })
  }
  test("matching REST and SSE remain connected and clone exposures", async () => {
    const timers = new FakeTimers(); const live = controlledBody()
    const fetchLike: FetchLike = async (url) => url.endsWith("/snapshot") ? jsonResponse(rawSnapshot({ core_build: release })) : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike, TOKEN, release)
    controller.start(); await flush()
    expect(controller.state().phase).toBe("connected")
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ core_build: release, sequence: "2" }))}\n\n`)
    await flush(); expect(controller.state().sequence).toBe("2")
    const exposed = controller.state().snapshot!
    exposed.endpoints[0]!.default = "MUTATED"
    exposed.providers[0]!.name = "MUTATED"
    exposed.providers[0]!.credential_source = "MUTATED"
    exposed.providers[0]!.models[0]!.id = "MUTATED"
    exposed.endpoints[0]!.upstreams[0]!.model = "MUTATED"
    exposed.core_build.commit = "MUTATED"
    expect(JSON.stringify(controller.state().snapshot)).not.toContain("MUTATED")
    controller.disconnect(); expect(timers.pending()).toBe(0)
  })
  test("Unicode byte boundary, generation and unavailable envelope are strict", () => {
    const malformed = snapshot(FIXTURE_EPOCH, "1")
    malformed.providers[0]!.name = "\ud800"
    expect(() => decodeSnapshot(malformed)).toThrow(DecodeError)
    malformed.providers[0]!.name = "\ud83d\ude00"
    expect(decodeSnapshot(malformed).providers[0]!.name).toBe("😀")
    const good = snapshot(FIXTURE_EPOCH, "1")
    good.providers[0]!.name = "界".repeat(85) + "a"
    expect(decodeSnapshot(good).providers[0]!.name).toBe("界".repeat(85) + "a")
    good.providers[0]!.name += "a"
    expect(() => decodeSnapshot(good)).toThrow(DecodeError)
    for (const generation of ["0", "01", "-1", "9223372036854775808", "1.0"]) {
      const raw = snapshot(FIXTURE_EPOCH, "1"); raw.selections[0]!.generation = generation
      expect(() => decodeSnapshot(raw)).toThrow(DecodeError)
    }
    const raw = snapshot(FIXTURE_EPOCH, "1"); raw.data_state="unavailable"
    expect(() => decodeSnapshot(raw)).toThrow(DecodeError)
    raw.counts = { sessions_total: null, requests_retained_total: null }; raw.usage_today_utc = null
    expect(decodeSnapshot(raw).data_state).toBe("unavailable")
    expect(decodeSnapshot(raw).status.ready).toBe(true)
  })
  test("legacy Core api=1 stops instead of reconnecting", async () => {
    const timers = new FakeTimers(); let calls = 0
    const raw = rawSnapshot(); delete raw.providers
    const controller = controllerFor(timers, async () => { calls++; return jsonResponse(raw) })
    controller.start(); await flush()
    expect(controller.state().phase).toBe("incompatible")
    expect(controller.state().snapshot).toBeNull()
    expect(timers.pending()).toBe(0)
    await timers.advance(60000); expect(calls).toBe(1)
  })
  test("required build section is not synthesized", () => {
    const raw = rawSnapshot(); delete raw.core_build
    expect(() => decodeSnapshot(raw)).toThrow()
  })
  test("registry records are cloned and frozen in typed state", () => {
    const input = snapshot(FIXTURE_EPOCH, "1")
    const state = applySnapshot(emptyState(), input)
    input.endpoints[0]!.default = "MUTATED"
    input.core_build.version = "MUTATED"
    expect(state.snapshot?.endpoints[0]?.default).toBe("a")
    expect(state.snapshot?.core_build.version).toBe("dev")
    expect(Object.isFrozen(state.snapshot?.endpoints[0])).toBe(true)
    expect(Object.isFrozen(state.snapshot?.endpoints)).toBe(true)
  })
  test("unknown root and nested fields are not retained", () => {
    const raw = rawSnapshot(); raw.unknown = "UNKNOWN_REFERENCE_SENTINEL"
    ;(raw.providers as Record<string, unknown>[])[0]!.unknown = "UNKNOWN_REFERENCE_SENTINEL"
    const decoded = decodeSnapshot(raw)
    expect(decoded.endpoints).toHaveLength(1)
    expect(JSON.stringify(decoded)).not.toContain("UNKNOWN_REFERENCE_SENTINEL")
  })
})

function flush(): Promise<void> {
  return new Promise((resolve) => setTimeout(resolve, 0))
}

function rawSnapshot(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  const base = JSON.parse(JSON.stringify(snapshot(FIXTURE_EPOCH, "1"))) as Record<string, unknown>
  return { ...base, ...overrides }
}

function rawWith(mutate: (raw: Record<string, unknown>) => void): Record<string, unknown> {
  const raw = rawSnapshot()
  mutate(raw)
  return raw
}

function jsonResponse(body: unknown, status = 200): HttpResponse {
  return {
    status,
    ok: status >= 200 && status < 300,
    body: sseBody(JSON.stringify(body)),
  }
}

function emptyResponse(status: number): HttpResponse {
  return { status, ok: status >= 200 && status < 300, body: null, json: async () => ({}) }
}

function sseBody(text: string): ReadableStream<Uint8Array> {
  return new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(encoder.encode(text))
      controller.close()
    },
  })
}

function controlledBody(): {
  stream: ReadableStream<Uint8Array>
  push: (text: string) => void
  error: (error: unknown) => void
} {
  let controller!: ReadableStreamDefaultController<Uint8Array>
  const stream = new ReadableStream<Uint8Array>({
    start(next) {
      controller = next
    },
  })
  return {
    stream,
    push: (text) => controller.enqueue(encoder.encode(text)),
    error: (error) => controller.error(error),
  }
}

function openBody(onCancel?: () => void): ReadableStream<Uint8Array> {
  return new ReadableStream<Uint8Array>({
    cancel() {
      onCancel?.()
    },
  })
}

function cancellableBody(onCancel: () => void): ReadableStream<Uint8Array> {
  return new ReadableStream<Uint8Array>({
    cancel() {
      onCancel()
    },
  })
}

class FakeTimers {
  time = 0
  private seq = 0
  private jobs = new Map<number, { at: number; fn: () => void }>()

  now = (): number => this.time

  setTimer = (fn: () => void, ms: number): TimerHandle => {
    const id = ++this.seq
    this.jobs.set(id, { at: this.time + ms, fn })
    return id as unknown as TimerHandle
  }

  clearTimer = (handle: TimerHandle): void => {
    this.jobs.delete(handle as unknown as number)
  }

  pending(): number {
    return this.jobs.size
  }

  async advance(ms: number): Promise<void> {
    this.time += ms
    for (;;) {
      let dueId: number | null = null
      let dueAt = Number.POSITIVE_INFINITY
      for (const [id, job] of this.jobs) {
        if (job.at <= this.time && job.at < dueAt) {
          dueId = id
          dueAt = job.at
        }
      }
      if (dueId === null) break
      const job = this.jobs.get(dueId)!
      this.jobs.delete(dueId)
      job.fn()
      await flush()
    }
  }
}

function controllerFor(timers: FakeTimers, fetchLike: FetchLike, token = TOKEN, expectedBuild?: CoreBuild) {
  return createConnectionController({
    baseUrl: BASE_URL,
    token,
    expectedBuild,
    fetch: fetchLike,
    now: timers.now,
    setTimer: timers.setTimer,
    clearTimer: timers.clearTimer,
    random: () => 0,
  })
}

function decodeError(raw: unknown): DecodeError {
  try {
    decodeSnapshot(raw)
  } catch (error) {
    expect(error).toBeInstanceOf(DecodeError)
    return error as DecodeError
  }
  throw new Error("expected decodeSnapshot to throw")
}

async function captureError(promise: Promise<unknown>): Promise<Error> {
  try {
    await promise
  } catch (error) {
    return error as Error
  }
  throw new Error("expected the promise to reject")
}

describe("store reducer", () => {
  test("new server epoch resets sequence tracking", () => {
    const a = applySnapshot(emptyState(), snapshot("old", "100"))
    const b = applySnapshot(a, snapshot("new", "1"))
    expect(b.snapshot?.server_epoch).toBe("new")
    expect(b.snapshot?.sequence).toBe("1")
  })

  test("empty state starts Connecting with no snapshot", () => {
    const state = emptyState()
    expect(state.phase).toBe("connecting")
    expect(state.snapshot).toBeNull()
    expect(state.serverEpoch).toBeNull()
    expect(state.sequence).toBeNull()
    expect(state.stale).toBe(false)
  })

  test("same epoch accepts only a strictly greater sequence", () => {
    const state = applySnapshot(emptyState(), snapshot(FIXTURE_EPOCH, "100"), 10)
    expect(applySnapshot(state, snapshot(FIXTURE_EPOCH, "99"), 11)).toBe(state)
    expect(applySnapshot(state, snapshot(FIXTURE_EPOCH, "100"), 12)).toBe(state)
    const newer = applySnapshot(state, snapshot(FIXTURE_EPOCH, "101"), 13)
    expect(newer.snapshot?.sequence).toBe("101")
    expect(newer.lastSnapshotAt).toBe(13)
    expect(newer.phase).toBe("connected")
  })

  test("compares sequences beyond Number.MAX_SAFE_INTEGER as BigInt", () => {
    const state = applySnapshot(emptyState(), snapshot(FIXTURE_EPOCH, "9007199254740993"), 1)
    const bigger = applySnapshot(state, snapshot(FIXTURE_EPOCH, "9007199254740994"), 2)
    expect(bigger.snapshot?.sequence).toBe("9007199254740994")
  })

  test("different epoch resets even when the sequence is lower", () => {
    const a = applySnapshot(emptyState(), snapshot(OTHER_EPOCH, "100"))
    const b = applySnapshot(a, snapshot(FIXTURE_EPOCH, "1"))
    expect(b.snapshot?.server_epoch).toBe(FIXTURE_EPOCH)
    expect(b.snapshot?.sequence).toBe("1")
  })

  test("accepting a snapshot clears stale and error state", () => {
    const stale = { ...emptyState(), serverEpoch: FIXTURE_EPOCH, sequence: "1", stale: true, error: "x" }
    const next = applySnapshot(stale, snapshot(FIXTURE_EPOCH, "2"), 5)
    expect(next.phase).toBe("connected")
    expect(next.stale).toBe(false)
    expect(next.error).toBeNull()
    expect(next.startHint).toBeNull()
  })

  test("ingestion clones the snapshot so caller mutation cannot affect internal state", () => {
    const input = snapshot(FIXTURE_EPOCH, "1")
    const state = applySnapshot(emptyState(), input, 1)
    input.sequence = "999"
    input.status.ready = false
    input.providers[0]!.id = "mutated"
    input.providers[0]!.models.push({id:"mutated",context_limit:1,output_limit:1})
    input.counts.sessions_total = 42
    expect(state.snapshot?.sequence).toBe("1")
    expect(state.snapshot?.status.ready).toBe(true)
    expect(state.snapshot?.providers[0]!.id).toBe("a")
    expect(state.snapshot?.providers[0]!.models).toHaveLength(1)
    expect(state.snapshot?.counts.sessions_total).toBe(0)
    expect(state.sequence).toBe("1")
  })

  test("the stored snapshot and its nested structures are frozen", () => {
    const state = applySnapshot(emptyState(), snapshot(FIXTURE_EPOCH, "1"), 1)
    expect(Object.isFrozen(state.snapshot)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.status)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.settings)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.providers[0]!.models)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.providers[0]!.models[0])).toBe(true)
    expect(Object.isFrozen(state.snapshot!.sessions)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.recent_requests)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.usage_today_utc)).toBe(true)
    expect(Object.isFrozen(state.snapshot!.usage_today_utc!.providers)).toBe(true)
  })
})

describe("snapshot decoder", () => {
  test("decodes a complete valid snapshot", () => {
    const decoded = decodeSnapshot(rawSnapshot())
    expect(decoded.api_version).toBe(2)
    expect(decoded.server_epoch).toBe(FIXTURE_EPOCH)
    expect(decoded.sequence).toBe("1")
    expect(decoded.status.ready).toBe(true)
  })

  test("rejects a different API major as ApiVersionError", () => {
    expect(() => decodeSnapshot(rawSnapshot({ api_version: 1 }))).toThrow(ApiVersionError)
    expect(decodeError(rawSnapshot({ api_version: 1 })).reason).toBe("api_version_incompatible")
  })

  test("rejects a non-integer api_version", () => {
    expect(decodeError(rawSnapshot({ api_version: "1" })).reason).toBe("invalid_number")
  })

  test("rejects a missing required field", () => {
    expect(decodeError(rawWith((raw) => delete raw.config_revision)).reason).toBe("missing_field")
  })

  test("rejects a missing nested field", () => {
    const raw = rawWith((value) => {
      delete (value.status as Record<string, unknown>).ready
    })
    expect(decodeError(raw).reason).toBe("missing_field")
  })

  test("rejects an unknown display enum", () => {
    expect(decodeError(rawSnapshot({ data_state: "surprise" })).reason).toBe("invalid_enum")
    const badBand = rawWith((raw) => {
      ;(raw.providers as Record<string, unknown>[])[0]!.api = "private"
    })
    expect(decodeError(badBand).reason).toBe("invalid_enum")
  })

  test("rejects unknown nested enums", () => {
    const raw = rawWith((value) => {
      const list = value.providers as Record<string, unknown>[]
      list[0]!.credential_source = "trusted"
    })
    expect(decodeError(raw).reason).toBe("invalid_enum")
    const usage = rawWith((value) => {
      value.recent_requests = [rawRequest()]
      ;((value.recent_requests as Record<string, unknown>[])[0]!.usage as Record<string, unknown>).state = "maybe"
    })
    expect(decodeError(usage).reason).toBe("invalid_enum")
  })

  test("accepts nullable usage_today_utc and nullable nested usage", () => {
    const raw = rawWith((value) => {
      value.usage_today_utc = null
      value.recent_requests = [rawRequest()]
    })
    const decoded = decodeSnapshot(raw)
    expect(decoded.usage_today_utc).toBeNull()
    expect(decoded.recent_requests[0]!.usage.prompt_tokens).toBeNull()
    expect(decoded.recent_requests[0]!.usage.state).toBeNull()
  })

  test("accepts a sequence beyond the JS safe integer as a string", () => {
    const decoded = decodeSnapshot(rawSnapshot({ sequence: "9007199254740993" }))
    expect(decoded.sequence).toBe("9007199254740993")
  })

  test("rejects non-canonical sequences", () => {
    for (const sequence of ["01", "-1", "1.0", "1e3", " 1", "+1", ""]) {
      expect(decodeError(rawSnapshot({ sequence })).reason).toBe("invalid_sequence")
    }
  })

  test("rejects a malformed epoch", () => {
    expect(decodeError(rawSnapshot({ server_epoch: "not-a-uuid" })).reason).toBe("invalid_epoch")
  })

  test("rejects non-UTC timestamps", () => {
    expect(decodeError(rawSnapshot({ generated_at: "2026-09-21T00:00:00+00:00" })).reason).toBe(
      "invalid_timestamp",
    )
    const raw = rawWith((value) => {
      value.recent_requests = [rawRequest({ started_at: "not-a-time" })]
    })
    expect(decodeError(raw).reason).toBe("invalid_timestamp")
  })

  test("requires a real UTC RFC3339 next_boundary_at", () => {
    const empty = rawWith((raw) => {
      ;(raw.selections as Record<string, unknown>[])[0]!.selected_at = ""
    })
    expect(decodeError(empty).reason).toBe("invalid_timestamp")
    const bad = rawWith((raw) => {
      ;(raw.selections as Record<string, unknown>[])[0]!.selected_at = "later"
    })
    expect(decodeError(bad).reason).toBe("invalid_timestamp")
  })

  test("semantically validates UTC RFC3339 calendar and time components", () => {
    const good = [
      "2024-02-29T00:00:00Z",
      "2026-12-31T23:59:59Z",
      "2026-09-21T00:00:00.123456789Z",
    ]
    for (const generated_at of good) {
      expect(decodeSnapshot(rawSnapshot({ generated_at })).generated_at).toBe(generated_at)
    }
    const bad = [
      "2025-02-29T00:00:00Z",
      "2026-02-30T00:00:00Z",
      "2026-04-31T00:00:00Z",
      "2026-13-01T00:00:00Z",
      "2026-00-10T00:00:00Z",
      "2026-01-00T00:00:00Z",
      "2026-01-01T24:00:00Z",
      "2026-01-01T00:60:00Z",
      "2026-01-01T00:00:61Z",
      "2026-01-01T00:00:60Z",
      "2026-09-21T23:59:60Z",
      "2026-09-21T23:59:60.5Z",
      "2026-01-01T00:00:00.Z",
    ]
    for (const generated_at of bad) {
      expect(decodeError(rawSnapshot({ generated_at })).reason).toBe("invalid_timestamp")
    }
  })

  test("semantically validates nullable timestamps too", () => {
    const raw = rawWith((value) => {
      value.recent_requests = [rawRequest({ finished_at: "2026-02-30T00:00:00Z" })]
    })
    expect(decodeError(raw).reason).toBe("invalid_timestamp")
    const good = rawWith((value) => {
      value.recent_requests = [rawRequest({ finished_at: "2024-02-29T00:00:00.5Z" })]
    })
    expect(decodeSnapshot(good).recent_requests[0]!.finished_at).toBe("2024-02-29T00:00:00.5Z")
  })

  test("rejects unsafe integers instead of coercing them", () => {
    const required = rawWith((value) => {
      value.sessions = [rawSession({ provider: 2 ** 53 })]
    })
    expect(decodeError(required).reason).toBe("invalid_type")
    const nullable = rawWith((value) => {
      value.counts = { sessions_total: 2 ** 53, requests_retained_total: 0 }
    })
    expect(decodeError(nullable).reason).toBe("invalid_number")
    const float = rawWith((value) => {
      value.sessions = [rawSession({ inflight_requests: 1.5 })]
    })
    expect(decodeError(float).reason).toBe("invalid_number")
    const asString = rawWith((value) => {
      value.sessions = [rawSession({ inflight_requests: "2" })]
    })
    expect(decodeError(asString).reason).toBe("invalid_number")
  })

  test("rejects malformed token metrics and arrays", () => {
    const money = rawWith((value) => {
      value.recent_requests = [rawRequest({ ttft_ms: "$1" })]
    })
    expect(decodeError(money).reason).toBe("invalid_number")
    expect(decodeError(rawSnapshot({ sessions: {} })).reason).toBe("invalid_type")
    expect(decodeError(rawSnapshot({ recent_requests: "nope" })).reason).toBe("invalid_type")
    const item = rawWith((value) => {
      value.sessions = ["not an object"]
    })
    expect(decodeError(item).reason).toBe("invalid_type")
  })

  test("ignores unknown additive fields at every level", () => {
    const raw = rawWith((value) => {
      value.future_field = "ignored"
      ;(value.status as Record<string, unknown>).future_field = 1
      value.sessions = [rawSession({ future_field: true })]
      value.recent_requests = [rawRequest()]
    })
    const decoded = decodeSnapshot(raw)
    expect(decoded.sessions).toHaveLength(1)
    expect(decoded.recent_requests).toHaveLength(1)
    expect("future_field" in decoded).toBe(false)
  })
})

function rawSession(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    session_hash: "b".repeat(64),
    endpoint: "deepseek",
    provider: "a",
    created_at: "2026-09-21T00:00:00Z",
    last_activity_at: "2026-09-21T00:00:01Z",
    inflight_requests: 0,
    ...overrides,
  }
}

function rawRequest(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    request_id: "c".repeat(32),
    session_hash: "b".repeat(64),
    selection_generation: "1",
    endpoint: "deepseek",
    provider: "a",
    turn: "new_turn",
    upstream_model: "deepseek-v4.1-flash",
    decision: "new_session",
    started_at: "2026-09-21T00:00:00Z",
    dispatch_at: "2026-09-21T00:00:01Z",
    finished_at: null,
    first_byte_at: null,
    duration_ms: null,
    ttft_ms: null,
    upstream_status: null,
    status: "completed",
    error_code: null,
    commit_state: "no",
    usage: { prompt_tokens: null, cached_tokens: null, output_tokens: null, state: null },
    ...overrides,
  }
}

describe("SSE frame parser", () => {
  test("parses a simple LF frame", () => {
    const parser = new SseFrameParser()
    const frames = parser.feed("event: snapshot\ndata: hello\n\n")
    expect(frames).toEqual([{ event: "snapshot", data: "hello" }])
  })

  test("joins multiline data with LF and ignores comments", () => {
    const parser = new SseFrameParser()
    const frames = parser.feed(": keep-alive\nevent: snapshot\ndata: hello\ndata: world\n\n")
    expect(frames).toEqual([{ event: "snapshot", data: "hello\nworld" }])
  })

  test("parses CRLF frames and a CRLF split across chunks", () => {
    const parser = new SseFrameParser()
    const frames = [
      ...parser.feed("event: snapshot\r"),
      ...parser.feed("\ndata: hello\r\nda"),
      ...parser.feed("ta: world\r\n\r\n"),
    ]
    expect(frames).toEqual([{ event: "snapshot", data: "hello\nworld" }])
  })

  test("defaults the event to message and returns unknown events for the caller to ignore", () => {
    const parser = new SseFrameParser()
    expect(parser.feed("data: a\n\n")).toEqual([{ event: "message", data: "a" }])
    expect(parser.feed("event: heartbeat\ndata: {}\n\n")).toEqual([{ event: "heartbeat", data: "{}" }])
  })

  test("parses multiple frames from one chunk", () => {
    const parser = new SseFrameParser()
    expect(parser.feed("data: a\n\ndata: b\n\n")).toEqual([
      { event: "message", data: "a" },
      { event: "message", data: "b" },
    ])
  })

  test("bounds the frame size", () => {
    const parser = new SseFrameParser(16)
    expect(() => parser.feed(`data: ${"x".repeat(32)}`)).toThrow(SseOverflowError)
  })

  test("bounds pending frame bytes exactly for the partial buffer", () => {
    const parser = new SseFrameParser(4)
    expect(() => parser.feed("abcd")).not.toThrow()
    expect(() => parser.feed("e")).toThrow(SseOverflowError)
  })

  test("counts UTF-8 wire bytes, not UTF-16 code units", () => {
    const parser = new SseFrameParser(4)
    expect(() => parser.feed("😀")).not.toThrow() // 4 UTF-8 bytes, 2 code units
    expect(() => parser.feed("😀")).toThrow(SseOverflowError) // 8 UTF-8 bytes
  })

  test("bounds many short multiline data lines before dispatch", () => {
    const parser = new SseFrameParser(20)
    expect(() => parser.feed("data: a\ndata: b\n")).not.toThrow() // 8 + 8
    expect(() => parser.feed("data: c\n")).toThrow(SseOverflowError) // 16 + 8
  })

  test("resets the pending frame budget only after a blank-line dispatch", () => {
    const parser = new SseFrameParser(17)
    expect(parser.feed("data: a\ndata: b\n\n")).toEqual([{ event: "message", data: "a\nb" }])
    expect(() => parser.feed("data: c\ndata: d\n")).not.toThrow()
  })

  test("counts the terminating blank-line delimiter in the frame budget (LF)", () => {
    const exact = new SseFrameParser(9)
    expect(exact.feed("data: a\n\n")).toEqual([{ event: "message", data: "a" }])
    const over = new SseFrameParser(8)
    expect(() => over.feed("data: a\n\n")).toThrow(SseOverflowError)
  })

  test("counts the terminating CRLF delimiter in the frame budget", () => {
    const exact = new SseFrameParser(11)
    expect(exact.feed("data: a\r\n\r\n")).toEqual([{ event: "message", data: "a" }])
    const over = new SseFrameParser(10)
    expect(() => over.feed("data: a\r\n\r\n")).toThrow(SseOverflowError)
  })

  test("counts a CRLF delimiter split across chunks", () => {
    const exact = new SseFrameParser(11)
    const frames = [...exact.feed("data: a\r\n\r"), ...exact.feed("\n")]
    expect(frames).toEqual([{ event: "message", data: "a" }])
    const over = new SseFrameParser(10)
    expect(() => over.feed("data: a\r\n\r")).not.toThrow()
    expect(() => over.feed("\n")).toThrow(SseOverflowError)
  })

  test("counts multibyte data plus the delimiter", () => {
    const exact = new SseFrameParser(12)
    expect(exact.feed("data: 😀\n\n")).toEqual([{ event: "message", data: "😀" }])
    const over = new SseFrameParser(11)
    expect(() => over.feed("data: 😀\n\n")).toThrow(SseOverflowError)
  })

  test("counts the delimiter after many short lines", () => {
    const exact = new SseFrameParser(25)
    expect(exact.feed("data: a\ndata: b\ndata: c\n\n")).toEqual([
      { event: "message", data: "a\nb\nc" },
    ])
    const over = new SseFrameParser(24)
    expect(() => over.feed("data: a\ndata: b\ndata: c\n\n")).toThrow(SseOverflowError)
  })
})

describe("REST and SSE transport", () => {
  test("fetchSnapshot attaches the bearer header and decodes the body", async () => {
    const calls: { url: string; headers: Record<string, string> }[] = []
    const fetchLike: FetchLike = async (url, init) => {
      calls.push({ url, headers: init.headers })
      return jsonResponse(rawSnapshot())
    }
    const decoded = await fetchSnapshot({
      baseUrl: BASE_URL,
      token: TOKEN,
      fetch: fetchLike,
      signal: new AbortController().signal,
    })
    expect(calls[0]!.url).toBe(`${BASE_URL}/api/v2/snapshot`)
    expect(calls[0]!.headers.authorization).toBe(`Bearer ${TOKEN}`)
    expect(decoded.sequence).toBe("1")
  })

  test("fetchSnapshot maps 401/403 to AuthError and other failures to HttpError", async () => {
    await expect(
      fetchSnapshot({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => emptyResponse(401),
        signal: new AbortController().signal,
      }),
    ).rejects.toBeInstanceOf(AuthError)
    await expect(
      fetchSnapshot({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => emptyResponse(403),
        signal: new AbortController().signal,
      }),
    ).rejects.toBeInstanceOf(AuthError)
    const failure = fetchSnapshot({
      baseUrl: BASE_URL,
      token: TOKEN,
      fetch: async () => emptyResponse(503),
      signal: new AbortController().signal,
    })
    await expect(failure).rejects.toBeInstanceOf(HttpError)
  })

  test("fetchSnapshot reports malformed JSON without leaking it", async () => {
    const raw = '{"secret":"TEST_ONLY_RAW_PAYLOAD_SENTINEL"'
    const error = await captureError(
      fetchSnapshot({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => ({ status: 200, ok: true, body: null, json: async () => JSON.parse(raw) }),
        signal: new AbortController().signal,
      }),
    )
    expect(error).toBeInstanceOf(DecodeError)
    expect(error.message).not.toContain("TEST_ONLY_RAW_PAYLOAD_SENTINEL")
  })

  test("REST failures cancel the response body without reading it", async () => {
    for (const status of [401, 403, 500, 503]) {
      let cancelled = 0
      let jsonCalled = 0
      const response: HttpResponse = {
        status,
        ok: false,
        body: cancellableBody(() => {
          cancelled += 1
        }),
        json: async () => {
          jsonCalled += 1
          return {}
        },
      }
      const error = await captureError(
        fetchSnapshot({
          baseUrl: BASE_URL,
          token: TOKEN,
          fetch: async () => response,
          signal: new AbortController().signal,
        }),
      )
      expect(error).toBeInstanceOf(status === 401 || status === 403 ? AuthError : HttpError)
      expect(cancelled).toBe(1)
      expect(jsonCalled).toBe(0)
    }
  })

  test("REST malformed UTF8 cancels the bounded response reader", async () => {
    let cancelled = 0
    const response: HttpResponse = {
      status: 200,
      ok: true,
      body: new ReadableStream<Uint8Array>({ start(c) { c.enqueue(new Uint8Array([0xff])) }, cancel() { cancelled++ } }),
      json: async () => {
        throw new SyntaxError("bad")
      },
    }
    const error = await captureError(
      fetchSnapshot({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => response,
        signal: new AbortController().signal,
      }),
    )
    expect(error).toBeInstanceOf(DecodeError)
    expect(cancelled).toBe(1)
  })

  test("SSE failures cancel the response body without reading it", async () => {
    for (const status of [401, 403, 500, 503]) {
      let cancelled = 0
      const response: HttpResponse = {
        status,
        ok: false,
        body: cancellableBody(() => {
          cancelled += 1
        }),
        json: async () => ({}),
      }
      const error = await captureError(
        streamSnapshots({
          baseUrl: BASE_URL,
          token: TOKEN,
          fetch: async () => response,
          signal: new AbortController().signal,
          onSnapshot: () => {},
        }),
      )
      expect(error).toBeInstanceOf(status === 401 || status === 403 ? AuthError : HttpError)
      expect(cancelled).toBe(1)
    }
  })

  test("a 200 SSE response without a body throws without reading", async () => {
    let jsonCalled = 0
    const response: HttpResponse = {
      status: 200,
      ok: true,
      body: null,
      json: async () => {
        jsonCalled += 1
        return {}
      },
    }
    const error = await captureError(
      streamSnapshots({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => response,
        signal: new AbortController().signal,
        onSnapshot: () => {},
      }),
    )
    expect(error).toBeInstanceOf(HttpError)
    expect(jsonCalled).toBe(0)
  })

  test("streamSnapshots sends the bearer header, ignores unknown events and decodes snapshots", async () => {
    const calls: Record<string, string>[] = []
    const body = sseBody(
      `event: heartbeat\ndata: {"ignored":true}\n\nevent: snapshot\ndata: ${JSON.stringify(rawSnapshot())}\n\n`,
    )
    const fetchLike: FetchLike = async (_url, init) => {
      calls.push(init.headers)
      return { status: 200, ok: true, body, json: async () => ({}) }
    }
    const seen: Snapshot[] = []
    await streamSnapshots({
      baseUrl: BASE_URL,
      token: TOKEN,
      fetch: fetchLike,
      signal: new AbortController().signal,
      onSnapshot: (value) => seen.push(value),
    })
    expect(calls[0]!.authorization).toBe(`Bearer ${TOKEN}`)
    expect(seen).toHaveLength(1)
    expect(seen[0]!.sequence).toBe("1")
  })

  test("streamSnapshots maps 401 to AuthError and invalid JSON to DecodeError", async () => {
    await expect(
      streamSnapshots({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => emptyResponse(401),
        signal: new AbortController().signal,
        onSnapshot: () => {},
      }),
    ).rejects.toBeInstanceOf(AuthError)
    const raw = '{"secret":"TEST_ONLY_RAW_PAYLOAD_SENTINEL"'
    const stream = sseBody(`event: snapshot\ndata: ${raw}\n\n`)
    const error = await captureError(
      streamSnapshots({
        baseUrl: BASE_URL,
        token: TOKEN,
        fetch: async () => ({ status: 200, ok: true, body: stream, json: async () => ({}) }),
        signal: new AbortController().signal,
        onSnapshot: () => {},
      }),
    )
    expect(error).toBeInstanceOf(DecodeError)
    expect(error.message).not.toContain("TEST_ONLY_RAW_PAYLOAD_SENTINEL")
  })
})

describe("connection controller", () => {
  test("starts with REST then SSE, sending the bearer header on both", async () => {
    const timers = new FakeTimers()
    const calls: { url: string; auth: string | undefined }[] = []
    const live = controlledBody()
    const fetchLike: FetchLike = async (url, init) => {
      calls.push({ url, auth: init.headers.authorization })
      if (url.endsWith("/api/v2/snapshot")) return jsonResponse(rawSnapshot())
      return { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(calls.map((call) => call.url)).toEqual([
      `${BASE_URL}/api/v2/snapshot`,
      `${BASE_URL}/api/v2/events`,
    ])
    for (const call of calls) expect(call.auth).toBe(`Bearer ${TOKEN}`)
    expect(controller.state().phase).toBe("connected")
    controller.disconnect()
  })

  test("accepts newer SSE snapshots and ignores unknown events", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    live.push("event: heartbeat\ndata: {}\n\n")
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ sequence: "2" }))}\n\n`)
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("2")
    controller.disconnect()
  })

  test("start is idempotent and never opens two concurrent REST requests", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const pending = new Promise<HttpResponse>(() => {})
    const fetchLike: FetchLike = async () => {
      calls += 1
      return pending
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    controller.start()
    controller.start()
    await flush()
    expect(calls).toBe(1)
    controller.disconnect()
  })

  test("a transport failure shows Reconnecting and the explicit start hint", async () => {
    const timers = new FakeTimers()
    const fetchLike: FetchLike = async () => {
      throw new TypeError("offline")
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().phase).toBe("reconnecting")
    expect(controller.state().snapshot).toBeNull()
    expect(controller.state().error).toBe("core_unreachable")
    expect(controller.state().startHint).toBe(CORE_START_COMMAND)
    controller.disconnect()
  })

  test("503 shows Reconnecting with the start hint while a 404 is incompatible", async () => {
    const timers = new FakeTimers()
    const controller503 = controllerFor(timers, async () => emptyResponse(503))
    controller503.start()
    await flush()
    expect(controller503.state().error).toBe("http_503")
    expect(controller503.state().startHint).toBe(CORE_START_COMMAND)
    controller503.disconnect()

    const timers2 = new FakeTimers()
    const controller404 = controllerFor(timers2, async () => emptyResponse(404))
    controller404.start()
    await flush()
    expect(controller404.state().phase).toBe("incompatible")
    expect(timers2.pending()).toBe(0)
    expect(controller404.state().startHint).toBeNull()
    controller404.disconnect()
  })

  test("401 stops blind retries and reports Authentication required", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async () => {
      calls += 1
      return emptyResponse(401)
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().phase).toBe("authentication_required")
    expect(controller.state().error).toBe("authentication_required")
    expect(timers.pending()).toBe(0)
    await timers.advance(60000)
    expect(calls).toBe(1)
  })

  test("403 on SSE stops blind retries too", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async (url) => {
      calls += 1
      return url.endsWith("/api/v2/snapshot") ? jsonResponse(rawSnapshot()) : emptyResponse(403)
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().phase).toBe("authentication_required")
    expect(timers.pending()).toBe(0)
    await timers.advance(60000)
    expect(calls).toBe(2)
  })

  test("an API major mismatch on REST is Incompatible and stops", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async () => {
      calls += 1
      return jsonResponse(rawSnapshot({ api_version: 1 }))
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().phase).toBe("incompatible")
    expect(controller.state().error).toBe("incompatible_api")
    expect(timers.pending()).toBe(0)
    await timers.advance(60000)
    expect(calls).toBe(1)
  })

  test("an API major mismatch on SSE is Incompatible and stops", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ api_version: 1 }))}\n\n`)
    await flush()
    expect(controller.state().phase).toBe("incompatible")
    expect(timers.pending()).toBe(0)
    controller.disconnect()
  })

  test("retries at 1s, 2s, 4s and then caps at 10s", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async () => {
      calls += 1
      throw new TypeError("offline")
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(calls).toBe(1)
    await timers.advance(1000)
    expect(calls).toBe(2)
    await timers.advance(2000)
    expect(calls).toBe(3)
    await timers.advance(4000)
    expect(calls).toBe(4)
    await timers.advance(10000)
    expect(calls).toBe(5)
    await timers.advance(10000)
    expect(calls).toBe(6)
    controller.disconnect()
  })

  test("retry delay only adds a small bounded jitter", () => {
    expect(retryDelay(1, () => 0)).toBe(1000)
    expect(retryDelay(2, () => 0)).toBe(2000)
    expect(retryDelay(3, () => 0)).toBe(4000)
    expect(retryDelay(4, () => 0)).toBe(10000)
    expect(retryDelay(9, () => 0)).toBe(10000)
    expect(retryDelay(1, () => 0.5)).toBe(1125)
    expect(retryDelay(4, () => 0.999)).toBe(10249)
  })

  test("backoff resets after a valid connection", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async (url) => {
      calls += 1
      if (url.endsWith("/api/v2/snapshot")) {
        if (calls <= 2) throw new TypeError("offline")
        return jsonResponse(rawSnapshot())
      }
      throw new TypeError("stream offline")
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(1000)
    await timers.advance(2000)
    expect(calls).toBe(4)
    await timers.advance(999)
    expect(calls).toBe(4)
    await timers.advance(1)
    expect(calls).toBeGreaterThanOrEqual(5)
    controller.disconnect()
  })

  test("marks a retained snapshot stale after 5s without a new one", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().stale).toBe(false)
    await timers.advance(STALE_AFTER_MS)
    expect(controller.state().stale).toBe(false) // exactly 5s is not stale
    await timers.advance(1)
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a new snapshot resets the staleness timer", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(4000)
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ sequence: "2" }))}\n\n`)
    await flush()
    await timers.advance(4000)
    expect(controller.state().stale).toBe(false)
    await timers.advance(1000)
    expect(controller.state().stale).toBe(false) // exactly 5s after the new snapshot
    await timers.advance(1)
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a stream failure preserves the last snapshot and sets the start hint", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("1")
    live.error(new Error("boom"))
    await flush()
    expect(controller.state().phase).toBe("reconnecting")
    expect(controller.state().snapshot?.sequence).toBe("1")
    expect(controller.state().stale).toBe(false) // not stale until the age exceeds 5s
    expect(controller.state().startHint).toBe(CORE_START_COMMAND)
    controller.disconnect()
  })

  test("a retained snapshot becomes stale while reconnecting once it is older than 5s", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    live.error(new Error("boom"))
    await flush()
    expect(controller.state().phase).toBe("reconnecting")
    await timers.advance(STALE_AFTER_MS)
    expect(controller.state().stale).toBe(false)
    await timers.advance(1)
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("disconnect retains the snapshot, clears timers and guarantees no reconnect", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) => {
      calls += 1
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    const before = calls
    controller.disconnect()
    expect(controller.state().phase).toBe("disconnected")
    expect(controller.state().snapshot?.sequence).toBe("1")
    await timers.advance(120000)
    expect(calls).toBe(before)
    expect(timers.pending()).toBe(0)
    expect(controller.state().stale).toBe(false)
  })

  test("a manual reconnect with a fresh retained snapshot keeps age tracking", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot()) // always the same sequence, so it is rejected
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(1000)
    controller.disconnect()
    await timers.advance(1000) // t=2000
    controller.start()
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("1")
    expect(controller.state().stale).toBe(false)
    await timers.advance(3000) // t=5000, age 5000 -> not stale
    expect(controller.state().stale).toBe(false)
    await timers.advance(1) // t=5001, age 5001 -> stale
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a manual reconnect at exactly 5s schedules the boundary", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(STALE_AFTER_MS) // t=5000, initial 5001 timer not fired
    expect(controller.state().stale).toBe(false)
    controller.disconnect()
    controller.start()
    await flush()
    expect(controller.state().stale).toBe(false)
    await timers.advance(1)
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a manual reconnect past 5s marks the retained snapshot stale immediately", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(6000)
    controller.disconnect()
    expect(controller.state().stale).toBe(false)
    controller.start()
    await flush()
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a rejected equal REST snapshot and silent SSE still become stale", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot()) // equal sequence: always rejected
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) } // silent
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    controller.disconnect()
    controller.start()
    await flush()
    await timers.advance(STALE_AFTER_MS)
    expect(controller.state().stale).toBe(false)
    await timers.advance(1)
    expect(controller.state().stale).toBe(true)
    controller.disconnect()
  })

  test("a listener that disconnects on the start stale emission leaves no run behind", async () => {
    const timers = new FakeTimers()
    const calls: string[] = []
    const fetchLike: FetchLike = async (url) => {
      calls.push(url)
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: openBody(), json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(6000)
    controller.disconnect()
    const before = calls.length
    let fired = false
    controller.subscribe((state) => {
      if (!fired && state.stale) {
        fired = true
        controller.disconnect()
      }
    })
    controller.start()
    await flush()
    expect(controller.state().phase).toBe("disconnected")
    expect(calls.length).toBe(before)
    expect(timers.pending()).toBe(0)
  })

  test("a listener that disconnects+starts on the start stale emission keeps only the new attempt", async () => {
    const timers = new FakeTimers()
    const calls: string[] = []
    let cancels = 0
    const fetchLike: FetchLike = async (url) => {
      calls.push(url)
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: openBody(() => (cancels += 1)), json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    await timers.advance(6000)
    controller.disconnect()
    const before = calls.length
    let fired = false
    controller.subscribe((state) => {
      if (!fired && state.stale) {
        fired = true
        controller.disconnect()
        controller.start()
      }
    })
    controller.start()
    await flush()
    // Only the replacement generation opened a REST + SSE attempt.
    expect(calls.length - before).toBe(2)
    // The outer attempt must not abort the replacement stream.
    expect(cancels).toBe(1)
    controller.disconnect()
    expect(cancels).toBe(2)
  })

  test("disconnect aborts the in-flight SSE stream", async () => {
    const timers = new FakeTimers()
    let cancelled = false
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: openBody(() => (cancelled = true)), json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    controller.disconnect()
    await flush()
    expect(cancelled).toBe(true)
  })

  test("a late response from an older generation is discarded", async () => {
    const timers = new FakeTimers()
    let calls = 0
    let resolveLate!: (response: HttpResponse) => void
    const late = new Promise<HttpResponse>((resolve) => {
      resolveLate = resolve
    })
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) => {
      calls += 1
      if (calls === 1) return late
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot({ server_epoch: FIXTURE_EPOCH, sequence: "5" }))
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    expect(calls).toBe(1)
    controller.disconnect()
    controller.start()
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("5")
    resolveLate(jsonResponse(rawSnapshot({ server_epoch: OTHER_EPOCH, sequence: "999" })))
    await flush()
    expect(controller.state().snapshot?.server_epoch).toBe(FIXTURE_EPOCH)
    expect(controller.state().snapshot?.sequence).toBe("5")
    controller.disconnect()
  })

  test("token and raw control JSON never enter connection state", async () => {
    const timers = new FakeTimers()
    const raw = '{"secret":"TEST_ONLY_RAW_PAYLOAD_SENTINEL"'
    const body = sseBody(`event: snapshot\ndata: ${raw}\n\n`)
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike, TOKEN)
    controller.start()
    await flush()
    const serialized = JSON.stringify(controller.state())
    expect(serialized).not.toContain(TOKEN)
    expect(serialized).not.toContain("TEST_ONLY_RAW_PAYLOAD_SENTINEL")
    expect(controller.state().error).toBe("decode_invalid_json")
    controller.disconnect()
  })

  test("state() returns a deep copy that cannot mutate internal state", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    const first = controller.state()
    first.snapshot!.sequence = "999"
    first.snapshot!.status.ready = false
    first.snapshot!.providers[0]!.id = "mutated"
    first.snapshot!.providers[0]!.models.push({id:"mutated",context_limit:1,output_limit:1})
    first.snapshot!.counts.sessions_total = 42
    first.sequence = "999"
    const second = controller.state()
    expect(second.snapshot!.sequence).toBe("1")
    expect(second.snapshot!.status.ready).toBe(true)
    expect(second.snapshot!.providers[0]!.id).toBe("a")
    expect(second.snapshot!.providers[0]!.models).toHaveLength(1)
    expect(second.snapshot!.counts.sessions_total).toBe(0)
    expect(second.sequence).toBe("1")
    controller.disconnect()
  })

  test("subscriber callbacks receive defensive copies", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    let captured: ConnectionState | null = null
    controller.subscribe((state) => {
      if (state.snapshot !== null) captured = state
    })
    controller.start()
    await flush()
    expect(captured).not.toBeNull()
    captured!.snapshot!.providers[0]!.id = "mutated"
    captured!.snapshot!.sequence = "999"
    const exposed = controller.state()
    expect(exposed.snapshot!.providers[0]!.id).toBe("a")
    expect(exposed.snapshot!.sequence).toBe("1")
    controller.disconnect()
  })

  test("mutating an exposed snapshot cannot change internal ordering", async () => {
    const timers = new FakeTimers()
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) =>
      url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    const controller = controllerFor(timers, fetchLike)
    controller.start()
    await flush()
    const exposed = controller.state()
    exposed.sequence = "999"
    exposed.snapshot!.sequence = "999"
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ sequence: "1" }))}\n\n`)
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("1")
    live.push(`event: snapshot\ndata: ${JSON.stringify(rawSnapshot({ sequence: "2" }))}\n\n`)
    await flush()
    expect(controller.state().snapshot?.sequence).toBe("2")
    controller.disconnect()
  })

  test("a listener that disconnects during the connecting emission starts no request", async () => {
    const timers = new FakeTimers()
    let calls = 0
    const fetchLike: FetchLike = async () => {
      calls += 1
      return jsonResponse(rawSnapshot())
    }
    const controller = controllerFor(timers, fetchLike)
    let armed = false
    let fired = false
    controller.subscribe((state) => {
      if (armed && !fired && state.phase === "connecting") {
        fired = true
        controller.disconnect()
      }
    })
    armed = true
    controller.start()
    await flush()
    expect(calls).toBe(0)
    expect(controller.state().phase).toBe("disconnected")
  })

  test("a listener that disconnects after the REST snapshot opens no SSE stream", async () => {
    const timers = new FakeTimers()
    const calls: string[] = []
    const live = controlledBody()
    const fetchLike: FetchLike = async (url) => {
      calls.push(url)
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: live.stream, json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    let fired = false
    controller.subscribe((state) => {
      if (!fired && state.snapshot !== null) {
        fired = true
        controller.disconnect()
      }
    })
    controller.start()
    await flush()
    expect(calls).toEqual([`${BASE_URL}/api/v2/snapshot`])
    expect(controller.state().phase).toBe("disconnected")
    expect(controller.state().snapshot).not.toBeNull()
  })

  test("a listener restart during the connecting emission leaves exactly one active attempt", async () => {
    const timers = new FakeTimers()
    const calls: string[] = []
    let cancels = 0
    const fetchLike: FetchLike = async (url) => {
      calls.push(url)
      return url.endsWith("/api/v2/snapshot")
        ? jsonResponse(rawSnapshot())
        : { status: 200, ok: true, body: openBody(() => (cancels += 1)), json: async () => ({}) }
    }
    const controller = controllerFor(timers, fetchLike)
    let armed = false
    let fired = false
    controller.subscribe((state) => {
      if (armed && !fired && state.phase === "connecting") {
        fired = true
        controller.disconnect()
        controller.start()
      }
    })
    armed = true
    controller.start()
    await flush()
    expect(calls).toEqual([`${BASE_URL}/api/v2/snapshot`, `${BASE_URL}/api/v2/events`])
    expect(controller.state().phase).toBe("connected")
    controller.disconnect()
    expect(cancels).toBe(1)
  })
})

// FakeAppSource drives the read-only AppSource boundary without any network,
// renderer or Core. subscribe emits the initial state synchronously, exactly
// like the production controller, so the synchronous-settle edge is covered.
interface FakeAppSource extends AppSource {
  subscribes: number
  unsubscribes: number
  disconnectCalls: number
  emit(next: ConnectionState): void
}

function appSource(initial: ConnectionState): FakeAppSource {
  let current = initial
  const listeners = new Set<(state: ConnectionState) => void>()
  const box: FakeAppSource = {
    subscribes: 0,
    unsubscribes: 0,
    disconnectCalls: 0,
    state: () => current,
    subscribe: (listener) => {
      box.subscribes += 1
      listeners.add(listener)
      listener(current)
      return () => {
        if (listeners.delete(listener)) box.unsubscribes += 1
      }
    },
    refresh: () => {},
    disconnect: () => {
      box.disconnectCalls += 1
    },
    emit: (next) => {
      current = next
      for (const listener of listeners) listener(next)
    },
  }
  return box
}

function connectedState(): ConnectionState {
  return applySnapshot(emptyState(), snapshot(FIXTURE_EPOCH, "1"))
}

describe("control default and connection wait", () => {
  test("the default control URL matches the Core default control port", () => {
    expect(DEFAULT_CONTROL_URL).toBe("http://127.0.0.1:8788")
    expect(resolveControlUrl()).toBe(DEFAULT_CONTROL_URL)
    expect(resolveControlUrl({})).toBe(DEFAULT_CONTROL_URL)
    expect(resolveControlUrl({ ROUTER_CONTROL_URL: "http://127.0.0.1:9999" })).toBe(
      "http://127.0.0.1:9999",
    )
  })

  test("resolves on a connected phase with a real snapshot and unsubscribes once", async () => {
    const source = appSource(connectedState())
    const state = await waitForConnected(source, 1000)
    expect(state.phase).toBe("connected")
    expect(state.snapshot).not.toBeNull()
    expect(source.subscribes).toBe(1)
    expect(source.unsubscribes).toBe(1)
  })

  test("resolves after a later connecting-to-connected transition", async () => {
    const source = appSource(emptyState())
    const pending = waitForConnected(source, 1000)
    source.emit(connectedState())
    const state = await pending
    expect(state.phase).toBe("connected")
    expect(state.snapshot).not.toBeNull()
    expect(source.unsubscribes).toBe(1)
  })

  test("rejects on authentication_required and unsubscribes once", async () => {
    const source = appSource({ ...emptyState(), phase: "authentication_required", error: "authentication_required" })
    const error = await captureError(waitForConnected(source, 1000))
    expect(error).toBeInstanceOf(ControlWaitError)
    expect((error as ControlWaitError).reason).toBe("authentication_required")
    expect(source.unsubscribes).toBe(1)
  })

  test("rejects on incompatible and unsubscribes once", async () => {
    const source = appSource({ ...emptyState(), phase: "incompatible", error: "incompatible_api" })
    const error = await captureError(waitForConnected(source, 1000))
    expect(error).toBeInstanceOf(ControlWaitError)
    expect((error as ControlWaitError).reason).toBe("incompatible")
    expect(source.unsubscribes).toBe(1)
  })

  test("rejects on timeout and still unsubscribes", async () => {
    const source = appSource(emptyState())
    const error = await captureError(waitForConnected(source, 20))
    expect(error).toBeInstanceOf(ControlWaitError)
    expect((error as ControlWaitError).reason).toBe("timeout")
    expect(source.unsubscribes).toBe(1)
  })

  test("a wait error never carries the token, URL or snapshot body", async () => {
    const poisoned: ConnectionState = {
      ...emptyState(),
      phase: "incompatible",
      error: TOKEN,
      snapshot: snapshot(FIXTURE_EPOCH, "1", { config_revision: TOKEN }),
    }
    const source = appSource(poisoned)
    const error = await captureError(waitForConnected(source, 1000))
    expect(error.message).not.toContain(TOKEN)
    expect(String(error)).not.toContain(TOKEN)
    expect(error.message).not.toContain(BASE_URL)
  })
})

describe("content-free control self-test", () => {
  test("runControlSelftest reduces a connected state to the four approved fields", async () => {
    const source = appSource(connectedState())
    const report = await runControlSelftest(source, 1000)
    expect(report).toEqual({
      connected: true,
      phase: "connected",
      api_version: 2,
      data_state: "ready",
    })
    expect(Object.keys(report).sort()).toEqual(["api_version", "connected", "data_state", "phase"])
    expect(source.unsubscribes).toBe(1)
  })

  test("runControlSelftest rejects with the wait error when never connected", async () => {
    const source = appSource(emptyState())
    const error = await captureError(runControlSelftest(source, 20))
    expect(error).toBeInstanceOf(ControlWaitError)
    expect((error as ControlWaitError).reason).toBe("timeout")
    expect(source.unsubscribes).toBe(1)
  })

  test("emitControlSelftest writes one protocol line with only approved JSON fields", () => {
    const lines: string[] = []
    emitControlSelftest(
      { connected: true, phase: "connected", api_version: 2, data_state: "ready" },
      (line) => lines.push(line),
    )
    expect(lines).toHaveLength(1)
    const line = lines[0]!
    const prefix = "ROUTER_TUI_CONTROL_SELFTEST "
    expect(line.startsWith(prefix)).toBe(true)
    expect(line.endsWith("\n")).toBe(true)
    const body = line.slice(prefix.length).trim()
    expect(JSON.parse(body)).toEqual({
      connected: true,
      phase: "connected",
      api_version: 2,
      data_state: "ready",
    })
    for (const banned of [TOKEN, BASE_URL, "http", "127.0.0.1", "/tmp/", "config_path"]) {
      expect(line).not.toContain(banned)
    }
  })
})

describe("bounded control self-test timeout", () => {
  test("missing and invalid values fall back to the bounded default", () => {
    expect(DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS).toBe(5000)
    expect(MAX_CONTROL_SELFTEST_TIMEOUT_MS).toBeGreaterThan(DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS)
    const invalid = [
      undefined,
      "",
      " ",
      "abc",
      "NaN",
      "Infinity",
      "-Infinity",
      "-5",
      "-0",
      "0",
      "0.5",
      "1.5",
      "1e3",
      "1E3",
      "0x10",
      "5_000",
      "+5",
      " 5000 ",
      "5000\n",
      "5s",
      "٣",
    ]
    for (const raw of invalid) {
      expect(resolveControlSelftestTimeout(raw)).toBe(DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS)
    }
  })

  test("positive integers are accepted and huge finite values clamp to the max", () => {
    expect(resolveControlSelftestTimeout("1")).toBe(1)
    expect(resolveControlSelftestTimeout("2500")).toBe(2500)
    expect(resolveControlSelftestTimeout("05000")).toBe(5000)
    expect(resolveControlSelftestTimeout("60000")).toBe(MAX_CONTROL_SELFTEST_TIMEOUT_MS)
    expect(resolveControlSelftestTimeout("60001")).toBe(MAX_CONTROL_SELFTEST_TIMEOUT_MS)
    expect(resolveControlSelftestTimeout("123456789")).toBe(MAX_CONTROL_SELFTEST_TIMEOUT_MS)
    expect(resolveControlSelftestTimeout("999999999999999999")).toBe(MAX_CONTROL_SELFTEST_TIMEOUT_MS)
    // A digit run far beyond Number's range is non-finite and falls back.
    expect(resolveControlSelftestTimeout("1".repeat(400))).toBe(DEFAULT_CONTROL_SELFTEST_TIMEOUT_MS)
  })
})

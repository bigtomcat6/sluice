// Real controller -> subscription -> Solid/OpenTUI frames. Only REST/SSE bytes
// and the controller clock are synthetic; no native-renderer sleeps or mocks.
import { expect, test } from "bun:test"
import { testRender } from "@opentui/solid"
import type { TestRendererSetup } from "@opentui/core/testing"
import { ManualClock } from "@opentui/core/testing"
import { App, controllerSource, createTuiShutdown, type AppSource, type QuitReason } from "../src/app"
import { CORE_BUILD } from "../src/build-info"
import { decodeSnapshot } from "../src/api/decode"
import type { FetchLike, HttpResponse } from "../src/api/client"
import type { Snapshot } from "../src/api/schema"
import { createConnectionController, STALE_AFTER_MS, type TimerHandle } from "../src/state/connection"
import { applySnapshot, emptyState } from "../src/state/store"
import { configuredSnapshot, FIXTURE_EPOCH } from "../src/state/test-fixtures"
import { displayWidth, sanitize } from "../src/display"

const NEXT_EPOCH = "11111111-1111-4111-8111-111111111111"
const LONG_PATH = "/" + "p".repeat(32)
const LONG_OFFER = "offer-" + "x".repeat(57) + "z"
const encoder = new TextEncoder()

function graph(epoch = FIXTURE_EPOCH, sequence = "1", offering = "o"): Snapshot {
  const s = configuredSnapshot(epoch, sequence)
  s.core_build = { ...CORE_BUILD }
  s.providers[0].id = offering
  s.providers[0].name = "入口👩‍💻界" + "界".repeat(20) + "尾"
  s.endpoints = Array.from({ length: 16 }, (_, i) => {
    const path = i === 0 ? LONG_PATH : `/ep-${i}`
    return { ...s.endpoints[0], id: `ep-${String(i).padStart(2, "0")}`, path_prefix: path,default:offering,upstreams:[{provider:offering,model:"deepseek"}] }
  })
  s.selections=s.endpoints.map(e=>({...s.selections[0],endpoint:e.id,current:offering,default:offering}))
  expect(decodeSnapshot(s)).toEqual(s)
  return s
}

async function draw(setup: TestRendererSetup, label?: string): Promise<string> {
  await setup.renderOnce()
  const frame = setup.captureCharFrame()
  if (label && process.env.ROUTER_TUI_FIXTURE_RECEIPTS === "1") process.stderr.write(`T14 FIX1 SYNTHETIC ${label}\n${frame}\n`)
  return frame
}

async function key(setup: TestRendererSetup, key: string): Promise<string> {
  setup.mockInput.pressKey(key === "down" ? "\u001b[B" : key)
  return draw(setup)
}

async function scrollToEnd(setup: TestRendererSetup, inspect: (frame: string) => void = () => {}): Promise<string> {
  let previous = await draw(setup)
  inspect(previous)
  for (let i = 0; i < 256; i++) {
    const next = await key(setup, "down")
    inspect(next)
    if (next === previous) return next
    previous = next
  }
  throw new Error("viewport did not reach its lower boundary")
}

async function renderSource(source: AppSource, width: number, height: number,
  run: (setup: TestRendererSetup) => Promise<void>, onQuit?: (reason:QuitReason)=>void): Promise<void> {
  let finishDestroy!: () => void
  const destroyed = new Promise<void>(resolve => { finishDestroy = resolve })
  const setup = await testRender(() => <App source={source} onQuit={onQuit} />, { width, height, exitOnCtrlC: false, clock: new ManualClock(), onDestroy: finishDestroy })
  try { await draw(setup); await run(setup) }
  finally {
    source.disconnect()
    setup.renderer.stop()
    await setup.renderer.idle()
    setup.renderer.destroy()
    await destroyed
  }
}

function fixedSource(s: Snapshot): AppSource {
  const state = applySnapshot(emptyState(), s, 0)
  return { state: () => state, subscribe: listener => { listener(state); return () => {} },
    refresh: () => {}, disconnect: () => {} }
}

function bounds(frame: string, width: number): void {
  expect(frame).not.toMatch(/[\u001b\u0001\u0007\u0085\ud800-\udfff]/u)
  for (const line of frame.split("\n")) expect(displayWidth(line)).toBeLessThanOrEqual(width)
}

test("fixed degraded/admission warning survives scrolling all five pages at 60x16 and 80x24", async () => {
  for (const [width, height] of [[60, 16], [80, 24]]) {
    for (const ready of [false, true]) {
      const s = graph()
      s.status.telemetry_degraded = true
      s.status.ready = ready
      expect(decodeSnapshot(s)).toEqual(s)
      await renderSource(fixedSource(s), width, height, async setup => {
        for (const page of ["1", "2", "3", "4", "5"]) {
          const top = await key(setup, page)
          const check = (frame: string) => {
            const fixed = frame.split("\n").slice(0, 2).join("\n")
            expect(fixed).toContain("degraded")
            expect(fixed).toContain(ready ? "admission:yes" : "admission:no")
            expect(fixed).toContain("loaded TOML")
            expect(fixed).toContain("unverified")
            expect(frame).not.toContain("Core stopped")
            bounds(frame, width)
          }
          check(top)
          await scrollToEnd(setup, check)
        }
      })
    }
  }
})

test("long legal path and full selected Offering value are independently vertically reachable", async () => {
  for (const [width, height] of [[60, 16], [80, 24]]) {
    const s = graph(FIXTURE_EPOCH, "1", LONG_OFFER)
    await renderSource(fixedSource(s), width, height, async setup => {
      const rows = new Set<string>()
      let frames = ""
      await scrollToEnd(setup, frame => {
        frames += frame
        for (const row of frame.split("\n").slice(2, -2)) rows.add(row.trim())
        bounds(frame, width)
      })
      expect(frames).toContain(LONG_PATH)
      expect(frames).toContain("current")
      // Reassemble actual visible continuation rows, not the projection/prefix.
      const selection = [...rows].join("")
      expect(selection).toContain(LONG_OFFER)
      expect(frames).toContain("Endpoint ep-15")
      await key(setup,"4")
      const providerFrames=await scrollToEnd(setup)
      expect(providerFrames).toContain("deepseek")
      expect(frames).not.toContain("horizontal")
    })
  }
})

test("compound degraded/stale/unavailable warnings retain source and build on every small page", async () => {
  const s = graph()
  s.status.ready = false; s.status.telemetry_degraded = true
  s.data_state = "unavailable"
  s.counts = { sessions_total: null, requests_retained_total: null }; s.usage_today_utc = null
  expect(decodeSnapshot(s)).toEqual(s)
  const state = { ...applySnapshot(emptyState(), s, 0), stale: true }
  const source: AppSource = { state: () => state, subscribe: listener => { listener(state); return () => {} }, refresh: () => {}, disconnect: () => {} }
  for (const [width, height] of [[60, 16], [80, 24]]) await renderSource(source, width, height, async setup => {
    for (const page of ["1", "2", "3", "4", "5"]) {
      await key(setup, page)
      await scrollToEnd(setup)
      const frame = await draw(setup, `compound ${width}x${height} page ${page}`)
      const fixed = frame.split("\n").slice(0, 2).join("\n")
      for (const warning of ["degraded", "admission:no", "stale", "loaded TOML", "data N/A", "unverified"]) expect(fixed).toContain(warning)
      expect(frame).not.toContain("Core stopped")
      if (page === "1") { expect(frame).toContain("N/A"); expect(frame).not.toContain("$0.00") }
      bounds(frame, width)
    }
  })
})

// Same injected timer contract and ordered deadlines as connection.test.ts.
// The cast is only an opaque native TimerHandle, never a DTO/root cast.
class Clock {
  time = 0
  private seq = 0
  private jobs = new Map<TimerHandle, { at: number; fn: () => void }>()
  now = () => this.time
  setTimer = (fn: () => void, ms: number): TimerHandle => {
    const handle = ++this.seq as unknown as TimerHandle
    this.jobs.set(handle, { at: this.time + ms, fn })
    return handle
  }
  clearTimer = (handle: TimerHandle) => { this.jobs.delete(handle) }
  advance(ms: number): void {
    const end = this.time + ms
    for (;;) {
      const due = [...this.jobs].filter(([, job]) => job.at <= end).sort((a, b) => a[1].at - b[1].at)[0]
      if (!due) break
      this.time = due[1].at
      this.jobs.delete(due[0]); due[1].fn()
    }
    this.time = end
  }
}

function jsonResponse(s: Snapshot): HttpResponse {
  return { status: 200, ok: true, body: new ReadableStream({ start(c) {
    c.enqueue(encoder.encode(JSON.stringify(s))); c.close()
  } }) }
}

// Advance only queued microtasks until the real controller's observable state
// reaches a condition. No fixed wall-clock wait, native renderer or timer mock.
async function until(predicate: () => boolean): Promise<void> {
  for (let i = 0; i < 1000; i++) { if (predicate()) return; await Promise.resolve() }
  throw new Error("controller condition did not settle")
}

test("actual controller 1Hz frames, stale recovery and reset epoch render current graph, not old selection", async () => {
  const clock = new Clock()
  let stream!: ReadableStreamDefaultController<Uint8Array>
  const live = new ReadableStream<Uint8Array>({ start(c) { stream = c } })
  const initial = graph()
  const fetch: FetchLike = async url => url.endsWith("/snapshot") ? jsonResponse(initial) : { status: 200, ok: true, body: live }
  const controller = createConnectionController({ baseUrl: `http://${initial.settings.control_addr}`, token: "SYNTHETIC_ONLY",
    expectedBuild: CORE_BUILD, fetch, now: clock.now, setTimer: clock.setTimer, clearTimer: clock.clearTimer, random: () => 0 })
  const source: AppSource = { state: controller.state, subscribe: controller.subscribe,
    refresh: () => { controller.disconnect(); controller.start() }, disconnect: controller.disconnect }
  const send = async (s: Snapshot) => {
    expect(decodeSnapshot(s)).toEqual(s)
    stream.enqueue(encoder.encode(`event: snapshot\ndata: ${JSON.stringify(s)}\n\n`))
    await until(() => controller.state().serverEpoch === s.server_epoch && controller.state().sequence === s.sequence)
  }
  await renderSource(source, 60, 16, async setup => {
    expect(await draw(setup, "startup")).toContain("no snapshot")
    controller.start()
    await until(() => controller.state().phase === "connected")
    await until(() => live.locked)
    await scrollToEnd(setup)
    for(let i=0;i<110;i++){setup.mockInput.pressKey("\u001b[A");await draw(setup)}
    expect(await draw(setup, "REST current graph")).toContain("loaded TOML")
    const unchangedGraph = structuredClone(initial.endpoints)
    for (let seq = 2; seq <= 4; seq++) {
      clock.advance(1000)
      const update = structuredClone(initial)
      update.sequence = String(seq)
      update.status.inflight_requests = seq
      update.usage_today_utc!.providers = [{provider:"historic",requests:seq,errors:0,complete_usage_requests:0,unknown_usage_requests:seq,prompt_tokens:null,cached_tokens:null,output_tokens:null,cache_hit_rate:null}]
      await send(update)
      expect(controller.state().snapshot!.endpoints).toEqual(unchangedGraph)
      let frame = await draw(setup)
      expect(frame.split("\n")[1]).not.toContain("stale")
      frame = await scrollToEnd(setup)
      frame = await draw(setup, `1Hz seq=${seq} usage/inflight`)
      expect(controller.state().snapshot!.status.inflight_requests).toBe(seq)
      expect(controller.state().snapshot!.usage_today_utc!.providers[0].unknown_usage_requests).toBe(seq)
      expect(frame).toContain("N/A")
      expect(frame).toContain("unknown")
      expect(frame).not.toContain("OpenAI-compatible USD estimate: $0")
      // Return to the real top without resetting/replacing the source.
      for (let i = 0; i < 110; i++) { setup.mockInput.pressKey("\u001b[A"); await draw(setup) }
    }
    clock.advance(STALE_AFTER_MS + 1)
    expect((await draw(setup, "no frames >5s retained stale")).split("\n")[1]).toContain("stale")
    const recovered = structuredClone(initial); recovered.sequence = "5"
    await send(recovered)
    expect((await draw(setup, "valid seq=5 recovery")).split("\n")[1]).not.toContain("stale")
    const next = graph(NEXT_EPOCH, "0", LONG_OFFER)
    next.config_revision = "b".repeat(64)
    next.status.ready = false
    await send(next)
    const frame = await draw(setup, "new epoch seq=0 new graph not ready")
    expect(frame).not.toContain("current o ")
    expect(frame).toContain("b".repeat(40))
    const rows = new Set<string>()
    await scrollToEnd(setup, current => {
      for (const row of current.split("\n").slice(2, -2)) rows.add(row.trim())
      bounds(current, 60)
    })
    expect([...rows].join("")).toContain(LONG_OFFER)
    expect(frame).toContain("admission:no")
    controller.disconnect()
    expect((await draw(setup, "disconnect retains source, not current readiness")).split("\n")[0]).toContain("Disconnected")
  })
})

for (const failure of ["auth", "api1", "build"] as const) test(`actual controller ${failure} stop is rendered without retry or old current graph`, async () => {
  const clock = new Clock()
  const initial = graph()
  const release = { version: "synthetic-api2", commit: "a".repeat(40) }
  initial.core_build = release
  let stream!: ReadableStreamDefaultController<Uint8Array>
  let calls = 0
  const live = new ReadableStream<Uint8Array>({ start(c) { stream = c } })
  const controller = createConnectionController({ baseUrl: `http://${initial.settings.control_addr}`, token: "SYNTHETIC_ONLY",
    expectedBuild: release, now: clock.now, setTimer: clock.setTimer, clearTimer: clock.clearTimer, random: () => 0,
    fetch: async url => {
      calls++
      return url.endsWith("/snapshot") ? jsonResponse(initial)
        : failure === "auth" ? { status: 401, ok: false, body: null } : { status: 200, ok: true, body: live }
    } })
  const source: AppSource = { state: controller.state, subscribe: controller.subscribe, refresh: controller.start, disconnect: controller.disconnect }
  await renderSource(source, 60, 16, async setup => {
    controller.start()
    if (failure !== "auth") {
      await until(() => live.locked)
      expect(await draw(setup)).toContain("loaded TOML")
      // Explicit invalid wire inputs, never treated/cast as a typed Snapshot.
      const invalid = failure === "api1" ? { ...initial, api_version: 1 }
        : { ...initial, core_build: { ...release, commit: "b".repeat(40) } }
      stream.enqueue(encoder.encode(`event: snapshot\ndata: ${JSON.stringify(invalid)}\n\n`))
    }
    await until(() => controller.state().phase === (failure === "auth" ? "authentication_required" : "incompatible"))
    const stopped = await draw(setup, `${failure} stopped`)
    if (failure === "auth") {
      expect(stopped).toContain("Authentication required")
      expect(stopped.split("\n")[1]).toContain("stale loaded TOML")
    } else {
      expect(stopped).toContain("Incompatible")
      expect(stopped).toContain("使用同发行版")
      expect(stopped).not.toContain("current o")
    }
    clock.advance(60000)
    expect(await draw(setup, `${failure} after 60s no retry`)).toBe(stopped)
    expect(calls).toBe(2)
  })
})

test("all actual native key actions keep the real connection GET-only; quit disconnects its reader",async()=>{
 const clock=new Clock(),initial=graph(),methods:string[]=[],paths:string[]=[]
 let cancelled=0
 const controller=createConnectionController({baseUrl:`http://${initial.settings.control_addr}`,token:"SYNTHETIC_CONTROL_ONLY",expectedBuild:CORE_BUILD,now:clock.now,setTimer:clock.setTimer,clearTimer:clock.clearTimer,random:()=>0,fetch:async(url,init)=>{methods.push(init.method);paths.push(url);if(url.endsWith("/snapshot"))return jsonResponse(initial);return {status:200,ok:true,body:new ReadableStream<Uint8Array>({cancel(){cancelled++}})}}})
 const source=controllerSource(controller)
 const shutdown=createTuiShutdown(source,()=>{},()=>{})
 await renderSource(source,80,24,async setup=>{
  controller.start();await until(()=>controller.state().phase==="connected"&&methods.length===2)
  for(const action of ["1","2","3","4","5","\t","\u001b[Z","\u001b[A","\u001b[B","b","a","/"]){setup.mockInput.pressKey(action);await draw(setup)}
  // Refresh from a non-search screen exercises the real disconnect+GET restart.
  setup.mockInput.pressKey("5");await draw(setup);setup.mockInput.pressKey("r");await draw(setup)
  await until(()=>methods.length===4)
  expect(methods).toEqual(["GET","GET","GET","GET"])
  expect(paths.every(p=>p.endsWith("/snapshot")||p.endsWith("/events"))).toBe(true)
  setup.mockInput.pressKey("q");await draw(setup)
  await until(()=>controller.state().phase==="disconnected")
  expect(cancelled).toBe(2)
  expect(controller.state().phase).toBe("disconnected")
  expect(methods).toHaveLength(4)
 },reason=>{void shutdown(reason)})
})

import { expect, test } from "bun:test"
import { testRender } from "@opentui/solid"
import { ManualClock } from "@opentui/core/testing"
import { App, controllerSource } from "../src/app"
import { createConnectionController } from "../src/state/connection"
import { hotSnapshotFixture } from "../src/state/test-fixtures"
import type { FetchLike } from "../src/api/client"
import type { Snapshot } from "../src/api/schema"

function accounts(): Snapshot {
  const s = hotSnapshotFixture()
  // v2 IDs are account IDs, even when the provider template/name is identical.
  s.providers = ["alpha", "beta", "gamma"].map(id => ({ ...s.providers[0], id, name: "Same Provider" }))
  s.endpoints = [{ ...s.endpoints[0], id: "main", default: "alpha", upstreams: s.providers.map(p => ({ provider: p.id, model: "deepseek" })) }]
  s.selections = [{ ...s.selections[0], endpoint: "main", current: "alpha", default: "alpha", generation: "9007199254740992" }]
  return s
}

async function withUI(run: (h: Awaited<ReturnType<typeof harness>>) => Promise<void>, mouse = "1", timeoutMs = 5000, initial = accounts()) {
  const previous = process.env.ROUTER_TUI_MOUSE
  process.env.ROUTER_TUI_MOUSE = mouse
  const h = await harness(timeoutMs, initial)
  try { await run(h) } finally {
    h.controller.disconnect()
    h.setup.renderer.stop()
    await h.setup.renderer.idle()
    h.setup.renderer.destroy()
    if (previous === undefined) delete process.env.ROUTER_TUI_MOUSE
    else process.env.ROUTER_TUI_MOUSE = previous
  }
}

async function harness(timeoutMs: number, initial: Snapshot) {
  const posts: { url: string; body: string; headers: Record<string, string> }[] = []
  const signals: AbortSignal[] = []
  const replies: ((r: Response) => void)[] = []
  let stream!: ReadableStreamDefaultController<Uint8Array>
  const transport: FetchLike = async (url, init) => {
    if (init.method === "POST") {
      posts.push({ url, body: init.body!, headers: init.headers })
      signals.push(init.signal)
      return new Promise<Response>(resolve => replies.push(resolve))
    }
    if (url.endsWith("/snapshot")) return Response.json(initial)
    return new Response(new ReadableStream<Uint8Array>({ start(c) { stream = c } }), { headers: { "content-type": "text/event-stream" } })
  }
  const controller = createConnectionController({ baseUrl: "http://127.0.0.1:12345", token: "FAKE_CONTROL_ONLY", fetch: transport })
  controller.start()
  for (let i = 0; i < 30 && !stream; i++) await Promise.resolve()
  const clock = new ManualClock()
  const setup = await testRender(() => <App source={controllerSource(controller)} selectionTimeoutMs={timeoutMs} />, { width: 140, height: 28, exitOnCtrlC: false, clock })
  await setup.renderOnce()
  const frame = () => setup.captureCharFrame()
  const key = async (name: string) => {
    const tokens: Record<string, string> = { down: "\x1b[B", up: "\x1b[A", enter: "\r", esc: "\x1b" }
    setup.mockInput.pressKey(tokens[name] ?? name)
    if (name === "esc") clock.advance(30)
    await setup.renderOnce()
    return frame()
  }
  const click = async (id: string, button: 0 | 2 = 0) => {
    const y = frame().split("\n").findIndex(line => line.includes(`账号 ${id}`))
    expect(y).toBeGreaterThanOrEqual(0)
    await setup.mockMouse.click(5, y, button)
    await setup.renderOnce()
    return frame()
  }
  const emit = async (current: string, generation: string, sequence: string, patch: Partial<Snapshot> = {}) => {
    const snapshot = { ...initial, sequence, selections: [{ ...initial.selections[0], current, generation }], ...patch }
    stream.enqueue(new TextEncoder().encode(`event: snapshot\ndata: ${JSON.stringify(snapshot)}\n\n`))
    for (let i = 0; i < 30; i++) await Promise.resolve()
    await setup.renderOnce()
    return frame()
  }
  const reply = async (status = 200, generation = "9007199254740993") => {
    const body = status === 200 ? `{"endpoint":"main","previous":"alpha","current":"beta","generation":${generation},"changed":true,"selected_at":"2026-10-07T08:00:01Z","finishing_sessions":{}}` : "PRIVATE_RESPONSE_SENTINEL"
    replies.shift()!(new Response(body, { status }))
    for (let i = 0; i < 30; i++) await Promise.resolve()
    await setup.renderOnce()
    return frame()
  }
  return { setup, controller, posts, signals, key, click, emit, reply, frame }
}

const confirmation = "切换 main：alpha → beta？进行中的轮在原账号跑完  [Enter 确认] [Esc 取消]"

for (const input of ["keyboard", "mouse"] as const) test(`${input} real view events share confirmation and exactly one account-ID POST, not optimistic state`, async () => {
  await withUI(async h => {
    expect(h.frame()).toContain("账号 alpha")
    expect(h.frame()).toContain("账号 beta")
    expect(h.frame()).toContain("账号 gamma")
    expect(h.frame()).toContain("* 账号 alpha (当前)")
    if (input === "keyboard") { await h.key("down"); await h.key("enter") }
    else await h.click("beta")
    expect(h.frame()).toContain(confirmation)
    expect(h.posts).toHaveLength(0)
    await h.key("enter")
    await h.key("enter")
    await h.click("gamma")
    expect(h.posts).toEqual([{ url: "http://127.0.0.1:12345/api/v2/endpoints/main/selection", body: '{"provider":"beta"}', headers: { authorization: "Bearer FAKE_CONTROL_ONLY", accept: "application/json", "content-type": "application/json" } }])
    expect(h.frame()).toContain("current alpha")
    await h.reply()
    expect(h.frame()).toContain("等待快照")
    expect(h.frame()).toContain("current alpha")
    await h.emit("beta", "9007199254740992", "2")
    expect(h.frame()).not.toContain("切换完成")
    await h.emit("beta", "9007199254740993", "3")
    expect(h.frame()).toContain("切换完成 main：beta")
    expect(h.frame()).toContain("current beta")
    expect(h.frame()).toContain("* 账号 beta (当前)")
    expect(h.posts).toHaveLength(1)
    expect(h.frame()).not.toContain("PRIVATE_RESPONSE_SENTINEL")
  })
})

test("Esc cancels; current account and right click never POST", async () => {
  await withUI(async h => {
    await h.key("enter")
    await h.click("alpha")
    await h.click("beta", 2)
    expect(h.frame()).not.toContain("[Enter 确认]")
    await h.click("beta")
    expect(await h.key("esc")).not.toContain("[Enter 确认]")
    // Escape leaves focus on beta; moving up selects the actual current account.
    await h.key("up"); await h.key("enter")
    expect(h.posts).toHaveLength(0)
  })
})

test("POST failure is content-free, has no retry, and another explicit confirmation can recover", async () => {
  for (const status of [401, 403, 503]) await withUI(async h => {
    await h.click("beta"); await h.key("enter")
    expect(await h.reply(status)).toContain("切换失败")
    expect(h.frame()).not.toContain("PRIVATE_RESPONSE_SENTINEL")
    expect(h.frame()).toContain("current alpha")
    expect(h.posts).toHaveLength(1)
    await h.click("beta"); await h.key("enter"); await h.reply()
    await h.emit("beta", "9007199254740993", "2")
    expect(h.frame()).toContain("切换完成")
    expect(h.posts).toHaveLength(2)
  })
})

test("new selection/config/epoch or disconnected connection invalidates an unsubmitted confirmation", async () => {
  for (const patch of [
    { current: "gamma", generation: "9007199254740993", patch: {} },
    { current: "alpha", generation: "9007199254740992", patch: { config_revision: "b".repeat(64) } },
    { current: "alpha", generation: "9007199254740992", patch: { server_epoch: "11111111-1111-4111-8111-111111111111" } },
  ]) await withUI(async h => {
    await h.click("beta")
    await h.emit(patch.current, patch.generation, "2", patch.patch)
    expect(h.frame()).toContain("选择已变化")
    await h.key("enter")
    expect(h.posts).toHaveLength(0)
  })
  await withUI(async h => {
    await h.click("beta")
    h.controller.disconnect()
    await h.setup.renderOnce()
    expect(h.frame()).toContain("选择已变化")
    await h.key("enter")
    expect(h.posts).toHaveLength(0)
  })
})

test("snapshot may arrive before POST acknowledgment; superseded selection is never success", async () => {
  await withUI(async h => {
    await h.click("beta"); await h.key("enter")
    await h.emit("beta", "9007199254740993", "2")
    expect(h.frame()).not.toContain("切换完成")
    expect(await h.reply()).toContain("切换完成")
  })
  await withUI(async h => {
    await h.click("beta"); await h.key("enter"); await h.reply()
    await h.emit("gamma", "9007199254740994", "2")
    expect(h.frame()).toContain("选择已变化")
    expect(h.frame()).not.toContain("切换完成")
    expect(h.posts).toHaveLength(1)
  })
})

test("an intermediate target-account snapshot cannot confirm a later POST generation beyond JS precision", async () => {
  await withUI(async h => {
    await h.click("beta"); await h.key("enter")
    // Another writer visited beta, alpha, then our POST selected beta again.
    // The buffered beta snapshot is real, but is not yet the POST's generation.
    await h.emit("beta", "9007199254740993", "2")
    await h.reply(200, "9007199254740995")
    expect(h.frame()).toContain("等待快照")
    expect(h.frame()).not.toContain("切换完成")
    await h.emit("alpha", "9007199254740994", "3")
    expect(h.frame()).toContain("等待快照")
    await h.emit("beta", "9007199254740995", "4")
    expect(h.frame()).toContain("切换完成 main：beta")
    expect(h.posts).toHaveLength(1)
  })
})

test("ROUTER_TUI_MOUSE=0 disables renderer mouse and row handlers while keyboard still works", async () => {
  await withUI(async h => {
    expect(h.setup.renderer.useMouse).toBe(false)
    await h.click("beta")
    expect(h.frame()).not.toContain("[Enter 确认]")
    await h.key("down"); await h.key("enter")
    expect(h.frame()).toContain(confirmation)
    expect(h.posts).toHaveLength(0)
  }, "0")
})

test("confirmation is a single fixed bottom line even when overview has little content", async () => {
  await withUI(async h => {
    await h.click("beta")
    const lines = h.frame().trimEnd().split("\n")
    expect(lines).toHaveLength(28)
    expect(lines[27]).toContain(confirmation)
    expect(lines.filter(line => line.includes("[Enter 确认]"))).toHaveLength(1)
  })
})

test("selection wait deadline aborts a hung POST/stream confirmation, ignores late receipts, and allows explicit recovery", async () => {
  for (const acknowledged of [false, true]) await withUI(async h => {
    await h.click("beta"); await h.key("enter")
    if (acknowledged) await h.reply()
    await new Promise(resolve => setTimeout(resolve, 100))
    await h.setup.renderOnce()
    expect(h.frame()).toContain("切换未确认")
    expect(h.frame()).toContain("current alpha")
    expect(h.signals[0].aborted).toBe(true)
    if (!acknowledged) await h.reply()
    expect(h.frame()).not.toContain("切换完成")
    expect(h.posts).toHaveLength(1)
    await h.click("beta")
    expect(h.frame()).toContain(confirmation)
  }, "1", 50)
})

test("quitting during a POST aborts the wait without replaying selection", async () => {
  await withUI(async h => {
    await h.click("beta"); await h.key("enter")
    await h.key("q")
    expect(h.signals[0].aborted).toBe(true)
    expect(h.controller.state().phase).toBe("disconnected")
    expect(h.posts).toHaveLength(1)
    await h.reply()
    expect(h.posts).toHaveLength(1)
  })
})

test("all endpoints retain distinct account choices and keyboard scroll reaches later endpoint", async () => {
  const initial = accounts()
  initial.endpoints = Array.from({ length: 8 }, (_, i) => ({ ...initial.endpoints[0], id: `ep${i}`, path_prefix: `/ep${i}` }))
  initial.selections = initial.endpoints.map(e => ({ ...initial.selections[0], endpoint: e.id }))
  await withUI(async h => {
    expect(h.frame()).not.toContain("Endpoint ep7")
    for (let i = 0; i < 22; i++) await h.key("down")
    expect(h.frame()).toContain(">    账号 beta")
    expect(await h.key("enter")).toContain("切换 ep7：alpha → beta？")
    await h.key("enter")
    expect(h.posts[0].url).toBe("http://127.0.0.1:12345/api/v2/endpoints/ep7/selection")
    expect(h.posts[0].body).toBe('{"provider":"beta"}')
  }, "1", 5000, initial)
})

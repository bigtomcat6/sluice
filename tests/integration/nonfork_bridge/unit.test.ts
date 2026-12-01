import { expect, test } from "bun:test"
import { mkdtempSync } from "node:fs"
import { join } from "node:path"
import { Bridge } from "./bridge"
import { newCapability, writeCapability, encodeScope, sameScope } from "./cap"
import { MANAGED_MODEL_ID } from "./constants"
import { PendingSource, RevisionConflict } from "./fake-selection"
import { syntheticBody, syntheticOAuth, syntheticTarget } from "./profile-fixtures"
import { createScopeRuntime, removeScopeRuntime } from "./scope"
import { Trace } from "./trace"
import { applyContext, disableHooks, recordPrompt, sessionAffinity } from "./turnstate"
import { RouterClient, type StrictClaim } from "./router-client"
import type { ScopeKey, Target } from "./contract"

const base = mkdtempSync(join(process.env.NONFORK_BRIDGE_RUN ?? process.env.TMPDIR ?? "/tmp", "nonfork-unit-"))
let sequence = 0

function scope(): ScopeKey {
  return {
    instance: "unit",
    location: base,
    workspaceID: "workspace",
    epoch: `epoch-${++sequence}-${Math.random().toString(36).slice(2, 10)}`,
  }
}

function bridgeOptions(input: {
  scope: ScopeKey
  capability: string
  resolve: Parameters<typeof Bridge>[0]["resolveCredential"]
  router?: RouterClient
  hooksReady?: () => boolean
}) {
  return {
    scope: input.scope,
    capability: input.capability,
    hooksReady: input.hooksReady ?? (() => true),
    resolveCredential: input.resolve,
    router: input.router,
    trace: new Trace(),
    transport: { chatgpt: "http://127.0.0.1:9", openai: "http://127.0.0.1:9" },
  }
}

async function startBridge(options: ReturnType<typeof bridgeOptions>): Promise<Bridge> {
  const bridge = new Bridge(options)
  await bridge.start()
  return bridge
}

function headers(input: {
  scope: ScopeKey
  capability: string
  binding?: string
  session?: string
  body?: string
}): Record<string, string> {
  return {
    "content-type": "application/json",
    "x-modelrouter-bridge-auth": input.capability,
    "x-modelrouter-scope": encodeScope(input.scope),
    ...(input.binding === undefined ? {} : { "x-modelrouter-binding": input.binding }),
    "x-opencode-session-id": input.session ?? "ses_unit",
  }
}

function validWire(): string {
  return JSON.stringify(syntheticBody(MANAGED_MODEL_ID))
}

test("pending source is an atomic revision CAS with non-secret target metadata", async () => {
  const path = join(base, `pending-${++sequence}.json`)
  const source = new PendingSource(path)
  const a = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_a" } })
  const b = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_b" } })
  const first = await source.writeInitial(a)
  expect(first.revision).toBe(0)
  const second = await source.compareAndSet(0, b)
  expect(second.revision).toBe(1)
  expect((await source.read()).target).toEqual(b)
  await expect(source.compareAndSet(0, a)).rejects.toBeInstanceOf(RevisionConflict)
  expect((await source.read()).target).toEqual(b)
  const results = await Promise.allSettled([source.compareAndSet(1, a), source.compareAndSet(1, b)])
  expect(results.filter((result) => result.status === "fulfilled")).toHaveLength(1)
  expect(results.filter((result) => result.status === "rejected")).toHaveLength(1)
  await expect(
    source.compareAndSet(2, {
      ...a,
      metadata: { ...a.metadata, accessToken: "must-not-be-stored" },
    } as Target),
  ).rejects.toThrow(/secret material/)
})

test("the bridge rejects cap, scope, session, binding and wire failures before any resolver or upstream", async () => {
  let resolverCalls = 0
  let upstreamCalls = 0
  const upstream = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: () => {
      upstreamCalls++
      return new Response("data: {}\n\n", { headers: { "content-type": "text/event-stream" } })
    },
  })
  const key = scope()
  const capability = newCapability()
  const bridge = await startBridge({
    ...bridgeOptions({
      scope: key,
      capability,
      resolve: async () => {
        resolverCalls++
        return syntheticOAuth({ methodID: "chatgpt-browser" })
      },
    }),
    transport: { chatgpt: `http://127.0.0.1:${upstream.port}`, openai: `http://127.0.0.1:${upstream.port}` },
  })
  try {
    const target = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_unit" } })
    const handle = bridge.authorize({ sessionID: "ses_unit", humanRoot: "msg_unit", affinity: "ses_unit", target, pendingRevision: 0 })
    const url = `${bridge.url}/v1/responses`

    let response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability: "wrong", binding: handle }), body: validWire() })
    expect(response.status).toBe(401)
    expect(resolverCalls).toBe(0)
    expect(upstreamCalls).toBe(0)

    const other = scope()
    response = await fetch(url, { method: "POST", headers: headers({ scope: other, capability, binding: handle }), body: validWire() })
    expect(response.status).toBe(401)
    expect(resolverCalls).toBe(0)

    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability }), body: validWire() })
    expect(response.status).toBe(409)
    expect(resolverCalls).toBe(0)

    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle, session: "ses_other" }), body: validWire() })
    expect(response.status).toBe(409)
    expect(resolverCalls).toBe(0)

    const invalid = JSON.parse(validWire()) as Record<string, unknown>
    invalid.previous_response_id = "resp_previous"
    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle }), body: JSON.stringify(invalid) })
    expect(response.status).toBe(400)
    expect(resolverCalls).toBe(0)
    expect(upstreamCalls).toBe(0)

    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle }), body: validWire() })
    expect(response.status).toBe(200)
    expect(resolverCalls).toBe(1)
    expect(upstreamCalls).toBe(1)
    expect(bridge.counts.upstreamSends).toBe(1)
  } finally {
    await bridge.close()
    upstream.stop(true)
  }
})

test("a valid binding is still refused when the plugin gate is not ready", async () => {
  let resolverCalls = 0
  let upstreamCalls = 0
  const upstream = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: () => {
      upstreamCalls++
      return new Response("data: {}\n\n")
    },
  })
  const key = scope()
  const capability = newCapability()
  const bridge = await startBridge({
    ...bridgeOptions({
      scope: key,
      capability,
      hooksReady: () => false,
      resolve: async () => {
        resolverCalls++
        return syntheticOAuth({ methodID: "chatgpt-browser" })
      },
    }),
    transport: { chatgpt: `http://127.0.0.1:${upstream.port}`, openai: `http://127.0.0.1:${upstream.port}` },
  })
  try {
    const target = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_gate" } })
    const handle = bridge.authorize({ sessionID: "ses_gate", humanRoot: "msg_gate", affinity: "ses_gate", target, pendingRevision: 0 })
    const response = await fetch(`${bridge.url}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: key, capability, binding: handle, session: "ses_gate" }),
      body: validWire(),
    })
    expect(response.status).toBe(409)
    expect(resolverCalls).toBe(0)
    expect(upstreamCalls).toBe(0)
    expect(bridge.counts.rejected.plugin_not_ready).toBe(1)
  } finally {
    await bridge.close()
    upstream.stop(true)
  }
})

test("bad method and mismatched credential profile fail before an inference send", async () => {
  let upstreamCalls = 0
  const upstream = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: () => {
      upstreamCalls++
      return new Response("data: {}\n\n")
    },
  })
  const key = scope()
  const capability = newCapability()
  let method: "chatgpt-browser" | "chatgpt-token-sharing" = "chatgpt-browser"
  const bridge = await startBridge({
    ...bridgeOptions({
      scope: key,
      capability,
      resolve: async () => syntheticOAuth({ methodID: method }),
    }),
    transport: { chatgpt: `http://127.0.0.1:${upstream.port}`, openai: `http://127.0.0.1:${upstream.port}` },
  })
  try {
    const url = `${bridge.url}/v1/responses`
    const badMethod = {
      ...syntheticTarget({ methodID: "chatgpt-browser" }),
      methodID: "chatgpt-bogus",
    } as unknown as Target
    const badHandle = bridge.authorize({ sessionID: "ses_unit", humanRoot: "msg_bad_method", affinity: "ses_unit", target: badMethod, pendingRevision: 0 })
    let response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: badHandle }), body: validWire() })
    expect(response.status).toBe(502)
    expect(upstreamCalls).toBe(0)

    const target = syntheticTarget({ methodID: "chatgpt-token-sharing", connection: { ...syntheticTarget().connection, id: "cred_mismatch" } })
    const handle = bridge.authorize({ sessionID: "ses_unit", humanRoot: "msg_bad_profile", affinity: "ses_unit", target, pendingRevision: 0 })
    method = "chatgpt-browser"
    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle }), body: validWire() })
    expect(response.status).toBe(502)
    expect(upstreamCalls).toBe(0)
    expect(bridge.counts.rejected.bridge_upstream_failed).toBe(2)
  } finally {
    await bridge.close()
    upstream.stop(true)
  }
})

test("two locations are isolated and closing one listener leaves the other usable", async () => {
  let upstreamA = 0
  let upstreamB = 0
  const serverA = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch: () => { upstreamA++; return new Response("data: {}\n\n") } })
  const serverB = Bun.serve({ hostname: "127.0.0.1", port: 0, fetch: () => { upstreamB++; return new Response("data: {}\n\n") } })
  const keyA = scope()
  const keyB = scope()
  const capA = newCapability()
  const capB = newCapability()
  const bridgeA = await startBridge({
    ...bridgeOptions({ scope: keyA, capability: capA, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }),
    transport: { chatgpt: `http://127.0.0.1:${serverA.port}`, openai: `http://127.0.0.1:${serverA.port}` },
  })
  const bridgeB = await startBridge({
    ...bridgeOptions({ scope: keyB, capability: capB, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }),
    transport: { chatgpt: `http://127.0.0.1:${serverB.port}`, openai: `http://127.0.0.1:${serverB.port}` },
  })
  const urlA = bridgeA.url
  const urlB = bridgeB.url
  try {
    const target = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_iso" } })
    const handleA = bridgeA.authorize({ sessionID: "ses_a", humanRoot: "msg_a", affinity: "ses_a", target, pendingRevision: 0 })
    const handleB = bridgeB.authorize({ sessionID: "ses_b", humanRoot: "msg_b", affinity: "ses_b", target, pendingRevision: 0 })
    let response = await fetch(`${urlA}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: keyA, capability: capA, binding: handleA, session: "ses_a" }),
      body: validWire(),
    })
    expect(response.status).toBe(200)
    response = await fetch(`${urlB}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: keyB, capability: capB, binding: handleB, session: "ses_b" }),
      body: validWire(),
    })
    expect(response.status).toBe(200)
    expect([upstreamA, upstreamB]).toEqual([1, 1])
    await bridgeA.close()
    await expect(fetch(`${urlA}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: keyA, capability: capA, binding: handleA, session: "ses_a" }),
      body: validWire(),
    })).rejects.toBeDefined()
    response = await fetch(`${urlB}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: keyB, capability: capB, binding: handleB, session: "ses_b" }),
      body: validWire(),
    })
    expect(response.status).toBe(200)
    expect([upstreamA, upstreamB]).toEqual([1, 2])
  } finally {
    await bridgeA.close()
    await bridgeB.close()
    serverA.stop(true)
    serverB.stop(true)
  }
})

test("a stale epoch or handle is refused after a listener reload", async () => {
  const key = scope()
  const capability = newCapability()
  const old = await startBridge(bridgeOptions({ scope: key, capability, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }))
  const target = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_stale" } })
  const oldHandle = old.authorize({ sessionID: "ses_stale", humanRoot: "msg_stale", affinity: "ses_stale", target, pendingRevision: 0 })
  await old.close()
  const nextKey = { ...key, epoch: `${key.epoch}-reload` }
  const next = await startBridge(bridgeOptions({ scope: nextKey, capability, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }))
  try {
    let response = await fetch(`${next.url}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: key, capability, binding: oldHandle, session: "ses_stale" }),
      body: validWire(),
    })
    expect(response.status).toBe(401)
    response = await fetch(`${next.url}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: nextKey, capability, binding: oldHandle, session: "ses_stale" }),
      body: validWire(),
    })
    expect(response.status).toBe(409)
    expect(next.counts.rejected.scope_mismatch).toBe(1)
    expect(next.counts.rejected.unknown_binding).toBe(1)
  } finally {
    await next.close()
  }
})

test("an API claim receipt mismatch releases, seals, and never claims the newer selection", async () => {
  const key = scope()
  const capability = newCapability()
  const releases: string[] = []
  const strictCalls: Array<{ body: string; handle: string }> = []
  let claims = 0
  const router = {
    claim: async (): Promise<StrictClaim> => {
      claims++
      return {
        handle: "router-handle",
        binding_id: "binding",
        endpoint: MANAGED_MODEL_ID,
        provider: "b",
        model: MANAGED_MODEL_ID,
        config_revision: "rev-current",
        expires_at: "later",
      }
    },
    release: async (handle: string) => {
      releases.push(handle)
    },
    strict: async (body: string, handle: string) => {
      strictCalls.push({ body, handle })
      return new Response("data: {}\n\n")
    },
  } as unknown as RouterClient
  const bridge = await startBridge(bridgeOptions({ scope: key, capability, resolve: async () => syntheticOAuth(), router }))
  try {
    const target: Target = {
      kind: "api",
      endpoint: MANAGED_MODEL_ID,
      provider: "a",
      model: MANAGED_MODEL_ID,
      configRevision: "rev-frozen",
    }
    const handle = bridge.authorize({ sessionID: "ses_api", humanRoot: "msg_api", affinity: "ses_api", target, pendingRevision: 0 })
    const url = `${bridge.url}/v1/responses`
    let response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle, session: "ses_api" }), body: validWire() })
    expect(response.status).toBe(409)
    expect(releases).toEqual(["router-handle"])
    expect(strictCalls).toHaveLength(0)
    expect(bridge.counts.apiClaims).toBe(1)
    expect(bridge.counts.upstreamSends).toBe(0)
    response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle, session: "ses_api" }), body: validWire() })
    expect(response.status).toBe(409)
    expect(claims).toBe(1)
    expect(strictCalls).toHaveLength(0)
  } finally {
    await bridge.close()
  }
})

test("a release failure seals the turn and does not retry with another target", async () => {
  const key = scope()
  const capability = newCapability()
  let claims = 0
  const router = {
    claim: async (): Promise<StrictClaim> => {
      claims++
      return {
        handle: "router-handle",
        binding_id: "binding",
        endpoint: MANAGED_MODEL_ID,
        provider: "b",
        model: MANAGED_MODEL_ID,
        config_revision: "rev-current",
        expires_at: "later",
      }
    },
    release: async () => {
      throw new Error("release unavailable")
    },
    strict: async () => new Response("data: {}\n\n"),
  } as unknown as RouterClient
  const bridge = await startBridge(bridgeOptions({ scope: key, capability, resolve: async () => syntheticOAuth(), router }))
  try {
    const target: Target = {
      kind: "api",
      endpoint: MANAGED_MODEL_ID,
      provider: "a",
      model: MANAGED_MODEL_ID,
      configRevision: "rev-frozen",
    }
    const handle = bridge.authorize({ sessionID: "ses_release", humanRoot: "msg_release", affinity: "ses_release", target, pendingRevision: 0 })
    const url = `${bridge.url}/v1/responses`
    const response = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle, session: "ses_release" }), body: validWire() })
    expect(response.status).toBe(409)
    expect(bridge.counts.releaseFailures).toBe(1)
    const again = await fetch(url, { method: "POST", headers: headers({ scope: key, capability, binding: handle, session: "ses_release" }), body: validWire() })
    expect(again.status).toBe(409)
    expect(claims).toBe(1)
    expect(bridge.counts.rejected.sealed_binding).toBe(1)
  } finally {
    await bridge.close()
  }
})

test("the context hook finds only a registered human root and seals an unrecoverable old root without reading new pending", async () => {
  const key = scope()
  const capability = newCapability()
  const authority = new PendingSource(join(base, `pending-turn-${++sequence}.json`))
  const targetA = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_turn_a" } })
  const targetB = syntheticTarget({ methodID: "chatgpt-browser", connection: { ...syntheticTarget().connection, id: "cred_turn_b" } })
  await authority.writeInitial(targetA)
  const bridge = await startBridge(bridgeOptions({ scope: key, capability, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }))
  const runtime = createScopeRuntime({
    id: `scope-turn-${++sequence}`,
    scope: key,
    authority,
    resolver: {} as never,
    trace: new Trace(),
    bridgeConfig: {
      capabilityFile: join(base, `cap-turn-${sequence}.json`),
      transport: { chatgpt: "http://127.0.0.1:9", openai: "http://127.0.0.1:9" },
    },
    sessionInfo: async (sessionID) => ({ id: sessionID, parentID: "ses_parent_turn" }),
  })
  runtime.bridge = bridge
  runtime.hooks.ready = true
  try {
    recordPrompt(runtime, { sessionID: "ses_turn", messageID: "msg_human" })
    const event: Parameters<typeof applyContext>[1] = {
      sessionID: "ses_turn",
      model: { providerID: "modelrouter-managed", id: MANAGED_MODEL_ID },
      messages: [
        { id: "msg_synthetic", role: "user" },
        { id: "msg_human", role: "user" },
      ],
      options: {},
    }
    const options = await applyContext(runtime, event)
    const binding = options.managedBinding as { handle: string; epoch: string }
    expect(binding.epoch).toBe(key.epoch)
    expect(bridge.get(binding.handle)?.humanRoot).toBe("msg_human")
    expect(bridge.get(binding.handle)?.affinity).toBe("ses_parent_turn")
    expect(bridge.get(binding.handle)?.affinity).not.toBe("msg_human")
    expect(bridge.get(binding.handle)?.target).toEqual(targetA)

    const continued = await applyContext(runtime, { ...event, messages: [...(event.messages ?? []), { id: "msg_synthetic_2", role: "user" }], options: {} })
    expect((continued.managedBinding as { handle: string }).handle).toBe(binding.handle)

    recordPrompt(runtime, { sessionID: "ses_turn", messageID: "msg_human_2" })
    await authority.compareAndSet(0, targetB)
    const next = await applyContext(runtime, {
      sessionID: "ses_turn",
      model: { providerID: "modelrouter-managed", id: MANAGED_MODEL_ID },
      messages: [
        { id: "msg_human", role: "user" },
        { id: "msg_human_2", role: "user" },
      ],
      options: {},
    })
    expect((next.managedBinding as { handle: string }).handle).not.toBe(binding.handle)
    expect(bridge.get((next.managedBinding as { handle: string }).handle)?.target).toEqual(targetB)
    expect(bridge.get((next.managedBinding as { handle: string }).handle)?.affinity).toBe("ses_parent_turn")

    await expect(
      applyContext(runtime, {
        sessionID: "ses_turn",
        model: { providerID: "modelrouter-managed", id: MANAGED_MODEL_ID },
        messages: [{ id: "msg_unregistered", role: "user" }],
        options: {},
      }),
    ).rejects.toThrow(/human root/)

    const nextBridge = await startBridge(bridgeOptions({ scope: { ...key, epoch: `${key.epoch}-next` }, capability, resolve: async () => syntheticOAuth({ methodID: "chatgpt-browser" }) }))
    runtime.bridge = nextBridge
    const before = (await authority.read()).revision
    await expect(
      applyContext(runtime, {
        sessionID: "ses_turn",
        model: { providerID: "modelrouter-managed", id: MANAGED_MODEL_ID },
        messages: [{ id: "msg_human", role: "user" }],
        options: {},
      }),
    ).rejects.toThrow(/not recoverable/)
    expect((await authority.read()).revision).toBe(before)
    await nextBridge.close()
  } finally {
    disableHooks(runtime, "test")
    await expect(
      applyContext(runtime, {
        sessionID: "ses_turn",
        model: { providerID: "modelrouter-managed", id: MANAGED_MODEL_ID },
        messages: [{ id: "msg_human", role: "user" }],
        options: {},
      }),
    ).rejects.toThrow(/disabled/)
    await bridge.close()
    removeScopeRuntime(runtime.id)
  }
})

test("the managed provider package refuses an invalid cap or non-loopback base URL", async () => {
  const { model } = await import("./managed-provider")
  const key = scope()
  const baseSettings = {
    baseURL: "http://127.0.0.1:1/v1",
    capabilityFile: join(base, "missing-cap.json"),
    scope: key,
    include: [],
  }
  expect(() => model(MANAGED_MODEL_ID, baseSettings)).toThrow(/capability/)
  const path = join(base, `cap-provider-${++sequence}.json`)
  const capability = newCapability()
  await writeCapability(path, { version: 1, scope: key, capability })
  expect(() => model(MANAGED_MODEL_ID, { ...baseSettings, capabilityFile: path, baseURL: "https://api.openai.com/v1" })).toThrow(/loopback/)
  expect(() => model(MANAGED_MODEL_ID, { ...baseSettings, capabilityFile: path, include: ["reasoning.encrypted_content"] })).toThrow(/include/)
  expect(model(MANAGED_MODEL_ID, { ...baseSettings, capabilityFile: path })).toBeDefined()
})

test("session affinity follows the public parent/fork/session rule, not the human root", () => {
  expect(sessionAffinity({ id: "ses_root" })).toBe("ses_root")
  expect(sessionAffinity({ id: "ses_child", parentID: "ses_parent" })).toBe("ses_parent")
  expect(sessionAffinity({ id: "ses_fork", fork: { sessionID: "ses_source" } })).toBe("ses_source")
  expect(
    sessionAffinity({ id: "ses_child", parentID: "ses_parent", fork: { sessionID: "ses_source" } }),
  ).toBe("ses_parent")
  expect(() => sessionAffinity({ id: "ses_bad", parentID: "" })).toThrow(/parent/)
  expect(() => sessionAffinity({ id: "ses_bad", fork: { sessionID: "" } })).toThrow(/fork/)
})

test("a claim receipt that arrives after close is released and never reaches the data edge", async () => {
  const releases: string[] = []
  let strictCalls = 0
  let claimReceived!: () => void
  let releaseClaim!: () => void
  const claimSeen = new Promise<void>((resolve) => {
    claimReceived = resolve
  })
  const claimGate = new Promise<void>((resolve) => {
    releaseClaim = resolve
  })
  const receipt: StrictClaim = {
    handle: "late-claim-handle",
    binding_id: "binding",
    endpoint: MANAGED_MODEL_ID,
    provider: "a",
    model: MANAGED_MODEL_ID,
    config_revision: "rev-frozen",
    expires_at: "later",
  }
  const control = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: async (request) => {
      const path = new URL(request.url).pathname
      if (path === "/api/v3/opencode/plugin/claims") {
        claimReceived()
        await claimGate
        return Response.json(receipt)
      }
      if (path === "/api/v3/opencode/plugin/release") {
        const body = (await request.json()) as { handle?: unknown }
        if (typeof body.handle === "string") releases.push(body.handle)
        return Response.json({ released: true })
      }
      return new Response("not found", { status: 404 })
    },
  })
  const data = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: () => {
      strictCalls++
      return new Response("data: {}\n\n", { headers: { "content-type": "text/event-stream" } })
    },
  })
  const client = new RouterClient({
    controlURL: `http://127.0.0.1:${control.port}`,
    dataURL: `http://127.0.0.1:${data.port}`,
    controlToken: "synthetic-control",
    dataToken: "synthetic-data",
  })
  client.capability = "synthetic-capability"
  client.scopeID = "synthetic-scope"
  const key = scope()
  const capability = newCapability()
  const bridge = await startBridge(bridgeOptions({ scope: key, capability, resolve: async () => syntheticOAuth(), router: client }))
  try {
    const target: Target = {
      kind: "api",
      endpoint: MANAGED_MODEL_ID,
      provider: "a",
      model: MANAGED_MODEL_ID,
      configRevision: "rev-frozen",
    }
    const handle = bridge.authorize({
      sessionID: "ses_late",
      humanRoot: "msg_late",
      affinity: "ses_late",
      target,
      pendingRevision: 0,
    })
    const binding = bridge.get(handle)!
    const pending = fetch(`${bridge.url}/v1/responses`, {
      method: "POST",
      headers: headers({ scope: key, capability, binding: handle, session: "ses_late" }),
      body: validWire(),
    }).catch(() => undefined)
    await claimSeen
    await bridge.close()
    releaseClaim()
    await pending
    for (let attempt = 0; attempt < 100 && releases.length === 0; attempt++) await Bun.sleep(5)
    expect(releases).toEqual(["late-claim-handle"])
    expect(strictCalls).toBe(0)
    expect(bridge.counts.upstreamSends).toBe(0)
    expect(bridge.counts.releaseFailures).toBe(0)
    expect(binding.apiHandle).toBeUndefined()
    expect(binding.state).toBe("sealed")
    expect(bridge.get(handle)).toBeUndefined()
  } finally {
    await bridge.close()
    control.stop(true)
    data.stop(true)
  }
})

test("the bridge-only capability file is private and scope-bound", async () => {
  const path = join(base, `cap-${++sequence}.json`)
  const key = scope()
  const capability = newCapability()
  await writeCapability(path, { version: 1, scope: key, capability })
  expect(sameScope(key, key)).toBe(true)
  expect(sameScope(key, { ...key, epoch: `${key.epoch}-x` })).toBe(false)
  const { readCapability, readCapabilitySync } = await import("./cap")
  await expect(readCapability(path, key)).resolves.toMatchObject({ capability })
  await expect(readCapability(path, { ...key, epoch: `${key.epoch}-x` })).rejects.toThrow(/scope/)
  const { chmodSync } = await import("node:fs")
  chmodSync(path, 0o644)
  expect(() => readCapabilitySync(path, key)).toThrow(/private/)
})

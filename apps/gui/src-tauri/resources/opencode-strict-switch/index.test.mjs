import assert from "node:assert/strict"
import { mkdtemp, readFile, rename, rm, writeFile } from "node:fs/promises"
import { createServer } from "node:http"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { after, before, test } from "node:test"
import plugin from "./index.js"

const CAPABILITY = "A".repeat(43)
const DATA_URL = "http://127.0.0.1:18787"
const DATA_BASE = `${DATA_URL}/v1`

function scopedProviders(providerID) {
  if (["sluice", "model-router", "local-router"].includes(providerID))
    return ["sluice", "model-router", "local-router"]
  return [providerID]
}

function defaultModelInfos(options) {
  if (typeof options.provider_id !== "string" || !Array.isArray(options.models)) return []
  return scopedProviders(options.provider_id).flatMap((providerID) =>
    options.models
      .filter((id) => typeof id === "string" && id.length > 0)
      .map((id) => ({ providerID, id, enabled: true, type: "chat" })),
  )
}

function makeEditor(models, providerBaseURLs) {
  let current = models.map((model) => ({ ...model, ...(model.settings ? { settings: { ...model.settings } } : {}) }))
  const removed = []
  const providers = new Map()
  for (const model of models) {
    if (providers.has(model.providerID)) continue
    const override = providerBaseURLs.get(model.providerID)
    const baseURL = override === undefined ? DATA_BASE : override
    providers.set(model.providerID, {
      provider: { id: model.providerID, settings: baseURL === null ? {} : { baseURL } },
      models: new Map(),
    })
  }
  return {
    removed,
    list(providerID) {
      return current.filter((model) => providerID === undefined || model.providerID === providerID)
    },
    get(providerID, modelID) {
      return current.find((model) => model.providerID === providerID && model.id === modelID)
    },
    remove(providerID, modelID) {
      const index = current.findIndex((model) => model.providerID === providerID && model.id === modelID)
      if (index < 0) return
      removed.push(`${providerID}/${modelID}`)
      current.splice(index, 1)
    },
    provider: {
      get(providerID) { return providers.get(providerID) },
      list() { return [...providers.values()] },
    },
  }
}

function fakeContext(options, setup = {}) {
  const storage = setup.storage ?? new Map()
  const failHooks = setup.failHooks ?? new Set()
  const models = setup.models ?? defaultModelInfos(options)
  const providerBaseURLs = setup.providerBaseURLs ?? new Map()
  const hooks = new Map()
  const registrations = []
  const transformRegistrations = []
  let transform
  let editor = makeEditor(models, providerBaseURLs)
  const context = {
    options,
    storage: {
      get: async (key) => storage.get(key),
      set: async (key, value) => { await storage.set(key, structuredClone(value)) },
    },
    session: {
      hook: async (name, callback, registrationOptions) => {
        if (failHooks.has(name)) throw new Error(`hook ${name} registration failure`)
        const registration = { name, callback, options: registrationOptions }
        hooks.set(name, callback)
        registrations.push(registration)
        return {
          dispose: async () => {
            const index = registrations.indexOf(registration)
            if (index >= 0) registrations.splice(index, 1)
            if (hooks.get(name) === callback) hooks.delete(name)
          },
        }
      },
    },
    model: {
      transform: async (callback) => {
        if (failHooks.has("model.transform")) throw new Error("model transform registration failure")
        transform = callback
        editor = makeEditor(models, providerBaseURLs)
        callback(editor)
        const registration = { name: "model.transform", callback }
        transformRegistrations.push(registration)
        return {
          dispose: async () => {
            const index = transformRegistrations.indexOf(registration)
            if (index >= 0) transformRegistrations.splice(index, 1)
            if (transform === callback) transform = undefined
          },
        }
      },
      reload: async () => {
        editor = makeEditor(models, providerBaseURLs)
        transform?.(editor)
      },
    },
    hooks,
    registrations,
    transformRegistrations,
    storageMap: storage,
    get editor() { return editor },
    runTransform() {
      editor = makeEditor(models, providerBaseURLs)
      transform?.(editor)
      return editor
    },
  }
  return context
}

function startCore(handler) {
  const calls = []
  const server = createServer(async (req, res) => {
    let raw = ""
    for await (const chunk of req) raw += chunk
    const record = { method: req.method, url: req.url, capability: req.headers["x-modelrouter-scope-capability"], body: raw ? JSON.parse(raw) : null }
    calls.push(record)
    const result = handler(record)
    res.writeHead(result.status ?? 200, { "content-type": "application/json" })
    res.end(JSON.stringify(result.body ?? {}))
  })
  return new Promise((resolve) => server.listen(0, "127.0.0.1", () => resolve({ server, calls, url: `http://127.0.0.1:${server.address().port}` })))
}

async function pairFile(dir, url, scopeID = "a".repeat(32), dataURL = DATA_URL) {
  const path = join(dir, `scope-${scopeID}-${Math.random().toString(16).slice(2)}.json`)
  await writeFile(path, JSON.stringify({ version: 2, scope_id: scopeID, instance_id: "opencode-1", location: "/workspace", core_url: url, data_url: dataURL, capability: CAPABILITY }), { mode: 0o600 })
  return path
}

function primaryEvent(sessionID, model, options = {}) {
  const method = options.method ?? "POST"
  const request = new Request(options.url ?? `${DATA_BASE}/chat/completions`, {
    method,
    redirect: options.redirect ?? "follow",
    headers: {
      ...(options.authorization === undefined ? { authorization: "Bearer data-token" } : options.authorization ? { authorization: options.authorization } : {}),
      ...(options.headers ?? {}),
    },
    ...(method === "GET" ? {} : { body: "{}" }),
  })
  return { sessionID, kind: options.kind ?? "primary", model, request }
}

function contextEvent(sessionID, model, messages) {
  return { sessionID, model, messages, options: {}, system: [], tools: {} }
}

const STATE_KEY = "strict-state-v3"
const turnKeyOf = (session, root) => [session, root].join("\u0000")

let claimNumber = 0
function claimHandler(record) {
  if (record.url === "/api/v3/opencode/plugin/claims") {
    claimNumber += 1
    return { body: { handle: `${"b".repeat(41)}${String(claimNumber).padStart(2, "0")}`, binding_id: "c".repeat(32), endpoint: "chat", provider: "account-a", model: "deepseek-v4.1-flash", config_revision: "d".repeat(64), expires_at: "2026-11-13T12:30:00Z" } }
  }
  if (record.url === "/api/v3/opencode/plugin/catalog") return { body: { published: true } }
  if (record.url === "/api/v3/opencode/plugin/release") return { body: { released: true } }
  return { status: 404, body: { error: { code: "not_found" } } }
}

let dir
let core
before(async () => {
  dir = await mkdtemp(join(tmpdir(), "mr-strict-plugin-"))
  core = await startCore(claimHandler)
})
after(async () => {
  await new Promise((resolve) => core.server.close(resolve))
  await rm(dir, { recursive: true, force: true })
})

test("first actual context claims once and every primary step carries the frozen handle", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  assert.ok(cleanup)
  const model = { providerID: "local-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID: "session-1", messageID: "user-1", delivery: "queue" })
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  await context.hooks.get("context")(contextEvent("session-1", model, [{ id: "user-1", role: "user" }]))
  let claims = core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims")
  assert.equal(claims.length, 1)
  assert.equal(claims[0].capability, CAPABILITY)
  assert.equal(claims[0].url.includes(CAPABILITY), false)
  // The continuation context receives a new model reference but the same
  // frozen root/handle.
  const continuationModel = { providerID: "local-router", id: "chat" }
  await context.hooks.get("context")(contextEvent("session-1", continuationModel, [{ id: "user-1", role: "user" }, { id: "assistant-1", role: "assistant" }]))
  claims = core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims")
  assert.equal(claims.length, 1)
  const first = primaryEvent("session-1", model)
  await context.hooks.get("http.request")(first)
  const continuation = primaryEvent("session-1", continuationModel)
  await context.hooks.get("http.request")(continuation)
  assert.match(first.request.headers.get("x-modelrouter-strict-handle"), /^b{41}[0-9]{2}$/)
  assert.equal(continuation.request.headers.get("x-modelrouter-strict-handle"), first.request.headers.get("x-modelrouter-strict-handle"))
  // New human root claims the current selection once.
  await context.hooks.get("prompt")({ sessionID: "session-1", messageID: "user-2", delivery: "queue" })
  await context.hooks.get("context")(contextEvent("session-1", model, [{ id: "user-2", role: "user" }]))
  claims = core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims")
  assert.equal(claims.length, 2)
  const catalog = core.calls.find((call) => call.url === "/api/v3/opencode/plugin/catalog")
  assert.ok(catalog)
  assert.equal(catalog.body.entries.some((entry) => entry.kind === "subscription" && entry.status === "unsupported"), true)
  assert.equal(JSON.stringify(catalog.body).includes(CAPABILITY), false)
  await cleanup()
})

test("a continuation without a stored binding refuses instead of claiming current", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  await plugin.setup(context)
  await context.hooks.get("prompt")({ sessionID: "session-2", messageID: "user-1", delivery: "queue" })
  await assert.rejects(
    context.hooks.get("context")(contextEvent("session-2", { providerID: "local-router", id: "chat" }, [{ id: "user-1", role: "user" }, { id: "assistant-1", role: "assistant" }])),
    /continuation binding is unavailable/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
})

test("a user message not registered by the public prompt hook is not a human root", async () => {
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  await plugin.setup(context)
  await assert.rejects(
    context.hooks.get("context")(contextEvent("session-user", { providerID: "local-router", id: "chat" }, [{ id: "tool-user", role: "user" }])),
    /human root is unavailable/,
  )
  // The prompt hook registers a root but never claims or freezes at prompt time.
  await context.hooks.get("prompt")({ sessionID: "session-real", messageID: "real-user", delivery: "queue" })
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
})

test("plugin reload reuses the durable binding for the same turn", async () => {
  claimNumber = 0
  core.calls.length = 0
  const storage = new Map()
  const first = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage })
  const cleanup = await plugin.setup(first)
  const model = { providerID: "local-router", id: "chat" }
  await first.hooks.get("prompt")({ sessionID: "session-3", messageID: "user-1", delivery: "queue" })
  await first.hooks.get("context")(contextEvent("session-3", model, [{ id: "user-1", role: "user" }]))
  const before = core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length
  await cleanup()
  const reloaded = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage })
  await plugin.setup(reloaded)
  await reloaded.hooks.get("context")(contextEvent("session-3", { providerID: "local-router", id: "chat" }, [{ id: "user-1", role: "user" }, { id: "tool-1", role: "tool" }]))
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, before)
  const event = primaryEvent("session-3", { providerID: "local-router", id: "chat" })
  await reloaded.hooks.get("http.request")(event)
  assert.ok(event.request.headers.get("x-modelrouter-strict-handle"))
})

test("auxiliary and websocket requests are refused, not silently routed", async () => {
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  await plugin.setup(context)
  const model = { providerID: "local-router", id: "chat" }
  await assert.rejects(context.hooks.get("http.request")(primaryEvent("session-4", model, { kind: "title" })), /unsupported request kind/)
  await assert.rejects(context.hooks.get("experimental.ws.handshake")({ sessionID: "session-4", model }), /websocket transport is unsupported/)
  // An unmanaged provider is not intercepted.
  await context.hooks.get("http.request")(primaryEvent("session-4", { providerID: "other", id: "chat" }, { kind: "title" }))
  await context.hooks.get("experimental.ws.handshake")({ sessionID: "session-4", model: { providerID: "other", id: "chat" } })
})

test("claim failure is terminal for the same turn", async () => {
  claimNumber = 0
  const failing = await startCore((record) => record.url.endsWith("/claims") ? { status: 409, body: { error: { code: "selection_missing" } } } : claimHandler(record))
  try {
    const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, failing.url) })
    await plugin.setup(context)
    const model = { providerID: "local-router", id: "chat" }
    await context.hooks.get("prompt")({ sessionID: "session-5", messageID: "user-1", delivery: "queue" })
    const event = contextEvent("session-5", model, [{ id: "user-1", role: "user" }])
    await assert.rejects(context.hooks.get("context")(event), /claim selection_missing/)
    await assert.rejects(context.hooks.get("context")(event), /previous claim failed/)
    assert.equal(failing.calls.filter((call) => call.url.endsWith("/claims")).length, 1)
  } finally {
    await new Promise((resolve) => failing.server.close(resolve))
  }
})

test("queued prompt registers only; first actual context freezes the then-current selection", async () => {
  let selection = "account-a"
  let issued = 0
  const ordered = await startCore((record) => {
    if (record.url === "/api/v3/opencode/plugin/claims") {
      issued += 1
      return { body: { handle: `${"b".repeat(41)}${String(issued).padStart(2, "0")}`, binding_id: "c".repeat(32), endpoint: "chat", provider: selection, model: "deepseek", config_revision: "d".repeat(64), expires_at: "2026-11-13T12:30:00Z" } }
    }
    if (record.url === "/api/v3/opencode/plugin/catalog") return { body: { published: true } }
    if (record.url === "/api/v3/opencode/plugin/release") return { body: { released: true } }
    return { status: 404, body: { error: { code: "not_found" } } }
  })
  try {
    const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, ordered.url) })
    await plugin.setup(context)
    const sessionID = "session-queue"
    const model = { providerID: "local-router", id: "chat" }
    await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
    await context.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }]))
    const first = primaryEvent(sessionID, model)
    await context.hooks.get("http.request")(first)

    // U2 is queued while U1 is still running: prompt registration must not
    // claim or freeze the selection.
    await context.hooks.get("prompt")({ sessionID, messageID: "u2", delivery: "queue" })
    assert.equal(ordered.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 1)
    selection = "account-b"

    // U1's tool continuation gets a fresh model reference and still reuses A.
    const continuationModel = { providerID: "local-router", id: "chat" }
    await context.hooks.get("context")(contextEvent(sessionID, continuationModel, [{ id: "u1", role: "user" }, { id: "assistant-1", role: "assistant" }, { id: "tool-1", role: "tool" }]))
    const continuation = primaryEvent(sessionID, continuationModel)
    await context.hooks.get("http.request")(continuation)
    assert.equal(continuation.request.headers.get("x-modelrouter-strict-handle"), first.request.headers.get("x-modelrouter-strict-handle"))

    // U2's first real context now freezes the new current selection B.
    const queuedModel = { providerID: "local-router", id: "chat" }
    await context.hooks.get("context")(contextEvent(sessionID, queuedModel, [{ id: "u1", role: "user" }, { id: "assistant-1", role: "assistant" }, { id: "u2", role: "user" }]))
    const queued = primaryEvent(sessionID, queuedModel)
    await context.hooks.get("http.request")(queued)
    assert.notEqual(queued.request.headers.get("x-modelrouter-strict-handle"), first.request.headers.get("x-modelrouter-strict-handle"))
    const claims = ordered.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims")
    assert.deepEqual(claims.map((call) => call.body.human_root), ["u1", "u2"])
    assert.equal(issued, 2)
  } finally {
    await new Promise((resolve) => ordered.server.close(resolve))
  }
})

test("prompt registration rejects invalid identities and does not read a selection", async () => {
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  await plugin.setup(context)
  await assert.rejects(context.hooks.get("prompt")({ sessionID: "session-x", messageID: "", delivery: "queue" }), /human prompt identity is invalid/)
  await assert.rejects(context.hooks.get("prompt")({ sessionID: "", messageID: "u1", delivery: "queue" }), /human prompt identity is invalid/)
  await assert.rejects(context.hooks.get("prompt")({ sessionID: "session-x" }), /human prompt identity is invalid/)
})

test("missing or invalid capability options keep scoped fail-closed guards and disable managed models", async () => {
  core.calls.length = 0
  const invalidPath = join(dir, "invalid-scope.json")
  await writeFile(invalidPath, "{not json", { mode: 0o600 })
  for (const capabilityOptions of [{}, { capability_file: null }, { capability_file: 42 }, { capability_file: {} }, { capability_file: join(dir, "absent-scope.json") }, { capability_file: invalidPath }]) {
    const context = fakeContext({ provider_id: "local-router", models: ["chat"], ...capabilityOptions })
    const cleanup = await plugin.setup(context)
    assert.ok(cleanup)
    for (const name of ["context", "http.request", "experimental.ws.handshake", "prompt"]) {
      assert.equal(context.registrations.filter((entry) => entry.name === name).length, 1)
    }
    assert.deepEqual(context.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
    const model = { providerID: "local-router", id: "chat" }
    const http = primaryEvent("session-guard", model)
    await assert.rejects(context.hooks.get("http.request")(http), /initialization failed/)
    assert.equal(http.request.headers.get("x-modelrouter-strict-handle"), null)
    await assert.rejects(
      context.hooks.get("experimental.ws.handshake")({ sessionID: "session-guard", model }),
      /websocket transport is unsupported/,
    )
    await assert.rejects(
      context.hooks.get("context")(contextEvent("session-guard", model, [{ id: "u1", role: "user" }])),
      /initialization failed/,
    )
    for (const unrelated of [{ providerID: "other", id: "chat" }, { providerID: "local-router", id: "unmanaged" }]) {
      await context.hooks.get("context")(contextEvent("session-guard", unrelated, []))
      await context.hooks.get("http.request")(primaryEvent("session-guard", unrelated))
      await context.hooks.get("experimental.ws.handshake")({ sessionID: "session-guard", model: unrelated })
    }
    await cleanup()
  }
  assert.equal(core.calls.length, 0)
})

test("configuration without explicit managed provider and models remains a no-op", async () => {
  for (const options of [{}, { provider_id: "local-router" }, { models: ["chat"] }]) {
    const context = fakeContext(options)
    const cleanup = await plugin.setup(context)
    assert.equal(context.hooks.size, 0)
    assert.equal(context.transformRegistrations.length, 0)
    await cleanup()
  }
})

test("a partial hook-registration failure never discards an installed guard and disables models", async () => {
  core.calls.length = 0
  const wsFailure = fakeContext(
    { provider_id: "local-router", models: ["chat"] },
    { failHooks: new Set(["experimental.ws.handshake"]) },
  )
  const wsCleanup = await plugin.setup(wsFailure)
  assert.equal(wsFailure.hooks.has("context"), true)
  assert.equal(wsFailure.hooks.has("http.request"), true)
  assert.equal(wsFailure.hooks.has("experimental.ws.handshake"), false)
  assert.deepEqual(wsFailure.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
  const wsRequest = primaryEvent("session-partial", { providerID: "local-router", id: "chat" })
  await assert.rejects(
    wsFailure.hooks.get("http.request")(wsRequest),
    /initialization failed/,
  )
  assert.equal(wsRequest.request.headers.get("x-modelrouter-strict-handle"), null)

  const contextFailure = fakeContext(
    { provider_id: "local-router", models: ["chat"], capability_file: null },
    { failHooks: new Set(["context"]) },
  )
  const contextCleanup = await plugin.setup(contextFailure)
  assert.equal(contextFailure.hooks.has("context"), false)
  assert.equal(contextFailure.hooks.has("http.request"), true)
  assert.deepEqual(contextFailure.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
  const httpRequest = primaryEvent("session-partial", { providerID: "local-router", id: "chat" })
  await assert.rejects(
    contextFailure.hooks.get("http.request")(httpRequest),
    /initialization failed/,
  )
  assert.equal(httpRequest.request.headers.get("x-modelrouter-strict-handle"), null)

  // A valid pairing with a missing prompt guard is still fail-closed: the
  // context guard refuses before any claim or send.
  const promptFailure = fakeContext(
    { provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) },
    { failHooks: new Set(["prompt"]) },
  )
  const promptCleanup = await plugin.setup(promptFailure)
  assert.equal(promptFailure.hooks.has("http.request"), true)
  assert.deepEqual(promptFailure.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
  await assert.rejects(
    promptFailure.hooks.get("context")(contextEvent("session-prompt", { providerID: "local-router", id: "chat" }, [{ id: "u1", role: "user" }])),
    /initialization failed/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/catalog").length, 0)

  await wsCleanup()
  await contextCleanup()
  await promptCleanup()
})

test("a model transform registration failure keeps all managed models refused", async () => {
  core.calls.length = 0
  const context = fakeContext(
    { provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) },
    { failHooks: new Set(["model.transform"]) },
  )
  const cleanup = await plugin.setup(context)
  assert.equal(context.hooks.has("http.request"), true)
  await assert.rejects(
    context.hooks.get("context")(contextEvent("session-transform", { providerID: "local-router", id: "chat" }, [{ id: "u1", role: "user" }])),
    /initialization failed/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/catalog").length, 0)
  await cleanup()
})

test("when all session hooks fail, the remaining transform disables all router prefixes", async () => {
  const context = fakeContext(
    { provider_id: "local-router", models: ["chat"], capability_file: join(dir, "absent-scope.json") },
    { failHooks: new Set(["context", "http.request", "experimental.ws.handshake", "prompt"]) },
  )
  const cleanup = await plugin.setup(context)
  assert.deepEqual(context.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
  await cleanup()
  context.model = undefined
  await assert.rejects(plugin.setup(context), /cannot guarantee.*do not use/i)
})

test("the same human root cannot switch endpoint or model to claim another pending target", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat", "chat2"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  const sessionID = "session-target"
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, { providerID: "local-router", id: "chat" }, [{ id: "u1", role: "user" }]))
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 1)
  await assert.rejects(
    context.hooks.get("context")(contextEvent(sessionID, { providerID: "local-router", id: "chat2" }, [{ id: "u1", role: "user" }, { id: "tool-1", role: "tool" }])),
    /target changed/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 1)
  const event = primaryEvent(sessionID, { providerID: "local-router", id: "chat2" })
  await assert.rejects(context.hooks.get("http.request")(event), /no binding/)
  assert.equal(event.request.headers.get("x-modelrouter-strict-handle"), null)
  await cleanup()
})

test("a claimed attempt survives reload and cannot claim a later pending selection", async () => {
  const storage = new Map()
  const failing = await startCore((record) => record.url === "/api/v3/opencode/plugin/claims" ? { status: 409, body: { error: { code: "selection_missing" } } } : claimHandler(record))
  try {
    const first = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, failing.url) }, { storage })
    const firstCleanup = await plugin.setup(first)
    const sessionID = "session-reload"
    const model = { providerID: "local-router", id: "chat" }
    await first.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
    const event = contextEvent(sessionID, model, [{ id: "u1", role: "user" }])
    await assert.rejects(first.hooks.get("context")(event), /claim selection_missing/)
    assert.equal(failing.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 1)
    await firstCleanup()

    const success = await startCore(claimHandler)
    try {
      // The reloaded context also changes the endpoint/model. The terminal
      // record still wins: the same root never claims the later pending target.
      const reloaded = fakeContext({ provider_id: "local-router", models: ["chat", "chat2"], capability_file: await pairFile(dir, success.url) }, { storage })
      const reloadedCleanup = await plugin.setup(reloaded)
      const changedModel = { providerID: "local-router", id: "chat2" }
      await assert.rejects(
        reloaded.hooks.get("context")(contextEvent(sessionID, changedModel, [{ id: "u1", role: "user" }])),
        /previous claim failed/,
      )
      assert.equal(success.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
      const request = primaryEvent(sessionID, changedModel)
      await assert.rejects(reloaded.hooks.get("http.request")(request), /no binding/)
      assert.equal(request.request.headers.get("x-modelrouter-strict-handle"), null)
      await reloadedCleanup()
    } finally {
      await new Promise((resolve) => success.server.close(resolve))
    }
  } finally {
    await new Promise((resolve) => failing.server.close(resolve))
  }
})

test("a persisted attempt without a definite handle refuses instead of guessing", async () => {
  core.calls.length = 0
  const storage = new Map()
  const sessionID = "session-crash"
  const root = "u1"
  storage.set(STATE_KEY, {
    version: 3,
    scope_id: "a".repeat(32),
    turns: { [turnKeyOf(sessionID, root)]: { status: "attempted", session: sessionID, root, endpoint: "chat", model: "chat", provider: "local-router" } },
    prompts: { [root]: sessionID },
  })
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage })
  const cleanup = await plugin.setup(context)
  await assert.rejects(
    context.hooks.get("context")(contextEvent(sessionID, { providerID: "local-router", id: "chat" }, [{ id: root, role: "user" }])),
    /previous claim failed/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  await cleanup()
})

test("an attempted write failure cannot turn a disk-restored prompt into a fresh claim", async () => {
  const stateDir = await mkdtemp(join(dir, "state-"))
  const statePath = join(stateDir, "state.json")
  let failWrite = false
  const storage = {
    async get() {
      try { return JSON.parse(await readFile(statePath, "utf8")) } catch (error) {
        if (error.code === "ENOENT") return undefined
        throw error
      }
    },
    async set(_key, value) {
      const next = join(stateDir, "next.json")
      await writeFile(next, JSON.stringify(value), { mode: 0o600 })
      // A real failed atomic rename leaves the last successful prompt on disk.
      await rename(next, failWrite ? stateDir : statePath)
    },
  }
  let selection = "account-a"
  const server = await startCore((record) => record.url.endsWith("/claims")
    ? { body: { handle: (selection === "account-a" ? "a" : "b").repeat(43), provider: selection } }
    : claimHandler(record))
  try {
    const options = { provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, server.url) }
    const sessionID = "session-write-failure"
    const event = (root, model) => contextEvent(sessionID, model, [{ id: root, role: "user" }])
    const first = fakeContext(options, { storage })
    const firstCleanup = await plugin.setup(first)
    await first.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
    const promptOnDisk = await readFile(statePath, "utf8")
    assert.deepEqual(JSON.parse(promptOnDisk).prompts, { u1: sessionID })
    assert.deepEqual(JSON.parse(promptOnDisk).turns, {})
    failWrite = true
    const model = { providerID: "local-router", id: "chat" }
    await assert.rejects(first.hooks.get("context")(event("u1", model)), /state is unavailable/)
    assert.equal(await readFile(statePath, "utf8"), promptOnDisk)
    await assert.rejects(first.hooks.get("context")(event("u1", model)), /previous claim failed/)
    await firstCleanup()

    failWrite = false
    selection = "account-b"
    const reloaded = fakeContext(options, { storage })
    const cleanup = await plugin.setup(reloaded)
    // Even re-observing the old public prompt must not make it fresh again.
    for (const replayPrompt of [false, true]) {
      if (replayPrompt) await reloaded.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
      const oldModel = { providerID: "local-router", id: "chat" }
      const request = primaryEvent(sessionID, oldModel)
      await assert.rejects(async () => {
        await reloaded.hooks.get("context")(event("u1", oldModel))
        await reloaded.hooks.get("http.request")(request)
      }, /binding is unavailable/)
      await assert.rejects(reloaded.hooks.get("http.request")(primaryEvent(sessionID, oldModel)), /no binding/)
      assert.equal(request.request.headers.get("x-modelrouter-strict-handle"), null)
    }
    assert.equal(server.calls.filter((call) => call.url.endsWith("/claims")).length, 0)

    // A new root in this live process still claims at its first actual context.
    await reloaded.hooks.get("prompt")({ sessionID, messageID: "u2", delivery: "queue" })
    assert.equal(server.calls.filter((call) => call.url.endsWith("/claims")).length, 0)
    const freshModel = { providerID: "local-router", id: "chat" }
    await reloaded.hooks.get("context")(event("u2", freshModel))
    const fresh = primaryEvent(sessionID, freshModel)
    await reloaded.hooks.get("http.request")(fresh)
    assert.equal(fresh.request.headers.get("x-modelrouter-strict-handle"), "b".repeat(43))
    await cleanup()

    const boundReload = fakeContext(options, { storage })
    const boundCleanup = await plugin.setup(boundReload)
    const boundModel = { providerID: "local-router", id: "chat" }
    await boundReload.hooks.get("context")(event("u2", boundModel))
    const bound = primaryEvent(sessionID, boundModel)
    await boundReload.hooks.get("http.request")(bound)
    assert.equal(bound.request.headers.get("x-modelrouter-strict-handle"), fresh.request.headers.get("x-modelrouter-strict-handle"))
    assert.deepEqual(server.calls.filter((call) => call.url.endsWith("/claims")).map((call) => call.body.human_root), ["u2"])
    await boundCleanup()
  } finally {
    await new Promise((resolve) => server.server.close(resolve))
  }
})

test("a changed scope epoch or old state format is never treated as a fresh root", async () => {
  claimNumber = 0
  core.calls.length = 0
  const storage = new Map()
  const first = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage })
  const firstCleanup = await plugin.setup(first)
  const sessionID = "session-epoch"
  const model = { providerID: "local-router", id: "chat" }
  await first.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await first.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }]))
  await firstCleanup()
  const state = storage.get(STATE_KEY)
  assert.equal(state.scope_id, "a".repeat(32))
  const claimsBefore = core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length
  assert.equal(claimsBefore, 1)

  // Re-pairing is a new scope epoch. The old prompt/root is not valid in it.
  const repointed = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url, "b".repeat(32)) }, { storage })
  const repointedCleanup = await plugin.setup(repointed)
  await assert.rejects(
    repointed.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }])),
    /human root is unavailable/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, claimsBefore)
  await repointedCleanup()

  // The previous split-key and v2 state formats are not read at all.
  const old = new Map()
  old.set("strict-turns-v1", { [turnKeyOf(sessionID, "u1")]: { handle: `${"b".repeat(41)}99`, session: sessionID, root: "u1", endpoint: "chat", model: "chat" } })
  old.set("strict-prompts-v1", { u1: sessionID })
  old.set("strict-state-v2", { version: 2, scope_id: "a".repeat(32), turns: {}, prompts: { u1: sessionID } })
  const oldContext = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage: old })
  const oldCleanup = await plugin.setup(oldContext)
  await assert.rejects(
    oldContext.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }])),
    /human root is unavailable/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, claimsBefore)
  await oldCleanup()

  // A structurally corrupt document is discarded as a whole; a prompt inside
  // it never authorizes a fresh claim.
  const corrupt = new Map()
  corrupt.set(STATE_KEY, { version: 3, scope_id: "a".repeat(32), turns: [], prompts: { u1: sessionID } })
  const corruptContext = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) }, { storage: corrupt })
  const corruptCleanup = await plugin.setup(corruptContext)
  await assert.rejects(
    corruptContext.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }])),
    /human root is unavailable/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, claimsBefore)
  await corruptCleanup()
})

test("each guard registers once and dispatches by the actual managed provider", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "model-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  for (const name of ["context", "http.request", "experimental.ws.handshake", "prompt"]) {
    const registrations = context.registrations.filter((entry) => entry.name === name)
    assert.equal(registrations.length, 1, `${name} registration`)
    assert.equal(registrations[0].options?.providerID, undefined, `${name} is unscoped`)
  }
  const sessionID = "session-dual"
  const legacyModel = { providerID: "local-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, legacyModel, [{ id: "u1", role: "user" }]))
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 1)
  const legacy = primaryEvent(sessionID, legacyModel)
  await context.hooks.get("http.request")(legacy)
  assert.match(legacy.request.headers.get("x-modelrouter-strict-handle"), /^b{41}[0-9]{2}$/)

  // The same model ID on the other router prefix has no binding for this turn.
  const foreign = primaryEvent(sessionID, { providerID: "model-router", id: "chat" })
  await assert.rejects(context.hooks.get("http.request")(foreign), /no binding/)
  assert.equal(foreign.request.headers.get("x-modelrouter-strict-handle"), null)

  const newModel = { providerID: "model-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u2", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, newModel, [{ id: "u2", role: "user" }]))
  const current = primaryEvent(sessionID, newModel)
  await context.hooks.get("http.request")(current)
  assert.match(current.request.headers.get("x-modelrouter-strict-handle"), /^b{41}[0-9]{2}$/)
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 2)
  await cleanup()
})

test("the same request object is injected at most once", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  const sessionID = "session-once"
  const model = { providerID: "local-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }]))
  const event = primaryEvent(sessionID, model)
  const reoffered = { ...event }
  await context.hooks.get("http.request")(event)
  const handle = event.request.headers.get("x-modelrouter-strict-handle")
  assert.ok(handle)
  await context.hooks.get("http.request")(event)
  assert.equal(event.request.headers.get("x-modelrouter-strict-handle"), handle)
  await context.hooks.get("http.request")(reoffered)
  assert.equal(reoffered.request, event.request)
  assert.equal(reoffered.request.redirect, "error")
  await context.hooks.get("http.request")(event)
  assert.equal(event.request.headers.get("x-modelrouter-strict-handle"), handle)

  const spoofed = primaryEvent(sessionID, model, { headers: { "x-modelrouter-strict-handle": "attacker" } })
  await assert.rejects(context.hooks.get("http.request")(spoofed), /already carries a strict handle/)
  assert.equal(spoofed.request.headers.get("x-modelrouter-strict-handle"), "attacker")
  await cleanup()
})

test("only the exact verified data origin, path, method and credential is bound", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  const sessionID = "session-destination"
  const model = { providerID: "local-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }]))

  const rejected = [
    { name: "https", options: { url: "https://127.0.0.1:18787/v1/chat/completions" } },
    { name: "other port", options: { url: "http://127.0.0.1:18788/v1/chat/completions" } },
    { name: "other path", options: { url: `${DATA_URL}/v1/models` } },
    { name: "query", options: { url: `${DATA_BASE}/chat/completions?x=1` } },
    { name: "missing authorization", options: { authorization: null } },
    { name: "other method", options: { method: "GET" } },
  ]
  for (const entry of rejected) {
    const event = primaryEvent(sessionID, model, entry.options)
    await assert.rejects(context.hooks.get("http.request")(event), undefined, entry.name)
    assert.equal(event.request.headers.get("x-modelrouter-strict-handle"), null, entry.name)
  }

  // The WHATWG Request constructor rejects URL credentials itself; a host
  // request-like value with userinfo still must not receive the handle.
  const credentials = {
    url: `http://${"user"}:${"pass"}@127.0.0.1:18787/v1/chat/completions`,
    method: "POST",
    redirect: "manual",
    headers: new Headers({ authorization: "Bearer data-token" }),
  }
  await assert.rejects(context.hooks.get("http.request")({ sessionID, kind: "primary", model, request: credentials }))
  assert.equal(credentials.headers.get("x-modelrouter-strict-handle"), null)

  const valid = primaryEvent(sessionID, model)
  await context.hooks.get("http.request")(valid)
  assert.ok(valid.request.headers.get("x-modelrouter-strict-handle"))
  await cleanup()
})

test("redirects are disabled before the handle is attached", async () => {
  claimNumber = 0
  core.calls.length = 0
  const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  const sessionID = "session-redirect"
  const model = { providerID: "local-router", id: "chat" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await context.hooks.get("context")(contextEvent(sessionID, model, [{ id: "u1", role: "user" }]))

  const follow = primaryEvent(sessionID, model, { redirect: "follow" })
  const original = follow.request
  await context.hooks.get("http.request")(follow)
  assert.notEqual(follow.request, original)
  assert.equal(follow.request.redirect, "error")
  assert.equal(original.headers.get("x-modelrouter-strict-handle"), null)
  assert.ok(follow.request.headers.get("x-modelrouter-strict-handle"))

  const manual = primaryEvent(sessionID, model, { redirect: "manual" })
  const manualRequest = manual.request
  await context.hooks.get("http.request")(manual)
  assert.equal(manual.request, manualRequest)
  assert.equal(manual.request.redirect, "manual")
  assert.ok(manual.request.headers.get("x-modelrouter-strict-handle"))
  await cleanup()
})

test("catalog publishes only loaded, available, guarded, destination-verified managed models", async () => {
  core.calls.length = 0
  const models = [
    { providerID: "model-router", id: "b", enabled: true, type: "chat" },
    { providerID: "model-router", id: "a", enabled: false, type: "chat" },
    { providerID: "model-router", id: "unmanaged", enabled: true, type: "chat" },
    { providerID: "local-router", id: "b", enabled: true, type: "chat" },
    { providerID: "local-router", id: "wrong", enabled: true, type: "chat", settings: { baseURL: "https://example.com/v1" } },
  ]
  const context = fakeContext(
    { provider_id: "model-router", models: ["b", "a", "wrong", "missing"], capability_file: await pairFile(dir, core.url) },
    { models },
  )
  const cleanup = await plugin.setup(context)
  assert.deepEqual(context.editor.removed, ["local-router/wrong"])
  const catalog = core.calls.find((call) => call.url === "/api/v3/opencode/plugin/catalog")
  assert.ok(catalog)
  assert.deepEqual(catalog.body.entries.map((entry) => entry.id), [
    "api:model-router/b",
    "api:local-router/b",
    "subscription:runtime-binding-missing",
  ])
  assert.deepEqual(catalog.body.entries.map((entry) => entry.status), ["available", "available", "unsupported"])
  assert.equal(catalog.body.entries.filter((entry) => entry.kind === "subscription").length, 1)

  const sessionID = "session-catalog"
  const wrong = { providerID: "local-router", id: "wrong" }
  await context.hooks.get("prompt")({ sessionID, messageID: "u1", delivery: "queue" })
  await assert.rejects(
    context.hooks.get("context")(contextEvent(sessionID, wrong, [{ id: "u1", role: "user" }])),
    /destination is unverified/,
  )
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  await cleanup()
})

test("catalog keeps at most 63 API entries and always one subscription entry", async () => {
  core.calls.length = 0
  const modelIDs = Array.from({ length: 70 }, (_, index) => `m${String(index).padStart(2, "0")}`)
  const models = modelIDs.map((id) => ({ providerID: "model-router", id, enabled: true, type: "chat" }))
  const context = fakeContext(
    { provider_id: "model-router", models: modelIDs, capability_file: await pairFile(dir, core.url) },
    { models },
  )
  const cleanup = await plugin.setup(context)
  const catalog = core.calls.find((call) => call.url === "/api/v3/opencode/plugin/catalog")
  assert.ok(catalog)
  assert.equal(catalog.body.entries.length, 64)
  const api = catalog.body.entries.filter((entry) => entry.kind === "api")
  assert.equal(api.length, 63)
  assert.equal(api[0].id, "api:model-router/m00")
  assert.equal(api.at(-1).id, "api:model-router/m62")
  assert.deepEqual(catalog.body.entries.at(-1), {
    id: "subscription:runtime-binding-missing",
    label: "订阅账号（热切不支持）",
    kind: "subscription",
    capabilities: [],
    status: "unsupported",
    reason: "OpenCode runtime binds the connection before per-turn selection; waiting for a public runtime binding.",
  })
  assert.ok(JSON.stringify(catalog.body).length < 32 * 1024)
  await cleanup()
})

test("catalog uses host tool capability and Core UTF-8 byte limits", async () => {
  core.calls.length = 0
  const fitting = "a".repeat(45) + "é"
  const overflowing = "😀".repeat(17)
  const models = [
    { id: fitting, capabilities: { tools: false } },
    { id: "tool", capabilities: { tools: true } },
    { id: "unknown" },
    { id: overflowing, capabilities: { tools: true } },
    { id: "control\u0080" },
  ].map((model) => ({ ...model, providerID: "model-router", enabled: true, type: "chat" }))
  const cleanup = await plugin.setup(fakeContext(
    { provider_id: "model-router", models: models.map((model) => model.id), capability_file: await pairFile(dir, core.url) },
    { models },
  ))
  const api = core.calls.find((call) => call.url === "/api/v3/opencode/plugin/catalog").body.entries.filter((entry) => entry.kind === "api")
  assert.deepEqual(api.map(({ id, capabilities }) => [id, capabilities]), [
    [`api:model-router/${fitting}`, ["chat", "http"]],
    ["api:model-router/tool", ["chat", "tools", "http"]],
    ["api:model-router/unknown", ["chat", "http"]],
  ])
  await cleanup()
})

test("a legacy provider is catalogued only when it is actually loaded", async () => {
  core.calls.length = 0
  const models = [{ providerID: "model-router", id: "chat", enabled: true, type: "chat" }]
  const context = fakeContext(
    { provider_id: "local-router", models: ["chat"], capability_file: await pairFile(dir, core.url) },
    { models },
  )
  const cleanup = await plugin.setup(context)
  const catalog = core.calls.find((call) => call.url === "/api/v3/opencode/plugin/catalog")
  assert.ok(catalog)
  assert.deepEqual(
    catalog.body.entries.filter((entry) => entry.kind === "api").map((entry) => entry.id),
    ["api:model-router/chat"],
  )
  await cleanup()
})

test("an unrelated provider_id is not expanded to the router prefixes", async () => {
  core.calls.length = 0
  const context = fakeContext({ provider_id: "other", models: ["chat"], capability_file: await pairFile(dir, core.url) })
  const cleanup = await plugin.setup(context)
  const ids = context.registrations.filter((entry) => entry.name === "context").map((entry) => entry.options?.providerID)
  assert.deepEqual(ids, [undefined])
  const request = primaryEvent("session-other", { providerID: "model-router", id: "chat" })
  await context.hooks.get("context")(contextEvent("session-other", { providerID: "model-router", id: "chat" }, [{ id: "u1", role: "user" }]))
  await context.hooks.get("http.request")(request)
  assert.equal(request.request.headers.get("x-modelrouter-strict-handle"), null)
  assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
  await cleanup()
})

test("an old or unverified capability refuses use and directs users to native re-pairing", async () => {
  core.calls.length = 0
  const oldPath = join(dir, "old-capability.json")
  await writeFile(oldPath, JSON.stringify({ version: 1, scope_id: "a".repeat(32), instance_id: "opencode-1", location: "/workspace", core_url: core.url, capability: CAPABILITY }), { mode: 0o600 })
  const wrongDataPath = join(dir, "wrong-data-capability.json")
  await writeFile(wrongDataPath, JSON.stringify({ version: 2, scope_id: "a".repeat(32), instance_id: "opencode-1", location: "/workspace", core_url: core.url, data_url: "http://127.0.0.1:80", capability: CAPABILITY }), { mode: 0o600 })
  const sameDataPath = join(dir, "same-data-capability.json")
  await writeFile(sameDataPath, JSON.stringify({ version: 2, scope_id: "a".repeat(32), instance_id: "opencode-1", location: "/workspace", core_url: core.url, data_url: core.url, capability: CAPABILITY }), { mode: 0o600 })
  for (const capability_file of [oldPath, wrongDataPath, sameDataPath]) {
    const context = fakeContext({ provider_id: "local-router", models: ["chat"], capability_file })
    const cleanup = await plugin.setup(context)
    assert.deepEqual(context.editor.removed.sort(), ["local-router/chat", "model-router/chat", "sluice/chat"])
    await assert.rejects(
      context.hooks.get("context")(contextEvent("session-old", { providerID: "local-router", id: "chat" }, [{ id: "u1", role: "user" }])),
      /initialization failed.*re-pair.*Applications.*capability_file/i,
    )
    assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/claims").length, 0)
    assert.equal(core.calls.filter((call) => call.url === "/api/v3/opencode/plugin/catalog").length, 0)
    await cleanup()
  }
})

import { readFile } from "node:fs/promises"

const HANDLE_HEADER = "x-modelrouter-strict-handle"
const CAPABILITY_HEADER = "X-ModelRouter-Scope-Capability"
const STORAGE_KEY = "strict-state-v3"
const STATE_VERSION = 3
const MAX_STATE_TURNS = 64
const MAX_STATE_PROMPTS = 256
const MAX_RESPONSE_BYTES = 64 * 1024
const REQUEST_TIMEOUT_MS = 5000
const ROUTER_PROVIDER = "sluice"
const LEGACY_ROUTER_PROVIDERS = ["model-router", "local-router"]
const MAX_CATALOG_API = 63
const MAX_CATALOG_ID = 64
const MAX_CATALOG_LABEL = 128
const REQUEST_PATHS = new Set(["/v1/responses", "/v1/chat/completions"])
const REPAIR = "Re-pair in ModelRouter → Applications → Strict API per-turn selection: revoke the old pairing if listed, pair again, then update capability_file to the new file. Do not use the managed models until strict mode is restored."
const NO_DISABLE = "This OpenCode host cannot guarantee that managed models are disabled; do not use them."

function catalogText(value, maxBytes) {
  return !/[\u0000-\u001f\u007f-\u009f\ud800-\udfff]/u.test(value) && new TextEncoder().encode(value).length <= maxBytes
}

// The rename must not leave an existing session unprotected. Any configured
// router provider opts in the canonical id and both pre-rename ids; any other
// provider keeps single scope. These ids are read-only compatibility input.
function scopedProviders(providerID) {
  if (providerID === ROUTER_PROVIDER || LEGACY_ROUTER_PROVIDERS.includes(providerID))
    return [ROUTER_PROVIDER, ...LEGACY_ROUTER_PROVIDERS]
  return [providerID]
}

// Only loopback Core URLs are accepted. The capability is sent in a header,
// never in a URL, query or log line. The control and data addresses are
// distinct evidence: control serves scope claims, data receives model traffic.
function loopbackURL(value) {
  if (typeof value !== "string" || value.length > 128) return null
  let parsed
  try { parsed = new URL(value) } catch { return null }
  if (parsed.protocol !== "http:" || parsed.hostname !== "127.0.0.1" || parsed.pathname !== "/" || parsed.search || parsed.hash) return null
  if (parsed.username || parsed.password) return null
  const port = Number(parsed.port)
  if (!Number.isInteger(port) || port < 1024 || port > 65535) return null
  return `http://127.0.0.1:${port}`
}

function readCapability(value) {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null
  if (value.version !== 2 || typeof value.scope_id !== "string" || !/^[0-9a-f]{32}$/.test(value.scope_id)) return null
  if (typeof value.capability !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(value.capability)) return null
  if (typeof value.instance_id !== "string" || typeof value.location !== "string") return null
  const control = loopbackURL(value.core_url)
  const data = loopbackURL(value.data_url)
  if (!control || !data || control === data) return null
  return { capability: value.capability, coreURL: control, dataURL: data, scopeID: value.scope_id }
}

function modelKey(providerID, modelID) {
  return `${providerID}\u0000${modelID}`
}

function validModelID(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 64 && !/[\u0000-\u001f\u007f]/.test(value)
}

function inScope(scope, model) {
  return Boolean(model && typeof model === "object" && scope.providerIDs.has(model.providerID) && scope.models.has(model.id))
}

function messageRole(message) {
  if (!message || typeof message !== "object") return ""
  if (typeof message.role === "string") return message.role
  if (message.info && typeof message.info === "object" && typeof message.info.role === "string") return message.info.role
  if (typeof message.type === "string") return message.type
  return ""
}

function messageID(message) {
  if (!message || typeof message !== "object") return ""
  if (typeof message.id === "string") return message.id
  if (message.info && typeof message.info === "object" && typeof message.info.id === "string") return message.info.id
  return ""
}

function registeredRoot(messages, prompts, sessionID) {
  if (!Array.isArray(messages) || messages.length === 0) return { root: "", continuation: false }
  let index = -1
  let root = ""
  for (let i = 0; i < messages.length; i++) {
    if (messageRole(messages[i]) !== "user") continue
    const id = messageID(messages[i])
    if (!id || id.length > 256 || prompts.get(id) !== sessionID) continue
    index = i
    root = id
  }
  if (index < 0) return { root: "", continuation: false }
  return { root, continuation: index < messages.length - 1 }
}

function turnKey(sessionID, root) {
  return [sessionID, root].join("\u0000")
}

function validTarget(value) {
  return typeof value === "string" && value.length > 0 && value.length <= 128
}

function parseState(raw, scopeID, scope) {
  const records = new Map()
  const prompts = new Map()
  if (raw === undefined || raw === null) return { records, prompts, valid: true }
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return { valid: false }
  if (raw.version !== STATE_VERSION || raw.scope_id !== scopeID) return { valid: false }
  if (!raw.turns || typeof raw.turns !== "object" || Array.isArray(raw.turns)) return { valid: false }
  if (!raw.prompts || typeof raw.prompts !== "object" || Array.isArray(raw.prompts)) return { valid: false }
  for (const [id, session] of Object.entries(raw.prompts)) {
    if (typeof id !== "string" || id.length === 0 || id.length > 256) return { valid: false }
    if (typeof session !== "string" || session.length === 0 || session.length > 256) return { valid: false }
    prompts.set(id, session)
  }
  for (const [key, value] of Object.entries(raw.turns)) {
    if (typeof key !== "string" || key.length > 1024 || !value || typeof value !== "object" || Array.isArray(value)) return { valid: false }
    if (typeof value.session !== "string" || value.session.length === 0 || value.session.length > 256) return { valid: false }
    if (typeof value.root !== "string" || value.root.length === 0 || value.root.length > 256) return { valid: false }
    if (typeof value.provider !== "string" || !scope.providerIDs.has(value.provider)) return { valid: false }
    if (!validTarget(value.endpoint) || !scope.models.has(value.endpoint) || !validTarget(value.model) || !scope.models.has(value.model)) return { valid: false }
    if (key !== turnKey(value.session, value.root)) return { valid: false }
    const record = { session: value.session, root: value.root, provider: value.provider, endpoint: value.endpoint, model: value.model }
    if (value.status === "attempted") {
      records.set(key, { ...record, status: "attempted" })
      continue
    }
    if (value.status === "terminal") {
      if (value.code !== undefined && (typeof value.code !== "string" || value.code.length > 64)) return { valid: false }
      records.set(key, { ...record, status: "terminal", code: value.code })
      continue
    }
    if (value.status !== "bound" || typeof value.handle !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(value.handle)) return { valid: false }
    records.set(key, { ...record, status: "bound", handle: value.handle })
  }
  return { records, prompts, valid: true }
}

function promptObject(prompts) {
  const out = Object.create(null)
  for (const [key, value] of prompts) out[key] = value
  return out
}

function recordsObject(records) {
  const out = Object.create(null)
  for (const [key, record] of records) {
    const value = { status: record.status, session: record.session, root: record.root, provider: record.provider, endpoint: record.endpoint, model: record.model }
    if (record.status === "bound") value.handle = record.handle
    if (record.status === "terminal" && typeof record.code === "string") value.code = record.code
    out[key] = value
  }
  return out
}

// Keep the private state bounded without leaving a prompt that no longer has
// its attempted/terminal record: dropping the record alone could let an old
// root look fresh after a reload.
function trimState(records, prompts) {
  while (prompts.size > MAX_STATE_PROMPTS) {
    const [id, session] = prompts.entries().next().value
    prompts.delete(id)
    records.delete(turnKey(session, id))
  }
  while (records.size > MAX_STATE_TURNS) {
    const [key, record] = records.entries().next().value
    records.delete(key)
    if (prompts.get(record.root) === record.session) prompts.delete(record.root)
  }
}

function destination(baseURL, dataURL) {
  if (typeof baseURL !== "string" || baseURL.length > 256) return false
  let parsed
  try { parsed = new URL(baseURL) } catch { return false }
  let data
  try { data = new URL(dataURL) } catch { return false }
  return parsed.protocol === "http:" && parsed.hostname === data.hostname && parsed.port === data.port &&
    !parsed.username && !parsed.password && parsed.pathname === "/v1" && !parsed.search && !parsed.hash
}

function effectiveBaseURL(editor, providerID, model) {
  if (model.settings && model.settings.baseURL !== undefined) {
    return typeof model.settings.baseURL === "string" ? model.settings.baseURL : ""
  }
  const record = editor.provider && editor.provider.get(providerID)
  const settings = record && record.provider && record.provider.settings
  return settings && typeof settings.baseURL === "string" ? settings.baseURL : ""
}

function subscriptionEntry() {
  return {
    id: "subscription:runtime-binding-missing",
    label: "订阅账号（热切不支持）",
    kind: "subscription",
    capabilities: [],
    status: "unsupported",
    reason: "OpenCode runtime binds the connection before per-turn selection; waiting for a public runtime binding.",
  }
}

export default {
  id: "modelrouter-strict-switch",
  async setup(ctx) {
    const options = ctx.options && typeof ctx.options === "object" ? ctx.options : {}
    const providerID = typeof options.provider_id === "string" ? options.provider_id : ""
    const models = new Set(Array.isArray(options.models) ? options.models.filter(validModelID) : [])
    if (!providerID || !/^[a-z0-9][a-z0-9._-]{0,63}$/.test(providerID) || models.size === 0) {
      return () => {}
    }

    const providers = scopedProviders(providerID)
    const scope = { providerIDs: new Set(providers), models }
    const turns = new Map()
    const stepBindings = new WeakMap()
    const injected = new WeakMap()
    const pendingClaims = new Map()
    let records = new Map()
    let prompts = new Map()
    let restoredPrompts = new Map()
    let verified = new Set()
    let catalogEntries = []
    let pair = null
    let initializationHint = ""
    let ready = false
    let alive = true
    const registrations = []

    function initializationError() {
      return new Error(`modelrouter strict: initialization failed${initializationHint ? `. ${initializationHint}` : ""}`)
    }

    async function shutdown() {
      alive = false
      ready = false
      for (const registration of registrations) {
        try { await registration.dispose() } catch { /* unload */ }
      }
    }

    // One unscoped registration per hook avoids processing an event twice when
    // a host dispatches it to every matching provider-scoped callback. The
    // actual event model provider is checked against the managed scope below.
    async function install(name, callback) {
      try {
        const registration = await ctx.session.hook(name, callback)
        registrations.push(registration)
        return true
      } catch {
        console.error(`modelrouter strict: ${name} guard registration unavailable`)
        return false
      }
    }

    function removeManaged(editor) {
      for (const id of providers) {
        for (const model of editor.list(id)) {
          if (model && models.has(model.id)) editor.remove(id, model.id)
        }
      }
    }

    // The transform is both the fail-closed model disable and the only place
    // that establishes an actual loaded model's verified data destination.
    function observe(editor, allowed) {
      if (!allowed || !pair) {
        verified = new Set()
        catalogEntries = []
        removeManaged(editor)
        return
      }
      const nextVerified = new Set()
      const nextEntries = []
      for (const id of providers) {
        const candidates = editor.list(id)
          .filter((model) => model && models.has(model.id) && (model.type ?? "chat") === "chat")
          .sort((left, right) => left.id < right.id ? -1 : left.id > right.id ? 1 : 0)
        for (const model of candidates) {
          if (!model.enabled) continue
          if (!destination(effectiveBaseURL(editor, id, model), pair.dataURL)) {
            editor.remove(id, model.id)
            continue
          }
          nextVerified.add(modelKey(id, model.id))
          if (nextEntries.length >= MAX_CATALOG_API) continue
          const entryID = `api:${id}/${model.id}`
          const label = `Router ${model.id}`
          if (!catalogText(entryID, MAX_CATALOG_ID) || !catalogText(label, MAX_CATALOG_LABEL)) continue
          nextEntries.push({
            id: entryID,
            label,
            kind: "api",
            capabilities: model.capabilities?.tools === true ? ["chat", "tools", "http"] : ["chat", "http"],
            status: "available",
          })
        }
      }
      verified = nextVerified
      catalogEntries = nextEntries
      if (ready) void publishCatalog()
    }

    async function installModelTransform(allowed) {
      try {
        const registration = await ctx.model.transform((editor) => {
          try { observe(editor, allowed) } catch (error) {
            ready = false
            console.error(`modelrouter strict: ${NO_DISABLE}`)
            throw error
          }
        })
        registrations.push(registration)
        return true
      } catch {
        console.error("modelrouter strict: model availability guard registration unavailable")
        return false
      }
    }

    async function persist() {
      trimState(records, prompts)
      try {
        await ctx.storage.set(STORAGE_KEY, {
          version: STATE_VERSION,
          scope_id: pair.scopeID,
          turns: recordsObject(records),
          prompts: promptObject(prompts),
        })
        return true
      } catch {
        return false
      }
    }

    async function request(path, body) {
      const controller = new AbortController()
      const timer = setTimeout(() => controller.abort(), REQUEST_TIMEOUT_MS)
      timer.unref?.()
      try {
        const response = await fetch(pair.coreURL + path, {
          method: "POST",
          headers: { "content-type": "application/json", [CAPABILITY_HEADER]: pair.capability },
          body: JSON.stringify(body),
          redirect: "error",
          signal: controller.signal,
        })
        const text = await response.text()
        if (text.length > MAX_RESPONSE_BYTES) throw new Error("response_too_large")
        let parsed
        try { parsed = text ? JSON.parse(text) : null } catch { throw new Error("invalid_response") }
        if (!response.ok) {
          const code = parsed && parsed.error && typeof parsed.error.code === "string" ? parsed.error.code : "request_failed"
          const error = new Error(code)
          error.code = code
          throw error
        }
        return parsed
      } finally {
        clearTimeout(timer)
      }
    }

    async function release(handle) {
      try { await request("/api/v3/opencode/plugin/release", { handle }) } catch { /* TTL remains the bound */ }
    }

    async function publishCatalog() {
      if (!alive || !ready || !pair) return
      const entries = catalogEntries.slice()
      entries.push(subscriptionEntry())
      try { await request("/api/v3/opencode/plugin/catalog", { entries }) } catch { console.error("modelrouter strict: catalog publish unavailable") }
    }

    function requestDestination(value) {
      if (typeof value !== "string" || value.length > 2048) return false
      let parsed
      try { parsed = new URL(value) } catch { return false }
      let data
      try { data = new URL(pair.dataURL) } catch { return false }
      return parsed.protocol === "http:" && parsed.hostname === data.hostname && parsed.port === data.port &&
        !parsed.username && !parsed.password && !parsed.search && !parsed.hash && REQUEST_PATHS.has(parsed.pathname)
    }

    function requestCredential(value) {
      return typeof value === "string" && value.length <= 4096 && /^Bearer [^\s\u0000-\u001f\u007f]+$/.test(value)
    }

    function bindStep(model, turn) {
      stepBindings.set(model, {
        handle: turn.handle,
        session: turn.session,
        provider: turn.provider,
        endpoint: turn.endpoint,
        model: turn.model,
      })
    }

    let promptHook = async () => {}
    let contextHook = async () => {}
    let httpHook = () => {}

    promptHook = async (event) => {
      const id = typeof event?.messageID === "string" ? event.messageID : ""
      const sessionID = typeof event?.sessionID === "string" ? event.sessionID : ""
      if (!id || id.length > 256 || !sessionID || sessionID.length > 256) {
        throw new Error("modelrouter strict: human prompt identity is invalid")
      }
      prompts.set(id, sessionID)
      await persist()
    }

    contextHook = async (event) => {
      // Only a message ID observed through the public prompt hook is a human
      // root. Assistant or older transcript messages never become one.
      const identified = registeredRoot(event.messages, prompts, event.sessionID)
      if (!identified.root) throw new Error("modelrouter strict: human root is unavailable")
      const provider = event.model.providerID
      const endpoint = event.model.id
      const model = event.model.id
      const key = turnKey(event.sessionID, identified.root)
      const existing = turns.get(event.sessionID)
      if (existing && existing.key === key) {
        if (existing.provider !== provider || existing.endpoint !== endpoint || existing.model !== model) {
          throw new Error("modelrouter strict: bound target changed")
        }
        bindStep(event.model, existing)
        return
      }
      let record = records.get(key)
      if (record && record.status === "attempted" && pendingClaims.has(key)) {
        try { await pendingClaims.get(key) } catch { /* the record below is definitive */ }
        const settled = turns.get(event.sessionID)
        if (settled && settled.key === key) {
          if (settled.provider !== provider || settled.endpoint !== endpoint || settled.model !== model) {
            throw new Error("modelrouter strict: bound target changed")
          }
          bindStep(event.model, settled)
          return
        }
        record = records.get(key)
      }
      if (record) {
        if (record.status !== "bound") throw new Error("modelrouter strict: previous claim failed")
        if (record.provider !== provider || record.endpoint !== endpoint || record.model !== model) {
          throw new Error("modelrouter strict: bound target changed")
        }
        const restored = {
          key,
          handle: record.handle,
          session: event.sessionID,
          root: identified.root,
          provider,
          endpoint,
          model,
        }
        turns.set(event.sessionID, restored)
        bindStep(event.model, restored)
        return
      }
      if (identified.continuation || restoredPrompts.get(identified.root) === event.sessionID) {
        // A restored prompt cannot prove its attempted write ever succeeded.
        // Only a definite bound record may resume that old root after reload.
        throw new Error("modelrouter strict: continuation binding is unavailable")
      }
      const attempted = { status: "attempted", session: event.sessionID, root: identified.root, provider, endpoint, model }
      records.set(key, attempted)
      const claim = (async () => {
        // The attempt must be durable before any claim request: a crash between
        // the Core creating a binding and the plugin saving its handle must be
        // read back as "already attempted", never as a fresh root.
        if (!(await persist())) throw new Error("modelrouter strict: state is unavailable")
        let claimed
        try {
          claimed = await request("/api/v3/opencode/plugin/claims", {
            session: event.sessionID,
            human_root: identified.root,
            endpoint,
            model,
          })
        } catch (error) {
          const code = typeof error?.code === "string" ? error.code : "failed"
          records.set(key, { ...attempted, status: "terminal", code })
          void persist()
          throw new Error(`modelrouter strict: claim ${code}`)
        }
        if (!claimed || typeof claimed.handle !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(claimed.handle) || typeof claimed.provider !== "string") {
          records.set(key, { ...attempted, status: "terminal", code: "invalid_response" })
          void persist()
          throw new Error("modelrouter strict: claim response is invalid")
        }
        const turn = { key, handle: claimed.handle, session: event.sessionID, root: identified.root, provider, endpoint, model }
        turns.set(event.sessionID, turn)
        records.set(key, { ...attempted, status: "bound", handle: turn.handle })
        bindStep(event.model, turn)
        await persist()
      })()
      pendingClaims.set(key, claim)
      try {
        await claim
      } finally {
        if (pendingClaims.get(key) === claim) pendingClaims.delete(key)
      }
      if (existing && existing.handle) void release(existing.handle)
    }

    httpHook = (event) => {
      if (event.kind !== "primary") throw new Error("modelrouter strict: unsupported request kind")
      const request = event.request
      if (!request || typeof request !== "object" || !request.headers || typeof request.headers.get !== "function") {
        throw new Error("modelrouter strict: request is unavailable")
      }
      // The original and redirect-safe replacement identify the same send.
      const previous = injected.get(request)
      if (previous) {
        if (previous.session !== event.sessionID || previous.provider !== event.model.providerID || previous.model !== event.model.id) {
          throw new Error("modelrouter strict: request binding changed")
        }
        if (request !== previous.sent) event.request = previous.sent
        return
      }
      if (typeof request.headers.has === "function" && request.headers.has(HANDLE_HEADER)) {
        throw new Error("modelrouter strict: request already carries a strict handle")
      }
      if (!requestDestination(request.url)) throw new Error("modelrouter strict: request destination is not verified")
      if (String(request.method).toUpperCase() !== "POST") throw new Error("modelrouter strict: request method is unsupported")
      if (!requestCredential(request.headers.get("authorization"))) throw new Error("modelrouter strict: request credential is unavailable")
      const step = event.model && typeof event.model === "object" ? stepBindings.get(event.model) : undefined
      const turn = turns.get(event.sessionID)
      let binding
      if (step && step.session === event.sessionID && step.provider === event.model.providerID && step.endpoint === event.model.id && step.model === event.model.id) {
        binding = step
      } else if (turn && turn.session === event.sessionID && turn.provider === event.model.providerID && turn.endpoint === event.model.id && turn.model === event.model.id) {
        binding = turn
      }
      if (!binding) throw new Error("modelrouter strict: no binding for this step")
      let sent = request
      if (request.redirect === "follow") {
        try {
          sent = new Request(request, { redirect: "error" })
          event.request = sent
        } catch {
          throw new Error("modelrouter strict: request redirect cannot be disabled")
        }
      } else if (request.redirect !== "manual" && request.redirect !== "error") {
        throw new Error("modelrouter strict: request redirect is not verified")
      }
      try {
        sent.headers.set(HANDLE_HEADER, binding.handle)
      } catch {
        throw new Error("modelrouter strict: request headers cannot be bound")
      }
      const applied = { sent, session: binding.session, provider: binding.provider, model: binding.model }
      injected.set(request, applied)
      injected.set(sent, applied)
    }

    const contextRegistered = await install("context", async (event) => {
      if (!alive || !inScope(scope, event.model)) return
      if (!ready) throw initializationError()
      if (!verified.has(modelKey(event.model.providerID, event.model.id))) throw new Error("modelrouter strict: destination is unverified")
      await contextHook(event)
    })
    const httpRegistered = await install("http.request", async (event) => {
      if (!alive || !inScope(scope, event.model)) return
      if (!ready) throw initializationError()
      if (!verified.has(modelKey(event.model.providerID, event.model.id))) throw new Error("modelrouter strict: destination is unverified")
      httpHook(event)
    })
    const wsRegistered = await install("experimental.ws.handshake", async (event) => {
      if (!alive || !inScope(scope, event.model)) return
      throw new Error("modelrouter strict: websocket transport is unsupported")
    })
    const promptRegistered = await install("prompt", async (event) => {
      if (!alive || !ready) return
      await promptHook(event)
    })

    if (!contextRegistered || !httpRegistered || !wsRegistered || !promptRegistered) {
      const canDisable = await installModelTransform(false)
      initializationHint = `A required guard is unavailable.${canDisable ? "" : ` ${NO_DISABLE}`}`
      console.error(initializationError().message)
      // Throwing setup does not stop the host. Keep any installed guards alive.
      if (!canDisable && !contextRegistered && !httpRegistered && !wsRegistered && !promptRegistered) {
        throw initializationError()
      }
      return shutdown
    }

    try {
      if (typeof options.capability_file !== "string") throw new Error("invalid capability path")
      pair = readCapability(JSON.parse(await readFile(options.capability_file, "utf8")))
      if (!pair) throw new Error("invalid capability")
    } catch {
      const canDisable = await installModelTransform(false)
      initializationHint = `Capability file unavailable, invalid or missing a verified data address. ${REPAIR}${canDisable ? "" : ` ${NO_DISABLE}`}`
      console.error(initializationError().message)
      return shutdown
    }

    try {
      const loaded = parseState(await ctx.storage.get(STORAGE_KEY), pair.scopeID, scope)
      if (loaded.valid) {
        records = loaded.records
        prompts = loaded.prompts
        restoredPrompts = new Map(prompts)
      } else {
        // The document is scope-epoch or format specific. Discard all of it:
        // no record may be guessed and no old prompt ID may become a root.
        console.error("modelrouter strict: persisted state is invalid for this scope")
      }
    } catch {
      console.error("modelrouter strict: persisted state is unavailable")
    }

    if (!(await installModelTransform(true))) {
      if (!(await installModelTransform(false))) {
        initializationHint = NO_DISABLE
        console.error(initializationError().message)
      }
      return shutdown
    }
    ready = true
    await publishCatalog()
    return shutdown
  },
}

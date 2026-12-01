import assert from "node:assert/strict"
import { test } from "node:test"
import { createServer } from "node:http"
import { chmodSync, mkdtempSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"
import { Bridge } from "./bridge.mjs"
import { CoreClient } from "./core-client.mjs"
import { buildProfile, normalizeTargetIdentity, targetIdentity } from "./profiles.mjs"
import { credentialIdentityDigest } from "./provenance.mjs"
import { ProvenanceObserver } from "./observer.mjs"
import { ProvenanceLedger } from "./ledger.mjs"
import { connectionRef, encodeScope } from "./scope.mjs"
import {
  BRIDGE_AUTH_HEADER,
  BRIDGE_BINDING_HEADER,
  BRIDGE_REQUEST_HEADER,
  BRIDGE_SCOPE_HEADER,
} from "./constants.mjs"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const EPOCH = "B".repeat(43)
const CAP = "A".repeat(43)
const REF = connectionRef(SCOPE, "cred_native")
const MODEL = "gpt-5.6-luna"
const BINDING_ID = "binding_1"
const SESSION_ID = "ses_1"
const HUMAN_ROOT = "msg_root"
const AFFINITY = "ses_parent"
const REQUEST_ID = "request_1234567890"
const FUTURE = "2099-01-02T03:04:05Z"
const PAST = "2000-01-01T00:00:00Z"
const SSE = 'data: {"type":"response.completed"}\n\n'

function credential() {
  return {
    type: "oauth",
    methodID: "chatgpt-browser",
    refresh: "refresh-not-real",
    access: "access-not-real",
    expires: Date.now() + 60_000,
    metadata: { accountID: "account-a" },
  }
}

function target() {
  return {
    kind: "subscription",
    integrationID: "openai",
    connection: { type: "credential", id: REF, label: "Account A", method: "oauth" },
    methodID: "chatgpt-browser",
    model: MODEL,
    metadata: { accountID: "account-a" },
  }
}

function frozenTarget() {
  const identity = targetIdentity(target())
  return normalizeTargetIdentity(
    { ...identity, identityDigest: credentialIdentityDigest(credential()) },
    { requireIdentityDigest: true },
  )
}

function profile() {
  return buildProfile(target(), credential(), { sessionID: SESSION_ID, humanRoot: HUMAN_ROOT, affinity: AFFINITY })
}

function binding(kind = "subscription") {
  const api = kind === "api"
  const target = api
    ? { kind: "api", endpoint: "modelresponses", provider: "router", model: MODEL, configRevision: "a".repeat(64) }
    : { kind: "subscription", connectionRef: REF, model: MODEL }
  const historyTarget = api
    ? targetIdentity(target)
    : frozenTarget()
  const value = {
    handle: "handle_123456789012345678901234",
    sessionID: SESSION_ID,
    humanRoot: HUMAN_ROOT,
    affinity: AFFINITY,
    bridgeEpoch: EPOCH,
    scope: SCOPE,
    target,
    historyTarget,
    claim: { bindingID: BINDING_ID, kind: api ? "api_receipt" : "subscription_lease", selectionRevision: "3" },
    credential: api
      ? undefined
      : { profile: profile(), methodID: "chatgpt-browser", target: historyTarget, identityDigest: historyTarget.identityDigest },
    state: "active",
    expiresAt: Date.now() + 60_000,
    activeRequestID: undefined,
  }
  value.projection = {
    version: 1,
    handle: value.handle,
    bindingID: value.claim.bindingID,
    selectionRevision: value.claim.selectionRevision,
    sessionID: value.sessionID,
    humanRoot: value.humanRoot,
    hostEpoch: value.bridgeEpoch,
    target: historyTarget,
    rawDigest: "a".repeat(64),
    digest: "b".repeat(64),
    projectedMessageCount: 1,
    trustedAssistantIDs: [],
    materializedAssistantIDs: [],
    omittedReasoningParts: 0,
  }
  return value
}

function wireBody() {
  return {
    model: "modelresponses",
    instructions: "synthetic",
    input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "hello" }] }],
    stream: true,
    store: false,
    include: [],
  }
}

function request(binding, requestID, overrides = {}, signal) {
  if (requestID !== undefined) binding.activeRequestID = requestID
  const headers = {
    "content-type": "application/json",
    [BRIDGE_AUTH_HEADER]: CAP,
    [BRIDGE_SCOPE_HEADER]: encodeScope(SCOPE),
    [BRIDGE_BINDING_HEADER]: binding.handle,
    "x-opencode-session-id": binding.sessionID,
    ...overrides,
  }
  if (requestID !== undefined) headers[BRIDGE_REQUEST_HEADER] = requestID
  return new Request("http://127.0.0.1:19001/v1/responses", {
    method: "POST",
    headers,
    body: JSON.stringify(wireBody()),
    signal,
  })
}

function lease(requestID, overrides = {}) {
  return {
    kind: "subscription_lease",
    binding_id: BINDING_ID,
    request_id: requestID,
    permission_valid_until: FUTURE,
    ...overrides,
  }
}

function receipt(requestID) {
  return {
    kind: "api_receipt",
    binding_id: BINDING_ID,
    request_id: requestID,
    receipt: "C".repeat(43),
    data_endpoint: "http://127.0.0.1:18080/v1/responses",
    expires_at: FUTURE,
  }
}

function statePayload() {
  return {
    scope_id: SCOPE.scopeID,
    instance_id: SCOPE.instanceID,
    location: SCOPE.location,
    epoch: SCOPE.epoch,
    selection_revision: "3",
    catalog_revision: "0",
    catalog: [
      {
        connection_ref: REF,
        label: "Account A",
        method: "chatgpt-browser",
        status: "available",
        models: [{ id: MODEL, label: "Luna", capabilities: ["tools", "text"] }],
      },
    ],
    pending: null,
    current: null,
    status: "active",
    capabilities: { allocation_supported: false, automatic_retry: false },
  }
}

async function coreServer(handler) {
  const calls = []
  const instance = createServer(async (req, res) => {
    const chunks = []
    for await (const chunk of req) chunks.push(chunk)
    const body = chunks.length === 0 ? "" : Buffer.concat(chunks).toString("utf8")
    const call = { method: req.method, url: req.url, headers: req.headers, body }
    calls.push(call)
    try {
      const result = await handler(call)
      if (res.writableEnded || res.destroyed) return
      const status = result?.status ?? 200
      const text = result?.body === undefined ? "" : JSON.stringify(result.body)
      res.writeHead(status, { "content-type": "application/json" })
      res.end(text)
    } catch {
      if (!res.writableEnded && !res.destroyed) res.writeHead(500).end()
    }
  })
  await new Promise((resolve) => instance.listen(0, "127.0.0.1", resolve))
  const port = instance.address().port
  return {
    url: `http://127.0.0.1:${port}`,
    calls,
    close: () =>
      new Promise((resolve) => {
        instance.closeAllConnections?.()
        instance.close(resolve)
      }),
  }
}

function permitCalls(calls) {
  return calls.filter((call) => call.url === "/api/v3/opencode-managed/plugin/send-permits")
}

async function harness(options = {}) {
  const value = options.binding ?? binding()
  const core =
    options.core ??
    new CoreClient({ coreURL: options.coreURL, capability: CAP, fetch: options.fetch })
  const fetches = []
  const observer =
    options.observer ?? {
      intentForSession: () => (value.activeRequestID ? { requestID: value.activeRequestID } : undefined),
    }
  const bridge = new Bridge({
    scope: SCOPE,
    capability: CAP,
    bridgeEpoch: EPOCH,
    hooksReady: () => true,
    getBinding: (handle) => (handle === value.handle ? value : undefined),
    turn: {
      async sealBinding(record) {
        record.state = "sealed"
      },
    },
    core,
    observer,
    transport: { chatgpt: "http://127.0.0.1:19999", openai: "http://127.0.0.1:19998" },
    fetch: async (url, init) => {
      fetches.push({ url, init })
      if (options.upstreamFetch) return options.upstreamFetch(url, init)
      return new Response(SSE, { status: 200, headers: { "content-type": "text/event-stream" } })
    },
    serve: async () => ({ port: 19001, stop() {} }),
  })
  await bridge.start()
  return { bridge, binding: value, core, fetches }
}

function observerFor(value) {
  const dir = mkdtempSync(join(tmpdir(), "managed-send-permit-"))
  chmodSync(dir, 0o700)
  const assistants = []
  const values = new Map()
  const storage = {
    async scan({ prefix }) {
      return {
        entries: [...values]
          .filter(([key]) => key.startsWith(prefix))
          .map(([key, stored]) => ({ key, value: stored })),
      }
    },
    async set(key, stored) {
      values.set(key, structuredClone(stored))
    },
  }
  const observer = new ProvenanceObserver({
    scope: SCOPE,
    bridgeEpoch: EPOCH,
    storage,
    ledger: new ProvenanceLedger(dir),
    sessionContext: async () => assistants,
  })
  observer.recordPrompt({ sessionID: SESSION_ID, messageID: HUMAN_ROOT, delivery: "queue" })
  observer.candidateFor(SESSION_ID, HUMAN_ROOT).delivered = true
  observer.confirmRoot(SESSION_ID, HUMAN_ROOT)
  observer.bindRoot(SESSION_ID, HUMAN_ROOT, value)
  return { observer, assistants }
}

function deferredPermit(kind) {
  const calls = []
  let requested
  const requestedPromise = new Promise((resolve) => {
    requested = resolve
  })
  let release
  let signal
  const fetch = (url, init) => {
    const body = JSON.parse(init.body)
    signal = init.signal
    calls.push({ url, body, signal })
    requested()
    return new Promise((resolve, reject) => {
      const abort = () => reject(new DOMException("aborted", "AbortError"))
      if (init.signal?.aborted) abort()
      else init.signal?.addEventListener("abort", abort, { once: true })
      release = () => {
        init.signal?.removeEventListener("abort", abort)
        resolve(Response.json(kind === "api" ? receipt(body.request_id) : lease(body.request_id)))
      }
    })
  }
  return {
    fetch,
    calls,
    requested: requestedPromise,
    release: () => release?.(),
    get signal() {
      return signal
    },
  }
}

function stepContent(text) {
  return [{ type: "text", text, native: { itemId: `msg_${text}` } }]
}

function observation(text) {
  return {
    responseID: `resp_${text}`,
    complete: true,
    digest: "d".repeat(64),
    output: [
      {
        type: "message",
        id: `msg_${text}`,
        role: "assistant",
        content: [{ type: "output_text", text }],
      },
    ],
  }
}

function canonicalUser() {
  return { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] }
}

function canonicalAssistant(id, text) {
  return {
    id,
    role: "assistant",
    content: [{ type: "text", text, providerMetadata: { openai: { itemId: `msg_${text}` } } }],
  }
}

function persistedAssistant(id, text) {
  return { id, type: "assistant", content: stepContent(text) }
}

test("a multi-send turn obtains one Core lease per send and never reuses it", async () => {
  const srv = await coreServer(({ body }) => {
    const value = JSON.parse(body)
    return { body: lease(value.request_id) }
  })
  const b = binding()
  const { observer, assistants } = observerFor(b)
  const canonical = []
  const h = await harness({ binding: b, observer, coreURL: srv.url })
  try {
    const firstID = await observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" })
    const first = await h.bridge.handle(request(b, firstID))
    assert.equal(first.status, 200)
    assert.match(observer.intents.get(firstID).requestDigest, /^[0-9a-f]{64}$/)
    observer.attachResponse(firstID, observation("one"))
    assert.equal(observer.stepEnded(SESSION_ID, "msg_asst_1", stepContent("one")), true)
    assistants.push(persistedAssistant("msg_asst_1", "one"))
    canonical.push(canonicalAssistant("msg_asst_1", "one"))
    await observer.closeCompletedSteps(
      { sessionID: SESSION_ID, messages: [canonicalUser(), ...canonical] },
      b,
    )

    const secondID = await observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" })
    assert.notEqual(secondID, firstID)
    const second = await h.bridge.handle(request(b, secondID))
    assert.equal(second.status, 200)
    assert.match(observer.intents.get(secondID).requestDigest, /^[0-9a-f]{64}$/)
    observer.attachResponse(secondID, observation("two"))
    assert.equal(observer.stepEnded(SESSION_ID, "msg_asst_2", stepContent("two")), true)
    assistants.push(persistedAssistant("msg_asst_2", "two"))
    canonical.push(canonicalAssistant("msg_asst_2", "two"))
    await observer.closeCompletedSteps(
      { sessionID: SESSION_ID, messages: [canonicalUser(), ...canonical] },
      b,
    )

    const permits = permitCalls(srv.calls)
    assert.equal(permits.length, 2)
    assert.deepEqual(
      permits.map((call) => JSON.parse(call.body)),
      [
        { binding_id: BINDING_ID, request_id: firstID },
        { binding_id: BINDING_ID, request_id: secondID },
      ],
    )
    assert.equal(h.fetches.length, 2)
    assert.equal(h.bridge.counts.permits, 2)
    assert.equal(h.bridge.counts.upstreamSends, 2)
    for (const call of permits) {
      assert.equal(call.method, "POST")
      assert.equal(call.headers.authorization, `Bearer ${CAP}`)
      assert.deepEqual(Object.keys(JSON.parse(call.body)).sort(), ["binding_id", "request_id"])
      for (const secret of ["access-not-real", "refresh-not-real", "account-a", "cred_native"]) {
        assert.equal(call.body.includes(secret), false)
      }
    }

    const upstream = JSON.stringify(
      h.fetches.map((fetch) => ({ url: fetch.url, headers: fetch.init.headers, body: fetch.init.body })),
    )
    assert.equal(upstream.includes(FUTURE), false)
    assert.equal(upstream.includes("permission_valid_until"), false)
    assert.equal(upstream.includes("subscription_lease"), false)
    assert.equal(h.fetches[0].init.headers.authorization, "Bearer access-not-real")
    assert.equal(h.fetches[1].init.headers.authorization, "Bearer access-not-real")
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

test("Core failure, timeout, revocation or mismatch refuses the upstream send", async () => {
  const cases = [
    { name: "500", handler: () => ({ status: 500, body: { error: { code: "internal" } } }), status: 502, code: "internal" },
    {
      name: "revoked",
      handler: () => ({ status: 409, body: { error: { code: "binding_terminal" } } }),
      status: 502,
      code: "binding_terminal",
    },
    {
      name: "expired",
      handler: ({ body }) => ({ body: lease(JSON.parse(body).request_id, { permission_valid_until: PAST }) }),
      status: 410,
      code: "permit_expired",
    },
    {
      name: "wrong kind",
      handler: ({ body }) => ({ body: receipt(JSON.parse(body).request_id) }),
      status: 409,
      code: "permit_kind_mismatch",
    },
    {
      name: "wrong binding",
      handler: ({ body }) => ({ body: lease(JSON.parse(body).request_id, { binding_id: "binding_other" }) }),
      status: 502,
      code: "permit_response_invalid",
    },
    {
      name: "wrong request",
      handler: () => ({ body: lease("request_other") }),
      status: 502,
      code: "permit_response_invalid",
    },
    {
      name: "missing validity",
      handler: ({ body }) => {
        const value = lease(JSON.parse(body).request_id)
        delete value.permission_valid_until
        return { body: value }
      },
      status: 502,
      code: "timestamp_invalid",
    },
    {
      name: "lease with receipt",
      handler: ({ body }) => ({
        body: lease(JSON.parse(body).request_id, { receipt: "C".repeat(43) }),
      }),
      status: 502,
      code: "permit_invalid",
    },
  ]

  for (const item of cases) {
    const srv = await coreServer(item.handler)
    const h = await harness({ binding: binding(), coreURL: srv.url })
    try {
      const response = await h.bridge.handle(request(h.binding, REQUEST_ID))
      assert.equal(response.status, item.status, item.name)
      assert.equal((await response.json()).error.code, item.code, item.name)
      assert.equal(h.fetches.length, 0, item.name)
      assert.equal(permitCalls(srv.calls).length, 1, item.name)
    } finally {
      await h.bridge.close()
      await srv.close()
    }
  }

  const closed = await coreServer(() => ({ body: {} }))
  const closedURL = closed.url
  await closed.close()
  const unreachable = await harness({ binding: binding(), coreURL: closedURL })
  try {
    const response = await unreachable.bridge.handle(request(unreachable.binding, REQUEST_ID))
    assert.equal(response.status, 502)
    assert.equal((await response.json()).error.code, "core_unavailable")
    assert.equal(unreachable.fetches.length, 0)
  } finally {
    await unreachable.bridge.close()
  }

  let releaseSlow
  const slowResponse = new Promise((resolve) => {
    releaseSlow = resolve
  })
  const slow = await coreServer(async ({ body }) => {
    await slowResponse
    return { body: lease(JSON.parse(body).request_id) }
  })
  const timeoutCore = new CoreClient({
    coreURL: slow.url,
    capability: CAP,
    fetch: (url, init) => fetch(url, { ...init, signal: AbortSignal.timeout(20) }),
  })
  const timedOut = await harness({ binding: binding(), core: timeoutCore })
  try {
    const response = await timedOut.bridge.handle(request(timedOut.binding, REQUEST_ID))
    assert.equal(response.status, 502)
    assert.equal((await response.json()).error.code, "core_unavailable")
    assert.equal(timedOut.fetches.length, 0)
  } finally {
    releaseSlow()
    await timedOut.bridge.close()
    await slow.close()
  }
})

test("a duplicate or missing request ID never causes an extra upstream send", async () => {
  const granted = new Set()
  const srv = await coreServer(({ body }) => {
    const value = JSON.parse(body)
    if (granted.has(value.request_id)) return { status: 409, body: { error: { code: "permit_consumed" } } }
    granted.add(value.request_id)
    return { body: lease(value.request_id) }
  })
  const h = await harness({ binding: binding(), coreURL: srv.url })
  try {
    const first = await h.bridge.handle(request(h.binding, REQUEST_ID))
    assert.equal(first.status, 200)
    assert.equal(h.fetches.length, 1)

    const duplicate = await h.bridge.handle(request(h.binding, REQUEST_ID))
    assert.equal(duplicate.status, 502)
    assert.equal((await duplicate.json()).error.code, "permit_consumed")
    assert.equal(h.fetches.length, 1)
    assert.equal(permitCalls(srv.calls).length, 2)

    const missing = await h.bridge.handle(request(h.binding, undefined))
    assert.equal(missing.status, 409)
    assert.equal((await missing.json()).error.code, "missing_request")
    assert.equal(h.fetches.length, 1)
    assert.equal(permitCalls(srv.calls).length, 2)
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

test("cancellation after the Core lease and before the upstream fetch sends nothing", async () => {
  let granted
  const grant = new Promise((resolve) => {
    granted = resolve
  })
  let respond
  const responseReady = new Promise((resolve) => {
    respond = resolve
  })
  const srv = await coreServer(async ({ body }) => {
    granted(JSON.parse(body).request_id)
    await responseReady
    return { body: lease(JSON.parse(body).request_id) }
  })
  const h = await harness({ binding: binding(), coreURL: srv.url })
  try {
    const pending = h.bridge.handle(request(h.binding, REQUEST_ID))
    assert.equal(await grant, REQUEST_ID)
    await h.bridge.close()
    respond()
    const response = await pending
    assert.equal(response.status, 503)
    assert.equal((await response.json()).error.code, "bridge_closed")
    assert.equal(h.fetches.length, 0)
    assert.equal(h.bridge.counts.permits, 1)
  } finally {
    await srv.close()
  }
})

test("cancellation after the upstream fetch starts is best-effort and reports a failure", async () => {
  const srv = await coreServer(({ body }) => ({ body: lease(JSON.parse(body).request_id) }))
  let started
  const fetchStarted = new Promise((resolve) => {
    started = resolve
  })
  const h = await harness({
    binding: binding(),
    coreURL: srv.url,
    upstreamFetch: async (url, init) => {
      started()
      return await new Promise((resolve, reject) => {
        const abort = () => reject(new DOMException("aborted", "AbortError"))
        if (init.signal?.aborted) abort()
        else init.signal?.addEventListener("abort", abort, { once: true })
      })
    },
  })
  try {
    const pending = h.bridge.handle(request(h.binding, REQUEST_ID))
    await fetchStarted
    await h.bridge.close()
    const response = await pending
    assert.equal(response.status, 502)
    assert.equal((await response.json()).error.code, "bridge_upstream_failed")
    assert.equal(h.fetches.length, 1)
  } finally {
    await srv.close()
  }
})

test("an incoming abort while the Core permit is pending sends nothing for subscription and API", async () => {
  for (const kind of ["subscription", "api"]) {
    const b = binding(kind)
    const { observer } = observerFor(b)
    const permit = deferredPermit(kind)
    const core = new CoreClient({
      coreURL: "http://127.0.0.1:1",
      capability: CAP,
      fetch: permit.fetch,
    })
    const h = await harness({ binding: b, observer, core })
    try {
      const requestID = await observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" })
      const controller = new AbortController()
      const pending = h.bridge.handle(request(b, requestID, {}, controller.signal))
      await permit.requested
      controller.abort()
      permit.release()
      const response = await pending
      assert.equal(response.status, 503, kind)
      assert.equal((await response.json()).error.code, "request_aborted", kind)
      assert.equal(permit.calls.length, 1, kind)
      assert.equal(permit.calls[0].body.request_id, requestID, kind)
      assert.equal(permit.signal.aborted, true, kind)
      assert.equal(h.fetches.length, 0, kind)
      assert.equal(h.bridge.counts.permits, 1, kind)
      assert.equal(observer.intents.has(requestID), true, kind)
      await assert.rejects(
        observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" }),
        /another primary send is still unclosed/,
        kind,
      )
    } finally {
      await h.bridge.close()
    }
  }
})

test("an already aborted incoming request requests no permit and sends nothing", async () => {
  const srv = await coreServer(() => ({ body: lease(REQUEST_ID) }))
  const h = await harness({ binding: binding(), coreURL: srv.url })
  try {
    const controller = new AbortController()
    controller.abort()
    const response = await h.bridge.handle(request(h.binding, REQUEST_ID, {}, controller.signal))
    assert.equal(response.status, 503)
    assert.equal((await response.json()).error.code, "request_aborted")
    assert.equal(permitCalls(srv.calls).length, 0)
    assert.equal(h.fetches.length, 0)
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

test("a public execution interruption while the permit is pending refuses the send", async () => {
  const b = binding()
  const { observer } = observerFor(b)
  const permit = deferredPermit("subscription")
  const core = new CoreClient({
    coreURL: "http://127.0.0.1:1",
    capability: CAP,
    fetch: permit.fetch,
  })
  const h = await harness({ binding: b, observer, core })
  try {
    const requestID = await observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" })
    const pending = h.bridge.handle(request(b, requestID))
    await permit.requested
    await observer.onEvent({ type: "session.execution.interrupted", data: { sessionID: SESSION_ID } })
    assert.equal(observer.blocked.has(SESSION_ID), true)
    permit.release()
    const response = await pending
    assert.equal(response.status, 503)
    assert.equal((await response.json()).error.code, "observer_blocked")
    assert.equal(h.fetches.length, 0)
    assert.equal(observer.intents.has(requestID), true)
    assert.equal(observer.blocked.has(SESSION_ID), true)
    assert.equal(observer.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
  } finally {
    await h.bridge.close()
  }
})

test("an incoming abort after the upstream fetch starts aborts that one attempt", async () => {
  const srv = await coreServer(({ body }) => ({ body: lease(JSON.parse(body).request_id) }))
  let started
  const fetchStarted = new Promise((resolve) => {
    started = resolve
  })
  let releaseUpstream
  let upstreamSignal
  const h = await harness({
    binding: binding(),
    coreURL: srv.url,
    upstreamFetch: (url, init) => {
      upstreamSignal = init.signal
      started()
      return new Promise((resolve, reject) => {
        const abort = () => reject(new DOMException("aborted", "AbortError"))
        if (init.signal?.aborted) abort()
        else init.signal?.addEventListener("abort", abort, { once: true })
        releaseUpstream = () =>
          resolve(new Response(SSE, { status: 200, headers: { "content-type": "text/event-stream" } }))
      })
    },
  })
  try {
    const controller = new AbortController()
    const pending = h.bridge.handle(request(h.binding, REQUEST_ID, {}, controller.signal))
    await fetchStarted
    controller.abort()
    releaseUpstream()
    const response = await pending
    assert.equal(h.fetches.length, 1)
    assert.equal(h.bridge.counts.upstreamSends, 1)
    assert.equal(upstreamSignal.aborted, true)
    assert.equal(response.status, 502)
    assert.equal((await response.json()).error.code, "bridge_upstream_failed")
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

test("a failed grant leaves the D8 intent open and blocks the next primary send", async () => {
  const srv = await coreServer(() => ({ status: 500, body: { error: { code: "internal" } } }))
  const b = binding()
  const { observer, assistants } = observerFor(b)
  const h = await harness({ binding: b, observer, coreURL: srv.url })
  try {
    const requestID = await observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" })
    const response = await h.bridge.handle(request(b, requestID))
    assert.equal(response.status, 502)
    assert.equal((await response.json()).error.code, "internal")
    assert.equal(h.fetches.length, 0)
    assert.equal(observer.intents.has(requestID), true)
    assert.equal(observer.responses.has(requestID), false)
    assert.equal(b.activeRequestID, requestID)
    await assert.rejects(
      observer.beforeSend({ sessionID: SESSION_ID, kind: "primary" }),
      /another primary send is still unclosed/,
    )

    assistants.push(persistedAssistant("msg_asst_1", "one"))
    await observer.closeCompletedSteps(
      { sessionID: SESSION_ID, messages: [canonicalUser(), canonicalAssistant("msg_asst_1", "one")] },
      b,
    )
    assert.equal(observer.intents.has(requestID), true)
    assert.equal(observer.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

test("Core catalog and permit payloads carry only opaque identifiers", async () => {
  const srv = await coreServer(({ url, body }) => {
    if (url === "/api/v3/opencode-managed/plugin/state") return { body: statePayload() }
    if (url === "/api/v3/opencode-managed/plugin/catalog") return { body: { catalog_revision: "1" } }
    if (url === "/api/v3/opencode-managed/plugin/send-permits") {
      return { body: lease(JSON.parse(body).request_id) }
    }
    return { status: 404, body: { error: { code: "not_found" } } }
  })
  try {
    const core = new CoreClient({ coreURL: srv.url, capability: CAP })
    const projection = await core.state()
    await core.publishCatalog({
      scope: { epoch: SCOPE.epoch, scopeID: SCOPE.scopeID },
      catalogRevision: projection.catalogRevision,
      catalog: projection.catalog,
    })
    await core.permit({ bindingID: BINDING_ID, requestID: REQUEST_ID })

    const catalogCall = srv.calls.find((call) => call.url.endsWith("/catalog"))
    const permitCall = srv.calls.find((call) => call.url.endsWith("/send-permits"))
    assert.deepEqual(Object.keys(JSON.parse(catalogCall.body)).sort(), ["catalog", "catalog_revision", "epoch"])
    assert.deepEqual(Object.keys(JSON.parse(permitCall.body)).sort(), ["binding_id", "request_id"])
    for (const call of [catalogCall, permitCall]) {
      assert.equal(call.headers.authorization, `Bearer ${CAP}`)
      assert.equal(call.headers["x-modelrouter-scope-capability"], undefined)
      assert.equal(call.headers["x-modelrouter-strict-handle"], undefined)
      assert.equal(call.headers["x-api-key"], undefined)
      for (const secret of ["access-not-real", "refresh-not-real", "account-a", "cred_native"]) {
        assert.equal(call.body.includes(secret), false)
      }
      for (const field of ["metadata", "accessToken", "refreshToken", "clientID", "accountID"]) {
        assert.equal(call.body.includes(field), false, field)
      }
    }
    for (const entry of JSON.parse(catalogCall.body).catalog) {
      assert.deepEqual(Object.keys(entry).sort(), ["connection_ref", "label", "method", "models", "status"])
    }
  } finally {
    await srv.close()
  }
})

test("the normal API receipt flow still uses exactly one permit and one data send", async () => {
  const srv = await coreServer(({ url, body }) => {
    if (url === "/api/v3/opencode-managed/plugin/send-permits") {
      return { body: receipt(JSON.parse(body).request_id) }
    }
    return { status: 404, body: { error: { code: "not_found" } } }
  })
  const h = await harness({ binding: binding("api"), coreURL: srv.url })
  try {
    const response = await h.bridge.handle(request(h.binding, REQUEST_ID))
    assert.equal(response.status, 200)
    const permits = permitCalls(srv.calls)
    assert.equal(permits.length, 1)
    assert.deepEqual(JSON.parse(permits[0].body), { binding_id: BINDING_ID, request_id: REQUEST_ID })
    assert.equal(h.fetches.length, 1)
    assert.equal(h.fetches[0].url, "http://127.0.0.1:18080/v1/responses")
    assert.equal(h.fetches[0].init.headers.authorization, `Bearer ${"C".repeat(43)}`)
    assert.equal(JSON.stringify(h.fetches[0].init.headers).includes("permission_valid_until"), false)
  } finally {
    await h.bridge.close()
    await srv.close()
  }
})

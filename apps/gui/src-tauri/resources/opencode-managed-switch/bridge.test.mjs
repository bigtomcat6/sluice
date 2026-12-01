import assert from "node:assert/strict"
import { test } from "node:test"
import { Bridge, mapCanonical, responsesDataEndpoint } from "./bridge.mjs"
import { buildProfile } from "./profiles.mjs"
import { encodeScope } from "./scope.mjs"
import {
  BRIDGE_AUTH_HEADER,
  BRIDGE_BINDING_HEADER,
  BRIDGE_REQUEST_HEADER,
  BRIDGE_SCOPE_HEADER,
  BRIDGE_SEND_HEADER,
} from "./constants.mjs"

const CAP = "A".repeat(43)
const EPOCH = "B".repeat(43)
const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const REF = "ref_account_a"
const MODEL = "gpt-5.6-luna"
const REQUEST_ID = "request_1234567890"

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

function profile() {
  return buildProfile(
    {
      kind: "subscription",
      integrationID: "openai",
      connection: { type: "credential", id: REF, label: "Account A", method: "oauth" },
      methodID: "chatgpt-browser",
      model: MODEL,
      metadata: { accountID: "account-a" },
    },
    credential(),
    { sessionID: "ses_1", humanRoot: "msg_root", affinity: "ses_parent" },
  )
}

function wireBody(overrides = {}) {
  return {
    model: "modelresponses",
    instructions: "synthetic",
    input: [
      { type: "message", role: "user", content: [{ type: "input_text", text: "hello" }] },
      {
        type: "reasoning",
        id: "rs_1",
        summary: [{ type: "summary_text", text: "reason" }],
        encrypted_content: "enc",
      },
      {
        type: "message",
        id: "msg_1",
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: "commentary" }],
        phase: "commentary",
      },
    ],
    stream: true,
    store: false,
    include: ["reasoning.encrypted_content"],
    ...overrides,
  }
}

function toolWireBody() {
  const input = JSON.parse('{"__proto__":{"business":"must survive"},"text":"tool-input"}')
  const result = JSON.parse('{"__proto__":{"business":"tool result survives"}}')
  return {
    model: "modelresponses",
    input: [
      { type: "message", role: "user", content: [{ type: "input_text", text: "hello" }] },
      { type: "function_call", id: "fc_1", call_id: "fc_1", name: "probe_tool", arguments: JSON.stringify(input) },
      { type: "function_call_output", call_id: "fc_1", output: JSON.stringify(result) },
    ],
    stream: true,
    store: false,
    tools: [
      {
        type: "function",
        name: "probe_tool",
        description: "Synthetic probe tool",
        parameters: { type: "object", properties: { text: { type: "string" } }, additionalProperties: false },
      },
    ],
  }
}

async function harness(options = {}) {
  const binding = {
    handle: "handle_123456789012345678901234",
    sessionID: "ses_1",
    humanRoot: "msg_root",
    affinity: "ses_parent",
    bridgeEpoch: EPOCH,
    scope: SCOPE,
    target: options.target ?? { kind: "subscription", connectionRef: REF, model: MODEL },
    claim: { bindingID: "binding_1", kind: options.target?.kind === "api" ? "api_receipt" : "subscription_lease" },
    credential: options.target?.kind === "api" ? undefined : { profile: profile(), methodID: "chatgpt-browser" },
    state: "active",
    expiresAt: Date.now() + 60_000,
    activeRequestID: REQUEST_ID,
  }
  const permits = []
  const fetches = []
  const sealed = []
  const core = {
    async permit(input) {
      permits.push(input)
      if (options.target?.kind === "api") {
        return {
          kind: "api_receipt",
          bindingID: "binding_1",
          requestID: input.requestID,
          receipt: "C".repeat(43),
          dataEndpoint: options.dataEndpoint ?? "http://127.0.0.1:18080/v1/responses",
          expiresAt: "2099-01-01T00:00:00Z",
        }
      }
      return {
        kind: "subscription_lease",
        bindingID: "binding_1",
        requestID: input.requestID,
        permissionValidUntil: "2099-01-01T00:00:00Z",
      }
    },
  }
  const turn = {
    async sealBinding(b, reason) {
      b.state = "sealed"
      sealed.push(reason)
    },
  }
  const observer = {
    intentForSession(sessionID) {
      return sessionID === "ses_1" ? { requestID: REQUEST_ID } : undefined
    },
  }
  const bridge = new Bridge({
    scope: SCOPE,
    capability: CAP,
    bridgeEpoch: EPOCH,
    hooksReady: () => true,
    getBinding: (handle) => (handle === binding.handle ? binding : undefined),
    turn,
    core,
    observer,
    transport: { chatgpt: "http://127.0.0.1:19999", openai: "http://127.0.0.1:19998" },
    fetch: async (url, init) => {
      fetches.push({ url, init })
      return new Response("data: {\"type\":\"response.completed\"}\n\n", {
        status: 200,
        headers: { "content-type": "text/event-stream" },
      })
    },
    serve: async () => ({ port: 19001, stop() {} }),
  })
  await bridge.start()
  return { bridge, binding, permits, fetches, sealed }
}

function request(binding, overrides = {}) {
  return new Request("http://127.0.0.1:19001/v1/responses", {
    method: "POST",
    headers: {
      "content-type": "application/json",
      [BRIDGE_AUTH_HEADER]: CAP,
      [BRIDGE_SCOPE_HEADER]: encodeScope(SCOPE),
      [BRIDGE_BINDING_HEADER]: binding.handle,
      [BRIDGE_REQUEST_HEADER]: REQUEST_ID,
      "x-opencode-session-id": binding.sessionID,
      ...overrides,
    },
    body: JSON.stringify(wireBody()),
  })
}

test("subscription send maps only the canonical origin and preserves bound state", async () => {
  const h = await harness()
  try {
    const response = await h.bridge.handle(request(h.binding))
    assert.equal(response.status, 200)
    assert.equal(response.headers.get(BRIDGE_SEND_HEADER), REQUEST_ID)
    assert.equal(h.permits.length, 1)
    assert.equal(h.permits[0].bindingID, "binding_1")
    assert.equal(h.permits[0].requestID, REQUEST_ID)
    assert.equal(h.fetches.length, 1)
    assert.equal(h.fetches[0].url, "http://127.0.0.1:19999/backend-api/codex/responses")
    assert.equal(h.fetches[0].init.redirect, "error")
    const headers = h.fetches[0].init.headers
    assert.equal(headers.authorization, "Bearer access-not-real")
    assert.equal(headers["session-id"], "ses_parent")
    assert.equal(headers[BRIDGE_AUTH_HEADER], undefined)
    assert.equal(headers[BRIDGE_BINDING_HEADER], undefined)
    assert.equal(headers[BRIDGE_SCOPE_HEADER], undefined)
    const body = JSON.parse(h.fetches[0].init.body)
    assert.equal(body.model, MODEL)
    assert.equal(body.input[1].encrypted_content, "enc")
    assert.equal(body.input[2].phase, "commentary")
    assert.equal(body.store, false)
    assert.equal(body.stream, true)
  } finally {
    await h.bridge.close()
  }
})

test("a real subscription send preserves the tool input/result __proto__ business key on wire", async () => {
  const h = await harness()
  try {
    const body = toolWireBody()
    const response = await h.bridge.handle(
      new Request("http://127.0.0.1:19001/v1/responses", {
        method: "POST",
        headers: request(h.binding).headers,
        body: JSON.stringify(body),
      }),
    )
    assert.equal(response.status, 200)
    assert.equal(h.fetches.length, 1)
    const sent = JSON.parse(h.fetches[0].init.body)
    const call = sent.input.find((item) => item.type === "function_call")
    const output = sent.input.find((item) => item.type === "function_call_output")
    const args = JSON.parse(call.arguments)
    const result = JSON.parse(output.output)
    assert.equal(Object.hasOwn(args, "__proto__"), true)
    assert.equal(Object.hasOwn(result, "__proto__"), true)
    assert.deepEqual(args, JSON.parse(body.input[1].arguments))
    assert.deepEqual(result, JSON.parse(body.input[2].output))
    assert.equal(Object.getPrototypeOf(args), Object.prototype)
    assert.equal(Object.getPrototypeOf(result), Object.prototype)
    assert.equal(Object.prototype.business, undefined)
    assert.equal(Object.getPrototypeOf({}), Object.prototype)
  } finally {
    await h.bridge.close()
  }
})

test("gate failures happen before any permit or upstream send", async () => {
  const h = await harness()
  try {
    const cases = [
      [{ [BRIDGE_AUTH_HEADER]: "wrong" }, "cap_invalid"],
      [{ [BRIDGE_SCOPE_HEADER]: encodeScope({ ...SCOPE, epoch: "8" }) }, "scope_mismatch"],
      [{ [BRIDGE_BINDING_HEADER]: "missing" }, "unknown_binding"],
      [{ [BRIDGE_REQUEST_HEADER]: "wrong_request_1234" }, "request_mismatch"],
      [{ "x-opencode-session-id": "ses_other" }, "session_mismatch"],
      [{ "content-type": "text/plain" }, "unsupported_media_type"],
    ]
    for (const [headers, code] of cases) {
      const response = await h.bridge.handle(request(h.binding, headers))
      assert.equal(response.status >= 400, true)
      assert.equal((await response.json()).error.code, code)
    }
    assert.equal(h.permits.length, 0)
    assert.equal(h.fetches.length, 0)
  } finally {
    await h.bridge.close()
  }
})

test("API receipt uses the complete permit URL and only its receipt as bearer", async () => {
  const h = await harness({ target: { kind: "api", endpoint: "modelresponses", provider: "router", model: MODEL, configRevision: "a".repeat(64) } })
  try {
    const response = await h.bridge.handle(request(h.binding))
    assert.equal(response.status, 200)
    assert.equal(h.fetches.length, 1)
    assert.equal(h.fetches[0].url, "http://127.0.0.1:18080/v1/responses")
    const headers = h.fetches[0].init.headers
    assert.equal(headers.authorization, `Bearer ${"C".repeat(43)}`)
    assert.equal(headers["content-type"], "application/json")
    assert.equal(headers[BRIDGE_AUTH_HEADER], undefined)
    assert.equal(headers[BRIDGE_SCOPE_HEADER], undefined)
    assert.equal(headers[BRIDGE_REQUEST_HEADER], undefined)
    assert.equal(headers["x-modelrouter-strict-handle"], undefined)
    assert.equal(headers["x-api-key"], undefined)
    const body = JSON.parse(h.fetches[0].init.body)
    assert.equal(body.model, MODEL)
  } finally {
    await h.bridge.close()
  }
})

test("the API data edge keeps the tool input/result __proto__ business key", async () => {
  const h = await harness({
    target: { kind: "api", endpoint: "modelresponses", provider: "router", model: MODEL, configRevision: "a".repeat(64) },
  })
  try {
    const body = toolWireBody()
    const response = await h.bridge.handle(
      new Request("http://127.0.0.1:19001/v1/responses", {
        method: "POST",
        headers: request(h.binding).headers,
        body: JSON.stringify(body),
      }),
    )
    assert.equal(response.status, 200)
    assert.equal(h.fetches.length, 1)
    const sent = JSON.parse(h.fetches[0].init.body)
    const args = JSON.parse(sent.input.find((item) => item.type === "function_call").arguments)
    const result = JSON.parse(sent.input.find((item) => item.type === "function_call_output").output)
    assert.equal(Object.hasOwn(args, "__proto__"), true)
    assert.equal(Object.hasOwn(result, "__proto__"), true)
    assert.deepEqual(args, JSON.parse(body.input[1].arguments))
    assert.deepEqual(result, JSON.parse(body.input[2].output))
    assert.equal(Object.getPrototypeOf({}), Object.prototype)
    assert.equal(Object.prototype.business, undefined)
  } finally {
    await h.bridge.close()
  }
})

test("legacy Chat data endpoint is refused rather than translated", async () => {
  const h = await harness({
    target: { kind: "api", endpoint: "modelresponses", provider: "router", model: MODEL, configRevision: "a".repeat(64) },
    dataEndpoint: "http://127.0.0.1:18080/v1/chat/completions",
  })
  try {
    const response = await h.bridge.handle(request(h.binding))
    assert.equal(response.status, 503)
    assert.equal((await response.json()).error.code, "data_edge_not_responses")
    assert.equal(h.fetches.length, 0)
    assert.deepEqual(h.sealed, ["failed"])
  } finally {
    await h.bridge.close()
  }
})

test("the private RPC path bypasses the Responses capability gate", async () => {
  const h = await harness()
  try {
    h.bridge.rpc = { handle: async () => new Response("rpc-ok", { status: 200 }) }
    const response = await h.bridge.handle(
      new Request("http://127.0.0.1:19001/v1/modelrouter-managed/rpc", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: "{}",
      }),
    )
    assert.equal(response.status, 200)
    assert.equal(await response.text(), "rpc-ok")
  } finally {
    await h.bridge.close()
  }
})

test("canonical URL mapping rejects arbitrary origins and non-Responses paths", () => {
  assert.equal(
    mapCanonical("https://chatgpt.com/backend-api/codex/responses", {
      chatgpt: "http://127.0.0.1:19999",
      openai: "http://127.0.0.1:19998",
    }),
    "http://127.0.0.1:19999/backend-api/codex/responses",
  )
  assert.equal(mapCanonical("https://evil.example/v1/responses"), undefined)
  assert.equal(mapCanonical("http://api.openai.com/v1/responses"), undefined)
  assert.equal(responsesDataEndpoint("http://127.0.0.1:18080/v1/responses"), "http://127.0.0.1:18080/v1/responses")
  assert.equal(responsesDataEndpoint("http://127.0.0.1:18080/v1/chat/completions"), undefined)
  assert.equal(responsesDataEndpoint("http://127.0.0.1:18080/v1/responses?x=1"), undefined)
  assert.equal(responsesDataEndpoint("http://localhost:18080/v1/responses"), undefined)
  assert.equal(responsesDataEndpoint("https://127.0.0.1:18080/v1/responses"), undefined)
  assert.equal(responsesDataEndpoint("http://127.0.0.1:18080/v1/responses/"), undefined)
})

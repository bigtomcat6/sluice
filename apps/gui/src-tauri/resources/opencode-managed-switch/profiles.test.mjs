import assert from "node:assert/strict"
import { test } from "node:test"
import {
  METHODS,
  SUBSCRIPTION_ENDPOINTS,
  assertModelAllowed,
  buildProfile,
  credentialIdentity,
  filterProfile,
  mapRequest,
  methodCapabilities,
  methodCapability,
  methodModels,
  normalizeTargetIdentity,
  targetIdentity,
} from "./profiles.mjs"

const ACCESS = "synthetic-access-token-not-real"
const REFRESH = "synthetic-refresh-token-not-real"
const ACCOUNT = "synthetic-account-id-not-real"
const CLIENT = "synthetic-client-id-not-real"
const SCOPE = "chatgpt.tokens.use.direct"
const CONNECTION_ID = "cred_synthetic_oauth"

const SESSION = Object.freeze({
  sessionID: "ses_synthetic_child",
  humanRoot: "msg_synthetic_root",
  affinity: "ses_synthetic_affinity_parent",
})

function connection(overrides = {}) {
  return {
    type: "credential",
    id: CONNECTION_ID,
    label: "Synthetic OAuth",
    method: "oauth",
    ...overrides,
  }
}

function metadata(method) {
  return method === "chatgpt-token-sharing" ? { clientID: CLIENT, scopes: [SCOPE] } : { accountID: ACCOUNT }
}

function defaultModel(method) {
  return method === "chatgpt-token-sharing" ? "gpt-5.6-sol" : "gpt-5.6-luna"
}

function target(method, overrides = {}) {
  return {
    kind: "subscription",
    integrationID: "openai",
    connection: connection(),
    methodID: method,
    model: defaultModel(method),
    metadata: metadata(method),
    ...overrides,
  }
}

function credential(method, overrides = {}) {
  return {
    type: "oauth",
    methodID: method,
    refresh: REFRESH,
    access: ACCESS,
    expires: Date.now() + 60 * 60 * 1000,
    metadata: metadata(method),
    ...overrides,
  }
}

function profileFor(method) {
  return buildProfile(target(method), credential(method), SESSION)
}

function expectCode(fn, code) {
  assert.throws(fn, (error) => {
    assert.equal(error.name, "ManagedSwitchError")
    assert.equal(error.code, code, error.message)
    return true
  })
}

// The real provider request body recorded by the full Host harness: assistant
// messages carry phase (commentary / explicit null), reasoning items carry
// summary + encrypted_content (ciphertext / explicit null), and the default
// OpenAI Responses provider asks for encrypted reasoning via include.
function realWireBody(method, overrides = {}) {
  const response = `resp_${method}`
  return {
    model: defaultModel(method),
    instructions: `synthetic instructions (${method})`,
    input: [
      {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: `first turn (${method})` }],
      },
      {
        type: "reasoning",
        id: `rs_${response}_1`,
        summary: [{ type: "summary_text", text: "reasoning-before-tool" }],
        encrypted_content: "enc-1",
      },
      {
        type: "message",
        id: `msg_${response}_1`,
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: `answer-${method}-1` }],
        phase: "commentary",
      },
      {
        type: "function_call",
        id: `fc_${response}_1`,
        call_id: `fc_${response}_1`,
        name: "mrhsdk_echo",
        arguments: '{"text":"host-tool"}',
      },
      {
        type: "function_call_output",
        call_id: `fc_${response}_1`,
        output: "tool:host-tool",
      },
      {
        type: "reasoning",
        id: `rs_${response}_2`,
        summary: [{ type: "summary_text", text: "reasoning-after-tool" }],
        encrypted_content: null,
      },
      {
        type: "message",
        id: `msg_${response}_2`,
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: `answer-${method}-2` }],
        phase: null,
      },
      {
        type: "message",
        role: "user",
        content: [{ type: "input_text", text: `second turn (${method})` }],
      },
    ],
    stream: true,
    store: false,
    include: ["reasoning.encrypted_content"],
    tools: [
      {
        type: "function",
        name: "mrhsdk_echo",
        description: "Synthetic echo tool",
        parameters: {
          type: "object",
          properties: { text: { type: "string" } },
          required: ["text"],
          additionalProperties: false,
        },
        strict: false,
      },
    ],
    tool_choice: "auto",
    reasoning: { effort: "medium", summary: "auto" },
    text: { verbosity: "low" },
    max_output_tokens: 1024,
    temperature: 0.2,
    top_p: 0.9,
    ...overrides,
  }
}

test("the three OpenAI methods keep their exact IDs, endpoints and backend identity", () => {
  assert.deepEqual([...METHODS], ["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"])
  assert.equal(SUBSCRIPTION_ENDPOINTS["chatgpt-token-sharing"], "https://api.openai.com/v1/responses")
  assert.equal(SUBSCRIPTION_ENDPOINTS["chatgpt-browser"], "https://chatgpt.com/backend-api/codex/responses")
  assert.equal(SUBSCRIPTION_ENDPOINTS["chatgpt-headless"], "https://chatgpt.com/backend-api/codex/responses")

  const tokenSharing = methodCapability("chatgpt-token-sharing")
  assert.equal(tokenSharing.backend, "openai-api")
  assert.equal(tokenSharing.origin, "https://api.openai.com")
  assert.equal(tokenSharing.path, "/v1/responses")
  assert.equal(tokenSharing.transport, "http")
  assert.equal(tokenSharing.supports.accountIdentityHeader, false)
  assert.equal(tokenSharing.supports.maxOutputTokens, true)

  for (const method of ["chatgpt-browser", "chatgpt-headless"]) {
    const capability = methodCapability(method)
    assert.equal(capability.backend, "codex")
    assert.equal(capability.origin, "https://chatgpt.com")
    assert.equal(capability.path, "/backend-api/codex/responses")
    assert.equal(capability.supports.accountIdentityHeader, true)
    assert.equal(capability.supports.maxOutputTokens, false)
  }

  assert.deepEqual(
    methodCapabilities().map((capability) => capability.methodID),
    [...METHODS],
  )

  assert.ok(methodModels("chatgpt-token-sharing").some((model) => model.id === "gpt-5.6-sol"))
  assert.ok(methodModels("chatgpt-token-sharing").some((model) => model.id === "gpt-6.2-sol"))
  assert.equal(methodModels("chatgpt-token-sharing").every((model) => !model.id.startsWith("gpt-5.5")), true)
  assert.ok(methodModels("chatgpt-browser").some((model) => model.id === "gpt-5.6-luna"))
  assert.ok(methodModels("chatgpt-browser").some((model) => model.id === "gpt-6.2-sol"))
  assert.equal(methodModels("chatgpt-browser").every((model) => !model.id.startsWith("gpt-5.5")), true)
  expectCode(() => methodModels("chatgpt-unknown"), "profile_unknown_method")
})

test("unknown methods fail closed and are never defaulted", () => {
  expectCode(() => methodCapability("chatgpt-unknown"), "profile_unknown_method")
  expectCode(() => filterProfile(target("chatgpt-token-sharing", { methodID: "chatgpt-unknown" })), "profile_unknown_method")
  expectCode(
    () => buildProfile(target("chatgpt-token-sharing", { methodID: "chatgpt-unknown" }), credential("chatgpt-token-sharing"), SESSION),
    "profile_unknown_method",
  )
  expectCode(() => assertModelAllowed("chatgpt-unknown", "gpt-5.6-sol"), "profile_unknown_method")
})

test("token-sharing profile keeps the API endpoint, session headers and body policy", () => {
  const profile = profileFor("chatgpt-token-sharing")
  assert.equal(profile.endpoint, "https://api.openai.com/v1/responses")
  assert.equal(profile.connectionID, CONNECTION_ID)
  assert.equal(Object.hasOwn(profile, "refresh"), false)
  assert.equal(Object.hasOwn(profile, "metadata"), false)
  assert.equal(JSON.stringify(profile).includes(REFRESH), false)
  assert.equal(JSON.stringify(profile).includes(CLIENT), false)
  assert.equal(JSON.stringify(profile).includes(ACCOUNT), false)

  const request = mapRequest(profile, realWireBody("chatgpt-token-sharing"))
  assert.equal(request.url, "https://api.openai.com/v1/responses")
  assert.equal(request.method, "POST")
  assert.equal(request.headers.authorization, `Bearer ${ACCESS}`)
  assert.equal(request.headers["session-id"], SESSION.affinity)
  assert.equal(request.headers["session-id"] === SESSION.humanRoot, false)
  assert.equal(request.headers["thread-id"], SESSION.sessionID)
  assert.equal(request.headers["x-client-request-id"], SESSION.sessionID)
  assert.equal(request.headers.originator, undefined)
  assert.equal(request.headers["x-codex-beta-features"], undefined)
  assert.equal(request.headers["chatgpt-account-id"], undefined)
  assert.equal(request.body.max_output_tokens, 1024)
  assert.equal(request.body.stream, true)
  assert.equal(request.body.store, false)
  assert.equal(request.body.include.length, 1)
  assert.equal(request.body.include[0], "reasoning.encrypted_content")
})

test("browser and headless keep the Codex endpoint, Codex headers and drop max_output_tokens", () => {
  for (const method of ["chatgpt-browser", "chatgpt-headless"]) {
    const profile = profileFor(method)
    assert.equal(profile.endpoint, "https://chatgpt.com/backend-api/codex/responses")

    const request = mapRequest(profile, realWireBody(method))
    assert.equal(request.url, "https://chatgpt.com/backend-api/codex/responses")
    assert.equal(request.headers.authorization, `Bearer ${ACCESS}`)
    assert.equal(request.headers.originator, "opencode")
    assert.equal(request.headers["x-codex-beta-features"], "remote_compaction_v2")
    assert.equal(request.headers["chatgpt-account-id"], ACCOUNT)
    assert.equal(request.headers["session-id"], SESSION.affinity)
    assert.equal(request.headers["thread-id"], undefined)
    assert.equal(request.headers["x-client-request-id"], undefined)
    assert.equal(request.body.max_output_tokens, undefined)
    assert.equal(request.body.stream, true)
    assert.equal(request.body.store, false)
  }
})

test("the frozen method capability never carries account, client, scope, metadata or token values", () => {
  const safe = filterProfile(target("chatgpt-browser"), credential("chatgpt-browser"))
  const serialized = JSON.stringify(safe)

  for (const secret of [ACCESS, REFRESH, ACCOUNT, CLIENT, SCOPE]) {
    assert.equal(serialized.includes(secret), false, `capability leaked ${secret}`)
  }
  for (const forbidden of ["access", "refresh", "accountID", "clientID", "scopes", "metadata", "authorization"]) {
    assert.equal(Object.hasOwn(safe, forbidden), false, `capability exposes ${forbidden}`)
    assert.equal(serialized.includes(`"${forbidden}"`), false, `capability mentions ${forbidden}`)
  }
  assert.equal(Object.isFrozen(safe), true)
  assert.equal(Object.isFrozen(safe.supports), true)
  assert.equal(Object.isFrozen(methodCapabilities()), true)
})

test("target identity is metadata-free and separates backend from model", () => {
  const tokenSharing = targetIdentity(target("chatgpt-token-sharing"))
  assert.deepEqual(tokenSharing, {
    kind: "subscription",
    methodID: "chatgpt-token-sharing",
    model: "gpt-5.6-sol",
    backend: "openai-api",
    connectionID: CONNECTION_ID,
  })
  assert.equal(Object.hasOwn(tokenSharing, "metadata"), false)
  assert.equal(Object.hasOwn(tokenSharing, "connection"), false)

  const codex = targetIdentity(target("chatgpt-browser"))
  assert.equal(codex.backend, "codex")
  assert.equal(codex.model, "gpt-5.6-luna")

  // Same model, different backend/method: the identity differs.
  assert.notDeepEqual(tokenSharing, targetIdentity(target("chatgpt-browser", { model: "gpt-5.6-sol" })))

  const api = targetIdentity({
    kind: "api",
    endpoint: "modelrouter-managed/responses",
    provider: "router",
    model: "gpt-5.6-sol",
    configRevision: "rev-1",
  })
  assert.deepEqual(api, {
    kind: "api",
    endpoint: "modelrouter-managed/responses",
    provider: "router",
    model: "gpt-5.6-sol",
    configRevision: "rev-1",
    backend: "api-router",
  })

  const withDigest = normalizeTargetIdentity({
    ...tokenSharing,
    identityDigest: "a".repeat(64),
  })
  assert.equal(withDigest.identityDigest, "a".repeat(64))
  expectCode(() => normalizeTargetIdentity({ ...tokenSharing, backend: "codex" }), "profile_invalid")
  expectCode(() => normalizeTargetIdentity({ ...tokenSharing, accountID: ACCOUNT }), "profile_invalid")
  expectCode(() => normalizeTargetIdentity({ ...tokenSharing, identityDigest: "not-a-digest" }), "profile_invalid")
})

test("credential identity is method-specific and excludes the raw token", () => {
  const tokenSharing = credentialIdentity(credential("chatgpt-token-sharing"))
  assert.equal(tokenSharing.methodID, "chatgpt-token-sharing")
  assert.equal(tokenSharing.clientID, CLIENT)
  assert.deepEqual(tokenSharing.scopes, [SCOPE])
  assert.match(tokenSharing.generation, /^[0-9a-f]{64}$/)
  assert.equal(JSON.stringify(tokenSharing).includes(ACCESS), false)
  assert.equal(JSON.stringify(tokenSharing).includes(REFRESH), false)

  const codex = credentialIdentity(credential("chatgpt-browser"))
  assert.equal(codex.methodID, "chatgpt-browser")
  assert.equal(codex.accountID, ACCOUNT)
  assert.match(codex.generation, /^[0-9a-f]{64}$/)
  assert.equal(JSON.stringify(codex).includes(ACCESS), false)
  assert.equal(JSON.stringify(codex).includes(REFRESH), false)

  // Same connection/client/account with a different actual grant is a
  // different identity: a token refresh must not resurrect old bound history.
  const refreshed = credentialIdentity(credential("chatgpt-token-sharing", { access: "other-access" }))
  assert.notEqual(refreshed.generation, tokenSharing.generation)
  const rotated = credentialIdentity(credential("chatgpt-browser", { refresh: "other-refresh" }))
  assert.notEqual(rotated.generation, codex.generation)
  const swapped = credentialIdentity(
    credential("chatgpt-token-sharing", { access: "other-access", refresh: "other-refresh" }),
  )
  assert.notEqual(swapped.generation, tokenSharing.generation)
})

test("profile building rejects expired, mismatched and secret-bearing credentials", () => {
  expectCode(
    () => buildProfile(target("chatgpt-browser"), credential("chatgpt-browser", { methodID: "chatgpt-headless" }), SESSION),
    "profile_credential_mismatch",
  )
  expectCode(
    () => buildProfile(target("chatgpt-browser"), credential("chatgpt-browser", { expires: Date.now() - 1 }), SESSION),
    "profile_credential_mismatch",
  )
  expectCode(
    () =>
      buildProfile(
        target("chatgpt-token-sharing"),
        credential("chatgpt-token-sharing", { metadata: { clientID: CLIENT, scopes: [SCOPE], accessToken: ACCESS } }),
        SESSION,
      ),
    "profile_invalid",
  )
  expectCode(
    () =>
      buildProfile(
        target("chatgpt-token-sharing"),
        credential("chatgpt-token-sharing", { metadata: { clientID: CLIENT, scopes: ["different.scope"] } }),
        SESSION,
      ),
    "profile_credential_mismatch",
  )
  expectCode(
    () =>
      buildProfile(
        target("chatgpt-token-sharing"),
        credential("chatgpt-token-sharing", { metadata: { clientID: "different-client", scopes: [SCOPE] } }),
        SESSION,
      ),
    "profile_credential_mismatch",
  )
  expectCode(
    () =>
      buildProfile(
        target("chatgpt-browser"),
        credential("chatgpt-browser", { metadata: { accountID: "different-account" } }),
        SESSION,
      ),
    "profile_credential_mismatch",
  )
  expectCode(
    () => buildProfile(target("chatgpt-browser"), credential("chatgpt-browser"), { ...SESSION, affinity: "" }),
    "profile_invalid",
  )
})

test("mapRequest preserves phase, reasoning summary and legal null values byte-for-byte", () => {
  for (const method of METHODS) {
    const body = realWireBody(method)
    const serializedBefore = JSON.stringify(body)
    const profile = profileFor(method)
    const request = mapRequest(profile, body)

    assert.deepEqual(request.body.input, body.input)
    assert.equal(JSON.stringify(request.body.input), JSON.stringify(body.input))
    assert.equal(JSON.stringify(body), serializedBefore)

    const assistantOne = request.body.input[2]
    const assistantTwo = request.body.input[6]
    const reasoningOne = request.body.input[1]
    const reasoningTwo = request.body.input[5]

    assert.equal(Object.hasOwn(assistantOne, "phase"), true)
    assert.equal(assistantOne.phase, "commentary")
    assert.equal(Object.hasOwn(assistantTwo, "phase"), true)
    assert.equal(assistantTwo.phase, null)
    assert.equal(Object.hasOwn(reasoningOne, "encrypted_content"), true)
    assert.equal(reasoningOne.encrypted_content, "enc-1")
    assert.equal(Object.hasOwn(reasoningTwo, "encrypted_content"), true)
    assert.equal(reasoningTwo.encrypted_content, null)
    assert.deepEqual(reasoningOne.summary, [{ type: "summary_text", text: "reasoning-before-tool" }])
    assert.deepEqual(reasoningTwo.summary, [{ type: "summary_text", text: "reasoning-after-tool" }])

    // Nothing was rebuilt into an empty object or stripped.
    assert.equal(request.body.include[0], "reasoning.encrypted_content")
    assert.equal(request.body.reasoning.effort, "medium")
    assert.equal(request.body.reasoning.summary, "auto")
    assert.equal(request.body.text.verbosity, "low")
    assert.equal(request.body.tools[0].parameters.additionalProperties, false)
  }
})

test("a tool input/result __proto__ business key survives the profile wire projection", () => {
  for (const method of METHODS) {
    const profile = profileFor(method)
    const business = JSON.parse('{"__proto__":{"business":"must survive"},"text":"tool-input"}')
    const result = JSON.parse('{"__proto__":{"business":"tool result survives"},"nested":[1,{"__proto__":{"deep":true}}]}')
    const body = realWireBody(method)
    const call = body.input.find((item) => item.type === "function_call")
    const output = body.input.find((item) => item.type === "function_call_output")
    call.arguments = JSON.stringify(business)
    output.output = JSON.stringify(result)
    const serializedBefore = JSON.stringify(body)

    const request = mapRequest(profile, body)
    assert.deepEqual(request.body.input, body.input)
    assert.equal(JSON.stringify(body), serializedBefore)
    const wire = JSON.parse(JSON.stringify(request.body))
    const wireCall = wire.input.find((item) => item.type === "function_call")
    const wireOutput = wire.input.find((item) => item.type === "function_call_output")
    // `arguments`/`output` are JSON text on the wire; parse them like the
    // provider does and require the own business key to survive intact.
    const wireArgs = JSON.parse(wireCall.arguments)
    const wireResult = JSON.parse(wireOutput.output)
    assert.equal(Object.hasOwn(wireArgs, "__proto__"), true, `the wire dropped the ${method} tool input key`)
    assert.equal(Object.hasOwn(wireResult, "__proto__"), true, `the wire dropped the ${method} tool result key`)
    assert.equal(Object.hasOwn(wireResult.nested[1], "__proto__"), true)
    assert.deepEqual(wireArgs, business)
    assert.deepEqual(wireResult, result)
    assert.equal(Object.getPrototypeOf(wireArgs), Object.prototype)
    assert.equal(Object.getPrototypeOf(wireResult), Object.prototype)
    assert.equal(Object.getPrototypeOf({}), Object.prototype)
    assert.equal(Object.prototype.business, undefined)
  }
})

test("unknown phase and unsupported input forms are rejected instead of dropped", () => {
  const unknownPhase = realWireBody("chatgpt-browser")
  unknownPhase.input[2].phase = "thinking"
  expectCode(() => mapRequest(profileFor("chatgpt-browser"), unknownPhase), "profile_invalid")

  const userPhase = realWireBody("chatgpt-browser")
  userPhase.input[0].phase = null
  expectCode(() => mapRequest(profileFor("chatgpt-browser"), userPhase), "profile_invalid")

  const reasoningUnknown = realWireBody("chatgpt-browser")
  reasoningUnknown.input[1].opaque = "state"
  expectCode(() => mapRequest(profileFor("chatgpt-browser"), reasoningUnknown), "profile_invalid")

  const encryptedWrongType = realWireBody("chatgpt-browser")
  encryptedWrongType.input[5].encrypted_content = 5
  expectCode(() => mapRequest(profileFor("chatgpt-browser"), encryptedWrongType), "profile_invalid")

  const reasoningNoSummary = realWireBody("chatgpt-browser")
  delete reasoningNoSummary.input[1].summary
  expectCode(() => mapRequest(profileFor("chatgpt-browser"), reasoningNoSummary), "profile_invalid")
})

test("background, WebSocket and unknown request forms are explicitly rejected", () => {
  for (const [field, value] of [
    ["background", true],
    ["websocket", true],
    ["transport", "websocket"],
    ["stream_options", { include_obfuscation: false }],
    ["store_options", {}],
  ]) {
    expectCode(
      () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { [field]: value })),
      "profile_transport_unsupported",
    )
  }
  for (const [field, value] of [
    ["previous_response_id", "resp_1"],
    ["conversation", "conv_1"],
    ["prompt_cache_key", "cache_1"],
    ["metadata", { user: "x" }],
    ["safety_identifier", "user_1"],
    ["context_management", [{ type: "compaction" }]],
    ["top_logprobs", 2],
  ]) {
    expectCode(
      () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { [field]: value })),
      "profile_unsupported_field",
    )
  }
  expectCode(
    () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { stream: false })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { store: true })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { include: ["unknown.includable"] })),
    "profile_invalid",
  )
})

test("untrusted body claims such as managedBinding or trusted provenance are rejected", () => {
  for (const field of ["managedBinding", "provenance", "trusted", "providerOptions"]) {
    expectCode(
      () =>
        mapRequest(
          profileFor("chatgpt-browser"),
          realWireBody("chatgpt-browser", { [field]: { trusted: true, handle: "synthetic" } }),
        ),
      "profile_unsupported_field",
    )
  }
})

test("a profile cannot send its token to a different backend or model", () => {
  const profile = profileFor("chatgpt-token-sharing")
  const wrongEndpoint = { ...profile, endpoint: "https://chatgpt.com/backend-api/codex/responses" }
  expectCode(() => mapRequest(wrongEndpoint, realWireBody("chatgpt-token-sharing")), "profile_endpoint_mismatch")

  const evilEndpoint = { ...profile, endpoint: "https://api.openai.com.evil.example/v1/responses" }
  expectCode(() => mapRequest(evilEndpoint, realWireBody("chatgpt-token-sharing")), "profile_endpoint_mismatch")

  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-token-sharing", { model: "gpt-5.6-luna" })),
    "profile_invalid",
  )

  const expired = { ...profile, expires: Date.now() - 1 }
  expectCode(() => mapRequest(expired, realWireBody("chatgpt-token-sharing")), "profile_credential_mismatch")
})

test("Codex model gates and token-sharing allow-lists come from the fixed source policy", () => {
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-token-sharing", "gpt-5.6-sol"))
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-token-sharing", "gpt-6.1-terra-fast"))
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-token-sharing", "gpt-5.6-luna-fast"))
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-token-sharing", "gpt-6.2-sol"))
  expectCode(() => assertModelAllowed("chatgpt-token-sharing", "gpt-5.5"), "profile_model_not_allowed")
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-browser", "gpt-5.6-luna"))
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-browser", "gpt-6.1-sol"))
  assert.doesNotThrow(() => assertModelAllowed("chatgpt-browser", "gpt-6.2-sol"))
  expectCode(() => assertModelAllowed("chatgpt-browser", "gpt-5.6"), "profile_model_not_allowed")
  expectCode(() => assertModelAllowed("chatgpt-browser", "gpt-5.5"), "profile_model_not_allowed")
  expectCode(() => assertModelAllowed("chatgpt-headless", "not-a-gpt"), "profile_model_not_allowed")
})

test("all legal phase values roundtrip and empty tool/input forms are rejected", () => {
  for (const phase of ["commentary", "final_answer", null]) {
    const body = realWireBody("chatgpt-browser")
    body.input[2].phase = phase
    const mapped = mapRequest(profileFor("chatgpt-browser"), body)
    assert.equal(Object.hasOwn(mapped.body.input[2], "phase"), true)
    assert.equal(mapped.body.input[2].phase, phase)
  }

  expectCode(
    () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { tools: [] })),
    "profile_invalid",
  )
  const noToolChoice = realWireBody("chatgpt-browser", { tools: [] })
  delete noToolChoice.tool_choice
  assert.deepEqual(mapRequest(profileFor("chatgpt-browser"), noToolChoice).body.tools, [])

  expectCode(
    () => mapRequest(profileFor("chatgpt-browser"), realWireBody("chatgpt-browser", { input: [] })),
    "profile_invalid",
  )
})

test("credential, connection and request shape failures are explicit", () => {
  const profile = profileFor("chatgpt-browser")

  expectCode(
    () =>
      buildProfile(
        target("chatgpt-browser", { connection: connection({ method: "key" }) }),
        credential("chatgpt-browser"),
        SESSION,
      ),
    "profile_invalid",
  )
  expectCode(
    () =>
      buildProfile(
        target("chatgpt-browser", { metadata: { accountID: ACCOUNT, extra: "x" } }),
        credential("chatgpt-browser"),
        SESSION,
      ),
    "profile_invalid",
  )
  expectCode(() => filterProfile(target("chatgpt-browser"), { type: "key", methodID: "chatgpt-browser" }), "profile_invalid")
  expectCode(
    () => filterProfile(target("chatgpt-browser"), { type: "oauth", methodID: "chatgpt-unknown" }),
    "profile_unknown_method",
  )

  expectCode(() => mapRequest(profile, realWireBody("chatgpt-browser", { system: "x" })), "profile_invalid")
  const withSystem = realWireBody("chatgpt-browser")
  delete withSystem.instructions
  withSystem.system = ["a", { type: "text", text: "b" }]
  assert.equal(mapRequest(profile, withSystem).body.instructions, "a\nb")

  const badArguments = realWireBody("chatgpt-browser")
  badArguments.input[3].arguments = "not json"
  expectCode(() => mapRequest(profile, badArguments), "profile_invalid")

  const orphanOutput = realWireBody("chatgpt-browser")
  orphanOutput.input[3].call_id = "other"
  expectCode(() => mapRequest(profile, orphanOutput), "profile_invalid")

  const duplicateOutput = realWireBody("chatgpt-browser")
  duplicateOutput.input.push(structuredClone(duplicateOutput.input[4]))
  expectCode(() => mapRequest(profile, duplicateOutput), "profile_invalid")

  const namedChoice = realWireBody("chatgpt-browser", { tool_choice: { type: "function", name: "mrhsdk_echo" } })
  assert.deepEqual(mapRequest(profile, namedChoice).body.tool_choice, { type: "function", name: "mrhsdk_echo" })

  const incomplete = realWireBody("chatgpt-browser")
  incomplete.input[2].status = "incomplete"
  expectCode(() => mapRequest(profile, incomplete), "profile_invalid")

  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { reasoning: { effort: "pro" } })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { text: { verbosity: "max" } })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { truncation: "never" })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { max_output_tokens: 0 })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { service_tier: "" })),
    "profile_invalid",
  )

  const emptyOutput = realWireBody("chatgpt-browser")
  emptyOutput.input[4].output = []
  expectCode(() => mapRequest(profile, emptyOutput), "profile_invalid")
})

test("remaining target, message and input branches are explicit", () => {
  const profile = profileFor("chatgpt-browser")
  expectCode(() => targetIdentity({ kind: "weird" }), "profile_invalid")
  expectCode(() => normalizeTargetIdentity({ kind: "weird" }), "profile_invalid")
  expectCode(() => normalizeTargetIdentity({ kind: "subscription" }, { requireIdentityDigest: "yes" }), "profile_invalid")

  const unknownInput = realWireBody("chatgpt-browser")
  unknownInput.input.push({ type: "unknown" })
  expectCode(() => mapRequest(profile, unknownInput), "profile_invalid")

  const systemMessage = realWireBody("chatgpt-browser")
  systemMessage.input.unshift({ type: "message", role: "system", content: "system text" })
  systemMessage.input.unshift({ type: "message", role: "developer", content: "developer text" })
  const mappedSystem = mapRequest(profile, systemMessage)
  assert.equal(mappedSystem.body.input[0].role, "developer")
  assert.equal(mappedSystem.body.input[1].role, "system")

  const unknownRole = realWireBody("chatgpt-browser")
  unknownRole.input[0].role = "tool"
  expectCode(() => mapRequest(profile, unknownRole), "profile_invalid")

  for (const item of [
    { type: "compaction", provider: "openai", encrypted: "cmp" },
    { type: "configuration_update", reasoning: { effort: "high" } },
    { type: "custom_tool_call", call_id: "c", name: "t", input: "x" },
    { type: "custom_tool_call_output", call_id: "c", output: "x" },
  ]) {
    const body = realWireBody("chatgpt-browser")
    body.input.push(item)
    expectCode(() => mapRequest(profile, body), "profile_invalid")
  }

  const arrayOutput = realWireBody("chatgpt-browser")
  arrayOutput.input[4].output = [{ type: "input_text", text: "ok" }]
  assert.deepEqual(mapRequest(profile, arrayOutput).body.input[4].output, [{ type: "input_text", text: "ok" }])

  assert.equal(
    mapRequest(profile, realWireBody("chatgpt-browser", { reasoning: { mode: "standard" } })).body.reasoning.mode,
    "standard",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { reasoning: { mode: "pro" } })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { max_tool_calls: -1 })),
    "profile_invalid",
  )
  expectCode(
    () => mapRequest(profile, realWireBody("chatgpt-browser", { parallel_tool_calls: "yes" })),
    "profile_invalid",
  )

  const nanParameters = realWireBody("chatgpt-browser")
  nanParameters.tools[0].parameters = { type: "object", properties: { x: { default: Number.NaN } } }
  expectCode(() => mapRequest(profile, nanParameters), "profile_invalid")

  const undefinedParameters = realWireBody("chatgpt-browser")
  undefinedParameters.tools[0].parameters = { type: "object", properties: { x: { default: undefined } } }
  expectCode(() => mapRequest(profile, undefinedParameters), "profile_invalid")
})

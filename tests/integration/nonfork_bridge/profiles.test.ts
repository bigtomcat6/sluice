import { afterEach, expect, test } from "bun:test"
import { Message, ToolCallPart, ToolResultPart } from "@opencode/ai/effect"
import type { ConnectionInfo } from "@opencode/client"

// Source anchors for the assertions below (fixed OpenCode 2.2.5 tree):
// - packages/core/src/plugin/provider/chatgpt.ts: fallbackModels, token-sharing
//   methodID, api.openai.com/v1 baseURL + http transport + summary compaction,
//   supportsEffortUpdates false, pro disabled, session-id/thread-id/
//   x-client-request-id headers.
// - packages/core/src/plugin/provider/openai.ts: codexBaseURL, browser/headless
//   methodIDs, gpt-5.6 exclusion and major/minor gate, originator/
//   x-codex-beta-features/chatgpt-account-id headers, session-id, maxTokens
//   deletion for context/compaction.
// - packages/ai/src/protocols/openai-responses.ts: DEFAULT_BASE_URL/PATH,
//   stream:true body, effort-update/pro exclusions, store:false defaults.
// - packages/ai/src/protocols/open-responses.ts: PATH, coreFields, InputItem,
//   lowerConversation instructions, lowerMessages text/tool lowering.
// - packages/schema/src/{credential,connection}.ts and
//   packages/plugin/src/effect/integration.ts: public Credential.Value,
//   ConnectionInfo, connection.active/resolve shapes.
// - packages/ai/src/schema/messages.ts and
//   packages/core/src/session/runner/to-llm-message.ts: real canonical Message
//   parts, local metadata, and providerMetadata state.
// - packages/core/src/session/affinity.ts: session affinity root.
import { METHODS, type Method, type SubscriptionTarget } from "./contract"
import {
  SYNTHETIC_ACCESS,
  SYNTHETIC_ACCOUNT_ID,
  SYNTHETIC_CLIENT_ID,
  SYNTHETIC_CONNECTION_ID,
  SYNTHETIC_REFRESH,
  SYNTHETIC_SESSION,
  syntheticBody,
  syntheticOAuth,
  syntheticTarget,
} from "./profile-fixtures"
import { buildProfile, assertModelAllowed, mapRequest, type SubscriptionProfile } from "./profiles"
import { validatePortableHistory } from "./portable"

const realFetch = globalThis.fetch
afterEach(() => {
  globalThis.fetch = realFetch
})

function profileFor(methodID: Method): SubscriptionProfile {
  return buildProfile(syntheticTarget({ methodID }), syntheticOAuth({ methodID }), SYNTHETIC_SESSION)
}

function expectProfileError(run: () => unknown, pattern: RegExp): void {
  expect(run).toThrow(pattern)
}

function mappedBody(request: ReturnType<typeof mapRequest>): Record<string, unknown> {
  return request.body as Record<string, unknown>
}

test("token-sharing profile maps the canonical API endpoint, session headers, and body policy", () => {
  const profile = profileFor("chatgpt-token-sharing")
  expect(profile.endpoint).toBe("https://api.openai.com/v1/responses")
  expect(profile.model).toBe("gpt-5.6-sol")
  expect(profile.connectionID).toBe(SYNTHETIC_CONNECTION_ID)
  expect(profile).not.toHaveProperty("refresh")
  expect(profile).not.toHaveProperty("metadata")
  expect(JSON.stringify(profile)).not.toContain(SYNTHETIC_REFRESH)

  const request = mapRequest(profile, syntheticBody(profile.model))
  expect(request.url).toBe("https://api.openai.com/v1/responses")
  expect(request.method).toBe("POST")
  expect(request.headers.authorization).toBe(`Bearer ${SYNTHETIC_ACCESS}`)
  expect(request.headers["session-id"]).toBe(SYNTHETIC_SESSION.affinity)
  expect(request.headers["session-id"]).not.toBe(SYNTHETIC_SESSION.humanRoot)
  expect(request.headers["thread-id"]).toBe(SYNTHETIC_SESSION.sessionID)
  expect(request.headers["x-client-request-id"]).toBe(SYNTHETIC_SESSION.sessionID)
  expect(request.headers.originator).toBeUndefined()
  expect(request.headers["x-codex-beta-features"]).toBeUndefined()
  expect(request.headers["chatgpt-account-id"]).toBeUndefined()

  const body = mappedBody(request)
  expect(body.model).toBe(profile.model)
  expect(body.stream).toBe(true)
  expect(body.store).toBe(false)
  expect(body.max_output_tokens).toBe(1024)
  expect(body.instructions).toBe("synthetic instructions")
  expect(body.include).toBeUndefined()
  expect(body.input).toEqual([
    { type: "message", role: "user", content: [{ type: "input_text", text: "synthetic prompt" }] },
    { type: "function_call", call_id: "call_synthetic_1", name: "lookup", arguments: '{"query":"synthetic"}' },
    { type: "function_call_output", call_id: "call_synthetic_1", output: "synthetic result" },
    {
      type: "message",
      role: "assistant",
      status: "completed",
      content: [{ type: "output_text", text: "synthetic answer" }],
    },
  ])
})

test("browser and headless use the Codex endpoint, Codex headers, and remove max_output_tokens", () => {
  for (const methodID of ["chatgpt-browser", "chatgpt-headless"] as const) {
    const profile = profileFor(methodID)
    expect(profile.methodID).toBe(methodID)
    expect(profile.endpoint).toBe("https://chatgpt.com/backend-api/codex/responses")

    const request = mapRequest(profile, syntheticBody(profile.model))
    expect(request.url).toBe("https://chatgpt.com/backend-api/codex/responses")
    expect(request.headers.originator).toBe("opencode")
    expect(request.headers["x-codex-beta-features"]).toBe("remote_compaction_v2")
    expect(request.headers["chatgpt-account-id"]).toBe(SYNTHETIC_ACCOUNT_ID)
    expect(request.headers["session-id"]).toBe(SYNTHETIC_SESSION.affinity)
    expect(request.headers["session-id"]).not.toBe(SYNTHETIC_SESSION.humanRoot)
    expect(request.headers["thread-id"]).toBeUndefined()
    expect(request.headers["x-client-request-id"]).toBeUndefined()
    expect(mappedBody(request).max_output_tokens).toBeUndefined()
    expect(mappedBody(request).instructions).toBe("synthetic instructions")
    expect(mappedBody(request).stream).toBe(true)
    expect(mappedBody(request).store).toBe(false)
  }
})

test("Codex omits chatgpt-account-id when the frozen account identity is absent", () => {
  const target = syntheticTarget({ methodID: "chatgpt-browser", metadata: {} })
  const credential = syntheticOAuth({ methodID: "chatgpt-browser", metadata: {} })
  const profile = buildProfile(target, credential, SYNTHETIC_SESSION)
  const request = mapRequest(profile, syntheticBody(profile.model))
  expect(request.headers["chatgpt-account-id"]).toBeUndefined()
})

test("browser and headless methods are not interchangeable with each other or token sharing", () => {
  for (const targetMethod of METHODS) {
    for (const credentialMethod of METHODS) {
      if (targetMethod === credentialMethod) continue
      expectProfileError(
        () => buildProfile(syntheticTarget({ methodID: targetMethod }), syntheticOAuth({ methodID: credentialMethod }), SYNTHETIC_SESSION),
        /credential\.methodID does not match/,
      )
    }
  }
})

test("credential and connection validation rejects missing, wrong, and expired projections", () => {
  const target = syntheticTarget()
  expectProfileError(
    () => buildProfile(target, syntheticOAuth({ expires: Date.now() - 1 }), SYNTHETIC_SESSION),
    /expired/,
  )
  expectProfileError(() => buildProfile(target, syntheticOAuth({ access: "" }), SYNTHETIC_SESSION), /credential\.access/)
  expectProfileError(
    () => buildProfile(target, { type: "key", key: "synthetic-key", metadata: {} }, SYNTHETIC_SESSION),
    /OAuth/,
  )
  expectProfileError(() => buildProfile(target, undefined, SYNTHETIC_SESSION), /credential must be an object/)
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ connection: { type: "env", name: "SYNTHETIC_OPENAI_KEY" } }),
        syntheticOAuth(),
        SYNTHETIC_SESSION,
      ),
    /credential connection/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({
          connection: { type: "credential", id: "", label: "Synthetic", method: "oauth" },
        }),
        syntheticOAuth(),
        SYNTHETIC_SESSION,
      ),
    /connection\.id/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({
          connection: { type: "credential", id: "cred_x", label: "Synthetic", method: "key" },
        }),
        syntheticOAuth(),
        SYNTHETIC_SESSION,
      ),
    /method must be oauth/,
  )
})

test("target method, integration, kind, and method ID are validated without inventing ConnectionInfo.methodID", () => {
  expectProfileError(
    () => buildProfile({ ...syntheticTarget(), kind: "api" } as unknown as SubscriptionTarget, syntheticOAuth(), SYNTHETIC_SESSION),
    /target\.kind/,
  )
  expectProfileError(
    () => buildProfile({ ...syntheticTarget(), integrationID: "other" } as unknown as SubscriptionTarget, syntheticOAuth(), SYNTHETIC_SESSION),
    /integrationID/,
  )
  expectProfileError(
    () => buildProfile({ ...syntheticTarget(), methodID: "chatgpt-other" } as unknown as SubscriptionTarget, syntheticOAuth(), SYNTHETIC_SESSION),
    /methodID/,
  )
})

test("token-sharing metadata requires the frozen clientID and matching scopes", () => {
  expectProfileError(
    () => buildProfile(syntheticTarget({ metadata: {} }), syntheticOAuth(), SYNTHETIC_SESSION),
    /target\.metadata\.clientID/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ metadata: { clientID: SYNTHETIC_CLIENT_ID } }),
        syntheticOAuth({ metadata: { scopes: [] } }),
        SYNTHETIC_SESSION,
      ),
    /credential\.metadata\.clientID/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ metadata: { clientID: SYNTHETIC_CLIENT_ID } }),
        syntheticOAuth({ metadata: { clientID: "synthetic-other-client" } }),
        SYNTHETIC_SESSION,
      ),
    /does not match/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ metadata: { clientID: SYNTHETIC_CLIENT_ID, scopes: ["scope-a"] } }),
        syntheticOAuth({ metadata: { clientID: SYNTHETIC_CLIENT_ID, scopes: ["scope-b"] } }),
        SYNTHETIC_SESSION,
      ),
    /scopes/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ metadata: { clientID: SYNTHETIC_CLIENT_ID, scopes: ["scope-a"] } }),
        syntheticOAuth({ metadata: { clientID: SYNTHETIC_CLIENT_ID } }),
        SYNTHETIC_SESSION,
      ),
    /scopes/,
  )
})

test("Codex metadata requires exact optional account identity", () => {
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-browser", metadata: { accountID: "account-a" } }),
        syntheticOAuth({ methodID: "chatgpt-browser", metadata: { accountID: "account-b" } }),
        SYNTHETIC_SESSION,
      ),
    /accountID/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-browser", metadata: { accountID: "account-a" } }),
        syntheticOAuth({ methodID: "chatgpt-browser", metadata: {} }),
        SYNTHETIC_SESSION,
      ),
    /accountID/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-headless", metadata: {} }),
        syntheticOAuth({ methodID: "chatgpt-headless", metadata: { accountID: "account-a" } }),
        SYNTHETIC_SESSION,
      ),
    /accountID/,
  )
})

test("metadata cannot inject a URL, headers, authorization, access, or refresh", () => {
  for (const key of ["url", "endpoint", "authorization", "access", "refresh", "headers"]) {
    expectProfileError(
      () =>
        buildProfile(
          syntheticTarget({ metadata: { clientID: SYNTHETIC_CLIENT_ID, [key]: "https://synthetic.invalid" } }),
          syntheticOAuth(),
          SYNTHETIC_SESSION,
        ),
      /unsupported field/,
    )
  }
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget(),
        syntheticOAuth({ metadata: { clientID: SYNTHETIC_CLIENT_ID, authorization: "Bearer synthetic" } }),
        SYNTHETIC_SESSION,
      ),
    /unsupported field/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-browser", metadata: { url: "https://synthetic.invalid" } }),
        syntheticOAuth({ methodID: "chatgpt-browser" }),
        SYNTHETIC_SESSION,
      ),
    /unsupported field/,
  )
})

test("models are gated by the method-specific source policy", () => {
  expectProfileError(
    () => assertModelAllowed("chatgpt-other" as Method, "gpt-6-astra"),
    /methodID/,
  )
  expectProfileError(
    () => buildProfile(syntheticTarget({ methodID: "chatgpt-token-sharing", model: "gpt-4" }), syntheticOAuth(), SYNTHETIC_SESSION),
    /fallback model set/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-browser", model: "gpt-5.5" }),
        syntheticOAuth({ methodID: "chatgpt-browser" }),
        SYNTHETIC_SESSION,
      ),
    /major\/minor/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-headless", model: "gpt-5.6" }),
        syntheticOAuth({ methodID: "chatgpt-headless" }),
        SYNTHETIC_SESSION,
      ),
    /not available on Codex/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget({ methodID: "chatgpt-browser", model: "gpt-image-2" }),
        syntheticOAuth({ methodID: "chatgpt-browser" }),
        SYNTHETIC_SESSION,
      ),
    /major\/minor/,
  )

  for (const model of ["gpt-5.6-luna", "gpt-5.6-terra", "gpt-6-astra", "gpt-6.1-sol"]) {
    const profile = buildProfile(
      syntheticTarget({ methodID: "chatgpt-browser", model }),
      syntheticOAuth({ methodID: "chatgpt-browser" }),
      SYNTHETIC_SESSION,
    )
    expect(profile.model).toBe(model)
  }
})

test("mapRequest rejects a body model mismatch, pro reasoning, and image/custom tool shapes", () => {
  const profile = profileFor("chatgpt-browser")
  expectProfileError(
    () => mapRequest(profile, syntheticBody("gpt-5.5")),
    /does not satisfy the Codex|body\.model/,
  )
  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { reasoning: { mode: "pro" } })),
    /pro is not allowed/,
  )
  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { reasoning: { effort: "pro" } })),
    /pro is not allowed/,
  )
  const standardReasoning = mapRequest(
    profile,
    syntheticBody(profile.model, { reasoning: { effort: "low", summary: "auto", mode: "standard", context: "current_turn" } }),
  )
  expect(mappedBody(standardReasoning).reasoning).toEqual({
    effort: "low",
    summary: "auto",
    mode: "standard",
    context: "current_turn",
  })
  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { reasoning: { mode: "custom" } })),
    /mode/,
  )
  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { reasoning: { context: "global" } })),
    /context/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        syntheticBody(profile.model, {
          input: [{ type: "message", role: "user", content: [{ type: "input_image", image_url: "synthetic" }] }],
        }),
      ),
    /input_text/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        syntheticBody(profile.model, {
          tools: [{ type: "image_generation" }],
        }),
      ),
    /type must be function/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        syntheticBody(profile.model, {
          tools: [{ type: "custom", name: "freeform", description: "x", format: { type: "text" } }],
        }),
      ),
    /type must be function/,
  )
})

test("system text and instructions are preserved exactly, including for Codex", () => {
  const instructions = "first line\nsecond line\nsynthetic ✓"
  for (const methodID of METHODS) {
    const profile = profileFor(methodID)
    const request = mapRequest(profile, syntheticBody(profile.model, { instructions }))
    expect(mappedBody(request).instructions).toBe(instructions)
    expect(mappedBody(request)).not.toHaveProperty("system")
  }

  const profile = profileFor("chatgpt-browser")
  const withoutInstructions = syntheticBody(profile.model)
  delete withoutInstructions.instructions
  withoutInstructions.system = ["alpha", { type: "text", text: "beta" }]
  const mapped = mapRequest(profile, withoutInstructions)
  expect(mappedBody(mapped).instructions).toBe("alpha\nbeta")
  expect(mappedBody(mapped)).not.toHaveProperty("system")

  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { system: "both" })),
    /both instructions and system/,
  )
})

test("in-memory source bodies with explicit undefined fields are treated as absent", () => {
  const profile = profileFor("chatgpt-token-sharing")
  const body = syntheticBody(profile.model, { context_management: undefined })
  body.input = [
    { type: "function_call", call_id: "call_undefined", name: "lookup", namespace: undefined, arguments: "{}" },
    { type: "function_call_output", call_id: "call_undefined", output: "synthetic result" },
  ]
  const request = mapRequest(profile, body)
  expect(mappedBody(request)).not.toHaveProperty("context_management")
  expect(mappedBody(request).input).toEqual([
    { type: "function_call", call_id: "call_undefined", name: "lookup", arguments: "{}" },
    { type: "function_call_output", call_id: "call_undefined", output: "synthetic result" },
  ])

  const call = ToolCallPart.make({ id: "call_1", name: "lookup", input: {}, namespace: undefined })
  expect(() => validatePortableHistory([Message.assistant([call])])).toThrow(/no matching tool result/)
})

test("wire body state, cache lineage, phase, encrypted reasoning, and internal include are rejected", () => {
  const profile = profileFor("chatgpt-token-sharing")
  for (const [key, value] of [
    ["previous_response_id", "resp_synthetic"],
    ["conversation", "conv_synthetic"],
    ["prompt_cache_key", "cache_synthetic"],
    ["metadata", { synthetic: "value" }],
    ["safety_identifier", "synthetic"],
    ["context_management", [{ type: "compaction" }]],
  ] as const) {
    expectProfileError(() => mapRequest(profile, syntheticBody(profile.model, { [key]: value })), new RegExp(key))
  }

  expectProfileError(
    () => mapRequest(profile, syntheticBody(profile.model, { include: ["reasoning.encrypted_content"] })),
    /include/,
  )
  const emptyInclude = mapRequest(profile, syntheticBody(profile.model, { include: [] }))
  expect(mappedBody(emptyInclude).include).toBeUndefined()

  expectProfileError(() => mapRequest(profile, syntheticBody(profile.model, { stream: false })), /stream/)
  expectProfileError(() => mapRequest(profile, syntheticBody(profile.model, { store: true })), /store/)
  expectProfileError(() => mapRequest(profile, syntheticBody(profile.model, { unsupported: true })), /unsupported field/)
})

test("wire input items reject reasoning, compaction, effort updates, custom calls, and unknown state", () => {
  const profile = profileFor("chatgpt-token-sharing")
  const withInput = (input: unknown[]) => syntheticBody(profile.model, { input })

  expectProfileError(
    () => mapRequest(profile, withInput([{ type: "reasoning", summary: [] }])),
    /reasoning/,
  )
  expectProfileError(
    () => mapRequest(profile, withInput([{ type: "compaction", encrypted_content: "synthetic" }])),
    /compaction/,
  )
  expectProfileError(
    () => mapRequest(profile, withInput([{ type: "configuration_update", reasoning: { effort: "high" } }])),
    /effort updates/,
  )
  expectProfileError(
    () => mapRequest(profile, withInput([{ type: "custom_tool_call", call_id: "x", name: "x", input: "x" }])),
    /custom tools/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([
          {
            type: "message",
            role: "assistant",
            status: "completed",
            phase: "final_answer",
            content: [{ type: "output_text", text: "x" }],
          },
        ]),
      ),
    /phase/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "message", role: "assistant", status: "in_progress", content: [{ type: "output_text", text: "x" }] }]),
      ),
    /status/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "message", role: "assistant", content: [{ type: "input_text", text: "wrong" }] }]),
      ),
    /output_text/,
  )
  expectProfileError(
    () => mapRequest(profile, withInput([{ type: "unknown_item", value: "x" }])),
    /not portable/,
  )
})

test("wire function call IDs and results must be complete, unique, and associated", () => {
  const profile = profileFor("chatgpt-token-sharing")
  const withInput = (input: unknown[]) => syntheticBody(profile.model, { input })

  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "function_call", call_id: "call_a", name: "fn", arguments: "{}" }]),
      ),
    /no matching output/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "function_call_output", call_id: "call_a", output: "x" }]),
      ),
    /no matching function call/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([
          { type: "function_call", call_id: "call_a", name: "fn", arguments: "{}" },
          { type: "function_call", call_id: "call_a", name: "fn", arguments: "{}" },
        ]),
      ),
    /duplicated/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([
          { type: "function_call", call_id: "call_a", name: "fn", arguments: "{}" },
          { type: "function_call_output", call_id: "call_a", output: "x" },
          { type: "function_call_output", call_id: "call_a", output: "y" },
        ]),
      ),
    /more than one output/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "function_call", call_id: "call_a", name: "fn", namespace: "ns", arguments: "{}" }]),
      ),
    /namespace/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([{ type: "function_call", call_id: "call_a", name: "fn", arguments: "not-json" }]),
      ),
    /valid JSON/,
  )
  expectProfileError(
    () =>
      mapRequest(
        profile,
        withInput([
          { type: "function_call", call_id: "call_a", name: "fn", arguments: "{}" },
          {
            type: "function_call_output",
            call_id: "call_a",
            output: [{ type: "input_image", image_url: "synthetic" }],
          },
        ]),
      ),
    /input_text/,
  )
})

test("portable canonical history accepts full text, function calls/results, ids, and local metadata", () => {
  const messages = [
    Message.make({ id: "msg_user", role: "user", content: "hello", metadata: { agents: ["build"] } }),
    Message.assistant([
      { type: "text", text: "looking up" },
      ToolCallPart.make({ id: "call_1", name: "lookup", input: { query: "synthetic" } }),
    ]),
    Message.tool(ToolResultPart.make({ id: "call_1", name: "lookup", result: { ok: true }, resultType: "json" })),
    Message.assistant([
      {
        type: "text",
        text: "done",
        providerMetadata: { openai: { itemId: "msg_done", status: "completed" } },
      },
    ]),
    Message.system("operator note"),
  ]
  const before = JSON.stringify(messages)
  expect(() => validatePortableHistory(messages)).not.toThrow()
  expect(JSON.stringify(messages)).toBe(before)

  const contentHistory = [
    Message.assistant([ToolCallPart.make({ id: "call_2", name: "read", input: {} })]),
    Message.tool(
      ToolResultPart.make({
        id: "call_2",
        name: "read",
        result: [{ type: "text", text: "file body" }],
        resultType: "content",
      }),
    ),
    Message.assistant([ToolCallPart.make({ id: "call_3", name: "fail", input: {} })]),
    Message.tool(
      ToolResultPart.make({
        id: "call_3",
        name: "fail",
        result: { message: "synthetic failure" },
        resultType: "error",
      }),
    ),
  ]
  expect(() => validatePortableHistory(contentHistory)).not.toThrow()

  const providerMetadataHistory = [
    Message.make({
      id: "msg_tool_call",
      role: "assistant",
      content: [
        ToolCallPart.make({
          id: "call_meta",
          name: "lookup",
          input: { query: "synthetic" },
          providerMetadata: { openai: { itemId: "fc_synthetic", status: "completed" } },
        }),
      ],
      metadata: { local: true },
    }),
    Message.tool(
      ToolResultPart.make({
        id: "call_meta",
        name: "lookup",
        result: { ok: true },
        resultType: "json",
        providerMetadata: { openai: { itemId: "fco_synthetic", status: "completed" } },
      }),
    ),
  ]
  expect(() => validatePortableHistory(providerMetadataHistory)).not.toThrow()
})

test("portable canonical history rejects provider state, phase, cache lineage, native, and unknown content", () => {
  expectProfileError(
    () => validatePortableHistory([Message.make({ role: "assistant", content: [{ type: "reasoning", text: "thought" }] })]),
    /not portable/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.make({
          role: "assistant",
          content: [
            {
              type: "text",
              text: "x",
              providerMetadata: { openai: { reasoningEncryptedContent: "cipher" } },
            },
          ],
        }),
      ]),
    /unsupported field/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.make({
          role: "assistant",
          content: [
            {
              type: "text",
              text: "x",
              providerMetadata: { openai: { itemId: "msg_x", status: "completed", phase: "final_answer" } },
            },
          ],
        }),
      ]),
    /phase/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.make({
          role: "assistant",
          content: [
            {
              type: "text",
              text: "x",
              providerMetadata: { openai: { itemId: "msg_x", status: "in_progress" } },
            },
          ],
        }),
      ]),
    /status/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.make({ role: "user", content: [{ type: "text", text: "x", cache: { type: "ephemeral" } }] }),
      ]),
    /cache/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.make({ role: "assistant", content: [{ type: "text", text: "x" }], native: { openai: {} } }),
      ]),
    /native/,
  )
  expectProfileError(() => validatePortableHistory([Message.effort({ effort: "high" })]), /not portable/)
  expectProfileError(
    () => validatePortableHistory([{ role: "user", content: [{ type: "unknown_part" }] } as unknown]),
    /public @opencode\/ai Message/,
  )
})

test("portable canonical history checks raw objects before the Message constructor drops excess fields", () => {
  const rawText = { id: "msg_raw", role: "assistant", content: [{ type: "text", text: "x" }] }
  expectProfileError(
    () => validatePortableHistory([{ ...rawText, phase: "final_answer" }]),
    /phase|unsupported field/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        { ...rawText, content: [{ type: "text", text: "x", stateRefs: ["state_raw"] }] },
      ]),
    /stateRefs|unsupported field/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        {
          ...rawText,
          content: [
            {
              type: "text",
              text: "x",
              providerMetadata: { openai: { itemId: "msg_x", status: "completed", phase: "final_answer" } },
            },
          ],
        },
      ]),
    /phase|unsupported field/,
  )

  // Arbitrary JSON keys inside tool arguments/results are data, not provider
  // state, and must not be rejected by a keyword scan.
  const rawCall = {
    role: "assistant",
    content: [
      {
        type: "tool-call",
        id: "call_raw",
        name: "lookup",
        input: { phase: "final_answer", stateRefs: ["state_raw"], native: { openai: true } },
      },
    ],
  }
  const rawResult = {
    role: "tool",
    content: [
      {
        type: "tool-result",
        id: "call_raw",
        name: "lookup",
        result: { type: "json", value: { phase: "final_answer", stateRefs: ["state_raw"], native: true } },
      },
    ],
  }
  const before = JSON.stringify([rawCall, rawResult])
  expect(() => validatePortableHistory([rawCall, rawResult])).not.toThrow()
  expect(JSON.stringify([rawCall, rawResult])).toBe(before)
})

test("portable canonical history rejects incomplete or mismatched tool id associations", () => {
  expectProfileError(
    () => validatePortableHistory([Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })])]),
    /no matching tool result/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.tool(ToolResultPart.make({ id: "call_x", name: "fn", result: { ok: true }, resultType: "json" })),
      ]),
    /no matching tool call/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(ToolResultPart.make({ id: "call_y", name: "fn", result: { ok: true }, resultType: "json" })),
      ]),
    /no matching tool call/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(ToolResultPart.make({ id: "call_x", name: "other", result: { ok: true }, resultType: "json" })),
      ]),
    /does not match/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(ToolResultPart.make({ id: "call_x", name: "fn", result: { ok: true }, resultType: "json" })),
        Message.tool(ToolResultPart.make({ id: "call_x", name: "fn", result: { ok: true }, resultType: "json" })),
      ]),
    /more than one tool result/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([
          ToolCallPart.make({ id: "call_x", name: "fn", input: {} }),
          ToolCallPart.make({ id: "call_x", name: "fn", input: {} }),
        ]),
      ]),
    /duplicate tool call id/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {}, providerExecuted: true })]),
      ]),
    /provider-executed/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(
          ToolResultPart.make({
            id: "call_x",
            name: "fn",
            result: { ok: true },
            resultType: "json",
            providerExecuted: true,
          }),
        ),
      ]),
    /provider-executed/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {}, namespace: "ns" })]),
      ]),
    /namespace/,
  )
})

test("portable canonical history rejects non-JSON tool data, file results, and empty messages", () => {
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: { bad: 1n } as unknown })])
      ]),
    /JSON-safe|public @opencode\/ai Message/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(
          ToolResultPart.make({
            id: "call_x",
            name: "fn",
            result: [{ type: "file", uri: "synthetic://file", mime: "text/plain" }],
            resultType: "content",
          }),
        ),
      ]),
    /text content/,
  )
  expectProfileError(
    () =>
      validatePortableHistory([
        Message.assistant([ToolCallPart.make({ id: "call_x", name: "fn", input: {} })]),
        Message.tool(ToolResultPart.make({ id: "call_x", name: "fn", result: undefined, resultType: "json" })),
      ]),
    /undefined/,
  )
  expectProfileError(() => validatePortableHistory([Message.make({ role: "user", content: [] })]), /must not be empty/)
  expectProfileError(() => validatePortableHistory("not an array" as unknown as readonly unknown[]), /must be an array/)
})

test("profile mapping is pure: no network, no refresh/token leakage through metadata", () => {
  const previous = globalThis.fetch
  let called = false
  globalThis.fetch = (() => {
    called = true
    throw new Error("network is forbidden in profile tests")
  }) as typeof fetch

  try {
    const target = syntheticTarget()
    const credential = syntheticOAuth()
    const session = { ...SYNTHETIC_SESSION }
    const before = JSON.stringify({ target, credential, session })
    const profile = buildProfile(target, credential, session)
    expect(JSON.stringify({ target, credential, session })).toBe(before)
    const body = syntheticBody(profile.model)
    const bodyBefore = JSON.stringify(body)
    const request = mapRequest(profile, body)
    expect(JSON.stringify(body)).toBe(bodyBefore)
    expect(called).toBe(false)
    expect(request.headers.authorization).toBe(`Bearer ${SYNTHETIC_ACCESS}`)
    expect(JSON.stringify(request.body)).not.toContain(SYNTHETIC_REFRESH)
    expect(JSON.stringify(request.body)).not.toContain(SYNTHETIC_CLIENT_ID)
    expect(JSON.stringify(request.headers)).not.toContain(SYNTHETIC_REFRESH)
    expect(() => validatePortableHistory([Message.user("synthetic")])).not.toThrow()
  } finally {
    globalThis.fetch = previous
  }
})

test("mapRequest validates profile session/header invariants and rejects injected header values", () => {
  const profile = profileFor("chatgpt-token-sharing")
  expectProfileError(
    () => mapRequest({ ...profile, endpoint: "https://synthetic.invalid/responses" }, syntheticBody(profile.model)),
    /endpoint/,
  )
  expectProfileError(
    () => mapRequest({ ...profile, expires: Date.now() - 1 }, syntheticBody(profile.model)),
    /expired/,
  )
  expectProfileError(
    () =>
      mapRequest(
        {
          ...profile,
          session: {
            sessionID: "ses_x\r\nInjected: synthetic",
            humanRoot: SYNTHETIC_SESSION.humanRoot,
            affinity: SYNTHETIC_SESSION.affinity,
          },
        },
        syntheticBody(profile.model),
      ),
    /whitespace or control/,
  )
  expectProfileError(
    () =>
      buildProfile(
        syntheticTarget(),
        syntheticOAuth({ access: "synthetic-access\r\nInjected: synthetic" }),
        SYNTHETIC_SESSION,
      ),
    /whitespace or control/,
  )
  expectProfileError(
    () =>
      buildProfile(syntheticTarget(), syntheticOAuth(), {
        sessionID: SYNTHETIC_SESSION.sessionID,
        humanRoot: "root with spaces",
        affinity: SYNTHETIC_SESSION.affinity,
      }),
    /whitespace or control/,
  )
})

test("the public contract exposes exactly the three source method IDs", () => {
  expect([...METHODS]).toEqual(["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"])
  const connection: ConnectionInfo = { type: "credential", id: "cred_synthetic", label: "Synthetic", method: "oauth" }
  expect(connection.method).toBe("oauth")
  // ConnectionInfo has no methodID; the method is checked on Credential.Value.
  expect(Object.prototype.hasOwnProperty.call(connection, "methodID")).toBe(false)
})

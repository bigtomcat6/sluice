import assert from "node:assert/strict"
import { test } from "node:test"
import {
  analyzeHistory,
  canonicalJSON,
  digestCanonical,
  historyDigest,
  messageHasNativeState,
  projectHistory,
  validatePortableHistory,
} from "./portable.mjs"

// These histories are the real canonical `context` messages recorded by the
// full Host harness in
// managed-host-preverify-20261114T215634-75676/sdk/evidence/03-session-prompt-tool.json.
// The same 9 inputs are the ones the prototype validator rejected in
// 03b-prototype-fidelity.json: every continuation carries an OpenAI
// providerMetadata `phase` (commentary or explicit null) and reasoning parts
// with `reasoningEncryptedContent` (ciphertext or explicit null). Values are
// synthetic but structurally exact. Keep the shape byte-for-byte: the null vs
// missing-key distinction is the product gap this module must preserve.
const METHODS = ["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"]

function realContinuation(method) {
  const response = `resp_${method}`
  return [
    {
      id: `msg_1da123cc1001_${method}`,
      role: "user",
      content: [{ type: "text", text: `first turn (${method})` }],
      metadata: {},
    },
    {
      id: `msg_1da123dc6001_${method}`,
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reasoning-before-tool",
          providerMetadata: {
            openai: {
              itemId: `rs_${response}_1`,
              reasoningEncryptedContent: "enc-1",
            },
          },
        },
        {
          type: "text",
          text: `answer-${method}-1`,
          providerMetadata: {
            openai: {
              itemId: `msg_${response}_1`,
              phase: "commentary",
            },
          },
        },
        {
          type: "tool-call",
          id: `fc_${response}_1`,
          name: "mrhsdk_echo",
          input: { text: "host-tool" },
          providerExecuted: false,
          providerMetadata: { openai: { itemId: `fc_${response}_1` } },
        },
      ],
    },
    {
      role: "tool",
      content: [
        {
          type: "tool-result",
          id: `fc_${response}_1`,
          name: "mrhsdk_echo",
          result: { type: "text", value: "tool:host-tool" },
          providerExecuted: false,
          providerMetadata: { openai: { itemId: `fc_${response}_1` } },
        },
      ],
    },
    {
      id: `msg_1da123e0e001_${method}`,
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reasoning-after-tool",
          providerMetadata: {
            openai: {
              itemId: `rs_${response}_2`,
              reasoningEncryptedContent: null,
            },
          },
        },
        {
          type: "text",
          text: `answer-${method}-2`,
          providerMetadata: {
            openai: {
              itemId: `msg_${response}_2`,
              phase: null,
            },
          },
        },
      ],
    },
    {
      id: `msg_1da123e2a001_${method}`,
      role: "user",
      content: [{ type: "text", text: `second turn (${method})` }],
      metadata: {},
    },
  ]
}

// A history with no provider-owned replay state: full text plus a complete
// function call/result pair. ItemId-only histories are covered separately;
// analyzeHistory treats those as native state.
function portableHistory() {
  return [
    {
      id: "msg_portable_user",
      role: "user",
      content: [{ type: "text", text: "portable prompt" }],
      metadata: {},
    },
    {
      id: "msg_portable_assistant",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "portable answer",
        },
        {
          type: "tool-call",
          id: "call_portable_1",
          name: "lookup",
          input: { query: "portable" },
          providerExecuted: false,
        },
      ],
    },
    {
      role: "tool",
      content: [
        {
          type: "tool-result",
          id: "call_portable_1",
          name: "lookup",
          result: { type: "json", value: { ok: true, nested: [null, 1, "two"] } },
          providerExecuted: false,
        },
      ],
    },
  ]
}

function expectCode(fn, code) {
  assert.throws(fn, (error) => {
    assert.equal(error.name, "ManagedSwitchError")
    assert.equal(error.code, code, error.message)
    return true
  })
}

test("accepts and exactly preserves the real fullHost continuation the prototype rejected", () => {
  for (const method of METHODS) {
    const history = realContinuation(method)
    const serializedBefore = JSON.stringify(history)
    const analysis = analyzeHistory(history)

    // 03b: the prototype rejected these at providerMetadata phase/reasoning.
    // This module accepts them but classifies them as target-bound.
    assert.equal(analysis.portable, false)
    assert.equal(analysis.bound.any, true)
    assert.equal(analysis.bound.phase, true)
    assert.equal(analysis.bound.reasoning, true)
    assert.equal(analysis.bound.encrypted, true)

    // Roundtrip: same object graph, same serialized values, nothing stripped.
    assert.deepEqual(analysis.messages, history)
    assert.equal(JSON.stringify(analysis.messages), serializedBefore)
    assert.equal(JSON.stringify(history), serializedBefore)

    const assistantOne = history[1].content
    const assistantTwo = history[3].content
    // Legal null and missing keys stay distinct.
    assert.equal(Object.hasOwn(assistantOne[1].providerMetadata.openai, "phase"), true)
    assert.equal(assistantOne[1].providerMetadata.openai.phase, "commentary")
    assert.equal(Object.hasOwn(assistantTwo[1].providerMetadata.openai, "phase"), true)
    assert.equal(assistantTwo[1].providerMetadata.openai.phase, null)
    assert.equal(Object.hasOwn(history[0], "phase"), false)
    assert.equal(Object.hasOwn(history[0].content[0], "phase"), false)
    assert.equal(Object.hasOwn(assistantOne[0].providerMetadata.openai, "reasoningEncryptedContent"), true)
    assert.equal(assistantOne[0].providerMetadata.openai.reasoningEncryptedContent, "enc-1")
    assert.equal(Object.hasOwn(assistantTwo[0].providerMetadata.openai, "reasoningEncryptedContent"), true)
    assert.equal(assistantTwo[0].providerMetadata.openai.reasoningEncryptedContent, null)

    assert.equal(analysis.phases.length, 2)
    assert.deepEqual(
      analysis.phases.map((entry) => entry.value),
      ["commentary", null],
    )
    assert.equal(analysis.reasoning.length, 2)
    assert.deepEqual(
      analysis.reasoning.map((entry) => entry.encrypted),
      ["enc-1", null],
    )
    assert.deepEqual(
      analysis.reasoning.map((entry) => entry.hasEncryptedKey),
      [true, true],
    )
    assert.match(analysis.digest, /^[0-9a-f]{64}$/)
    assert.equal(analysis.digest, historyDigest(history))

    // The backward-compatible validator returns normally and does not mutate.
    validatePortableHistory(history)
    assert.equal(JSON.stringify(history), serializedBefore)
  }
})

test("portable text and complete function-tool history is target-independent", () => {
  const history = portableHistory()
  const serializedBefore = JSON.stringify(history)
  const analysis = analyzeHistory(history)

  assert.equal(analysis.portable, true)
  assert.equal(analysis.bound.any, false)
  assert.equal(analysis.bound.phase, false)
  assert.equal(analysis.bound.reasoning, false)
  assert.equal(analysis.bound.encrypted, false)
  assert.deepEqual(analysis.messageIDs, ["msg_portable_user", "msg_portable_assistant"])
  assert.deepEqual(analysis.messages, history)
  assert.equal(JSON.stringify(history), serializedBefore)
  validatePortableHistory(history)
})

test("unknown phase values fail closed instead of being coerced or dropped", () => {
  const history = realContinuation("chatgpt-browser")
  history[1].content[1].providerMetadata.openai.phase = "thinking"
  expectCode(() => analyzeHistory(history), "history_unknown_phase")
})

test("phase is only valid on assistant text or assistant message metadata", () => {
  const onUser = realContinuation("chatgpt-browser")
  onUser[0].content[0].providerMetadata = { openai: { phase: null } }
  expectCode(() => analyzeHistory(onUser), "history_unknown_phase")

  const onToolCall = realContinuation("chatgpt-browser")
  onToolCall[1].content[2].providerMetadata.openai.phase = "final_answer"
  expectCode(() => analyzeHistory(onToolCall), "history_unknown_phase")
})

test("unknown provider state fields fail closed rather than being swallowed", () => {
  const opaque = realContinuation("chatgpt-headless")
  opaque[1].content[1].providerMetadata.openai.opaqueState = { anything: true }
  expectCode(() => analyzeHistory(opaque), "history_unknown_state")

  const custom = realContinuation("chatgpt-headless")
  custom[1].content[2].providerMetadata.openai.custom = true
  expectCode(() => analyzeHistory(custom), "history_unknown_state")

  const wrongType = realContinuation("chatgpt-headless")
  wrongType[3].content[0].providerMetadata.openai.reasoningEncryptedContent = 7
  expectCode(() => analyzeHistory(wrongType), "history_unknown_state")

  const foreignProvider = realContinuation("chatgpt-headless")
  foreignProvider[1].content[0].providerMetadata.anthropic = { itemId: "x" }
  expectCode(() => analyzeHistory(foreignProvider), "history_unknown_state")
})

test("a reasoning part without provider metadata is rejected, not silently dropped", () => {
  const history = realContinuation("chatgpt-token-sharing")
  delete history[1].content[0].providerMetadata
  expectCode(() => analyzeHistory(history), "history_state_missing")
})

test("provider-owned replay fields outside the supported vocabulary are rejected", () => {
  for (const [mutate, code] of [
    [
      (history) => {
        history[1].native = { replay: true }
      },
      "history_invalid",
    ],
    [
      (history) => {
        history[1].content[0].cache = { ttl: 1 }
      },
      "history_invalid",
    ],
    [
      (history) => {
        history[1].content[1].metadata = { local: true }
      },
      "history_invalid",
    ],
    [
      (history) => {
        history[1].content.push({ type: "compaction", provider: "openai", encrypted: "cmp" })
      },
      "history_invalid",
    ],
    [
      (history) => {
        history[1].content.push({ type: "media", media: {} })
      },
      "history_invalid",
    ],
  ]) {
    const history = realContinuation("chatgpt-token-sharing")
    mutate(history)
    expectCode(() => analyzeHistory(history), code)
  }
})

test("function tool history must stay complete and unambiguous", () => {
  const missingOutput = realContinuation("chatgpt-browser")
  missingOutput.splice(2, 1)
  expectCode(() => analyzeHistory(missingOutput), "history_tool_sequence")

  const duplicateOutput = realContinuation("chatgpt-browser")
  duplicateOutput.push(structuredClone(duplicateOutput[2]))
  expectCode(() => analyzeHistory(duplicateOutput), "history_tool_sequence")

  const nameMismatch = realContinuation("chatgpt-browser")
  nameMismatch[2].content[0].name = "other_tool"
  expectCode(() => analyzeHistory(nameMismatch), "history_tool_sequence")

  const orphan = realContinuation("chatgpt-browser")
  orphan[2].content[0].id = "call_orphan"
  expectCode(() => analyzeHistory(orphan), "history_tool_sequence")
})

test("provider state null is legal and remains distinguishable from a missing key", () => {
  const withNull = realContinuation("chatgpt-token-sharing")
  const withoutPhase = realContinuation("chatgpt-token-sharing")
  delete withoutPhase[3].content[1].providerMetadata.openai.phase

  const withNullAnalysis = analyzeHistory(withNull)
  const withoutPhaseAnalysis = analyzeHistory(withoutPhase)

  assert.equal(withNullAnalysis.bound.phase, true)
  assert.equal(withoutPhaseAnalysis.bound.phase, true) // the first assistant still has commentary
  assert.notEqual(withNullAnalysis.digest, withoutPhaseAnalysis.digest)

  // A history whose only phase is the legal null still distinguishes null
  // from a missing key in the digest.
  const nullOnly = [
    {
      id: "msg_null_phase",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "answer",
          providerMetadata: { openai: { itemId: "msg_null_phase", phase: null } },
        },
      ],
    },
  ]
  const missingOnly = structuredClone(nullOnly)
  delete missingOnly[0].content[0].providerMetadata.openai.phase

  assert.equal(analyzeHistory(nullOnly).bound.phase, true)
  assert.equal(analyzeHistory(missingOnly).bound.phase, false)
  assert.notEqual(historyDigest(nullOnly), historyDigest(missingOnly))
  assert.notEqual(canonicalJSON(nullOnly), canonicalJSON(missingOnly))
})

test("legitimate JSON __proto__ own keys survive clone, projection and canonical digest", () => {
  const input = JSON.parse('{"text":"tool-input","__proto__":{"business":"must survive"}}')
  const result = JSON.parse('{"__proto__":{"business":"tool result survives"},"nested":[1,{"__proto__":{"deep":true}}]}')
  const history = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        { type: "reasoning", text: "reason", providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: "enc" } } },
        {
          type: "tool-call",
          id: "call_1",
          name: "lookup",
          input,
          providerMetadata: { openai: { itemId: "fc_1" } },
        },
      ],
      metadata: JSON.parse('{"__proto__":{"local":"meta survives"}}'),
    },
    {
      role: "tool",
      content: [
        {
          type: "tool-result",
          id: "call_1",
          name: "lookup",
          result: { type: "json", value: result },
        },
      ],
    },
  ]
  const raw = structuredClone(history)
  const projection = projectHistory(history, { trustedAssistantIDs: [], retainNative: true })
  assert.deepEqual(history, raw)

  const native = projectHistory(history, { trustedAssistantIDs: ["msg_asst"], retainNative: true })
  assert.deepEqual(native.messages[1], history[1])
  assert.equal(Object.hasOwn(native.messages[1].content[1].input, "__proto__"), true)
  assert.deepEqual(native.messages[1].content[1].input, input)
  assert.equal(Object.getPrototypeOf(native.messages[1].content[1].input), Object.prototype)

  const call = projection.messages[1].content.find((part) => part.type === "tool-call")
  assert.equal(Object.hasOwn(call.input, "__proto__"), true)
  assert.equal(Object.getPrototypeOf(call.input), Object.prototype)
  assert.deepEqual(call.input, input)
  assert.equal(JSON.stringify(call.input), JSON.stringify(input))

  const output = projection.messages[2].content[0].result.value
  assert.equal(Object.hasOwn(output, "__proto__"), true)
  assert.equal(Object.getPrototypeOf(output), Object.prototype)
  assert.deepEqual(JSON.parse(JSON.stringify(output)), result)
  assert.equal(Object.hasOwn(output.nested[1], "__proto__"), true)

  const metadata = projection.messages[1].metadata
  assert.equal(Object.hasOwn(metadata, "__proto__"), true)
  assert.equal(Object.getPrototypeOf(metadata), Object.prototype)

  // The projection never mutated the shared prototype or the source.
  assert.equal(Object.prototype.business, undefined)
  assert.equal(Object.getPrototypeOf({}), Object.prototype)

  // Canonical hashing must cover the field: changing the business value
  // changes the digest, so an old proof cannot pass.
  assert.equal(digestCanonical({ ...input }), digestCanonical(input))
  const changed = JSON.parse('{"text":"tool-input","__proto__":{"business":"changed"}}')
  assert.notEqual(digestCanonical(input), digestCanonical(changed))
  const changedHistory = structuredClone(history)
  changedHistory[1].content[1].input = changed
  assert.notEqual(historyDigest(history), historyDigest(changedHistory))
  assert.equal(canonicalJSON(input).includes('"__proto__":{"business":"must survive"}'), true)
})

test("projection proof rejects a tampered __proto__ business value", async () => {
  const { assertProjectedHistory } = await import("./provenance.mjs")
  const { credentialIdentityDigest } = await import("./provenance.mjs")
  const { targetIdentity } = await import("./profiles.mjs")
  const target = {
    ...targetIdentity({
      kind: "subscription",
      integrationID: "openai",
      connection: { type: "credential", id: "cred_proto", label: "Synthetic", method: "oauth" },
      methodID: "chatgpt-browser",
      model: "gpt-5.6-luna",
      metadata: { accountID: "account-proto" },
    }),
    identityDigest: credentialIdentityDigest({
      type: "oauth",
      methodID: "chatgpt-browser",
      refresh: "refresh-proto",
      access: "access-proto",
      expires: Date.now() + 60_000,
      metadata: { accountID: "account-proto" },
    }),
  }
  const raw = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        { type: "text", text: "answer" },
        {
          type: "tool-call",
          id: "call_proto",
          name: "lookup",
          input: JSON.parse('{"__proto__":{"business":"must survive"}}'),
        },
      ],
    },
    {
      role: "tool",
      content: [{ type: "tool-result", id: "call_proto", name: "lookup", result: { type: "text", value: "ok" } }],
    },
  ]
  const projectionValue = projectHistory(raw, { trustedAssistantIDs: [], retainNative: true })
  const binding = {
    handle: "handle_123456789012345678901234",
    sessionID: "ses_proto",
    humanRoot: "msg_root",
    affinity: "ses_proto_affinity",
    bridgeEpoch: "D".repeat(43),
    state: "active",
    claim: { bindingID: "binding_proto", selectionRevision: "3" },
    projection: {
      version: 1,
      handle: "handle_123456789012345678901234",
      bindingID: "binding_proto",
      selectionRevision: "3",
      sessionID: "ses_proto",
      humanRoot: "msg_root",
      hostEpoch: "D".repeat(43),
      target,
      rawDigest: projectionValue.rawDigest,
      digest: projectionValue.digest,
      projectedMessageCount: projectionValue.messages.length,
      trustedAssistantIDs: projectionValue.trustedAssistantIDs,
      materializedAssistantIDs: projectionValue.materializedAssistantIDs,
      omittedReasoningParts: projectionValue.omittedReasoningParts,
    },
  }
  assert.equal(assertProjectedHistory(binding, projectionValue.messages, { target }).target.model, "gpt-5.6-luna")

  const tampered = structuredClone(projectionValue.messages)
  tampered[1].content[1].input = JSON.parse('{"__proto__":{"business":"changed"}}')
  assert.throws(
    () => assertProjectedHistory(binding, tampered, { target }),
    (error) => error.code === "history_tampered",
  )
})

test("canonical digests ignore object key order but not null or content changes", () => {
  assert.equal(digestCanonical({ a: 1, b: null }), digestCanonical({ b: null, a: 1 }))
  assert.notEqual(digestCanonical({ phase: null }), digestCanonical({}))
  assert.notEqual(digestCanonical({ phase: null }), digestCanonical({ phase: "commentary" }))

  const history = realContinuation("chatgpt-headless")
  const digest = historyDigest(history)
  const tampered = structuredClone(history)
  tampered[1].content[1].text = "changed answer"
  assert.notEqual(historyDigest(tampered), digest)

  const reordered = {
    providerMetadata: history[1].content[1].providerMetadata,
    text: history[1].content[1].text,
    type: history[1].content[1].type,
  }
  assert.equal(digestCanonical(reordered), digestCanonical(history[1].content[1]))
})

test("explicit undefined state is treated as absent, not as a legal null", () => {
  const history = [
    {
      id: "msg_undefined_phase",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "answer",
          providerMetadata: { openai: { itemId: "msg_undefined_phase", phase: undefined } },
        },
      ],
    },
  ]
  const analysis = analyzeHistory(history)
  assert.equal(analysis.bound.phase, false)
  assert.equal(Object.hasOwn(history[0].content[0].providerMetadata.openai, "phase"), true)
  assert.equal(JSON.parse(JSON.stringify(history))[0].content[0].providerMetadata.openai.phase, undefined)
})

test("duplicate message ids are rejected so provenance cannot be ambiguous", () => {
  const history = realContinuation("chatgpt-browser")
  history[3].id = history[1].id
  expectCode(() => analyzeHistory(history), "history_invalid")
})

test("malformed history shapes and unsupported options fail closed", () => {
  const cases = [
    ["messages not an array", () => analyzeHistory("not-an-array"), "history_invalid"],
    ["unsupported provider key", () => analyzeHistory([], { providerKey: "anthropic" }), "history_invalid"],
    ["unknown option", () => analyzeHistory([], { trusted: true }), "history_invalid"],
    [
      "unknown role",
      () => analyzeHistory([{ id: "m", role: "developer", content: [{ type: "text", text: "x" }] }]),
      "history_invalid",
    ],
    [
      "empty content",
      () => analyzeHistory([{ id: "m", role: "user", content: [] }]),
      "history_invalid",
    ],
    [
      "unknown part type",
      () => analyzeHistory([{ id: "m", role: "user", content: [{ type: "image", url: "x" }] }]),
      "history_invalid",
    ],
    [
      "reasoning in a tool message",
      () =>
        analyzeHistory([
          {
            id: "m",
            role: "tool",
            content: [
              {
                type: "reasoning",
                text: "x",
                providerMetadata: { openai: { itemId: "rs_1" } },
              },
            ],
          },
        ]),
      "history_invalid",
    ],
    [
      "empty tool content result",
      () =>
        analyzeHistory([
          {
            id: "a",
            role: "assistant",
            content: [{ type: "tool-call", id: "c1", name: "t", input: {} }],
          },
          {
            role: "tool",
            content: [{ type: "tool-result", id: "c1", name: "t", result: { type: "content", value: [] } }],
          },
        ]),
      "history_invalid",
    ],
    [
      "unknown tool result type",
      () =>
        analyzeHistory([
          {
            id: "a",
            role: "assistant",
            content: [{ type: "tool-call", id: "c1", name: "t", input: {} }],
          },
          {
            role: "tool",
            content: [{ type: "tool-result", id: "c1", name: "t", result: { type: "binary", value: "x" } }],
          },
        ]),
      "history_invalid",
    ],
  ]
  for (const [name, run, code] of cases) {
    assert.throws(run, (error) => {
      assert.equal(error.code, code, name)
      return true
    }, name)
  }
})

test("message-level phase and the remaining tool/provider-state branches", () => {
  const messageLevel = [
    {
      id: "msg_message_phase",
      role: "assistant",
      providerMetadata: { openai: { itemId: "msg_message_phase", phase: "final_answer" } },
      content: [{ type: "text", text: "answer" }],
    },
  ]
  const analysis = analyzeHistory(messageLevel)
  assert.equal(analysis.bound.phase, true)
  assert.equal(analysis.phases[0].scope, "message")
  assert.equal(analysis.phases[0].value, "final_answer")

  const effort = realContinuation("chatgpt-browser")
  effort[1].content.push({ type: "effort", effort: "high" })
  expectCode(() => analyzeHistory(effort), "history_invalid")

  const detail = realContinuation("chatgpt-browser")
  detail[1].content[1].providerMetadata.openai.detail = "high"
  expectCode(() => analyzeHistory(detail), "history_unknown_state")

  const errorResult = realContinuation("chatgpt-browser")
  errorResult[2].content[0].result = { type: "error", value: { code: "E" } }
  assert.doesNotThrow(() => analyzeHistory(errorResult))

  const contentResult = realContinuation("chatgpt-browser")
  contentResult[2].content[0].result = { type: "content", value: [{ type: "text", text: "ok" }] }
  assert.doesNotThrow(() => analyzeHistory(contentResult))
})


test("itemId-only history is provider-native, not portable, and rebuilds without the item id", () => {
  const history = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [{ type: "text", text: "answer", providerMetadata: { openai: { itemId: "msg_server_1" } } }],
    },
  ]
  const analysis = analyzeHistory(history)
  assert.equal(analysis.portable, false)
  assert.equal(analysis.bound.native, true)
  assert.equal(analysis.bound.any, true)
  assert.equal(messageHasNativeState(history[1]), true)
  const projection = projectHistory(history, { retainNative: false })
  assert.equal(JSON.stringify(projection.messages).includes("msg_server_1"), false)
  assert.equal(projection.messages[1].content[0].text, "answer")
})

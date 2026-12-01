import assert from "node:assert/strict"
import { test } from "node:test"
import { credentialIdentity, targetIdentity } from "./profiles.mjs"
import {
  collectNativeOwnership,
  createProvenanceRecord,
  credentialIdentityDigest,
} from "./provenance.mjs"
import {
  HISTORY_REASONING_CLOSE,
  HISTORY_REASONING_OPEN,
  digestCanonical,
  historyDigest,
  projectHistory,
} from "./portable.mjs"

const AFFINITY = "ses_projection"
const EPOCH = "epoch-projection-1"
const CONNECTION_ID = "cred_projection"

function metadata(account) {
  return { accountID: account }
}

function credential(account = "account-old", access = "access-old", refresh = "refresh-old") {
  return {
    type: "oauth",
    methodID: "chatgpt-browser",
    refresh,
    access,
    expires: Date.now() + 60_000,
    metadata: metadata(account),
  }
}

function target(account = "account-old", access = "access-old", refresh = "refresh-old", overrides = {}) {
  const value = {
    ...targetIdentity({
      kind: "subscription",
      integrationID: "openai",
      connection: { type: "credential", id: CONNECTION_ID, label: "Synthetic", method: "oauth" },
      methodID: "chatgpt-browser",
      model: "gpt-5.6-luna",
      metadata: metadata(account),
    }),
    identityDigest: credentialIdentityDigest(credential(account, access, refresh)),
    ...overrides,
  }
  return value
}

function apiTarget() {
  return targetIdentity({
    kind: "api",
    endpoint: "modelresponses",
    provider: "router",
    model: "gpt-5.6-luna",
    configRevision: "c".repeat(64),
  })
}

function history() {
  return [
    {
      id: "msg_user_1",
      role: "user",
      content: [{ type: "text", text: "first turn" }],
      metadata: { local: true },
    },
    {
      id: "msg_asst_1",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reasoning-before-tool",
          providerMetadata: { openai: { itemId: "rs_old_1", reasoningEncryptedContent: "enc-old-1" } },
        },
        {
          type: "text",
          text: "answer-one",
          providerMetadata: { openai: { itemId: "msg_old_1", phase: "commentary" } },
        },
        {
          type: "tool-call",
          id: "call_1",
          name: "lookup",
          input: { query: "synthetic" },
          providerExecuted: false,
          providerMetadata: { openai: { itemId: "fc_old_1" } },
        },
      ],
    },
    {
      role: "tool",
      content: [
        {
          type: "tool-result",
          id: "call_1",
          name: "lookup",
          result: { type: "json", value: { ok: true, nested: [null, 1, "two"] } },
          providerExecuted: false,
          providerMetadata: { openai: { itemId: "fc_old_1" } },
        },
      ],
    },
    {
      id: "msg_asst_2",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "",
          providerMetadata: { openai: { itemId: "rs_old_2", reasoningEncryptedContent: "enc-old-2" } },
        },
        {
          type: "text",
          text: "answer-two",
          providerMetadata: { openai: { itemId: "msg_old_2", phase: null } },
        },
      ],
    },
    { id: "msg_user_2", role: "user", content: [{ type: "text", text: "second turn" }] },
  ]
}

function recordFor(messages, messageID, targetValue = target(), overrides = {}) {
  return createProvenanceRecord({
    target: targetValue,
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    messageIDs: [messageID],
    messages,
    ...overrides,
  })
}

function ownership(messages, targetValue, sources, rootMessageID = "msg_user_2") {
  return collectNativeOwnership(messages, {
    target: targetValue,
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    rootMessageID,
    sources,
  })
}

test("a mixed old-account history rebuilds to complete plaintext and tool context for a new target", () => {
  const raw = history()
  const before = structuredClone(raw)
  const sources = [recordFor(raw.slice(0, 3), "msg_asst_1")]
  const owned = ownership(raw, target("account-new", "access-new", "refresh-new"), sources)
  assert.deepEqual(owned.trustedAssistantIDs, [])

  const projection = projectHistory(raw, {
    trustedAssistantIDs: owned.trustedAssistantIDs,
    retainNative: true,
  })
  const expected = [
    {
      id: "msg_user_1",
      role: "user",
      content: [{ type: "text", text: "first turn" }],
      metadata: { local: true },
    },
    {
      id: "msg_asst_1",
      role: "assistant",
      content: [
        {
          type: "text",
          text: `${HISTORY_REASONING_OPEN}\nreasoning-before-tool\n${HISTORY_REASONING_CLOSE}`,
        },
        { type: "text", text: "answer-one" },
        { type: "tool-call", id: "call_1", name: "lookup", input: { query: "synthetic" } },
      ],
    },
    {
      role: "tool",
      content: [
        {
          type: "tool-result",
          id: "call_1",
          name: "lookup",
          result: { type: "json", value: { ok: true, nested: [null, 1, "two"] } },
        },
      ],
    },
    {
      id: "msg_asst_2",
      role: "assistant",
      content: [{ type: "text", text: "answer-two" }],
    },
    { id: "msg_user_2", role: "user", content: [{ type: "text", text: "second turn" }] },
  ]
  assert.deepEqual(projection.messages, expected)
  assert.deepEqual(raw, before)
  assert.equal(projection.messages[1].content[2].id, "call_1")
  assert.equal(projection.messages[2].content[0].id, "call_1")
  assert.equal(projection.omittedReasoningParts, 1)
  assert.equal(projection.omittedAssistantIDs.length, 0)

  const text = JSON.stringify(projection.messages)
  for (const old of ["rs_old_1", "enc-old-1", "msg_old_1", "commentary", "rs_old_2", "enc-old_2", "msg_old_2", "fc_old_1"]) {
    assert.equal(text.includes(old), false, `projection leaked ${old}`)
  }
  assert.equal(JSON.stringify(raw), JSON.stringify(before))
})

test("a damaged, missing or stale old proof only loses native reuse and still rebuilds", () => {
  const raw = history()
  const newTarget = target("account-new", "access-new", "refresh-new")
  const good = recordFor(raw.slice(0, 3), "msg_asst_1")

  const damaged = { ...good, digest: "f".repeat(64) }
  assert.deepEqual(ownership(raw, newTarget, [damaged]).trustedAssistantIDs, [])
  assert.doesNotThrow(() =>
    projectHistory(raw, { trustedAssistantIDs: [], retainNative: true }),
  )

  const missing = ownership(raw, newTarget, [])
  assert.deepEqual(missing.trustedAssistantIDs, [])
  assert.equal(projectHistory(raw, { trustedAssistantIDs: [], retainNative: true }).messages.length, raw.length)

  // A valid same-target record whose raw prefix no longer matches is equally
  // ineligible; the complete plaintext remains available.
  const sameTarget = target()
  const stale = { ...good, digest: "e".repeat(64) }
  assert.deepEqual(ownership(raw, sameTarget, [stale]).trustedAssistantIDs, [])
})

test("reasoning plaintext is wrapped exactly, whitespace is verbatim and empty ciphertext is omitted", () => {
  const raw = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        { type: "reasoning", text: "  line one\nline two  " },
        { type: "reasoning", text: "" },
        { type: "text", text: "answer" },
      ],
    },
  ]
  const projection = projectHistory(raw, { retainNative: false })
  assert.deepEqual(projection.messages[1].content, [
    {
      type: "text",
      text: `${HISTORY_REASONING_OPEN}\n  line one\nline two  \n${HISTORY_REASONING_CLOSE}`,
    },
    { type: "text", text: "answer" },
  ])
  assert.equal(projection.omittedReasoningParts, 1)
})

test("same-target proven native state is preserved while unproven native state is rebuilt", () => {
  const raw = history()
  const current = target()
  const sources = [recordFor(raw.slice(0, 3), "msg_asst_1")]
  const owned = ownership(raw, current, sources)
  assert.deepEqual(owned.trustedAssistantIDs, ["msg_asst_1"])

  const projection = projectHistory(raw, { trustedAssistantIDs: owned.trustedAssistantIDs, retainNative: true })
  assert.deepEqual(projection.messages[1], raw[1])
  assert.notDeepEqual(projection.messages[3], raw[3])
  assert.equal(projection.messages[3].content[0].text, "answer-two")

  const api = projectHistory(raw, { trustedAssistantIDs: [], retainNative: false })
  assert.equal(JSON.stringify(api.messages).includes("providerMetadata"), false)
  assert.equal(JSON.stringify(api.messages).includes("enc-old"), false)
})

test("a credential refresh on a new root rebuilds instead of failing", () => {
  const raw = history()
  const sources = [recordFor(raw.slice(0, 3), "msg_asst_1")]
  const refreshed = target("account-old", "access-refreshed", "refresh-refreshed")
  const owned = ownership(raw, refreshed, sources)
  assert.deepEqual(owned.trustedAssistantIDs, [])
  const projection = projectHistory(raw, { trustedAssistantIDs: owned.trustedAssistantIDs, retainNative: true })
  assert.equal(projection.messages[1].content[0].type, "text")
  assert.equal(projection.messages[1].providerMetadata, undefined)
})

test("current-root native state needs a real proof; a broken proof rejects", () => {
  const current = target()
  const raw = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    {
      id: "msg_current",
      role: "assistant",
      content: [
        { type: "reasoning", text: "tool reasoning", providerMetadata: { openai: { itemId: "rs_now", reasoningEncryptedContent: "enc-now" } } },
        { type: "tool-call", id: "call_now", name: "lookup", input: {}, providerMetadata: { openai: { itemId: "fc_now" } } },
      ],
    },
    { role: "tool", content: [{ type: "tool-result", id: "call_now", name: "lookup", result: { type: "text", value: "ok" } }] },
  ]
  const sources = [recordFor(raw.slice(0, 2), "msg_current", current)]
  const owned = collectNativeOwnership(raw, {
    target: current,
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    rootMessageID: "msg_root",
    sources,
  })
  assert.deepEqual(owned.trustedAssistantIDs, ["msg_current"])
  const projection = projectHistory(raw, { trustedAssistantIDs: owned.trustedAssistantIDs, retainNative: true })
  assert.deepEqual(projection.messages[1], raw[1])

  const broken = { ...sources[0], digest: "f".repeat(64) }
  assert.throws(
    () =>
      collectNativeOwnership(raw, {
        target: current,
        sessionAffinity: AFFINITY,
        hostEpoch: EPOCH,
        rootMessageID: "msg_root",
        sources: [broken],
      }),
    (error) => error.code === "history_incompatible" && error.reason === "current_root_proof_missing",
  )
})

test("one valid current record never authorizes a different unproven current assistant", () => {
  const current = target()
  const raw = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    {
      id: "msg_current_a",
      role: "assistant",
      content: [
        { type: "text", text: "first", providerMetadata: { openai: { itemId: "msg_a", phase: "commentary" } } },
        { type: "tool-call", id: "call_a", name: "lookup", input: {}, providerMetadata: { openai: { itemId: "fc_a" } } },
      ],
    },
    {
      role: "tool",
      content: [{ type: "tool-result", id: "call_a", name: "lookup", result: { type: "text", value: "ok" } }],
    },
    {
      id: "msg_current_b",
      role: "assistant",
      content: [
        { type: "text", text: "second", providerMetadata: { openai: { itemId: "msg_b", phase: "final_answer" } } },
      ],
    },
  ]
  const good = recordFor(raw.slice(0, 2), "msg_current_a", current)
  const damagedB = { ...recordFor(raw.slice(0, 4), "msg_current_b", current), digest: "f".repeat(64) }
  assert.throws(
    () =>
      collectNativeOwnership(raw, {
        target: current,
        sessionAffinity: AFFINITY,
        hostEpoch: EPOCH,
        rootMessageID: "msg_root",
        sources: [good, damagedB],
      }),
    (error) => error.code === "history_incompatible" && error.reason === "current_root_proof_missing",
  )
  // The same set with both real records is accepted per named assistant ID.
  const owned = collectNativeOwnership(raw, {
    target: current,
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    rootMessageID: "msg_root",
    sources: [good, recordFor(raw.slice(0, 4), "msg_current_b", current)],
  })
  assert.deepEqual(owned.trustedAssistantIDs, ["msg_current_a", "msg_current_b"])
})

test("a damaged JSON entry beside valid records only loses its own reuse", () => {
  const raw = history()
  const current = target()
  const before = structuredClone(raw)
  const good = recordFor(raw.slice(0, 3), "msg_asst_1")
  // A structurally unreadable record (not a normalized record) must not be
  // able to authorize anything, and must not prevent the good record.
  const damaged = { kind: "managed-provenance", messageIDs: ["msg_asst_1"] }
  const owned = collectNativeOwnership(raw, {
    target: current,
    sessionAffinity: AFFINITY,
    hostEpoch: EPOCH,
    rootMessageID: "msg_user_2",
    sources: [damaged, good],
  })
  assert.deepEqual(owned.trustedAssistantIDs, ["msg_asst_1"])
  assert.deepEqual(raw, before)
  const projection = projectHistory(raw, { trustedAssistantIDs: owned.trustedAssistantIDs, retainNative: true })
  assert.deepEqual(projection.messages[1], raw[1])
  assert.equal(projection.messages[3].content[0].text, "answer-two")
})

test("the source raw object and stored Info are not mutated", () => {
  const raw = history()
  const info = structuredClone(raw[1])
  const beforeRaw = structuredClone(raw)
  const beforeInfo = structuredClone(info)
  projectHistory(raw, { trustedAssistantIDs: ["msg_asst_1"], retainNative: true })
  projectHistory(raw, { trustedAssistantIDs: [], retainNative: false })
  assert.deepEqual(raw, beforeRaw)
  assert.deepEqual(info, beforeInfo)
})

test("projection proof rejects tampered messages, wrong roots, epochs and unproven native state", async () => {
  const { assertProjectedHistory } = await import("./provenance.mjs")
  const raw = history()
  const targetValue = target()
  const projection = projectHistory(raw, { trustedAssistantIDs: [], retainNative: true })
  const binding = {
    handle: "handle_123456789012345678901234",
    sessionID: "ses_projection",
    humanRoot: "msg_user_2",
    affinity: AFFINITY,
    bridgeEpoch: EPOCH,
    state: "active",
    claim: { bindingID: "binding_projection", selectionRevision: "3" },
    projection: {
      version: 1,
      handle: "handle_123456789012345678901234",
      bindingID: "binding_projection",
      selectionRevision: "3",
      sessionID: "ses_projection",
      humanRoot: "msg_user_2",
      hostEpoch: EPOCH,
      target: targetValue,
      rawDigest: projection.rawDigest,
      digest: projection.digest,
      projectedMessageCount: projection.messages.length,
      trustedAssistantIDs: projection.trustedAssistantIDs,
      materializedAssistantIDs: projection.materializedAssistantIDs,
      omittedReasoningParts: projection.omittedReasoningParts,
    },
  }
  assert.equal(
    assertProjectedHistory(binding, projection.messages, { target: targetValue }).target.model,
    "gpt-5.6-luna",
  )

  const tampered = structuredClone(projection.messages)
  tampered[1].content[0].text = "changed"
  assert.throws(
    () => assertProjectedHistory(binding, tampered, { target: targetValue }),
    (error) => error.code === "history_tampered",
  )

  assert.throws(
    () => assertProjectedHistory({ ...binding, humanRoot: "msg_other" }, projection.messages, { target: targetValue }),
    (error) => error.code === "history_projection_invalid",
  )
  assert.throws(
    () => assertProjectedHistory({ ...binding, bridgeEpoch: "C".repeat(43) }, projection.messages, { target: targetValue }),
    (error) => error.code === "history_projection_invalid",
  )
  assert.throws(
    () =>
      assertProjectedHistory(binding, projection.messages, {
        target: target("account-old", "access-old", "refresh-old", { model: "gpt-5.6-sol" }),
      }),
    (error) => error.code === "history_projection_invalid",
  )

  // A projection that retained provider state without naming a trusted
  // assistant is invalid even if its digest matches its own messages.
  const native = structuredClone(projection.messages)
  native[1].providerMetadata = { openai: { itemId: "old" } }
  const nativeDigest = digestCanonical(native)
  const forged = {
    ...binding,
    projection: {
      ...binding.projection,
      digest: nativeDigest,
      projectedMessageCount: native.length,
      trustedAssistantIDs: [],
    },
  }
  assert.throws(
    () => assertProjectedHistory(forged, native, { target: targetValue }),
    (error) => error.code === "history_tampered",
  )
})

test("an API target never replays subscription-native state", () => {
  const raw = history()
  const owned = ownership(raw, apiTarget(), [recordFor(raw.slice(0, 3), "msg_asst_1")])
  assert.deepEqual(owned.trustedAssistantIDs, [])
  const projection = projectHistory(raw, { trustedAssistantIDs: [], retainNative: false })
  assert.equal(JSON.stringify(projection.messages).includes("providerMetadata"), false)
  assert.equal(historyDigest(projection.messages), projection.digest)
  assert.equal(historyDigest(raw), projection.rawDigest)
  assert.equal(credentialIdentity(credential()).methodID, "chatgpt-browser")
})

test("media, hosted/custom tools, compaction and unknown parts fail context_unavailable", () => {
  const userMedia = [
    { id: "msg_root", role: "user", content: [{ type: "media", media: { kind: "image" } }] },
  ]
  assert.throws(
    () => projectHistory(userMedia, { retainNative: false }),
    (error) => error.code === "context_unavailable",
  )

  const hostedTool = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [{ type: "tool-call", id: "call_1", name: "web", providerExecuted: true }],
    },
    { role: "tool", content: [{ type: "tool-result", id: "call_1", name: "web", result: { type: "text", value: "x" }, providerExecuted: true }] },
  ]
  assert.throws(
    () => projectHistory(hostedTool, { retainNative: false }),
    (error) => error.code === "context_unavailable",
  )

  const compaction = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    { id: "msg_asst", role: "assistant", content: [{ type: "compaction", provider: "openai", encrypted: "cmp" }] },
  ]
  assert.throws(
    () => projectHistory(compaction, { retainNative: false }),
    (error) => error.code === "context_unavailable",
  )

  const unknownPart = [
    { id: "msg_root", role: "user", content: [{ type: "unknown", value: "visible" }] },
  ]
  assert.throws(
    () => projectHistory(unknownPart, { retainNative: false }),
    (error) => error.code === "context_unavailable",
  )

  const fileContent = [
    { id: "msg_root", role: "user", content: [{ type: "text", text: "root" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [{ type: "tool-call", id: "call_1", name: "read", input: {} }],
    },
    { role: "tool", content: [{ type: "tool-result", id: "call_1", name: "read", result: { type: "content", value: [{ type: "file", uri: "file:///x" }] } }] },
  ]
  assert.throws(
    () => projectHistory(fileContent, { retainNative: false }),
    (error) => error.code === "context_unavailable",
  )
})


test("empty user/system text parts drop cleanly instead of producing empty wire messages", () => {
  const history = [
    { role: "system", content: [{ type: "text", text: "" }, { type: "effort", effort: "high" }] },
    { id: "msg_root", role: "user", content: [{ type: "text", text: "" }] },
    { id: "msg_asst", role: "assistant", content: [{ type: "text", text: "answer" }] },
  ]
  const projection = projectHistory(history, { retainNative: false })
  assert.deepEqual(projection.messages, [
    { id: "msg_asst", role: "assistant", content: [{ type: "text", text: "answer" }] },
  ])
})

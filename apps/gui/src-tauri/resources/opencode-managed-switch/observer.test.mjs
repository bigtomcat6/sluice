import assert from "node:assert/strict"
import { test } from "node:test"
import { mkdtempSync, chmodSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"
import { ProvenanceObserver, captureResponses, parseResponsesSSE } from "./observer.mjs"
import { ProvenanceLedger } from "./ledger.mjs"
import { credentialIdentityDigest } from "./provenance.mjs"
import { digestCanonical } from "./portable.mjs"
import { normalizeTargetIdentity, targetIdentity } from "./profiles.mjs"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const EPOCH = "B".repeat(43)
const AFFINITY = "ses_parent"
const REQUEST_DIGEST = "a".repeat(64)

function storage() {
  const values = new Map()
  return {
    values,
    async scan({ prefix }) {
      return { entries: [...values].filter(([key]) => key.startsWith(prefix)).map(([key, value]) => ({ key, value })) }
    },
    async set(key, value) {
      values.set(key, structuredClone(value))
    },
  }
}

function recoveryObserver(scan) {
  const dir = mkdtempSync(join(tmpdir(), "managed-observer-recovery-"))
  chmodSync(dir, 0o700)
  return new ProvenanceObserver({
    scope: SCOPE,
    bridgeEpoch: EPOCH,
    storage: { scan, set: async () => {} },
    ledger: new ProvenanceLedger(dir),
    sessionContext: async () => [],
  })
}

function completedEntries(prefix, start, count) {
  return Array.from({ length: count }, (_, index) => ({
    key: `${prefix}ses_${start + index}:req_${start + index}`,
    value: { status: "complete", sessionID: `ses_${start + index}` },
  }))
}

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

function frozenTarget() {
  const identity = targetIdentity({
    kind: "subscription",
    integrationID: "openai",
    connection: { type: "credential", id: "cred_observer", label: "Account A", method: "oauth" },
    methodID: "chatgpt-browser",
    model: "gpt-5.6-luna",
    metadata: { accountID: "account-a" },
  })
  return normalizeTargetIdentity(
    { ...identity, identityDigest: credentialIdentityDigest(credential()) },
    { requireIdentityDigest: true },
  )
}

function projection(target, b) {
  return {
    version: 1,
    handle: b.handle,
    bindingID: b.claim.bindingID,
    selectionRevision: b.claim.selectionRevision,
    sessionID: b.sessionID,
    humanRoot: b.humanRoot,
    hostEpoch: b.bridgeEpoch,
    target,
    rawDigest: "a".repeat(64),
    digest: "b".repeat(64),
    projectedMessageCount: 2,
    trustedAssistantIDs: [],
    materializedAssistantIDs: [],
    omittedReasoningParts: 0,
  }
}

function binding() {
  const target = frozenTarget()
  const value = {
    handle: "handle_123456789012345678901234",
    sessionID: "ses_1",
    humanRoot: "msg_root",
    affinity: AFFINITY,
    bridgeEpoch: EPOCH,
    state: "active",
    claim: { bindingID: "binding_1", selectionRevision: "3" },
    target: { kind: "subscription", connectionRef: "cred_observer", model: "gpt-5.6-luna" },
    historyTarget: target,
    credential: { target, identityDigest: target.identityDigest },
    activeRequestID: undefined,
  }
  value.projection = projection(target, value)
  return value
}

function apiBinding() {
  const target = targetIdentity({
    kind: "api",
    endpoint: "modelresponses",
    provider: "a",
    model: "gpt-5.6-luna",
    configRevision: "c".repeat(64),
  })
  const value = {
    handle: "handle_223456789012345678901234",
    sessionID: "ses_1",
    humanRoot: "msg_root",
    affinity: AFFINITY,
    bridgeEpoch: EPOCH,
    state: "active",
    claim: { bindingID: "binding_api", selectionRevision: "4" },
    target: { kind: "api", endpoint: "modelresponses", provider: "a", model: "gpt-5.6-luna", configRevision: "c".repeat(64) },
    historyTarget: target,
    credential: undefined,
    activeRequestID: undefined,
  }
  value.projection = projection(target, value)
  return value
}

function reasoningPart(text = "reason", encrypted = "enc", itemId = "rs_1") {
  return { type: "reasoning", text, native: { itemId, reasoningEncryptedContent: encrypted } }
}

function textPart(text = "answer", phase = "final_answer", itemId = "msg_1") {
  return { type: "text", text, native: { itemId, phase } }
}

function textPartNoPhase(text = "answer", itemId = "msg_1") {
  return { type: "text", text, native: { itemId } }
}

function toolPart(input = { q: "x" }, itemId = "fc_1") {
  return {
    type: "tool",
    id: "call_1",
    name: "lookup",
    native: { itemId },
    state: { status: "completed", input },
  }
}

function stepContent() {
  return [reasoningPart(), textPart()]
}

function persistedAssistant(id = "msg_asst", content = stepContent()) {
  return { id, type: "assistant", content }
}

function observation() {
  return {
    responseID: "resp_1",
    complete: true,
    digest: "d".repeat(64),
    output: [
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
        phase: "final_answer",
        content: [{ type: "output_text", text: "answer" }],
      },
    ],
  }
}

function canonical() {
  return [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reason",
          providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: "enc" } },
        },
        {
          type: "text",
          text: "answer",
          providerMetadata: { openai: { itemId: "msg_1", phase: "final_answer" } },
        },
      ],
    },
  ]
}

function make(options = {}) {
  const dir = mkdtempSync(join(tmpdir(), "managed-observer-"))
  chmodSync(dir, 0o700)
  const ledger = new ProvenanceLedger(dir)
  const store = storage()
  const state = { messages: options.messages ?? [persistedAssistant()] }
  const traces = []
  const observer = new ProvenanceObserver({
    scope: SCOPE,
    bridgeEpoch: EPOCH,
    storage: store,
    ledger,
    sessionContext: options.sessionContext ?? (async () => state.messages),
    trace: (phase, data) => traces.push({ phase, data }),
    completionTimeoutMs: options.completionTimeoutMs,
  })
  const b = options.binding ?? binding()
  observer.recordPrompt({ sessionID: "ses_1", messageID: "msg_root", delivery: "queue" })
  observer.candidateFor("ses_1", "msg_root").delivered = true
  observer.confirmRoot("ses_1", "msg_root")
  observer.bindRoot("ses_1", "msg_root", b)
  return { observer, ledger, store, binding: b, state, traces }
}

function stepStarted(assistantID = "msg_asst") {
  return { type: "session.step.started", data: { sessionID: "ses_1", assistantMessageID: assistantID } }
}

function stepEnded(assistantID = "msg_asst", extra = {}) {
  return {
    type: "session.step.ended",
    data: {
      sessionID: "ses_1",
      assistantMessageID: assistantID,
      finish: "tool-calls",
      native: { responseId: "resp_1" },
      cost: 0,
      tokens: { input: 0, output: 0, reasoning: 0, cache: { read: 0, write: 0 } },
      ...extra,
    },
  }
}

async function start(h, assistantID = "msg_asst") {
  await h.observer.onEvent(stepStarted(assistantID))
}

async function end(h, assistantID = "msg_asst", extra = {}) {
  await h.observer.onEvent(stepEnded(assistantID, extra))
}

async function open(h, options = {}) {
  const requestID = await h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" })
  if (options.requestDigest !== false) h.observer.attachRequest(requestID, REQUEST_DIGEST)
  if (options.response !== false) h.observer.attachResponse(requestID, options.observation ?? observation())
  return requestID
}

function blockedReason(h) {
  return h.traces.find((entry) => entry.phase === "observer.block")?.data?.reason
}

function stored(h) {
  return [...h.store.values.values()]
}

test("a real step.ended has no content and closes only after response, step and public context agree", async () => {
  const h = make()
  const requestID = await open(h)
  const intent = h.observer.intents.get(requestID)
  assert.equal(intent.humanRoot, "msg_root")
  assert.deepEqual(intent.target, h.binding.historyTarget)
  assert.equal(intent.credentialGeneration, h.binding.credential.identityDigest)
  assert.equal(h.store.values.size, 1)

  const event = stepEnded()
  assert.equal(Object.hasOwn(event.data, "content"), false)
  assert.equal(Object.hasOwn(event.data, "message"), false)
  await start(h)
  await h.observer.onEvent(event)
  assert.equal(h.observer.intents.get(requestID).step.assistantID, "msg_asst")
  assert.equal(h.observer.intents.get(requestID).step.requestDigest, REQUEST_DIGEST)
  assert.equal(h.observer.intents.get(requestID).step.responseDigest, observation().digest)

  await h.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, h.binding)
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 1)
  assert.equal(h.observer.intents.size, 0)
  assert.equal(stored(h).some((value) => value.status === "complete"), true)
})

test("a step before the response is held, then the actual response closes it", async () => {
  const h = make()
  const requestID = await open(h, { response: false })
  await start(h)
  await end(h)
  assert.equal(h.observer.pendingSteps.size, 1)
  assert.equal(h.observer.intents.get(requestID).step, undefined)
  h.observer.attachResponse(requestID, observation())
  assert.equal(h.observer.pendingSteps.size, 0)
  assert.equal(h.observer.intents.get(requestID).step.assistantID, "msg_asst")
})

test("the next context waits for delayed public step delivery and durable closure before another send", async () => {
  const h = make()
  const first = await open(h)
  let closed = false
  const barrier = h.observer.closePrevious({ sessionID: "ses_1", messages: canonical() }, [h.binding])
    .then(() => { closed = true })
  await Promise.resolve()
  assert.equal(closed, false)
  await assert.rejects(h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" }), /still unclosed/)
  await start(h)
  await end(h)
  await barrier
  assert.equal(stored(h).find((intent) => intent.requestID === first).status, "complete")
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 1)
  const second = await h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" })
  assert.notEqual(first, second)
  assert.equal(h.observer.intents.size, 1)
  assert.equal(h.observer.intents.get(second).bindingID, "binding_1")
})

test("a pending public step still waits for the actual response before releasing the context", async () => {
  const h = make()
  const first = await open(h, { response: false })
  await start(h)
  await end(h)
  let closed = false
  const barrier = h.observer.closePrevious({ sessionID: "ses_1", messages: canonical() }, [h.binding])
    .then(() => { closed = true })
  await Promise.resolve()
  assert.equal(closed, false)
  h.observer.attachResponse(first, observation())
  await barrier
  assert.equal(stored(h).find((intent) => intent.requestID === first).status, "complete")
})

test("completion deadline, observer loss, cleanup and failed steps release waiters but never authorize a send", async () => {
  for (const failure of ["timeout", "stream", "stop", "step", "interrupt"]) {
    const h = make({ completionTimeoutMs: 10 })
    await open(h)
    const barrier = h.observer.closePrevious({ sessionID: "ses_1", messages: canonical() }, [h.binding])
    const rejected = assert.rejects(barrier, /observer|completion|blocks/)
    if (failure === "stream") h.observer.blockedAll("observer_stream_failed")
    if (failure === "stop") await h.observer.stop()
    if (failure === "step") await h.observer.onEvent({ type: "session.step.failed", data: { sessionID: "ses_1" } })
    if (failure === "interrupt") await h.observer.onEvent({ type: "session.execution.interrupted", data: { sessionID: "ses_1" } })
    if (failure !== "timeout") assert.equal(h.observer.blocked.has("ses_1"), true, failure)
    await rejected
    await assert.rejects(h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" }), /observer|blocks/)
    assert.equal(stored(h).some((intent) => intent.status === "complete"), false)
    assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
  }
})

test("a KV failure during barrier closure cannot free the primary slot", async () => {
  const h = make()
  await open(h)
  const barrier = h.observer.closePrevious({ sessionID: "ses_1", messages: canonical() }, [h.binding])
  const rejected = assert.rejects(barrier, /persisted/)
  h.store.set = async () => { throw new Error("KV unavailable") }
  await start(h)
  await end(h)
  await rejected
  await assert.rejects(h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" }), /blocks/)
  assert.equal(h.observer.intents.size, 1)
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
})

test("mismatched persisted content fails closed and never accepts synthetic event content", async () => {
  const h = make({ messages: [persistedAssistant("msg_asst", [textPart("different")])] })
  const before = structuredClone(h.state.messages)
  const requestID = await open(h)
  await start(h)
  // The old observer read data.content; the fixed schema has no such field.
  // Even a synthetic value that matches the response must not be proof.
  await end(h, "msg_asst", { content: [textPart("answer")] })
  assert.deepEqual(h.state.messages, before)
  assert.equal(h.observer.blocked.has("ses_1"), true)
  assert.equal(blockedReason(h), "observer_association_missing")
  assert.equal(h.observer.intents.get(requestID).step, undefined)
  assert.equal(stored(h).some((value) => value.status === "complete"), false)
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
  await assert.rejects(h.observer.beforeSend({ sessionID: "ses_1", kind: "primary" }), /blocks this session/)
})

test("missing, duplicated or non-assistant persisted IDs and context errors fail closed", async () => {
  const cases = [
    {
      name: "missing",
      options: { messages: [] },
      reason: "observer_association_missing",
    },
    {
      name: "duplicate",
      options: { messages: [persistedAssistant(), persistedAssistant()] },
      reason: "observer_association_ambiguous",
    },
    {
      name: "non-assistant",
      options: { messages: [{ id: "msg_asst", type: "user", text: "x" }] },
      reason: "observer_association_missing",
    },
    {
      name: "read error",
      options: {
        sessionContext: async () => {
          throw new Error("context unavailable")
        },
      },
      reason: "observer_unavailable",
    },
    {
      name: "invalid result",
      options: { sessionContext: async () => undefined },
      reason: "observer_unavailable",
    },
  ]
  for (const item of cases) {
    const h = make(item.options)
    const requestID = await open(h)
    await start(h)
    await end(h)
    assert.equal(h.observer.blocked.has("ses_1"), true, item.name)
    assert.equal(blockedReason(h), item.reason, item.name)
    assert.equal(h.observer.intents.get(requestID).step, undefined, item.name)
    assert.equal(stored(h).some((value) => value.status === "complete"), false, item.name)
    assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0, item.name)
  }
})

test("an unmanaged step end is ignored without reading session context or blocking", async () => {
  const h = make({
    sessionContext: async () => {
      throw new Error("must not read")
    },
  })
  await h.observer.onEvent(stepEnded("msg_other"))
  assert.equal(h.observer.blocked.size, 0)
  assert.equal(h.traces.some((entry) => entry.phase === "observer.step.pending"), true)
})

test("a later persisted message is not retried; the single public read fails closed", async () => {
  const h = make({ messages: [] })
  const requestID = await open(h)
  await start(h)
  await end(h)
  h.state.messages = [persistedAssistant()]
  await Promise.resolve()
  assert.equal(h.observer.blocked.has("ses_1"), true)
  assert.equal(blockedReason(h), "observer_association_missing")
  assert.equal(h.observer.intents.get(requestID).step, undefined)
})

test("phase, encrypted reasoning and a legal null are preserved, not dropped", async () => {
  const nullContent = [
    reasoningPart("reason", null, "rs_1"),
    textPart("answer", null, "msg_1"),
  ]
  const nullObservation = {
    responseID: "resp_null",
    complete: true,
    digest: "e".repeat(64),
    output: [
      {
        type: "reasoning",
        id: "rs_1",
        summary: [{ type: "summary_text", text: "reason" }],
        encrypted_content: null,
      },
      {
        type: "message",
        id: "msg_1",
        role: "assistant",
        phase: null,
        content: [{ type: "output_text", text: "answer" }],
      },
    ],
  }
  const nullCanonical = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reason",
          providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: null } },
        },
        {
          type: "text",
          text: "answer",
          providerMetadata: { openai: { itemId: "msg_1", phase: null } },
        },
      ],
    },
  ]
  const h = make({ messages: [persistedAssistant("msg_asst", nullContent)] })
  await open(h, { observation: nullObservation })
  await start(h)
  await end(h)
  assert.equal(h.observer.blocked.has("ses_1"), false)
  await h.observer.closeCompletedSteps({ sessionID: "ses_1", messages: nullCanonical }, h.binding)
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 1)

  const missingKey = make({
    messages: [persistedAssistant("msg_asst", [{ type: "reasoning", text: "reason", native: { itemId: "rs_1" } }])],
  })
  await open(missingKey, { observation: nullObservation })
  await start(missingKey)
  await end(missingKey)
  assert.equal(blockedReason(missingKey), "observer_association_missing")

  const missingPhase = make({ messages: [persistedAssistant("msg_asst", [textPartNoPhase("answer", "msg_1")])] })
  await open(missingPhase, {
    observation: {
      responseID: "resp_phase",
      complete: true,
      digest: "f".repeat(64),
      output: [
        {
          type: "message",
          id: "msg_1",
          role: "assistant",
          phase: null,
          content: [{ type: "output_text", text: "answer" }],
        },
      ],
    },
  })
  await start(missingPhase)
  await end(missingPhase)
  assert.equal(blockedReason(missingPhase), "observer_association_missing")

  const canonicalMissingNull = make({ messages: [persistedAssistant("msg_asst", nullContent)] })
  await open(canonicalMissingNull, { observation: nullObservation })
  await start(canonicalMissingNull)
  await end(canonicalMissingNull)
  await assert.rejects(
    canonicalMissingNull.observer.closeCompletedSteps({
      sessionID: "ses_1",
      messages: [
        { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
        {
          id: "msg_asst",
          role: "assistant",
          content: [
            {
              type: "reasoning",
              text: "reason",
              providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: null } },
            },
            { type: "text", text: "answer", providerMetadata: { openai: { itemId: "msg_1" } } },
          ],
        },
      ],
    }, canonicalMissingNull.binding),
    /canonical context does not match/,
  )
})

test("a tool step record includes the answering tool result in the covered prefix", async () => {
  const toolContent = [reasoningPart(), toolPart()]
  const h = make({ messages: [persistedAssistant("msg_tool_asst", toolContent)] })
  const requestID = await open(h, {
    observation: {
      responseID: "resp_tool",
      complete: true,
      digest: "e".repeat(64),
      output: [
        {
          type: "reasoning",
          id: "rs_1",
          summary: [{ type: "summary_text", text: "reason" }],
          encrypted_content: "enc",
        },
        { type: "function_call", id: "fc_1", call_id: "call_1", name: "lookup", arguments: '{"q":"x"}' },
      ],
    },
  })
  await start(h, "msg_tool_asst")
  await end(h, "msg_tool_asst")
  assert.equal(h.observer.intents.get(requestID).step.assistantID, "msg_tool_asst")
  const messages = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "hello" }] },
    {
      id: "msg_tool_asst",
      role: "assistant",
      content: [
        { type: "reasoning", text: "reason", providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: "enc" } } },
        { type: "tool-call", id: "call_1", name: "lookup", input: { q: "x" }, providerMetadata: { openai: { itemId: "fc_1" } } },
      ],
    },
    {
      role: "tool",
      content: [{ type: "tool-result", id: "call_1", name: "lookup", result: { type: "text", value: "ok" } }],
    },
  ]
  await h.observer.closeCompletedSteps({ sessionID: "ses_1", messages }, h.binding)
  const records = h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH })
  assert.equal(records.length, 1)
  assert.equal(records[0].messageCount, 3)
})

test("recorded E subscription Info projects exactly to the actual bridge response", async () => {
  // Exact persisted SessionMessage.Info from the E full-Host run for the first
  // subscription step (product/db/opencode.sqlite). The tool content/time fields
  // are real but not part of the projection.
  const recorded = [
    {
      type: "reasoning",
      text: "reasoning-before-tool",
      native: { itemId: "rs_resp_tool_eyyntg0z", reasoningEncryptedContent: "enc-1" },
      time: { created: 1794765327509, completed: 1794765327512 },
    },
    { type: "text", text: "working", native: { itemId: "msg_resp_tool_eyyntg0z", phase: "commentary" } },
    {
      type: "tool",
      id: "fc_resp_tool_eyyntg0z",
      name: "probe_tool",
      executed: false,
      native: { itemId: "fc_resp_tool_eyyntg0z" },
      state: {
        status: "completed",
        input: { text: "tool-input" },
        content: [{ type: "text", text: "tool:tool-input" }],
        metadata: { truncated: false },
      },
      time: { created: 1794765327514, ran: 1794765327516, completed: 1794765327519 },
    },
  ]
  const h = make({ messages: [persistedAssistant("msg_asst", recorded)] })
  await open(h, {
    observation: {
      responseID: "resp_tool_eyyntg0z",
      complete: true,
      digest: "b".repeat(64),
      output: [
        {
          type: "reasoning",
          id: "rs_resp_tool_eyyntg0z",
          summary: [{ type: "summary_text", text: "reasoning-before-tool" }],
          encrypted_content: "enc-1",
        },
        {
          type: "message",
          id: "msg_resp_tool_eyyntg0z",
          role: "assistant",
          phase: "commentary",
          content: [{ type: "output_text", text: "working" }],
        },
        {
          type: "function_call",
          id: "fc_resp_tool_eyyntg0z",
          call_id: "fc_resp_tool_eyyntg0z",
          name: "probe_tool",
          arguments: '{"text":"tool-input"}',
        },
      ],
    },
  })
  await start(h)
  await end(h)
  const messages = [
    { id: "msg_user", role: "user", content: [{ type: "text", text: "first managed turn" }] },
    {
      id: "msg_asst",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "reasoning-before-tool",
          providerMetadata: {
            openai: { itemId: "rs_resp_tool_eyyntg0z", reasoningEncryptedContent: "enc-1" },
          },
        },
        {
          type: "text",
          text: "working",
          providerMetadata: { openai: { itemId: "msg_resp_tool_eyyntg0z", phase: "commentary" } },
        },
        {
          type: "tool-call",
          id: "fc_resp_tool_eyyntg0z",
          name: "probe_tool",
          input: { text: "tool-input" },
          providerMetadata: { openai: { itemId: "fc_resp_tool_eyyntg0z" } },
        },
      ],
    },
    {
      role: "tool",
      content: [
        { type: "tool-result", id: "fc_resp_tool_eyyntg0z", name: "probe_tool", result: { type: "text", value: "tool:tool-input" } },
      ],
    },
  ]
  const before = structuredClone(messages)
  await h.observer.closeCompletedSteps({ sessionID: "ses_1", messages }, h.binding)
  assert.deepEqual(messages, before)
  const records = h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH })
  assert.equal(records.length, 1)
  assert.equal(records[0].messageCount, 3)
  assert.deepEqual(records[0].messageIDs, ["msg_asst"])
})

test("the bridge request digest is required and frozen target/credential/scope changes fail closed", async () => {
  const noRequest = make()
  await open(noRequest, { requestDigest: false })
  await start(noRequest)
  await end(noRequest)
  assert.equal(blockedReason(noRequest), "observer_request_missing")

  const targetChanged = make()
  await open(targetChanged)
  await start(targetChanged)
  await end(targetChanged)
  targetChanged.binding.historyTarget = { ...targetChanged.binding.historyTarget, model: "gpt-other" }
  await assert.rejects(
    targetChanged.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, targetChanged.binding),
    /frozen target identity changed/,
  )

  const credentialChanged = make()
  await open(credentialChanged)
  await start(credentialChanged)
  await end(credentialChanged)
  credentialChanged.binding.credential = {
    ...credentialChanged.binding.credential,
    identityDigest: "f".repeat(64),
  }
  await assert.rejects(
    credentialChanged.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, credentialChanged.binding),
    /frozen credential generation changed/,
  )

  const scopeChanged = make()
  await open(scopeChanged)
  await start(scopeChanged)
  await end(scopeChanged)
  scopeChanged.binding.claim = { ...scopeChanged.binding.claim, selectionRevision: "9" }
  await assert.rejects(
    scopeChanged.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, scopeChanged.binding),
    /intent selection revision changed/,
  )
})

test("an API target closes the intent without a ledger record", async () => {
  // Exact persisted Info from the E full-Host API session, including the
  // Core re-encoded first reasoning item (null) and the second (enc-1).
  const content = [
    {
      type: "reasoning",
      text: "reasoning-before-tool",
      native: { itemId: "rs_f52a9cd306c8fb9e857ff8e0", reasoningEncryptedContent: null },
    },
    { type: "reasoning", text: "", native: { itemId: "rs_resp_tool_eq1u4hjw", reasoningEncryptedContent: "enc-1" } },
    { type: "text", text: "working", native: { itemId: "msg_693af7b47ccb6bb2d6d358e2" } },
    {
      type: "tool",
      id: "fc_resp_tool_eq1u4hjw",
      name: "probe_tool",
      native: { itemId: "fc_9d4ef73c91886c452d8a60a0" },
      state: { status: "completed", input: { text: "tool-input" } },
    },
  ]
  const h = make({ binding: apiBinding(), messages: [persistedAssistant("msg_asst", content)] })
  await open(h, {
    observation: {
      responseID: "resp_api",
      complete: true,
      digest: "a".repeat(64),
      output: [
        {
          type: "reasoning",
          id: "rs_f52a9cd306c8fb9e857ff8e0",
          summary: [{ type: "summary_text", text: "reasoning-before-tool" }],
        },
        { type: "reasoning", id: "rs_resp_tool_eq1u4hjw", summary: [], encrypted_content: "enc-1" },
        {
          type: "message",
          id: "msg_693af7b47ccb6bb2d6d358e2",
          role: "assistant",
          content: [{ type: "output_text", text: "working" }],
        },
        {
          type: "function_call",
          id: "fc_9d4ef73c91886c452d8a60a0",
          call_id: "fc_resp_tool_eq1u4hjw",
          name: "probe_tool",
          arguments: '{"text":"tool-input"}',
        },
      ],
    },
  })
  await start(h)
  await end(h)
  const intent = h.observer.intents.get(h.binding.activeRequestID ?? "missing")
  assert.equal(intent?.step?.assistantID, "msg_asst")
  await h.observer.closeCompletedSteps(
    {
      sessionID: "ses_1",
      messages: [
        { id: "msg_user", role: "user", content: [{ type: "text", text: "api managed turn" }] },
        {
          id: "msg_asst",
          role: "assistant",
          content: [
            {
              type: "reasoning",
              text: "reasoning-before-tool",
              providerMetadata: {
                openai: { itemId: "rs_f52a9cd306c8fb9e857ff8e0", reasoningEncryptedContent: null },
              },
            },
            {
              type: "reasoning",
              text: "",
              providerMetadata: {
                openai: { itemId: "rs_resp_tool_eq1u4hjw", reasoningEncryptedContent: "enc-1" },
              },
            },
            { type: "text", text: "working", providerMetadata: { openai: { itemId: "msg_693af7b47ccb6bb2d6d358e2" } } },
            {
              type: "tool-call",
              id: "fc_resp_tool_eq1u4hjw",
              name: "probe_tool",
              input: { text: "tool-input" },
              providerMetadata: { openai: { itemId: "fc_9d4ef73c91886c452d8a60a0" } },
            },
          ],
        },
        {
          role: "tool",
          content: [
            {
              type: "tool-result",
              id: "fc_resp_tool_eq1u4hjw",
              name: "probe_tool",
              result: { type: "text", value: "tool:tool-input" },
            },
          ],
        },
      ],
    },
    h.binding,
  )
  assert.equal(h.observer.intents.size, 0)
  assert.equal(h.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
  assert.equal(stored(h).some((value) => value.status === "complete"), true)
})

test("queued roots keep separate candidates and the context selects its own root", () => {
  const h = make()
  h.observer.recordPrompt({ sessionID: "ses_1", messageID: "msg_root_2", delivery: "queue" })
  h.observer.candidateFor("ses_1", "msg_root_2").delivered = true
  assert.equal(h.observer.confirmRoot("ses_1", "msg_root_2").messageID, "msg_root_2")
  const binding2 = { ...h.binding, handle: "handle_323456789012345678901234", claim: { bindingID: "binding_2" } }
  h.observer.bindRoot("ses_1", "msg_root_2", binding2)
  assert.equal(h.observer.currentBinding("ses_1").candidate.messageID, "msg_root_2")
  assert.equal(h.observer.currentBinding("ses_1").binding.claim.bindingID, "binding_2")
  assert.equal(h.observer.confirmRoot("ses_1", "msg_root").messageID, "msg_root")
  assert.equal(h.observer.currentBinding("ses_1").binding.claim.bindingID, "binding_1")
})

test("bounded recovery rejects an unexhausted cursor and blocks every session", async () => {
  const prefix = `modelrouter-managed:${SCOPE.scopeID}:intent:`
  let calls = 0
  const pages = [
    ...Array.from({ length: 4 }, (_, page) => completedEntries(prefix, page * 256, 256)),
    [{ key: `${prefix}ses_hidden:req_open`, value: { status: "open", sessionID: "ses_hidden" } }],
  ]
  const scan = async () => {
    const page = calls++
    const entries = pages[page] ?? []
    const next = page < pages.length - 1 ? entries[entries.length - 1].key : undefined
    return { entries, ...(next === undefined ? {} : { next }) }
  }
  const observer = recoveryObserver(scan)
  await assert.rejects(observer.recover(), (error) => error?.code === "observer_unavailable")
  assert.equal(calls, 4)
  assert.equal(observer.failed, true)
  assert.equal(observer.blocked.size, 0)
  await assert.rejects(
    observer.beforeSend({ sessionID: "ses_hidden", kind: "primary" }),
    (error) => error?.code === "observer_blocked",
  )
  await assert.rejects(
    observer.beforeSend({ sessionID: "ses_any", kind: "primary" }),
    (error) => error?.code === "observer_blocked",
  )
  assert.equal(observer.ledger.read({ sessionAffinity: AFFINITY, hostEpoch: EPOCH }).length, 0)
})

test("recovery accepts an exact 1024-entry boundary with no cursor and an empty store", async () => {
  const prefix = `modelrouter-managed:${SCOPE.scopeID}:intent:`
  for (const count of [0, 1024]) {
    let calls = 0
    const scan = async () => {
      calls++
      if (count === 0) return { entries: [] }
      const start = (calls - 1) * 256
      const entries = completedEntries(prefix, start, 256)
      return { entries, ...(calls < 4 ? { next: entries[255].key } : {}) }
    }
    const observer = recoveryObserver(scan)
    assert.equal(await observer.recover(), true, String(count))
    assert.equal(calls, count === 0 ? 1 : 4, String(count))
    assert.equal(observer.failed, false, String(count))
  }
})

test("recovery rejects a repeated cursor, malformed cursor and scan error", async () => {
  const prefix = `modelrouter-managed:${SCOPE.scopeID}:intent:`
  const cases = [
    {
      name: "repeated cursor",
      scan: async ({ after }) => {
        const entries = completedEntries(prefix, 0, 256)
        return { entries, next: after ?? entries[255].key }
      },
    },
    { name: "empty cursor", scan: async () => ({ entries: [], next: "" }) },
    { name: "non-string cursor", scan: async () => ({ entries: [], next: 7 }) },
    {
      name: "scan error",
      scan: async () => {
        throw new Error("KV unavailable")
      },
    },
    { name: "invalid result", scan: async () => null },
  ]
  for (const item of cases) {
    const observer = recoveryObserver(item.scan)
    await assert.rejects(observer.recover(), (error) => error?.code === "observer_unavailable", item.name)
    assert.equal(observer.failed, true, item.name)
  }
})

test("missing persisted assistant, open intent recovery and auxiliary kinds fail closed", async () => {
  const recovered = make()
  await recovered.observer.beforeSend({ sessionID: "ses_1", kind: "primary" })
  const next = new ProvenanceObserver({
    scope: SCOPE,
    bridgeEpoch: EPOCH,
    storage: recovered.store,
    ledger: recovered.ledger,
    sessionContext: async () => [],
  })
  assert.equal(await next.recover(), false)
  assert.throws(() => next.confirmRoot("ses_1", "msg_root"), /blocks this session/)
  await assert.rejects(recovered.observer.beforeSend({ sessionID: "ses_1", kind: "title" }), /primary request/)
})

test("SSE capture keeps the actual response ID/output and rejects incomplete streams", async () => {
  const sse = [
    "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\"}}",
    "",
    "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"phase\":null,\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}}",
    "",
    "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"phase\":null,\"content\":[{\"type\":\"output_text\",\"text\":\"hi\"}]}]}}",
    "",
  ].join("\n")
  const parsed = parseResponsesSSE(sse)
  assert.equal(parsed.complete, true)
  assert.equal(parsed.responseID, "resp_1")
  assert.equal(parsed.output.length, 1)
  const captured = await captureResponses(new Response(sse, { headers: { "content-type": "text/event-stream" } }))
  assert.equal(captured.complete, true)
  assert.equal(captured.responseID, "resp_1")
  const incomplete = parseResponsesSSE("data: {\"type\":\"response.created\"}\n\n")
  assert.equal(incomplete.complete, false)
})

test("the intent records independent raw, projected and bridge-wire digests", async () => {
  const h = make()
  const requestID = await open(h)
  const intent = h.observer.intents.get(requestID)
  assert.equal(intent.rawHistoryDigest, h.binding.projection.rawDigest)
  assert.equal(intent.projectedContextDigest, h.binding.projection.digest)
  assert.equal(intent.projectionTargetDigest, digestCanonical(h.binding.projection.target))
  await start(h)
  await end(h)
  await h.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, h.binding)
  const completed = stored(h).find((value) => value.status === "complete")
  assert.equal(completed.rawHistoryDigest, h.binding.projection.rawDigest)
  assert.equal(completed.projectedContextDigest, h.binding.projection.digest)
  assert.equal(completed.step.requestDigest, REQUEST_DIGEST)
})

test("a replaced projection digest is a hard close failure", async () => {
  const h = make()
  await open(h)
  await start(h)
  await end(h)
  h.binding.projection = { ...h.binding.projection, digest: "f".repeat(64) }
  await assert.rejects(
    h.observer.closeCompletedSteps({ sessionID: "ses_1", messages: canonical() }, h.binding),
    /projected context digest changed/,
  )
})

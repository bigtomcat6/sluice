import assert from "node:assert/strict"
import { test } from "node:test"
import { credentialIdentity, targetIdentity } from "./profiles.mjs"
import {
  assertHistoryCompatible,
  createProvenanceRecord,
  credentialIdentityDigest,
  readProvenanceRecord,
  serializeProvenanceRecord,
  validateProvenanceRecord,
} from "./provenance.mjs"

const ACCESS = "synthetic-access-token-not-real"
const REFRESH = "synthetic-refresh-token-not-real"
const ACCOUNT = "synthetic-account-id-not-real"
const CLIENT = "synthetic-client-id-not-real"
const SCOPE = "chatgpt.tokens.use.direct"
const CONNECTION_ID = "cred_synthetic_oauth"
const SESSION_AFFINITY = "ses_synthetic_affinity_parent"
const HOST_EPOCH = "epoch-20261116-1"

function connection(overrides = {}) {
  return { type: "credential", id: CONNECTION_ID, label: "Synthetic OAuth", method: "oauth", ...overrides }
}

function metadata(method) {
  return method === "chatgpt-token-sharing" ? { clientID: CLIENT, scopes: [SCOPE] } : { accountID: ACCOUNT }
}

function target(method, overrides = {}) {
  return {
    kind: "subscription",
    integrationID: "openai",
    connection: connection(),
    methodID: method,
    model: method === "chatgpt-token-sharing" ? "gpt-5.6-sol" : "gpt-5.6-luna",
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

function boundTarget(method = "chatgpt-browser", overrides = {}) {
  return {
    ...targetIdentity(target(method)),
    identityDigest: credentialIdentityDigest(credential(method)),
    ...overrides,
  }
}

function realContinuation(method = "chatgpt-browser") {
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
            openai: { itemId: `rs_${response}_1`, reasoningEncryptedContent: "enc-1" },
          },
        },
        {
          type: "text",
          text: `answer-${method}-1`,
          providerMetadata: { openai: { itemId: `msg_${response}_1`, phase: "commentary" } },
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
          providerMetadata: { openai: { itemId: `rs_${response}_2`, reasoningEncryptedContent: null } },
        },
        {
          type: "text",
          text: `answer-${method}-2`,
          providerMetadata: { openai: { itemId: `msg_${response}_2`, phase: null } },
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

function phaseOnlyHistory() {
  return [
    {
      id: "msg_phase_only",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "phase-only answer",
          providerMetadata: { openai: { phase: "final_answer" } },
        },
      ],
    },
  ]
}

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
      ],
    },
  ]
}

function recordFor(method = "chatgpt-browser", history = realContinuation(method), overrides = {}) {
  const assistant = history.filter((message) => message.role === "assistant").at(-1)
  return createProvenanceRecord({
    target: boundTarget(method),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    responseID: `resp_${method}_2`,
    messageIDs: [assistant.id],
    messages: history,
    ...overrides,
  })
}

function expectCode(fn, code) {
  assert.throws(fn, (error) => {
    assert.equal(error.name, "ManagedSwitchError")
    assert.equal(error.code, code, error.message)
    return true
  })
}

function expectIncompatible(fn, reason) {
  assert.throws(fn, (error) => {
    assert.equal(error.name, "ManagedSwitchError")
    assert.equal(error.code, "history_incompatible", error.message)
    assert.equal(error.reason, reason, error.message)
    return true
  })
}

test("a provenance record anchors real response/message IDs, affinity, epoch and a content digest", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)

  assert.equal(record.version, 1)
  assert.equal(record.kind, "managed-provenance")
  assert.equal(record.sessionAffinity, SESSION_AFFINITY)
  assert.equal(record.hostEpoch, HOST_EPOCH)
  assert.equal(record.responseID, "resp_chatgpt-browser_2")
  assert.deepEqual(record.messageIDs, ["msg_1da123e0e001_chatgpt-browser"])
  assert.equal(record.messageCount, history.length)
  assert.match(record.digest, /^[0-9a-f]{64}$/)
  assert.equal(record.target.methodID, "chatgpt-browser")
  assert.equal(record.target.backend, "codex")
  assert.equal(record.target.connectionID, CONNECTION_ID)
  assert.equal(record.target.identityDigest, credentialIdentityDigest(credential("chatgpt-browser")))
  assert.equal(Object.isFrozen(record), true)
  assert.equal(Object.isFrozen(record.target), true)
  assert.equal(Object.isFrozen(record.messageIDs), true)
})

test("the serialized private record roundtrips and contains no token or raw identity fields", () => {
  const record = recordFor()
  const serialized = serializeProvenanceRecord(record)
  const text = JSON.stringify(serialized)

  for (const secret of [ACCESS, REFRESH, ACCOUNT, CLIENT, SCOPE]) {
    assert.equal(text.includes(secret), false, `record leaked ${secret}`)
  }
  for (const forbidden of ["access", "refresh", "accountID", "clientID", "scopes", "metadata", "token"]) {
    assert.equal(text.includes(`"${forbidden}"`), false, `record exposes ${forbidden}`)
  }

  const reparsed = readProvenanceRecord(JSON.parse(text))
  assert.deepEqual(reparsed, record)
  assert.deepEqual(readProvenanceRecord(text), record)
})

test("record creation refuses a missing anchor, missing identity or portable history", () => {
  const history = realContinuation("chatgpt-browser")
  const assistantID = "msg_1da123e0e001_chatgpt-browser"

  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [],
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: ["msg_missing"],
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: ["msg_1da123cc1001_chatgpt-browser"],
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: targetIdentity(target("chatgpt-browser")),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [assistantID],
        messages: history,
      }),
    "provenance_identity_missing",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [assistantID],
        messages: portableHistory(),
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget(),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [assistantID],
        messages: history,
        trusted: true,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      createProvenanceRecord({
        target: { ...boundTarget(), accountID: ACCOUNT },
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [assistantID],
        messages: history,
      }),
    "provenance_invalid",
  )
})

test("reading an untrusted record fails closed on unknown, secret or malformed fields", () => {
  const record = serializeProvenanceRecord(recordFor())
  for (const [field, value] of [
    ["accessToken", ACCESS],
    ["refresh", REFRESH],
    ["accountID", ACCOUNT],
    ["clientID", CLIENT],
    ["scopes", [SCOPE]],
    ["metadata", { anything: true }],
    ["trusted", true],
  ]) {
    expectCode(() => readProvenanceRecord({ ...record, [field]: value }), "provenance_invalid")
  }
  expectCode(() => readProvenanceRecord({ ...record, version: 2 }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, kind: "other" }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, digest: "A".repeat(64) }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, digest: "a".repeat(63) }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, messageIDs: [] }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, messageIDs: [record.messageIDs[0], record.messageIDs[0]] }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, messageCount: 0 }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, messageCount: 1, messageIDs: [record.messageIDs[0], "msg_second"] }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, target: { ...record.target, backend: "openai-api" } }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, target: { ...record.target, identityDigest: "not-hex" } }), "provenance_invalid")
})

test("a matching record validates against the same frozen target, session, epoch and prefix", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)
  const result = validateProvenanceRecord(record, {
    target: boundTarget("chatgpt-browser"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    messages: history,
  })
  assert.equal(result.prefixLength, history.length)
  assert.deepEqual(result.record, record)
  assert.equal(Object.isFrozen(result), true)

  // Appending later turns does not invalidate the covered prefix.
  const extended = [...structuredClone(history), { id: "msg_later_user", role: "user", content: [{ type: "text", text: "later" }] }]
  assert.doesNotThrow(() =>
    validateProvenanceRecord(record, {
      target: boundTarget("chatgpt-browser"),
      sessionAffinity: SESSION_AFFINITY,
      hostEpoch: HOST_EPOCH,
      messages: extended,
    }),
  )
})

test("target, credential identity, session and host epoch changes are rejected", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)
  const expectation = {
    target: boundTarget("chatgpt-browser"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    messages: history,
  }

  expectCode(
    () => validateProvenanceRecord(record, { ...expectation, target: boundTarget("chatgpt-headless") }),
    "provenance_target_mismatch",
  )
  expectCode(
    () => validateProvenanceRecord(record, { ...expectation, target: { ...expectation.target, model: "gpt-6.1-sol" } }),
    "provenance_target_mismatch",
  )
  expectCode(
    () =>
      validateProvenanceRecord(record, {
        ...expectation,
        target: { ...expectation.target, connectionID: "cred_other" },
      }),
    "provenance_identity_mismatch",
  )
  expectCode(
    () =>
      validateProvenanceRecord(record, {
        ...expectation,
        target: {
          ...expectation.target,
          identityDigest: credentialIdentityDigest(credential("chatgpt-browser", { metadata: { accountID: "other-account" } })),
        },
      }),
    "provenance_identity_mismatch",
  )
  expectCode(
    () => validateProvenanceRecord(record, { ...expectation, sessionAffinity: "ses_other" }),
    "provenance_session_mismatch",
  )
  expectCode(
    () => validateProvenanceRecord(record, { ...expectation, hostEpoch: "epoch-other" }),
    "provenance_epoch_mismatch",
  )
  expectCode(
    () => validateProvenanceRecord(record, { ...expectation, trusted: true }),
    "provenance_invalid",
  )
})

test("tampered messages, changed phase/encrypted values and truncated prefixes are rejected", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)
  const expectation = {
    target: boundTarget("chatgpt-browser"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
  }

  const changedText = structuredClone(history)
  changedText[1].content[1].text = "changed"
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: changedText }), "history_tampered")

  const changedPhase = structuredClone(history)
  changedPhase[1].content[1].providerMetadata.openai.phase = "final_answer"
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: changedPhase }), "history_tampered")

  const changedEncrypted = structuredClone(history)
  changedEncrypted[1].content[0].providerMetadata.openai.reasoningEncryptedContent = "enc-other"
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: changedEncrypted }), "history_tampered")

  const changedMessageID = structuredClone(history)
  changedMessageID[3].id = "msg_other"
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: changedMessageID }), "history_tampered")

  const truncated = structuredClone(history).slice(0, 2)
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: truncated }), "history_tampered")

  const inserted = structuredClone(history)
  inserted.splice(1, 0, { id: "msg_inserted", role: "user", content: [{ type: "text", text: "inserted" }] })
  expectCode(() => validateProvenanceRecord(record, { ...expectation, messages: inserted }), "history_tampered")
})

test("bound history requires provenance and never replays across target, session or epoch", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)

  assert.equal(
    assertHistoryCompatible(history, {
      target: boundTarget("chatgpt-browser"),
      sessionAffinity: SESSION_AFFINITY,
      hostEpoch: HOST_EPOCH,
      source: record,
    }),
    "same_target",
  )

  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
      }),
    "provenance_missing",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-headless"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_target_mismatch",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: { ...boundTarget("chatgpt-browser"), model: "gpt-6.1-sol" },
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_target_mismatch",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: { ...boundTarget("chatgpt-browser"), connectionID: "cred_other" },
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_identity_mismatch",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: "ses_other",
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_session_mismatch",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: "epoch-other",
        source: record,
      }),
    "provenance_epoch_mismatch",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
        trusted: true,
      }),
    "invalid_context",
  )
})

test("API targets reject phase and all provider state but accept pure portable history", () => {
  const history = realContinuation("chatgpt-browser")
  const apiTarget = targetIdentity({
    kind: "api",
    endpoint: "modelrouter-managed/responses",
    provider: "router",
    model: "gpt-5.6-luna",
    configRevision: "rev-1",
  })

  expectIncompatible(() => assertHistoryCompatible(history, { target: apiTarget }), "api_target_phase")

  const phaseNullOnly = phaseOnlyHistory()
  phaseNullOnly[0].content[0].providerMetadata.openai.phase = null
  expectIncompatible(() => assertHistoryCompatible(phaseNullOnly, { target: apiTarget }), "api_target_phase")

  const reasoningOnly = [
    {
      id: "msg_reasoning_only",
      role: "assistant",
      content: [
        {
          type: "reasoning",
          text: "summary",
          providerMetadata: { openai: { itemId: "rs_1", reasoningEncryptedContent: "enc" } },
        },
        { type: "text", text: "answer" },
      ],
    },
  ]
  expectIncompatible(() => assertHistoryCompatible(reasoningOnly, { target: apiTarget }), "api_target_reasoning")

  assert.equal(assertHistoryCompatible(portableHistory(), { target: apiTarget }), "portable")
})

test("pure portable history crosses targets without provenance, but deleting bound state cannot bypass it", () => {
  const portable = portableHistory()
  assert.equal(
    assertHistoryCompatible(portable, {
      target: boundTarget("chatgpt-headless"),
    }),
    "portable",
  )
  assert.equal(
    assertHistoryCompatible(portable, {
      target: targetIdentity({
        kind: "api",
        endpoint: "modelrouter-managed/responses",
        provider: "router",
        model: "gpt-5.6-sol",
        configRevision: "rev-1",
      }),
    }),
    "portable",
  )

  const phaseOnly = phaseOnlyHistory()
  const record = createProvenanceRecord({
    target: boundTarget("chatgpt-browser"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    responseID: "resp_phase_only",
    messageIDs: ["msg_phase_only"],
    messages: phaseOnly,
  })
  const withoutPhase = structuredClone(phaseOnly)
  delete withoutPhase[0].content[0].providerMetadata.openai.phase

  // The current history looks portable, but the persisted record proves the
  // message originally carried bound state. Removing it is tampering.
  expectIncompatible(
    () =>
      assertHistoryCompatible(withoutPhase, {
        target: boundTarget("chatgpt-headless"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "history_tampered",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(withoutPhase, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "history_tampered",
  )
})

test("changing one field of the history is rejected by the compatibility gate", () => {
  const history = realContinuation("chatgpt-token-sharing")
  const record = recordFor("chatgpt-token-sharing", history)
  const targetIdentityValue = boundTarget("chatgpt-token-sharing")

  const tampered = structuredClone(history)
  tampered[3].content[1].providerMetadata.openai.phase = "commentary"
  expectIncompatible(
    () =>
      assertHistoryCompatible(tampered, {
        target: targetIdentityValue,
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "history_tampered",
  )
})

test("credential identity digests are stable per method and change with account identity", () => {
  const a = credentialIdentityDigest(credential("chatgpt-browser"))
  const b = credentialIdentityDigest(credential("chatgpt-browser"))
  assert.equal(a, b)
  assert.match(a, /^[0-9a-f]{64}$/)
  assert.notEqual(a, credentialIdentityDigest(credential("chatgpt-browser", { metadata: { accountID: "other" } })))
  assert.notEqual(a, credentialIdentityDigest(credential("chatgpt-browser", { access: "other-access" })))
  assert.notEqual(a, credentialIdentityDigest(credential("chatgpt-browser", { refresh: "other-refresh" })))
  assert.notEqual(a, credentialIdentityDigest(credential("chatgpt-token-sharing")))
  assert.notEqual(
    credentialIdentityDigest(credential("chatgpt-token-sharing")),
    credentialIdentityDigest(credential("chatgpt-token-sharing", { metadata: { clientID: "other", scopes: [SCOPE] } })),
  )
  assert.notEqual(
    credentialIdentityDigest(credential("chatgpt-token-sharing")),
    credentialIdentityDigest(credential("chatgpt-token-sharing", { access: "other-access" })),
  )
  const codex = credentialIdentity(credential("chatgpt-browser"))
  assert.equal(codex.methodID, "chatgpt-browser")
  assert.equal(codex.accountID, ACCOUNT)
  assert.match(codex.generation, /^[0-9a-f]{64}$/)
})

test("same connection ref with a refreshed or replaced grant cannot replay old bound history", () => {
  const history = realContinuation("chatgpt-token-sharing")
  const record = createProvenanceRecord({
    target: boundTarget("chatgpt-token-sharing"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    messages: history,
    messageIDs: ["msg_1da123dc6001_chatgpt-token-sharing"],
  })
  const refreshedTarget = boundTarget("chatgpt-token-sharing", {
    identityDigest: credentialIdentityDigest(
      credential("chatgpt-token-sharing", { access: "refreshed-access-token" }),
    ),
  })
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: refreshedTarget,
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_identity_mismatch",
  )

  const replacedTarget = boundTarget("chatgpt-token-sharing", {
    identityDigest: credentialIdentityDigest(
      credential("chatgpt-token-sharing", {
        access: "other-account-access",
        refresh: "other-account-refresh",
      }),
    ),
  })
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: replacedTarget,
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "provenance_identity_mismatch",
  )

  // Pure portable history has no bound state and still crosses targets.
  const portable = [
    { id: "msg_user_portable", role: "user", content: [{ type: "text", text: "hello" }] },
    { id: "msg_assistant_portable", role: "assistant", content: [{ type: "text", text: "hi" }] },
  ]
  assert.equal(
    assertHistoryCompatible(portable, {
      target: replacedTarget,
      sessionAffinity: SESSION_AFFINITY,
      hostEpoch: HOST_EPOCH,
    }),
    "portable",
  )
})

test("provenance records are subscription-only and an invalid target is an incompatible context", () => {
  const history = realContinuation("chatgpt-browser")
  const apiTarget = targetIdentity({
    kind: "api",
    endpoint: "modelrouter-managed/responses",
    provider: "router",
    model: "gpt-5.6-luna",
    configRevision: "rev-1",
  })
  const assistantID = "msg_1da123e0e001_chatgpt-browser"

  expectCode(
    () =>
      createProvenanceRecord({
        target: apiTarget,
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messageIDs: [assistantID],
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () =>
      readProvenanceRecord({
        ...serializeProvenanceRecord(recordFor()),
        target: apiTarget,
      }),
    "provenance_invalid",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: {
          kind: "subscription",
          methodID: "chatgpt-unknown",
          model: "gpt-5.6-luna",
          backend: "codex",
          connectionID: CONNECTION_ID,
          identityDigest: "a".repeat(64),
        },
      }),
    "invalid_target",
  )
})

test("every bound message must be covered by a validated record", () => {
  const history = realContinuation("chatgpt-browser")
  const firstRecord = createProvenanceRecord({
    target: boundTarget("chatgpt-browser"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    responseID: "resp_chatgpt-browser_1",
    messageIDs: ["msg_1da123dc6001_chatgpt-browser"],
    messages: history.slice(0, 3),
  })
  const fullRecord = recordFor("chatgpt-browser", history)

  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        sources: [firstRecord],
      }),
    "provenance_missing",
  )

  assert.equal(
    assertHistoryCompatible(history, {
      target: boundTarget("chatgpt-browser"),
      sessionAffinity: SESSION_AFFINITY,
      hostEpoch: HOST_EPOCH,
      sources: [firstRecord, fullRecord],
    }),
    "same_target",
  )

  const wrongTargetRecord = createProvenanceRecord({
    target: boundTarget("chatgpt-headless"),
    sessionAffinity: SESSION_AFFINITY,
    hostEpoch: HOST_EPOCH,
    responseID: "resp_chatgpt-headless_2",
    messageIDs: ["msg_1da123e0e001_chatgpt-browser"],
    messages: history,
  })
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        sources: [firstRecord, wrongTargetRecord],
      }),
    "provenance_target_mismatch",
  )
})

test("missing context and forged anchors fail closed", () => {
  const history = realContinuation("chatgpt-browser")
  const record = recordFor("chatgpt-browser", history)

  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: targetIdentity(target("chatgpt-browser")),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        source: record,
      }),
    "credential_identity_missing",
  )
  expectIncompatible(
    () =>
      assertHistoryCompatible(history, {
        target: boundTarget("chatgpt-browser"),
        source: record,
      }),
    "provenance_context_missing",
  )

  expectCode(
    () =>
      createProvenanceRecord({
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        responseID: "",
        messageIDs: ["msg_1da123e0e001_chatgpt-browser"],
        messages: history,
      }),
    "provenance_invalid",
  )
  expectCode(
    () => readProvenanceRecord({ ...serializeProvenanceRecord(record), responseID: "" }),
    "provenance_invalid",
  )

  const forged = {
    ...serializeProvenanceRecord(record),
    messageIDs: ["msg_1da123cc1001_chatgpt-browser"],
  }
  expectCode(
    () =>
      validateProvenanceRecord(forged, {
        target: boundTarget("chatgpt-browser"),
        sessionAffinity: SESSION_AFFINITY,
        hostEpoch: HOST_EPOCH,
        messages: history,
      }),
    "history_tampered",
  )
})

test("malformed JSON, oversized text and unsafe tokens fail closed", () => {
  expectCode(() => readProvenanceRecord("{not json"), "provenance_invalid")
  expectCode(() => readProvenanceRecord("x".repeat(17 * 1024)), "provenance_invalid")

  const record = serializeProvenanceRecord(recordFor())
  expectCode(
    () => readProvenanceRecord({ ...record, sessionAffinity: "ses with space" }),
    "provenance_invalid",
  )
  expectCode(() => readProvenanceRecord({ ...record, hostEpoch: "epoch\t" }), "provenance_invalid")
  expectCode(() => readProvenanceRecord({ ...record, messageIDs: ["bad id"] }), "provenance_invalid")
})

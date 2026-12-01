import assert from "node:assert/strict"
import { test } from "node:test"
import { createManagedModel } from "./provider-core.mjs"
import { clearBindings, registerBinding } from "./registry.mjs"
import { projectHistory } from "./portable.mjs"
import { credentialIdentityDigest } from "./provenance.mjs"
import { targetIdentity } from "./profiles.mjs"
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
const HANDLE = "handle_123456789012345678901234"
const CAP = "A".repeat(43)

function host() {
  return {
    Effect: { suspend: (fn) => fn() },
    Auth: { none: "none" },
    Endpoint: { path: (path, input) => ({ path, baseURL: input.baseURL }) },
    OpenAIResponses: { protocol: "responses", PATH: "/responses", httpTransport: "http" },
    Route: {
      make: (input) => ({
        ...input,
        model: ({ id }) => ({ id }),
        body: {
          from: (request) => ({ lowered: request }),
        },
      }),
    },
    LanguageModel: { update: (model, update) => ({ ...model, ...update }) },
  }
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

function target(kind = "subscription") {
  if (kind === "api")
    return targetIdentity({
      kind: "api",
      endpoint: "modelresponses",
      provider: "router",
      model: "gpt-5.6-luna",
      configRevision: "c".repeat(64),
    })
  return {
    ...targetIdentity({
      kind: "subscription",
      integrationID: "openai",
      connection: { type: "credential", id: "cred_provider", label: "Account A", method: "oauth" },
      methodID: "chatgpt-browser",
      model: "gpt-5.6-luna",
      metadata: { accountID: "account-a" },
    }),
    identityDigest: credentialIdentityDigest(credential()),
  }
}

function rawHistory() {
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
        { type: "text", text: "answer", providerMetadata: { openai: { itemId: "msg_1", phase: "final_answer" } } },
      ],
    },
  ]
}

function binding(messages, options = {}) {
  const kind = options.kind ?? "subscription"
  const historyTarget = target(kind)
  const projection = projectHistory(messages, {
    trustedAssistantIDs: options.trustedAssistantIDs ?? [],
    retainNative: kind === "subscription",
  })
  return {
    handle: HANDLE,
    sessionID: "ses_1",
    humanRoot: "msg_user",
    affinity: "ses_parent",
    bridgeEpoch: EPOCH,
    scope: SCOPE,
    state: "active",
    claim: { bindingID: "binding_1", selectionRevision: "3" },
    target: kind === "api"
      ? { kind: "api", endpoint: "modelresponses", provider: "router", model: "gpt-5.6-luna", configRevision: "c".repeat(64) }
      : { kind: "subscription", connectionRef: "cred_provider", model: "gpt-5.6-luna" },
    historyTarget,
    credential: kind === "api" ? undefined : { target: historyTarget, identityDigest: historyTarget.identityDigest },
    activeRequestID: "request_1234567890",
    projection: {
      version: 1,
      handle: HANDLE,
      bindingID: "binding_1",
      selectionRevision: "3",
      sessionID: "ses_1",
      humanRoot: "msg_user",
      hostEpoch: EPOCH,
      target: historyTarget,
      rawDigest: projection.rawDigest,
      digest: projection.digest,
      projectedMessageCount: projection.messages.length,
      trustedAssistantIDs: projection.trustedAssistantIDs,
      materializedAssistantIDs: projection.materializedAssistantIDs,
      omittedReasoningParts: projection.omittedReasoningParts,
    },
    projectedMessages: projection.messages,
  }
}

function model(settings = {}) {
  return createManagedModel(host(), "modelresponses", {
    baseURL: "http://127.0.0.1:19001/v1",
    scope: {
      scope_id: SCOPE.scopeID,
      instance_id: SCOPE.instanceID,
      location: SCOPE.location,
      epoch: SCOPE.epoch,
    },
    capability: CAP,
    include: [],
    ...settings,
  })
}

function options(handle = HANDLE, epoch = EPOCH) {
  return { managedBinding: { handle, epoch } }
}

test("managed route is explicit, loopback and strips the internal binding option", () => {
  clearBindings()
  const messages = rawHistory()
  const b = binding(messages)
  registerBinding(b)
  const value = model()
  assert.equal(value.route.provider, "modelrouter-managed")
  assert.equal(value.route.endpoint.baseURL, "http://127.0.0.1:19001/v1")
  assert.equal(value.route.auth, "none")
  assert.deepEqual(value.route.options?.providerOptions, { store: false, include: [] })
  const request = { messages: b.projectedMessages, providerOptions: options() }
  const result = value.route.body.from(request)
  assert.equal(result.lowered.providerOptions?.managedBinding, undefined)
  const headers = value.route.headers({ request })
  assert.equal(headers[BRIDGE_AUTH_HEADER], CAP)
  assert.equal(headers[BRIDGE_BINDING_HEADER], HANDLE)
  assert.equal(headers[BRIDGE_REQUEST_HEADER], b.activeRequestID)
  assert.match(headers[BRIDGE_SCOPE_HEADER], /^[A-Za-z0-9_-]+$/)
})

test("the provider gate requires the exact actual-context projection", () => {
  clearBindings()
  const messages = rawHistory()
  const b = binding(messages)
  registerBinding(b)
  const value = model()

  // The raw history is not the projection: its native state was stripped.
  assert.throws(
    () => value.route.body.from({ messages, providerOptions: options() }),
    (error) => error.code === "history_tampered",
  )

  const tampered = structuredClone(b.projectedMessages)
  tampered[1].content[0].text = "changed"
  assert.throws(
    () => value.route.body.from({ messages: tampered, providerOptions: options() }),
    (error) => error.code === "history_tampered",
  )

  assert.throws(
    () => value.route.body.from({ messages: b.projectedMessages, providerOptions: {} }),
    /binding option is missing/,
  )
  assert.throws(
    () => value.route.body.from({ messages: b.projectedMessages, providerOptions: options(HANDLE, "C".repeat(43)) }),
    /epoch changed/,
  )
  assert.throws(
    () =>
      value.route.body.from({
        messages: b.projectedMessages,
        providerOptions: { ...options(), managedHistory: { trusted: true } },
      }),
    /not caller-supplied/,
  )
  assert.throws(
    () =>
      value.route.body.from({
        messages: b.projectedMessages,
        providerOptions: { managedBinding: { handle: HANDLE, epoch: EPOCH, trusted: true } },
      }),
    /not opaque/,
  )
})

test("a missing projection, wrong root, target or binding identity fail closed", () => {
  clearBindings()
  const messages = rawHistory()
  const b = binding(messages)
  registerBinding(b)
  const value = model()
  const request = { messages: b.projectedMessages, providerOptions: options() }

  const missing = { ...b, projection: undefined }
  registerBinding(missing)
  assert.throws(() => value.route.body.from(request), (error) => error.code === "history_projection_missing")

  registerBinding(b)
  const wrongRoot = { ...b, humanRoot: "msg_other" }
  registerBinding(wrongRoot)
  assert.throws(() => value.route.body.from(request), /root changed/)

  registerBinding(b)
  const wrongTarget = { ...b, credential: { ...b.credential, target: { ...b.historyTarget, model: "gpt-5.6-sol" } } }
  registerBinding(wrongTarget)
  assert.throws(() => value.route.body.from(request), /target changed/)

  registerBinding(b)
  const wrongBinding = { ...b, claim: { ...b.claim, bindingID: "binding_2" } }
  registerBinding(wrongBinding)
  assert.throws(() => value.route.body.from(request), /binding identity changed/)
})

test("same-target trusted native state is retained; an API target projects it away", () => {
  clearBindings()
  const messages = rawHistory()
  const trusted = binding(messages, { trustedAssistantIDs: ["msg_asst"] })
  registerBinding(trusted)
  const retained = model().route.body.from({ messages: trusted.projectedMessages, providerOptions: options() })
  assert.equal(retained.lowered.messages[1].content[0].providerMetadata.openai.reasoningEncryptedContent, "enc")
  assert.equal(retained.lowered.messages[1].content[1].providerMetadata.openai.itemId, "msg_1")

  clearBindings()
  const api = binding(messages, { kind: "api", trustedAssistantIDs: [] })
  registerBinding(api)
  const projected = model().route.body.from({ messages: api.projectedMessages, providerOptions: options() })
  const assistant = projected.lowered.messages[1]
  assert.equal(assistant.providerMetadata, undefined)
  assert.equal(assistant.content[0].type, "text")
  assert.match(assistant.content[0].text, /^\u3010\u5386\u53f2 reasoning\/summary\uff08\u539f\u6587\uff09\u3011\nreason\n\u3010\u5386\u53f2 reasoning\/summary \u7ed3\u675f\u3011$/)
  assert.equal(assistant.content[1].text, "answer")
})

test("missing binding and unsafe settings fail closed", () => {
  clearBindings()
  const value = model()
  assert.throws(
    () => value.route.body.from({ messages: [], providerOptions: {} }),
    /binding option is missing/,
  )
  assert.throws(() => model({ baseURL: "https://127.0.0.1:19001/v1" }), /loopback HTTP/)
  assert.throws(() => model({ baseURL: "http://127.0.0.1:80/v1" }), /port is invalid/)
  assert.throws(() => model({ baseURL: "http://127.0.0.1:19001/v2" }), /must end at \/v1/)
  assert.throws(() => model({ include: ["x"] }), /include must be empty/)
  assert.throws(
    () => model({ scope: { scope_id: "bad", instance_id: "i", location: "/tmp/x", epoch: "1" } }),
    /scope is invalid/,
  )
})

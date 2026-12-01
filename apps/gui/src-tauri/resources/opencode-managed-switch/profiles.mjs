/**
 * Method and request policy for the three OpenAI OAuth methods used by the
 * managed OpenCode switch.
 *
 * The values are the OpenCode 2.4.x policy, not a new interpretation:
 *
 * - packages/core/src/plugin/provider/chatgpt.ts: `chatgpt-token-sharing`,
 *   `https://api.openai.com/v1`, the fallback model allow-list, and the
 *   session-id/thread-id/x-client-request-id request headers.
 * - packages/core/src/plugin/provider/openai.ts: `chatgpt-browser` and
 *   `chatgpt-headless`, `https://chatgpt.com/backend-api/codex`, the
 *   gpt-5.6 exclusion plus the major/minor gate, and the originator/
 *   x-codex-beta-features/chatgpt-account-id headers.
 * - packages/ai/src/protocols/openai-responses.ts and open-responses.ts:
 *   `/responses`, HTTP SSE (`stream: true`), `store: false`, reasoning
 *   summary/effort, and the Responses input item vocabulary.
 * - packages/schema/src/connection.ts and credential.ts: the public
 *   ConnectionInfo and OAuth credential shapes.
 *
 * This module never sends a request. It validates a frozen target and
 * resolved credential, maps an already-lowered Responses body, and exposes a
 * metadata-free method capability for host/UI filtering. Unknown methods,
 * models, URLs, transports and request forms fail closed; there is no default.
 */

import { createHash } from "node:crypto"

export const METHODS = Object.freeze(["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless"])

export const SUBSCRIPTION_ENDPOINTS = Object.freeze({
  "chatgpt-token-sharing": "https://api.openai.com/v1/responses",
  "chatgpt-browser": "https://chatgpt.com/backend-api/codex/responses",
  "chatgpt-headless": "https://chatgpt.com/backend-api/codex/responses",
})

export class ManagedSwitchError extends Error {
  constructor(code, message, options = {}) {
    super(message)
    this.name = "ManagedSwitchError"
    this.code = code
    if (options.reason !== undefined) this.reason = options.reason
  }
}

export function fail(code, message, options) {
  throw new ManagedSwitchError(code, message, options)
}

export function isMethod(value) {
  return typeof value === "string" && METHODS.includes(value)
}

const TOKEN_SHARING_MODELS = new Set([
  "gpt-5.6-luna",
  "gpt-5.6-luna-fast",
  "gpt-5.6-sol",
  "gpt-5.6-sol-fast",
  "gpt-5.6-terra",
  "gpt-5.6-terra-fast",
  "gpt-6-astra",
  "gpt-6-astra-fast",
  "gpt-6-luna",
  "gpt-6-luna-fast",
  "gpt-6-sol",
  "gpt-6-sol-fast",
  "gpt-6.1-sol",
  "gpt-6.1-sol-fast",
  "gpt-6.1-terra",
  "gpt-6.1-terra-fast",
  "gpt-6.2-astra",
  "gpt-6.2-astra-fast",
  "gpt-6.2-sol",
  "gpt-6.2-sol-fast",
])

const CODEX_DISALLOWED = new Set(["gpt-5.6"])

const METHOD_POLICY = Object.freeze({
  "chatgpt-token-sharing": Object.freeze({
    backend: "openai-api",
    origin: "https://api.openai.com",
    path: "/v1/responses",
    endpoint: "https://api.openai.com/v1/responses",
    transport: "http",
    supports: Object.freeze({
      streaming: true,
      background: false,
      websocket: false,
      reasoningSummary: true,
      encryptedReasoning: true,
      phases: true,
      maxOutputTokens: true,
      accountIdentityHeader: false,
    }),
    modelPolicy: Object.freeze({ kind: "allowlist" }),
  }),
  "chatgpt-browser": Object.freeze({
    backend: "codex",
    origin: "https://chatgpt.com",
    path: "/backend-api/codex/responses",
    endpoint: "https://chatgpt.com/backend-api/codex/responses",
    transport: "http",
    supports: Object.freeze({
      streaming: true,
      background: false,
      websocket: false,
      reasoningSummary: true,
      encryptedReasoning: true,
      phases: true,
      maxOutputTokens: false,
      accountIdentityHeader: true,
    }),
    modelPolicy: Object.freeze({ kind: "codex-gate" }),
  }),
  "chatgpt-headless": Object.freeze({
    backend: "codex",
    origin: "https://chatgpt.com",
    path: "/backend-api/codex/responses",
    endpoint: "https://chatgpt.com/backend-api/codex/responses",
    transport: "http",
    supports: Object.freeze({
      streaming: true,
      background: false,
      websocket: false,
      reasoningSummary: true,
      encryptedReasoning: true,
      phases: true,
      maxOutputTokens: false,
      accountIdentityHeader: true,
    }),
    modelPolicy: Object.freeze({ kind: "codex-gate" }),
  }),
})

/**
 * Metadata-free method capability. It deliberately contains no credential
 * value, account/client/scope value, raw target metadata or header value.
 */
export function methodCapability(methodID) {
  if (!isMethod(methodID))
    fail("profile_unknown_method", `method ${JSON.stringify(String(methodID))} is not a supported OpenAI method`)
  const policy = METHOD_POLICY[methodID]
  return Object.freeze({
    methodID,
    backend: policy.backend,
    origin: policy.origin,
    path: policy.path,
    endpoint: policy.endpoint,
    transport: policy.transport,
    supports: Object.freeze({ ...policy.supports }),
    modelPolicy: Object.freeze({ ...policy.modelPolicy }),
  })
}

export function methodCapabilities() {
  return Object.freeze(METHODS.map(methodCapability))
}

/**
 * Safe model profiles for a method. This is the fixed source fallback policy,
 * not account discovery: it never resolves a credential and never performs a
 * provider request. Callers must still validate a selected model with
 * `assertModelAllowed`.
 */
export function methodModels(methodID) {
  if (!isMethod(methodID))
    fail("profile_unknown_method", `method ${JSON.stringify(String(methodID))} is not a supported OpenAI method`)
  const ids =
    methodID === "chatgpt-token-sharing"
      ? [...TOKEN_SHARING_MODELS].sort()
      : [
          "gpt-5.6-luna",
          "gpt-5.6-luna-fast",
          "gpt-5.6-sol",
          "gpt-5.6-sol-fast",
          "gpt-5.6-terra",
          "gpt-5.6-terra-fast",
          "gpt-6-astra",
          "gpt-6-astra-fast",
          "gpt-6-luna",
          "gpt-6-luna-fast",
          "gpt-6-sol",
          "gpt-6-sol-fast",
          "gpt-6.1-sol",
          "gpt-6.1-sol-fast",
          "gpt-6.1-terra",
          "gpt-6.1-terra-fast",
          "gpt-6.2-astra",
          "gpt-6.2-astra-fast",
          "gpt-6.2-sol",
          "gpt-6.2-sol-fast",
        ]
  return Object.freeze(
    ids.map((id) =>
      Object.freeze({
        id,
        label: id,
        capabilities: Object.freeze(["tools", "text"]),
      }),
    ),
  )
}

/**
 * The safe profile filter. It validates that the target names a supported
 * method and, when a credential is supplied, that the credential belongs to
 * the same method. It returns only the method capability; target/credential
 * metadata never leaves this function.
 */
export function filterProfile(target, credential) {
  const record = assertRecord(target, "target")
  assertOnlyKeys(record, TARGET_KEYS, "target")
  if (record.kind !== "subscription") fail("profile_invalid", "target.kind must be subscription")
  if (record.integrationID !== "openai") fail("profile_invalid", "target.integrationID must be openai")
  if (!isMethod(record.methodID))
    fail("profile_unknown_method", `target.methodID ${JSON.stringify(String(record.methodID))} is not supported`)
  const model = requiredString(record.model, "target.model", 256)
  assertModelAllowed(record.methodID, model)
  if (credential !== undefined) {
    const value = assertRecord(credential, "credential")
    if (value.type !== "oauth") fail("profile_invalid", "credential must be an OAuth credential")
    if (!isMethod(value.methodID)) fail("profile_unknown_method", "credential.methodID is not supported")
    if (value.methodID !== record.methodID)
      fail("profile_credential_mismatch", "credential.methodID does not match the frozen target method")
  }
  return methodCapability(record.methodID)
}

/** Resolve a frozen subscription or API target into a metadata-free identity. */
export function targetIdentity(target) {
  const record = assertRecord(target, "target")
  if (record.kind === "api") {
    assertOnlyKeys(record, API_TARGET_KEYS, "target")
    return normalizeTargetIdentity({
      kind: "api",
      endpoint: record.endpoint,
      provider: record.provider,
      model: record.model,
      configRevision: record.configRevision,
      backend: "api-router",
    })
  }
  if (record.kind !== "subscription") fail("profile_invalid", "target.kind is unknown")
  const validated = validateSubscriptionTarget(record)
  return normalizeTargetIdentity({
    kind: "subscription",
    methodID: validated.methodID,
    model: validated.model,
    backend: METHOD_POLICY[validated.methodID].backend,
    connectionID: validated.connectionID,
  })
}

/**
 * Validate and freeze a persisted/private target identity. `identityDigest` is
 * a digest of the method-specific credential identity, never the raw value.
 */
export function normalizeTargetIdentity(value, options = {}) {
  assertOnlyKeys(options, OPTION_KEYS, "options")
  if (options.requireIdentityDigest !== undefined && typeof options.requireIdentityDigest !== "boolean")
    fail("profile_invalid", "options.requireIdentityDigest must be a boolean")
  const record = assertRecord(value, "target identity")

  if (record.kind === "subscription") {
    assertOnlyKeys(record, SUBSCRIPTION_IDENTITY_KEYS, "target identity")
    if (!isMethod(record.methodID))
      fail("profile_unknown_method", `target identity method ${JSON.stringify(String(record.methodID))} is not supported`)
    const methodID = record.methodID
    const model = requiredString(record.model, "target identity.model", 256)
    assertModelAllowed(methodID, model)
    const backend = requiredString(record.backend, "target identity.backend", 64)
    if (backend !== METHOD_POLICY[methodID].backend)
      fail("profile_invalid", "target identity.backend does not match the method policy")
    const connectionID = requiredString(record.connectionID, "target identity.connectionID", 256)
    assertHeaderSafe(connectionID, "target identity.connectionID")
    const identity = { kind: "subscription", methodID, model, backend, connectionID }
    if (record.identityDigest !== undefined) identity.identityDigest = digestValue(record.identityDigest, "target identity.identityDigest")
    if (options.requireIdentityDigest === true && identity.identityDigest === undefined)
      fail("profile_identity_missing", "target identity requires a credential identity digest")
    return Object.freeze(identity)
  }

  if (record.kind === "api") {
    assertOnlyKeys(record, API_IDENTITY_KEYS, "target identity")
    const endpoint = requiredString(record.endpoint, "target identity.endpoint", 256)
    assertHeaderSafe(endpoint, "target identity.endpoint")
    const provider = requiredString(record.provider, "target identity.provider", 64)
    if (!/^[a-z0-9][a-z0-9._-]{0,63}$/.test(provider))
      fail("profile_invalid", "target identity.provider is invalid")
    const model = requiredString(record.model, "target identity.model", 256)
    assertHeaderSafe(model, "target identity.model")
    const configRevision = requiredString(record.configRevision, "target identity.configRevision", 128)
    assertHeaderSafe(configRevision, "target identity.configRevision")
    if (record.backend !== "api-router")
      fail("profile_invalid", "target identity.backend must be api-router for an API target")
    return Object.freeze({
      kind: "api",
      endpoint,
      provider,
      model,
      configRevision,
      backend: "api-router",
    })
  }

  fail("profile_invalid", "target identity.kind is unknown")
}

/**
 * Method-specific credential identity without the token/refresh values. Used
 * to derive a digest for private provenance records and to compare a resolved
 * credential with the frozen target metadata.
 *
 * The OpenCode 2.4.x contract has no trusted stable account ID for
 * token-sharing, and the Codex account ID is decoded from an unverified JWT
 * claim. A connection reference alone therefore cannot distinguish "same
 * account refreshed" from "same reference now holds another account". Every
 * identity carries a private generation fingerprint derived from the actual
 * access+refresh values. The fingerprint is a digest, never the raw token, and
 * it is only ever hashed again into the private provenance identity digest.
 */
export function credentialIdentity(credential) {
  const value = validateCredentialRecord(credential)
  const generation = credentialGeneration(value)
  if (value.methodID === "chatgpt-token-sharing") {
    const metadata = validateCredentialMetadata(value.methodID, value.metadata)
    return Object.freeze({
      methodID: value.methodID,
      clientID: metadata.clientID,
      scopes: Object.freeze([...(metadata.scopes ?? [])]),
      generation,
    })
  }
  const metadata = validateCredentialMetadata(value.methodID, value.metadata)
  return Object.freeze({
    methodID: value.methodID,
    accountID: metadata.accountID ?? null,
    generation,
  })
}

function credentialGeneration(credential) {
  return createHash("sha256")
    .update(
      JSON.stringify([
        "modelrouter-managed-credential-generation-v1",
        credential.methodID,
        credential.access,
        credential.refresh,
      ]),
    )
    .digest("hex")
}

/** Build the method-specific request profile from a frozen target and credential. */
export function buildProfile(target, credential, session) {
  const validatedTarget = validateSubscriptionTarget(target)
  const value = validateCredentialRecord(credential)
  if (value.methodID !== validatedTarget.methodID)
    fail("profile_credential_mismatch", "credential.methodID does not match the frozen target method")
  if (value.expires <= Date.now())
    fail("profile_credential_mismatch", "credential is expired or has an invalid expiry")

  const targetMetadata = validateTargetMetadata(validatedTarget.methodID, validatedTarget.metadata)
  const credentialMetadata = validateCredentialMetadata(value.methodID, value.metadata)
  let accountID

  if (validatedTarget.methodID === "chatgpt-token-sharing") {
    if (targetMetadata.clientID !== credentialMetadata.clientID)
      fail("profile_credential_mismatch", "credential client identity does not match the frozen target")
    if (targetMetadata.scopes !== undefined) {
      const credentialScopes = credentialMetadata.scopes ?? []
      if (
        targetMetadata.scopes.length !== credentialScopes.length ||
        targetMetadata.scopes.some((scope, index) => scope !== credentialScopes[index])
      )
        fail("profile_credential_mismatch", "credential scopes do not match the frozen target")
    }
  } else {
    if (targetMetadata.accountID !== credentialMetadata.accountID)
      fail("profile_credential_mismatch", "credential account identity does not match the frozen target")
    accountID = targetMetadata.accountID
  }

  const identity = validateSession(session)
  return Object.freeze({
    kind: "subscription",
    integrationID: "openai",
    connectionID: validatedTarget.connectionID,
    methodID: validatedTarget.methodID,
    model: validatedTarget.model,
    endpoint: SUBSCRIPTION_ENDPOINTS[validatedTarget.methodID],
    session: identity,
    accessToken: value.access,
    expires: value.expires,
    ...(accountID === undefined ? {} : { accountID }),
  })
}

/**
 * Map an already-lowered Responses body to the method-specific HTTP request.
 * Supported input items are validated and passed through unchanged: phase,
 * reasoning summary, encrypted_content and legal null values are preserved
 * exactly. Unsupported provider state and non-HTTP forms fail closed.
 */
export function mapRequest(profile, body) {
  const validated = validateProfile(profile)
  const record = assertRecord(body, "body")
  rejectUnsupportedBodyFields(record)
  assertOnlyKeys(record, BODY_KEYS, "body", "profile_unsupported_field")

  const bodyModel = requiredString(record.model, "body.model", 256)
  if (bodyModel !== validated.model) fail("profile_invalid", "body.model does not match the frozen target model")

  const instructions = mapInstructions(record)
  const input = mapInput(record.input)
  const stream = mapStream(record.stream)
  const store = mapStore(record.store)
  const tools = mapTools(record.tools)
  const toolChoice = mapToolChoice(record.tool_choice, tools !== undefined && tools.length > 0)
  const reasoning = mapReasoning(record.reasoning)
  const text = mapText(record.text)
  const include = mapInclude(record.include)
  const maxOutputTokens = mapOptionalPositiveNumber(record.max_output_tokens, "body.max_output_tokens")
  const temperature = mapOptionalFiniteNumber(record.temperature, "body.temperature")
  const topP = mapOptionalFiniteNumber(record.top_p, "body.top_p")
  const presencePenalty = mapOptionalFiniteNumber(record.presence_penalty, "body.presence_penalty")
  const frequencyPenalty = mapOptionalFiniteNumber(record.frequency_penalty, "body.frequency_penalty")
  const maxToolCalls = mapOptionalNonNegativeInteger(record.max_tool_calls, "body.max_tool_calls")
  const parallelToolCalls = mapOptionalBoolean(record.parallel_tool_calls, "body.parallel_tool_calls")
  const truncation = mapTruncation(record.truncation)
  const serviceTier = mapOptionalString(record.service_tier, "body.service_tier")

  const upstreamBody = {
    model: validated.model,
    input,
    stream,
    store,
  }
  if (instructions !== undefined) upstreamBody.instructions = instructions
  if (tools !== undefined) upstreamBody.tools = tools
  if (toolChoice !== undefined) upstreamBody.tool_choice = toolChoice
  if (maxOutputTokens !== undefined && validated.methodID === "chatgpt-token-sharing")
    upstreamBody.max_output_tokens = maxOutputTokens
  if (temperature !== undefined) upstreamBody.temperature = temperature
  if (topP !== undefined) upstreamBody.top_p = topP
  if (presencePenalty !== undefined) upstreamBody.presence_penalty = presencePenalty
  if (frequencyPenalty !== undefined) upstreamBody.frequency_penalty = frequencyPenalty
  if (maxToolCalls !== undefined) upstreamBody.max_tool_calls = maxToolCalls
  if (parallelToolCalls !== undefined) upstreamBody.parallel_tool_calls = parallelToolCalls
  if (truncation !== undefined) upstreamBody.truncation = truncation
  if (serviceTier !== undefined) upstreamBody.service_tier = serviceTier
  if (reasoning !== undefined) upstreamBody.reasoning = reasoning
  if (text !== undefined) upstreamBody.text = text
  if (include !== undefined) upstreamBody.include = include

  const headers = {
    authorization: `Bearer ${validated.accessToken}`,
    accept: "text/event-stream",
    "content-type": "application/json",
    // The fixed source plugins use SessionAffinity.get, never the human
    // message root. thread-id/x-client-request-id stay the session ID.
    "session-id": validated.session.affinity,
  }
  if (validated.methodID === "chatgpt-token-sharing") {
    headers["thread-id"] = validated.session.sessionID
    headers["x-client-request-id"] = validated.session.sessionID
  } else {
    headers.originator = "opencode"
    headers["x-codex-beta-features"] = "remote_compaction_v2"
    if (validated.accountID !== undefined) headers["chatgpt-account-id"] = validated.accountID
  }

  return {
    url: validated.endpoint,
    method: "POST",
    headers,
    body: upstreamBody,
  }
}

export function assertModelAllowed(methodID, model) {
  if (!isMethod(methodID))
    fail("profile_unknown_method", `method ${JSON.stringify(String(methodID))} is not a supported OpenAI method`)
  const value = requiredString(model, "model", 256)
  if (methodID === "chatgpt-token-sharing") {
    if (!TOKEN_SHARING_MODELS.has(value))
      fail("profile_model_not_allowed", `model ${JSON.stringify(value)} is not in the token-sharing allow-list`)
    return
  }
  if (CODEX_DISALLOWED.has(value))
    fail("profile_model_not_allowed", `model ${JSON.stringify(value)} is not available on Codex`)
  const match = /^gpt-(\d+)(?:\.(\d+))?/.exec(value)
  const major = Number(match?.[1])
  const minor = Number(match?.[2] ?? 0)
  if (!match || !(major > 5 || (major === 5 && minor > 5)))
    fail("profile_model_not_allowed", `model ${JSON.stringify(value)} does not satisfy the Codex model gate`)
}

function validateSubscriptionTarget(target) {
  const record = assertRecord(target, "target")
  assertOnlyKeys(record, TARGET_KEYS, "target")
  if (record.kind !== "subscription") fail("profile_invalid", "target.kind must be subscription")
  if (record.integrationID !== "openai") fail("profile_invalid", "target.integrationID must be openai")
  if (!isMethod(record.methodID))
    fail("profile_unknown_method", `target.methodID ${JSON.stringify(String(record.methodID))} is not supported`)
  const methodID = record.methodID
  const model = requiredString(record.model, "target.model", 256)
  assertModelAllowed(methodID, model)
  const connection = validateConnection(record.connection)
  const metadata = assertRecord(record.metadata, "target.metadata")
  validateTargetMetadata(methodID, metadata)
  return { methodID, model, connectionID: connection.id, metadata }
}

function validateProfile(profile) {
  const record = assertRecord(profile, "profile")
  assertOnlyKeys(record, PROFILE_KEYS, "profile")
  if (record.kind !== "subscription") fail("profile_invalid", "profile.kind must be subscription")
  if (record.integrationID !== "openai") fail("profile_invalid", "profile.integrationID must be openai")
  const connectionID = requiredString(record.connectionID, "profile.connectionID", 256)
  assertHeaderSafe(connectionID, "profile.connectionID")
  if (!isMethod(record.methodID)) fail("profile_unknown_method", "profile.methodID is not supported")
  const methodID = record.methodID
  const model = requiredString(record.model, "profile.model", 256)
  assertModelAllowed(methodID, model)
  const endpoint = requiredString(record.endpoint, "profile.endpoint", 256)
  if (endpoint !== SUBSCRIPTION_ENDPOINTS[methodID])
    fail("profile_endpoint_mismatch", "profile.endpoint does not match the frozen method endpoint")
  const accessToken = requiredString(record.accessToken, "profile.accessToken", 16384)
  assertHeaderSafe(accessToken, "profile.accessToken")
  const expires = record.expires
  if (!Number.isSafeInteger(expires) || expires <= Date.now())
    fail("profile_credential_mismatch", "profile credential is expired or has an invalid expiry")
  const session = validateSession(record.session)
  let accountID
  if (record.accountID !== undefined) {
    if (methodID === "chatgpt-token-sharing")
      fail("profile_invalid", "a token-sharing profile must not carry a Codex account identity")
    accountID = requiredString(record.accountID, "profile.accountID", 256)
    assertHeaderSafe(accountID, "profile.accountID")
  }
  return { connectionID, methodID, model, endpoint, accessToken, expires, session, accountID }
}

function validateConnection(value) {
  const record = assertRecord(value, "target.connection")
  assertOnlyKeys(record, CONNECTION_KEYS, "target.connection")
  if (record.type !== "credential") fail("profile_invalid", "target.connection must be a credential connection")
  if (record.method !== "oauth") fail("profile_invalid", "target.connection.method must be oauth")
  const id = requiredString(record.id, "target.connection.id", 256)
  assertHeaderSafe(id, "target.connection.id")
  if (record.label !== undefined) requiredString(record.label, "target.connection.label", 256)
  if (record.status !== undefined) assertJsonSafe(record.status, "target.connection.status")
  return { id }
}

function validateCredentialRecord(credential) {
  const record = assertRecord(credential, "credential")
  assertOnlyKeys(record, CREDENTIAL_KEYS, "credential")
  if (record.type !== "oauth") fail("profile_invalid", "credential must be an OAuth credential")
  if (!isMethod(record.methodID)) fail("profile_unknown_method", "credential.methodID is not supported")
  const methodID = record.methodID
  const refresh = requiredString(record.refresh, "credential.refresh", 16384)
  assertHeaderSafe(refresh, "credential.refresh")
  const access = requiredString(record.access, "credential.access", 16384)
  assertHeaderSafe(access, "credential.access")
  const expires = record.expires
  if (!Number.isSafeInteger(expires) || expires < 0)
    fail("profile_invalid", "credential.expires must be a non-negative integer")
  const metadata = record.metadata === undefined ? {} : assertRecord(record.metadata, "credential.metadata")
  validateCredentialMetadata(methodID, metadata)
  return { methodID, refresh, access, expires, metadata }
}

function validateTargetMetadata(methodID, metadata) {
  if (methodID === "chatgpt-token-sharing") {
    assertOnlyKeys(metadata, TOKEN_SHARING_TARGET_METADATA_KEYS, "target.metadata")
    return {
      clientID: requiredString(metadata.clientID, "target.metadata.clientID", 256),
      scopes: optionalStringArray(metadata.scopes, "target.metadata.scopes"),
    }
  }
  assertOnlyKeys(metadata, CODEX_METADATA_KEYS, "target.metadata")
  const accountID = optionalMetadataString(metadata.accountID, "target.metadata.accountID")
  if (accountID !== undefined) assertHeaderSafe(accountID, "target.metadata.accountID")
  return { accountID }
}

function validateCredentialMetadata(methodID, metadata) {
  if (methodID === "chatgpt-token-sharing") {
    assertOnlyKeys(metadata, TOKEN_SHARING_CREDENTIAL_METADATA_KEYS, "credential.metadata")
    return {
      clientID: requiredString(metadata.clientID, "credential.metadata.clientID", 256),
      scopes: optionalStringArray(metadata.scopes, "credential.metadata.scopes"),
      models: optionalStringArray(metadata.models, "credential.metadata.models"),
    }
  }
  assertOnlyKeys(metadata, CODEX_METADATA_KEYS, "credential.metadata")
  const accountID = optionalMetadataString(metadata.accountID, "credential.metadata.accountID")
  if (accountID !== undefined) assertHeaderSafe(accountID, "credential.metadata.accountID")
  return { accountID }
}

function validateSession(value) {
  const session = assertRecord(value, "session")
  assertOnlyKeys(session, SESSION_KEYS, "session")
  const sessionID = requiredString(session.sessionID, "session.sessionID", 256)
  const humanRoot = requiredString(session.humanRoot, "session.humanRoot", 256)
  const affinity = requiredString(session.affinity, "session.affinity", 256)
  assertHeaderSafe(sessionID, "session.sessionID")
  assertHeaderSafe(humanRoot, "session.humanRoot")
  assertHeaderSafe(affinity, "session.affinity")
  return Object.freeze({ sessionID, humanRoot, affinity })
}

function rejectUnsupportedBodyFields(body) {
  for (const [field, reason] of Object.entries(REJECTED_TRANSPORT_FIELDS)) {
    if (body[field] !== undefined)
      fail("profile_transport_unsupported", `body.${field} is not supported: ${reason}`)
  }
  for (const [field, reason] of Object.entries(REJECTED_STATEFUL_FIELDS)) {
    if (body[field] !== undefined)
      fail("profile_unsupported_field", `body.${field} is not portable: ${reason}`)
  }
}

function mapInstructions(body) {
  if (body.instructions !== undefined && body.system !== undefined)
    fail("profile_invalid", "body must not contain both instructions and system")
  if (body.instructions !== undefined) {
    if (typeof body.instructions !== "string") fail("profile_invalid", "body.instructions must be a string")
    return body.instructions
  }
  if (body.system === undefined) return undefined
  if (typeof body.system === "string") return body.system
  if (!Array.isArray(body.system)) fail("profile_invalid", "body.system must be a string or an array of text parts")
  const parts = body.system.map((part, index) => {
    if (typeof part === "string") return part
    if (!isRecord(part)) fail("profile_invalid", `body.system[${index}] must be a string or text part`)
    assertOnlyKeys(part, SYSTEM_PART_KEYS, `body.system[${index}]`)
    if (part.type !== "text" || typeof part.text !== "string")
      fail("profile_invalid", `body.system[${index}] must be a text part`)
    return part.text
  })
  // Same separator as packages/ai/src/protocols/shared.ts joinText.
  return parts.join("\n")
}

function mapInput(value) {
  if (!Array.isArray(value)) fail("profile_invalid", "body.input must be an array")
  if (value.length === 0) fail("profile_invalid", "body.input must not be empty")
  const calls = new Map()
  const input = value.map((item, index) => mapInputItem(item, `body.input[${index}]`, calls))
  for (const [id, call] of calls) {
    if (!call.output) fail("profile_invalid", `body.input function call ${JSON.stringify(id)} has no matching output`)
  }
  return input
}

function mapInputItem(value, where, calls) {
  const item = assertRecord(value, where)
  switch (item.type) {
    case "message":
      return mapMessageItem(item, where)
    case "reasoning":
      return mapReasoningItem(item, where)
    case "function_call": {
      assertOnlyKeys(item, FUNCTION_CALL_KEYS, where)
      const id = optionalString(item.id, `${where}.id`, 256)
      const callID = requiredString(item.call_id, `${where}.call_id`, 256)
      const name = requiredString(item.name, `${where}.name`, 256)
      if (item.namespace !== undefined) fail("profile_invalid", `${where}.namespace is not portable`)
      if (typeof item.arguments !== "string") fail("profile_invalid", `${where}.arguments must be a JSON string`)
      assertJsonText(item.arguments, `${where}.arguments`)
      if (calls.has(callID)) fail("profile_invalid", `${where}.call_id ${JSON.stringify(callID)} is duplicated`)
      calls.set(callID, { name, output: false })
      return item
    }
    case "function_call_output": {
      assertOnlyKeys(item, FUNCTION_CALL_OUTPUT_KEYS, where)
      const callID = requiredString(item.call_id, `${where}.call_id`, 256)
      const call = calls.get(callID)
      if (!call) fail("profile_invalid", `${where}.call_id ${JSON.stringify(callID)} has no matching function call`)
      if (call.output) fail("profile_invalid", `${where}.call_id ${JSON.stringify(callID)} has more than one output`)
      mapFunctionOutput(item.output, `${where}.output`)
      call.output = true
      return item
    }
    case "compaction":
      fail("profile_invalid", `${where} compaction items are provider state and are not portable`)
    case "configuration_update":
      fail("profile_invalid", `${where} effort updates are not portable`)
    case "custom_tool_call":
    case "custom_tool_call_output":
      fail("profile_invalid", `${where} custom tools are not portable`)
    default:
      fail("profile_invalid", `${where}.type ${JSON.stringify(String(item.type))} is not portable`)
  }
}

function mapMessageItem(item, where) {
  if (item.role === "system" || item.role === "developer") {
    assertOnlyKeys(item, TEXT_MESSAGE_KEYS, where)
    if (typeof item.content !== "string") fail("profile_invalid", `${where}.content must be a string`)
    return item
  }

  if (item.role === "user") {
    assertOnlyKeys(item, USER_MESSAGE_KEYS, where)
    optionalString(item.id, `${where}.id`, 256)
    optionalCompletedStatus(item.status, `${where}.status`)
    if (item.phase !== undefined)
      fail("profile_invalid", `${where}.phase is only valid on assistant messages`)
    const content = mapTextContent(item.content, "input_text", `${where}.content`)
    if (content.length === 0) fail("profile_invalid", `${where}.content must not be empty`)
    return item
  }

  if (item.role === "assistant") {
    assertOnlyKeys(item, ASSISTANT_MESSAGE_KEYS, where)
    optionalString(item.id, `${where}.id`, 256)
    optionalCompletedStatus(item.status, `${where}.status`)
    optionalPhase(item.phase, `${where}.phase`)
    const content = mapTextContent(item.content, "output_text", `${where}.content`)
    if (content.length === 0) fail("profile_invalid", `${where}.content must not be empty`)
    return item
  }

  fail("profile_invalid", `${where}.role ${JSON.stringify(String(item.role))} is not portable`)
}

function mapReasoningItem(item, where) {
  assertOnlyKeys(item, REASONING_ITEM_KEYS, where)
  optionalString(item.id, `${where}.id`, 256)
  if (!Array.isArray(item.summary)) fail("profile_invalid", `${where}.summary must be an array`)
  for (let index = 0; index < item.summary.length; index++) {
    const part = item.summary[index]
    const at = `${where}.summary[${index}]`
    if (!isRecord(part)) fail("profile_invalid", `${at} must be an object`)
    assertOnlyKeys(part, SUMMARY_PART_KEYS, at)
    if (part.type !== "summary_text" || typeof part.text !== "string")
      fail("profile_invalid", `${at} must be a summary_text part`)
  }
  if (item.encrypted_content !== undefined && item.encrypted_content !== null && typeof item.encrypted_content !== "string")
    fail("profile_invalid", `${where}.encrypted_content must be a string or null when present`)
  return item
}

function mapTextContent(value, type, where) {
  if (!Array.isArray(value)) fail("profile_invalid", `${where} must be an array`)
  return value.map((part, index) => {
    const at = `${where}[${index}]`
    if (!isRecord(part)) fail("profile_invalid", `${at} must be a text part`)
    if (part.type !== type || typeof part.text !== "string")
      fail("profile_invalid", `${at} must be a ${type} part with string text`)
    assertOnlyKeys(part, TEXT_CONTENT_KEYS, at)
    return part
  })
}

function mapFunctionOutput(value, where) {
  if (typeof value === "string") return value
  if (!Array.isArray(value)) fail("profile_invalid", `${where} must be a string or an array of text parts`)
  if (value.length === 0) fail("profile_invalid", `${where} must not be an empty text part array`)
  return value.map((part, index) => {
    const at = `${where}[${index}]`
    if (!isRecord(part)) fail("profile_invalid", `${at} must be a text part`)
    if (part.type !== "input_text" || typeof part.text !== "string")
      fail("profile_invalid", `${at} must be an input_text part; image/file tool output is not portable`)
    assertOnlyKeys(part, TEXT_CONTENT_KEYS, at)
    return part
  })
}

function mapTools(value) {
  if (value === undefined) return undefined
  if (!Array.isArray(value)) fail("profile_invalid", "body.tools must be an array")
  return value.map((tool, index) => {
    const where = `body.tools[${index}]`
    const item = assertRecord(tool, where)
    if (item.type !== "function")
      fail("profile_invalid", `${where}.type must be function; custom/hosted tools are not portable`)
    assertOnlyKeys(item, FUNCTION_TOOL_KEYS, where)
    requiredString(item.name, `${where}.name`, 256)
    if (typeof item.description !== "string") fail("profile_invalid", `${where}.description must be a string`)
    if (!isRecord(item.parameters)) fail("profile_invalid", `${where}.parameters must be an object`)
    assertJsonSafe(item.parameters, `${where}.parameters`)
    if (item.strict !== undefined && typeof item.strict !== "boolean")
      fail("profile_invalid", `${where}.strict must be a boolean when present`)
    return item
  })
}

function mapToolChoice(value, hasTools) {
  if (value === undefined) return undefined
  if (!hasTools) fail("profile_invalid", "body.tool_choice requires body.tools")
  if (value === "auto" || value === "none" || value === "required") return value
  const choice = assertRecord(value, "body.tool_choice")
  assertOnlyKeys(choice, NAMED_TOOL_CHOICE_KEYS, "body.tool_choice")
  if (choice.type !== "function") fail("profile_invalid", "body.tool_choice must name a function tool")
  requiredString(choice.name, "body.tool_choice.name", 256)
  return choice
}

function mapReasoning(value) {
  if (value === undefined) return undefined
  const reasoning = assertRecord(value, "body.reasoning")
  assertOnlyKeys(reasoning, REASONING_KEYS, "body.reasoning")
  if (reasoning.effort !== undefined) {
    const effort = requiredString(reasoning.effort, "body.reasoning.effort", 64)
    if (effort === "pro") fail("profile_invalid", "body.reasoning.effort pro is not allowed")
  }
  if (reasoning.summary !== undefined && !["auto", "concise", "detailed"].includes(reasoning.summary))
    fail("profile_invalid", "body.reasoning.summary must be auto, concise, or detailed")
  if (reasoning.mode !== undefined) {
    const mode = requiredString(reasoning.mode, "body.reasoning.mode", 64)
    if (mode !== "standard") fail("profile_invalid", "body.reasoning.mode must be standard")
  }
  if (reasoning.context !== undefined && !["auto", "current_turn", "all_turns"].includes(reasoning.context))
    fail("profile_invalid", "body.reasoning.context must be auto, current_turn, or all_turns")
  return reasoning
}

function mapText(value) {
  if (value === undefined) return undefined
  const text = assertRecord(value, "body.text")
  assertOnlyKeys(text, TEXT_KEYS, "body.text")
  if (text.verbosity !== undefined && !["low", "medium", "high"].includes(text.verbosity))
    fail("profile_invalid", "body.text.verbosity must be low, medium, or high")
  return text
}

function mapInclude(value) {
  if (value === undefined) return undefined
  if (!Array.isArray(value)) fail("profile_invalid", "body.include must be an array")
  for (const [index, entry] of value.entries()) {
    if (entry !== "reasoning.encrypted_content")
      fail("profile_invalid", `body.include[${index}] is not a supported includable for the managed profile`)
  }
  return [...value]
}

function mapStream(value) {
  if (value !== undefined && value !== true) fail("profile_invalid", "body.stream must be true")
  return true
}

function mapStore(value) {
  if (value !== undefined && value !== false) fail("profile_invalid", "body.store must be false")
  return false
}

function mapOptionalPositiveNumber(value, where) {
  if (value === undefined) return undefined
  if (typeof value !== "number" || !Number.isFinite(value) || value <= 0)
    fail("profile_invalid", `${where} must be a positive finite number`)
  return value
}

function mapOptionalFiniteNumber(value, where) {
  if (value === undefined) return undefined
  if (typeof value !== "number" || !Number.isFinite(value)) fail("profile_invalid", `${where} must be a finite number`)
  return value
}

function mapOptionalNonNegativeInteger(value, where) {
  if (value === undefined) return undefined
  if (!Number.isSafeInteger(value) || value < 0) fail("profile_invalid", `${where} must be a non-negative integer`)
  return value
}

function mapOptionalBoolean(value, where) {
  if (value === undefined) return undefined
  if (typeof value !== "boolean") fail("profile_invalid", `${where} must be a boolean`)
  return value
}

function mapTruncation(value) {
  if (value === undefined) return undefined
  if (value !== "auto" && value !== "disabled") fail("profile_invalid", "body.truncation must be auto or disabled")
  return value
}

function mapOptionalString(value, where) {
  if (value === undefined) return undefined
  return requiredString(value, where, 256)
}

function optionalString(value, where, max = 256) {
  if (value === undefined) return undefined
  return requiredString(value, where, max)
}

function optionalCompletedStatus(value, where) {
  if (value === undefined) return undefined
  if (value !== "completed") fail("profile_invalid", `${where} must be completed; other statuses are not portable`)
  return "completed"
}

function optionalPhase(value, where) {
  if (value === undefined) return undefined
  if (value !== null && value !== "commentary" && value !== "final_answer")
    fail("profile_invalid", `${where} must be null, commentary, or final_answer`)
  return value
}

function optionalStringArray(value, where) {
  if (value === undefined) return undefined
  if (!Array.isArray(value) || value.length > 64) fail("profile_invalid", `${where} must be an array of strings`)
  return value.map((item, index) => requiredString(item, `${where}[${index}]`, 256))
}

function optionalMetadataString(value, where) {
  if (value === undefined) return undefined
  return requiredString(value, where, 256)
}

function requiredString(value, where, max = 4096) {
  if (typeof value !== "string" || value.length === 0 || value.length > max)
    fail("profile_invalid", `${where} must be a non-empty string of at most ${max} characters`)
  return value
}

function digestValue(value, where) {
  if (typeof value !== "string" || !/^[0-9a-f]{64}$/.test(value))
    fail("profile_invalid", `${where} must be a lowercase SHA-256 hex digest`)
  return value
}

function assertHeaderSafe(value, where) {
  if (/[\s\x00-\x1f\x7f]/.test(value))
    fail("profile_invalid", `${where} must not contain whitespace or control characters`)
}

function assertJsonText(value, where) {
  try {
    JSON.parse(value)
  } catch {
    fail("profile_invalid", `${where} must be valid JSON`)
  }
}

function assertJsonSafe(value, where, seen = new WeakSet()) {
  if (value === null) return
  const type = typeof value
  if (type === "string" || type === "boolean") return
  if (type === "number") {
    if (!Number.isFinite(value)) fail("profile_invalid", `${where} must be a finite JSON number`)
    return
  }
  if (type === "undefined") fail("profile_invalid", `${where} must not contain undefined`)
  if (type !== "object") fail("profile_invalid", `${where} must contain only JSON-safe values`)

  const object = value
  if (seen.has(object)) fail("profile_invalid", `${where} must not contain cycles`)
  seen.add(object)
  if (Array.isArray(value)) {
    for (let index = 0; index < value.length; index++) assertJsonSafe(value[index], `${where}[${index}]`, seen)
  } else {
    const prototype = Object.getPrototypeOf(value)
    if (prototype !== Object.prototype && prototype !== null)
      fail("profile_invalid", `${where} must contain only plain JSON objects`)
    for (const [key, item] of Object.entries(value)) {
      if (item === undefined) fail("profile_invalid", `${where}.${key} must not be undefined`)
      assertJsonSafe(item, `${where}.${key}`, seen)
    }
  }
  seen.delete(object)
}

function assertOnlyKeys(value, allowed, where, code = "profile_invalid") {
  if (!isRecord(value)) fail(code, `${where} must be an object`)
  for (const [key, item] of Object.entries(value)) {
    // In-memory bodies can carry explicit `key: undefined`; JSON serialization
    // omits them, so treat them as absent rather than as content.
    if (item === undefined) continue
    if (!allowed.has(key)) fail(code, `${where} has unsupported field ${JSON.stringify(key)}`)
  }
}

function assertRecord(value, where) {
  if (!isRecord(value)) fail("profile_invalid", `${where} must be an object`)
  return value
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

const OPTION_KEYS = new Set(["requireIdentityDigest"])
const TARGET_KEYS = new Set(["kind", "integrationID", "connection", "methodID", "model", "metadata"])
const API_TARGET_KEYS = new Set(["kind", "endpoint", "provider", "model", "configRevision"])
const CONNECTION_KEYS = new Set(["type", "id", "label", "method", "status"])
const CREDENTIAL_KEYS = new Set(["type", "methodID", "refresh", "access", "expires", "metadata"])
const SESSION_KEYS = new Set(["sessionID", "humanRoot", "affinity"])
const PROFILE_KEYS = new Set([
  "kind",
  "integrationID",
  "connectionID",
  "methodID",
  "model",
  "endpoint",
  "session",
  "accessToken",
  "expires",
  "accountID",
])
const SUBSCRIPTION_IDENTITY_KEYS = new Set(["kind", "methodID", "model", "backend", "connectionID", "identityDigest"])
const API_IDENTITY_KEYS = new Set(["kind", "endpoint", "provider", "model", "configRevision", "backend"])
const TOKEN_SHARING_TARGET_METADATA_KEYS = new Set(["clientID", "scopes"])
const TOKEN_SHARING_CREDENTIAL_METADATA_KEYS = new Set(["clientID", "scopes", "models"])
const CODEX_METADATA_KEYS = new Set(["accountID"])
const BODY_KEYS = new Set([
  "model",
  "input",
  "instructions",
  "system",
  "stream",
  "store",
  "tools",
  "tool_choice",
  "max_output_tokens",
  "temperature",
  "top_p",
  "presence_penalty",
  "frequency_penalty",
  "max_tool_calls",
  "parallel_tool_calls",
  "truncation",
  "service_tier",
  "reasoning",
  "text",
  "include",
])
const SYSTEM_PART_KEYS = new Set(["type", "text"])
const TEXT_MESSAGE_KEYS = new Set(["type", "role", "content"])
const USER_MESSAGE_KEYS = new Set(["type", "role", "content", "id", "status", "phase"])
const ASSISTANT_MESSAGE_KEYS = new Set(["type", "role", "content", "id", "status", "phase"])
const TEXT_CONTENT_KEYS = new Set(["type", "text"])
const REASONING_ITEM_KEYS = new Set(["type", "id", "summary", "encrypted_content"])
const SUMMARY_PART_KEYS = new Set(["type", "text"])
const FUNCTION_CALL_KEYS = new Set(["type", "id", "call_id", "name", "arguments"])
const FUNCTION_CALL_OUTPUT_KEYS = new Set(["type", "call_id", "output"])
const FUNCTION_TOOL_KEYS = new Set(["type", "name", "description", "parameters", "strict"])
const NAMED_TOOL_CHOICE_KEYS = new Set(["type", "name"])
const REASONING_KEYS = new Set(["effort", "summary", "mode", "context"])
const TEXT_KEYS = new Set(["verbosity"])

const REJECTED_TRANSPORT_FIELDS = Object.freeze({
  background: "only synchronous HTTP SSE is supported",
  websocket: "WebSocket responses are not supported",
  transport: "the managed profile is HTTP-only",
  stream_options: "stream obfuscation/transport options are not portable",
  store_options: "store options are not portable",
})

const REJECTED_STATEFUL_FIELDS = Object.freeze({
  previous_response_id: "replay the full input instead",
  conversation: "server-side conversations are not portable",
  prompt_cache_key: "cache lineage is not portable",
  prompt_cache_retention: "cache lineage is not portable",
  prompt_cache_options: "cache lineage is not portable",
  metadata: "request metadata is not forwarded by the managed profile",
  safety_identifier: "request metadata is not forwarded by the managed profile",
  context_management: "provider compaction state is not portable",
  top_logprobs: "token logprobs are not supported by the managed profile",
})

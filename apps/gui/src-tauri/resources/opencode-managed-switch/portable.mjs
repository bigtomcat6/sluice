/**
 * Canonical-history classification and the clone-on-write plaintext projection.
 *
 * The full Host harness proved that real OpenCode continuation histories carry
 * OpenAI provider state: assistant text `phase` values (`commentary`,
 * `final_answer`, or a legal `null`), reasoning parts with
 * `reasoningEncryptedContent` (ciphertext or a legal `null`), and server-issued
 * item IDs on text, reasoning and tool items.
 *
 * `analyzeHistory` remains the strict classifier for already-authorized native
 * replay: it accepts the fixed vocabulary, preserves it exactly (including
 * null vs a missing key), and rejects unknown provider state. It is not the
 * product history gate any more.
 *
 * `projectHistory` is the clone-on-write rebuild used when a target may not
 * replay the provider's native state. It keeps only content attributable to
 * the actual frozen target (the assistant message IDs supplied by the caller
 * from validated provenance records) and materializes everything else:
 *
 * - full user/assistant/tool plaintext, role and part order, tool names,
 *   inputs, results and call/result pairing are preserved;
 * - `providerMetadata`, `native`, cache lineage, namespaces and item IDs are
 *   backend state and never cross to another account;
 * - a reasoning part with plaintext becomes an ordinary assistant text part in
 *   the original position, wrapped exactly in the history markers below. A
 *   reasoning part with no plaintext is only ciphertext and is omitted; it is
 *   never decrypted or invented;
 * - media, compaction, effort, provider-executed/hosted tool references, custom
 *   tool results with non-text content and unknown parts cannot be
 *   reconstructed as plaintext and fail with `context_unavailable` instead of
 *   being silently dropped.
 *
 * The input history is only read, never modified.
 */

import { createHash } from "node:crypto"
import { fail } from "./profiles.mjs"

export const DEFAULT_PROVIDER_KEY = "openai"
export const HISTORY_REASONING_OPEN = "\u3010\u5386\u53f2 reasoning/summary\uff08\u539f\u6587\uff09\u3011"
export const HISTORY_REASONING_CLOSE = "\u3010\u5386\u53f2 reasoning/summary \u7ed3\u675f\u3011"

/** The exact fixed wrapper for a materialized reasoning/summary plaintext. */
export function historyReasoningText(text) {
  return `${HISTORY_REASONING_OPEN}\n${text}\n${HISTORY_REASONING_CLOSE}`
}

/**
 * Whether a raw message carries provider-owned replay state. This is
 * intentionally broader than `analyzeHistory`'s bound flags: an itemId-only
 * message has no phase or reasoning, but its server item id is still provider
 * state and must not cross to another target.
 */
export function messageHasNativeState(message) {
  if (!isRecord(message)) return false
  if (message.native !== undefined || hasProviderState(message.providerMetadata)) return true
  if (!Array.isArray(message.content)) return false
  for (const part of message.content) {
    if (!isRecord(part)) continue
    if (hasProviderState(part.providerMetadata)) return true
    if (part.encrypted !== undefined) return true
  }
  return false
}

/** True only when provider metadata actually carries a defined entry. */
function hasProviderState(value) {
  if (!isRecord(value)) return false
  for (const raw of Object.values(value)) {
    if (raw === undefined) continue
    if (isRecord(raw)) {
      if (Object.values(raw).some((item) => item !== undefined)) return true
      continue
    }
    return true
  }
  return false
}

/** Whether any message in the history carries provider-owned state. */
export function historyHasNativeState(messages) {
  if (!Array.isArray(messages)) fail("history_invalid", "messages must be an array")
  return messages.some((message) => messageHasNativeState(message))
}

/**
 * Rebuild a canonical history for a target that cannot (or must not) replay
 * provider-native state. See the module comment for the exact rules.
 */
export function projectHistory(messages, options = {}) {
  const settings = normalizeProjectionOptions(options)
  if (!Array.isArray(messages)) fail("history_invalid", "messages must be an array")

  const trusted = new Set(settings.trustedAssistantIDs)
  const calls = new Map()
  const output = []
  const messageIDSet = new Set()
  const keptAssistantIDs = []
  const materializedAssistantIDs = []
  const omittedAssistantIDs = []
  let omittedReasoningParts = 0

  for (let index = 0; index < messages.length; index++) {
    const where = `messages[${index}]`
    const message = assertRecord(messages[index], where)
    const role = message.role
    if (!ROLES.has(role)) fail("history_invalid", `${where}.role is not recognized`)
    const id = optionalString(message.id, `${where}.id`)
    if (id !== undefined) {
      if (messageIDSet.has(id)) fail("history_invalid", `${where}.id ${JSON.stringify(id)} is duplicated`)
      messageIDSet.add(id)
    }
    if (!Array.isArray(message.content) || message.content.length === 0)
      fail("history_invalid", `${where}.content must be a non-empty array`)

    if (settings.retainNative && role === "assistant" && id !== undefined && trusted.has(id)) {
      assertTrustedAssistant(message, where, settings.providerKey)
      output.push(cloneValue(message))
      keptAssistantIDs.push(id)
      registerToolCalls(message.content, calls, where)
      continue
    }

    if (role === "system" || role === "user") {
      const projected = projectPlainMessage(message, role, id, where)
      // A message whose only content was backend generation state has no
      // visible content to replay. Dropping it is not dropping user text.
      if (projected.content.length === 0) continue
      output.push(projected)
      continue
    }

    if (role === "assistant") {
      const projected = projectAssistantMessage(message, id, where, calls)
      if (projected.message === undefined) {
        if (id !== undefined) omittedAssistantIDs.push(id)
        omittedReasoningParts += projected.omittedReasoning
        continue
      }
      output.push(projected.message)
      if (id !== undefined) materializedAssistantIDs.push(id)
      omittedReasoningParts += projected.omittedReasoning
      continue
    }

    output.push(projectToolMessage(message, id, where, calls))
  }

  for (const [callID, call] of calls) {
    if (!call.output) fail("history_tool_sequence", `tool call ${JSON.stringify(callID)} has no matching tool result`)
  }

  for (const assistantID of trusted) {
    if (!messageIDSet.has(assistantID))
      fail("history_projection_invalid", `trusted assistant ${JSON.stringify(assistantID)} is outside the history`)
  }

  const projected = Object.freeze(output)
  return Object.freeze({
    messages: projected,
    rawDigest: historyDigest(messages),
    digest: historyDigest(projected),
    trustedAssistantIDs: Object.freeze([...keptAssistantIDs]),
    materializedAssistantIDs: Object.freeze(materializedAssistantIDs),
    omittedAssistantIDs: Object.freeze(omittedAssistantIDs),
    omittedReasoningParts,
  })
}

/**
 * Validate a canonical `@opencode/ai` message array and return its portable /
 * bound classification. `messages` is returned by reference and is never
 * modified.
 */
export function analyzeHistory(messages, options = {}) {
  const providerKey = normalizeOptions(options)
  if (!Array.isArray(messages)) fail("history_invalid", "messages must be an array")

  const calls = new Map()
  const phases = []
  const reasoning = []
  const messageIDs = []
  const messageIDSet = new Set()
  const state = { phase: false, reasoning: false, encrypted: false, opaque: false, native: false }

  for (let index = 0; index < messages.length; index++)
    validateMessage(messages[index], index, calls, providerKey, state, phases, reasoning, messageIDs, messageIDSet)

  for (const [id, call] of calls) {
    if (!call.output) fail("history_tool_sequence", `tool call ${JSON.stringify(id)} has no matching tool result`)
  }

  const bound = Object.freeze({
    phase: state.phase,
    reasoning: state.reasoning,
    encrypted: state.encrypted,
    opaque: state.opaque,
    native: state.native,
    any: state.phase || state.reasoning || state.encrypted || state.opaque || state.native,
  })

  return Object.freeze({
    messages,
    portable: !bound.any,
    bound,
    phases: Object.freeze(phases),
    reasoning: Object.freeze(reasoning),
    messageIDs: Object.freeze(messageIDs),
    digest: historyDigest(messages),
  })
}

/** Backward-compatible validator shape for callers that only need a gate. */
export function validatePortableHistory(messages, options = {}) {
  analyzeHistory(messages, options)
}

/** Stable JSON used for content digests: object keys sorted, arrays ordered. */
export function canonicalJSON(value) {
  return JSON.stringify(canonicalValue(value))
}

export function digestCanonical(value) {
  return createHash("sha256").update(canonicalJSON(value)).digest("hex")
}

export function historyDigest(messages) {
  return digestCanonical(messages)
}

function canonicalValue(value) {
  if (value === null) return null
  if (Array.isArray(value)) return value.map(canonicalValue)
  if (typeof value === "object") {
    const out = Object.create(null)
    for (const key of Object.keys(value).sort()) {
      const item = value[key]
      // JSON serialization omits undefined; keep the digest aligned with the
      // value that would actually be persisted.
      if (item === undefined) continue
      out[key] = canonicalValue(item)
    }
    return out
  }
  return value
}

function normalizeOptions(options) {
  if (options === undefined) return DEFAULT_PROVIDER_KEY
  if (!isRecord(options)) fail("history_invalid", "options must be an object")
  for (const [key, value] of Object.entries(options)) {
    if (value === undefined) continue
    if (key !== "providerKey") fail("history_invalid", `options has unsupported field ${JSON.stringify(key)}`)
  }
  const providerKey = options.providerKey ?? DEFAULT_PROVIDER_KEY
  if (providerKey !== DEFAULT_PROVIDER_KEY)
    fail("history_invalid", `provider metadata key ${JSON.stringify(String(providerKey))} is not supported`)
  return providerKey
}

function normalizeProjectionOptions(options) {
  if (!isRecord(options)) fail("history_invalid", "projection options must be an object")
  const allowed = new Set(["providerKey", "trustedAssistantIDs", "retainNative"])
  for (const key of Object.keys(options))
    if (!allowed.has(key)) fail("history_invalid", `projection options has unsupported field ${JSON.stringify(key)}`)
  const providerKey = options.providerKey ?? DEFAULT_PROVIDER_KEY
  if (providerKey !== DEFAULT_PROVIDER_KEY)
    fail("history_invalid", `provider metadata key ${JSON.stringify(String(providerKey))} is not supported`)

  const trusted = options.trustedAssistantIDs ?? []
  if (!Array.isArray(trusted) || trusted.length > 4096)
    fail("history_projection_invalid", "trustedAssistantIDs must be a bounded array")
  const seen = new Set()
  for (const [index, value] of trusted.entries()) {
    const id = requiredString(value, `projection.trustedAssistantIDs[${index}]`)
    if (seen.has(id)) fail("history_projection_invalid", `trusted assistant ${JSON.stringify(id)} is duplicated`)
    seen.add(id)
  }

  if (options.retainNative !== undefined && typeof options.retainNative !== "boolean")
    fail("history_projection_invalid", "retainNative must be a boolean when present")
  return {
    providerKey,
    trustedAssistantIDs: [...seen],
    retainNative: options.retainNative !== false,
  }
}

function validateMessage(value, index, calls, providerKey, state, phases, reasoning, messageIDs, messageIDSet) {
  const where = `messages[${index}]`
  const message = assertRecord(value, where)
  assertOnlyKeys(message, MESSAGE_KEYS, where)

  if (message.native !== undefined)
    fail("history_invalid", `${where}.native is provider replay state and is not portable`)
  const id = optionalString(message.id, `${where}.id`)
  if (message.metadata !== undefined) {
    if (!isRecord(message.metadata)) fail("history_invalid", `${where}.metadata must be a record when present`)
    assertJsonSafe(message.metadata, `${where}.metadata`)
  }

  const role = message.role
  if (!ROLES.has(role)) fail("history_invalid", `${where}.role ${JSON.stringify(String(role))} is not portable`)
  if (hasProviderState(message.providerMetadata)) state.native = true
  const messageState = validateProviderState(message.providerMetadata, `${where}.providerMetadata`, {
    role,
    kind: "message",
    providerKey,
  })
  if (messageState.present) state.native = true
  if (messageState.phase !== undefined) {
    state.phase = true
    phases.push(
      Object.freeze({
        messageIndex: index,
        partIndex: -1,
        scope: "message",
        value: messageState.phase.value,
      }),
    )
  }

  if (!Array.isArray(message.content) || message.content.length === 0)
    fail("history_invalid", `${where}.content must be a non-empty array`)
  for (let partIndex = 0; partIndex < message.content.length; partIndex++)
    validatePart(message.content[partIndex], role, `${where}.content[${partIndex}]`, {
      calls,
      providerKey,
      state,
      phases,
      reasoning,
      messageIndex: index,
      partIndex,
    })

  if (id !== undefined) {
    if (messageIDSet.has(id)) fail("history_invalid", `${where}.id ${JSON.stringify(id)} is a duplicate message id`)
    messageIDSet.add(id)
    messageIDs.push(id)
  }
}

function validatePart(value, role, where, context) {
  const part = assertRecord(value, where)
  switch (part.type) {
    case "text":
      return validateTextPart(part, role, where, context)
    case "reasoning":
      return validateReasoningPart(part, role, where, context)
    case "tool-call":
      return validateToolCallPart(part, role, where, context)
    case "tool-result":
      return validateToolResultPart(part, role, where, context)
    case "compaction":
      fail("history_invalid", `${where} compaction items are provider state and are not portable`)
    case "effort":
      fail("history_invalid", `${where} effort updates are not portable`)
    case "media":
      fail("history_invalid", `${where} media parts are not portable`)
    default:
      fail("history_invalid", `${where}.type ${JSON.stringify(String(part.type))} is not portable`)
  }
}

function validateTextPart(part, role, where, context) {
  assertOnlyKeys(part, TEXT_PART_KEYS, where)
  if (typeof part.text !== "string") fail("history_invalid", `${where}.text must be a string`)
  if (part.cache !== undefined) fail("history_invalid", `${where}.cache is cache lineage and is not portable`)
  if (part.metadata !== undefined) fail("history_invalid", `${where}.metadata is not portable`)
  if (role !== "system" && role !== "user" && role !== "assistant")
    fail("history_invalid", `${where} text is not valid in a ${role} message`)
  if (hasProviderState(part.providerMetadata)) context.state.native = true
  const state = validateProviderState(part.providerMetadata, `${where}.providerMetadata`, {
    role,
    kind: "text",
    providerKey: context.providerKey,
  })
  if (state.present) context.state.native = true
  if (state.phase !== undefined) {
    context.state.phase = true
    context.phases.push(
      Object.freeze({
        messageIndex: context.messageIndex,
        partIndex: context.partIndex,
        scope: "part",
        value: state.phase.value,
      }),
    )
  }
}

function validateReasoningPart(part, role, where, context) {
  assertOnlyKeys(part, REASONING_PART_KEYS, where)
  if (role !== "assistant") fail("history_invalid", `${where} reasoning is only portable in an assistant message`)
  if (typeof part.text !== "string") fail("history_invalid", `${where}.text must be a string`)
  if (part.encrypted !== undefined && typeof part.encrypted !== "string")
    fail("history_invalid", `${where}.encrypted must be a string when present`)
  if (part.cache !== undefined) fail("history_invalid", `${where}.cache is cache lineage and is not portable`)
  if (part.metadata !== undefined) fail("history_invalid", `${where}.metadata is not portable`)
  // lowerReasoning drops a reasoning part without provider metadata. That would
  // silently lose provider reasoning, so require the state explicitly.
  if (hasProviderState(part.providerMetadata)) context.state.native = true
  if (part.providerMetadata === undefined)
    fail("history_state_missing", `${where} reasoning has no provider metadata and cannot be replayed`)
  if (!isRecord(part.providerMetadata) || !isRecord(part.providerMetadata[context.providerKey]))
    fail("history_state_missing", `${where} reasoning has no ${context.providerKey} provider state and cannot be replayed`)
  const state = validateProviderState(part.providerMetadata, `${where}.providerMetadata`, {
    role,
    kind: "reasoning",
    providerKey: context.providerKey,
  })

  if (state.present) context.state.native = true
  context.state.reasoning = true
  context.state.opaque = true
  if (state.encrypted !== undefined) context.state.encrypted = true
  if (part.encrypted !== undefined) context.state.encrypted = true
  context.reasoning.push(
    Object.freeze({
      messageIndex: context.messageIndex,
      partIndex: context.partIndex,
      encrypted: state.encrypted?.value,
      hasEncryptedKey: state.encrypted !== undefined,
      partEncrypted: part.encrypted,
    }),
  )
}

function validateToolCallPart(part, role, where, context) {
  assertOnlyKeys(part, TOOL_CALL_PART_KEYS, where)
  if (role !== "assistant") fail("history_invalid", `${where} tool-call is only portable in an assistant message`)
  if (part.namespace !== undefined) fail("history_invalid", `${where}.namespace is not portable`)
  if (part.cache !== undefined) fail("history_invalid", `${where}.cache is cache lineage and is not portable`)
  if (part.metadata !== undefined) fail("history_invalid", `${where}.metadata is not portable`)
  if (part.providerExecuted === true)
    fail("history_invalid", `${where} is a provider-executed tool call and is not portable`)
  if (part.providerExecuted !== undefined && typeof part.providerExecuted !== "boolean")
    fail("history_invalid", `${where}.providerExecuted must be a boolean`)
  const id = requiredString(part.id, `${where}.id`)
  const name = requiredString(part.name, `${where}.name`)
  if (part.input !== undefined) assertJsonSafe(part.input, `${where}.input`)
  if (hasProviderState(part.providerMetadata)) context.state.native = true
  const toolState = validateProviderState(part.providerMetadata, `${where}.providerMetadata`, {
    role,
    kind: "tool-call",
    providerKey: context.providerKey,
  })
  if (toolState.present) context.state.native = true
  if (context.calls.has(id)) fail("history_tool_sequence", `${where}.id ${JSON.stringify(id)} is a duplicate tool call id`)
  context.calls.set(id, { name, output: false })
}

function validateToolResultPart(part, role, where, context) {
  assertOnlyKeys(part, TOOL_RESULT_PART_KEYS, where)
  if (role !== "tool") fail("history_invalid", `${where} tool-result is only portable in a tool message`)
  if (part.namespace !== undefined) fail("history_invalid", `${where}.namespace is not portable`)
  if (part.cache !== undefined) fail("history_invalid", `${where}.cache is cache lineage and is not portable`)
  if (part.metadata !== undefined) fail("history_invalid", `${where}.metadata is not portable`)
  if (part.providerExecuted === true)
    fail("history_invalid", `${where} is a provider-executed tool result and is not portable`)
  if (part.providerExecuted !== undefined && typeof part.providerExecuted !== "boolean")
    fail("history_invalid", `${where}.providerExecuted must be a boolean`)
  const id = requiredString(part.id, `${where}.id`)
  const name = requiredString(part.name, `${where}.name`)
  const call = context.calls.get(id)
  if (!call) fail("history_tool_sequence", `${where}.id ${JSON.stringify(id)} has no matching tool call`)
  if (call.output) fail("history_tool_sequence", `${where}.id ${JSON.stringify(id)} has more than one tool result`)
  if (call.name !== name) fail("history_tool_sequence", `${where}.name does not match the tool call name`)
  validateToolResult(part.result, `${where}.result`)
  if (hasProviderState(part.providerMetadata)) context.state.native = true
  const resultState = validateProviderState(part.providerMetadata, `${where}.providerMetadata`, {
    role,
    kind: "tool-result",
    providerKey: context.providerKey,
  })
  if (resultState.present) context.state.native = true
  call.output = true
}

function validateToolResult(value, where) {
  if (!isRecord(value)) fail("history_invalid", `${where} must be a tool result object`)
  assertOnlyKeys(value, TOOL_RESULT_VALUE_KEYS, where)
  if (value.type === "json") {
    assertJsonSafe(value.value, `${where}.value`)
    return
  }
  if (value.type === "text") {
    if (typeof value.value !== "string") fail("history_invalid", `${where}.value must be a string for a text result`)
    return
  }
  if (value.type === "error") {
    assertJsonSafe(value.value, `${where}.value`)
    return
  }
  if (value.type === "content") {
    if (!Array.isArray(value.value) || value.value.length === 0)
      fail("history_invalid", `${where}.value must be a non-empty content array`)
    for (let index = 0; index < value.value.length; index++) {
      const item = value.value[index]
      if (!isRecord(item)) fail("history_invalid", `${where}.value[${index}] must be an object`)
      if (item.type !== "text" || typeof item.text !== "string")
        fail("history_invalid", `${where}.value[${index}] is not portable tool text content`)
      assertOnlyKeys(item, TOOL_CONTENT_KEYS, `${where}.value[${index}]`)
    }
    return
  }
  fail("history_invalid", `${where}.type ${JSON.stringify(String(value.type))} is not portable`)
}

/**
 * Validate one provider-state record. Only the fixed OpenResponses vocabulary
 * is accepted; `null` is a legal value for phase and encrypted content and is
 * never treated as an unknown/opaque field. Unknown keys fail closed.
 */
function validateProviderState(value, where, options) {
  if (value === undefined) return {}
  if (!isRecord(value)) fail("history_invalid", `${where} must be an object`)
  const state = {}

  for (const [provider, raw] of Object.entries(value)) {
    if (raw === undefined) continue
    if (provider !== options.providerKey)
      fail("history_unknown_state", `${where} has unsupported provider state ${JSON.stringify(provider)}`)
    if (!isRecord(raw)) fail("history_invalid", `${where}[${JSON.stringify(provider)}] must be an object`)

    for (const [key, item] of Object.entries(raw)) {
      if (item === undefined) continue
      switch (key) {
        case "itemId":
          if (typeof item !== "string" || item.length === 0 || item.length > 256)
            fail("history_invalid", `${where}.itemId must be a non-empty string when present`)
          state.present = true
          break
        case "status":
          if (item !== "completed")
            fail("history_unknown_state", `${where}.status must be completed; other statuses are not portable`)
          state.present = true
          break
        case "phase":
          if (options.kind !== "message" && options.kind !== "text")
            fail("history_unknown_phase", `${where}.phase is only valid on assistant message text`)
          if (options.role !== "assistant")
            fail("history_unknown_phase", `${where}.phase is only valid on assistant messages`)
          if (item !== null && item !== "commentary" && item !== "final_answer")
            fail("history_unknown_phase", `${where}.phase must be null, commentary, or final_answer`)
          state.phase = { value: item }
          state.present = true
          break
        case "reasoningEncryptedContent":
          if (options.kind !== "reasoning")
            fail("history_unknown_state", `${where}.reasoningEncryptedContent is only valid on reasoning parts`)
          if (item !== null && typeof item !== "string")
            fail("history_unknown_state", `${where}.reasoningEncryptedContent must be a string or null`)
          state.encrypted = { value: item }
          state.present = true
          break
        case "custom":
          fail("history_unknown_state", `${where}.custom tool state is not portable`)
        case "detail":
          fail("history_unknown_state", `${where}.detail media state is not portable`)
        default:
          fail("history_unknown_state", `${where} has unsupported field ${JSON.stringify(key)}`)
      }
    }
  }
  return state
}

function assertJsonSafe(value, where, seen = new WeakSet()) {
  if (value === null) return
  const type = typeof value
  if (type === "string" || type === "boolean") return
  if (type === "number") {
    if (!Number.isFinite(value)) fail("history_invalid", `${where} must be a finite JSON number`)
    return
  }
  if (type === "undefined") fail("history_invalid", `${where} must not contain undefined`)
  if (type !== "object") fail("history_invalid", `${where} must contain only JSON-safe values`)

  const object = value
  if (seen.has(object)) fail("history_invalid", `${where} must not contain cycles`)
  seen.add(object)
  if (Array.isArray(value)) {
    for (let index = 0; index < value.length; index++) assertJsonSafe(value[index], `${where}[${index}]`, seen)
  } else {
    const prototype = Object.getPrototypeOf(value)
    if (prototype !== Object.prototype && prototype !== null)
      fail("history_invalid", `${where} must contain only plain JSON objects`)
    for (const [key, item] of Object.entries(value)) {
      if (item === undefined) fail("history_invalid", `${where}.${key} must not be undefined`)
      assertJsonSafe(item, `${where}.${key}`, seen)
    }
  }
  seen.delete(object)
}

function assertOnlyKeys(value, allowed, where) {
  if (!isRecord(value)) fail("history_invalid", `${where} must be an object`)
  for (const [key, item] of Object.entries(value)) {
    // Real canonical objects can carry explicit `key: undefined` fields. They
    // are absent after JSON serialization, not dropped content.
    if (item === undefined) continue
    if (!allowed.has(key)) fail("history_invalid", `${where} has unsupported field ${JSON.stringify(key)}`)
  }
}

function assertRecord(value, where) {
  if (!isRecord(value)) fail("history_invalid", `${where} must be an object`)
  return value
}

function optionalString(value, where) {
  if (value === undefined) return undefined
  return requiredString(value, where)
}

function requiredString(value, where) {
  if (typeof value !== "string" || value.length === 0 || value.length > 256)
    fail("history_invalid", `${where} must be a non-empty string of at most 256 characters`)
  return value
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function assertTrustedAssistant(message, where, providerKey) {
  for (let index = 0; index < message.content.length; index++) {
    const part = message.content[index]
    if (!isRecord(part)) fail("context_unavailable", `${where}.content[${index}] is not representable`)
    if (part.type === "text") {
      if (typeof part.text !== "string") fail("history_invalid", `${where}.content[${index}].text must be a string`)
      continue
    }
    if (part.type === "reasoning") {
      if (typeof part.text !== "string") fail("history_invalid", `${where}.content[${index}].text must be a string`)
      if (!isRecord(part.providerMetadata) || !isRecord(part.providerMetadata[providerKey]))
        fail("context_unavailable", `${where}.content[${index}] reasoning has no replayable provider state`)
      continue
    }
    if (part.type === "tool-call") {
      if (part.providerExecuted === true)
        fail("context_unavailable", `${where}.content[${index}] is a provider-executed tool call`)
      if (part.namespace !== undefined)
        fail("context_unavailable", `${where}.content[${index}] custom tool namespaces are not representable`)
      const own = isRecord(part.providerMetadata) ? part.providerMetadata[providerKey] : undefined
      if (isRecord(own) && own.custom === true)
        fail("context_unavailable", `${where}.content[${index}] custom tool state is not representable`)
      requiredString(part.id, `${where}.content[${index}].id`)
      requiredString(part.name, `${where}.content[${index}].name`)
      continue
    }
    if (part.type === "tool-result")
      fail("history_invalid", `${where}.content[${index}] tool-result is not valid assistant content`)
    fail("context_unavailable", `${where}.content[${index}] has no representable native form`)
  }
}

function registerToolCalls(content, calls, where) {
  for (let index = 0; index < content.length; index++) {
    const part = content[index]
    if (!isRecord(part)) continue
    if (part.type === "tool-call" && typeof part.id === "string" && typeof part.name === "string") {
      if (calls.has(part.id)) fail("history_tool_sequence", `${where}.content[${index}].id is a duplicate tool call id`)
      calls.set(part.id, { name: part.name, output: false })
    }
    if (part.type === "tool-result" && typeof part.id === "string") {
      const call = calls.get(part.id)
      if (call) call.output = true
    }
  }
}

function projectPlainMessage(message, role, id, where) {
  const content = []
  for (let index = 0; index < message.content.length; index++) {
    const part = assertRecord(message.content[index], `${where}.content[${index}]`)
    // A reasoning-effort update is backend generation state, not visible
    // content. It is dropped like other provider bookkeeping.
    if (part.type === "effort") continue
    if (part.type !== "text" || typeof part.text !== "string")
      fail("context_unavailable", `${where}.content[${index}] has no plaintext representation`)
    // An empty text part carries no visible content and would produce an
    // empty wire message for system/developer roles.
    if (part.text.length === 0) continue
    content.push({ type: "text", text: part.text })
  }
  return withLocalMetadata({ ...(id === undefined ? {} : { id }), role, content }, message, where)
}

function projectAssistantMessage(message, id, where, calls) {
  const content = []
  let omittedReasoning = 0
  for (let index = 0; index < message.content.length; index++) {
    const part = assertRecord(message.content[index], `${where}.content[${index}]`)
    const at = `${where}.content[${index}]`
    if (part.type === "text") {
      if (typeof part.text !== "string") fail("history_invalid", `${at}.text must be a string`)
      content.push({ type: "text", text: part.text })
      continue
    }
    if (part.type === "reasoning") {
      if (typeof part.text !== "string") fail("history_invalid", `${at}.text must be a string`)
      // No plaintext means only ciphertext/provider state. It cannot be
      // decrypted or invented, so it is omitted from the new context.
      if (part.text.length === 0) {
        omittedReasoning++
        continue
      }
      content.push({ type: "text", text: historyReasoningText(part.text) })
      continue
    }
    if (part.type === "tool-call") {
      if (part.providerExecuted === true)
        fail("context_unavailable", `${at} is a provider-executed tool call`)
      const callID = requiredString(part.id, `${at}.id`)
      const name = requiredString(part.name, `${at}.name`)
      if (calls.has(callID)) fail("history_tool_sequence", `${at}.id is a duplicate tool call id`)
      let input
      if (part.input !== undefined) input = cloneJson(part.input, `${at}.input`)
      calls.set(callID, { name, output: false })
      content.push({ type: "tool-call", id: callID, name, ...(input === undefined ? {} : { input }) })
      continue
    }
    if (part.type === "compaction")
      fail("context_unavailable", `${at} is backend context state with no plaintext representation`)
    if (part.type === "effort") continue
    if (part.type === "media")
      fail("context_unavailable", `${at} media has no plaintext representation`)
    if (part.type === "tool-result")
      fail("history_invalid", `${at} tool-result is not valid assistant content`)
    fail("context_unavailable", `${at}.type ${JSON.stringify(String(part.type))} has no plaintext representation`)
  }

  if (content.length === 0) return { message: undefined, omittedReasoning }
  return {
    message: withLocalMetadata({ ...(id === undefined ? {} : { id }), role: "assistant", content }, message, where),
    omittedReasoning,
  }
}

function projectToolMessage(message, id, where, calls) {
  const content = []
  for (let index = 0; index < message.content.length; index++) {
    const part = assertRecord(message.content[index], `${where}.content[${index}]`)
    const at = `${where}.content[${index}]`
    if (part.type !== "tool-result")
      fail("context_unavailable", `${at} is not a tool result`)
    if (part.providerExecuted === true) fail("context_unavailable", `${at} is a provider-executed tool result`)
    const callID = requiredString(part.id, `${at}.id`)
    const name = requiredString(part.name, `${at}.name`)
    const call = calls.get(callID)
    if (!call) fail("history_tool_sequence", `${at}.id has no matching tool call`)
    if (call.output) fail("history_tool_sequence", `${at}.id is answered more than once`)
    if (call.name !== name) fail("history_tool_sequence", `${at}.name does not match the tool call name`)
    content.push({
      type: "tool-result",
      id: callID,
      name,
      result: projectToolResult(part.result, `${at}.result`),
    })
    call.output = true
  }
  return withLocalMetadata({ ...(id === undefined ? {} : { id }), role: "tool", content }, message, where)
}

function projectToolResult(value, where) {
  const result = assertRecord(value, where)
  if (result.type === "json" || result.type === "error")
    return { type: result.type, value: cloneJson(result.value, `${where}.value`) }
  if (result.type === "text") {
    if (typeof result.value !== "string") fail("history_invalid", `${where}.value must be a string`)
    return { type: "text", value: result.value }
  }
  if (result.type === "content") {
    if (!Array.isArray(result.value) || result.value.length === 0)
      fail("history_invalid", `${where}.value must be a non-empty array`)
    const items = []
    for (let index = 0; index < result.value.length; index++) {
      const item = result.value[index]
      if (!isRecord(item) || item.type !== "text" || typeof item.text !== "string")
        fail("context_unavailable", `${where}.value[${index}] has non-text tool content`)
      items.push({ type: "text", text: item.text })
    }
    return { type: "content", value: items }
  }
  fail("context_unavailable", `${where}.type ${JSON.stringify(String(result.type))} has no plaintext representation`)
}

function withLocalMetadata(target, message, where) {
  if (message.metadata === undefined) return target
  return { ...target, metadata: cloneJson(message.metadata, `${where}.metadata`) }
}

/** Clone a JSON-safe value without sharing any source object. */
function cloneValue(value, seen = new WeakSet()) {
  if (value === null) return null
  const type = typeof value
  if (type === "string" || type === "boolean") return value
  if (type === "number") {
    if (!Number.isFinite(value)) fail("history_invalid", "history contains a non-finite number")
    return value
  }
  if (type === "undefined") return undefined
  if (type !== "object") fail("history_invalid", "history contains a non-JSON value")
  const object = value
  if (seen.has(object)) fail("history_invalid", "history must not contain cycles")
  seen.add(object)
  let result
  if (Array.isArray(object)) {
    result = object.map((item) => cloneValue(item, seen))
  } else {
    // A JSON object may legally carry a `__proto__` own key. Plain assignment
    // would trigger the inherited setter and silently drop the field, so every
    // key becomes its own enumerable data property on an ordinary object.
    result = {}
    for (const key of Object.keys(object)) {
      const item = object[key]
      if (item === undefined) continue
      Object.defineProperty(result, key, {
        value: cloneValue(item, seen),
        enumerable: true,
        writable: true,
        configurable: true,
      })
    }
  }
  seen.delete(object)
  return result
}

function cloneJson(value, where) {
  if (value === undefined) return undefined
  try {
    return cloneValue(value)
  } catch (error) {
    if (error?.code === "history_invalid") fail("history_invalid", `${where} must be JSON-safe`)
    throw error
  }
}

const ROLES = new Set(["system", "user", "assistant", "tool"])
const MESSAGE_KEYS = new Set(["id", "role", "content", "metadata", "providerMetadata", "native"])
const TEXT_PART_KEYS = new Set(["type", "text", "cache", "metadata", "providerMetadata"])
const REASONING_PART_KEYS = new Set(["type", "text", "encrypted", "cache", "metadata", "providerMetadata"])
const TOOL_CALL_PART_KEYS = new Set([
  "type",
  "id",
  "name",
  "namespace",
  "input",
  "providerExecuted",
  "cache",
  "metadata",
  "providerMetadata",
])
const TOOL_RESULT_PART_KEYS = new Set([
  "type",
  "id",
  "name",
  "namespace",
  "result",
  "providerExecuted",
  "cache",
  "metadata",
  "providerMetadata",
])
const TOOL_RESULT_VALUE_KEYS = new Set(["type", "value"])
const TOOL_CONTENT_KEYS = new Set(["type", "text"])

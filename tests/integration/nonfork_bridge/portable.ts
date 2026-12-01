import { Schema } from "effect"
import { Message } from "@opencode/ai/effect"

/**
 * Validates the canonical @opencode/ai message history before the runtime
 * lowers it for an upstream protocol. It accepts only the portable subset:
 * full text, function calls, function results, and the call-id association.
 *
 * Provider-owned replay state is rejected rather than dropped: reasoning and
 * encrypted reasoning, compaction/checkpoint items, phase, cache lineage,
 * item references, and unknown parts/fields. The input is never modified.
 *
 * Source anchors:
 * - packages/ai/src/schema/messages.ts (Message/ContentPart public schema)
 * - packages/ai/src/protocols/open-responses.ts lowerMessages (system, user,
 *   assistant, tool lowering; reasoning/compaction/media/tool handling)
 * - packages/core/src/session/runner/to-llm-message.ts (real canonical
 *   messages carry local metadata; providerMetadata is the provider state)
 */
export function validatePortableHistory(messages: readonly unknown[]): void {
  if (!Array.isArray(messages)) fail("messages must be an array")

  const calls = new Map<string, { name: string; output: boolean }>()
  for (let index = 0; index < messages.length; index++) {
    const where = `messages[${index}]`
    const message = decodeMessage(messages[index], where)
    validateMessage(message, where, calls)
  }

  for (const [id, call] of calls) {
    if (!call.output) fail(`tool call ${JSON.stringify(id)} has no matching tool result`)
  }
}

function decodeMessage(value: unknown, where: string): Message {
  // The public Message schema ignores excess properties. Check the original
  // object first so provider state cannot be dropped by the constructor, then
  // still run the real schema decode for the remaining shape/type checks.
  validateRawMessage(value, where)
  try {
    return Schema.decodeUnknownSync(Message)(value)
  } catch {
    // Do not rethrow the schema error: it can include message content.
    fail(`${where} is not a public @opencode/ai Message`)
  }
}

function validateRawMessage(value: unknown, where: string): void {
  if (!isRecord(value)) fail(`${where} is not a public @opencode/ai Message`)
  assertOnlyKeys(value, MESSAGE_KEYS, where)
  if (value.native !== undefined) fail(`${where}.native is provider replay state and is not portable`)
  if (value.metadata !== undefined && !isRecord(value.metadata))
    fail(`${where}.metadata must be a record when present`)
  assertPortableProviderMetadata(value.providerMetadata, `${where}.providerMetadata`)
  if (!Array.isArray(value.content)) fail(`${where}.content must be an array`)
  for (let index = 0; index < value.content.length; index++)
    validateRawPart(value.content[index], `${where}.content[${index}]`)
}

function validateRawPart(part: unknown, where: string): void {
  if (!isRecord(part)) fail(`${where} must be an object`)

  if (part.type === "text") {
    assertOnlyKeys(part, TEXT_PART_KEYS, where)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    return
  }

  if (part.type === "tool-call") {
    assertOnlyKeys(part, TOOL_CALL_PART_KEYS, where)
    if (part.namespace !== undefined) fail(`${where}.namespace is not portable`)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    if (part.providerExecuted === true) fail(`${where} is a provider-executed tool call and is not portable`)
    return
  }

  if (part.type === "tool-result") {
    assertOnlyKeys(part, TOOL_RESULT_PART_KEYS, where)
    if (part.namespace !== undefined) fail(`${where}.namespace is not portable`)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    if (part.providerExecuted === true) fail(`${where} is a provider-executed tool result and is not portable`)
    validateRawToolResult(part.result, `${where}.result`)
    return
  }
}

function validateRawToolResult(value: unknown, where: string): void {
  if (!isRecord(value)) fail(`${where} must be a tool result object`)
  assertOnlyKeys(value, TOOL_RESULT_VALUE_KEYS, where)
  if (value.type !== "content") return
  if (!Array.isArray(value.value) || value.value.length === 0)
    fail(`${where}.value must be a non-empty content array`)
  for (let index = 0; index < value.value.length; index++) {
    const item = value.value[index]
    if (!isRecord(item)) fail(`${where}.value[${index}] must be an object`)
    if (item.type !== "text" || typeof item.text !== "string")
      fail(`${where}.value[${index}] is not portable tool text content`)
    assertOnlyKeys(item, TOOL_CONTENT_KEYS, `${where}.value[${index}]`)
  }
}

type CallState = Map<string, { name: string; output: boolean }>

function validateMessage(message: Message, where: string, calls: CallState): void {
  assertOnlyKeys(message, MESSAGE_KEYS, where)

  if (message.native !== undefined) fail(`${where}.native is provider replay state and is not portable`)
  if (message.metadata !== undefined && !isRecord(message.metadata))
    fail(`${where}.metadata must be a record when present`)
  assertPortableProviderMetadata(message.providerMetadata, `${where}.providerMetadata`)

  if (message.id !== undefined && (typeof message.id !== "string" || message.id.length === 0))
    fail(`${where}.id must be a non-empty string when present`)
  if (message.role !== "system" && message.role !== "user" && message.role !== "assistant" && message.role !== "tool")
    fail(`${where}.role ${JSON.stringify(message.role)} is not portable`)
  if (message.content.length === 0) fail(`${where}.content must not be empty`)

  for (let index = 0; index < message.content.length; index++)
    validatePart(message.content[index], message.role, `${where}.content[${index}]`, calls)
}

function validatePart(part: unknown, role: Message["role"], where: string, calls: CallState): void {
  if (!isRecord(part)) fail(`${where} must be an object`)

  if (part.type === "text") {
    assertOnlyKeys(part, TEXT_PART_KEYS, where)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    if (typeof part.text !== "string") fail(`${where}.text must be a string`)
    if (role !== "system" && role !== "user" && role !== "assistant")
      fail(`${where} text is not valid in a ${role} message`)
    return
  }

  if (part.type === "tool-call") {
    assertOnlyKeys(part, TOOL_CALL_PART_KEYS, where)
    if (role !== "assistant") fail(`${where} tool-call is only portable in an assistant message`)
    if (part.namespace !== undefined) fail(`${where}.namespace is not portable`)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    if (part.providerExecuted === true) fail(`${where} is a provider-executed tool call and is not portable`)
    if (part.providerExecuted !== undefined && part.providerExecuted !== false)
      fail(`${where}.providerExecuted must be a boolean`)
    if (typeof part.id !== "string" || part.id.length === 0) fail(`${where}.id must be a non-empty string`)
    if (typeof part.name !== "string" || part.name.length === 0) fail(`${where}.name must be a non-empty string`)
    if (part.input !== undefined) assertJsonSafe(part.input, `${where}.input`)
    if (calls.has(part.id)) fail(`${where}.id ${JSON.stringify(part.id)} is a duplicate tool call id`)
    calls.set(part.id, { name: part.name, output: false })
    return
  }

  if (part.type === "tool-result") {
    assertOnlyKeys(part, TOOL_RESULT_PART_KEYS, where)
    if (role !== "tool") fail(`${where} tool-result is only portable in a tool message`)
    if (part.namespace !== undefined) fail(`${where}.namespace is not portable`)
    if (part.cache !== undefined) fail(`${where}.cache is cache lineage and is not portable`)
    if (part.metadata !== undefined) fail(`${where}.metadata is not portable`)
    assertPortableProviderMetadata(part.providerMetadata, `${where}.providerMetadata`)
    if (part.providerExecuted === true) fail(`${where} is a provider-executed tool result and is not portable`)
    if (part.providerExecuted !== undefined && part.providerExecuted !== false)
      fail(`${where}.providerExecuted must be a boolean`)
    if (typeof part.id !== "string" || part.id.length === 0) fail(`${where}.id must be a non-empty string`)
    if (typeof part.name !== "string" || part.name.length === 0) fail(`${where}.name must be a non-empty string`)

    const call = calls.get(part.id)
    if (!call) fail(`${where}.id ${JSON.stringify(part.id)} has no matching tool call`)
    if (call.output) fail(`${where}.id ${JSON.stringify(part.id)} has more than one tool result`)
    if (call.name !== part.name) fail(`${where}.name does not match the tool call name`)
    validateToolResult(part.result, `${where}.result`)
    call.output = true
    return
  }

  fail(`${where}.type ${JSON.stringify(part.type)} is not portable`)
}

function validateToolResult(value: unknown, where: string): void {
  if (!isRecord(value)) fail(`${where} must be a tool result object`)
  assertOnlyKeys(value, TOOL_RESULT_VALUE_KEYS, where)

  if (value.type === "json") {
    assertJsonSafe(value.value, `${where}.value`)
    return
  }
  if (value.type === "text") {
    if (typeof value.value !== "string") fail(`${where}.value must be a string for a text result`)
    return
  }
  if (value.type === "error") {
    assertJsonSafe(value.value, `${where}.value`)
    return
  }
  if (value.type === "content") {
    if (!Array.isArray(value.value) || value.value.length === 0)
      fail(`${where}.value must be a non-empty content array`)
    for (let index = 0; index < value.value.length; index++) {
      const item = value.value[index]
      if (!isRecord(item)) fail(`${where}.value[${index}] must be an object`)
      if (item.type !== "text" || typeof item.text !== "string")
        fail(`${where}.value[${index}] is not portable tool text content`)
      assertOnlyKeys(item, TOOL_CONTENT_KEYS, `${where}.value[${index}]`)
    }
    return
  }

  fail(`${where}.type ${JSON.stringify(value.type)} is not portable`)
}

function assertPortableProviderMetadata(value: unknown, where: string): void {
  if (value === undefined) return
  if (!isRecord(value)) fail(`${where} must be a record`)

  for (const [provider, state] of Object.entries(value)) {
    const at = `${where}[${JSON.stringify(provider)}]`
    if (!isRecord(state)) fail(`${at} must be a record`)
    assertOnlyKeys(state, PROVIDER_METADATA_KEYS, at)
    if (state.itemId !== undefined && (typeof state.itemId !== "string" || state.itemId.length === 0))
      fail(`${at}.itemId must be a non-empty string when present`)
    if (state.status !== undefined && state.status !== "completed")
      fail(`${at}.status must be completed; other statuses are not portable`)
  }
}

function assertJsonSafe(value: unknown, where: string, seen = new WeakSet<object>()): void {
  if (value === null) return
  const type = typeof value
  if (type === "string" || type === "boolean") return
  if (type === "number") {
    if (!Number.isFinite(value)) fail(`${where} must be a finite JSON number`)
    return
  }
  if (type === "undefined") fail(`${where} must not contain undefined`)
  if (type !== "object") fail(`${where} must contain only JSON-safe values`)

  const object = value as object
  if (seen.has(object)) fail(`${where} must not contain cycles`)
  seen.add(object)
  if (Array.isArray(value)) {
    for (let index = 0; index < value.length; index++) assertJsonSafe(value[index], `${where}[${index}]`, seen)
  } else {
    const prototype = Object.getPrototypeOf(value)
    if (prototype !== Object.prototype && prototype !== null)
      fail(`${where} must contain only plain JSON objects`)
    for (const [key, item] of Object.entries(value)) {
      if (item === undefined) fail(`${where}.${key} must not be undefined`)
      assertJsonSafe(item, `${where}.${key}`, seen)
    }
  }
  seen.delete(object)
}

function assertOnlyKeys(value: unknown, allowed: ReadonlySet<string>, where: string): void {
  if (!isRecord(value)) fail(`${where} must be an object`)
  for (const [key, item] of Object.entries(value)) {
    // Real canonical/in-memory objects can carry explicit `key: undefined`
    // fields. They are absent after JSON serialization, not dropped content.
    if (item === undefined) continue
    if (!allowed.has(key)) fail(`${where} has unsupported field ${JSON.stringify(key)}`)
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(message: string): never {
  throw new Error(`nonfork-bridge portable history: ${message}`)
}

const MESSAGE_KEYS = new Set(["id", "role", "content", "metadata", "providerMetadata", "native"])
const TEXT_PART_KEYS = new Set(["type", "text", "cache", "metadata", "providerMetadata"])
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
const PROVIDER_METADATA_KEYS = new Set(["itemId", "status"])

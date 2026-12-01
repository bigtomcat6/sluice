/**
 * Wire-level validation for the bridge. The provider has already validated the
 * canonical history before lowering; this pass rejects non-portable provider
 * state that would otherwise reach the resolver or an upstream.
 */
export type ManagedWire = Readonly<Record<string, unknown>>

const ALLOWED_TOP = new Set([
  "model",
  "input",
  "instructions",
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

const STATEFUL = new Set([
  "prompt_cache_key",
  "previous_response_id",
  "conversation",
  "metadata",
  "safety_identifier",
  "context_management",
  "store_options",
  "stream_options",
])

export function validateManagedWire(value: unknown, expectedModel: string): ManagedWire {
  if (!isRecord(value)) fail("body must be a JSON object")
  for (const key of Object.keys(value)) {
    if (STATEFUL.has(key)) fail(`body.${key} is provider/cache state and is not portable`)
    if (!ALLOWED_TOP.has(key)) fail(`body.${key} is not a portable request field`)
  }
  if (value.model !== expectedModel) fail("body.model does not match the managed model")
  if (value.stream !== true) fail("body.stream must be true")
  if (value.store !== false) fail("body.store must be false")
  if (value.instructions !== undefined && typeof value.instructions !== "string")
    fail("body.instructions must be a string")
  if (value.include !== undefined && (!Array.isArray(value.include) || value.include.length !== 0))
    fail("body.include must be empty; encrypted reasoning is not portable")
  if (!Array.isArray(value.input) || value.input.length === 0) fail("body.input must be a non-empty array")

  const calls = new Map<string, boolean>()
  let userMessages = 0
  value.input.forEach((item, index) => {
    const where = `body.input[${index}]`
    if (!isRecord(item)) fail(`${where} must be an object`)
    if (item.type === "message") {
      userMessages += messageItem(item, where)
      return
    }
    if (item.type === "function_call") {
      callItem(item, where, calls)
      return
    }
    if (item.type === "function_call_output") {
      outputItem(item, where, calls)
      return
    }
    fail(`${where}.type is not portable`)
  })
  if (userMessages === 0) fail("body.input must contain a user message")
  for (const [callID, answered] of calls) if (!answered) fail(`function call ${callID} has no matching output`)

  if (value.tools !== undefined) tools(value.tools)
  if (value.tool_choice !== undefined) toolChoice(value.tool_choice, value.tools !== undefined)
  if (value.reasoning !== undefined) reasoning(value.reasoning)
  if (value.text !== undefined) text(value.text)
  return value
}

function messageItem(item: Record<string, unknown>, where: string): number {
  assertKeys(item, ["type", "role", "id", "status", "content"], where)
  if (item.status !== undefined && item.status !== "completed")
    fail(`${where}.status must be completed; other statuses are not portable`)
  if (item.id !== undefined && (typeof item.id !== "string" || item.id === ""))
    fail(`${where}.id must be a non-empty string`)
  if (item.role !== "user" && item.role !== "assistant" && item.role !== "system" && item.role !== "developer")
    fail(`${where}.role is not portable`)
  if (typeof item.content === "string") {
    if (item.content.length === 0) fail(`${where}.content must not be empty`)
    return item.role === "user" ? 1 : 0
  }
  if (!Array.isArray(item.content) || item.content.length === 0) fail(`${where}.content must not be empty`)
  const partType = item.role === "assistant" ? "output_text" : "input_text"
  for (let index = 0; index < item.content.length; index++) {
    const part = item.content[index]
    if (!isRecord(part)) fail(`${where}.content[${index}] must be an object`)
    assertKeys(part, ["type", "text"], `${where}.content[${index}]`)
    if (part.type !== partType || typeof part.text !== "string")
      fail(`${where}.content[${index}] must be a ${partType} text part`)
  }
  return item.role === "user" ? 1 : 0
}

function callItem(item: Record<string, unknown>, where: string, calls: Map<string, boolean>): void {
  assertKeys(item, ["type", "id", "call_id", "name", "arguments"], where)
  if (typeof item.call_id !== "string" || item.call_id === "") fail(`${where}.call_id must be a non-empty string`)
  if (typeof item.name !== "string" || item.name === "") fail(`${where}.name must be a non-empty string`)
  if (item.id !== undefined && (typeof item.id !== "string" || item.id === ""))
    fail(`${where}.id must be a non-empty string`)
  if (typeof item.arguments !== "string") fail(`${where}.arguments must be a JSON string`)
  try {
    JSON.parse(item.arguments)
  } catch {
    fail(`${where}.arguments must be valid JSON`)
  }
  if (calls.has(item.call_id)) fail(`${where}.call_id is duplicated`)
  calls.set(item.call_id, false)
}

function outputItem(item: Record<string, unknown>, where: string, calls: Map<string, boolean>): void {
  assertKeys(item, ["type", "call_id", "output"], where)
  if (typeof item.call_id !== "string" || item.call_id === "") fail(`${where}.call_id must be a non-empty string`)
  const answered = calls.get(item.call_id)
  if (answered === undefined) fail(`${where}.call_id has no matching function call`)
  if (answered) fail(`${where}.call_id is answered more than once`)
  if (typeof item.output === "string") {
    calls.set(item.call_id, true)
    return
  }
  if (!Array.isArray(item.output) || item.output.length === 0)
    fail(`${where}.output must be text or a non-empty text part array`)
  for (let index = 0; index < item.output.length; index++) {
    const part = item.output[index]
    if (!isRecord(part)) fail(`${where}.output[${index}] must be an object`)
    assertKeys(part, ["type", "text"], `${where}.output[${index}]`)
    if (part.type !== "input_text" || typeof part.text !== "string")
      fail(`${where}.output[${index}] must be an input_text part; media tool output is not portable`)
  }
  calls.set(item.call_id, true)
}

function tools(value: unknown): void {
  if (!Array.isArray(value)) fail("body.tools must be an array")
  for (let index = 0; index < value.length; index++) {
    const tool = value[index]
    const where = `body.tools[${index}]`
    if (!isRecord(tool)) fail(`${where} must be an object`)
    assertKeys(tool, ["type", "name", "description", "parameters", "strict"], where)
    if (tool.type !== "function") fail(`${where}.type must be function; custom/hosted tools are not portable`)
    if (typeof tool.name !== "string" || tool.name === "") fail(`${where}.name must be a non-empty string`)
    if (typeof tool.description !== "string") fail(`${where}.description must be a string`)
    if (!isRecord(tool.parameters)) fail(`${where}.parameters must be an object`)
    if (tool.strict !== undefined && typeof tool.strict !== "boolean") fail(`${where}.strict must be a boolean`)
  }
}

function toolChoice(value: unknown, hasTools: boolean): void {
  if (value === "auto" || value === "none" || value === "required") {
    if (!hasTools) fail("body.tool_choice requires body.tools")
    return
  }
  if (!isRecord(value)) fail("body.tool_choice is invalid")
  assertKeys(value, ["type", "name"], "body.tool_choice")
  if (value.type !== "function" || typeof value.name !== "string" || value.name === "")
    fail("body.tool_choice must name a function tool")
}

function reasoning(value: unknown): void {
  if (!isRecord(value)) fail("body.reasoning must be an object")
  assertKeys(value, ["effort", "summary"], "body.reasoning")
  if (value.effort !== undefined && typeof value.effort !== "string") fail("body.reasoning.effort must be a string")
  if (value.effort === "pro") fail("body.reasoning.effort pro is not portable")
  if (
    value.summary !== undefined &&
    value.summary !== "auto" &&
    value.summary !== "concise" &&
    value.summary !== "detailed"
  )
    fail("body.reasoning.summary is invalid")
}

function text(value: unknown): void {
  if (!isRecord(value)) fail("body.text must be an object")
  assertKeys(value, ["verbosity"], "body.text")
  if (value.verbosity !== undefined && !["low", "medium", "high"].includes(String(value.verbosity)))
    fail("body.text.verbosity is invalid")
}

function assertKeys(value: Record<string, unknown>, allowed: readonly string[], where: string): void {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) fail(`${where}.${key} is not portable`)
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(message: string): never {
  throw new Error(`nonfork-bridge wire: ${message}`)
}

/**
 * Wire validation before any credential resolution, Core claim or upstream
 * send. The provider has already lowered the canonical history; this pass
 * accepts only portable Responses request fields and preserves known provider
 * state exactly:
 *
 * - assistant `phase` (commentary, final_answer or explicit null)
 * - reasoning `summary` and `encrypted_content` (ciphertext or explicit null)
 * - complete function call/result pairs
 *
 * Unknown/provider state, cache lineage, compaction, custom tools, media and
 * non-HTTP forms fail closed. The input object is never modified.
 */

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

export function validateManagedWire(value, expectedModel) {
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
  if (value.include !== undefined) {
    if (!Array.isArray(value.include) || value.include.length > 1 || (value.include.length === 1 && value.include[0] !== "reasoning.encrypted_content"))
      fail("body.include must be empty or contain only reasoning.encrypted_content")
  }
  if (!Array.isArray(value.input) || value.input.length === 0) fail("body.input must be a non-empty array")

  const calls = new Map()
  let userMessages = 0
  value.input.forEach((item, index) => {
    const where = `body.input[${index}]`
    if (!isRecord(item)) fail(`${where} must be an object`)
    switch (item.type) {
      case "message":
        userMessages += messageItem(item, where)
        return
      case "reasoning":
        reasoningItem(item, where)
        return
      case "function_call":
        callItem(item, where, calls)
        return
      case "function_call_output":
        outputItem(item, where, calls)
        return
      case "compaction":
        fail(`${where} compaction items are provider state and are not portable`)
      case "configuration_update":
        fail(`${where} effort updates are not portable`)
      case "custom_tool_call":
      case "custom_tool_call_output":
        fail(`${where} custom tools are not portable`)
      default:
        fail(`${where}.type is not portable`)
    }
  })
  if (userMessages === 0) fail("body.input must contain a user message")
  for (const [callID, answered] of calls) if (!answered) fail(`function call ${callID} has no matching output`)

  if (value.tools !== undefined) tools(value.tools)
  if (value.tool_choice !== undefined) toolChoice(value.tool_choice, value.tools !== undefined)
  if (value.reasoning !== undefined) reasoning(value.reasoning)
  if (value.text !== undefined) text(value.text)
  return value
}

function messageItem(item, where) {
  assertKeys(item, ["type", "role", "id", "status", "content", "phase"], where)
  if (item.status !== undefined && item.status !== "completed")
    fail(`${where}.status must be completed; other statuses are not portable`)
  if (item.id !== undefined && (typeof item.id !== "string" || item.id === ""))
    fail(`${where}.id must be a non-empty string`)
  if (!["user", "assistant", "system", "developer"].includes(item.role)) fail(`${where}.role is not portable`)
  if (item.phase !== undefined) {
    if (item.role !== "assistant") fail(`${where}.phase is only valid on assistant messages`)
    if (item.phase !== null && item.phase !== "commentary" && item.phase !== "final_answer")
      fail(`${where}.phase must be null, commentary, or final_answer`)
  }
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

function reasoningItem(item, where) {
  assertKeys(item, ["type", "id", "summary", "encrypted_content"], where)
  if (item.id !== undefined && (typeof item.id !== "string" || item.id === ""))
    fail(`${where}.id must be a non-empty string`)
  if (!Array.isArray(item.summary)) fail(`${where}.summary must be an array`)
  for (let index = 0; index < item.summary.length; index++) {
    const part = item.summary[index]
    if (!isRecord(part)) fail(`${where}.summary[${index}] must be an object`)
    assertKeys(part, ["type", "text"], `${where}.summary[${index}]`)
    if (part.type !== "summary_text" || typeof part.text !== "string")
      fail(`${where}.summary[${index}] must be a summary_text part`)
  }
  if (item.encrypted_content !== undefined && item.encrypted_content !== null && typeof item.encrypted_content !== "string")
    fail(`${where}.encrypted_content must be a string or null when present`)
}

function callItem(item, where, calls) {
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

function outputItem(item, where, calls) {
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

function tools(value) {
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

function toolChoice(value, hasTools) {
  if (value === "auto" || value === "none" || value === "required") {
    if (!hasTools) fail("body.tool_choice requires body.tools")
    return
  }
  if (!isRecord(value)) fail("body.tool_choice is invalid")
  assertKeys(value, ["type", "name"], "body.tool_choice")
  if (value.type !== "function" || typeof value.name !== "string" || value.name === "")
    fail("body.tool_choice must name a function tool")
}

function reasoning(value) {
  if (!isRecord(value)) fail("body.reasoning must be an object")
  assertKeys(value, ["effort", "summary", "mode", "context"], "body.reasoning")
  if (value.effort !== undefined && typeof value.effort !== "string") fail("body.reasoning.effort must be a string")
  if (value.effort === "pro") fail("body.reasoning.effort pro is not portable")
  if (value.summary !== undefined && !["auto", "concise", "detailed"].includes(value.summary))
    fail("body.reasoning.summary is invalid")
  if (value.mode !== undefined && value.mode !== "standard") fail("body.reasoning.mode must be standard")
  if (value.context !== undefined && !["auto", "current_turn", "all_turns"].includes(value.context))
    fail("body.reasoning.context is invalid")
}

function text(value) {
  if (!isRecord(value)) fail("body.text must be an object")
  assertKeys(value, ["verbosity"], "body.text")
  if (value.verbosity !== undefined && !["low", "medium", "high"].includes(String(value.verbosity)))
    fail("body.text.verbosity is invalid")
}

function assertKeys(value, allowed, where) {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) fail(`${where}.${key} is not portable`)
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(message) {
  throw new Error(`managed wire: ${message}`)
}

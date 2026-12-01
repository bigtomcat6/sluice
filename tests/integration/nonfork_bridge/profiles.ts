import { Schema } from "effect"
import { Connection } from "@opencode/schema/connection"
import { Credential } from "@opencode/schema/credential"
import { METHODS, type Method, type SessionIdentity, type SubscriptionTarget } from "./contract"

export { validatePortableHistory } from "./portable"

/**
 * Method policy for the three OpenAI OAuth methods. These are literal copies
 * of the fixed OpenCode 2.2.5 plugin behavior, not a new interpretation:
 *
 * - packages/core/src/plugin/provider/chatgpt.ts
 *   fallbackModels (current token-sharing allow-list), methodID
 *   chatgpt-token-sharing, `baseURL: https://api.openai.com/v1`, transport
 *   http, compaction summary, supportsEffortUpdates false, "pro" disabled, and
 *   the session-id/thread-id/x-client-request-id model.request headers.
 * - packages/core/src/plugin/provider/openai.ts
 *   codexBaseURL https://chatgpt.com/backend-api/codex, methodIDs
 *   chatgpt-browser/chatgpt-headless, codexDisallowed gpt-5.6, the
 *   major/minor model gate, originator/x-codex-beta-features/
 *   chatgpt-account-id provider headers, session-id affinity header, and
 *   deleting maxTokens for context/compaction requests.
 * - packages/ai/src/protocols/openai-responses.ts
 *   DEFAULT_BASE_URL https://api.openai.com/v1, PATH /responses, HTTP SSE body
 *   stream:true, supportsEffortUpdates/pro exclusions, and the route defaults
 *   store:false (include is deliberately not copied; core/runtime owns include).
 * - packages/ai/src/protocols/open-responses.ts
 *   PATH /responses, core body fields, instructions lowering, and the input
 *   item shapes reused by the wire validator.
 * - packages/schema/src/credential.ts and connection.ts plus
 *   packages/plugin/src/effect/integration.ts
 *   the public ConnectionInfo and Credential.Value shapes returned by
 *   connection.active/resolve. ConnectionInfo.method only says key/oauth/
 *   external; the method ID is checked separately on the credential.
 * - packages/core/src/session/affinity.ts
 *   children/forked sessions share the affinity root. The plugin derives
 *   SessionIdentity.affinity from public `ctx.session.get` data using the same
 *   `parentID ?? fork.sessionID ?? id` rule; humanRoot is only the portable
 *   history root and never the provider cache-affinity header.
 */

export const SUBSCRIPTION_ENDPOINTS: Readonly<Record<Method, string>> = {
  "chatgpt-token-sharing": "https://api.openai.com/v1/responses",
  "chatgpt-browser": "https://chatgpt.com/backend-api/codex/responses",
  "chatgpt-headless": "https://chatgpt.com/backend-api/codex/responses",
}

export type SubscriptionProfile = Readonly<{
  kind: "subscription"
  integrationID: "openai"
  connectionID: string
  methodID: Method
  model: string
  endpoint: string
  session: SessionIdentity
  accessToken: string
  expires: number
  accountID?: string
}>

export type UpstreamRequest = Readonly<{
  url: string
  method: "POST"
  headers: Record<string, string>
  body: unknown
}>

/** Resolve a frozen subscription target and credential into a request profile. */
export function buildProfile(
  target: SubscriptionTarget,
  credential: unknown,
  session: SessionIdentity,
): SubscriptionProfile {
  const targetRecord = assertRecord(target, "target")
  assertOnlyKeys(targetRecord, TARGET_KEYS, "target")
  if (targetRecord.kind !== "subscription") fail("target.kind must be subscription")
  if (targetRecord.integrationID !== "openai") fail("target.integrationID must be openai")
  if (!isMethod(targetRecord.methodID)) fail("target.methodID is not a supported OpenAI method")
  const methodID = targetRecord.methodID
  const model = requiredString(targetRecord.model, "target.model")
  assertModelAllowed(methodID, model)

  const connection = decodeConnection(targetRecord.connection)
  if (connection.type !== "credential") fail("target.connection must be a credential connection")
  if (connection.method !== "oauth") fail("target.connection.method must be oauth")
  const connectionID = requiredString(connection.id, "target.connection.id")

  const identity = validateSession(session)
  const targetMetadata = assertRecord(targetRecord.metadata, "target.metadata")

  const credentialRecord = assertRecord(credential, "credential")
  if (credentialRecord.type !== "oauth") fail("credential must be an OAuth credential")
  assertOnlyKeys(credentialRecord, CREDENTIAL_KEYS, "credential")
  const value = decodeCredential(credentialRecord)
  if (value.type !== "oauth") fail("credential must be an OAuth credential")
  if (value.methodID !== methodID) fail("credential.methodID does not match the frozen target method")
  if (!Number.isSafeInteger(value.expires) || value.expires <= Date.now())
    fail("credential is expired or has an invalid expiry")
  const accessToken = requiredString(value.access, "credential.access")
  assertHeaderSafe(accessToken, "credential.access")

  const credentialMetadata = value.metadata === undefined ? {} : assertRecord(value.metadata, "credential.metadata")
  let accountID: string | undefined
  if (methodID === "chatgpt-token-sharing") {
    validateTokenSharingMetadata(targetMetadata, credentialMetadata)
  } else {
    accountID = validateCodexMetadata(targetMetadata, credentialMetadata)
  }

  return {
    kind: "subscription",
    integrationID: "openai",
    connectionID,
    methodID,
    model,
    endpoint: SUBSCRIPTION_ENDPOINTS[methodID],
    session: identity,
    accessToken,
    expires: value.expires,
    ...(accountID === undefined ? {} : { accountID }),
  }
}

/** Map an already-lowered Responses wire body to the method-specific upstream request. */
export function mapRequest(profile: SubscriptionProfile, body: unknown): UpstreamRequest {
  const profileRecord = assertRecord(profile, "profile")
  assertOnlyKeys(profileRecord, PROFILE_KEYS, "profile")
  if (profileRecord.kind !== "subscription") fail("profile.kind must be subscription")
  if (profileRecord.integrationID !== "openai") fail("profile.integrationID must be openai")
  requiredString(profileRecord.connectionID, "profile.connectionID")
  if (!isMethod(profileRecord.methodID)) fail("profile.methodID is not a supported OpenAI method")
  const methodID = profileRecord.methodID
  const model = requiredString(profileRecord.model, "profile.model")
  assertModelAllowed(methodID, model)
  const endpoint = requiredString(profileRecord.endpoint, "profile.endpoint")
  if (endpoint !== SUBSCRIPTION_ENDPOINTS[methodID])
    fail("profile.endpoint does not match the frozen method endpoint")
  const accessToken = requiredString(profileRecord.accessToken, "profile.accessToken")
  assertHeaderSafe(accessToken, "profile.accessToken")
  const expires = profileRecord.expires
  if (typeof expires !== "number" || !Number.isSafeInteger(expires) || expires <= Date.now())
    fail("profile credential is expired or has an invalid expiry")
  const identity = validateSession(profileRecord.session)
  if (profileRecord.accountID !== undefined) {
    const accountID = requiredString(profileRecord.accountID, "profile.accountID")
    assertHeaderSafe(accountID, "profile.accountID")
  }

  const bodyRecord = assertRecord(body, "body")
  rejectStatefulBodyFields(bodyRecord)
  assertOnlyKeys(bodyRecord, BODY_KEYS, "body")

  const bodyModel = requiredString(bodyRecord.model, "body.model")
  if (bodyModel !== model) fail("body.model does not match the frozen target model")

  const instructions = mapInstructions(bodyRecord)
  const input = mapInput(bodyRecord.input)
  const stream = mapStream(bodyRecord.stream)
  const store = mapStore(bodyRecord.store)
  const tools = mapTools(bodyRecord.tools)
  const toolChoice = mapToolChoice(bodyRecord.tool_choice, tools !== undefined)
  const reasoning = mapReasoning(bodyRecord.reasoning)
  const text = mapText(bodyRecord.text)
  const maxOutputTokens = mapOptionalPositiveNumber(bodyRecord.max_output_tokens, "body.max_output_tokens")
  const temperature = mapOptionalFiniteNumber(bodyRecord.temperature, "body.temperature")
  const topP = mapOptionalFiniteNumber(bodyRecord.top_p, "body.top_p")
  const presencePenalty = mapOptionalFiniteNumber(bodyRecord.presence_penalty, "body.presence_penalty")
  const frequencyPenalty = mapOptionalFiniteNumber(bodyRecord.frequency_penalty, "body.frequency_penalty")
  const maxToolCalls = mapOptionalNonNegativeInteger(bodyRecord.max_tool_calls, "body.max_tool_calls")
  const parallelToolCalls = mapOptionalBoolean(bodyRecord.parallel_tool_calls, "body.parallel_tool_calls")
  const truncation = mapTruncation(bodyRecord.truncation)
  const serviceTier = mapOptionalString(bodyRecord.service_tier, "body.service_tier")
  mapInclude(bodyRecord.include)

  const upstreamBody: Record<string, unknown> = {
    model,
    input,
    stream,
    store,
  }
  if (instructions !== undefined) upstreamBody.instructions = instructions
  if (tools !== undefined) upstreamBody.tools = tools
  if (toolChoice !== undefined) upstreamBody.tool_choice = toolChoice
  if (maxOutputTokens !== undefined && methodID === "chatgpt-token-sharing")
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

  const headers: Record<string, string> = {
    authorization: `Bearer ${accessToken}`,
    accept: "text/event-stream",
    "content-type": "application/json",
    // Fixed source chatgpt.ts/openai.ts use SessionAffinity.get, not the
    // human message root. thread-id/x-client-request-id stay the session ID.
    "session-id": identity.affinity,
  }
  if (methodID === "chatgpt-token-sharing") {
    headers["thread-id"] = identity.sessionID
    headers["x-client-request-id"] = identity.sessionID
  } else {
    headers.originator = "opencode"
    headers["x-codex-beta-features"] = "remote_compaction_v2"
    if (profileRecord.accountID !== undefined)
      headers["chatgpt-account-id"] = requiredString(profileRecord.accountID, "profile.accountID")
  }

  return {
    url: endpoint,
    method: "POST",
    headers,
    body: upstreamBody,
  }
}

export function assertModelAllowed(methodID: Method, model: string): void {
  if (methodID !== "chatgpt-token-sharing" && methodID !== "chatgpt-browser" && methodID !== "chatgpt-headless")
    fail("methodID is not a supported OpenAI method")
  if (methodID === "chatgpt-token-sharing") {
    if (!TOKEN_SHARING_MODELS.has(model))
      fail(`model ${JSON.stringify(model)} is not in the token-sharing fallback model set`)
    return
  }

  if (CODEX_DISALLOWED.has(model)) fail(`model ${JSON.stringify(model)} is not available on Codex`)
  const match = /^gpt-(\d+)(?:\.(\d+))?/.exec(model)
  const major = Number(match?.[1])
  const minor = Number(match?.[2] ?? 0)
  if (!match || !(major > 5 || (major === 5 && minor > 5)))
    fail(`model ${JSON.stringify(model)} does not satisfy the Codex major/minor model gate`)
}

function validateTokenSharingMetadata(
  target: Record<string, unknown>,
  credential: Record<string, unknown>,
): void {
  assertOnlyKeys(target, TOKEN_SHARING_TARGET_METADATA_KEYS, "target.metadata")
  assertOnlyKeys(credential, TOKEN_SHARING_CREDENTIAL_METADATA_KEYS, "credential.metadata")
  if (credential.models !== undefined && !Array.isArray(credential.models))
    fail("credential.metadata.models must be an array when present")

  const targetClientID = requiredString(target.clientID, "target.metadata.clientID")
  const credentialClientID = requiredString(credential.clientID, "credential.metadata.clientID")
  if (targetClientID !== credentialClientID)
    fail("credential.metadata.clientID does not match the frozen target metadata")

  const targetScopes = optionalStringArray(target.scopes, "target.metadata.scopes")
  const credentialScopes = optionalStringArray(credential.scopes, "credential.metadata.scopes")
  if (targetScopes !== undefined) {
    const actual = credentialScopes ?? []
    if (
      targetScopes.length !== actual.length ||
      targetScopes.some((scope, index) => scope !== actual[index])
    )
      fail("credential.metadata.scopes does not match the frozen target metadata")
  }
}

function validateCodexMetadata(
  target: Record<string, unknown>,
  credential: Record<string, unknown>,
): string | undefined {
  assertOnlyKeys(target, CODEX_TARGET_METADATA_KEYS, "target.metadata")
  assertOnlyKeys(credential, CODEX_CREDENTIAL_METADATA_KEYS, "credential.metadata")
  const targetAccountID = optionalMetadataString(target.accountID, "target.metadata.accountID")
  const credentialAccountID = optionalMetadataString(credential.accountID, "credential.metadata.accountID")
  if (targetAccountID !== undefined) assertHeaderSafe(targetAccountID, "target.metadata.accountID")
  if (credentialAccountID !== undefined) assertHeaderSafe(credentialAccountID, "credential.metadata.accountID")
  if (targetAccountID !== credentialAccountID)
    fail("credential.metadata.accountID does not match the frozen target metadata")
  return targetAccountID
}

function decodeConnection(value: unknown): Connection.Info {
  try {
    return Schema.decodeUnknownSync(Connection.Info)(value)
  } catch {
    fail("target.connection is not a public ConnectionInfo")
  }
}

function decodeCredential(value: unknown): Credential.Value {
  try {
    return Schema.decodeUnknownSync(Credential.Value)(value)
  } catch {
    fail("credential is not a public Credential.Value")
  }
}

function validateSession(value: unknown): SessionIdentity {
  const session = assertRecord(value, "session")
  assertOnlyKeys(session, SESSION_KEYS, "session")
  const sessionID = requiredString(session.sessionID, "session.sessionID")
  const humanRoot = requiredString(session.humanRoot, "session.humanRoot")
  const affinity = requiredString(session.affinity, "session.affinity")
  assertHeaderSafe(sessionID, "session.sessionID")
  assertHeaderSafe(humanRoot, "session.humanRoot")
  assertHeaderSafe(affinity, "session.affinity")
  return { sessionID, humanRoot, affinity }
}

function rejectStatefulBodyFields(body: Record<string, unknown>): void {
  if (body.previous_response_id !== undefined)
    fail("body.previous_response_id is not portable; replay full input instead")
  if (body.conversation !== undefined) fail("body.conversation is not portable; replay full input instead")
  if (body.prompt_cache_key !== undefined)
    fail("body.prompt_cache_key is cache lineage; supportsPromptCacheKey is false")
  if (body.metadata !== undefined) fail("body.metadata is not forwarded by the portable profile")
  if (body.safety_identifier !== undefined) fail("body.safety_identifier is not forwarded by the portable profile")
  if (body.context_management !== undefined)
    fail("body.context_management is provider compaction state and is not portable")
}

function mapInstructions(body: Record<string, unknown>): string | undefined {
  if (body.instructions !== undefined && body.system !== undefined)
    fail("body must not contain both instructions and system")
  if (body.instructions !== undefined) {
    if (typeof body.instructions !== "string") fail("body.instructions must be a string")
    return body.instructions
  }
  if (body.system === undefined) return undefined
  if (typeof body.system === "string") return body.system
  if (!Array.isArray(body.system)) fail("body.system must be a string or an array of text parts")
  const parts = body.system.map((part, index) => {
    if (typeof part === "string") return part
    if (!isRecord(part)) fail(`body.system[${index}] must be a string or text part`)
    assertOnlyKeys(part, SYSTEM_PART_KEYS, `body.system[${index}]`)
    if (part.type !== "text" || typeof part.text !== "string")
      fail(`body.system[${index}] must be a text part`)
    return part.text
  })
  // Same separator as packages/ai/src/protocols/shared.ts joinText.
  return parts.join("\n")
}

function mapInput(value: unknown): unknown[] {
  if (!Array.isArray(value)) fail("body.input must be an array")
  const calls = new Map<string, { name: string; output: boolean }>()
  const input = value.map((item, index) => mapInputItem(item, `body.input[${index}]`, calls))
  for (const [id, call] of calls) {
    if (!call.output) fail(`body.input function call ${JSON.stringify(id)} has no matching output`)
  }
  return input
}

function mapInputItem(
  value: unknown,
  where: string,
  calls: Map<string, { name: string; output: boolean }>,
): Record<string, unknown> {
  const item = assertRecord(value, where)
  switch (item.type) {
    case "message":
      return mapMessageItem(item, where)
    case "function_call": {
      assertOnlyKeys(item, FUNCTION_CALL_KEYS, where)
      const id = optionalString(item.id, `${where}.id`)
      const callID = requiredString(item.call_id, `${where}.call_id`)
      const name = requiredString(item.name, `${where}.name`)
      if (item.namespace !== undefined) fail(`${where}.namespace is not portable`)
      if (typeof item.arguments !== "string") fail(`${where}.arguments must be a JSON string`)
      assertJsonText(item.arguments, `${where}.arguments`)
      if (calls.has(callID)) fail(`${where}.call_id ${JSON.stringify(callID)} is duplicated`)
      calls.set(callID, { name, output: false })
      return {
        type: "function_call",
        ...(id === undefined ? {} : { id }),
        call_id: callID,
        name,
        arguments: item.arguments,
      }
    }
    case "function_call_output": {
      assertOnlyKeys(item, FUNCTION_CALL_OUTPUT_KEYS, where)
      const callID = requiredString(item.call_id, `${where}.call_id`)
      const call = calls.get(callID)
      if (!call) fail(`${where}.call_id ${JSON.stringify(callID)} has no matching function call`)
      if (call.output) fail(`${where}.call_id ${JSON.stringify(callID)} has more than one output`)
      const output = mapFunctionOutput(item.output, `${where}.output`)
      call.output = true
      return { type: "function_call_output", call_id: callID, output }
    }
    case "reasoning":
      fail(`${where} reasoning items (including encrypted reasoning) are not portable`)
    case "compaction":
      fail(`${where} compaction items are not portable`)
    case "configuration_update":
      fail(`${where} effort updates are not portable`)
    case "custom_tool_call":
    case "custom_tool_call_output":
      fail(`${where} custom tools are not portable`)
    default:
      fail(`${where}.type ${JSON.stringify(item.type)} is not portable`)
  }
}

function mapMessageItem(item: Record<string, unknown>, where: string): Record<string, unknown> {
  if (item.role === "system" || item.role === "developer") {
    assertOnlyKeys(item, TEXT_MESSAGE_KEYS, where)
    if (typeof item.content !== "string") fail(`${where}.content must be a string`)
    return { type: "message", role: item.role, content: item.content }
  }

  if (item.role === "user") {
    assertOnlyKeys(item, USER_MESSAGE_KEYS, where)
    const id = optionalString(item.id, `${where}.id`)
    const status = optionalCompletedStatus(item.status, `${where}.status`)
    const content = mapTextContent(item.content, "input_text", `${where}.content`)
    if (content.length === 0) fail(`${where}.content must not be empty`)
    return {
      type: "message",
      role: "user",
      ...(id === undefined ? {} : { id }),
      ...(status === undefined ? {} : { status }),
      content,
    }
  }

  if (item.role === "assistant") {
    assertOnlyKeys(item, ASSISTANT_MESSAGE_KEYS, where)
    if (item.phase !== undefined) fail(`${where}.phase is provider state and is not portable`)
    const id = optionalString(item.id, `${where}.id`)
    const status = optionalCompletedStatus(item.status, `${where}.status`)
    const content = mapTextContent(item.content, "output_text", `${where}.content`)
    if (content.length === 0) fail(`${where}.content must not be empty`)
    return {
      type: "message",
      role: "assistant",
      ...(id === undefined ? {} : { id }),
      ...(status === undefined ? {} : { status }),
      content,
    }
  }

  fail(`${where}.role ${JSON.stringify(item.role)} is not portable`)
}

function mapTextContent(value: unknown, type: "input_text" | "output_text", where: string): unknown[] {
  if (!Array.isArray(value)) fail(`${where} must be an array`)
  return value.map((part, index) => {
    const at = `${where}[${index}]`
    if (!isRecord(part)) fail(`${at} must be a text part`)
    if (part.type !== type || typeof part.text !== "string")
      fail(`${at} must be a ${type} part with string text`)
    assertOnlyKeys(part, TEXT_CONTENT_KEYS, at)
    return { type, text: part.text }
  })
}

function mapFunctionOutput(value: unknown, where: string): unknown {
  if (typeof value === "string") return value
  if (!Array.isArray(value)) fail(`${where} must be a string or an array of text parts`)
  return value.map((part, index) => {
    const at = `${where}[${index}]`
    if (!isRecord(part)) fail(`${at} must be a text part`)
    if (part.type !== "input_text" || typeof part.text !== "string")
      fail(`${at} must be an input_text part; image/file tool output is not portable`)
    assertOnlyKeys(part, TEXT_CONTENT_KEYS, at)
    return { type: "input_text", text: part.text }
  })
}

function mapTools(value: unknown): unknown[] | undefined {
  if (value === undefined) return undefined
  if (!Array.isArray(value)) fail("body.tools must be an array")
  if (value.length === 0) return undefined
  return value.map((tool, index) => {
    const where = `body.tools[${index}]`
    const item = assertRecord(tool, where)
    if (item.type !== "function") fail(`${where}.type must be function; custom/hosted tools are not portable`)
    assertOnlyKeys(item, FUNCTION_TOOL_KEYS, where)
    const name = requiredString(item.name, `${where}.name`)
    if (typeof item.description !== "string") fail(`${where}.description must be a string`)
    if (!isRecord(item.parameters)) fail(`${where}.parameters must be an object`)
    assertJsonSafe(item.parameters, `${where}.parameters`)
    if (item.strict !== undefined && typeof item.strict !== "boolean")
      fail(`${where}.strict must be a boolean when present`)
    return {
      type: "function",
      name,
      description: item.description,
      parameters: item.parameters,
      ...(item.strict === undefined ? {} : { strict: item.strict }),
    }
  })
}

function mapToolChoice(value: unknown, hasTools: boolean): unknown {
  if (value === undefined) return undefined
  if (!hasTools) fail("body.tool_choice requires body.tools")
  if (value === "auto" || value === "none" || value === "required") return value
  const choice = assertRecord(value, "body.tool_choice")
  assertOnlyKeys(choice, NAMED_TOOL_CHOICE_KEYS, "body.tool_choice")
  if (choice.type !== "function") fail("body.tool_choice must name a function tool")
  return { type: "function", name: requiredString(choice.name, "body.tool_choice.name") }
}

function mapReasoning(value: unknown): Record<string, string> | undefined {
  if (value === undefined) return undefined
  const reasoning = assertRecord(value, "body.reasoning")
  assertOnlyKeys(reasoning, REASONING_KEYS, "body.reasoning")
  const effort = reasoning.effort === undefined ? undefined : requiredString(reasoning.effort, "body.reasoning.effort")
  if (effort === "pro") fail("body.reasoning.effort pro is not allowed")
  const summary = reasoning.summary
  if (
    summary !== undefined &&
    summary !== "auto" &&
    summary !== "concise" &&
    summary !== "detailed"
  )
    fail("body.reasoning.summary must be auto, concise, or detailed")
  const mode = reasoning.mode === undefined ? undefined : requiredString(reasoning.mode, "body.reasoning.mode")
  if (mode === "pro") fail("body.reasoning.mode pro is not allowed")
  if (mode !== undefined && mode !== "standard") fail("body.reasoning.mode must be standard")
  const context =
    reasoning.context === undefined ? undefined : requiredString(reasoning.context, "body.reasoning.context")
  if (context !== undefined && context !== "auto" && context !== "current_turn" && context !== "all_turns")
    fail("body.reasoning.context must be auto, current_turn, or all_turns")
  if (effort === undefined && summary === undefined && mode === undefined && context === undefined) return undefined
  return {
    ...(effort === undefined ? {} : { effort }),
    ...(summary === undefined ? {} : { summary }),
    ...(mode === undefined ? {} : { mode }),
    ...(context === undefined ? {} : { context }),
  }
}

function mapText(value: unknown): Record<string, string> | undefined {
  if (value === undefined) return undefined
  const text = assertRecord(value, "body.text")
  assertOnlyKeys(text, TEXT_KEYS, "body.text")
  if (text.verbosity === undefined) return undefined
  if (text.verbosity !== "low" && text.verbosity !== "medium" && text.verbosity !== "high")
    fail("body.text.verbosity must be low, medium, or high")
  return { verbosity: text.verbosity }
}

function mapInclude(value: unknown): void {
  if (value === undefined) return
  if (!Array.isArray(value)) fail("body.include must be an array")
  if (value.length !== 0)
    fail("body.include is set by core/runtime; non-empty include is not portable (encrypted reasoning)")
}

function mapStream(value: unknown): true {
  if (value !== undefined && value !== true) fail("body.stream must be true")
  return true
}

function mapStore(value: unknown): false {
  if (value !== undefined && value !== false) fail("body.store must be false")
  return false
}

function mapOptionalPositiveNumber(value: unknown, where: string): number | undefined {
  if (value === undefined) return undefined
  if (typeof value !== "number" || !Number.isFinite(value) || value <= 0)
    fail(`${where} must be a positive finite number`)
  return value
}

function mapOptionalFiniteNumber(value: unknown, where: string): number | undefined {
  if (value === undefined) return undefined
  if (typeof value !== "number" || !Number.isFinite(value)) fail(`${where} must be a finite number`)
  return value
}

function mapOptionalNonNegativeInteger(value: unknown, where: string): number | undefined {
  if (value === undefined) return undefined
  if (!Number.isSafeInteger(value) || (value as number) < 0) fail(`${where} must be a non-negative integer`)
  return value as number
}

function mapOptionalBoolean(value: unknown, where: string): boolean | undefined {
  if (value === undefined) return undefined
  if (typeof value !== "boolean") fail(`${where} must be a boolean`)
  return value
}

function mapTruncation(value: unknown): "auto" | "disabled" | undefined {
  if (value === undefined) return undefined
  if (value !== "auto" && value !== "disabled") fail("body.truncation must be auto or disabled")
  return value
}

function mapOptionalString(value: unknown, where: string): string | undefined {
  if (value === undefined) return undefined
  return requiredString(value, where)
}

function optionalString(value: unknown, where: string): string | undefined {
  if (value === undefined) return undefined
  return requiredString(value, where)
}

function optionalCompletedStatus(value: unknown, where: string): "completed" | undefined {
  if (value === undefined) return undefined
  if (value !== "completed") fail(`${where} must be completed; other statuses are not portable`)
  return "completed"
}

function optionalStringArray(value: unknown, where: string): string[] | undefined {
  if (value === undefined) return undefined
  if (!Array.isArray(value)) fail(`${where} must be an array of strings`)
  return value.map((item, index) => requiredString(item, `${where}[${index}]`))
}

function optionalMetadataString(value: unknown, where: string): string | undefined {
  if (value === undefined) return undefined
  return requiredString(value, where)
}

function requiredString(value: unknown, where: string): string {
  if (typeof value !== "string" || value.length === 0) fail(`${where} must be a non-empty string`)
  return value
}

function assertHeaderSafe(value: string, where: string): void {
  if (/[\s\x00-\x1f\x7f]/.test(value)) fail(`${where} must not contain whitespace or control characters`)
}

function assertJsonText(value: string, where: string): void {
  try {
    JSON.parse(value)
  } catch {
    fail(`${where} must be valid JSON`)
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
    // In-memory source bodies contain explicit `key: undefined` fields that
    // JSON serialization omits. Treat them as absent, not as content.
    if (item === undefined) continue
    if (!allowed.has(key)) fail(`${where} has unsupported field ${JSON.stringify(key)}`)
  }
}

function assertRecord(value: unknown, where: string): Record<string, unknown> {
  if (!isRecord(value)) fail(`${where} must be an object`)
  return value
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function isMethod(value: unknown): value is Method {
  return (METHODS as readonly unknown[]).includes(value)
}

function fail(message: string): never {
  throw new Error(`nonfork-bridge profile: ${message}`)
}

const TOKEN_SHARING_MODELS = new Set([
  "gpt-5.5",
  "gpt-5.5-fast",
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
])

const CODEX_DISALLOWED = new Set(["gpt-5.6"])

const TARGET_KEYS = new Set(["kind", "integrationID", "connection", "methodID", "model", "metadata"])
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
const TOKEN_SHARING_TARGET_METADATA_KEYS = new Set(["clientID", "scopes"])
const TOKEN_SHARING_CREDENTIAL_METADATA_KEYS = new Set(["clientID", "scopes", "models"])
const CODEX_TARGET_METADATA_KEYS = new Set(["accountID"])
const CODEX_CREDENTIAL_METADATA_KEYS = new Set(["accountID"])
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
const USER_MESSAGE_KEYS = new Set(["type", "role", "content", "id", "status"])
const ASSISTANT_MESSAGE_KEYS = new Set(["type", "role", "content", "id", "status", "phase"])
const TEXT_CONTENT_KEYS = new Set(["type", "text"])
const FUNCTION_CALL_KEYS = new Set(["type", "id", "call_id", "name", "arguments"])
const FUNCTION_CALL_OUTPUT_KEYS = new Set(["type", "call_id", "output"])
const FUNCTION_TOOL_KEYS = new Set(["type", "name", "description", "parameters", "strict"])
const NAMED_TOOL_CHOICE_KEYS = new Set(["type", "name"])
const REASONING_KEYS = new Set(["effort", "summary", "mode", "context"])
const TEXT_KEYS = new Set(["verbosity"])

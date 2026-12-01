import { appendLog } from "./env"

export type WireEntry = {
  server: "subscription" | "api" | "unknown"
  method: string
  path: string
  origin: string | null
  authorizationKind: string
  authorizationDigest: string
  sessionHeader: string | null
  threadHeader: string | null
  clientRequestHeader: string | null
  originator: string | null
  codexHeader: string | null
  accountHeader: string | null
  model: string
  inputTypes: string[]
  input: unknown[]
  messagePhases: Array<{ role: string; phase: string | number | null | undefined; phaseKeyPresent: boolean }>
  reasoningItems: Array<{ id: string | undefined; encrypted: string | null | undefined; encryptedKeyPresent: boolean }>
  isContinuation: boolean
  body: string
  bodyDigest: string
}

export type UpstreamMode = "full-tool" | "portable-tool" | "reasoning-text" | "portable-text" | "rebuild-tool"

function digest(value: string) {
  return new Bun.CryptoHasher("sha256").update(value).digest("hex")
}

function sse(events: unknown[]) {
  return events.map((event) => `data: ${JSON.stringify(event)}\n\n`).join("")
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function textEvents(model: string, text: string, phase: string | null | undefined, phaseKey: boolean) {
  const id = `resp_text_${Math.random().toString(36).slice(2, 10)}`
  const messageID = `msg_${id}`
  const item: Record<string, unknown> = {
    type: "message",
    id: messageID,
    role: "assistant",
    status: "completed",
    content: [{ type: "output_text", text }],
  }
  if (phaseKey) item.phase = phase
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", output_index: 0, item: { type: "message", id: messageID, role: "assistant" } },
    { type: "response.output_text.delta", item_id: messageID, delta: text },
    { type: "response.output_text.done", item_id: messageID, text },
    { type: "response.output_item.done", item },
    { type: "response.completed", response: { id, model, status: "completed", output: [item] } },
  ]
}

function toolEvents(model: string, tag = "") {
  const id = `resp_tool_${Math.random().toString(36).slice(2, 10)}`
  const reasoningID = `rs_${id}`
  const messageID = `msg_${id}`
  const itemID = `fcitem_${id}`
  const callID = `fc_${id}`
  const reasoningText = tag ? `reasoning-${tag}` : "reasoning-before-tool"
  const messageText = tag ? `working-${tag}` : "working"
  const reasoningItem = {
    type: "reasoning",
    id: reasoningID,
    summary: [{ type: "summary_text", text: reasoningText }],
    encrypted_content: tag ? `enc-${tag}` : "enc-1",
  }
  const messageItem = {
    type: "message",
    id: messageID,
    role: "assistant",
    status: "completed",
    phase: "commentary",
    content: [{ type: "output_text", text: messageText }],
  }
  const toolItem = {
    type: "function_call",
    id: itemID,
    call_id: callID,
    name: "probe_tool",
    arguments: '{"text":"tool-input"}',
  }
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", output_index: 0, item: { type: "reasoning", id: reasoningID } },
    { type: "response.reasoning_summary_text.delta", item_id: reasoningID, delta: reasoningText },
    { type: "response.reasoning_summary_text.done", item_id: reasoningID, text: reasoningText },
    { type: "response.output_item.done", item: reasoningItem },
    { type: "response.output_item.added", output_index: 1, item: { type: "message", id: messageID, role: "assistant" } },
    { type: "response.output_text.delta", item_id: messageID, delta: messageText },
    { type: "response.output_text.done", item_id: messageID, text: messageText },
    { type: "response.output_item.done", item: messageItem },
    { type: "response.output_item.added", output_index: 2, item: { ...toolItem, arguments: "" } },
    { type: "response.function_call_arguments.delta", item_id: itemID, delta: '{"text":"tool-input"}' },
    { type: "response.function_call_arguments.done", item_id: itemID, arguments: '{"text":"tool-input"}' },
    { type: "response.output_item.done", item: toolItem },
    { type: "response.completed", response: { id, model, status: "completed", output: [reasoningItem, messageItem, toolItem] } },
  ]
}

/**
 * A bare function call with no reasoning, message phase, encrypted content or
 * other account-bound state. This is the legal portable tool step used to test
 * a later API target in the same session.
 */
function portableToolEvents(model: string) {
  const id = `resp_ptool_${Math.random().toString(36).slice(2, 10)}`
  const callID = `fc_${id}`
  const toolItem = {
    type: "function_call",
    id: callID,
    call_id: callID,
    name: "probe_tool",
    arguments: '{"text":"tool-input"}',
  }
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", output_index: 0, item: { ...toolItem, arguments: "" } },
    { type: "response.function_call_arguments.delta", item_id: callID, delta: '{"text":"tool-input"}' },
    { type: "response.function_call_arguments.done", item_id: callID, arguments: '{"text":"tool-input"}' },
    { type: "response.output_item.done", item: toolItem },
    { type: "response.completed", response: { id, model, status: "completed", output: [toolItem] } },
  ]
}

/** Reasoning plus a phased final text answer: target-bound history. */
function reasoningTextEvents(model: string, text: string) {
  const id = `resp_reason_${Math.random().toString(36).slice(2, 10)}`
  const reasoningID = `rs_${id}`
  const messageID = `msg_${id}`
  const reasoningItem = {
    type: "reasoning",
    id: reasoningID,
    summary: [{ type: "summary_text", text: "bound-reasoning" }],
    encrypted_content: "enc-bound",
  }
  const messageItem = {
    type: "message",
    id: messageID,
    role: "assistant",
    status: "completed",
    phase: "final_answer",
    content: [{ type: "output_text", text }],
  }
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", output_index: 0, item: { type: "reasoning", id: reasoningID } },
    { type: "response.reasoning_summary_text.delta", item_id: reasoningID, delta: "bound-reasoning" },
    { type: "response.reasoning_summary_text.done", item_id: reasoningID, text: "bound-reasoning" },
    { type: "response.output_item.done", item: reasoningItem },
    { type: "response.output_item.added", output_index: 1, item: { type: "message", id: messageID, role: "assistant" } },
    { type: "response.output_text.delta", item_id: messageID, delta: text },
    { type: "response.output_text.done", item_id: messageID, text },
    { type: "response.output_item.done", item: messageItem },
    {
      type: "response.completed",
      response: { id, model, status: "completed", output: [reasoningItem, messageItem] },
    },
  ]
}

/** Text with no phase key. The adapter decides whether absence is preserved. */
function portableTextEvents(model: string, text: string) {
  return textEvents(model, text, undefined, false)
}

function authKind(value: string | null) {
  if (!value) return "missing"
  if (value.includes("synthetic-router-key")) return "router-key"
  if (value.includes("access-")) return "oauth-access"
  if (value.includes("receipt")) return "receipt"
  return "other"
}

export function startFakeUpstreams(initialMode: UpstreamMode = "full-tool") {
  const wire: WireEntry[] = []
  const turns = new Map<string, number>()
  let mode = initialMode
  let tag = ""
  let held: { received: (entry: WireEntry) => void; released: Promise<void> } | undefined

  const respond = async (request: Request) => {
    const url = new URL(request.url)
    const raw = await request.text()
    let body: Record<string, unknown> = {}
    try {
      const parsed = JSON.parse(raw)
      if (isRecord(parsed)) body = parsed
    } catch {}
    const model = typeof body.model === "string" ? body.model : "modelresponses"
    const input = Array.isArray(body.input) ? body.input : []
    const sessionHeader = request.headers.get("session-id") ?? request.headers.get("x-opencode-session")
    const authorization = request.headers.get("authorization")
    const entry: WireEntry = {
      server: authKind(authorization) === "router-key" ? "api" : authKind(authorization) === "oauth-access" ? "subscription" : "unknown",
      method: request.headers.get("x-mr-method") ?? "",
      path: url.pathname,
      origin: request.headers.get("x-mr-original-origin"),
      authorizationKind: authKind(authorization),
      authorizationDigest: digest(authorization ?? ""),
      sessionHeader,
      threadHeader: request.headers.get("thread-id"),
      clientRequestHeader: request.headers.get("x-client-request-id"),
      originator: request.headers.get("originator"),
      codexHeader: request.headers.get("x-codex-beta-features"),
      accountHeader: request.headers.get("chatgpt-account-id"),
      model,
      inputTypes: input.map((item) => (isRecord(item) ? `${item.type ?? ""}:${item.role ?? ""}` : String(item))),
      input,
      messagePhases: input
        .filter((item) => isRecord(item) && item.type === "message")
        .map((item) => ({
          role: String(item.role ?? ""),
          phase: Object.hasOwn(item, "phase") ? (item.phase as string | null) : "<absent>",
          phaseKeyPresent: Object.hasOwn(item, "phase"),
        })),
      reasoningItems: input
        .filter((item) => isRecord(item) && item.type === "reasoning")
        .map((item) => ({
          id: typeof item.id === "string" ? item.id : undefined,
          encrypted: Object.hasOwn(item, "encrypted_content") ? (item.encrypted_content as string | null) : "<absent>",
          encryptedKeyPresent: Object.hasOwn(item, "encrypted_content"),
        })),
      isContinuation: input.some((item) => isRecord(item) && item.type === "function_call_output"),
      body: raw,
      bodyDigest: digest(raw),
    }
    wire.push(entry)
    appendLog("wire.jsonl", `${JSON.stringify(entry)}\n`)
    const gate = held
    held = undefined
    if (gate) {
      gate.received(entry)
      await gate.released
    }
    const key = `${sessionHeader ?? "none"}:${url.pathname}`
    const turn = (turns.get(key) ?? 0) + 1
    turns.set(key, turn)
    const last = input.at(-1)
    const lastIsUser = isRecord(last) && last.type === "message" && last.role === "user"
    // Core intentionally sends no subscription session header. Identify an
    // initial request from its actual transcript, not a shared "none" counter.
    const firstTurn = lastIsUser && !input.some((item) => isRecord(item) &&
      (item.role === "assistant" || item.type === "function_call" || item.type === "function_call_output"))
    let events: unknown[]
    if (mode === "full-tool" && firstTurn) events = toolEvents(model, tag)
    else if (mode === "rebuild-tool" && lastIsUser) events = toolEvents(model, tag)
    else if (mode === "portable-tool" && firstTurn) events = portableToolEvents(model)
    else if (mode === "reasoning-text" && firstTurn) events = reasoningTextEvents(model, `bound-answer-${turn}`)
    else if (mode === "portable-text" || (mode === "portable-tool" && turn >= 2))
      events = portableTextEvents(model, `answer-${turn}`)
    else events = textEvents(model, `answer-${turn}`, turn === 2 ? null : "final_answer", true)
    if (body.stream === false) {
      const message = {
        type: "message",
        id: "msg_json_answer",
        status: "completed",
        role: "assistant",
        content: [{ type: "output_text", text: "json-answer" }],
      }
      return Response.json(
        {
          id: "resp_json_answer",
          object: "response",
          created_at: Math.floor(Date.now() / 1000),
          status: "completed",
          model,
          output: [message],
          usage: { input_tokens: 1, output_tokens: 1, total_tokens: 2 },
        },
        { headers: { "content-type": "application/json" } },
      )
    }
    return new Response(sse(events), { headers: { "content-type": "text/event-stream" } })
  }

  const upstream = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: async (request) => {
      const url = new URL(request.url)
      if (url.pathname === "/oauth/token") return issuer(request)
      if (url.pathname === "/v1/responses" || url.pathname === "/backend-api/codex/responses") return respond(request)
      return new Response("not found", { status: 404 })
    },
  })
  const origin = `http://127.0.0.1:${upstream.port}`
  return {
    origin,
    wire,
    setMode: (next: UpstreamMode) => {
      mode = next
    },
    getMode: () => mode,
    /** Distinguishes synthetic target-owned state across accounts. */
    setTag: (next: string) => {
      tag = next
    },
    holdNextResponse: () => {
      if (held) throw new Error("an upstream response is already held")
      let release!: () => void
      let received!: (entry: WireEntry) => void
      const arrived = new Promise<WireEntry>((resolve) => { received = resolve })
      const released = new Promise<void>((resolve) => { release = resolve })
      held = { received, released }
      return { received: arrived, release }
    },
    stop: () => upstream.stop(true),
  }
}

async function issuer(request: Request) {
  const form = await request.formData()
  const grant = String(form.get("grant_type") ?? "")
  const methodID = String(form.get("client_id") ?? "")
  if (grant === "authorization_code") {
    return Response.json({
      access_token: `access-first-${methodID}`,
      refresh_token: `refresh-first-${methodID}`,
      // Short validity puts the credential inside the host's refresh window,
      // so explicit identify exercises the real store-locked refresh path.
      expires_in: 60,
    })
  }
  if (grant === "refresh_token") {
    return Response.json({
      access_token: `access-refreshed-${methodID}`,
      refresh_token: `refresh-rotated-${methodID}`,
      expires_in: 3600,
    })
  }
  return new Response("bad grant", { status: 400 })
}

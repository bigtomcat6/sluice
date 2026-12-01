import type { Trace } from "./trace"

export type WireEntry = Readonly<{
  server: "chatgpt" | "openai" | "router-a" | "router-b"
  path: string
  authorizationPresent: boolean
  chatgptAccountPresent: boolean
  bridgeAuthHeader: boolean
  bindingHeader: boolean
  sessionID: string | null
  account: string
  model: string
  body: string
}>

export type FakeUpstreams = Readonly<{
  chatgpt: string
  openai: string
  routerA: string
  routerB: string
  wire: WireEntry[]
  stop: () => void
}>

function sse(events: unknown[]): string {
  return events.map((event) => `data: ${JSON.stringify(event)}\n\n`).join("")
}

function toolEvents(model: string): unknown[] {
  const id = `resp_tool_${Math.random().toString(36).slice(2, 10)}`
  const item = {
    type: "function_call",
    id: `fc_${id}`,
    call_id: `call_${id}`,
    name: "probe_tool",
    arguments: "{}",
  }
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", item },
    { type: "response.function_call_arguments.delta", item_id: item.id, delta: "{}" },
    { type: "response.function_call_arguments.done", item_id: item.id, arguments: "{}" },
    { type: "response.output_item.done", item },
    { type: "response.completed", response: { id, model, status: "completed", output: [item] } },
  ]
}

function textEvents(model: string, text: string): unknown[] {
  const id = `resp_text_${Math.random().toString(36).slice(2, 10)}`
  const item = {
    type: "message",
    id: `msg_${id}`,
    role: "assistant",
    status: "completed",
    content: [{ type: "output_text", text }],
  }
  return [
    { type: "response.created", response: { id, model, status: "in_progress" } },
    { type: "response.output_item.added", item: { type: "message", id: item.id, role: "assistant" } },
    { type: "response.output_text.delta", item_id: item.id, delta: text },
    { type: "response.output_text.done", item_id: item.id, text },
    { type: "response.content_part.added", item_id: item.id, part: { type: "output_text", text: "" } },
    { type: "response.content_part.done", item_id: item.id, part: { type: "output_text", text } },
    { type: "response.output_item.done", item },
    { type: "response.completed", response: { id, model, status: "completed", output: [item] } },
  ]
}

function accountFromToken(value: string | null): string {
  if (!value) return "missing"
  const match = /-([ab])-g\d+$/.exec(value)
  return match?.[1] ?? "unknown"
}

function bodyKind(body: Record<string, unknown>): "tool" | "continuation" | "text" {
  const input = Array.isArray(body.input) ? body.input : []
  if (input.some((item) => isRecord(item) && item.type === "function_call_output")) return "continuation"
  const text = JSON.stringify(input)
  if (text.includes("U2")) return "text"
  return "tool"
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

export function startFakeUpstreams(trace: Trace): FakeUpstreams {
  const wire: WireEntry[] = []
  const record = (server: WireEntry["server"], request: Request, raw: string) => {
    if (server === "chatgpt") wire.push({ server, path: new URL(request.url).pathname, ...observe(request, raw) })
    else wire.push({ server, path: new URL(request.url).pathname, ...observe(request, raw) })
    return wire.at(-1)!
  }
  const respond = async (server: WireEntry["server"], request: Request) => {
    const raw = await request.text()
    const entry = record(server, request, raw)
    trace.record("upstream.request", {
      server,
      path: entry.path,
      account: entry.account,
      authorizationPresent: entry.authorizationPresent,
      chatgptAccountPresent: entry.chatgptAccountPresent,
      model: entry.model,
      body: raw,
    })
    let body: Record<string, unknown> = {}
    try {
      const parsed = JSON.parse(raw)
      if (isRecord(parsed)) body = parsed
    } catch {}
    const model = typeof body.model === "string" ? body.model : "modelresponses"
    const kind = bodyKind(body)
    const events = kind === "tool" ? toolEvents(model) : textEvents(model, kind === "continuation" ? "continued" : "answer")
    return new Response(sse(events), { headers: { "content-type": "text/event-stream" } })
  }
  const chatgpt = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (request) => respond("chatgpt", request),
  })
  const openai = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (request) => respond("openai", request),
  })
  const routerA = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (request) => respond("router-a", request),
  })
  const routerB = Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (request) => respond("router-b", request),
  })
  return {
    chatgpt: `http://127.0.0.1:${chatgpt.port}`,
    openai: `http://127.0.0.1:${openai.port}`,
    routerA: `http://127.0.0.1:${routerA.port}`,
    routerB: `http://127.0.0.1:${routerB.port}`,
    wire,
    stop: () => {
      chatgpt.stop(true)
      openai.stop(true)
      routerA.stop(true)
      routerB.stop(true)
    },
  }
}

function observe(request: Request, raw: string) {
  const authorization = request.headers.get("authorization")
  let model = "modelresponses"
  try {
    const parsed = JSON.parse(raw)
    if (isRecord(parsed) && typeof parsed.model === "string") model = parsed.model
  } catch {}
  return {
    authorizationPresent: authorization !== null,
    chatgptAccountPresent: request.headers.get("chatgpt-account-id") !== null,
    bridgeAuthHeader: request.headers.get("x-modelrouter-bridge-auth") !== null,
    bindingHeader: request.headers.get("x-modelrouter-binding") !== null,
    sessionID: request.headers.get("session-id"),
    account: accountFromToken(authorization),
    model,
    body: raw,
  }
}

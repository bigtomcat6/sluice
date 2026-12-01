/**
 * The only listener that receives managed Responses traffic.
 *
 * It binds 127.0.0.1 on an ephemeral port, accepts exactly POST /v1/responses,
 * and checks closing/capability/scope/epoch/binding/hooks/session before any
 * credential, permit, claim or upstream work. Every send first obtains its own
 * Core send-permit; a subscription lease is metadata authorization only and is
 * never sent upstream or used as Router data-edge authentication. Subscription
 * sends go only to the two canonical OpenAI origins (or their injected loopback
 * test bases); an arbitrary URL is never accepted. API sends use the
 * Core-injected data edge contract and fail closed while that contract is
 * unavailable; the legacy strict data edge is never used.
 */

import { randomBytes, timingSafeEqual } from "node:crypto"
import {
  BRIDGE_AUTH_HEADER,
  BRIDGE_BINDING_HEADER,
  BRIDGE_METHOD,
  BRIDGE_PATH,
  BRIDGE_REQUEST_HEADER,
  BRIDGE_RPC_PATH,
  BRIDGE_SCOPE_HEADER,
  BRIDGE_SEND_HEADER,
  CANONICAL_CHATGPT,
  CANONICAL_OPENAI,
  MAX_BRIDGE_BODY,
} from "./constants.mjs"
import { decodeScope, sameScope } from "./scope.mjs"
import { validateManagedWire } from "./wire.mjs"
import { mapRequest } from "./profiles.mjs"
import { digestCanonical } from "./portable.mjs"

export class BridgeError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "BridgeError"
    this.code = code
  }
}

export class Bridge {
  constructor(options) {
    this.scope = options.scope
    this.capability = options.capability
    this.epoch = options.bridgeEpoch
    this.hooksReady = options.hooksReady
    this.getBinding = options.getBinding
    this.turn = options.turn
    this.core = options.core
    this.observer = options.observer
    this.rpc = options.rpc
    this.trace = options.trace ?? (() => {})
    this.now = options.now ?? Date.now
    this.transport = options.transport ?? {
      chatgpt: CANONICAL_CHATGPT,
      openai: CANONICAL_OPENAI,
    }
    this.dataEdge = options.dataEdge
    this.fetch =
      options.fetch ??
      ((input, init) => globalThis.fetch(input, init))
    this.serve = options.serve
    this.closing = false
    this.server = undefined
    this.inflight = new Set()
    this.counts = {
      requests: 0,
      rejected: Object.create(null),
      upstreamSends: 0,
      permits: 0,
      apiDataSends: 0,
    }
  }

  async start() {
    if (this.server) return
    const serve =
      this.serve ??
      (typeof Bun !== "undefined" && typeof Bun.serve === "function" ? Bun.serve.bind(Bun) : undefined)
    if (!serve) throw new BridgeError("bridge_unavailable", "no loopback HTTP server is available")
    this.server = await serve({
      hostname: "127.0.0.1",
      port: 0,
      fetch: (request) => this.handle(request),
    })
    this.trace("bridge.start", { epoch: this.epoch, port: this.server.port })
  }

  get url() {
    if (!this.server) throw new BridgeError("bridge_unavailable", "bridge is not listening")
    return `http://127.0.0.1:${this.server.port}`
  }

  isReady() {
    return !this.closing && this.server !== undefined
  }

  async close() {
    if (this.closing) return
    this.closing = true
    this.trace("bridge.close.start", { epoch: this.epoch, inflight: this.inflight.size })
    for (const controller of this.inflight) controller.abort()
    this.inflight.clear()
    const server = this.server
    this.server = undefined
    try {
      if (server && typeof server.stop === "function") server.stop(true)
      else if (server && typeof server.close === "function") server.close()
    } catch {}
    this.trace("bridge.close.done", { epoch: this.epoch })
  }

  async handle(request) {
    this.counts.requests++
    if (this.closing || !this.server) return this.reject(503, "bridge_closed")
    let url
    try {
      url = new URL(request.url)
    } catch {
      return this.reject(400, "invalid_url")
    }
    if (request.method !== BRIDGE_METHOD || url.pathname !== BRIDGE_PATH) {
      if (request.method === "POST" && url.pathname === BRIDGE_RPC_PATH) {
        if (!this.rpc) return new Response("", { status: 404 })
        return this.rpc.handle(request)
      }
      return this.reject(404, "not_found")
    }
    if (!timingSafe(this.capability, request.headers.get(BRIDGE_AUTH_HEADER)))
      return this.reject(401, "cap_invalid")
    let requestScope
    try {
      requestScope = decodeScope(request.headers.get(BRIDGE_SCOPE_HEADER))
    } catch {
      return this.reject(401, "scope_invalid")
    }
    if (!sameScope(requestScope, this.scope)) return this.reject(401, "scope_mismatch")

    const handle = request.headers.get(BRIDGE_BINDING_HEADER)
    if (!handle) return this.reject(409, "missing_binding")
    const binding = this.getBinding(handle)
    if (!binding) return this.reject(409, "unknown_binding")
    if (binding.state !== "active") return this.reject(409, "sealed_binding")
    if (binding.bridgeEpoch !== this.epoch) return this.reject(409, "binding_epoch_mismatch")
    if (this.now() >= binding.expiresAt) {
      binding.state = "expired"
      return this.reject(410, "expired_binding")
    }
    if (!this.hooksReady()) return this.reject(409, "plugin_not_ready")
    const sessionID = request.headers.get("x-opencode-session-id")
    if (!sessionID || sessionID !== binding.sessionID) return this.reject(409, "session_mismatch")
    const requestID = request.headers.get(BRIDGE_REQUEST_HEADER)
    if (!requestID || !/^[A-Za-z0-9_-]{16,128}$/.test(requestID)) return this.reject(409, "missing_request")
    if (binding.activeRequestID !== requestID) return this.reject(409, "request_mismatch")
    const contentType = request.headers.get("content-type")?.toLowerCase() ?? ""
    if (!contentType.startsWith("application/json")) return this.reject(415, "unsupported_media_type")
    if (request.signal?.aborted) return this.reject(503, "request_aborted")

    let text
    try {
      text = await readBody(request)
    } catch {
      if (request.signal?.aborted) return this.reject(503, "request_aborted")
      return this.reject(400, "invalid_body")
    }
    if (text === undefined) return this.reject(413, "body_too_large")
    const afterBody = this.gate(binding, sessionID, requestID)
    if (afterBody) return afterBody
    let wire
    try {
      wire = validateManagedWire(JSON.parse(text), "modelresponses")
    } catch {
      return this.reject(400, "invalid_wire")
    }

    // Every managed send must match the one pre-send D8 intent. The exact
    // validated bridge request body is digested before any permit or fetch so
    // completion can prove the real request, not just a prefix hash.
    if (this.observer) {
      const intent = this.observer.intentForSession(binding.sessionID)
      if (!intent || intent.requestID !== requestID) return this.reject(503, "intent_missing")
      if (typeof this.observer.attachRequest === "function") {
        try {
          if (this.observer.attachRequest(requestID, digestCanonical(wire)) === false)
            return this.reject(503, "intent_missing")
        } catch {
          return this.reject(503, "intent_missing")
        }
      }
    }

    const controller = new AbortController()
    this.inflight.add(controller)
    const linked = linkAbort(request.signal, controller.signal)
    try {
      if (binding.target.kind === "subscription")
        return await this.subscription(binding, wire, requestID, linked.signal)
      return await this.api(binding, text, sessionID, requestID, linked.signal)
    } catch {
      return this.reject(502, "bridge_upstream_failed")
    } finally {
      linked.dispose()
      this.inflight.delete(controller)
    }
  }

  /**
   * One subscription send obtains exactly one Core lease for this request ID
   * before the direct fetch. The lease is metadata authorization only: it is
   * never sent to the subscription origin and never authenticates the Router
   * data edge. The frozen OpenCode access token still goes directly upstream.
   */
  async subscription(binding, wire, requestID, signal) {
    if (!binding.credential) return this.reject(503, "credential_unavailable")
    if (binding.credential.profile.expires <= this.now()) return this.reject(503, "credential_expired")
    let mapped
    try {
      mapped = mapRequest(binding.credential.profile, { ...wire, model: binding.target.model })
    } catch {
      return this.reject(400, "profile_invalid")
    }
    const targetURL = mapCanonical(mapped.url, this.transport)
    if (!targetURL) return this.reject(502, "canonical_url_rejected")

    const afterMap = this.gate(binding, binding.sessionID, requestID)
    if (afterMap) return afterMap
    const beforePermit = this.cancelled(signal)
    if (beforePermit) return beforePermit

    this.counts.permits++
    let permit
    try {
      permit = await this.core.permit({ bindingID: binding.claim.bindingID, requestID }, signal)
    } catch (error) {
      const cancelled = this.cancelled(signal)
      if (cancelled) return cancelled
      return this.reject(502, safeCode(error?.code, "permit_failed"))
    }
    if (permit.kind !== "subscription_lease") return this.reject(409, "permit_kind_mismatch")
    if (Date.parse(permit.permissionValidUntil) <= this.now()) return this.reject(410, "permit_expired")

    const final = this.finalGate(binding, binding.sessionID, requestID, signal)
    if (final) return final
    this.counts.upstreamSends++
    this.trace("wire.subscription.request", {
      methodID: binding.credential.methodID,
      endpoint: binding.credential.profile.endpoint,
      model: binding.target.model,
    })
    const response = await this.fetch(targetURL, {
      method: mapped.method,
      headers: mapped.headers,
      body: JSON.stringify(mapped.body),
      signal,
      redirect: "error",
      proxy: undefined,
    })
    return relay(response, requestID)
  }

  async api(binding, text, sessionID, requestID, signal) {
    const beforePermit = this.cancelled(signal)
    if (beforePermit) return beforePermit
    this.counts.permits++
    let permit
    try {
      permit = await this.core.permit({ bindingID: binding.claim.bindingID, requestID }, signal)
    } catch (error) {
      const cancelled = this.cancelled(signal)
      if (cancelled) return cancelled
      return this.reject(502, safeCode(error?.code, "permit_failed"))
    }
    if (permit.kind !== "api_receipt") return this.reject(409, "permit_kind_mismatch")
    if (Date.parse(permit.expiresAt) <= this.now()) return this.reject(410, "permit_expired")
    const endpoint = responsesDataEndpoint(permit.dataEndpoint)
    if (!endpoint) {
      await this.turn.sealBinding(binding, "failed")
      return this.reject(503, "data_edge_not_responses")
    }

    let body
    try {
      body = JSON.stringify({
        ...JSON.parse(text),
        model: binding.target.model,
      })
    } catch {
      return this.reject(400, "invalid_wire")
    }
    const final = this.finalGate(binding, sessionID, requestID, signal)
    if (final) return final
    this.counts.apiDataSends++
    this.trace("wire.api.request", {
      endpoint: binding.target.endpoint,
      provider: binding.target.provider,
      model: binding.target.model,
    })
    let response
    try {
      // The permit URL is the complete data-edge request URL. Only the
      // single-use receipt authenticates it; no control bearer, scoped
      // capability, strict handle or API key is mixed in.
      response = await this.fetch(endpoint, {
        method: "POST",
        headers: {
          authorization: `Bearer ${permit.receipt}`,
          "content-type": "application/json",
          accept: "text/event-stream",
        },
        body,
        signal,
        redirect: "error",
      proxy: undefined,
      })
    } catch {
      await this.turn.sealBinding(binding, "failed")
      return this.reject(502, "data_edge_failed")
    }
    if (!response.ok) await this.turn.sealBinding(binding, "failed")
    return relay(response, requestID)
  }

  cancelled(signal) {
    if (this.closing || !this.server) return this.reject(503, "bridge_closed")
    if (signal?.aborted) return this.reject(503, "request_aborted")
    return undefined
  }

  observerBlocked(sessionID) {
    const observer = this.observer
    if (!observer) return false
    if (typeof observer.executionBlocked === "function") return observer.executionBlocked(sessionID)
    return observer.failed === true || observer.blocked?.has?.(sessionID) === true
  }

  finalGate(binding, sessionID, requestID, signal) {
    const cancelled = this.cancelled(signal)
    if (cancelled) return cancelled
    return this.gate(binding, sessionID, requestID)
  }

  gate(binding, sessionID, requestID) {
    if (this.closing || !this.server) return this.reject(503, "bridge_closed")
    if (this.getBinding(binding.handle) !== binding) return this.reject(409, "unknown_binding")
    if (binding.state !== "active") return this.reject(409, "sealed_binding")
    if (binding.bridgeEpoch !== this.epoch) return this.reject(409, "binding_epoch_mismatch")
    if (this.now() >= binding.expiresAt) {
      binding.state = "expired"
      return this.reject(410, "expired_binding")
    }
    if (!this.hooksReady()) return this.reject(409, "plugin_not_ready")
    if (binding.sessionID !== sessionID) return this.reject(409, "session_mismatch")
    if (requestID !== undefined && binding.activeRequestID !== requestID) return this.reject(409, "request_mismatch")
    if (requestID !== undefined) {
      if (this.observerBlocked(sessionID)) return this.reject(503, "observer_blocked")
      if (this.observer) {
        const intent = this.observer.intentForSession(sessionID)
        if (!intent || intent.requestID !== requestID) return this.reject(503, "intent_missing")
      }
    }
    return undefined
  }

  reject(status, code) {
    this.counts.rejected[code] = (this.counts.rejected[code] ?? 0) + 1
    this.trace("bridge.reject", { code, status })
    return Response.json({ error: { code } }, { status, headers: { "x-should-retry": "false" } })
  }
}

export function mapCanonical(value, transport = { chatgpt: CANONICAL_CHATGPT, openai: CANONICAL_OPENAI }) {
  let url
  try {
    url = new URL(value)
  } catch {
    return undefined
  }
  if (url.protocol !== "https:") return undefined
  if (url.origin === CANONICAL_CHATGPT && url.pathname.startsWith("/backend-api/codex/"))
    return `${transport.chatgpt}${url.pathname}${url.search}`
  if (url.origin === CANONICAL_OPENAI && url.pathname.startsWith("/v1/"))
    return `${transport.openai}${url.pathname}${url.search}`
  return undefined
}

export function newID() {
  return randomBytes(24).toString("base64url")
}

/**
 * The permit URL is the complete data-edge request URL. The default managed
 * transport is Responses; a legacy Chat or any other path is refused rather
 * than translated lossily.
 */
export function responsesDataEndpoint(value) {
  let url
  try {
    url = new URL(value)
  } catch {
    return undefined
  }
  if (url.protocol !== "http:") return undefined
  if (url.hostname !== "127.0.0.1") return undefined
  if (url.username || url.password || url.search || url.hash) return undefined
  if (url.pathname !== "/v1/responses") return undefined
  return url.toString()
}

function linkAbort(...signals) {
  const controller = new AbortController()
  const listeners = []
  for (const signal of signals) {
    if (!signal) continue
    if (signal.aborted) {
      controller.abort()
      break
    }
    const listener = () => controller.abort()
    signal.addEventListener("abort", listener, { once: true })
    listeners.push([signal, listener])
  }
  return {
    signal: controller.signal,
    dispose() {
      for (const [signal, listener] of listeners) signal.removeEventListener("abort", listener)
    },
  }
}

async function readBody(request) {
  const declared = Number(request.headers.get("content-length") ?? "0")
  if (Number.isFinite(declared) && declared > MAX_BRIDGE_BODY) return undefined
  if (!request.body) return ""
  const reader = request.body.getReader()
  const decoder = new TextDecoder()
  let text = ""
  let bytes = 0
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    bytes += value.byteLength
    if (bytes > MAX_BRIDGE_BODY) {
      await reader.cancel().catch(() => {})
      return undefined
    }
    text += decoder.decode(value, { stream: true })
  }
  text += decoder.decode()
  return text
}

function relay(response, sendID) {
  const headers = new Headers(response.headers)
  headers.delete("content-encoding")
  headers.delete("content-length")
  headers.delete("transfer-encoding")
  headers.set(BRIDGE_SEND_HEADER, sendID)
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers,
  })
}

function timingSafe(expected, actual) {
  if (typeof expected !== "string" || typeof actual !== "string") return false
  try {
    const left = Buffer.from(expected)
    const right = Buffer.from(actual)
    return left.length === right.length && timingSafeEqual(left, right)
  } catch {
    return false
  }
}

function safeCode(value, fallback) {
  return typeof value === "string" && /^[a-z0-9_]{1,64}$/.test(value) ? value : fallback
}

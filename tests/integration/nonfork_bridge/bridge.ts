import type { CredentialValue, ConnectionInfo } from "@opencode/client"
import type { ScopeKey, Target } from "./contract"
import {
  BINDING_HEADER,
  BRIDGE_AUTH_HEADER,
  BRIDGE_METHOD,
  BRIDGE_PATH,
  CANONICAL_CHATGPT,
  CANONICAL_OPENAI,
  DEFAULT_BINDING_TTL_MS,
  MANAGED_MODEL_ID,
  SCOPE_HEADER,
} from "./constants"
import { capabilityMatches, decodeScope, sameScope } from "./cap"
import { newHandle } from "./turnstate"
import { validateManagedWire } from "./wire"
import { buildProfile, mapRequest } from "./profiles"
import type { RouterClient, StrictClaim } from "./router-client"
import type { Trace } from "./trace"

export type BridgeBinding = {
  readonly handle: string
  readonly sessionID: string
  readonly humanRoot: string
  readonly affinity: string
  readonly pendingRevision: number
  readonly target: Target
  readonly expiresAt: number
  state: "active" | "sealed"
  apiHandle?: string
}

export type BridgeCounts = {
  requests: number
  rejected: Record<string, number>
  upstreamSends: number
  resolverCalls: number
  apiClaims: number
  releaseFailures: number
}

export type BridgeOptions = Readonly<{
  scope: ScopeKey
  capability: string
  hooksReady: () => boolean
  resolveCredential: (connection: ConnectionInfo) => Promise<CredentialValue | undefined>
  router?: RouterClient
  trace: Trace
  /** Fake loopback bases for the two canonical subscription origins. */
  transport: Readonly<{ chatgpt: string; openai: string }>
  now?: () => number
  bindingTTLms?: number
}>

/**
 * The real loopback bridge. It owns the only listener that receives managed
 * Responses traffic. Gate checks happen before any credential resolution,
 * claim or upstream send.
 */
export class Bridge {
  readonly epoch: string
  readonly counts: BridgeCounts = {
    requests: 0,
    rejected: {},
    upstreamSends: 0,
    resolverCalls: 0,
    apiClaims: 0,
    releaseFailures: 0,
  }
  private server: ReturnType<typeof Bun.serve> | undefined
  private closing = false
  private readonly bindings = new Map<string, BridgeBinding>()
  private readonly inflight = new Set<AbortController>()
  /** Handles already released, so a close/late-receipt race releases exactly once. */
  private readonly releasedClaims = new Set<string>()
  private readonly now: () => number

  constructor(readonly options: BridgeOptions) {
    this.epoch = options.scope.epoch
    this.now = options.now ?? Date.now
  }

  async start(): Promise<void> {
    if (this.server) return
    this.server = Bun.serve({
      hostname: "127.0.0.1",
      port: 0,
      fetch: (request) => this.handle(request),
    })
    this.options.trace.record("bridge.start", { epoch: this.epoch, port: this.server.port })
  }

  get url(): string {
    if (!this.server) throw new Error("bridge is not listening")
    return `http://127.0.0.1:${this.server.port}`
  }

  isReady(): boolean {
    return !this.closing && this.server !== undefined
  }

  authorize(input: {
    sessionID: string
    humanRoot: string
    affinity: string
    target: Target
    pendingRevision: number
  }): string {
    if (!this.isReady()) throw new Error("bridge is not ready")
    if (!input.sessionID || !input.humanRoot || !input.affinity)
      throw new Error("binding identity is incomplete")
    const handle = newHandle()
    this.bindings.set(handle, {
      handle,
      sessionID: input.sessionID,
      humanRoot: input.humanRoot,
      affinity: input.affinity,
      pendingRevision: input.pendingRevision,
      target: structuredClone(input.target),
      expiresAt: this.now() + (this.options.bindingTTLms ?? DEFAULT_BINDING_TTL_MS),
      state: "active",
    })
    return handle
  }

  has(handle: string): boolean {
    const binding = this.bindings.get(handle)
    return binding?.state === "active" && this.now() < binding.expiresAt
  }

  get(handle: string): BridgeBinding | undefined {
    return this.bindings.get(handle)
  }

  seal(handle: string): void {
    const binding = this.bindings.get(handle)
    if (binding) binding.state = "sealed"
  }

  revoke(handle: string): void {
    const binding = this.bindings.get(handle)
    if (!binding) return
    binding.state = "sealed"
    this.bindings.delete(handle)
  }

  async close(): Promise<void> {
    if (this.closing) return
    this.closing = true
    this.options.trace.record("bridge.close.start", { epoch: this.epoch, inflight: this.inflight.size })
    // Close the gate and seal this scope's bindings first, then abort its
    // inflight work, then stop the listener. Cleanup releases use a fresh
    // request, never the aborted signal.
    const handles: string[] = []
    for (const binding of this.bindings.values()) {
      binding.state = "sealed"
      if (binding.apiHandle) {
        handles.push(binding.apiHandle)
        binding.apiHandle = undefined
      }
    }
    for (const controller of this.inflight) controller.abort()
    this.inflight.clear()
    this.server?.stop(true)
    this.server = undefined
    for (const handle of handles) await this.releaseClaim(handle, "close")
    this.bindings.clear()
    this.options.trace.record("bridge.close.done", { epoch: this.epoch })
  }

  private async handle(request: Request): Promise<Response> {
    this.counts.requests++
    if (this.closing) return reject(this, 503, "bridge_closed")
    const path = new URL(request.url).pathname
    if (request.method !== BRIDGE_METHOD || path !== BRIDGE_PATH) return reject(this, 404, "not_found")

    if (!capabilityMatches(request.headers.get(BRIDGE_AUTH_HEADER), this.options.capability))
      return reject(this, 401, "cap_invalid")
    let requestScope: ScopeKey
    try {
      requestScope = decodeScope(request.headers.get(SCOPE_HEADER))
    } catch {
      return reject(this, 401, "scope_invalid")
    }
    if (!sameScope(requestScope, this.options.scope)) return reject(this, 401, "scope_mismatch")

    const handle = request.headers.get(BINDING_HEADER)
    if (!handle) return reject(this, 409, "missing_binding")
    const binding = this.bindings.get(handle)
    if (!binding) return reject(this, 409, "unknown_binding")
    if (binding.state !== "active") return reject(this, 409, "sealed_binding")
    if (this.now() >= binding.expiresAt) {
      binding.state = "sealed"
      return reject(this, 410, "expired_binding")
    }
    if (!this.options.hooksReady()) return reject(this, 409, "plugin_not_ready")
    const sessionID = request.headers.get("x-opencode-session-id")
    if (!sessionID || sessionID !== binding.sessionID) return reject(this, 409, "session_mismatch")
    const contentType = request.headers.get("content-type")?.toLowerCase() ?? ""
    if (!contentType.startsWith("application/json")) return reject(this, 415, "unsupported_media_type")

    const text = await readBody(request)
    if (text === undefined) return reject(this, 413, "body_too_large")
    // The body read is an async boundary: re-check the gate before parsing,
    // resolving a credential, claiming, or forwarding anything.
    const afterBody = this.requestGate(binding, sessionID)
    if (afterBody) return afterBody
    let wire: Record<string, unknown>
    try {
      wire = validateManagedWire(JSON.parse(text), MANAGED_MODEL_ID) as Record<string, unknown>
    } catch {
      return reject(this, 400, "invalid_wire")
    }

    const controller = new AbortController()
    this.inflight.add(controller)
    try {
      if (binding.target.kind === "subscription") {
        return await this.subscription(binding, wire, sessionID, controller.signal)
      }
      return await this.api(binding, wire, sessionID, text, controller.signal)
    } catch {
      return reject(this, 502, "bridge_upstream_failed")
    } finally {
      this.inflight.delete(controller)
    }
  }

  private async subscription(
    binding: BridgeBinding,
    wire: Record<string, unknown>,
    sessionID: string,
    signal: AbortSignal,
  ): Promise<Response> {
    if (binding.target.kind !== "subscription") throw new Error("binding kind changed")
    this.counts.resolverCalls++
    const credential = await this.options.resolveCredential(binding.target.connection)
    if (!credential) return reject(this, 502, "resolver_failed")
    const afterResolve = this.requestGate(binding, sessionID)
    if (afterResolve) return afterResolve
    const profile = buildProfile(
      binding.target,
      credential,
      { sessionID: binding.sessionID, humanRoot: binding.humanRoot, affinity: binding.affinity },
    )
    const mapped = mapRequest(profile, { ...wire, model: binding.target.model })
    const targetURL = mapCanonical(mapped.url, this.options.transport)
    if (!targetURL) return reject(this, 502, "canonical_url_rejected")
    const beforeSend = this.requestGate(binding, sessionID)
    if (beforeSend) return beforeSend
    if (signal.aborted) return reject(this, 503, "bridge_closed")
    this.counts.upstreamSends++
    this.options.trace.record("wire.subscription.request", {
      methodID: profile.methodID,
      endpoint: profile.endpoint,
      account: accountLabel(profile.accessToken),
      authorizationPresent: typeof mapped.headers.authorization === "string",
      chatgptAccountPresent: typeof mapped.headers["chatgpt-account-id"] === "string",
      model: binding.target.model,
      body: mapped.body,
    })
    const response = await fetch(targetURL, {
      method: mapped.method,
      headers: mapped.headers,
      body: JSON.stringify(mapped.body),
      signal,
    })
    return relay(response)
  }

  private async api(
    binding: BridgeBinding,
    wire: Record<string, unknown>,
    sessionID: string,
    text: string,
    signal: AbortSignal,
  ): Promise<Response> {
    if (binding.target.kind !== "api") throw new Error("binding kind changed")
    const router = this.options.router
    if (!router) return reject(this, 503, "router_unavailable")
    let handle = binding.apiHandle
    if (!handle) {
      this.counts.apiClaims++
      let claim: StrictClaim
      try {
        claim = await router.claim(
          {
            session: binding.sessionID,
            humanRoot: binding.humanRoot,
            endpoint: binding.target.endpoint,
            model: binding.target.model,
          },
          {
            signal,
            onLateClaim: (late) => {
              // The bridge closed or the binding was sealed while the claim
              // was in flight. The receipt is known now, so release it; never
              // issue a binding or send inference data for it.
              binding.state = "sealed"
              void this.releaseClaim(late.handle, "late_claim")
            },
          },
        )
      } catch (error) {
        // An uncertain claim result is terminal for this turn. Seal instead of
        // retrying against the current selection.
        binding.state = "sealed"
        const code = error instanceof Error && "code" in error ? String((error as { code: unknown }).code) : "claim_failed"
        const safe = safeCode(code)
        return reject(this, 502, safe.startsWith("claim_") ? safe : `claim_${safe}`)
      }
      const expected = binding.target
      const matched =
        claim.endpoint === expected.endpoint &&
        claim.provider === expected.provider &&
        claim.model === expected.model &&
        claim.config_revision === expected.configRevision
      if (!matched) {
        const release = await this.releaseClaim(claim.handle, "receipt_mismatch")
        // Seal regardless: a mismatch is terminal for this frozen turn and
        // must never claim a newer pending selection in its place.
        binding.state = "sealed"
        this.options.trace.record("api.receipt.mismatch", {
          expected: {
            endpoint: expected.endpoint,
            provider: expected.provider,
            model: expected.model,
            configRevision: expected.configRevision,
          },
          actual: {
            endpoint: claim.endpoint,
            provider: claim.provider,
            model: claim.model,
            configRevision: claim.config_revision,
          },
          released: release,
        })
        return reject(this, 409, "receipt_mismatch")
      }
      const afterClaim = this.requestGate(binding, sessionID)
      if (afterClaim) {
        await this.releaseClaim(claim.handle, "post_claim_gate")
        return afterClaim
      }
      // Assign only after the synchronous gate check: a close cannot interleave
      // between this assignment and the next check.
      binding.apiHandle = claim.handle
      handle = claim.handle
      this.options.trace.record("api.receipt.matched", {
        provider: claim.provider,
        model: claim.model,
        configRevision: claim.config_revision,
      })
    }
    const beforeStrict = this.requestGate(binding, sessionID)
    if (beforeStrict) {
      await this.releaseClaim(handle, "pre_strict_gate")
      return beforeStrict
    }
    if (signal.aborted) {
      await this.releaseClaim(handle, "aborted_before_strict")
      return reject(this, 503, "bridge_closed")
    }
    this.counts.upstreamSends++
    this.options.trace.record("wire.api.request", {
      provider: binding.target.provider,
      endpoint: binding.target.endpoint,
      model: wire.model,
    })
    const response = await router.strict(text, handle, sessionID, signal)
    return relay(response)
  }

  /**
   * Re-runs every lifecycle/binding check that can change across an async
   * boundary. The listener and scope are checked before any credential,
   * claim, or upstream work.
   */
  private requestGate(binding: BridgeBinding, sessionID: string): Response | undefined {
    if (this.closing || this.server === undefined) return reject(this, 503, "bridge_closed")
    if (this.bindings.get(binding.handle) !== binding) return reject(this, 409, "unknown_binding")
    if (binding.state !== "active") return reject(this, 409, "sealed_binding")
    if (this.now() >= binding.expiresAt) {
      binding.state = "sealed"
      return reject(this, 410, "expired_binding")
    }
    if (!this.options.hooksReady()) return reject(this, 409, "plugin_not_ready")
    if (binding.sessionID !== sessionID) return reject(this, 409, "session_mismatch")
    return undefined
  }

  private async releaseClaim(handle: string, reason: string): Promise<boolean> {
    if (this.releasedClaims.has(handle)) return true
    this.releasedClaims.add(handle)
    const router = this.options.router
    if (!router) return true
    try {
      await router.release(handle)
      this.options.trace.record("api.claim.released", { reason, released: true })
      return true
    } catch {
      this.counts.releaseFailures++
      this.options.trace.record("api.claim.released", { reason, released: false })
      return false
    }
  }
}

function reject(bridge: Bridge, status: number, code: string): Response {
  bridge.counts.rejected[code] = (bridge.counts.rejected[code] ?? 0) + 1
  bridge.options.trace.record("bridge.reject", { code, status })
  return Response.json(
    { error: { code } },
    { status, headers: { "x-should-retry": "false" } },
  )
}

async function readBody(request: Request): Promise<string | undefined> {
  const declared = Number(request.headers.get("content-length") ?? "0")
  if (Number.isFinite(declared) && declared > 4 * 1024 * 1024) return undefined
  const text = await request.text()
  return text.length > 4 * 1024 * 1024 ? undefined : text
}

function mapCanonical(value: string, transport: BridgeOptions["transport"]): string | undefined {
  let url: URL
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

function relay(response: Response): Response {
  const headers = new Headers(response.headers)
  // The body is already decoded by fetch; do not forward transport encoding
  // or a stale length to the local Responses client.
  headers.delete("content-encoding")
  headers.delete("content-length")
  headers.delete("transfer-encoding")
  return new Response(response.body, {
    status: response.status,
    statusText: response.statusText,
    headers,
  })
}

function accountLabel(accessToken: string): string {
  const match = /-([ab])-g\d+$/.exec(accessToken)
  return match?.[1] ?? "unknown"
}

function safeCode(value: string): string {
  return /^[a-z0-9_]{1,64}$/.test(value) ? value : "failed"
}

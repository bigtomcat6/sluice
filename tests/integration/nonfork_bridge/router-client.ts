import { MANAGED_MODEL_ID, ROUTER_SCOPE_CAPABILITY_HEADER, ROUTER_STRICT_HANDLE_HEADER } from "./constants"

export class RouterError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
  ) {
    super(`router ${status} ${code}`)
  }
}

export type PairResult = Readonly<{ scopeID: string; capability: string }>

export type StrictClaim = Readonly<{
  handle: string
  binding_id: string
  endpoint: string
  provider: string
  model: string
  config_revision: string
  expires_at: string
}>

export type RouterClientOptions = Readonly<{
  controlURL: string
  dataURL: string
  controlToken: string
  dataToken: string
}>

/** A narrow client over the real Core control and strict data edges. */
export class RouterClient {
  capability: string | undefined
  scopeID: string | undefined

  constructor(private readonly options: RouterClientOptions) {}

  async pair(instance: string, location: string): Promise<PairResult> {
    const body = await this.control("/api/v3/opencode/scopes", "POST", { instance_id: instance, location })
    const scopeID = body && isRecord(body.scope) && typeof body.scope.id === "string" ? body.scope.id : undefined
    if (!scopeID || typeof body.capability !== "string")
      throw new Error("router pairing response is missing a scope or capability")
    this.scopeID = scopeID
    this.capability = body.capability
    return { scopeID, capability: body.capability }
  }

  async configRevision(): Promise<string> {
    const body = await this.control("/api/v3/config", "GET")
    if (!isRecord(body) || typeof body.revision !== "string" || body.revision.length === 0)
      throw new Error("router config revision is unavailable")
    return body.revision
  }

  async readScope(): Promise<Record<string, unknown>> {
    if (!this.scopeID) throw new Error("router scope is not paired")
    return this.control(`/api/v3/opencode/scopes/${this.scopeID}`, "GET")
  }

  async select(provider: string, expectedRevision: number): Promise<Record<string, unknown>> {
    if (!this.scopeID) throw new Error("router scope is not paired")
    return this.control(`/api/v3/opencode/scopes/${this.scopeID}/selection`, "POST", {
      selection_revision: expectedRevision,
      endpoint: MANAGED_MODEL_ID,
      provider,
      model: MANAGED_MODEL_ID,
    })
  }

  /**
   * Claims a strict handle. The signal is raced, not passed to fetch: when a
   * close interrupts the wait, a receipt that arrives later is still reported
   * through `onLateClaim` so the caller can release it instead of leaking it.
   */
  async claim(
    input: {
      session: string
      humanRoot: string
      endpoint: string
      model: string
    },
    options: { signal?: AbortSignal; onLateClaim?: (claim: StrictClaim) => void } = {},
  ): Promise<StrictClaim> {
    if (!this.capability) throw new Error("router capability is not paired")
    const request = (async (): Promise<StrictClaim> => {
      const response = await fetch(`${this.options.controlURL}/api/v3/opencode/plugin/claims`, {
        method: "POST",
        headers: {
          "content-type": "application/json",
          [ROUTER_SCOPE_CAPABILITY_HEADER]: this.capability!,
        },
        body: JSON.stringify({
          session: input.session,
          human_root: input.humanRoot,
          endpoint: input.endpoint,
          model: input.model,
        }),
      })
      const body = await readJson(response)
      if (!response.ok) throw new RouterError(response.status, errorCode(body))
      if (!isRecord(body) || typeof body.handle !== "string")
        throw new RouterError(response.status, "invalid_claim_response")
      return body as StrictClaim
    })()

    const signal = options.signal
    if (!signal) return request
    if (signal.aborted) {
      request.then((claim) => options.onLateClaim?.(claim), () => {})
      throw new RouterError(0, "claim_aborted")
    }
    return await new Promise<StrictClaim>((resolve, reject) => {
      let settled = false
      const onAbort = () => {
        if (settled) return
        settled = true
        reject(new RouterError(0, "claim_aborted"))
        request.then((claim) => options.onLateClaim?.(claim), () => {})
      }
      signal.addEventListener("abort", onAbort, { once: true })
      request.then(
        (claim) => {
          if (settled) return
          settled = true
          signal.removeEventListener("abort", onAbort)
          resolve(claim)
        },
        (error) => {
          if (settled) return
          settled = true
          signal.removeEventListener("abort", onAbort)
          reject(error)
        },
      )
      if (signal.aborted) onAbort()
    })
  }

  async release(handle: string, signal?: AbortSignal): Promise<void> {
    if (!this.capability) throw new Error("router capability is not paired")
    const response = await fetch(`${this.options.controlURL}/api/v3/opencode/plugin/release`, {
      method: "POST",
      headers: {
        "content-type": "application/json",
        [ROUTER_SCOPE_CAPABILITY_HEADER]: this.capability,
      },
      body: JSON.stringify({ handle }),
      signal,
    })
    const body = await readJson(response)
    if (!response.ok) throw new RouterError(response.status, errorCode(body))
    if (!isRecord(body) || body.released !== true)
      throw new RouterError(response.status, "release_not_confirmed")
  }

  /** Exactly one strict data request; the handle is never placed in the URL. */
  async strict(body: string, handle: string, sessionID: string, signal?: AbortSignal): Promise<Response> {
    return fetch(`${this.options.dataURL}/v1/responses`, {
      method: "POST",
      headers: {
        authorization: `Bearer ${this.options.dataToken}`,
        "content-type": "application/json",
        [ROUTER_STRICT_HANDLE_HEADER]: handle,
        "x-opencode-session": sessionID,
      },
      body,
      signal,
    })
  }

  private async control(path: string, method: string, body?: unknown): Promise<Record<string, unknown>> {
    const response = await fetch(`${this.options.controlURL}${path}`, {
      method,
      headers: {
        authorization: `Bearer ${this.options.controlToken}`,
        ...(body === undefined ? {} : { "content-type": "application/json" }),
      },
      body: body === undefined ? undefined : JSON.stringify(body),
    })
    const parsed = await readJson(response)
    if (!response.ok) throw new RouterError(response.status, errorCode(parsed))
    if (!isRecord(parsed)) throw new RouterError(response.status, "invalid_response")
    return parsed
  }
}

async function readJson(response: Response): Promise<unknown> {
  const text = await response.text()
  if (text.length === 0) return undefined
  try {
    return JSON.parse(text)
  } catch {
    return undefined
  }
}

function errorCode(value: unknown): string {
  if (!isRecord(value) || !isRecord(value.error) || typeof value.error.code !== "string") return "router_error"
  return value.error.code
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

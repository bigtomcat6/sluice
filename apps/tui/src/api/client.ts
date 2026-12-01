// Authenticated control REST client. Native fetch only; the bearer token is
// attached to the request but is never persisted, logged or copied into an
// error/state value.
import { CompatibilityError, DecodeError, decodeSnapshot } from "./decode"
import type { CoreBuild, SelectionSummary, Snapshot } from "./schema"
import { CORE_BUILD } from "../build-info"

// HttpResponse is the minimal response surface the client and SSE reader need.
// The native Response satisfies it.
export interface HttpResponse {
  readonly status: number
  readonly ok: boolean
  readonly body: ReadableStream<Uint8Array> | null
  json?(): Promise<unknown>
}

// FetchLike is the injectable transport seam. Production passes global fetch.
export type FetchLike = (
  url: string,
  init: { method: string; headers: Record<string, string>; signal: AbortSignal; body?: string },
) => Promise<HttpResponse>

// AuthError is HTTP 401/403 from the control plane (missing/invalid control
// token or rejected host/origin). It stops blind retries.
export class AuthError extends Error {
  readonly status: number

  constructor(status: number) {
    super("authentication_required")
    this.name = "AuthError"
    this.status = status
  }
}

// HttpError is any other non-success status. Only the numeric status is kept.
export class HttpError extends Error {
  readonly status: number

  constructor(status: number) {
    super(`http_${status}`)
    this.name = "HttpError"
    this.status = status
  }
}

export interface FetchSnapshotOptions {
  expectedBuild?: CoreBuild
  baseUrl: string
  token: string
  fetch: FetchLike
  signal: AbortSignal
}

function authHeaders(token: string, accept: string): Record<string, string> {
  return { authorization: `Bearer ${token}`, accept }
}

// discardBody cancels an unused response body before a failure is reported. It
// never reads, drains or logs the body; cancellation is best effort.
export async function discardBody(response: HttpResponse): Promise<void> {
  const body = response.body
  if (body === null) return
  try {
    await body.cancel()
  } catch {
    /* best effort: never read or log the body */
  }
}

export const MAX_SNAPSHOT_BYTES = 512 * 1024

export async function readSnapshotJSON(response: HttpResponse, signal?: AbortSignal, preserveGeneration = false): Promise<unknown> {
  if (response.body === null) throw new DecodeError("invalid_json")
  const reader = response.body.getReader()
  const decoder = new TextDecoder("utf-8", { fatal: true })
  let bytes = 0, text = ""
  const abort = () => { void reader.cancel().catch(() => {}) }
  signal?.addEventListener("abort", abort)
  try {
    if (signal?.aborted) { abort(); throw new DecodeError("invalid_json") }
    for (;;) {
      const { done, value } = await reader.read()
      if (done) break
      bytes += value.byteLength
      if (bytes > MAX_SNAPSHOT_BYTES) throw new DecodeError("invalid_json")
      text += decoder.decode(value, { stream: true })
    }
    text += decoder.decode()
    // v2 selection receipts encode int64 generation as a JSON number. The
    // native reviver source preserves its exact digits before JS rounding.
    return JSON.parse(text, preserveGeneration ? (key, value, context?: { source?: string }) =>
      key === "generation" && typeof value === "number" ? context?.source : value : undefined)
  } catch {
    await reader.cancel().catch(() => {})
    throw new DecodeError("invalid_json")
  } finally {
    signal?.removeEventListener("abort", abort)
    reader.releaseLock()
  }
}

// fetchSnapshot performs the startup REST read and decodes it. It is a plain
// request: no caching, no retry logic (the controller owns retries).
export async function fetchSnapshot(options: FetchSnapshotOptions): Promise<Snapshot> {
  const response = await options.fetch(`${options.baseUrl}/api/v2/snapshot`, {
    method: "GET",
    headers: authHeaders(options.token, "application/json"),
    signal: options.signal,
  })
  if (response.status === 401 || response.status === 403) {
    await discardBody(response)
    throw new AuthError(response.status)
  }
  if (!response.ok) {
    await discardBody(response)
    if (response.status === 404 || response.status === 405) throw new CompatibilityError("api_version_incompatible")
    throw new HttpError(response.status)
  }
  const raw = await readSnapshotJSON(response, options.signal)
  return decodeSnapshot(raw, options.expectedBuild ?? CORE_BUILD)
}

export { authHeaders }

// v2 calls this field provider, but its value is the account ID, not a template.
// The receipt supplies a generation floor; the ordered snapshot remains authoritative.
export type SelectionReceipt = Pick<SelectionSummary, "endpoint" | "current" | "generation">
export async function postSelection(options: FetchSnapshotOptions, endpoint: string, accountId: string): Promise<SelectionReceipt> {
  const response = await options.fetch(`${options.baseUrl}/api/v2/endpoints/${encodeURIComponent(endpoint)}/selection`, {
    method: "POST",
    headers: { ...authHeaders(options.token, "application/json"), "content-type": "application/json" },
    signal: options.signal,
    body: JSON.stringify({ provider: accountId }),
  })
  if (!response.ok) {
    await discardBody(response)
    if (response.status === 401 || response.status === 403) throw new AuthError(response.status)
    throw new HttpError(response.status)
  }
  const raw = await readSnapshotJSON(response, options.signal, true)
  if (!raw || typeof raw !== "object") throw new DecodeError("invalid_type")
  const value = raw as Record<string, unknown>
  if (value.endpoint !== endpoint || value.current !== accountId || typeof value.generation !== "string" ||
    !/^[1-9][0-9]{0,18}$/.test(value.generation) || BigInt(value.generation) > 9223372036854775807n) throw new DecodeError("invalid_type")
  return { endpoint, current: accountId, generation: value.generation }
}

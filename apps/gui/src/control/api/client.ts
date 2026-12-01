// Authenticated control REST client. Native fetch only; the bearer token is
// attached to the request but is never persisted, logged or copied into an
// error/state value.
import { CompatibilityError, DecodeError, decodeSnapshot, type CoreCompatibilityPolicy } from "./decode"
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

// HttpError is any other non-success status. The numeric status, one bounded
// machine code and one bounded human reason are kept apart: callers must branch
// on `code`, never on prose.
export class HttpError extends Error {
  readonly status: number
  // Optional sanitized server reason (already bounded by the server); never a raw body.
  readonly detail?: string
  // Optional bounded machine code from the `error.code` envelope member.
  readonly code?: string

  constructor(status: number, detail?: string, code?: string) {
    super(`http_${status}`)
    this.name = "HttpError"
    this.status = status
    this.detail = detail
    this.code = code
  }
}

export interface FetchSnapshotOptions {
  compatibilityPolicy?: () => CoreCompatibilityPolicy | null
  compatibilityGeneration?: () => number
  assertCurrent?: () => void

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

async function readSnapshotText(response: HttpResponse, signal?: AbortSignal, maxBytes = MAX_SNAPSHOT_BYTES): Promise<string> {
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
      if (bytes > maxBytes) throw new DecodeError("invalid_json")
      text += decoder.decode(value, { stream: true })
    }
    if (signal?.aborted) throw new DecodeError("invalid_json")
    text += decoder.decode()
    return text
  } catch {
    await reader.cancel().catch(() => {})
    throw new DecodeError("invalid_json")
  } finally {
    signal?.removeEventListener("abort", abort)
    reader.releaseLock()
  }
}

// hasDuplicateJSONKeys rejects duplicate object names (including escaped names)
// before any decoded object can silently keep only the last value.
export function hasDuplicateJSONKeys(text: string): boolean {
  let i = 0
  const ws = () => { while (i < text.length && /\s/.test(text[i])) i++ }
  const string = (): string => {
    const start = i
    i++
    while (i < text.length) {
      if (text[i] === "\\") { i += 2; continue }
      if (text[i] === '"') { i++; return JSON.parse(text.slice(start, i)) as string }
      i++
    }
    throw new Error("unterminated string")
  }
  const value = (): boolean => {
    ws()
    if (text[i] === "{") return object()
    if (text[i] === "[") return array()
    if (text[i] === '"') { string(); return false }
    while (i < text.length && !/[\s,\]}]/.test(text[i])) i++
    return false
  }
  const object = (): boolean => {
    i++; ws()
    const keys = new Set<string>()
    if (text[i] === "}") { i++; return false }
    for (;;) {
      ws()
      if (text[i] !== '"') throw new Error("object key")
      const key = string()
      if (keys.has(key)) return true
      keys.add(key)
      ws()
      if (text[i] !== ":") throw new Error("colon")
      i++
      if (value()) return true
      ws()
      if (text[i] === ",") { i++; continue }
      if (text[i] === "}") { i++; return false }
      throw new Error("object")
    }
  }
  const array = (): boolean => {
    i++; ws()
    if (text[i] === "]") { i++; return false }
    for (;;) {
      if (value()) return true
      ws()
      if (text[i] === ",") { i++; continue }
      if (text[i] === "]") { i++; return false }
      throw new Error("array")
    }
  }
  try {
    if (value()) return true
    ws()
    return i !== text.length
  } catch {
    return true
  }
}

export async function readSnapshotJSON(response: HttpResponse, signal?: AbortSignal, preserveGeneration = false, maxBytes = MAX_SNAPSHOT_BYTES): Promise<unknown> {
  const text = await readSnapshotText(response, signal, maxBytes)
  // v3 selection receipts encode int64 generation as a JSON number. The
  // native reviver source preserves its exact digits before JS rounding.
  try {
    return JSON.parse(text, preserveGeneration ? (key, value, context?: { source?: string }) =>
      key === "generation" && typeof value === "number" ? context?.source : value : undefined)
  } catch {
    throw new DecodeError("invalid_json")
  }
}

// fetchSnapshot performs the startup REST read and decodes it. It is a plain
// request: no caching, no retry logic (the controller owns retries).
export async function fetchSnapshot(options: FetchSnapshotOptions): Promise<Snapshot> {
  const admission = captureCompatibility(options)
  const response = await options.fetch(`${options.baseUrl}/api/v3/snapshot`, {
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
  return decodeSnapshot(raw, options.expectedBuild ?? CORE_BUILD, admission())
}

export { authHeaders }

// The provider field is a provider ID, not a preset.
// The receipt supplies a generation floor and optional validated warnings; the
// ordered snapshot remains the live authority.
export interface SelectionReceipt {
  endpoint: string
  current: string
  generation: string
  warnings?: string[]
}

export function decodeSelectionReceipt(raw: unknown, endpoint: string, accountId: string): SelectionReceipt {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) throw new DecodeError("invalid_type")
  const value = raw as Record<string, unknown>
  if (value.endpoint !== endpoint || value.current !== accountId || typeof value.generation !== "string" ||
    !/^[1-9][0-9]{0,18}$/.test(value.generation) || BigInt(value.generation) > 9223372036854775807n) throw new DecodeError("invalid_type")
  let warnings: string[] | undefined
  if (value.warnings !== undefined) {
    if (!Array.isArray(value.warnings) || value.warnings.length > 64) throw new DecodeError("invalid_type")
    warnings = value.warnings.map(warning => {
      if (typeof warning !== "string" || !warning || !warning.isWellFormed() || new TextEncoder().encode(warning).length > 1024 || /[\u0000-\u001f\u007f-\u009f]/.test(warning)) throw new DecodeError("invalid_type")
      return warning
    })
  }
  return { endpoint, current: accountId, generation: value.generation,
    ...(warnings === undefined ? {} : { warnings }) }
}

export async function postSelection(options: FetchSnapshotOptions, endpoint: string, accountId: string): Promise<SelectionReceipt> {
  const admission = captureCompatibility(options)
  const response = await options.fetch(`${options.baseUrl}/api/v3/endpoints/${encodeURIComponent(endpoint)}/selection`, {
    method: "POST",
    headers: { ...authHeaders(options.token, "application/json"), "content-type": "application/json" },
    signal: options.signal,
    body: JSON.stringify({ provider: accountId }),
  })
  if (!response.ok) {
    if (response.status === 401 || response.status === 403) {
      await discardBody(response)
      throw new AuthError(response.status)
    }
    await discardBody(response)
    throw new HttpError(response.status)
  }
  const raw = await readSnapshotJSON(response, options.signal, true)
  admission()
  return decodeSelectionReceipt(raw, endpoint, accountId)
}

// Capture local admission at request start. Revoke/reacquire with the same public
// proof still fails the frozen generation; stable renewals retain the binding.
export function captureCompatibility(options: Pick<FetchSnapshotOptions, "compatibilityPolicy" | "compatibilityGeneration" | "assertCurrent" | "signal">): () => CoreCompatibilityPolicy | undefined {
  const generation = options.compatibilityGeneration?.()
  const initial = options.compatibilityPolicy?.()
  const binding = JSON.stringify(initial)
  const check = () => {
    options.assertCurrent?.()
    if (options.compatibilityGeneration?.() !== generation) throw new CompatibilityError("release_incompatible")
    const current = options.compatibilityPolicy?.()
    if (options.compatibilityPolicy && (!current || JSON.stringify(current) !== binding)) throw new CompatibilityError("release_incompatible")
    if (options.signal.aborted) throw new DOMException("Aborted", "AbortError")
    return current ?? undefined
  }
  check()
  return check
}

// The existing connection owner uses this for config bodies too. Cancellation
// invalidates readers even when an injected transport ignores AbortSignal.
export function guardResponse(response: HttpResponse, check: () => void, signal: AbortSignal): HttpResponse {
  if (!response.body) return response
  const reader = response.body.getReader()
  let finished = false
  let abort: () => void = () => {}
  const body = new ReadableStream<Uint8Array>({
    start(controller) { abort = () => { if (finished) return; finished = true; void reader.cancel().catch(() => {}); controller.error(new CompatibilityError("release_incompatible")); signal.removeEventListener("abort", abort) }; signal.addEventListener("abort", abort, {once:true}); if (signal.aborted) abort() },
    async pull(controller) { if (finished) return; try { check(); const row = await reader.read(); if (finished) return; check(); if (row.done) { finished = true; signal.removeEventListener("abort", abort); controller.close(); reader.releaseLock() } else controller.enqueue(row.value) } catch(error) { if (!finished) { finished = true; signal.removeEventListener("abort", abort); void reader.cancel().catch(() => {}); controller.error(error) } } },
    cancel() { finished = true; signal.removeEventListener("abort", abort); return reader.cancel() },
  })
  return {status:response.status,ok:response.ok,body}
}

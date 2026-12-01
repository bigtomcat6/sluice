// Routing-policy control calls: read-only preview, pin / unpin, provider
// recency and per-provider health. Every response passes a strict decoder.
import { HttpError, authHeaders, discardBody, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client"
import { controlRequest, validID, validLinkID, type Card, type PolicyGroup, type Schedule, type SpecMode, type Thinking } from "./config-client"
import { decodeCapabilities, decodePinReceipt, decodeProviderRecency, decodeRoutingPreview, instant, routingInvalid, type Capabilities, type PinReceipt, type ProviderRecency, type RoutingPreviewResult } from "./routing-decode"

export type { PinReceipt, ProviderRecency, RoutingPreviewResult } from "./routing-decode"
export interface DraftLink { id: string; models: string[]; model: string; spec_mode?: SpecMode; route: Card[]; attempts: number; thinking?: Record<string, Thinking> }
export interface RoutingDraft { schedules?: Schedule[]; groups?: PolicyGroup[]; links?: DraftLink[] }
export type PreviewSubject = { route: string; pin?: string } | { group: string } | { schedule: string }
export interface RoutingPreviewRequest { at: string; draft: RoutingDraft; subject: PreviewSubject }

const MAX_PREVIEW_REQUEST = 256 * 1024, MAX_PREVIEW_RESPONSE = 64 * 1024, MAX_PIN_RESPONSE = 64 * 1024, MAX_RECENCY_RESPONSE = 256 * 1024
const bytes = (text: string) => new TextEncoder().encode(text).length

function subjectKind(subject: PreviewSubject): "route" | "group" | "schedule" {
  const keys = Object.keys(subject)
  if ("route" in subject) {
    if (!validLinkID(subject.route) || keys.some(k => k !== "route" && k !== "pin") || subject.pin !== undefined && !validID(subject.pin)) routingInvalid()
    return "route"
  }
  if (keys.length !== 1) routingInvalid()
  if ("group" in subject) { if (!validID(subject.group)) routingInvalid(); return "group" }
  if (!validID(subject.schedule)) routingInvalid()
  return "schedule"
}
// Read-only: Core never reads credentials, writes state or calls upstream here.
export async function previewRouting(options: FetchSnapshotOptions, req: RoutingPreviewRequest): Promise<RoutingPreviewResult> {
  const kind = subjectKind(req.subject)
  instant(req.at)
  const body = JSON.stringify({ at: req.at, draft: req.draft, subject: req.subject })
  if (bytes(body) > MAX_PREVIEW_REQUEST) routingInvalid()
  return decodeRoutingPreview(await controlRequest(options, "POST", "routing/preview", body, { maxBytes: MAX_PREVIEW_RESPONSE }), kind, "route" in req.subject ? req.subject.pin : undefined)
}
// Pin with the revision the caller just published; Core answers 409
// config_revision_conflict (ConfigConflictError) when it is no longer current.
export async function pinProvider(options: FetchSnapshotOptions, endpoint: string, provider: string, configRevision: string): Promise<PinReceipt> {
  if (!validLinkID(endpoint) || !validID(provider) || !/^[0-9a-f]{64}$/.test(configRevision)) routingInvalid()
  const raw = await controlRequest(options, "POST", `endpoints/${endpoint}/selection`, JSON.stringify({ provider, config_revision: configRevision }), { preserveGeneration: true, maxBytes: MAX_PIN_RESPONSE })
  return decodePinReceipt(raw, endpoint, provider)
}
export async function unpinProvider(options: FetchSnapshotOptions, endpoint: string): Promise<PinReceipt> {
  if (!validLinkID(endpoint)) routingInvalid()
  const raw = await controlRequest(options, "DELETE", `endpoints/${endpoint}/selection`, undefined, { preserveGeneration: true, maxBytes: MAX_PIN_RESPONSE })
  return decodePinReceipt(raw, endpoint, null)
}
export async function getProviderRecency(options: FetchSnapshotOptions): Promise<ProviderRecency> {
  return decodeProviderRecency(await controlRequest(options, "GET", "usage/provider-recency", undefined, { maxBytes: MAX_RECENCY_RESPONSE }))
}

export interface HealthObservation { model: string; state: "unknown" | "healthy" | "cooling" | "auth_error" | "degraded"; observed_at: string | null; retry_at: string | null; status: number | null; error_code: string | null; window_start: string; requests: number; errors: number; ttft_ms: number | null }
export interface ProviderHealth { provider: string; config_revision: string; server_epoch: string; as_of: string; observations: HealthObservation[]; truncated: boolean }
const fail = (): never => { throw new Error("failover_invalid") }
const obj = (v: unknown): Record<string, unknown> => v !== null && typeof v === "object" && !Array.isArray(v) ? v as Record<string, unknown> : fail()
const text = (v: unknown, max = 64): string => typeof v === "string" && v.length <= max && !/[\u0000-\u001f\u007f]/.test(v) ? v : fail()
const stamp = (v: unknown): string => typeof v === "string" && v.length <= 35 && v.endsWith("Z") && Number.isFinite(Date.parse(v)) ? v : fail()
const count = (v: unknown): number => typeof v === "number" && Number.isSafeInteger(v) && v >= 0 ? v : fail()
const PROVIDER = /^[a-z0-9][a-z0-9._-]{0,63}$/
export function decodeProviderHealth(v: unknown): ProviderHealth {
  const r = obj(v)
  if (!PROVIDER.test(text(r.provider)) || !/^[a-f0-9]{64}$/.test(text(r.config_revision)) || !/^[a-f0-9]{32}$/.test(text(r.server_epoch)) || !Array.isArray(r.observations) || r.observations.length > 4096 || typeof r.truncated !== "boolean") return fail()
  const observations = r.observations.map(v => {
    const o = obj(v), state = text(o.state) as HealthObservation["state"]
    if (!["unknown", "healthy", "cooling", "auth_error", "degraded"].includes(state) || !PROVIDER.test(text(o.model))) return fail()
    return { model: text(o.model), state, observed_at: o.observed_at === null ? null : stamp(o.observed_at), retry_at: o.retry_at === null ? null : stamp(o.retry_at), status: o.status === null ? null : count(o.status), error_code: o.error_code === null ? null : text(o.error_code), window_start: stamp(o.window_start), requests: count(o.requests), errors: count(o.errors), ttft_ms: o.ttft_ms === null ? null : count(o.ttft_ms) }
  })
  return { provider: text(r.provider), config_revision: text(r.config_revision), server_epoch: text(r.server_epoch), as_of: stamp(r.as_of), observations, truncated: r.truncated }
}
async function read(o: FetchSnapshotOptions, path: string, max: number) {
  const r = await o.fetch(o.baseUrl + path, { method: "GET", headers: authHeaders(o.token, "application/json"), signal: o.signal })
  if (!r.ok) { await discardBody(r); throw new HttpError(r.status) }
  return readSnapshotJSON(r, o.signal, false, max)
}
export async function readCapabilities(o: FetchSnapshotOptions): Promise<Capabilities> { return decodeCapabilities(await read(o, "/api/v3/failover/capabilities", 4096)) }
export async function readProviderHealth(o: FetchSnapshotOptions, id: string) {
  if (!PROVIDER.test(id)) return fail()
  return decodeProviderHealth(await read(o, `/api/v3/providers/${id}/health`, 32768))
}

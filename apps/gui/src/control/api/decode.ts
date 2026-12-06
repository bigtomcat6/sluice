// Exact known-field boundary for the C2 API3 DTO. Unknown additive values
// are never retained, formatted, or interpreted. No legacy/fee wire branch.
import type { CoreBuild, Snapshot, ProviderStats, SelectionSummary, RoutingRequest, ClientSession, ModelCapabilities } from "./schema"
import type { Capacity, CapacityConcurrency, CapacityHold, CapacityRate, CapacityScope } from "./schema"
import type { Condition } from "../condition"
import { decodeAllocationObservation, decodeAllocationPreview, decodeSelectionRouting, MAX_RECORDED_ATTEMPTS } from "../routing-decode"
import type { AllocationObservation, AllocationWaiting, WaitingAllocation } from "../allocation"
import { CORE_BUILD } from "../build-info"

export type DecodeReason = "invalid_json" | "invalid_type" | "missing_field" | "invalid_enum" | "invalid_number" | "invalid_sequence" | "invalid_epoch" | "invalid_timestamp" | "api_version_incompatible" | "release_incompatible" | "legacy_core_incompatible"
export class DecodeError extends Error {
  readonly reason: DecodeReason
  constructor(reason: DecodeReason) { super(`snapshot decode failed: ${reason}`); this.name = "DecodeError"; this.reason = reason }
}
export class CompatibilityError extends DecodeError {
  constructor(reason: "api_version_incompatible" | "release_incompatible" | "legacy_core_incompatible") { super(reason); this.name = "CompatibilityError" }
}
export class ApiVersionError extends CompatibilityError { constructor() { super("api_version_incompatible"); this.name = "ApiVersionError" } }
export const SUPPORTED_API_MAJOR = 3
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/
const PROVIDER_APIS = ["openai-compatible", "openai-responses", "anthropic-messages", "gemini", "ollama", "system-one", "openai-decisions", "gemini-decisions", "openrouter-decisions"] as const
const HASH = /^[0-9a-f]{64}$/
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/
const encoder = new TextEncoder()
function fail(reason: DecodeReason): never { throw new DecodeError(reason) }
function record(v: unknown): Record<string, unknown> { if (typeof v !== "object" || v === null || Array.isArray(v)) fail("invalid_type"); return v as Record<string, unknown> }
function own(o: Record<string, unknown>, k: string): unknown { if (!Object.hasOwn(o,k)) fail("missing_field"); return o[k] }
function text(o: Record<string, unknown>, k: string, max = 256): string {
  const v = own(o,k)
  if (typeof v !== "string" || !v.isWellFormed() || CONTROL.test(v) || encoder.encode(v).length > max) fail("invalid_type")
  return v
}
function name(o: Record<string, unknown>, k: string): string { const v = text(o,k); if (!v) fail("invalid_type"); return v }
function slug(o: Record<string, unknown>, k: string): string { const v = text(o,k); if (!SLUG.test(v)) fail("invalid_type"); return v }
function nullableSlug(o: Record<string, unknown>, k: string): string | null { return own(o,k) === null ? null : slug(o,k) }
function baseURL(o: Record<string, unknown>): string {
  const v = text(o,"base_url",2048)
  // Validate the canonical wire spelling, not WHATWG's permissive URL repair.
  const m = /^(https?):\/\/(\[[0-9a-f:]+\]|[a-z0-9.-]+)(?::([1-9][0-9]{0,4}))?((?:\/[A-Za-z0-9._~-]+)*)$/.exec(v)
  if (!m || (m[3] && (Number(m[3])>65535 || m[1]==="https" && m[3]==="443")) || m[4].split("/").some(p=>p==="." || p==="..")) fail("invalid_type")
  const host=m[2]
  if (m[1]==="http" && host!=="127.0.0.1" && host!=="localhost") fail("invalid_type")
  if (host.startsWith("[") || /^[0-9.]+$/.test(host)) {
    try { if (new URL(v).hostname!==host || host.startsWith("[::ffff:")) fail("invalid_type") } catch { fail("invalid_type") }
  } else if (host.length>253 || host.split(".").some(label=>!/^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/.test(label))) fail("invalid_type")
  return v
}
function intValue(v: unknown): number { if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 0) fail("invalid_number"); return v }
function int(o: Record<string, unknown>, k: string): number { return intValue(own(o,k)) }
function nullableInt(o: Record<string, unknown>, k: string): number | null { return own(o,k) === null ? null : int(o,k) }
function optionalNullableInt(o: Record<string, unknown>, k: string): number | null { return Object.hasOwn(o,k) ? nullableInt(o,k) : null }
function nullableText(o: Record<string, unknown>, k: string): string | null { return own(o,k) === null ? null : text(o,k) }
function bool(o: Record<string, unknown>, k: string): boolean { const v = own(o,k); if (typeof v !== "boolean") fail("invalid_type"); return v }
function enumeration<T extends string>(o: Record<string, unknown>, k: string, values: readonly T[]): T { const v = text(o,k); if (!values.includes(v as T)) fail("invalid_enum"); return v as T }
function rows<T>(o: Record<string, unknown>, k: string, decode: (r: Record<string, unknown>) => T, cap = Infinity): T[] {
  const v = own(o,k); if (!Array.isArray(v)) fail("invalid_type"); if (v.length > cap) fail("invalid_number"); return v.map(r => decode(record(r)))
}
function stamp(o: Record<string, unknown>, k: string): string {
  const v = text(o,k,35)
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d+)?Z$/.exec(v)
  if (!m) fail("invalid_timestamp")
  const y=Number(m[1]), month=Number(m[2]), day=Number(m[3])
  const leap=y%4===0 && (y%100!==0 || y%400===0)
  const days=month===2 ? (leap?29:28) : [4,6,9,11].includes(month)?30:31
  if (month<1 || month>12 || day<1 || day>days || Number(m[4])>23 || Number(m[5])>59 || Number(m[6])>59) fail("invalid_timestamp")
  return v
}
function nullableStamp(o: Record<string, unknown>, k: string): string | null { return own(o,k) === null ? null : stamp(o,k) }
function generation(o: Record<string, unknown>, k: string, zero = false): string {
  const v=text(o,k,19)
  if (!(zero?/^(0|[1-9][0-9]*)$/:/^[1-9][0-9]*$/).test(v) || BigInt(v)>9223372036854775807n) fail("invalid_sequence")
  return v
}
function build(o: Record<string, unknown>): CoreBuild { return {version:text(o,"version"),commit:text(o,"commit")} }
function development(b: CoreBuild): boolean { return ["dev","none","unknown"].includes(b.version) || ["dev","none","unknown"].includes(b.commit) }
export function checkCoreBuild(actual: CoreBuild, expected: CoreBuild): "match" | "unverified" {
  build(record(actual)); build(record(expected))
  if (!expected.version || !expected.commit) fail("invalid_type")
  if (!actual.version || !actual.commit) { if (!development(expected)) throw new CompatibilityError("release_incompatible"); fail("invalid_type") }
  if (development(expected)) return "unverified"
  if (development(actual) || actual.version!==expected.version || actual.commit!==expected.commit) throw new CompatibilityError("release_incompatible")
  return "match"
}
export interface CoreIdentity { pid: number; started_at: number }
export interface SupportedControlContract { snapshot: "snapshot-v3-configured-v1"; configuration: "configuration-v3-v1" }
export type CoreCompatibilityPolicy = { kind: "same_build"; expected: CoreBuild } | { kind: "verified_contract"; identity: CoreIdentity; build: CoreBuild; control_contract: SupportedControlContract };
export function checkCoreCompatibility(actual: CoreBuild, identity: CoreIdentity, policy: CoreCompatibilityPolicy): "match" | "compatible" | "unverified" {
  if (policy.kind === "same_build") return checkCoreBuild(actual, policy.expected);
  if (typeof actual.version !== "string" || !actual.version || typeof actual.commit !== "string" || policy.kind !== "verified_contract" || policy.control_contract?.snapshot !== "snapshot-v3-configured-v1" || policy.control_contract?.configuration !== "configuration-v3-v1" || !Number.isSafeInteger(identity.pid) || identity.pid < 1 || !Number.isSafeInteger(identity.started_at) || identity.started_at < 1) return "unverified";
  return actual.version === policy.build.version && actual.commit === policy.build.commit && identity.pid === policy.identity.pid && identity.started_at === policy.identity.started_at ? "compatible" : "unverified";
}
export function decodeFinishingSessions(raw: unknown): Record<string, number> {
  const o=record(raw)
  const result: Record<string, number> = Object.create(null)
  for (const [id] of Object.entries(o)) { if (!SLUG.test(id)) fail("invalid_type"); result[id]=int(o,id) }
  return result
}
// The legacy containers keep additive unknown fields, but a case alias or an
// explicit null of the new semantic member cannot be treated as absent. The
// nested allocation shape itself is closed by its decoder.
function allocationMember<T>(o: Record<string, unknown>, decode: (v: unknown) => T): T | undefined {
  if (Object.keys(o).some(k => k !== "allocation" && k.toLowerCase() === "allocation")) fail("invalid_type")
  if (!Object.hasOwn(o,"allocation")) return undefined
  if (o.allocation === null) fail("invalid_type")
  try { return decode(o.allocation) } catch { fail("invalid_type") }
}
// The optional C5 waiting collection keeps the producer's order and truncation.
// Ordering is validated, never repaired: rows must arrive by received_at
// descending and, at one instant, by request_id ascending. Nanoseconds and the
// original offset spelling survive because the receipt is echoed, not parsed
// into a Date. A pre-owner wait has no confirmed path or attempt yet, so those
// members are constrained here while the reused observation decoder keeps the
// state/scope/reason/decimal/waits bounds.
const GO_ZERO_SECONDS = (() => {
  const zero = new Date(0)
  zero.setUTCFullYear(1, 0, 1)
  zero.setUTCHours(0, 0, 0, 0)
  return zero.getTime() / 1000
})()
const MAX_ALLOCATION_WAITING = 50
interface ReceivedKey { spelling: string; seconds: number; nanos: string }
function receivedKey(v: unknown): ReceivedKey {
  let spelling: string
  try { spelling = instant(v) } catch { fail("invalid_timestamp") }
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:\d{2})$/.exec(spelling)
  if (!m) fail("invalid_timestamp")
  const wall = new Date(0)
  wall.setUTCFullYear(Number(m[1]), Number(m[2]) - 1, Number(m[3]))
  wall.setUTCHours(Number(m[4]), Number(m[5]), Number(m[6]), 0)
  const offset = m[8] === "Z" ? 0 : (m[8]!.startsWith("+") ? 1 : -1) * (Number(m[8]!.slice(1, 3)) * 60 + Number(m[8]!.slice(4, 6)))
  const seconds = wall.getTime() / 1000 - offset * 60
  const nanos = (m[7] ?? "").padEnd(9, "0")
  // Go's zero time is not a valid receipt, whatever offset or zero fraction
  // spelling carries it; any nonzero fraction proves a real instant.
  if (seconds === GO_ZERO_SECONDS && nanos === "000000000") fail("invalid_timestamp")
  return { spelling, seconds, nanos }
}
function waitingItem(v: Record<string, unknown>): { item: WaitingAllocation; key: ReceivedKey } {
  const o = exact(v, ["request_id", "session_hash", "endpoint", "model", "received_at", "allocation"])
  const requestID = text(o, "request_id"); if (!/^[0-9a-f]{32}$/.test(requestID)) fail("invalid_type")
  const hash = text(o, "session_hash"); if (!HASH.test(hash)) fail("invalid_type")
  const key = receivedKey(o.received_at)
  let allocation: AllocationObservation
  try { allocation = decodeAllocationObservation(o.allocation) } catch { fail("invalid_type") }
  if (allocation.scope !== "allocation" || allocation.state !== "waiting_capacity" || allocation.path !== null || allocation.attempts.length) fail("invalid_type")
  return {
    item: {
      request_id: requestID, session_hash: hash, endpoint: slug(o, "endpoint"), model: slug(o, "model"),
      received_at: key.spelling, allocation,
    },
    key,
  }
}
export function decodeAllocationWaiting(v: unknown): AllocationWaiting {
  const o = exact(record(v), ["items", "truncated"])
  const decoded = rows(o, "items", waitingItem, MAX_ALLOCATION_WAITING)
  for (let i = 1; i < decoded.length; i++) {
    const prev = decoded[i - 1]!, next = decoded[i]!
    // received_at descending; a tie breaks by request_id ascending. Accepted
    // ties are never re-sorted, and Core owns producer-side dedupe against
    // durable request rows rather than this read-only decoder.
    if (next.key.seconds > prev.key.seconds) fail("invalid_type")
    if (next.key.seconds !== prev.key.seconds) continue
    if (next.key.nanos > prev.key.nanos) fail("invalid_type")
    if (next.key.nanos === prev.key.nanos && next.item.request_id < prev.item.request_id) fail("invalid_type")
  }
  return { items: decoded.map(entry => entry.item), truncated: bool(o, "truncated") }
}
function selection(o: Record<string, unknown>): SelectionSummary {
  const reset=nullableText(o,"reset_from"); if (reset!==null && !SLUG.test(reset)) fail("invalid_type")
  const current=nullableSlug(o,"current")
  let routing: SelectionSummary["routing"]
  if (Object.hasOwn(o,"routing")) { try { routing = decodeSelectionRouting(o.routing) } catch { fail("invalid_type") } }
  const allocation=allocationMember(o,decodeAllocationPreview)
  if (routing!==undefined && allocation!==undefined) fail("invalid_type")
  return {endpoint:slug(o,"endpoint"),current,generation:current===null?text(o,"generation"):generation(o,"generation"),selected_at:current===null?text(o,"selected_at"):stamp(o,"selected_at"),default:nullableSlug(o,"default"),reset_from:reset,finishing_sessions:decodeFinishingSessions(own(o,"finishing_sessions")),...routing===undefined?{}:{routing},...allocation===undefined?{}:{allocation}}
}
function routingSession(s: Record<string, unknown>): Snapshot["sessions"][number] {
  const hash = text(s,"session_hash"); if (!HASH.test(hash)) fail("invalid_type")
  const allocation=allocationMember(s,decodeAllocationObservation)
  return {model:slug(s,"model"),session_hash:hash,endpoint:slug(s,"endpoint"),provider:slug(s,"provider"),created_at:stamp(s,"created_at"),last_activity_at:stamp(s,"last_activity_at"),inflight_requests:int(s,"inflight_requests"),...allocation===undefined?{}:{allocation}}
}
export function decodeRoutingRequest(raw: unknown): RoutingRequest { return request(record(raw)); }
// client_session is additive and optional. Absence means no reliable source; it
// never becomes an empty id or the affinity session_hash. When present both
// fields are required and unknown subfields are rejected.
const CLIENT_SESSION_ID = /^[\x21-\x7e]{1,256}$/
function clientSession(raw: unknown): ClientSession {
  const o = exact(record(raw), ["client", "id"])
  const client = enumeration(o, "client", ["opencode"] as const)
  const id = text(o, "id")
  if (!CLIENT_SESSION_ID.test(id) || id.includes(",")) fail("invalid_type")
  return { client, id }
}
function request(o: Record<string, unknown>): RoutingRequest {
  const u=record(own(o,"usage"))
  const state=nullableText(u,"state"); if (state!==null && !["complete","partial","missing","invalid"].includes(state)) fail("invalid_enum")
  const error=nullableText(o,"error_code"); if (error!==null && !/^[a-z0-9_]{1,64}$/.test(error)) fail("invalid_type")
  const id=text(o,"request_id"); if (!/^[0-9a-f]{32}$/.test(id)) fail("invalid_type")
  const hash=text(o,"session_hash"); if (!HASH.test(hash)) fail("invalid_type")
  // attempt_count is durable recorded sends (0..MAX_RECORDED_ATTEMPTS), not the
  // numeric 1-4 policy send budget.
  const extra:Partial<RoutingRequest>={};for(const k of ['active_provider','effective_provider'] as const){if(Object.hasOwn(o,k))extra[k]=o[k]===null?null:slug(o,k)}
 if(Object.hasOwn(o,'effective_upstream'))extra.effective_upstream=o.effective_upstream===null?null:name(o,'effective_upstream');if(Object.hasOwn(o,'attempt_count')){extra.attempt_count=int(o,'attempt_count');if(extra.attempt_count>MAX_RECORDED_ATTEMPTS)fail('invalid_type')};if(Object.hasOwn(o,'failover_state'))extra.failover_state=enumeration(o,'failover_state',['attempting','not_needed','used','failed','all_cooling']);if(Object.hasOwn(o,'client_session'))extra.client_session=clientSession(o.client_session);for(const k of ['patience_wait_ms','images_described','images_described_cached','describer_prompt_tokens','describer_output_tokens','describer_ms','ctx_system_tokens','ctx_tools_tokens','ctx_read_tokens','ctx_tool_result_tokens','ctx_conversation_tokens','ctx_image_tokens'] as const){if(Object.hasOwn(o,k))extra[k]=optionalNullableInt(o,k)}for(const k of ['describer_provider_id','describer_model_id'] as const){if(Object.hasOwn(o,k))extra[k]=nullableText(o,k)}if(Object.hasOwn(o,'image_fallback'))extra.image_fallback=nullableText(o,'image_fallback') as 'note'|'describe'|null;
 const allocation=allocationMember(o,decodeAllocationObservation)
 return {...extra,model:slug(o,"model"),request_id:id,session_hash:hash,endpoint:slug(o,"endpoint"),provider:slug(o,"provider"),upstream_model:name(o,"upstream_model"),turn:enumeration(o,"turn",["new_turn","continuation"]),decision:text(o,"decision"),selection_generation:generation(o,"selection_generation"),started_at:stamp(o,"started_at"),dispatch_at:nullableStamp(o,"dispatch_at"),finished_at:nullableStamp(o,"finished_at"),first_byte_at:nullableStamp(o,"first_byte_at"),first_text_at_ms:optionalNullableInt(o,"first_text_at_ms"),answer_generation_ms:optionalNullableInt(o,"answer_generation_ms"),duration_ms:nullableInt(o,"duration_ms"),ttft_ms:nullableInt(o,"ttft_ms"),upstream_status:nullableInt(o,"upstream_status"),status:enumeration(o,"status",["inflight","completed","failed","cancelled","interrupted"]),commit_state:enumeration(o,"commit_state",["no","yes","unknown"]),error_code:error,usage:{prompt_tokens:nullableInt(u,"prompt_tokens"),cached_tokens:nullableInt(u,"cached_tokens"),output_tokens:nullableInt(u,"output_tokens"),reasoning_tokens:optionalNullableInt(u,"reasoning_tokens"),state},...allocation===undefined?{}:{allocation}}
}
function answerStats(o: Record<string, unknown>): Partial<Snapshot["route_stats"][number]> {
  const keys = ["answer_speed_requests", "answer_speed_output_tokens", "answer_generation_ms"] as const
  if (keys.every(k => !Object.hasOwn(o,k))) return {}
  return {answer_speed_requests:int(o,keys[0]),answer_speed_output_tokens:int(o,keys[1]),answer_generation_ms:int(o,keys[2])}
}
function stats(o: Record<string, unknown>): ProviderStats {
  const rate=own(o,"cache_hit_rate")
  if (rate!==null && (typeof rate!=="number" || !Number.isFinite(rate) || rate<0 || rate>1)) fail("invalid_number")
  return {provider:slug(o,"provider"),requests:int(o,"requests"),errors:int(o,"errors"),complete_usage_requests:int(o,"complete_usage_requests"),unknown_usage_requests:int(o,"unknown_usage_requests"),prompt_tokens:nullableInt(o,"prompt_tokens"),cached_tokens:nullableInt(o,"cached_tokens"),output_tokens:nullableInt(o,"output_tokens"),cache_hit_rate:rate}
}
function listener(value: string): boolean { const m=/^127\.0\.0\.1:([1-9][0-9]{3,4})$/.exec(value); return m!==null && m[0]===value && Number(m[1])>=1024 && Number(m[1])<=65535 }

function exact(o: Record<string, unknown>, required: string[], optional: string[] = []): Record<string, unknown> {
  if (required.some(k => !Object.hasOwn(o, k)) || Object.keys(o).some(k => !required.includes(k) && !optional.includes(k))) fail("invalid_type")
  return o
}
function optionalValue<T>(o: Record<string, unknown>, k: string, decode: (v: unknown) => T): T | undefined {
  if (!Object.hasOwn(o, k)) return undefined
  if (o[k] === null) fail("invalid_type")
  return decode(o[k])
}
function slugValue(v: unknown): string { if (typeof v !== "string" || !SLUG.test(v)) fail("invalid_type"); return v }
function safeInteger(v: unknown, min: number, max: number): number {
  if (typeof v !== "number" || !Number.isSafeInteger(v) || v < min || v > max) fail("invalid_number")
  return v
}
function instant(v: unknown, max = 35): string {
  if (typeof v !== "string" || v.length > max || !v.isWellFormed() || CONTROL.test(v)) fail("invalid_timestamp")
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.\d{1,9})?(Z|[+-]\d{2}:\d{2})$/.exec(v)
  if (!m) fail("invalid_timestamp")
  const y=Number(m[1]), month=Number(m[2]), day=Number(m[3])
  const leap=y%4===0 && (y%100!==0 || y%400===0)
  const days=month===2 ? (leap?29:28) : [4,6,9,11].includes(month)?30:31
  const offsetHour = m[7] === "Z" ? 0 : Number(m[7].slice(1,3))
  const offsetMinute = m[7] === "Z" ? 0 : Number(m[7].slice(4,6))
  if (month<1 || month>12 || day<1 || day>days || Number(m[4])>23 || Number(m[5])>59 || Number(m[6])>59 || offsetHour>23 || offsetMinute>59) fail("invalid_timestamp")
  return v
}
export function decodePreviewAt(value: unknown): string { return instant(value) }
function capacityRate(value: unknown): CapacityRate {
  const r = exact(record(value), ["unit", "per", "limit", "used"], ["estimated_used"])
  const unit = enumeration(r, "unit", ["requests", "tokens"] as const)
  const per = enumeration(r, "per", ["second", "minute"] as const)
  const limit = safeInteger(r.limit, 1, 1_000_000_000)
  const used = own(r, "used") === null ? null : int(r, "used")
  const estimated = optionalValue(r, "estimated_used", intValue)
  if (estimated !== undefined && (used !== null || unit !== "tokens")) fail("invalid_type")
  return { unit, per, limit, used, ...(estimated === undefined ? {} : { estimated_used: estimated }) }
}
function capacityConcurrency(value: unknown): CapacityConcurrency {
  const r = exact(record(value), ["limit", "in_flight", "strong_holds", "weak_holds"])
  return { limit: safeInteger(r.limit, 1, 1024), in_flight: int(r, "in_flight"), strong_holds: int(r, "strong_holds"), weak_holds: int(r, "weak_holds") }
}
function capacityScope(value: unknown, providers: Map<string, Set<string>>): CapacityScope {
  const r = exact(record(value), ["provider", "model", "concurrency", "rates", "waiting", "retry_at"])
  const provider = slug(r, "provider"), model = own(r, "model") === null ? null : slug(r, "model")
  if (!providers.has(provider) || model !== null && !providers.get(provider)!.has(model)) fail("invalid_type")
  return {
    provider, model,
    concurrency: own(r, "concurrency") === null ? null : capacityConcurrency(r.concurrency),
    rates: rows(r, "rates", capacityRate, 4),
    waiting: int(r, "waiting"),
    retry_at: own(r, "retry_at") === null ? null : stamp(r, "retry_at"),
  }
}
function capacityHold(value: unknown): CapacityHold {
  const r = exact(record(value), ["session_hash", "endpoint", "provider", "model", "strength", "expires_at"])
  const session_hash = text(r, "session_hash", 64)
  if (!HASH.test(session_hash)) fail("invalid_type")
  return { session_hash, endpoint: slug(r, "endpoint"), provider: slug(r, "provider"), model: slug(r, "model"), strength: enumeration(r, "strength", ["strong", "weak"] as const), expires_at: stamp(r, "expires_at") }
}
function capacity(value: unknown, providers: Snapshot["providers"]): Capacity {
  const r = exact(record(value), ["scopes", "holds", "holds_total"])
  const allowed = new Map(providers.map(provider => [provider.id, new Set(provider.models.map(model => model.id))]))
  const limit = providers.reduce((total, provider) => total + 1 + provider.models.length, 0)
  const scopes = rows(r, "scopes", scope => capacityScope(scope, allowed), limit)
  if (new Set(scopes.map(scope => `${scope.provider}\0${scope.model ?? ""}`)).size !== scopes.length) fail("invalid_type")
  const holds = rows(r, "holds", capacityHold, 256)
  if (holds.some(hold => !allowed.get(hold.provider)?.size) || new Set(holds.map(hold => `${hold.session_hash}\0${hold.endpoint}`)).size !== holds.length) fail("invalid_type")
  const total = int(r, "holds_total")
  // holds_total may exceed the listed rows only when the list is the full
  // 256-row cap; otherwise the producer truncated without the required cap.
  if (total < holds.length || total > holds.length && holds.length !== 256) fail("invalid_number")
  return { scopes, holds, holds_total: total }
}
function validDate(value: string): boolean {
  const m=/^(\d{4})-(\d{2})-(\d{2})$/.exec(value)
  if (!m) return false
  const y=Number(m[1]), month=Number(m[2]), day=Number(m[3])
  const leap=y%4===0 && (y%100!==0 || y%400===0)
  const days=month===2 ? (leap?29:28) : [4,6,9,11].includes(month)?30:31
  return month>=1 && month<=12 && day>=1 && day<=days
}
interface ConditionState { nodes: number; dates: number }
function condition(raw: unknown, state: ConditionState, depth = 1): Condition {
  if (depth > 8) fail("invalid_type")
  const o = record(raw)
  const keys = ["all","any","weekday","time","date"].filter(k => Object.hasOwn(o,k))
  if (keys.length !== 1 || Object.keys(o).some(k => !["all","any","weekday","time","date"].includes(k))) fail("invalid_type")
  state.nodes += 1
  if (state.nodes > 128) fail("invalid_number")
  const kind = keys[0]
  const value = o[kind]
  if (kind === "all" || kind === "any") {
    if (!Array.isArray(value) || value.length === 0 || value.length > 128) fail("invalid_type")
    const children = value.map(child => condition(child, state, depth + 1))
    return kind === "all" ? { all: children } : { any: children }
  }
  if (kind === "weekday") {
    if (!Array.isArray(value) || value.length === 0 || value.length > 7) fail("invalid_type")
    const days = value.map(day => safeInteger(day, 1, 7))
    if (new Set(days).size !== days.length) fail("invalid_type")
    return { weekday: days }
  }
  if (kind === "time") {
    const time = exact(record(value), ["start","end"])
    const start = text(time,"start",5), end = text(time,"end",5)
    if (!/^(?:[01]\d|2[0-3]):[0-5]\d$/.test(start) || !/^(?:(?:[01]\d|2[0-3]):[0-5]\d|24:00)$/.test(end) || start === end) fail("invalid_type")
    return { time: { start, end } }
  }
  const date = exact(record(value), ["op","values"])
  const op = enumeration(date,"op",["in","not_in"] as const)
  if (!Array.isArray(date.values)) fail("invalid_type")
  if (date.values.length > 512) fail("invalid_number")
  const values = date.values.map(v => { if (typeof v !== "string" || !validDate(v)) fail("invalid_type"); return v })
  if (new Set(values).size !== values.length) fail("invalid_type")
  state.dates += values.length
  if (state.dates > 512) fail("invalid_number")
  return { date: { op, values } }
}
// decodeCondition is the strict boundary for schedule conditions.
// Local condition templates reuse it before persisting any authored tree.
export function decodeCondition(raw: unknown): Condition {
  return condition(raw, { nodes: 0, dates: 0 })
}
function nullableBool(o: Record<string, unknown>, k: string): boolean | null { return own(o,k) === null ? null : bool(o,k) }
// The Core projects only its finite modality vocabulary; the decoder accepts
// exactly that closed set so a producer bug or a tampered payload cannot put
// arbitrary provider text into the WebView. A Core that predates the capability
// projection omits the whole object instead.
const CAPABILITY_MODALITIES = ["text", "image", "audio", "video", "pdf"] as const;
function nullableModalities(o: Record<string, unknown>, k: string): string[] | null {
  const v = own(o,k)
  if (v === null) return null
  if (!Array.isArray(v) || v.length > 16) fail("invalid_type")
  return v.map(item => { if (typeof item !== "string" || !(CAPABILITY_MODALITIES as readonly string[]).includes(item)) fail("invalid_type"); return item })
}
function modelCapabilities(raw: unknown): ModelCapabilities {
  const c = record(raw)
  return {
    tools: bool(c,"tools"), images: bool(c,"images"), reasoning: bool(c,"reasoning"),
    image_upstream: nullableBool(c,"image_upstream"),
    input_modalities: nullableModalities(c,"input_modalities"),
    output_modalities: nullableModalities(c,"output_modalities"),
    ...(Object.hasOwn(c,"refreshed_at") ? { refreshed_at: stamp(c,"refreshed_at") } : {}),
    ...(Object.hasOwn(c,"failed_at") ? { failed_at: stamp(c,"failed_at") } : {}),
    ...(Object.hasOwn(c,"refresh_error") ? { refresh_error: text(c,"refresh_error",256) } : {}),
  }
}
export function decodeSnapshot(raw: unknown, expectedBuild: CoreBuild = CORE_BUILD, policy?: CoreCompatibilityPolicy): Snapshot {
  const o=record(raw)
  if (!Object.hasOwn(o,"api_version")) throw new CompatibilityError("legacy_core_incompatible")
  const major=int(o,"api_version"); if (major!==SUPPORTED_API_MAJOR) throw new ApiVersionError()
  if (["core_build","providers","endpoints","selections"].some(k=>!Object.hasOwn(o,k))) throw new CompatibilityError("legacy_core_incompatible")
  const b=record(own(o,"core_build")); if (!Object.hasOwn(b,"version") || !Object.hasOwn(b,"commit")) throw new CompatibilityError("release_incompatible")
  const core=build(b); if (!policy || policy.kind === "same_build") checkCoreBuild(core,policy?.kind === "same_build" ? policy.expected : expectedBuild)
  const setting=record(own(o,"settings")), status=record(own(o,"status")), counts=record(own(o,"counts")), truncated=record(own(o,"truncated"))
  const data=text(setting,"data_addr"), control=text(setting,"control_addr"); if (!listener(data) || !listener(control) || data===control) fail("invalid_type")
  const epoch=text(o,"server_epoch"); if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(epoch)) fail("invalid_epoch")
  const revision=text(o,"config_revision"); if (!HASH.test(revision)) fail("invalid_type")
  const usage=own(o,"usage_today_utc")
  const snapshot: Snapshot = {
    api_version:major,core_build:core,server_epoch:epoch,sequence:generation(o,"sequence",true),generated_at:stamp(o,"generated_at"),config_revision:revision,data_state:enumeration(o,"data_state",["ready","unavailable"]),
    settings:{config_path:text(setting,"config_path",4096),data_addr:data,control_addr:control},status:{ready:bool(status,"ready"),telemetry_degraded:bool(status,"telemetry_degraded"),inflight_requests:int(status,"inflight_requests")},
    providers:rows(o,"providers",p=>({id:slug(p,"id"),name:name(p,"name"),api:enumeration(p,"api",PROVIDER_APIS),credential_source:enumeration(p,"credential_source",["env","file","opencode","managed_local"]),credential_state:Object.hasOwn(p,"credential_state")?enumeration(p,"credential_state",["not_checked","locally_available","unavailable"] as const):"not_checked" as const,...(Object.hasOwn(p,"quota_frozen_until")?{quota_frozen_until:stamp(p,"quota_frozen_until")}:{}),preset:nullableSlug(p,"preset"),base_url:baseURL(p),cache_ttl_seconds:int(p,"cache_ttl_seconds"),models:rows(p,"models",m=>({id:slug(m,"id"),upstream:name(m,"upstream"),context_limit:int(m,"context_limit"),output_limit:int(m,"output_limit"),...(Object.hasOwn(m,"capabilities")?{capabilities:modelCapabilities(m.capabilities)}:{})}))})),
    endpoints:rows(o,"endpoints",e=>{const models=own(e,"models"); if (!Array.isArray(models)) fail("invalid_type"); return {id:slug(e,"id"),default:text(e,"default"),models:models.map(id=>slug({id},"id")),model:slug(e,"model"),context_limit:int(e,"context_limit"),output_limit:int(e,"output_limit"),upstreams:rows(e,"upstreams",u=>({provider:slug(u,"provider"),model:slug(u,"model")}))}}),
    selections:rows(o,"selections",selection),sessions:rows(o,"sessions",routingSession,100),recent_requests:rows(o,"recent_requests",request,50),
    route_stats_window_seconds:int(o,"route_stats_window_seconds"),route_stats:rows(o,"route_stats",r=>({...answerStats(r),endpoint:slug(r,"endpoint"),provider:slug(r,"provider"),model:slug(r,"model"),requests:int(r,"requests"),usage_complete_requests:int(r,"usage_complete_requests"),prompt_tokens:int(r,"prompt_tokens"),cached_tokens:int(r,"cached_tokens"),speed_requests:int(r,"speed_requests"),speed_output_tokens:int(r,"speed_output_tokens"),generation_ms:int(r,"generation_ms")}),200),
    counts:{sessions_total:nullableInt(counts,"sessions_total"),requests_retained_total:nullableInt(counts,"requests_retained_total")},usage_today_utc:usage===null?null:(()=>{const u=record(usage); const day=text(u,"day"); stamp({date:day+"T00:00:00Z"},"date"); return {day,coverage:enumeration(u,"coverage",["retained_records"]),providers:rows(u,"providers",stats)}})(),truncated:{route_stats:bool(truncated,"route_stats"),sessions:bool(truncated,"sessions"),requests:bool(truncated,"requests")},
  }
  if (Object.hasOwn(o,"capacity")) snapshot.capacity = capacity(o.capacity, snapshot.providers)
  // An alias or explicit null of the new semantic member cannot be treated as
  // absent; only a truly missing field means an older producer or an
  // unavailable collection.
  if (Object.keys(o).some(k => k !== "allocation_waiting" && k.toLowerCase() === "allocation_waiting")) fail("invalid_type")
  if (Object.hasOwn(o,"allocation_waiting")) {
    if (o.allocation_waiting === null) fail("invalid_type")
    try { snapshot.allocation_waiting = decodeAllocationWaiting(o.allocation_waiting) } catch { fail("invalid_type") }
  }
  if (Object.hasOwn(o,"core")) { const c=record(o.core); const pid=int(c,"pid"), started=int(c,"started_at"); if(pid<1||started<1)fail("invalid_number"); snapshot.core={pid,started_at:started,version:name(c,"version"),commit:name(c,"commit"),test:bool(c,"test"),state:enumeration(c,"state",["running","draining"])} }
  validate(snapshot)
  if (policy?.kind === "verified_contract" && (!snapshot.core || snapshot.core.version !== core.version || snapshot.core.commit !== core.commit || checkCoreCompatibility(core,snapshot.core,policy) !== "compatible")) throw new CompatibilityError("release_incompatible")
  return snapshot
}
function validate(s: Snapshot): void {
  if (s.route_stats_window_seconds!==900 || new Set(s.route_stats.map(r=>`${r.endpoint}\0${r.provider}\0${r.model}`)).size!==s.route_stats.length) fail("invalid_type")
  if (s.selections.length!==s.endpoints.length) fail("invalid_type")
  const providers=new Map(s.providers.map(p=>[p.id,p])); if (providers.size!==s.providers.length) fail("invalid_type")
  for (const p of s.providers) { if (new Set(p.models.map(m=>m.id)).size!==p.models.length) fail("invalid_type"); if (p.cache_ttl_seconds>86400) fail("invalid_number"); for (const m of p.models) if (m.context_limit<1 || m.output_limit<1 || m.output_limit>m.context_limit) fail("invalid_number") }
  const endpoints=new Map(s.endpoints.map(e=>[e.id,e]))
  if (endpoints.size!==s.endpoints.length) fail("invalid_type")
  for (const e of s.endpoints) {
    if (!/^[a-z][a-z0-9_-]{0,31}$/.test(e.id) || !e.models.length || new Set(e.models).size!==e.models.length || !e.models.includes(e.model)) fail("invalid_type")
    const models=e.upstreams.map(u=>providers.get(u.provider)?.models.find(m=>m.id===u.model))
    if (models.some(m=>!m) || e.upstreams.some(u=>u.model!==e.model) || new Set(e.upstreams.map(u=>u.provider)).size!==e.upstreams.length || e.default!==(e.upstreams[0]?.provider ?? "")) fail("invalid_type")
    // Fixed limits cover all switchable models, not only the effective upstreams.
    if (e.context_limit<1 || e.output_limit<1 || e.output_limit>e.context_limit) fail("invalid_number")
  }
  const selections=new Set<string>()
  for (const v of s.selections) {
    const e=endpoints.get(v.endpoint)
    if (!e || selections.has(v.endpoint) || v.default!==(e.upstreams[0]?.provider ?? null)) fail("invalid_type")
    if (v.current===null) {
      if (v.generation!=="" || v.selected_at!=="" || Object.keys(v.finishing_sessions).length) fail("invalid_type")
    } else if (!e.upstreams.some(u=>u.provider===v.current) || Object.hasOwn(v.finishing_sessions,v.current)) fail("invalid_type")
    selections.add(v.endpoint)
  }
  if (s.usage_today_utc && new Set(s.usage_today_utc.providers.map(p=>p.provider)).size!==s.usage_today_utc.providers.length) fail("invalid_type")
  if (s.data_state==="unavailable" && (s.route_stats.length || s.truncated.route_stats || s.sessions.length || s.recent_requests.length || s.counts.sessions_total!==null || s.counts.requests_retained_total!==null || s.usage_today_utc!==null || s.truncated.sessions || s.truncated.requests)) fail("invalid_type")
}

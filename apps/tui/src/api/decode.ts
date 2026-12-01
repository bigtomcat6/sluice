// Exact known-field boundary for the final API2 DTO. Unknown additive values
// are never retained, formatted, or interpreted. No legacy/fee wire branch.
import type { CoreBuild, Snapshot, ProviderStats, SelectionSummary, RoutingRequest } from "./schema"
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
export const SUPPORTED_API_MAJOR = 2
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/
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
function int(o: Record<string, unknown>, k: string): number { const v = own(o,k); if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 0) fail("invalid_number"); return v }
function nullableInt(o: Record<string, unknown>, k: string): number | null { return own(o,k) === null ? null : int(o,k) }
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
export function decodeFinishingSessions(raw: unknown): Record<string, number> {
  const o=record(raw)
  const result: Record<string, number> = Object.create(null)
  for (const [id] of Object.entries(o)) { if (!SLUG.test(id)) fail("invalid_type"); result[id]=int(o,id) }
  return result
}
function selection(o: Record<string, unknown>): SelectionSummary {
  const reset=nullableText(o,"reset_from"); if (reset!==null && !SLUG.test(reset)) fail("invalid_type")
  return {endpoint:slug(o,"endpoint"),current:slug(o,"current"),generation:generation(o,"generation"),selected_at:stamp(o,"selected_at"),default:slug(o,"default"),reset_from:reset,finishing_sessions:decodeFinishingSessions(own(o,"finishing_sessions"))}
}
function request(o: Record<string, unknown>): RoutingRequest {
  const u=record(own(o,"usage"))
  const state=nullableText(u,"state"); if (state!==null && !["complete","partial","missing","invalid"].includes(state)) fail("invalid_enum")
  const error=nullableText(o,"error_code"); if (error!==null && !/^[a-z0-9_]{1,64}$/.test(error)) fail("invalid_type")
  const id=text(o,"request_id"); if (!/^[0-9a-f]{32}$/.test(id)) fail("invalid_type")
  const hash=text(o,"session_hash"); if (!HASH.test(hash)) fail("invalid_type")
  return {request_id:id,session_hash:hash,endpoint:slug(o,"endpoint"),provider:slug(o,"provider"),upstream_model:name(o,"upstream_model"),turn:enumeration(o,"turn",["new_turn","continuation"]),decision:enumeration(o,"decision",["new_session","same_provider","follow_selection","turn_continuation","forced_switch"]),selection_generation:generation(o,"selection_generation"),started_at:stamp(o,"started_at"),dispatch_at:nullableStamp(o,"dispatch_at"),finished_at:nullableStamp(o,"finished_at"),first_byte_at:nullableStamp(o,"first_byte_at"),duration_ms:nullableInt(o,"duration_ms"),ttft_ms:nullableInt(o,"ttft_ms"),upstream_status:nullableInt(o,"upstream_status"),status:enumeration(o,"status",["inflight","completed","failed","cancelled","interrupted"]),commit_state:enumeration(o,"commit_state",["no","yes","unknown"]),error_code:error,usage:{prompt_tokens:nullableInt(u,"prompt_tokens"),cached_tokens:nullableInt(u,"cached_tokens"),output_tokens:nullableInt(u,"output_tokens"),state}}
}
function stats(o: Record<string, unknown>): ProviderStats {
  const rate=own(o,"cache_hit_rate")
  if (rate!==null && (typeof rate!=="number" || !Number.isFinite(rate) || rate<0 || rate>1)) fail("invalid_number")
  return {provider:slug(o,"provider"),requests:int(o,"requests"),errors:int(o,"errors"),complete_usage_requests:int(o,"complete_usage_requests"),unknown_usage_requests:int(o,"unknown_usage_requests"),prompt_tokens:nullableInt(o,"prompt_tokens"),cached_tokens:nullableInt(o,"cached_tokens"),output_tokens:nullableInt(o,"output_tokens"),cache_hit_rate:rate}
}
function listener(value: string): boolean { const m=/^127\.0\.0\.1:([1-9][0-9]{3,4})$/.exec(value); return m!==null && m[0]===value && Number(m[1])>=1024 && Number(m[1])<=65535 }
export function decodeSnapshot(raw: unknown, expectedBuild: CoreBuild = CORE_BUILD): Snapshot {
  const o=record(raw)
  if (!Object.hasOwn(o,"api_version")) throw new CompatibilityError("legacy_core_incompatible")
  const major=int(o,"api_version"); if (major!==2) throw new ApiVersionError()
  if (["core_build","providers","endpoints","selections"].some(k=>!Object.hasOwn(o,k))) throw new CompatibilityError("legacy_core_incompatible")
  const b=record(own(o,"core_build")); if (!Object.hasOwn(b,"version") || !Object.hasOwn(b,"commit")) throw new CompatibilityError("release_incompatible")
  const core=build(b); checkCoreBuild(core,expectedBuild)
  const setting=record(own(o,"settings")), status=record(own(o,"status")), counts=record(own(o,"counts")), truncated=record(own(o,"truncated"))
  const data=text(setting,"data_addr"), control=text(setting,"control_addr"); if (!listener(data) || !listener(control) || data===control) fail("invalid_type")
  const epoch=text(o,"server_epoch"); if (!/^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(epoch)) fail("invalid_epoch")
  const revision=text(o,"config_revision"); if (!HASH.test(revision)) fail("invalid_type")
  const usage=own(o,"usage_today_utc")
  const snapshot: Snapshot = {
    api_version:major,core_build:core,server_epoch:epoch,sequence:generation(o,"sequence",true),generated_at:stamp(o,"generated_at"),config_revision:revision,data_state:enumeration(o,"data_state",["ready","unavailable"]),
    settings:{config_path:text(setting,"config_path",4096),data_addr:data,control_addr:control},status:{ready:bool(status,"ready"),telemetry_degraded:bool(status,"telemetry_degraded"),inflight_requests:int(status,"inflight_requests")},
    providers:rows(o,"providers",p=>({id:slug(p,"id"),name:name(p,"name"),api:enumeration(p,"api",["openai-compatible"]),credential_source:enumeration(p,"credential_source",["env","file","opencode"]),models:rows(p,"models",m=>({id:name(m,"id"),context_limit:int(m,"context_limit"),output_limit:int(m,"output_limit")}))})),
    endpoints:rows(o,"endpoints",e=>({id:slug(e,"id"),path_prefix:text(e,"path_prefix"),default:slug(e,"default"),context_limit:int(e,"context_limit"),output_limit:int(e,"output_limit"),upstreams:rows(e,"upstreams",u=>({provider:slug(u,"provider"),model:name(u,"model")}))})),
    selections:rows(o,"selections",selection),sessions:rows(o,"sessions",s=>{const hash=text(s,"session_hash"); if (!HASH.test(hash)) fail("invalid_type"); return {session_hash:hash,endpoint:slug(s,"endpoint"),provider:slug(s,"provider"),created_at:stamp(s,"created_at"),last_activity_at:stamp(s,"last_activity_at"),inflight_requests:int(s,"inflight_requests")}},100),recent_requests:rows(o,"recent_requests",request,50),
    counts:{sessions_total:nullableInt(counts,"sessions_total"),requests_retained_total:nullableInt(counts,"requests_retained_total")},usage_today_utc:usage===null?null:(()=>{const u=record(usage); const day=text(u,"day"); stamp({date:day+"T00:00:00Z"},"date"); return {day,coverage:enumeration(u,"coverage",["retained_records"]),providers:rows(u,"providers",stats)}})(),truncated:{sessions:bool(truncated,"sessions"),requests:bool(truncated,"requests")},
  }
  validate(snapshot)
  return snapshot
}
function validate(s: Snapshot): void {
  if (!s.providers.length || !s.endpoints.length || s.selections.length!==s.endpoints.length) fail("invalid_type")
  const providers=new Map(s.providers.map(p=>[p.id,p])); if (providers.size!==s.providers.length) fail("invalid_type")
  for (const p of s.providers) { if (!p.models.length || new Set(p.models.map(m=>m.id)).size!==p.models.length) fail("invalid_type"); for (const m of p.models) if (m.context_limit<1 || m.output_limit<1 || m.output_limit>m.context_limit) fail("invalid_number") }
  const endpoints=new Map(s.endpoints.map(e=>[e.id,e])); const paths=new Set<string>()
  if (endpoints.size!==s.endpoints.length) fail("invalid_type")
  for (const e of s.endpoints) {
    if (!/^\/[a-z][a-z0-9_-]{0,31}$/.test(e.path_prefix) || ["/v1","/healthz","/api","/control"].includes(e.path_prefix) || paths.has(e.path_prefix) || !e.upstreams.length) fail("invalid_type")
    paths.add(e.path_prefix)
    const models=e.upstreams.map(u=>providers.get(u.provider)?.models.find(m=>m.id===u.model))
    if (models.some(m=>!m) || new Set(e.upstreams.map(u=>u.provider)).size!==e.upstreams.length || !e.upstreams.some(u=>u.provider===e.default)) fail("invalid_type")
    if (Math.min(...models.map(m=>m!.context_limit))!==e.context_limit || Math.min(...models.map(m=>m!.output_limit))!==e.output_limit) fail("invalid_number")
  }
  const selections=new Set<string>()
  for (const v of s.selections) { const e=endpoints.get(v.endpoint); if (!e || selections.has(v.endpoint) || v.default!==e.default || !e.upstreams.some(u=>u.provider===v.current) || Object.hasOwn(v.finishing_sessions,v.current)) fail("invalid_type"); selections.add(v.endpoint) }
  if (s.usage_today_utc && new Set(s.usage_today_utc.providers.map(p=>p.provider)).size!==s.usage_today_utc.providers.length) fail("invalid_type")
  if (s.data_state==="unavailable" && (s.sessions.length || s.recent_requests.length || s.counts.sessions_total!==null || s.counts.requests_retained_total!==null || s.usage_today_utc!==null || s.truncated.sessions || s.truncated.requests)) fail("invalid_type")
}

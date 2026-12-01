// Strict wire decoders for the routing-policy control surface (preview, pin,
// provider recency, snapshot routing objects). Pure: no IO and no imports of the
// transport client, so the snapshot decoder can reuse them without a cycle.
import {
  decodeAllocationCapabilities,
  type AllocationAttemptWire,
  type AllocationCapabilities,
  type AllocationConditionWire,
  type AllocationDecisionWire,
  type AllocationLoad,
  type AllocationMemberWire,
  type AllocationNodeWire,
  type AllocationObservation,
  type AllocationPathWire,
  type AllocationPreview,
  type AllocationScopeLoad,
  type AllocationStepWire,
  type AllocationTreeWire,
  type AllocationWaitWire,
} from "./allocation"
import type { ConditionTrace } from "./condition"

export type StepKind = "route" | "group" | "member" | "rule" | "else"
export type PreviewMode = "min" | "max"
export interface SourceStep { kind: StepKind; id?: string; index: number }
// model is the local model key of the real instance; absent only on the
// un-converted legacy plane.
export interface PlanItem { provider: string; model?: string; source: SourceStep[] }
export interface NextChange { state: "known" | "none_until" | "unavailable"; at?: string; checked_until?: string; reason?: string }
export interface RoutePin { provider: string; pinned_at: string; expires_at: string | null }
export interface CoolingNow { provider: string; retry_at: string | null }
export interface PreviewReason { code: "schedule_unavailable" | "else_branch"; path: string }
// spec_mode absent is the legacy plane. order is the static declaration order,
// not a per-request capacity-filtered result.
export interface RoutePreview { spec_mode?: PreviewMode; order: PlanItem[]; cut: number; incompatible: string[]; reasons: PreviewReason[]; next_change: NextChange | null; next_order: PlanItem[]; pin_expires_at: string | null; cooling_now: CoolingNow[]; allocation?: AllocationPreview }
export interface GroupPreview { spec_mode?: PreviewMode; order: PlanItem[]; next_change: NextChange | null; allocation?: AllocationPreview }
export interface SchedulePreview { active: boolean; trace: ConditionTrace; next_change: NextChange | null }
export type RoutingPreviewResult = { route: RoutePreview } | { group: GroupPreview } | { schedule: SchedulePreview }
export interface RoutingPrimary { provider: string; by: "pin" | "plan" }
export interface RoutingUnavailable { provider: string; reason: string }
export interface ScheduleError { schedule: string; group: string; reason: "schedule_unavailable" }
export interface SelectionRouting { plan: PlanItem[]; attempts: number; pin: RoutePin | null; primary: RoutingPrimary; unavailable: RoutingUnavailable[]; next_change: NextChange | null; schedule_errors: ScheduleError[] }
export interface PinReceipt { endpoint: string; previous: string; current: string; changed: boolean; generation: string; selected_at: string; pin: RoutePin | null; warnings: string[] }
export interface RecencyItem { model: string; provider: string; last_used_at: string }
export interface ProviderRecency { oldest_record_at: string | null; items: RecencyItem[]; truncated: boolean }
export interface CapabilityLimits { units: readonly ["requests", "tokens"]; windows: readonly ["second", "minute"]; max_rates: 4; max_concurrency: 1024; max_global_concurrency: 128 }
export interface Capabilities4 { version: 4; max_attempts: 4; default_attempts: 2; retryable_statuses: readonly number[]; limits: CapabilityLimits }
export interface Capabilities5 { version: 5; max_attempts: 4; default_attempts: 2; retryable_statuses: readonly number[]; limits: CapabilityLimits; allocation: AllocationCapabilities }
// v6 keeps every v5 field and adds the required explicit unlimited policy
// value. The numeric send budget still stops at 4.
export interface Capabilities6 { version: 6; max_attempts: 4; default_attempts: 2; unlimited_attempts: -1; retryable_statuses: readonly number[]; limits: CapabilityLimits; allocation: AllocationCapabilities }
export type Capabilities = Capabilities4 | Capabilities5 | Capabilities6

export const MAX_SOURCE = 9, MAX_RECENCY = 4096, MAX_STEP_INDEX = 31
const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/
const LINK = /^[a-z][a-z0-9_-]{0,31}$/
const CODE = /^[a-z0-9_]{1,64}$/
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/
const PREVIEW_REASON = ["schedule_unavailable", "else_branch"] as const
const NEXT_REASON = ["search_limit", "time_calculation_unavailable"] as const

export function routingInvalid(): never { throw new Error("配置数据无效") }
const fail: () => never = routingInvalid
function record(v: unknown): Record<string, unknown> {
  if (!v || typeof v !== "object" || Array.isArray(v)) fail()
  return v as Record<string, unknown>
}
export function exact(v: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
  const o = record(v)
  if (required.some(k => !Object.hasOwn(o, k)) || Object.keys(o).some(k => !required.includes(k) && !optional.includes(k))) fail()
  return o
}
export const slug = (v: unknown): string => typeof v === "string" && SLUG.test(v) ? v : fail()
export const linkID = (v: unknown): string => typeof v === "string" && LINK.test(v) ? v : fail()
const code = (v: unknown): string => typeof v === "string" && CODE.test(v) ? v : fail()
function choice<T extends string>(v: unknown, values: readonly T[]): T {
  return typeof v === "string" && values.includes(v as T) ? v as T : fail()
}
const bool = (v: unknown): boolean => typeof v === "boolean" ? v : fail()
function int(v: unknown, min: number, max: number): number {
  return typeof v === "number" && Number.isSafeInteger(v) && v >= min && v <= max ? v : fail()
}
// A route attempts value is either a numeric 1-4 send budget or the explicit
// -1 unlimited sentinel. Zero is never a policy value.
function attemptBudget(v: unknown): number {
  return v === -1 ? -1 : int(v, 1, 4)
}
function text(v: unknown, max = 256): string {
  return typeof v === "string" && v.isWellFormed() && !CONTROL.test(v) && new TextEncoder().encode(v).length <= max ? v : fail()
}
// RFC3339 instant with Z or a numeric offset; calendar fields are checked.
function parseInstant(v: unknown): { value: string; parts: RegExpExecArray } {
  if (typeof v !== "string" || v.length > 35) fail()
  const parts = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?(Z|[+-](\d{2}):(\d{2}))$/.exec(v)
  if (!parts) fail()
  const y = Number(parts[1]), month = Number(parts[2]), day = Number(parts[3])
  const leap = y % 4 === 0 && (y % 100 !== 0 || y % 400 === 0)
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31
  if (month < 1 || month > 12 || day < 1 || day > days || Number(parts[4]) > 23 || Number(parts[5]) > 59 || Number(parts[6]) > 59) fail()
  if (parts[9] !== undefined && (Number(parts[9]) > 23 || Number(parts[10]) > 59)) fail()
  return { value: v, parts }
}
export function instant(v: unknown): string {
  return parseInstant(v).value
}
// Go's validAllocationInstant applies ParseInstant and rejects time.Time's
// zero value, which is the 0001-01-01T00:00:00Z instant however its offset or
// zero fraction is spelled. Compare seconds after applying the numeric offset
// and keep any nonzero fraction as proof of a nonzero instant: Date.parse
// alone would truncate a legal +1ns to the millisecond of the zero time.
const GO_ZERO_MS = (() => {
  const zero = new Date(0)
  zero.setUTCFullYear(1, 0, 1)
  zero.setUTCHours(0, 0, 0, 0)
  return zero.getTime()
})()
function allocationInstant(v: unknown): string {
  const { value, parts } = parseInstant(v)
  if (/[1-9]/.test(parts[7] ?? "")) return value
  const wall = new Date(0)
  wall.setUTCFullYear(Number(parts[1]), Number(parts[2]) - 1, Number(parts[3]))
  wall.setUTCHours(Number(parts[4]), Number(parts[5]), Number(parts[6]), 0)
  const offset = parts[8] === "Z" ? 0 : (parts[8].startsWith("+") ? 1 : -1) * (Number(parts[9]) * 60 + Number(parts[10]))
  if (wall.getTime() - offset * 60_000 === GO_ZERO_MS) fail()
  return value
}
// Go encodes a nil slice as null; both mean "empty" on these read-only views.
// A null max means the contract has no maxItems bound; the transport's response
// byte limit still bounds allocation.
function list<T>(v: unknown, max: number | null, decode: (v: unknown) => T): T[] {
  if (v === null) return []
  if (!Array.isArray(v) || max !== null && v.length > max) fail()
  return v.map(decode)
}
// The allocation wire emits explicit arrays, never Go's legacy nil-as-null
// spelling. Its arrays also carry the C5 element bounds.
function array<T>(v: unknown, max: number | null, decode: (v: unknown) => T): T[] {
  if (!Array.isArray(v) || max !== null && v.length > max) fail()
  return v.map(decode)
}
const MAX_ALLOCATION_TREE_DEPTH = 5, MAX_ALLOCATION_GROUP_DEPTH = 4
// One frozen plan can record an outside-plan start plus 16 root candidates
// plus 64 groups of 16 child attempts. A request's recorded attempt_count
// shares this durable observation bound; only numeric 1-4 routes still stop at 4.
export const MAX_RECORDED_ATTEMPTS = 1041
const MAX_ALLOCATION_NODES = 4, MAX_ALLOCATION_WAITS = 2 * MAX_RECORDED_ATTEMPTS
const MAX_SAFE_DECIMAL = 9007199254740991n, MAX_INT64_DECIMAL = 9223372036854775807n
const DECIMAL = /^(0|[1-9][0-9]{0,18})$/
function decimal(v: unknown, max: bigint, positive = false): string {
  if (typeof v !== "string" || !DECIMAL.test(v)) fail()
  const n = BigInt(v)
  if ((positive && n === 0n) || n > max) fail()
  return v
}
function allocationText(v: unknown): string {
  const value = text(v, 512)
  if (!value) fail()
  return value
}
function allocationCard(v: unknown, group: boolean): { provider: string; model?: string } | { group: string } {
  if (group) {
    const o = exact(v, ["group"])
    return { group: slug(o.group) }
  }
  // A legacy allocation leaf is provider-only; an instance allocation leaf
  // names the real local model. Omitting the model keeps the old wire exact.
  const o = exact(v, ["provider"], ["model"])
  return { provider: slug(o.provider), ...(o.model === undefined ? {} : { model: slug(o.model) }) }
}
function allocationScopeLoad(v: unknown): AllocationScopeLoad {
  const o = exact(v, ["concurrency", "effective"])
  return {
    concurrency: o.concurrency === null ? null : decimal(o.concurrency, MAX_SAFE_DECIMAL),
    effective: o.effective === null ? null : decimal(o.effective, MAX_SAFE_DECIMAL),
  }
}
function allocationLoad(v: unknown): AllocationLoad {
  const o = exact(v, ["node_key", "known", "provider", "model"])
  const load: AllocationLoad = {
    node_key: allocationText(o.node_key), known: bool(o.known),
    provider: allocationScopeLoad(o.provider), model: allocationScopeLoad(o.model),
  }
  // Known=false is an unavailable observation, not a numeric zero.
  if (!load.known && [load.provider.concurrency, load.provider.effective, load.model.concurrency, load.model.effective].some(value => value !== null)) fail()
  return load
}
function allocationDecision(v: unknown): AllocationDecisionWire {
  const o = exact(v, ["node_key", "member_key", "comparison"])
  return {
    node_key: allocationText(o.node_key), member_key: allocationText(o.member_key),
    comparison: choice(o.comparison, ["ratio", "count", "ordered", "bound"] as const),
  }
}
function allocationTrace(v: unknown, state: { nodes: number }, depth = 1): ConditionTrace {
  if (depth > 8 || ++state.nodes > 128) fail()
  const o = exact(v, ["path", "kind", "matched"], ["children"])
  const kind = choice(o.kind, ["all", "any", "weekday", "time", "date"] as const)
  const children = o.children === undefined ? undefined : array(o.children, 128, child => allocationTrace(child, state, depth + 1))
  return { path: text(o.path, 512), kind, matched: bool(o.matched), ...(children === undefined ? {} : { children }) }
}
function allocationCondition(v: unknown): AllocationConditionWire {
  const o = exact(v, ["rule_id", "schedule_id", "state", "trace"])
  const rule_id = allocationText(o.rule_id), schedule_id = allocationText(o.schedule_id)
  const state = choice(o.state, ["matched", "not_matched", "unavailable"] as const)
  if (state === "unavailable") {
    if (o.trace !== null) fail()
    return { rule_id, schedule_id, state, trace: null }
  }
  if (o.trace === null) fail()
  const checked = allocationTrace(o.trace, { nodes: 0 })
  if (checked.matched !== (state === "matched")) fail()
  return { rule_id, schedule_id, state, trace: checked }
}
function allocationNode(v: unknown, depth: number, ancestors: Set<string>): AllocationNodeWire {
  if (depth > MAX_ALLOCATION_TREE_DEPTH) fail()
  const o = exact(v, ["key", "kind", "card", "source", "conditions", "children"], ["group_id", "mode"])
  const key = allocationText(o.key)
  const kind = choice(o.kind, ["provider", "failover", "rules", "allocation"] as const)
  if (kind !== "provider" && depth > MAX_ALLOCATION_GROUP_DEPTH) fail()
  const source = array(o.source, MAX_SOURCE, step)
  if (!source.length) fail()
  const conditions = array(o.conditions, 32, allocationCondition)
  if (kind !== "rules" && conditions.length) fail()
  const rawChildren = array(o.children, 16, child => child)
  if (kind === "provider" && rawChildren.length) fail()
  if (kind === "provider") {
    if (Object.hasOwn(o, "group_id") || Object.hasOwn(o, "mode")) fail()
    return { key, kind, card: allocationCard(o.card, false), source, conditions, children: [] }
  }
  if (!Object.hasOwn(o, "group_id")) fail()
  const groupID = slug(o.group_id)
  const card = allocationCard(o.card, true)
  if (!("group" in card) || card.group !== groupID) fail()
  if (kind === "allocation") {
    if (!Object.hasOwn(o, "mode")) fail()
    const mode = choice(o.mode, ["sequential", "balanced", "quota_first", "pace", "fastest", "weighted"] as const)
    if (ancestors.has(groupID)) fail()
    ancestors.add(groupID)
    const children = rawChildren.map(child => allocationNode(child, depth + 1, ancestors))
    ancestors.delete(groupID)
    return { key, kind, group_id: groupID, mode, card, source, conditions, children }
  }
  if (Object.hasOwn(o, "mode")) fail()
  if (ancestors.has(groupID)) fail()
  ancestors.add(groupID)
  const children = rawChildren.map(child => allocationNode(child, depth + 1, ancestors))
  ancestors.delete(groupID)
  return { key, kind, group_id: groupID, card, source, conditions, children }
}
function allocationTree(v: unknown): AllocationTreeWire {
  const o = exact(v, ["items", "evaluated_at", "has_allocation", "errors"])
  const items = array(o.items, 16, item => allocationNode(item, 1, new Set()))
  const errors = array<ScheduleError>(o.errors, null, item => {
    const e = exact(item, ["schedule", "group", "reason"])
    if (e.reason !== "schedule_unavailable") fail()
    return { schedule: slug(e.schedule), group: slug(e.group), reason: "schedule_unavailable" }
  })
  return { items, evaluated_at: allocationInstant(o.evaluated_at), has_allocation: bool(o.has_allocation), errors }
}
export function decodeAllocationPreview(v: unknown): AllocationPreview {
  const o = exact(v, ["state", "as_of", "tree", "loads", "decisions", "pin"])
  const state = choice(o.state, ["complete", "truncated", "unavailable"] as const)
  const tree = o.tree === null ? null : allocationTree(o.tree)
  const loads = array(o.loads, null, allocationLoad)
  const decisions = array(o.decisions, null, allocationDecision)
  if (state === "unavailable" && (tree !== null || decisions.length)) fail()
  if (state === "complete" && tree === null) fail()
  return { state, as_of: allocationInstant(o.as_of), tree, loads, decisions, pin: routePin(o.pin) }
}
function allocationMember(v: unknown): AllocationMemberWire {
  const o = exact(v, ["kind", "id"])
  return { kind: choice(o.kind, ["provider", "group"] as const), id: slug(o.id) }
}
function allocationStep(v: unknown): AllocationStepWire {
  const o = exact(v, ["node_key", "group_id", "member", "rule_epoch", "binding_revision"])
  return {
    node_key: allocationText(o.node_key), group_id: slug(o.group_id), member: allocationMember(o.member),
    rule_epoch: decimal(o.rule_epoch, MAX_INT64_DECIMAL, true),
    binding_revision: decimal(o.binding_revision, MAX_INT64_DECIMAL, true),
  }
}
function allocationPath(v: unknown): AllocationPathWire {
  const o = exact(v, ["source", "nodes"])
  const source = array(o.source, MAX_SOURCE, step)
  if (!source.length) fail()
  const nodes = array(o.nodes, MAX_ALLOCATION_NODES, allocationStep)
  if (!nodes.length) fail()
  if (new Set(nodes.map(node => node.node_key)).size !== nodes.length || new Set(nodes.map(node => node.group_id)).size !== nodes.length) fail()
  return { source, nodes }
}
function allocationAttempt(v: unknown): AllocationAttemptWire {
  const o = exact(v, ["number", "scope", "path"])
  const number = int(o.number, 1, MAX_RECORDED_ATTEMPTS)
  const scope = choice(o.scope, ["legacy", "allocation"] as const)
  if (scope === "legacy") {
    if (o.path !== null) fail()
    return { number, scope, path: null }
  }
  if (o.path === null) fail()
  return { number, scope, path: allocationPath(o.path) }
}
function allocationWait(v: unknown): AllocationWaitWire {
  const o = exact(v, ["attempt", "kind", "elapsed_ms"])
  return {
    attempt: int(o.attempt, 1, MAX_RECORDED_ATTEMPTS),
    kind: choice(o.kind, ["capacity", "upstream_429"] as const),
    elapsed_ms: o.elapsed_ms === null ? null : decimal(o.elapsed_ms, MAX_INT64_DECIMAL),
  }
}
export function decodeAllocationObservation(v: unknown): AllocationObservation {
  const o = exact(v, ["state", "scope", "reason", "path", "attempts", "waits", "revision", "generation"])
  const state = choice(o.state, ["unassigned", "bound", "waiting_capacity", "waiting_429", "finalize_pending", "invalidated"] as const)
  const scope = choice(o.scope, ["legacy", "allocation"] as const)
  const reason = choice(o.reason, ["initial", "http_failover", "target_removed", "model_incompatible", "member_removed", "rules_changed", "record_reclaimed"] as const)
  const path = o.path === null ? null : allocationPath(o.path)
  if (scope === "legacy" && path !== null) fail()
  const attempts = array(o.attempts, MAX_RECORDED_ATTEMPTS, allocationAttempt)
  if (new Set(attempts.map(attempt => attempt.number)).size !== attempts.length) fail()
  const waits = array(o.waits, MAX_ALLOCATION_WAITS, allocationWait)
  if (new Set(waits.map(wait => `${wait.attempt}\0${wait.kind}`)).size !== waits.length) fail()
  return {
    state, scope, reason, path, attempts, waits,
    revision: decimal(o.revision, MAX_INT64_DECIMAL, true),
    generation: decimal(o.generation, MAX_INT64_DECIMAL, true),
  }
}
function step(v: unknown): SourceStep {
  const o = exact(v, ["kind", "index"], ["id"])
  const kind = o.kind
  if (kind !== "route" && kind !== "group" && kind !== "member" && kind !== "rule" && kind !== "else") fail()
  const index = int(o.index, 0, MAX_STEP_INDEX)
  if ((kind === "group" || kind === "rule") !== (o.id !== undefined)) fail()
  return { kind, ...(o.id === undefined ? {} : { id: slug(o.id) }), index }
}
function planItemWith(v: unknown, first: "route" | "group", allowEmpty: boolean): PlanItem {
  const o = exact(v, ["provider", "source"], ["model"])
  const source = list(o.source, MAX_SOURCE, step)
  if (source.length ? source[0].kind !== first : !allowEmpty) fail()
  return { provider: slug(o.provider), ...(o.model === undefined ? {} : { model: slug(o.model) }), source }
}
// One real instance identity: two models on one provider stay distinct.
export const planKey = (item: { provider: string; model?: string }) => `${item.provider}${item.model === undefined ? "" : `\0${item.model}`}`
const previewMode = (v: unknown): PreviewMode | undefined => v === undefined ? undefined : v === "min" || v === "max" ? v : fail()
export function planItem(v: unknown): PlanItem {
  return planItemWith(v, "route", false)
}
function plan(v: unknown, first: "route" | "group", pin?: string): PlanItem[] {
  const items = list(v, null, item => planItemWith(item, first, pin !== undefined))
  if (pin !== undefined && (!items.length || items[0].provider !== pin || items[0].source.length !== 0) || pin !== undefined && items[0].model !== undefined) fail()
  if (items.some((item, index) => item.source.length === 0 && index !== 0)) fail()
  if (new Set(items.map(planKey)).size !== items.length) fail()
  return items
}
export function nextChange(v: unknown): NextChange | null {
  if (v === null) return null
  const o = exact(v, ["state"], ["at", "checked_until", "reason"])
  if (o.state === "known") {
    if (o.at === undefined || o.checked_until !== undefined || o.reason !== undefined) fail()
    return { state: "known", at: instant(o.at) }
  }
  if (o.state === "none_until") {
    if (o.checked_until === undefined || o.at !== undefined || o.reason !== undefined) fail()
    return { state: "none_until", checked_until: instant(o.checked_until) }
  }
  if (o.state !== "unavailable" || o.at !== undefined || o.checked_until !== undefined) fail()
  return { state: "unavailable", reason: choice(o.reason, NEXT_REASON) }
}
export function routePin(v: unknown): RoutePin | null {
  if (v === null) return null
  const o = exact(v, ["provider", "pinned_at", "expires_at"])
  return { provider: slug(o.provider), pinned_at: instant(o.pinned_at), expires_at: o.expires_at === null ? null : instant(o.expires_at) }
}
function reason(v: unknown): PreviewReason {
  const o = exact(v, ["code", "path"])
  return { code: choice(o.code, PREVIEW_REASON), path: text(o.path) }
}
function trace(v: unknown, state: { nodes: number }, depth = 1): ConditionTrace {
  if (depth > 8 || ++state.nodes > 128) fail()
  const o = exact(v, ["path", "kind", "matched"], ["children"])
  const kind = o.kind
  if (kind !== "all" && kind !== "any" && kind !== "weekday" && kind !== "time" && kind !== "date") fail()
  const children = o.children === undefined ? undefined : list(o.children, 128, c => trace(c, state, depth + 1))
  return { path: text(o.path), kind, matched: bool(o.matched), ...(children === undefined ? {} : { children }) }
}
function routePreview(v: unknown, pin?: string): RoutePreview {
  const o = exact(v, ["order", "cut", "incompatible", "reasons", "next_change", "next_order", "pin_expires_at", "cooling_now"], ["allocation", "spec_mode"])
  const incompatible = list(o.incompatible, null, slug)
  if (new Set(incompatible).size !== incompatible.length) fail()
  const allocation = o.allocation === undefined ? undefined : decodeAllocationPreview(o.allocation)
  const mode = previewMode(o.spec_mode)
  // An instance route never uses a pin: Core rejects that subject outright.
  // An allocation preview returns an empty flat order, so its explicit pin is
  // the only identity evidence; never infer it from the tree.
  if (mode !== undefined && pin !== undefined) fail()
  if (allocation !== undefined && pin !== undefined && allocation.pin?.provider !== pin) fail()
  return {
    ...(mode === undefined ? {} : { spec_mode: mode }),
    order: plan(o.order, "route", allocation === undefined ? pin : undefined),
    cut: attemptBudget(o.cut), incompatible, reasons: list(o.reasons, null, reason),
    next_change: nextChange(o.next_change), next_order: plan(o.next_order, "route"),
    pin_expires_at: o.pin_expires_at === null ? null : instant(o.pin_expires_at),
    cooling_now: list(o.cooling_now, null, c => { const r = exact(c, ["provider", "retry_at"]); return { provider: slug(r.provider), retry_at: r.retry_at === null ? null : instant(r.retry_at) }; }),
    ...(allocation === undefined ? {} : { allocation }),
  }
}
function groupPreview(v: unknown): GroupPreview {
  const o = exact(v, ["order", "next_change"], ["allocation", "spec_mode"])
  const mode = previewMode(o.spec_mode)
  return { ...(mode === undefined ? {} : { spec_mode: mode }), order: plan(o.order, "group"), next_change: nextChange(o.next_change), ...(o.allocation === undefined ? {} : { allocation: decodeAllocationPreview(o.allocation) }) }
}
function schedulePreview(v: unknown): SchedulePreview {
  const o = exact(v, ["active", "trace", "next_change"])
  return { active: bool(o.active), trace: trace(o.trace, { nodes: 0 }), next_change: nextChange(o.next_change) }
}
export function decodeRoutingPreview(v: unknown, subject: "route" | "group" | "schedule", pin?: string): RoutingPreviewResult {
  const o = exact(v, [subject])
  if (subject === "route") return { route: routePreview(o.route, pin) }
  if (subject === "group") return { group: groupPreview(o.group) }
  return { schedule: schedulePreview(o.schedule) }
}
export function decodeSelectionRouting(v: unknown): SelectionRouting {
  const o = exact(v, ["plan", "attempts", "pin", "primary", "unavailable", "next_change", "schedule_errors"])
  const p = exact(o.primary, ["provider", "by"])
  if (p.by !== "pin" && p.by !== "plan") fail()
  const primary: RoutingPrimary = { provider: p.provider === "" ? "" : slug(p.provider), by: p.by }
  return {
    plan: plan(o.plan, "route"), attempts: attemptBudget(o.attempts), pin: routePin(o.pin), primary,
    unavailable: list(o.unavailable, null, u => { const r = exact(u, ["provider", "reason"]); return { provider: slug(r.provider), reason: code(r.reason) }; }),
    next_change: nextChange(o.next_change),
    schedule_errors: list(o.schedule_errors, null, e => { const r = exact(e, ["schedule", "group", "reason"]); if (r.reason !== "schedule_unavailable") fail(); return { schedule: slug(r.schedule), group: slug(r.group), reason: r.reason }; }),
  }
}
function generation(v: unknown): string {
  // readSnapshotJSON(preserveGeneration) keeps int64 digits as a string.
  if (typeof v !== "string" || !/^(0|[1-9][0-9]{0,18})$/.test(v) || BigInt(v) > 9223372036854775807n) fail()
  return v
}
export function decodePinReceipt(v: unknown, endpoint: string, provider: string | null): PinReceipt {
  const o = exact(v, ["endpoint", "previous", "current", "changed", "generation", "selected_at", "finishing_sessions", "pin"], ["warnings", "config_revision"])
  const current = o.current === "" ? "" : slug(o.current), previous = o.previous === "" ? "" : slug(o.previous)
  const pin = routePin(o.pin)
  if (o.endpoint !== endpoint || (provider === null ? pin !== null : pin?.provider !== provider || current !== provider)) fail()
  const finishing = record(o.finishing_sessions)
  for (const [id, count] of Object.entries(finishing)) { slug(id); int(count, 0, Number.MAX_SAFE_INTEGER) }
  if (o.config_revision !== undefined && (typeof o.config_revision !== "string" || !/^[0-9a-f]{64}$/.test(o.config_revision))) fail()
  return {
    endpoint, previous, current, changed: bool(o.changed), generation: generation(o.generation),
    selected_at: o.selected_at === "" ? "" : instant(o.selected_at), pin,
    warnings: o.warnings === undefined ? [] : list(o.warnings, 64, w => { const s = text(w, 1024); if (!s) fail(); return s }),
  }
}
export function decodeProviderRecency(v: unknown): ProviderRecency {
  const o = exact(v, ["oldest_record_at", "items", "truncated"])
  const items = list(o.items, MAX_RECENCY, i => { const r = exact(i, ["model", "provider", "last_used_at"]); return { model: slug(r.model), provider: slug(r.provider), last_used_at: instant(r.last_used_at) }; })
  if (new Set(items.map(i => `${i.model}\0${i.provider}`)).size !== items.length) fail()
  const oldest = o.oldest_record_at === null ? null : instant(o.oldest_record_at)
  if (oldest === null && items.length) fail()
  return { oldest_record_at: oldest, items, truncated: bool(o.truncated) }
}
// The current Core emits exactly feature versions 4, 5 and 6. All require the
// same exact limits declaration; version 4 forbids allocation and the unlimited
// policy value, version 5 requires the closed allocation declaration and still
// forbids the unlimited value, and version 6 requires both. Historical v3 bytes
// stay only in the source-table golden and are not a runtime compatibility mode.
const exactStatusesList = [400, 401, 402, 403, 404, 408, 422, 429, ...Array.from({ length: 100 }, (_, i) => 500 + i)] as const
const exactStatuses = (got: unknown): got is number[] => Array.isArray(got) && got.length === exactStatusesList.length && got.every((value, index) => value === exactStatusesList[index])
const sameList = (got: unknown, want: readonly string[]): boolean => Array.isArray(got) && got.length === want.length && got.every((value, index) => value === want[index])
function exactLimits(v: unknown): CapabilityLimits {
  const limits = exact(v, ["units", "windows", "max_rates", "max_concurrency", "max_global_concurrency"])
  if (!sameList(limits.units, ["requests", "tokens"]) || !sameList(limits.windows, ["second", "minute"]) ||
    limits.max_rates !== 4 || limits.max_concurrency !== 1024 || limits.max_global_concurrency !== 128) fail()
  return { units: ["requests", "tokens"], windows: ["second", "minute"], max_rates: 4, max_concurrency: 1024, max_global_concurrency: 128 }
}
export function decodeCapabilities(v: unknown): Capabilities {
  const o = exact(v, ["version", "max_attempts", "default_attempts", "retryable_statuses", "limits"], ["allocation", "unlimited_attempts"])
  if ((o.version !== 4 && o.version !== 5 && o.version !== 6) || o.max_attempts !== 4 || o.default_attempts !== 2 || !exactStatuses(o.retryable_statuses)) fail()
  const limits = exactLimits(o.limits)
  if (o.version === 4) {
    if (Object.hasOwn(o, "allocation") || Object.hasOwn(o, "unlimited_attempts")) fail()
    return { version: 4, max_attempts: 4, default_attempts: 2, retryable_statuses: [...exactStatusesList], limits }
  }
  if (!Object.hasOwn(o, "allocation")) fail()
  const allocation = decodeAllocationCapabilities(o.allocation)
  if (o.version === 5) {
    if (Object.hasOwn(o, "unlimited_attempts")) fail()
    return { version: 5, max_attempts: 4, default_attempts: 2, retryable_statuses: [...exactStatusesList], limits, allocation }
  }
  // The unlimited value is present and canonical on v6; zero or any other
  // negative number is not a policy value.
  if (o.unlimited_attempts !== -1) fail()
  return { version: 6, max_attempts: 4, default_attempts: 2, unlimited_attempts: -1, retryable_statuses: [...exactStatusesList], limits, allocation }
}

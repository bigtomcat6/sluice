// Closed C5 allocation wire types shared by the strict GUI decoders. The
// tree/preview/observation decoders live in ./routing-decode (T29); this module
// owns the wire shapes and the feature-5 capability helper so config, preview,
// history and snapshot consumers cannot drift into private variants.
import type { ConditionTrace } from "./condition"
import type { Card } from "./config-client"
import type { Capabilities, Capabilities5, Capabilities6, RoutePin, ScheduleError, SourceStep } from "./routing-decode"

export type AllocationMode = "sequential" | "balanced" | "quota_first" | "pace" | "fastest" | "weighted"
export const ALLOCATION_MODES: readonly AllocationMode[] = ["sequential", "balanced", "quota_first", "pace", "fastest", "weighted"]
export const isAllocationMode = (v: unknown): v is AllocationMode => typeof v === "string" && (ALLOCATION_MODES as readonly string[]).includes(v)
export type AllocationNodeKind = "provider" | "failover" | "rules" | "allocation"
export type AllocationScope = "legacy" | "allocation"
export type AllocationState = "unassigned" | "bound" | "waiting_capacity" | "waiting_429" | "finalize_pending" | "invalidated"
export type AllocationReason = "initial" | "http_failover" | "target_removed" | "model_incompatible" | "member_removed" | "rules_changed" | "record_reclaimed"

export interface AllocationCapabilities {
  modes: readonly ["sequential", "balanced"]
  scope: "actual_path"
  retry_429: "shared_attempts"
}

interface AllocationNodeBase {
  key: string
  card: Card
  source: SourceStep[]
  conditions: AllocationConditionWire[]
  children: AllocationNodeWire[]
}
// Mirrors the closed OpenAPI conditional: group_id exists on every non-provider
// node, while mode exists only on an allocation node. A provider leaf's card
// carries model only when it belongs to an instance allocation group.
export type AllocationNodeWire =
  | (AllocationNodeBase & { kind: "provider" })
  | (AllocationNodeBase & { kind: "failover" | "rules"; group_id: string })
  | (AllocationNodeBase & { kind: "allocation"; group_id: string; mode: AllocationMode })

interface AllocationConditionBase {
  rule_id: string
  schedule_id: string
}
export type AllocationConditionWire =
  | (AllocationConditionBase & { state: "matched" | "not_matched"; trace: ConditionTrace })
  | (AllocationConditionBase & { state: "unavailable"; trace: null })

export interface AllocationTreeWire {
  items: AllocationNodeWire[]
  evaluated_at: string
  has_allocation: boolean
  errors: ScheduleError[]
}

export interface AllocationDecisionWire {
  node_key: string
  member_key: string
  comparison: "ratio" | "count" | "ordered" | "bound"
}

export interface AllocationPreview {
  state: "complete" | "truncated" | "unavailable"
  as_of: string
  tree: AllocationTreeWire | null
  loads: AllocationLoad[]
  decisions: AllocationDecisionWire[]
  pin: RoutePin | null
}

export interface AllocationScopeLoad {
  concurrency: string | null
  effective: string | null
}

export interface AllocationLoad {
  node_key: string
  known: boolean
  provider: AllocationScopeLoad
  model: AllocationScopeLoad
}

export interface AllocationMemberWire {
  kind: "provider" | "group"
  id: string
}

export interface AllocationStepWire {
  node_key: string
  group_id: string
  member: AllocationMemberWire
  rule_epoch: string
  binding_revision: string
}

export interface AllocationPathWire {
  source: SourceStep[]
  nodes: AllocationStepWire[]
}

// A legacy attempt keeps a null path; only an allocation attempt carries one.
export type AllocationAttemptWire =
  | { number: number; scope: "legacy"; path: null }
  | { number: number; scope: "allocation"; path: AllocationPathWire }

export interface AllocationWaitWire {
  attempt: number
  kind: "capacity" | "upstream_429"
  elapsed_ms: string | null
}

export interface AllocationObservation {
  state: AllocationState
  scope: AllocationScope
  reason: AllocationReason
  path: AllocationPathWire | null
  attempts: AllocationAttemptWire[]
  waits: AllocationWaitWire[]
  revision: string
  generation: string
}

// C5 cold collection: pre-owner requests currently held by a local capacity
// wait. It is a bounded read-only projection with no pagination: absent means
// an old producer or an unavailable collection, while a known empty list is
// explicitly present with `truncated:false`.
export interface WaitingAllocation {
  request_id: string
  session_hash: string
  endpoint: string
  model: string
  received_at: string
  allocation: AllocationObservation
}

export interface AllocationWaiting {
  items: WaitingAllocation[]
  truncated: boolean
}

const fail = (): never => { throw new Error("配置数据无效") }
function record(v: unknown): Record<string, unknown> {
  if (!v || typeof v !== "object" || Array.isArray(v)) return fail()
  return v as Record<string, unknown>
}
function exact(v: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
  const o = record(v)
  if (required.some(k => !Object.hasOwn(o, k)) || Object.keys(o).some(k => !required.includes(k) && !optional.includes(k))) fail()
  return o
}

// The allocation declaration is a capability, not a runtime observation. The
// exact tuple, scope and shared attempt budget are the only accepted spelling.
export function decodeAllocationCapabilities(v: unknown): AllocationCapabilities {
  const o = exact(v, ["modes", "scope", "retry_429"])
  if (!Array.isArray(o.modes) || o.modes.length !== 2 || o.modes[0] !== "sequential" || o.modes[1] !== "balanced" ||
    o.scope !== "actual_path" || o.retry_429 !== "shared_attempts") fail()
  return { modes: ["sequential", "balanced"], scope: "actual_path", retry_429: "shared_attempts" }
}

// Callers pass a fully decoded Capabilities union; exact version 5 and 6 both
// carry the validated allocation member, so a version number alone is not
// inferred from older or unknown responses.
export function supportsAllocation(v: Capabilities): v is Capabilities5 | Capabilities6 {
  return v.version === 5 || v.version === 6
}

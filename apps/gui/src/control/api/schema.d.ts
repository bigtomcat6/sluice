// Copied from apps/tui/src/api/schema.d.ts at 0152f99; GUI-owned C2 API3 DTO.
import type { AllocationObservation, AllocationPreview, AllocationWaiting } from "../allocation"
import type { SelectionRouting } from "../routing-decode"
export type { SelectionRouting } from "../routing-decode"

export interface CoreBuild {
  commit: string
  version: string
}
export interface CoreIdentity { pid: number; started_at: number; version: string; commit: string; test: boolean; state: "running" | "draining" }

export interface Counts {
  requests_retained_total: number | null
  sessions_total: number | null
}

export interface EndpointConfig {
  context_limit: number
  default: string
  id: string
  output_limit: number
  models: string[]
  model: string
  upstreams: UpstreamConfig[]
}

export interface ModelCapabilities {
  tools: boolean
  images: boolean
  reasoning: boolean
  image_upstream: boolean | null
  input_modalities: string[] | null
  output_modalities: string[] | null
  refreshed_at?: string
  failed_at?: string
  refresh_error?: string
}
export interface ModelConfig {
  capabilities?: ModelCapabilities
  context_limit: number
  id: string
  output_limit: number
  upstream: string
}

export type ProviderAPI = "openai-compatible" | "openai-responses" | "anthropic-messages" | "gemini" | "ollama" | "system-one" | "openai-decisions" | "gemini-decisions" | "openrouter-decisions"

export interface ProviderConfig {
  api: ProviderAPI
  credential_source: string
  credential_state?: "not_checked" | "locally_available" | "unavailable"
  // Additive account-wide quota freeze horizon for this provider's current
  // provider/origin/credential identity; present only while a confirmed runtime
  // freeze actively blocks this account and omitted after recovery.
  quota_frozen_until?: string
  id: string
  models: ModelConfig[]
  name: string
  preset: string | null
  base_url: string
  cache_ttl_seconds: number
}

export interface ProviderStats {
  cache_hit_rate: number | null
  cached_tokens: number | null
  complete_usage_requests: number
  errors: number
  output_tokens: number | null
  prompt_tokens: number | null
  provider: string
  requests: number
  unknown_usage_requests: number
}

// The logical client session a request is attributed to. Absent means the
// producer had no reliable source; it is never inferred from the affinity
// session_hash and never represented as an empty id.
export interface ClientSession {
  client: "opencode"
  id: string
}

export interface RoutingRequest {
 client_session?: ClientSession
 active_provider?: string | null
 effective_provider?: string | null
 effective_upstream?: string | null
 attempt_count?: number
 failover_state?: string
  model: string
  commit_state: string
  decision: string
  dispatch_at: string | null
  duration_ms: number | null
  endpoint: string
  error_code: string | null
  finished_at: string | null
  first_byte_at: string | null
  first_text_at_ms?: number | null
  answer_generation_ms?: number | null
  patience_wait_ms?: number | null
  image_fallback?: "note" | "describe" | null
  images_described?: number | null
  images_described_cached?: number | null
  describer_provider_id?: string | null
  describer_model_id?: string | null
  describer_prompt_tokens?: number | null
  describer_output_tokens?: number | null
  describer_ms?: number | null
  ctx_system_tokens?: number | null
  ctx_tools_tokens?: number | null
  ctx_read_tokens?: number | null
  ctx_tool_result_tokens?: number | null
  ctx_conversation_tokens?: number | null
  ctx_image_tokens?: number | null
  provider: string
  request_id: string
  selection_generation: string
  session_hash: string
  started_at: string
  status: string
  ttft_ms: number | null
  turn: string
  upstream_model: string
  upstream_status: number | null
  usage: Usage
  // Durable observation for an allocation request. An absent member is an old
  // row or a legacy route; null is not a legal wire value.
  allocation?: AllocationObservation
}

export interface RoutingSession {
  model: string
  created_at: string
  endpoint: string
  inflight_requests: number
  last_activity_at: string
  provider: string
  session_hash: string
  allocation?: AllocationObservation
}

export interface SelectionError {
  code: string
  message: string
}

export interface SelectionResult {
  changed: boolean
  current: string
  endpoint: string
  finishing_sessions: Record<string, number>
  generation: number
  previous: string
  selected_at: string
}

export interface SelectionSummary {
  current: string | null
  default: string | null
  endpoint: string
  finishing_sessions: Record<string, number>
  generation: string
  reset_from: string | null
  selected_at: string
  // Routing policy view (plan, pin, primary, next change). Absent on a Core
  // that does not publish it yet; the GUI then shows only `current`.
  routing?: SelectionRouting
  // Allocation replaces the planar routing branch for an allocation route.
  // Absent on old producers and legacy selections; null is not legal.
  allocation?: AllocationPreview
}

export interface Settings {
  config_path: string
  control_addr: string
  data_addr: string
}

export interface Snapshot {
  core?: CoreIdentity
  capacity?: Capacity
  // Pre-owner capacity waits. Absent on an old producer, a feature-4 Core or an
  // unavailable collection; a present collection is closed and never null.
  allocation_waiting?: AllocationWaiting
  route_stats: RouteStats[]
  route_stats_window_seconds: number
  api_version: number
  config_revision: string
  core_build: CoreBuild
  counts: Counts
  data_state: string
  endpoints: EndpointConfig[]
  generated_at: string
  providers: ProviderConfig[]
  recent_requests: RoutingRequest[]
  selections: SelectionSummary[]
  sequence: string
  server_epoch: string
  sessions: RoutingSession[]
  settings: Settings
  status: Status
  truncated: Truncated
  usage_today_utc: UsageToday | null
}

export interface Status {
  inflight_requests: number
  ready: boolean
  telemetry_degraded: boolean
}

export interface Truncated {
  route_stats: boolean
  requests: boolean
  sessions: boolean
}

// Snapshot provider/model capacity view. Every scope declares at least one
// limit; holds are capped by the producer and holds_total is the full count.
export interface Capacity {
  scopes: CapacityScope[]
  holds: CapacityHold[]
  holds_total: number
}
export interface CapacityScope {
  provider: string
  model: string | null
  concurrency: CapacityConcurrency | null
  rates: CapacityRate[]
  waiting: number
  retry_at: string | null
}
export interface CapacityConcurrency {
  limit: number
  in_flight: number
  strong_holds: number
  weak_holds: number
}
export interface CapacityRate {
  unit: "requests" | "tokens"
  per: "second" | "minute"
  limit: number
  used: number | null
  estimated_used?: number
}
export interface CapacityHold {
  session_hash: string
  endpoint: string
  provider: string
  model: string
  strength: "strong" | "weak"
  expires_at: string
}

export interface RouteStats {
  endpoint: string
  provider: string
  model: string
  requests: number
  usage_complete_requests: number
  prompt_tokens: number
  cached_tokens: number
  speed_requests: number
  speed_output_tokens: number
  generation_ms: number
  answer_speed_requests?: number
  answer_speed_output_tokens?: number
  answer_generation_ms?: number
}

export interface UpstreamConfig {
  model: string
  provider: string
}

export interface Usage {
  reasoning_tokens?: number | null
  cached_tokens: number | null
  output_tokens: number | null
  prompt_tokens: number | null
  state: string | null
}

export interface UsageToday {
  coverage: string
  day: string
  providers: ProviderStats[]
}

// Managed OpenCode scope projections and next-turn selection writes. Plugin
// claim/permit DTOs and the pairing capability are intentionally absent: they
// never cross into the WebView.
export type ManagedTarget =
  | {
      kind: "api"
      endpoint: string
      provider: string
      model: string
      config_revision: string
    }
  | {
      kind: "subscription"
      connection_ref: string
      model: string
    }

export type ManagedMethod =
  | "chatgpt-token-sharing"
  | "chatgpt-browser"
  | "chatgpt-headless"
  | "unknown"

export type ManagedCatalogStatus = "unknown" | "available" | "needs_auth" | "unavailable"
export type ManagedScopeStatus = "active" | "expired" | "revoked"

export interface ManagedCapabilities {
  allocation_supported: false
  automatic_retry: false
}

export interface ManagedModel {
  id: string
  label?: string
  capabilities: string[]
}

export interface ManagedCatalog {
  connection_ref: string
  label: string
  method: ManagedMethod
  status: ManagedCatalogStatus
  models: ManagedModel[]
}

export interface ManagedPendingSelection {
  selection_revision: string
  target: ManagedTarget
  set_at: string
}

export interface ManagedCurrentBinding {
  binding_id: string
  session_hash: string
  human_root_hash: string
  selection_revision: string
  target: ManagedTarget
  claimed_at: string
  expires_at: string
}

export interface ManagedScopeProjection {
  scope_id: string
  instance_id: string
  location: string
  epoch: string
  selection_revision: string
  catalog_revision?: string
  catalog: ManagedCatalog[]
  pending: ManagedPendingSelection | null
  current: ManagedCurrentBinding | null
  status: ManagedScopeStatus
  capabilities: ManagedCapabilities
}

export interface ManagedScopeList {
  scopes: ManagedScopeProjection[]
}

export interface ManagedSelectionRequest {
  selection_revision: string
  target: ManagedTarget
}

export interface ManagedRevokeResult {
  revoked: boolean
}

export interface ManagedError {
  code: string
  message: string
}

export interface ManagedErrorResponse {
  error: ManagedError
}

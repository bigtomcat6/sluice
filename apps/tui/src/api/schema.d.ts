// Code generated from api/control.openapi.yaml. DO NOT EDIT.

export interface CoreBuild {
  commit: string
  version: string
}

export interface Counts {
  requests_retained_total: number | null
  sessions_total: number | null
}

export interface EndpointConfig {
  context_limit: number
  default: string
  id: string
  output_limit: number
  path_prefix: string
  upstreams: UpstreamConfig[]
}

export interface ModelConfig {
  context_limit: number
  id: string
  output_limit: number
}

export interface ProviderConfig {
  api: string
  credential_source: string
  id: string
  models: ModelConfig[]
  name: string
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

export interface RoutingRequest {
  commit_state: string
  decision: string
  dispatch_at: string | null
  duration_ms: number | null
  endpoint: string
  error_code: string | null
  finished_at: string | null
  first_byte_at: string | null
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
}

export interface RoutingSession {
  created_at: string
  endpoint: string
  inflight_requests: number
  last_activity_at: string
  provider: string
  session_hash: string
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
  current: string
  default: string
  endpoint: string
  finishing_sessions: Record<string, number>
  generation: string
  reset_from: string | null
  selected_at: string
}

export interface Settings {
  config_path: string
  control_addr: string
  data_addr: string
}

export interface Snapshot {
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
  requests: boolean
  sessions: boolean
}

export interface UpstreamConfig {
  model: string
  provider: string
}

export interface Usage {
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

import type { RoutingRequest } from "./api/schema";

// Fixed usage control paths. The transport allows only these exact paths.
export const USAGE_SUMMARY_PATH = "/api/v3/usage/summary";
export const USAGE_QUERY_PATH = "/api/v3/usage/requests/query";
export const USAGE_CACHE_PATH = "/api/v3/usage/cache";

export type UsageTimeKind = "today" | "7d" | "14d" | "custom";
export type UsageSelectorMode = "all" | "key" | "unknown" | "other";
export type UsageBucketSize = "hour" | "day";
export type UsageSort = "tokens" | "dispatch";
export type UsageRequestStatus = "inflight" | "completed" | "failed" | "cancelled" | "interrupted";
export type UsageAvailability = "available" | "partial" | "empty" | "unknown" | "numeric_unavailable";
export type UsageEvidenceSource = "observed" | "response" | "usage" | "unknown";
export type UsageCoverageCompleteness = "complete" | "incomplete" | "unknown";
export type UsagePhase = "idle" | "loading" | "ready" | "stale" | "unsupported" | "auth_error" | "error";

export interface UsageTimeSelection {
  kind: UsageTimeKind;
  timezone: string;
  from?: string;
  to?: string;
}

export interface UsageSelector {
  mode: UsageSelectorMode;
  key?: string;
  excluded?: string[];
}

export type UsageCalendarSource = "utc" | "legacy";

// The filter dimensions shared by the page, the calendar and the cache key.
// Time choices are excluded: a cached day belongs to the view's confirmed
// statistics timezone, not to the range currently selected on screen.
export type UsageCalendarFilters = Pick<UsageQuery, "endpoint" | "provider" | "model" | "status" | "error_code" | "session_hash">;

export interface UsageCalendarQuery extends UsageCalendarFilters {
  timezone: string;
  source?: UsageCalendarSource;
}

export interface UsageQuery {
  time: UsageTimeSelection;
  endpoint: UsageSelector;
  provider: UsageSelector;
  model: UsageSelector;
  status?: UsageRequestStatus;
  error_code?: string;
  session_hash?: string;
  bucket: UsageBucketSize;
  sort: UsageSort;
}

export interface UsagePageQuery {
  query: UsageQuery;
  limit?: number;
  cursor?: string;
}

export interface UsageBucket {
  from_ms: number;
  to_ms: number;
  label: string;
}

export interface UsageMetric {
  value: number | null;
  known_samples: number | null;
  candidate_samples: number | null;
  unknown_samples: number | null;
  availability: UsageAvailability;
}

export interface UsageMetrics {
  logical_requests: UsageMetric;
  completed: UsageMetric;
  failed: UsageMetric;
  cancelled: UsageMetric;
  interrupted: UsageMetric;
  inflight: UsageMetric;
  retry_succeeded: UsageMetric;
  retry_unknown: UsageMetric;
  dispatch_confirmed: UsageMetric;
  dispatch_false: UsageMetric;
  dispatch_unknown: UsageMetric;
  dispatch_coverage: UsageMetric;
  attempt_failed: UsageMetric;
  attempt_cancelled: UsageMetric;
  attempt_interrupted: UsageMetric;
  input: UsageMetric;
  output: UsageMetric;
  cached: UsageMetric;
  known_tokens: UsageMetric;
  input_output_coverage: UsageMetric;
  cache_rate: UsageMetric;
  logical_elapsed: UsageMetric;
  attempt_ttft: UsageMetric;
  throughput: UsageMetric;
  answer_throughput?: UsageMetric;
}

export interface UsageUnitView {
  number: number | null;
  provider: string | null;
  model: string | null;
  upstream_model: string | null;
  dispatch_started: boolean | null;
  evidence_source: UsageEvidenceSource;
}

export interface UsageTrendMetrics {
  logical_requests: number | null;
  dispatch_confirmed: number | null;
  dispatch_unknown: number | null;
  counts_availability: UsageAvailability;
  input: UsageMetric;
  output: UsageMetric;
  known_tokens: UsageMetric;
}

export interface UsageRankMetrics {
  logical_requests: number | null;
  dispatch_confirmed: number | null;
  dispatch_false: number | null;
  dispatch_unknown: number | null;
  counts_availability: UsageAvailability;
  input: UsageMetric;
  output: UsageMetric;
  cached: UsageMetric;
  known_tokens: UsageMetric;
}

export interface UsageSeries {
  bucket: UsageBucket;
  metrics: UsageTrendMetrics;
  // True when this bucket contains archived half-hour contributions that were
  // apportioned by overlap duration rather than read as exact rows.
  approx: boolean;
}

export interface UsageRank {
  selector: UsageSelector;
  metrics: UsageRankMetrics;
}

export interface UsageRanking {
  items: UsageRank[];
  availability: UsageAvailability;
}

// Aggregate values and their sample counts keep their fractional weights. Only
// the final display rounds them; a per-request row is still exact and integer.
export interface UsageCoverage {
  detail_retention_hours: 72;
  terminal_cap: null;
  // 400 is the pre-1000-day Core value; both stay accepted so an older Core
  // keeps loading while a current one may report the full history window.
  history_retention_days: 400 | 1000;
  live: boolean;
  completeness: UsageCoverageCompleteness;
  evidence: string;
  // The interval in which per-request rows exist. It is not evidence that all
  // older detail survived migration or that a summary can list those requests.
  detail_from_ms: number;
  detail_to_ms: number;
}

export interface UsageCacheMeta {
  timezone: string;
  stats_version: 1;
  data_version: string;
}

export interface UsageMeta {
  server_epoch: string;
  query_identity: string;
  resolved_from: string;
  resolved_to: string;
  timezone: string;
  read_started: string;
  read_finished: string;
  resolved_query: UsageQuery;
  coverage: UsageCoverage;
}

export interface UsageSummary extends UsageMeta {
  metrics: UsageMetrics;
  series: UsageSeries[];
  providers: UsageRanking;
  models: UsageRanking;
  endpoints: UsageRanking;
  approx: boolean;
  cache: UsageCacheMeta;
}

export interface UsageRequestRow {
  request: RoutingRequest;
  matching_units: UsageUnitView[];
  metrics: UsageMetrics;
  logical_elapsed_ms: number | null;
  logical_elapsed_availability: UsageAvailability;
}

export interface UsageRequestPage extends UsageMeta {
  items: UsageRequestRow[];
  next_cursor: string | null;
}

export interface UsageExportScope {
  query: UsageQuery;
  query_identity: string;
  server_epoch: string;
  source: "list" | "summary";
  read_started: string;
  read_finished: string;
}

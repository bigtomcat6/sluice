// Fixed control path and typed read view for the read-only concurrency API.
// Throughput values stay in the units Core published; the GUI never recomputes
// a verdict or turns an explicit null into zero.
export const USAGE_CONCURRENCY_PATH = "/api/v3/usage/concurrency";

export type UsageConcurrencyVerdictKind =
  | "single"
  | "saturated_drop"
  | "saturated_flat"
  | "at_limit"
  | "scaling_flat"
  | "scaling_slowing";

export interface UsageConcurrencyChoice {
  provider: string;
  vendor: string;
}

export interface UsageConcurrencyWindow {
  from_ms: number;
  to_ms: number;
}

export interface UsageConcurrencyLevel {
  concurrency: number;
  sample_ms: number;
  total_tps: number;
  line_tps: number | null;
  enough: boolean;
}

export interface UsageConcurrencySummary {
  busy_ms: number;
  avg_concurrency: number | null;
  total_tps: number | null;
  line_tps: number | null;
}

export interface UsageConcurrencyBucket {
  start_ms: number;
  busy_ms: number;
  avg_concurrency: number | null;
  total_tps: number | null;
  line_tps: number | null;
}

export interface UsageConcurrencyLevels {
  levels: UsageConcurrencyLevel[];
  summary: UsageConcurrencySummary;
}

export interface UsageConcurrencyToday {
  levels: UsageConcurrencyLevel[];
  summary: UsageConcurrencySummary;
  series: UsageConcurrencyBucket[];
}

export interface UsageConcurrencyVerdict {
  kind: UsageConcurrencyVerdictKind;
  best: number | null;
  best_total_tps: number | null;
}

export interface UsageConcurrencyExcluded {
  interrupted: number;
  open: number;
}

export interface UsageConcurrencyDetail {
  provider: string;
  as_of_ms: number;
  limit_concurrency: number | null;
  window: UsageConcurrencyWindow;
  day: UsageConcurrencyWindow;
  avg72: UsageConcurrencyLevels;
  today: UsageConcurrencyToday;
  verdict: UsageConcurrencyVerdict;
  excluded: UsageConcurrencyExcluded;
}

export interface UsageConcurrencyResponse {
  choices: UsageConcurrencyChoice[];
  detail: UsageConcurrencyDetail | null;
}

export interface UsageConcurrencySelection {
  provider: string;
  /** Local midnight converted to canonical RFC3339 UTC with milliseconds. */
  day_start: string;
}

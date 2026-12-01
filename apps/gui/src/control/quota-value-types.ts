// Fixed control path and typed read view for the read-only quota-value API.
// Money, token and duration facts stay in the units the Core used; the GUI
// never recomputes a conclusion or converts a currency.
export const QUOTA_VALUE_PATH = "/api/v3/quota/value";

export type QuotaValueMechanism = "rolling" | "anchored" | "unknown";
export type QuotaValuePeriod = "five_hour" | "daily" | "weekly" | "monthly" | "unknown";
export type QuotaValuePriceBasis = "provider" | "deepseek_low" | "none";
export type QuotaValueFlag = "low_usage" | "external" | "unknown_usage" | "gap" | "sliding";
export type QuotaValueConclusion = "normal" | "reduced" | "insufficient";
export type QuotaValueForecastState = "exhausts" | "remains" | "unknown";
export type QuotaValueSpeedUnit = "hour" | "day";
export type QuotaValueReferenceType = "official" | "history";

export interface QuotaValueChoice {
  provider: string;
  vendor: string;
  window: string;
}

export interface QuotaValueWindowInfo {
  mechanism: QuotaValueMechanism;
  period: QuotaValuePeriod;
  duration_ms: number;
}

export interface QuotaValueTokenSplit {
  input: number | null;
  cached: number | null;
  output: number | null;
  total: number | null;
  unpriced: number | null;
  missing: boolean;
  requests: number;
  failed: number;
  incomplete_usage: number;
  cached_unknown: number;
}

export interface QuotaValueMoneySplit {
  currency: string;
  value: number | null;
  low: number | null;
  high: number | null;
  unused: number | null;
  complete: boolean;
  unpriced_tokens: number | null;
}

export interface QuotaValueBand {
  value: number;
  low: number | null;
  high: number | null;
}

export interface QuotaValueTokenBand {
  value: number;
  low: number | null;
  high: number | null;
}

export interface QuotaValueCycleEstimate {
  money: QuotaValueBand | null;
  tokens: QuotaValueTokenBand | null;
}

export interface QuotaValueCycle {
  start_ms: number;
  end_ms: number;
  reset_ms: number | null;
  in_progress: boolean;
  unit: string;
  limit: number | null;
  used: number | null;
  used_percent: number | null;
  advance_percent: number | null;
  resolution: number | null;
  flags: QuotaValueFlag[];
  tokens: QuotaValueTokenSplit;
  deepseek: QuotaValueMoneySplit;
  provider: QuotaValueMoneySplit;
  estimate: QuotaValueCycleEstimate | null;
}

export interface QuotaValueSpeed {
  unit: QuotaValueSpeedUnit;
  percent: number | null;
  value: number | null;
  currency: string;
  tokens: number | null;
}

export interface QuotaValueForecast {
  state: QuotaValueForecastState;
  measured: boolean;
  exhausts_at_ms: number | null;
  at_reset_used: number | null;
  at_reset_used_percent: number | null;
  at_reset_value: number | null;
  remaining_percent: number | null;
  remaining_value: number | null;
  remaining_tokens: number | null;
  speed: QuotaValueSpeed;
}

export interface QuotaValueChartPoint {
  at_ms: number;
  used_percent: number | null;
  value: number | null;
  currency: string;
  tokens: number | null;
}

export interface QuotaValueCurrent {
  cycle: QuotaValueCycle;
  forecast: QuotaValueForecast;
  chart: QuotaValueChartPoint[];
}

export interface QuotaValueCombined {
  money: QuotaValueBand | null;
  tokens: QuotaValueTokenBand | null;
  cycles: number;
  current_included: boolean;
  start_ms: number | null;
  end_ms: number | null;
}

export interface QuotaValueFull {
  money: QuotaValueBand | null;
  tokens: QuotaValueTokenBand | null;
  source: string;
}

export interface QuotaValueReference {
  type: QuotaValueReferenceType;
  value: number;
  currency: string;
  source: string;
  source_date: string;
  tokens: number | null;
  cycles: number;
}

export interface QuotaValueEstimateSummary {
  combined: QuotaValueCombined | null;
  full: QuotaValueFull | null;
  reference: QuotaValueReference | null;
  diff_percent: number | null;
  conclusion: QuotaValueConclusion;
}

export interface QuotaValueResult {
  provider: string;
  vendor: string;
  window: string;
  window_info: QuotaValueWindowInfo;
  from_ms: number;
  to_ms: number;
  as_of_ms: number;
  currency: string;
  price_basis: QuotaValuePriceBasis;
  current: QuotaValueCurrent | null;
  cycles: QuotaValueCycle[];
  estimate: QuotaValueEstimateSummary;
  limitations: string[];
  trial: boolean | null;
}

export interface QuotaValueResponse {
  trial: true;
  choices: QuotaValueChoice[];
  detail: QuotaValueResult | null;
}

export interface QuotaValueSelection {
  provider: string;
  window: string;
  /** Inclusive upper bound, canonical RFC3339 UTC with milliseconds. */
  to?: string;
  /** Exclusive lower bound, canonical RFC3339 UTC with milliseconds. */
  from?: string;
}

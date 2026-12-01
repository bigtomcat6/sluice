// Exact-field decoder for GET /api/v3/quota/value. Unknown additive values are
// rejected at every object boundary: a chart that silently drops a semantic
// member would disagree with the Core's own conclusion. Unknown values stay
// explicit nulls; no number is derived here.
import { DecodeError, type DecodeReason } from "./api/decode";
import type {
  QuotaValueBand,
  QuotaValueChoice,
  QuotaValueChartPoint,
  QuotaValueCombined,
  QuotaValueConclusion,
  QuotaValueCurrent,
  QuotaValueCycle,
  QuotaValueCycleEstimate,
  QuotaValueEstimateSummary,
  QuotaValueFlag,
  QuotaValueForecast,
  QuotaValueForecastState,
  QuotaValueFull,
  QuotaValueMechanism,
  QuotaValueMoneySplit,
  QuotaValuePeriod,
  QuotaValuePriceBasis,
  QuotaValueReference,
  QuotaValueReferenceType,
  QuotaValueResponse,
  QuotaValueResult,
  QuotaValueSpeed,
  QuotaValueSpeedUnit,
  QuotaValueTokenBand,
  QuotaValueTokenSplit,
  QuotaValueWindowInfo,
} from "./quota-value-types";

const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const encoder = new TextEncoder();
const MAX_CHOICES = 4096;
const MAX_CYCLES = 4096;
const MAX_CHART = 8192;
const MAX_FLAGS = 8;
const MAX_LIMITATIONS = 64;
const MECHANISMS = ["rolling", "anchored", "unknown"] as const;
const PERIODS = ["five_hour", "daily", "weekly", "monthly", "unknown"] as const;
const PRICE_BASES = ["provider", "deepseek_low", "none"] as const;
const FLAGS = ["low_usage", "external", "unknown_usage", "gap", "sliding"] as const;
const CONCLUSIONS = ["normal", "reduced", "insufficient"] as const;
const FORECAST_STATES = ["exhausts", "remains", "unknown"] as const;
const SPEED_UNITS = ["hour", "day"] as const;
const REFERENCE_TYPES = ["official", "history"] as const;
const FULL_SOURCES = ["current", "combined"] as const;

function fail(reason: DecodeReason = "invalid_type"): never {
  throw new DecodeError(reason);
}
function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
}
function own(o: Record<string, unknown>, key: string): unknown {
  if (!Object.hasOwn(o, key)) fail("missing_field");
  return o[key];
}
function exact(o: Record<string, unknown>, keys: readonly string[]): Record<string, unknown> {
  if (keys.some(key => !Object.hasOwn(o, key)) || Object.keys(o).some(key => !keys.includes(key))) fail();
  return o;
}
function text(value: unknown, max = 128): string {
  if (typeof value !== "string" || !value.isWellFormed() || CONTROL.test(value) || encoder.encode(value).length > max) fail();
  return value;
}
function slug(value: unknown): string {
  const valueText = text(value, 64);
  if (!SLUG.test(valueText)) fail();
  return valueText;
}
function bool(value: unknown): boolean {
  if (typeof value !== "boolean") fail();
  return value;
}
function nullableBool(value: unknown): boolean | null {
  return value === null ? null : bool(value);
}
function integer(value: unknown): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) fail("invalid_number");
  return value;
}
function nullableInteger(value: unknown): number | null {
  return value === null ? null : integer(value);
}
function number(value: unknown): number {
  if (typeof value !== "number" || !Number.isFinite(value) || Math.abs(value) > Number.MAX_SAFE_INTEGER) fail("invalid_number");
  return value;
}
function nullableNumber(value: unknown): number | null {
  return value === null ? null : number(value);
}
function enumeration<T extends string>(value: unknown, values: readonly T[]): T {
  if (typeof value !== "string" || !values.includes(value as T)) fail("invalid_enum");
  return value as T;
}
function rows<T>(value: unknown, cap: number, decode: (row: unknown) => T): T[] {
  if (!Array.isArray(value) || value.length > cap) fail("invalid_number");
  return value.map(decode);
}

function choice(raw: unknown): QuotaValueChoice {
  const o = exact(record(raw), ["provider", "vendor", "window"]);
  return { provider: slug(o.provider), vendor: text(o.vendor, 64), window: slug(o.window) };
}

function windowInfo(raw: unknown): QuotaValueWindowInfo {
  const o = exact(record(raw), ["mechanism", "period", "duration_ms"]);
  return {
    mechanism: enumeration(o.mechanism, MECHANISMS) as QuotaValueMechanism,
    period: enumeration(o.period, PERIODS) as QuotaValuePeriod,
    duration_ms: integer(o.duration_ms),
  };
}

function tokenSplit(raw: unknown): QuotaValueTokenSplit {
  const o = exact(record(raw), ["input", "cached", "output", "total", "unpriced", "missing", "requests", "failed", "incomplete_usage", "cached_unknown"]);
  return {
    input: nullableInteger(o.input),
    cached: nullableInteger(o.cached),
    output: nullableInteger(o.output),
    total: nullableInteger(o.total),
    unpriced: nullableInteger(o.unpriced),
    missing: bool(o.missing),
    requests: integer(o.requests),
    failed: integer(o.failed),
    incomplete_usage: integer(o.incomplete_usage),
    cached_unknown: integer(o.cached_unknown),
  };
}

function moneySplit(raw: unknown): QuotaValueMoneySplit {
  const o = exact(record(raw), ["currency", "value", "low", "high", "unused", "complete", "unpriced_tokens"]);
  return {
    currency: text(o.currency, 8),
    value: nullableNumber(o.value),
    low: nullableNumber(o.low),
    high: nullableNumber(o.high),
    unused: nullableNumber(o.unused),
    complete: bool(o.complete),
    unpriced_tokens: nullableInteger(o.unpriced_tokens),
  };
}

function band(raw: unknown): QuotaValueBand {
  const o = exact(record(raw), ["value", "low", "high"]);
  return { value: number(o.value), low: nullableNumber(o.low), high: nullableNumber(o.high) };
}

function tokenBand(raw: unknown): QuotaValueTokenBand {
  const o = exact(record(raw), ["value", "low", "high"]);
  return { value: integer(o.value), low: nullableInteger(o.low), high: nullableInteger(o.high) };
}

function cycleEstimate(raw: unknown): QuotaValueCycleEstimate {
  const o = exact(record(raw), ["money", "tokens"]);
  return { money: o.money === null ? null : band(o.money), tokens: o.tokens === null ? null : tokenBand(o.tokens) };
}

function flags(value: unknown): QuotaValueFlag[] {
  if (!Array.isArray(value) || value.length > MAX_FLAGS) fail("invalid_number");
  const decoded = value.map(flag => enumeration(flag, FLAGS) as QuotaValueFlag);
  if (new Set(decoded).size !== decoded.length) fail("invalid_type");
  return decoded;
}

function cycle(raw: unknown): QuotaValueCycle {
  const o = exact(record(raw), ["start_ms", "end_ms", "reset_ms", "in_progress", "unit", "limit", "used", "used_percent", "advance_percent", "resolution", "flags", "tokens", "deepseek", "provider", "estimate"]);
  return {
    start_ms: integer(o.start_ms),
    end_ms: integer(o.end_ms),
    reset_ms: nullableInteger(o.reset_ms),
    in_progress: bool(o.in_progress),
    unit: text(o.unit, 32),
    limit: nullableNumber(o.limit),
    used: nullableNumber(o.used),
    used_percent: nullableNumber(o.used_percent),
    advance_percent: nullableNumber(o.advance_percent),
    resolution: nullableNumber(o.resolution),
    flags: flags(o.flags),
    tokens: tokenSplit(o.tokens),
    deepseek: moneySplit(o.deepseek),
    provider: moneySplit(o.provider),
    estimate: o.estimate === null ? null : cycleEstimate(o.estimate),
  };
}

function speed(raw: unknown): QuotaValueSpeed {
  const o = exact(record(raw), ["unit", "percent", "value", "currency", "tokens"]);
  return {
    unit: enumeration(o.unit, SPEED_UNITS) as QuotaValueSpeedUnit,
    percent: nullableNumber(o.percent),
    value: nullableNumber(o.value),
    currency: text(o.currency, 8),
    tokens: nullableNumber(o.tokens),
  };
}

function forecast(raw: unknown): QuotaValueForecast {
  const o = exact(record(raw), ["state", "measured", "exhausts_at_ms", "at_reset_used", "at_reset_used_percent", "at_reset_value", "remaining_percent", "remaining_value", "remaining_tokens", "speed"]);
  return {
    state: enumeration(o.state, FORECAST_STATES) as QuotaValueForecastState,
    measured: bool(o.measured),
    exhausts_at_ms: nullableInteger(o.exhausts_at_ms),
    at_reset_used: nullableNumber(o.at_reset_used),
    at_reset_used_percent: nullableNumber(o.at_reset_used_percent),
    at_reset_value: nullableNumber(o.at_reset_value),
    remaining_percent: nullableNumber(o.remaining_percent),
    remaining_value: nullableNumber(o.remaining_value),
    remaining_tokens: nullableInteger(o.remaining_tokens),
    speed: speed(o.speed),
  };
}

function chartPoint(raw: unknown): QuotaValueChartPoint {
  const o = exact(record(raw), ["at_ms", "used_percent", "value", "currency", "tokens"]);
  return {
    at_ms: integer(o.at_ms),
    used_percent: nullableNumber(o.used_percent),
    value: nullableNumber(o.value),
    currency: text(o.currency, 8),
    tokens: nullableInteger(o.tokens),
  };
}

function current(raw: unknown): QuotaValueCurrent {
  const o = exact(record(raw), ["cycle", "forecast", "chart"]);
  return { cycle: cycle(o.cycle), forecast: forecast(o.forecast), chart: rows(o.chart, MAX_CHART, chartPoint) };
}

function combined(raw: unknown): QuotaValueCombined {
  const o = exact(record(raw), ["money", "tokens", "cycles", "current_included", "start_ms", "end_ms"]);
  return {
    money: o.money === null ? null : band(o.money),
    tokens: o.tokens === null ? null : tokenBand(o.tokens),
    cycles: integer(o.cycles),
    current_included: bool(o.current_included),
    start_ms: nullableInteger(o.start_ms),
    end_ms: nullableInteger(o.end_ms),
  };
}

function full(raw: unknown): QuotaValueFull {
  const o = exact(record(raw), ["money", "tokens", "source"]);
  return {
    money: o.money === null ? null : band(o.money),
    tokens: o.tokens === null ? null : tokenBand(o.tokens),
    source: enumeration(o.source, FULL_SOURCES),
  };
}

function reference(raw: unknown): QuotaValueReference {
  const o = exact(record(raw), ["type", "value", "currency", "source", "source_date", "tokens", "cycles"]);
  return {
    type: enumeration(o.type, REFERENCE_TYPES) as QuotaValueReferenceType,
    value: number(o.value),
    currency: text(o.currency, 8),
    source: text(o.source, 128),
    source_date: text(o.source_date, 32),
    tokens: nullableInteger(o.tokens),
    cycles: integer(o.cycles),
  };
}

function estimate(raw: unknown): QuotaValueEstimateSummary {
  const o = exact(record(raw), ["combined", "full", "reference", "diff_percent", "conclusion"]);
  return {
    combined: o.combined === null ? null : combined(o.combined),
    full: o.full === null ? null : full(o.full),
    reference: o.reference === null ? null : reference(o.reference),
    diff_percent: nullableNumber(o.diff_percent),
    conclusion: enumeration(o.conclusion, CONCLUSIONS) as QuotaValueConclusion,
  };
}

function result(raw: unknown): QuotaValueResult {
  const o = exact(record(raw), ["provider", "vendor", "window", "window_info", "from_ms", "to_ms", "as_of_ms", "currency", "price_basis", "current", "cycles", "estimate", "limitations", "trial"]);
  return {
    provider: slug(o.provider),
    vendor: text(o.vendor, 64),
    window: slug(o.window),
    window_info: windowInfo(o.window_info),
    from_ms: integer(o.from_ms),
    to_ms: integer(o.to_ms),
    as_of_ms: integer(o.as_of_ms),
    currency: text(o.currency, 8),
    price_basis: enumeration(o.price_basis, PRICE_BASES) as QuotaValuePriceBasis,
    current: o.current === null ? null : current(o.current),
    cycles: rows(o.cycles, MAX_CYCLES, cycle),
    estimate: estimate(o.estimate),
    limitations: rows(o.limitations, MAX_LIMITATIONS, limitation => text(limitation, 128)),
    trial: nullableBool(o.trial),
  };
}

export function decodeQuotaValue(raw: unknown): QuotaValueResponse {
  const o = exact(record(raw), ["trial", "choices", "detail"]);
  if (o.trial !== true) fail("invalid_enum");
  const choices = rows(o.choices, MAX_CHOICES, choice);
  if (new Set(choices.map(item => `${item.provider}\0${item.window}`)).size !== choices.length) fail("invalid_type");
  const detail = o.detail === null ? null : result(o.detail);
  // The two forms share one envelope: a detailed read never repeats discovery
  // choices, so a partially overlapping response cannot be mistaken for either.
  if (detail !== null && choices.length !== 0) fail("invalid_type");
  return { trial: true, choices, detail };
}

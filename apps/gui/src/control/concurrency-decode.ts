// Exact-field decoder for GET /api/v3/usage/concurrency. Unknown additive
// values are rejected at every object boundary; a silently dropped semantic
// member would let the GUI disagree with the Core's own verdict.
import { DecodeError, type DecodeReason } from "./api/decode";
import type {
  UsageConcurrencyBucket,
  UsageConcurrencyChoice,
  UsageConcurrencyDetail,
  UsageConcurrencyExcluded,
  UsageConcurrencyLevel,
  UsageConcurrencyLevels,
  UsageConcurrencyResponse,
  UsageConcurrencySummary,
  UsageConcurrencyToday,
  UsageConcurrencyVerdict,
  UsageConcurrencyVerdictKind,
  UsageConcurrencyWindow,
} from "./concurrency-types";

const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const encoder = new TextEncoder();
const MAX_CHOICES = 4096;
const MAX_LEVELS = 16;
const MAX_SERIES = 64;
const VERDICT_KINDS = ["single", "saturated_drop", "saturated_flat", "at_limit", "scaling_flat", "scaling_slowing"] as const;

function fail(reason: DecodeReason = "invalid_type"): never {
  throw new DecodeError(reason);
}
function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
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
function integer(value: unknown): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) fail("invalid_number");
  return value;
}
function nullableInteger(value: unknown): number | null {
  return value === null ? null : integer(value);
}
// Derived rates are quotients: they must be finite and non-negative, but a
// valid rate may exceed the JavaScript-safe integer range. Only integer fields
// use `integer()` and its exactness bound.
function number(value: unknown): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0) fail("invalid_number");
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

function choice(raw: unknown): UsageConcurrencyChoice {
  const o = exact(record(raw), ["provider", "vendor"]);
  return { provider: slug(o.provider), vendor: text(o.vendor, 64) };
}

function window(raw: unknown): UsageConcurrencyWindow {
  const o = exact(record(raw), ["from_ms", "to_ms"]);
  const from = integer(o.from_ms);
  const to = integer(o.to_ms);
  if (to < from) fail("invalid_number");
  return { from_ms: from, to_ms: to };
}

function level(raw: unknown): UsageConcurrencyLevel {
  const o = exact(record(raw), ["concurrency", "sample_ms", "total_tps", "line_tps", "enough"]);
  const concurrency = integer(o.concurrency);
  if (concurrency < 1 || concurrency > MAX_LEVELS) fail("invalid_number");
  return {
    concurrency,
    sample_ms: integer(o.sample_ms),
    total_tps: number(o.total_tps),
    line_tps: nullableNumber(o.line_tps),
    enough: bool(o.enough),
  };
}

function levels(raw: unknown): UsageConcurrencyLevel[] {
  const decoded = rows(raw, MAX_LEVELS, level);
  for (let i = 1; i < decoded.length; i++) {
    if (decoded[i]!.concurrency <= decoded[i - 1]!.concurrency) fail("invalid_number");
  }
  return decoded;
}

function summary(raw: unknown): UsageConcurrencySummary {
  const o = exact(record(raw), ["busy_ms", "avg_concurrency", "total_tps", "line_tps"]);
  return {
    busy_ms: integer(o.busy_ms),
    avg_concurrency: nullableNumber(o.avg_concurrency),
    total_tps: nullableNumber(o.total_tps),
    line_tps: nullableNumber(o.line_tps),
  };
}

function summaryBlock(raw: unknown): UsageConcurrencyLevels {
  const o = exact(record(raw), ["levels", "summary"]);
  return { levels: levels(o.levels), summary: summary(o.summary) };
}

function bucket(raw: unknown): UsageConcurrencyBucket {
  const o = exact(record(raw), ["start_ms", "busy_ms", "avg_concurrency", "total_tps", "line_tps"]);
  return {
    start_ms: integer(o.start_ms),
    busy_ms: integer(o.busy_ms),
    avg_concurrency: nullableNumber(o.avg_concurrency),
    total_tps: nullableNumber(o.total_tps),
    line_tps: nullableNumber(o.line_tps),
  };
}

function today(raw: unknown): UsageConcurrencyToday {
  const o = exact(record(raw), ["levels", "summary", "series"]);
  const series = rows(o.series, MAX_SERIES, bucket);
  for (let i = 1; i < series.length; i++) {
    if (series[i]!.start_ms <= series[i - 1]!.start_ms) fail("invalid_number");
  }
  return { levels: levels(o.levels), summary: summary(o.summary), series };
}

function verdict(raw: unknown): UsageConcurrencyVerdict {
  const o = exact(record(raw), ["kind", "best", "best_total_tps"]);
  const kind = enumeration(o.kind, VERDICT_KINDS) as UsageConcurrencyVerdictKind;
  const best = nullableInteger(o.best);
  if (best !== null && (best < 1 || best > MAX_LEVELS)) fail("invalid_number");
  const bestTotal = nullableNumber(o.best_total_tps);
  if (kind === "single" ? best !== null || bestTotal !== null : best === null || bestTotal === null) fail("invalid_type");
  return { kind, best, best_total_tps: bestTotal };
}

function excluded(raw: unknown): UsageConcurrencyExcluded {
  const o = exact(record(raw), ["interrupted", "open"]);
  return { interrupted: integer(o.interrupted), open: integer(o.open) };
}

function detail(raw: unknown): UsageConcurrencyDetail {
  const o = exact(record(raw), ["provider", "as_of_ms", "limit_concurrency", "window", "day", "avg72", "today", "verdict", "excluded"]);
  const limit = nullableInteger(o.limit_concurrency);
  if (limit !== null && limit < 1) fail("invalid_number");
  return {
    provider: slug(o.provider),
    as_of_ms: integer(o.as_of_ms),
    limit_concurrency: limit,
    window: window(o.window),
    day: window(o.day),
    avg72: summaryBlock(o.avg72),
    today: today(o.today),
    verdict: verdict(o.verdict),
    excluded: excluded(o.excluded),
  };
}

export function decodeUsageConcurrency(raw: unknown): UsageConcurrencyResponse {
  const o = exact(record(raw), ["choices", "detail"]);
  const choices = rows(o.choices, MAX_CHOICES, choice);
  if (new Set(choices.map(item => item.provider)).size !== choices.length) fail("invalid_type");
  const decoded = o.detail === null ? null : detail(o.detail);
  if (decoded !== null && choices.length !== 0) fail("invalid_type");
  return { choices, detail: decoded };
}

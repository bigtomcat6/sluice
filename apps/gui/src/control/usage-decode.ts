import { DecodeError, decodeRoutingRequest, type DecodeReason } from "./api/decode";
import type {
  UsageBucket,
  UsageCoverage,
  UsageMetric,
  UsageMetrics,
  UsagePageQuery,
  UsageQuery,
  UsageRank,
  UsageRankMetrics,
  UsageRanking,
  UsageRequestPage,
  UsageRequestRow,
  UsageSelector,
  UsageSeries,
  UsageSummary,
  UsageTimeSelection,
  UsageTrendMetrics,
  UsageUnitView,
} from "./usage-types";

const encoder = new TextEncoder();
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/;
const IDENTITY = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const QUERY_IDENTITY = /^[0-9a-f]{64}$/;
const ERROR_CODE = /^[a-z0-9_]{1,64}$/;
const SESSION_HASH = /^[0-9a-f]{64}$/;
const INSTANT = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,9}))?Z$/;
const CUSTOM_INSTANT = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,3}))?(Z|[+-]\d{2}:\d{2})$/;
const HOUR_MS = 60 * 60 * 1000;
// Hour series stay at the original fourteen-day/337-bucket contract. A day
// series may cover the full 1000-day history window in one query.
const MAX_HOUR_SPAN_MS = 14 * 24 * HOUR_MS;
const MAX_DAY_SPAN_MS = 1000 * 24 * HOUR_MS;

function fail(reason: DecodeReason = "invalid_type"): never { throw new DecodeError(reason); }
function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
}
function own(o: Record<string, unknown>, key: string): unknown {
  if (!Object.hasOwn(o, key)) fail("missing_field");
  return o[key];
}
function exact(o: Record<string, unknown>, required: readonly string[], optional: readonly string[] = []): Record<string, unknown> {
  if (required.some(key => !Object.hasOwn(o, key)) || Object.keys(o).some(key => !required.includes(key) && !optional.includes(key))) fail();
  return o;
}
function text(value: unknown, max = 256): string {
  if (typeof value !== "string" || !value.isWellFormed() || CONTROL.test(value) || encoder.encode(value).length > max) fail();
  return value;
}
function nonEmptyText(value: unknown, max = 256): string {
  const valueText = text(value, max);
  if (!valueText) fail();
  return valueText;
}
function looseText(value: unknown, max: number): string {
  if (typeof value !== "string" || encoder.encode(value).byteLength > max || /[\u0000-\u001f\u007f-\u009f]/.test(value)) fail();
  return value;
}
function optionalText(o: Record<string, unknown>, key: string, max = 256): string | undefined {
  if (!Object.hasOwn(o, key)) return undefined;
  if (o[key] === null) fail();
  return text(o[key], max);
}
function enumeration<T extends string>(value: unknown, values: readonly T[]): T {
  if (typeof value !== "string" || !values.includes(value as T)) fail("invalid_enum");
  return value as T;
}
function safeInteger(value: unknown): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) fail("invalid_number");
  return value;
}
function nullableSafeInteger(value: unknown): number | null {
  return value === null ? null : safeInteger(value);
}
function nullableFiniteNumber(value: unknown): number | null {
  return value === null ? null : finiteNumber(value);
}
function nullableBool(value: unknown): boolean | null {
  if (value === null) return null;
  if (typeof value !== "boolean") fail();
  return value;
}
function finiteNumber(value: unknown): number {
  if (typeof value !== "number" || !Number.isFinite(value) || value < 0 || value > Number.MAX_SAFE_INTEGER) fail("invalid_number");
  return value;
}
function validDate(year: number, month: number, day: number): boolean {
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days;
}
function instant(value: unknown): string {
  if (typeof value !== "string" || value.length > 35) fail("invalid_timestamp");
  const match = INSTANT.exec(value);
  if (!match) fail("invalid_timestamp");
  if (!validDate(Number(match[1]), Number(match[2]), Number(match[3])) ||
    Number(match[4]) > 23 || Number(match[5]) > 59 || Number(match[6]) > 59) fail("invalid_timestamp");
  return value;
}
function customInstant(value: unknown): string {
  if (typeof value !== "string" || value.length > 64) fail("invalid_timestamp");
  const match = CUSTOM_INSTANT.exec(value);
  if (!match) fail("invalid_timestamp");
  const offset = match[8];
  if (offset !== "Z") {
    if (Number(offset.slice(1, 3)) > 23 || Number(offset.slice(4, 6)) > 59) fail("invalid_timestamp");
  }
  if (!validDate(Number(match[1]), Number(match[2]), Number(match[3])) ||
    Number(match[4]) > 23 || Number(match[5]) > 59 || Number(match[6]) > 59) fail("invalid_timestamp");
  return value;
}

const availability = (value: unknown) => enumeration(value, ["available", "partial", "empty", "unknown", "numeric_unavailable"] as const);
const evidenceSource = (value: unknown) => enumeration(value, ["observed", "response", "usage", "unknown"] as const);
const timeKind = (value: unknown) => enumeration(value, ["today", "7d", "14d", "custom"] as const);
const selectorMode = (value: unknown) => enumeration(value, ["all", "key", "unknown", "other"] as const);

function identity(value: unknown): string {
  const id = nonEmptyText(value, 64);
  if (!IDENTITY.test(id)) fail();
  return id;
}

function timeSelection(raw: unknown, bucket: "hour" | "day"): UsageTimeSelection {
  const o = exact(record(raw), ["kind", "timezone"], ["from", "to"]);
  const kind = timeKind(own(o, "kind"));
  const timezone = nonEmptyText(own(o, "timezone"), 255);
  if (timezone === "Local") fail();
  const from = optionalText(o, "from", 64);
  const to = optionalText(o, "to", 64);
  if (kind === "custom") {
    if (from === undefined || to === undefined) fail("missing_field");
    customInstant(from);
    customInstant(to);
    const fromTime = Date.parse(from), toTime = Date.parse(to);
    if (!Number.isFinite(fromTime) || !Number.isFinite(toTime) || fromTime >= toTime) fail("invalid_timestamp");
    // The half-open span limit follows Core's usageSpanLimit: hour keeps the
    // original fourteen days, day reaches the full 1000-day history window.
    if (toTime - fromTime > (bucket === "day" ? MAX_DAY_SPAN_MS : MAX_HOUR_SPAN_MS)) fail("invalid_number");
    return { kind, timezone, from, to };
  }
  if (from !== undefined || to !== undefined) fail();
  return { kind, timezone };
}

function selector(raw: unknown): UsageSelector {
  const o = exact(record(raw), ["mode"], ["key", "excluded"]);
  const mode = selectorMode(own(o, "mode"));
  let key: string | undefined;
  if (Object.hasOwn(o, "key")) key = identity(o.key);
  let excluded: string[] | undefined;
  if (Object.hasOwn(o, "excluded")) {
    if (!Array.isArray(o.excluded) || o.excluded.length > 20) fail("invalid_number");
    excluded = o.excluded.map(identity);
    if (new Set(excluded).size !== excluded.length) fail();
  }
  if (mode === "all" || mode === "unknown") {
    if (key !== undefined || (excluded !== undefined && excluded.length !== 0)) fail();
    return { mode };
  }
  if (mode === "key") {
    if (key === undefined || (excluded !== undefined && excluded.length !== 0)) fail();
    return { mode, key };
  }
  if (key !== undefined || excluded === undefined || excluded.length < 1) fail();
  return { mode, excluded: [...excluded].sort() };
}

export function decodeUsageQuery(raw: unknown): UsageQuery {
  const o = exact(record(raw), ["time", "endpoint", "provider", "model", "bucket", "sort"], ["status", "error_code", "session_hash"]);
  // The bucket decides whether a custom span is bounded by hour (14 days) or
  // by day (1000 days), so it is parsed before the time selection.
  const bucket = enumeration(own(o, "bucket"), ["hour", "day"] as const);
  const query: UsageQuery = {
    time: timeSelection(own(o, "time"), bucket),
    endpoint: selector(own(o, "endpoint")),
    provider: selector(own(o, "provider")),
    model: selector(own(o, "model")),
    bucket,
    sort: enumeration(own(o, "sort"), ["tokens", "dispatch"] as const),
  };
  if (Object.hasOwn(o, "status")) query.status = enumeration(o.status, ["inflight", "completed", "failed", "cancelled", "interrupted"] as const);
  if (Object.hasOwn(o, "error_code")) {
    if (o.error_code === null) fail();
    const code = text(o.error_code, 64);
    if (!ERROR_CODE.test(code)) fail();
    query.error_code = code;
  }
  if (Object.hasOwn(o, "session_hash")) {
    if (o.session_hash === null) fail();
    const hash = text(o.session_hash, 64);
    if (!SESSION_HASH.test(hash)) fail();
    query.session_hash = hash;
  }
  return query;
}

export function decodeUsagePageQuery(raw: unknown): UsagePageQuery {
  const o = exact(record(raw), ["query"], ["limit", "cursor"]);
  const page: UsagePageQuery = { query: decodeUsageQuery(own(o, "query")) };
  if (Object.hasOwn(o, "limit")) {
    if (o.limit === null) fail();
    const limit = safeInteger(o.limit);
    if (limit < 1 || limit > 100) fail("invalid_number");
    page.limit = limit;
  }
  if (Object.hasOwn(o, "cursor")) {
    if (o.cursor === null) fail();
    page.cursor = text(o.cursor, 2048);
  }
  return page;
}

function coverage(raw: unknown): UsageCoverage {
  const o = exact(record(raw), [
    "detail_retention_hours", "terminal_cap", "history_retention_days", "live", "completeness", "evidence",
    "detail_from_ms", "detail_to_ms",
  ]);
  // A pre-1000-day Core reports 400; the current one reports 1000. Accept and
  // preserve whichever value arrived instead of rewriting the observation.
  const historyDays = own(o, "history_retention_days");
  if (own(o, "detail_retention_hours") !== 72 || own(o, "terminal_cap") !== null ||
    (historyDays !== 400 && historyDays !== 1000) || typeof own(o, "live") !== "boolean") fail();
  const detailFrom = safeInteger(own(o, "detail_from_ms")), detailTo = safeInteger(own(o, "detail_to_ms"));
  if (detailTo < detailFrom) fail("invalid_number");
  return {
    detail_retention_hours: 72,
    terminal_cap: null,
    history_retention_days: historyDays,
    live: o.live as boolean,
    completeness: enumeration(own(o, "completeness"), ["complete", "incomplete", "unknown"] as const),
    evidence: text(own(o, "evidence"), 64),
    detail_from_ms: detailFrom,
    detail_to_ms: detailTo,
  };
}

// `exact` reads a per-request row, whose fields are never apportioned and stay
// integers. Aggregate summaries carry weighted base quantities, so their values
// and sample counts are finite non-negative numbers, including fractions.
function metric(raw: unknown, exactValue: boolean): UsageMetric {
  const o = exact(record(raw), ["value", "known_samples", "candidate_samples", "unknown_samples", "availability"]);
  const value = o.value === null ? null : exactValue ? safeInteger(o.value) : finiteNumber(o.value);
  const known = exactValue ? nullableSafeInteger(o.known_samples) : nullableFiniteNumber(o.known_samples);
  const candidate = exactValue ? nullableSafeInteger(o.candidate_samples) : nullableFiniteNumber(o.candidate_samples);
  const unknown = exactValue ? nullableSafeInteger(o.unknown_samples) : nullableFiniteNumber(o.unknown_samples);
  if (known !== null && candidate !== null && unknown !== null) {
    const tolerance = exactValue ? 0 : Math.max(1, candidate) * 1e-9;
    if (Math.abs(known + unknown - candidate) > tolerance) fail("invalid_number");
  }
  return { value, known_samples: known, candidate_samples: candidate, unknown_samples: unknown, availability: availability(o.availability) };
}

function metricField(o: Record<string, unknown>, key: string, exactValue: boolean): UsageMetric {
  return metric(own(o, key), exactValue);
}

const METRIC_KEYS = [
  "logical_requests", "completed", "failed", "cancelled", "interrupted", "inflight", "retry_succeeded", "retry_unknown",
  "dispatch_confirmed", "dispatch_false", "dispatch_unknown", "dispatch_coverage", "attempt_failed", "attempt_cancelled",
  "attempt_interrupted", "input", "output", "cached", "known_tokens", "input_output_coverage", "cache_rate", "logical_elapsed",
  "attempt_ttft", "throughput",
] as const;

function metrics(raw: unknown, exactValue = false): UsageMetrics {
  const o = exact(record(raw), METRIC_KEYS, ["answer_throughput"]);
  return {
    logical_requests: metricField(o, "logical_requests", exactValue),
    completed: metricField(o, "completed", exactValue),
    failed: metricField(o, "failed", exactValue),
    cancelled: metricField(o, "cancelled", exactValue),
    interrupted: metricField(o, "interrupted", exactValue),
    inflight: metricField(o, "inflight", exactValue),
    retry_succeeded: metricField(o, "retry_succeeded", exactValue),
    retry_unknown: metricField(o, "retry_unknown", exactValue),
    dispatch_confirmed: metricField(o, "dispatch_confirmed", exactValue),
    dispatch_false: metricField(o, "dispatch_false", exactValue),
    dispatch_unknown: metricField(o, "dispatch_unknown", exactValue),
    dispatch_coverage: metricField(o, "dispatch_coverage", false),
    attempt_failed: metricField(o, "attempt_failed", exactValue),
    attempt_cancelled: metricField(o, "attempt_cancelled", exactValue),
    attempt_interrupted: metricField(o, "attempt_interrupted", exactValue),
    input: metricField(o, "input", exactValue),
    output: metricField(o, "output", exactValue),
    cached: metricField(o, "cached", exactValue),
    known_tokens: metricField(o, "known_tokens", exactValue),
    input_output_coverage: metricField(o, "input_output_coverage", false),
    cache_rate: metricField(o, "cache_rate", false),
    logical_elapsed: metricField(o, "logical_elapsed", false),
    attempt_ttft: metricField(o, "attempt_ttft", false),
    throughput: metricField(o, "throughput", false),
    answer_throughput: Object.hasOwn(o, "answer_throughput") ? metricField(o, "answer_throughput", false) : {
      value: null, known_samples: null, candidate_samples: null, unknown_samples: null, availability: "unknown",
    },
  };
}

function trendMetrics(raw: unknown): UsageTrendMetrics {
  const o = exact(record(raw), ["logical_requests", "dispatch_confirmed", "dispatch_unknown", "counts_availability", "input", "output", "known_tokens"]);
  return {
    logical_requests: nullableFiniteNumber(o.logical_requests),
    dispatch_confirmed: nullableFiniteNumber(o.dispatch_confirmed),
    dispatch_unknown: nullableFiniteNumber(o.dispatch_unknown),
    counts_availability: availability(o.counts_availability),
    input: metric(o.input, false),
    output: metric(o.output, false),
    known_tokens: metric(o.known_tokens, false),
  };
}

function rankMetrics(raw: unknown): UsageRankMetrics {
  const o = exact(record(raw), ["logical_requests", "dispatch_confirmed", "dispatch_false", "dispatch_unknown", "counts_availability", "input", "output", "cached", "known_tokens"]);
  return {
    logical_requests: nullableFiniteNumber(o.logical_requests),
    dispatch_confirmed: nullableFiniteNumber(o.dispatch_confirmed),
    dispatch_false: nullableFiniteNumber(o.dispatch_false),
    dispatch_unknown: nullableFiniteNumber(o.dispatch_unknown),
    counts_availability: availability(o.counts_availability),
    input: metric(o.input, false),
    output: metric(o.output, false),
    cached: metric(o.cached, false),
    known_tokens: metric(o.known_tokens, false),
  };
}

function bucket(raw: unknown): UsageBucket {
  const o = exact(record(raw), ["from_ms", "to_ms", "label"]);
  const from = safeInteger(o.from_ms), to = safeInteger(o.to_ms);
  if (to <= from) fail("invalid_number");
  return { from_ms: from, to_ms: to, label: nonEmptyText(o.label, 64) };
}

function series(raw: unknown): UsageSeries {
  const o = exact(record(raw), ["bucket", "metrics", "approx"]);
  if (typeof o.approx !== "boolean") fail();
  return { bucket: bucket(o.bucket), metrics: trendMetrics(o.metrics), approx: o.approx };
}

function rank(raw: unknown): UsageRank {
  const o = exact(record(raw), ["selector", "metrics"]);
  return { selector: selector(o.selector), metrics: rankMetrics(o.metrics) };
}

function ranking(raw: unknown): UsageRanking {
  const o = exact(record(raw), ["items", "availability"]);
  if (!Array.isArray(o.items) || o.items.length > 22) fail("invalid_number");
  return { items: o.items.map(rank), availability: availability(o.availability) };
}

interface MetaFields {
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

function meta(o: Record<string, unknown>): MetaFields {
  const epoch = nonEmptyText(o.server_epoch, 64);
  const identityValue = text(o.query_identity, 64);
  if (!QUERY_IDENTITY.test(identityValue)) fail();
  return {
    server_epoch: epoch,
    query_identity: identityValue,
    resolved_from: instant(o.resolved_from),
    resolved_to: instant(o.resolved_to),
    timezone: nonEmptyText(o.timezone, 255),
    read_started: instant(o.read_started),
    read_finished: instant(o.read_finished),
    resolved_query: decodeUsageQuery(o.resolved_query),
    coverage: coverage(o.coverage),
  };
}

const META_KEYS = ["server_epoch", "query_identity", "resolved_from", "resolved_to", "timezone", "read_started", "read_finished", "resolved_query", "coverage"] as const;

function cacheMeta(raw: unknown): UsageSummary["cache"] {
  const o = exact(record(raw), ["timezone", "stats_version", "data_version"]);
  const timezone = nonEmptyText(own(o, "timezone"), 255);
  if (timezone === "Local" || own(o, "stats_version") !== 1) fail();
  return { timezone, stats_version: 1, data_version: looseText(own(o, "data_version"), 512) };
}

export function decodeUsageSummary(raw: unknown): UsageSummary {
  const o = exact(record(raw), [...META_KEYS, "metrics", "series", "providers", "models", "endpoints", "approx", "cache"]);
  const metadata = meta(o);
  const maxPoints = metadata.resolved_query.bucket === "day" ? 1002 : 337;
  if (!Array.isArray(o.series) || o.series.length > maxPoints || typeof o.approx !== "boolean") fail("invalid_number");
  return {
    ...metadata,
    metrics: metrics(o.metrics),
    series: o.series.map(series),
    providers: ranking(o.providers),
    models: ranking(o.models),
    endpoints: ranking(o.endpoints),
    approx: o.approx,
    cache: cacheMeta(o.cache),
  };
}

function unit(raw: unknown): UsageUnitView {
  const o = exact(record(raw), ["number", "provider", "model", "upstream_model", "dispatch_started", "evidence_source"]);
  return {
    number: nullableSafeInteger(o.number),
    provider: o.provider === null ? null : text(o.provider, 64),
    model: o.model === null ? null : text(o.model, 64),
    upstream_model: o.upstream_model === null ? null : text(o.upstream_model, 256),
    dispatch_started: nullableBool(o.dispatch_started),
    evidence_source: evidenceSource(o.evidence_source),
  };
}

function requestRow(raw: unknown): UsageRequestRow {
  const o = exact(record(raw), ["request", "matching_units", "metrics", "logical_elapsed_ms", "logical_elapsed_availability"]);
  // The list carries a bounded matching-unit preview; request detail keeps the
  // full attempt history. More than four preview units is a contract error.
  if (!Array.isArray(o.matching_units) || o.matching_units.length > 4) fail("invalid_number");
  return {
    request: decodeRoutingRequest(o.request),
    matching_units: o.matching_units.map(unit),
    metrics: metrics(o.metrics, true),
    logical_elapsed_ms: nullableSafeInteger(o.logical_elapsed_ms),
    logical_elapsed_availability: availability(o.logical_elapsed_availability),
  };
}

export function decodeUsagePage(raw: unknown): UsageRequestPage {
  const o = exact(record(raw), [...META_KEYS, "items", "next_cursor"]);
  if (!Array.isArray(o.items) || o.items.length > 100) fail("invalid_number");
  const cursor = o.next_cursor === null ? null : nonEmptyText(o.next_cursor, 2048);
  return { ...meta(o), items: o.items.map(requestRow), next_cursor: cursor };
}

export { metric as decodeUsageMetric, selector as decodeUsageSelector };

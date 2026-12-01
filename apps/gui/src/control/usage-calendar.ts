import { DecodeError } from "./api/decode";
import type { FetchSnapshotOptions } from "./api/client";
import { decodeUsageMetric, decodeUsageSelector } from "./usage-decode";
import { readUsageJSON } from "./usage-client";
import type {
  UsageCalendarFilters,
  UsageCalendarQuery,
  UsageCalendarSource,
  UsageMetric,
  UsageQuery,
  UsageSeries,
} from "./usage-types";

export const USAGE_CALENDAR_PATH = "/api/v3/usage/calendar";
export type { UsageCalendarFilters, UsageCalendarQuery, UsageCalendarSource };

export interface UsageCalendarDay {
  date: string;
  logical_requests: number | null;
  counts_availability: string;
  known_tokens: UsageMetric;
  coverage: "complete" | "partial" | "missing";
  filter_coverage: "complete" | "pruned";
  detail_state: "retained" | "partial" | "summary_only" | "none" | "unknown";
  drill: { from_ms: number; to_ms: number } | null;
  // A local day can cut through archived UTC half-hour buckets. Those
  // contributions are apportioned by overlap duration and are approximate.
  approx: boolean;
}

export interface UsageCalendar {
  server_epoch: string;
  query_identity: string;
  read_started: string;
  read_finished: string;
  resolved_query: UsageCalendarQuery;
  today: string;
  coverage_started: string;
  retention_days: 400 | 1000;
  max_filter_groups: null;
  days: UsageCalendarDay[];
  source: UsageCalendarSource;
  timezone: string | null;
  stats_version: 1;
  data_version: string;
}

function fail(): never { throw new DecodeError("invalid_type"); }
function object(v: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
  if (!v || typeof v !== "object" || Array.isArray(v)) fail();
  const o = v as Record<string, unknown>;
  if (required.some(k => !Object.hasOwn(o, k)) || Object.keys(o).some(k => !required.includes(k) && !optional.includes(k))) fail();
  return o;
}
function date(v: unknown): string {
  if (typeof v !== "string" || !/^\d{4}-\d{2}-\d{2}$/.test(v)) fail();
  const at = new Date(v + "T00:00:00Z");
  if (!Number.isFinite(at.getTime()) || at.toISOString().slice(0, 10) !== v) fail();
  return v;
}
function integer(v: unknown): number {
  if (typeof v !== "number" || !Number.isSafeInteger(v) || v < 0) fail();
  return v;
}
function weighted(v: unknown): number {
  if (typeof v !== "number" || !Number.isFinite(v) || v < 0) fail();
  return v;
}
function text(v: unknown, max = 256): string {
  if (typeof v !== "string" || !v || v.length > max || /[\u0000-\u001f\u007f]/.test(v)) fail();
  return v;
}
function looseText(v: unknown, max: number): string {
  if (typeof v !== "string" || v.length > max || /[\u0000-\u001f\u007f]/.test(v)) fail();
  return v;
}
function choice<T extends string>(v: unknown, choices: readonly T[]): T {
  if (typeof v !== "string" || !choices.includes(v as T)) fail();
  return v as T;
}

// Filters only: no time choice, timezone or source. The three are separate
// because the cache key is a filter/timezone pair, never a selected range.
export function decodeUsageCalendarFilters(v: unknown): UsageCalendarFilters {
  const o = object(v, ["endpoint", "provider", "model"], ["status", "error_code", "session_hash"]);
  const q: UsageCalendarFilters = {
    endpoint: decodeUsageSelector(o.endpoint),
    provider: decodeUsageSelector(o.provider),
    model: decodeUsageSelector(o.model),
  };
  if (Object.hasOwn(o, "status")) q.status = choice(o.status, ["inflight", "completed", "failed", "cancelled", "interrupted"] as const);
  if (Object.hasOwn(o, "error_code")) {
    if (o.error_code === null) fail();
    if (typeof o.error_code !== "string" || !/^[a-z0-9_]{1,64}$/.test(o.error_code)) fail();
    q.error_code = o.error_code;
  }
  if (Object.hasOwn(o, "session_hash")) {
    if (o.session_hash === null || typeof o.session_hash !== "string" || !/^[0-9a-f]{64}$/.test(o.session_hash)) fail();
    q.session_hash = o.session_hash;
  }
  return q;
}

export function decodeUsageCalendarQuery(v: unknown): UsageCalendarQuery {
  const o = object(
    v,
    ["timezone", "endpoint", "provider", "model"],
    ["status", "error_code", "session_hash", "source"],
  );
  const filters = decodeUsageCalendarFilters({
    endpoint: o.endpoint,
    provider: o.provider,
    model: o.model,
    ...(Object.hasOwn(o, "status") ? { status: o.status } : {}),
    ...(Object.hasOwn(o, "error_code") ? { error_code: o.error_code } : {}),
    ...(Object.hasOwn(o, "session_hash") ? { session_hash: o.session_hash } : {}),
  });
  const timezone = text(o.timezone, 255);
  if (timezone === "Local") fail();
  const query: UsageCalendarQuery = { timezone, ...filters };
  if (Object.hasOwn(o, "source")) query.source = choice(o.source, ["utc", "legacy"] as const);
  return query;
}

export function calendarFiltersOf(q: UsageQuery): UsageCalendarFilters {
  return decodeUsageCalendarFilters({
    endpoint: q.endpoint,
    provider: q.provider,
    model: q.model,
    ...(q.status ? { status: q.status } : {}),
    ...(q.error_code ? { error_code: q.error_code } : {}),
    ...(q.session_hash ? { session_hash: q.session_hash } : {}),
  });
}

export function calendarQueryOf(q: UsageQuery, source?: UsageCalendarSource): UsageCalendarQuery {
  const query: UsageCalendarQuery = { timezone: q.time.timezone, ...calendarFiltersOf(q) };
  if (source) query.source = source;
  return query;
}

export function decodeUsageCalendar(v: unknown): UsageCalendar {
  const o = object(v, [
    "server_epoch", "query_identity", "read_started", "read_finished", "resolved_query", "today",
    "coverage_started", "retention_days", "max_filter_groups", "days", "source", "timezone",
    "stats_version", "data_version",
  ]);
  // The calendar response still derives its 53-week UTC window from Core's
  // calendar retention. Accept the pre-1000-day 400 as well as 1000 and keep the
  // received value; only the fixed 371-day calendar length is enforced here.
  const retention = o.retention_days;
  if ((retention !== 400 && retention !== 1000) || o.max_filter_groups !== null || o.stats_version !== 1 ||
    !Array.isArray(o.days) || o.days.length < 1 || o.days.length > 371) fail();
  const source = choice(o.source, ["utc", "legacy"] as const);
  if (source === "legacy" && retention !== 400) fail();
  let timezone: string | null;
  if (o.timezone === null) timezone = null;
  else { timezone = text(o.timezone, 255); if (timezone === "Local") fail(); }
  if (source === "utc" ? timezone === null : timezone !== null) fail();
  const today = date(o.today), started = date(o.coverage_started);
  let previous = "";
  const days = o.days.map(raw => {
    const d = object(raw, [
      "date", "logical_requests", "counts_availability", "known_tokens", "coverage",
      "filter_coverage", "detail_state", "drill", "approx",
    ]);
    const day = date(d.date);
    if (day <= previous || day > today) fail();
    if (previous && Date.parse(day) - Date.parse(previous) !== 86400000) fail();
    previous = day;
    if (typeof d.approx !== "boolean") fail();
    let drill: UsageCalendarDay["drill"] = null;
    if (d.drill !== null) {
      const bounds = object(d.drill, ["from_ms", "to_ms"]);
      const from = integer(bounds.from_ms), to = integer(bounds.to_ms);
      if (to <= from || to - from > 26 * 3600000) fail();
      drill = { from_ms: from, to_ms: to };
    }
    return {
      date: day,
      logical_requests: d.logical_requests === null ? null : weighted(d.logical_requests),
      counts_availability: choice(d.counts_availability, ["available", "numeric_unavailable"] as const),
      known_tokens: decodeUsageMetric(d.known_tokens, false),
      coverage: choice(d.coverage, ["complete", "partial", "missing"] as const),
      filter_coverage: choice(d.filter_coverage, ["complete", "pruned"] as const),
      detail_state: choice(d.detail_state, ["retained", "partial", "summary_only", "none", "unknown"] as const),
      drill,
      approx: d.approx,
    } satisfies UsageCalendarDay;
  });
  if (days.at(-1)?.date !== today) fail();
  const resolved = decodeUsageCalendarQuery(o.resolved_query);
  const resolvedSource = resolved.source ?? (source === "utc" ? "utc" : undefined);
  if (resolvedSource !== undefined && resolvedSource !== source) fail();
  const id = text(o.query_identity);
  if (!/^[0-9a-f]{64}$/.test(id)) fail();
  const read_started = text(o.read_started), read_finished = text(o.read_finished);
  if (!Number.isFinite(Date.parse(read_started)) || !Number.isFinite(Date.parse(read_finished)) ||
    Date.parse(read_finished) < Date.parse(read_started)) fail();
  return {
    server_epoch: text(o.server_epoch),
    query_identity: id,
    read_started,
    read_finished,
    resolved_query: { ...resolved, source },
    today,
    coverage_started: started,
    retention_days: retention,
    max_filter_groups: null,
    days,
    source,
    timezone,
    stats_version: 1,
    data_version: looseText(o.data_version, 512),
  };
}

export async function readUsageCalendar(options: FetchSnapshotOptions, q: UsageCalendarQuery): Promise<UsageCalendar> {
  const query = decodeUsageCalendarQuery(q);
  return decodeUsageCalendar(await readUsageJSON(options, USAGE_CALENDAR_PATH, JSON.stringify(query)));
}

// Dates are already fixed by Core. UTC is only a layout coordinate here; a
// legacy day keeps its original local date and is never re-zoned.
export function calendarSeries(calendar: UsageCalendar): UsageSeries[] {
  return calendar.days.filter(day => day.coverage !== "missing").map(day => {
    const uncertain = day.filter_coverage === "pruned";
    const known_tokens = uncertain ? {
      ...day.known_tokens,
      value: day.known_tokens.value === 0 ? null : day.known_tokens.value,
      availability: day.known_tokens.availability === "numeric_unavailable"
        ? "numeric_unavailable" as const
        : day.known_tokens.value === 0 || day.known_tokens.value === null ? "unknown" as const : "partial" as const,
    } : day.known_tokens;
    const from = Date.parse(day.date + "T00:00:00Z");
    return {
      bucket: { from_ms: from, to_ms: from + 86400000, label: day.date },
      metrics: {
        logical_requests: uncertain && day.logical_requests === 0 ? null : day.logical_requests,
        counts_availability: day.counts_availability === "numeric_unavailable" ? "numeric_unavailable" : "available",
        dispatch_confirmed: 0,
        dispatch_unknown: 0,
        input: known_tokens,
        output: { value: 0, known_samples: 0, candidate_samples: 0, unknown_samples: 0, availability: "empty" },
        known_tokens,
      },
      approx: day.approx,
    };
  });
}

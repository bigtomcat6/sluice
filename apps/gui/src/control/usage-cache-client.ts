import { DecodeError } from "./api/decode";
import type { FetchSnapshotOptions } from "./api/client";
import { decodeUsageCalendarFilters } from "./usage-calendar";
import { readUsageJSON } from "./usage-client";
import { USAGE_CACHE_PATH, type UsageCalendarFilters } from "./usage-types";

export type UsageCacheAction = "read" | "prepare" | "rebuild" | "retry";
export type UsageCacheState = "missing" | "running" | "ready" | "failed" | "timezone_mismatch";
export type UsageCacheRangeKey = "today" | "7d" | "14d" | "custom";
export type UsageCacheRangeState = "pending" | "running" | "ready" | "failed";
export type UsageCacheDayState = "pending" | "running" | "ready" | "failed";
export type UsageStorageState = "within_budget" | "over_budget" | "unavailable";

export const USAGE_CACHE_RANGES: readonly UsageCacheRangeKey[] = ["today", "7d", "14d", "custom"];
export const USAGE_CACHE_BUDGET_BYTES = 1_073_741_824;
const MAX_REQUEST_BYTES = 8 * 1024;
// 1000 days of history plus the 371-day prewarm window can report at most 1373
// distinct local days; the selected custom interval is never padded.
const MAX_DAYS = 1373;
const MAX_RANGE_MS = 1000 * 24 * 60 * 60 * 1000;
const encoder = new TextEncoder();
const INSTANT = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,3}))?(Z|[+-]\d{2}:\d{2})$/;

export interface UsageCacheRange {
  from: string;
  to: string;
}

export interface UsageCacheRequest {
  filters: UsageCalendarFilters;
  timezone: string;
  action: UsageCacheAction;
  generation?: string;
  range?: UsageCacheRange;
}

export interface UsageCacheDay {
  date: string;
  state: UsageCacheDayState;
  data_version: string | null;
}

export interface UsageCacheProgress {
  completed_units: number;
  total_units: number;
}

export interface UsageCacheStorage {
  budget_bytes: typeof USAGE_CACHE_BUDGET_BYTES;
  used_bytes: number | null;
  recent_bytes?: number;
  compressed_bytes?: number;
  unknown_bytes?: number;
  state: UsageStorageState;
}

export interface UsageCacheStatus {
  server_epoch: string;
  cache_key: string;
  generation: string | null;
  stats_version: 1;
  cache_timezone: string | null;
  current_timezone: string;
  state: UsageCacheState;
  days: UsageCacheDay[];
  ranges: Record<UsageCacheRangeKey, UsageCacheRangeState>;
  progress?: UsageCacheProgress;
  storage: UsageCacheStorage;
}

function fail(): never { throw new DecodeError("invalid_type"); }
function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== "object" || Array.isArray(value)) fail();
  return value as Record<string, unknown>;
}
function exact(o: Record<string, unknown>, required: readonly string[], optional: readonly string[] = []): Record<string, unknown> {
  if (required.some(key => !Object.hasOwn(o, key)) || Object.keys(o).some(key => !required.includes(key) && !optional.includes(key))) fail();
  return o;
}
function text(value: unknown, max = 256): string {
  if (typeof value !== "string" || !value || !value.isWellFormed() ||
    /[\u0000-\u001f\u007f-\u009f]/.test(value) || encoder.encode(value).byteLength > max) fail();
  return value;
}
function optionalText(value: unknown, max = 256): string | undefined {
  if (value === undefined) return undefined;
  return text(value, max);
}
function timezone(value: unknown): string {
  const zone = text(value, 255);
  if (zone === "Local") fail();
  return zone;
}
function choice<T extends string>(value: unknown, values: readonly T[]): T {
  if (typeof value !== "string" || !values.includes(value as T)) fail();
  return value as T;
}
function integer(value: unknown): number {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < 0) fail();
  return value;
}
function date(value: unknown): string {
  if (typeof value !== "string" || !/^\d{4}-\d{2}-\d{2}$/.test(value)) fail();
  const at = new Date(value + "T00:00:00Z");
  if (!Number.isFinite(at.getTime()) || at.toISOString().slice(0, 10) !== value) fail();
  return value;
}
function customInstant(value: unknown): string {
  if (typeof value !== "string" || value.length > 64) fail();
  const match = INSTANT.exec(value);
  if (!match) fail();
  const year = Number(match[1]), month = Number(match[2]), day = Number(match[3]);
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  if (month < 1 || month > 12 || day < 1 || day > days || Number(match[4]) > 23 ||
    Number(match[5]) > 59 || Number(match[6]) > 59) fail();
  const offset = match[8]!;
  if (offset !== "Z" && (Number(offset.slice(1, 3)) > 23 || Number(offset.slice(4, 6)) > 59)) fail();
  return value;
}
function range(raw: unknown): UsageCacheRange {
  const o = exact(record(raw), ["from", "to"]);
  const from = customInstant(o.from), to = customInstant(o.to);
  const start = Date.parse(from), end = Date.parse(to);
  if (!Number.isFinite(start) || !Number.isFinite(end) || start >= end || end - start > MAX_RANGE_MS) fail();
  return { from, to };
}

export function decodeUsageCacheRequest(raw: unknown): UsageCacheRequest {
  const o = exact(record(raw), ["filters", "timezone", "action"], ["generation", "range"]);
  const action = choice(o.action, ["read", "prepare", "rebuild", "retry"] as const);
  const request: UsageCacheRequest = {
    filters: decodeUsageCalendarFilters(o.filters),
    timezone: timezone(o.timezone),
    action,
  };
  const generation = optionalText(o.generation, 128);
  if (generation !== undefined) request.generation = generation;
  if (action === "retry" && generation === undefined) fail();
  if (Object.hasOwn(o, "range")) {
    if (action !== "read" && action !== "prepare") fail();
    request.range = range(o.range);
  }
  return request;
}

function ranges(raw: unknown): UsageCacheStatus["ranges"] {
  const o = exact(record(raw), USAGE_CACHE_RANGES);
  return {
    today: choice(o.today, ["pending", "running", "ready", "failed"] as const),
    "7d": choice(o["7d"], ["pending", "running", "ready", "failed"] as const),
    "14d": choice(o["14d"], ["pending", "running", "ready", "failed"] as const),
    custom: choice(o.custom, ["pending", "running", "ready", "failed"] as const),
  };
}

function looseText(value: unknown, max: number): string {
  if (typeof value !== "string" || value.length > max || /[\u0000-\u001f\u007f-\u009f]/.test(value)) fail();
  return value;
}
function days(raw: unknown): UsageCacheDay[] {
  if (!Array.isArray(raw) || raw.length > MAX_DAYS) fail();
  let previous = "";
  return raw.map(value => {
    const o = exact(record(value), ["date", "state", "data_version"]);
    const day = date(o.date);
    if (day <= previous) fail();
    previous = day;
    return {
      date: day,
      state: choice(o.state, ["pending", "running", "ready", "failed"] as const),
      data_version: o.data_version === null ? null : looseText(o.data_version, 512),
    };
  });
}

const STORAGE_BYTES = ["recent_bytes", "compressed_bytes", "unknown_bytes"] as const;

function progress(raw: unknown): UsageCacheProgress {
  const o = exact(record(raw), ["completed_units", "total_units"]);
  const completed_units = integer(o.completed_units), total_units = integer(o.total_units);
  // Absence, not zero, is how an unavailable measurement is reported.
  if (total_units === 0 || completed_units > total_units) fail();
  return { completed_units, total_units };
}

function storage(raw: unknown): UsageCacheStorage {
  const o = exact(record(raw), ["budget_bytes", "used_bytes", "state"], STORAGE_BYTES);
  if (o.budget_bytes !== USAGE_CACHE_BUDGET_BYTES) fail();
  const used = o.used_bytes === null ? null : integer(o.used_bytes);
  const present = STORAGE_BYTES.filter(key => Object.hasOwn(o, key));
  if (present.length !== 0 && present.length !== STORAGE_BYTES.length) fail();
  const result: UsageCacheStorage = {
    budget_bytes: USAGE_CACHE_BUDGET_BYTES,
    used_bytes: used,
    state: choice(o.state, ["within_budget", "over_budget", "unavailable"] as const),
  };
  if (present.length === STORAGE_BYTES.length) {
    const recent_bytes = integer(o.recent_bytes), compressed_bytes = integer(o.compressed_bytes), unknown_bytes = integer(o.unknown_bytes);
    if (used === null || recent_bytes + compressed_bytes + unknown_bytes !== used) fail();
    result.recent_bytes = recent_bytes;
    result.compressed_bytes = compressed_bytes;
    result.unknown_bytes = unknown_bytes;
  }
  return result;
}

export function decodeUsageCacheStatus(raw: unknown): UsageCacheStatus {
  const o = exact(record(raw), [
    "server_epoch", "cache_key", "generation", "stats_version", "cache_timezone", "current_timezone",
    "state", "days", "ranges", "storage",
  ], ["progress"]);
  if (o.stats_version !== 1) fail();
  const status: UsageCacheStatus = {
    server_epoch: text(o.server_epoch, 64),
    cache_key: text(o.cache_key, 128),
    generation: o.generation === null ? null : text(o.generation, 128),
    stats_version: 1,
    cache_timezone: o.cache_timezone === null ? null : timezone(o.cache_timezone),
    current_timezone: timezone(o.current_timezone),
    state: choice(o.state, ["missing", "running", "ready", "failed", "timezone_mismatch"] as const),
    days: days(o.days),
    ranges: ranges(o.ranges),
    storage: storage(o.storage),
  };
  // An explicit null is not a synonym for absence.
  if (Object.hasOwn(o, "progress")) status.progress = progress(o.progress);
  return status;
}

export async function readUsageCache(options: FetchSnapshotOptions, request: UsageCacheRequest): Promise<UsageCacheStatus> {
  const normalized = decodeUsageCacheRequest(request);
  const body = JSON.stringify(normalized);
  if (encoder.encode(body).byteLength > MAX_REQUEST_BYTES) throw new DecodeError("invalid_type");
  return decodeUsageCacheStatus(await readUsageJSON(options, USAGE_CACHE_PATH, body));
}

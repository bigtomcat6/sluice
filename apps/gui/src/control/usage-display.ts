import type {
  UsageAvailability, UsageBucket, UsageBucketSize, UsageCoverage, UsageMetric, UsageMetrics,
  UsageSelector, UsageSeries, UsageTimeSelection,
} from "./usage-types";

export type UsageValueKind = "count" | "tokens" | "ratio" | "duration" | "throughput" | "number";

export function usageAvailabilityLabel(value: UsageAvailability): string {
  return value === "available" ? "可用"
    : value === "partial" ? "部分已知"
    : value === "empty" ? "无样本"
    : value === "numeric_unavailable" ? "数值不可用"
    : "未知";
}

export function usageAvailabilityShort(value: UsageAvailability | null | undefined): string {
  if (value === "empty") return "无样本";
  if (value === "numeric_unavailable") return "数值不可用";
  if (value === "partial") return "部分未知";
  return "未知";
}

// Aggregate counts and tokens keep fractional weights until this display
// boundary. Rounding the final label never feeds a rounded day back into a
// week total, and two independently rounded labels need not add up exactly.
export function formatUsageCount(value: number | null, availability: UsageAvailability = "available"): string {
  if (value === null) return availability === "partial" ? "部分未知" : usageAvailabilityShort(availability);
  return String(Math.round(value));
}

function formatSampleCount(value: number): string {
  return Number.isInteger(value) ? String(value) : value.toFixed(1).replace(/\.0$/, "");
}

export function formatUsagePercent(value: number | null): string {
  return value === null ? "未知" : `${(value * 100).toFixed(1)}%`;
}

export function formatUsageDuration(value: number | null): string {
  if (value === null) return "未知";
  if (value < 1000) return `${Math.round(value)} ms`;
  return `${(value / 1000).toFixed(value % 1000 === 0 ? 0 : 1)} 秒`;
}

export function formatUsageThroughput(value: number | null): string {
  return value === null ? "未知" : `${value.toFixed(1)} tok/s`;
}

// The trial answer metric is additive and optional in the shared contract: an
// older Core omits answer_throughput entirely, which is unsupported, not zero.
export function answerThroughputMetric(metrics: UsageMetrics | null | undefined): UsageMetric | null {
  if (!metrics) return null;
  const raw = (metrics as UsageMetrics & { answer_throughput?: UsageMetric | null }).answer_throughput;
  return raw === undefined || raw === null ? null : raw;
}

export function formatAnswerThroughput(metric: UsageMetric | null): string {
  if (!metric) return "—";
  if (metric.availability === "empty") return "无样本";
  if (metric.availability === "numeric_unavailable") return "数值不可用";
  if (metric.value === null) return "—";
  return metric.availability === "partial" ? `${formatUsageThroughput(metric.value)}（部分）` : formatUsageThroughput(metric.value);
}

export function answerThroughputSamples(metric: UsageMetric | null): string {
  return metric ? usageMetricSampleText(metric) : "回答文本 TPS 未提供（旧 Core 报文没有该字段）";
}

function valueText(value: number, kind: UsageValueKind): string {
  if (kind === "ratio") return `${(value * 100).toFixed(1)}%`;
  if (kind === "duration") return formatUsageDuration(value);
  if (kind === "throughput") return formatUsageThroughput(value);
  if (kind === "count" || kind === "tokens") return String(Math.round(value));
  return String(Math.round(value));
}

export function formatUsageMetric(value: UsageMetric, kind: UsageValueKind): string {
  if (value.value === null) {
    if (value.availability === "empty") return "无样本";
    if (value.availability === "numeric_unavailable") return "数值不可用";
    if (value.availability === "partial") return "部分未知";
    return "未知";
  }
  const text = valueText(value.value, kind);
  return value.availability === "partial" ? `${text}（部分）` : text;
}

export function usageMetricSampleText(value: UsageMetric): string {
  if (value.known_samples === null || value.candidate_samples === null) return "样本未知";
  const unknown = value.unknown_samples ?? 0;
  if (value.candidate_samples === 0) return "无候选样本";
  const known = formatSampleCount(value.known_samples), candidate = formatSampleCount(value.candidate_samples);
  return unknown > 0 ? `已知样本 ${known}/${candidate}，未知 ${formatSampleCount(unknown)}` : `已知样本 ${known}/${candidate}`;
}

// Availability and sample eligibility stay together so a safe value is never
// presented as if every candidate field had been known.
export function usageMetricEligibilityText(value: UsageMetric): string {
  return `${usageAvailabilityLabel(value.availability)}；${usageMetricSampleText(value)}`;
}

export function usageSelectorLabel(selector: UsageSelector): string {
  if (selector.mode === "all") return "全部";
  if (selector.mode === "unknown") return "未知";
  if (selector.mode === "other") return "其他";
  return selector.key ?? "未知";
}

export function usageSelectorValue(selector: UsageSelector): string {
  return selector.mode === "key" ? `key:${selector.key ?? ""}` : selector.mode;
}

export function usageSelectorFromValue(value: string, current: UsageSelector): UsageSelector {
  if (value === "all" || value === "unknown") return { mode: value };
  if (value.startsWith("key:") && value.length > 4) return { mode: "key", key: value.slice(4) };
  return current;
}

export function usageSelectorTitle(selector: UsageSelector): string {
  if (selector.mode === "other") return `排除：${(selector.excluded ?? []).join("、") || "无"}`;
  if (selector.mode === "unknown") return "没有可识别 AI 服务、模型或路由的记录";
  if (selector.mode === "key") return selector.key ?? "";
  return "不限制该维度";
}

export function usageOffsetLabel(offset: string): string {
  return offset === "Z" ? "UTC+00:00" : `UTC${offset}`;
}

export function usageOffsetFromInstant(value: string): string {
  const match = /(Z|[+-]\d{2}:\d{2})$/.exec(value);
  return match?.[1] === "Z" ? "+00:00" : match?.[1] ?? "+00:00";
}

function pad(value: number, length = 2): string {
  return String(value).padStart(length, "0");
}

function validLocal(value: string): boolean {
  const match = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(value);
  if (!match) return false;
  const year = Number(match[1]), month = Number(match[2]), day = Number(match[3]), hour = Number(match[4]), minute = Number(match[5]);
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
  const days = month === 2 ? (leap ? 29 : 28) : [4, 6, 9, 11].includes(month) ? 30 : 31;
  return month >= 1 && month <= 12 && day >= 1 && day <= days && hour <= 23 && minute <= 59;
}

function zonedParts(ms: number, timezone: string): { local: string; offset: string } | null {
  try {
    const parts = new Intl.DateTimeFormat("en-US", {
      timeZone: timezone, year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit",
      second: "2-digit", hourCycle: "h23", timeZoneName: "longOffset",
    }).formatToParts(new Date(ms));
    const value = (type: string) => parts.find(part => part.type === type)?.value ?? "";
    const local = `${value("year")}-${value("month")}-${value("day")}T${value("hour")}:${value("minute")}`;
    const zone = value("timeZoneName");
    if (zone === "GMT" || zone === "UTC") return { local, offset: "+00:00" };
    const match = /^GMT([+-])(\d{1,2})(?::(\d{2}))?$/.exec(zone);
    if (!match) return null;
    return { local, offset: `${match[1]}${pad(Number(match[2]))}:${match[3] ?? "00"}` };
  } catch {
    return null;
  }
}

export function usageLocalInputInZone(ms: number, timezone: string): string {
  const parts = zonedParts(ms, timezone);
  if (parts) return parts.local;
  const date = new Date(ms);
  return `${date.getUTCFullYear()}-${pad(date.getUTCMonth() + 1)}-${pad(date.getUTCDate())}T${pad(date.getUTCHours())}:${pad(date.getUTCMinutes())}`;
}

export function usageInstantInZone(ms: number, timezone: string): string {
  const parts = zonedParts(ms, timezone);
  if (parts) return `${parts.local}:${pad(new Date(ms).getUTCSeconds())}.${pad(new Date(ms).getUTCMilliseconds(), 3)}${parts.offset}`;
  return new Date(ms).toISOString();
}

export function usageInstantFromLocal(local: string, offset: string): string | null {
  if (!validLocal(local) || !/^[+-]\d{2}:\d{2}$/.test(offset)) return null;
  const value = Date.parse(`${local}:00.000${offset}`);
  if (!Number.isFinite(value)) return null;
  return `${local}:00.000${offset}`;
}

// A repeated local hour yields two valid offsets; a missing hour yields none.
export function usageOffsetOptions(local: string, timezone: string): { value: string; label: string }[] {
  if (!validLocal(local)) return [];
  const found: { value: string; label: string }[] = [];
  for (let minutes = -12 * 60; minutes <= 14 * 60; minutes += 15) {
    const sign = minutes < 0 ? "-" : "+", absolute = Math.abs(minutes);
    const offset = `${sign}${pad(Math.floor(absolute / 60))}:${pad(absolute % 60)}`;
    const instant = usageInstantFromLocal(local, offset);
    if (instant === null) continue;
    if (usageLocalInputInZone(Date.parse(instant), timezone) !== local) continue;
    if (!found.some(item => item.value === offset)) found.push({ value: offset, label: usageOffsetLabel(offset) });
  }
  return found;
}

export function usageTimeRangeText(from: string | null | undefined, to: string | null | undefined): string {
  return `${from ?? "未知"} → ${to ?? "未知"}`;
}

// Compact number for headline values: rounded at this final display boundary,
// then one decimal once scaled. Weighted inputs stay fractional until now.
export function formatUsageCompact(value: number): string {
  const absolute = Math.abs(value);
  const scaled = (divisor: number, unit: string) => `${(value / divisor).toFixed(1).replace(/\.0$/, "")}${unit}`;
  if (absolute >= 1e9) return scaled(1e9, "B");
  if (absolute >= 1e6) return scaled(1e6, "M");
  if (absolute >= 1e3) return scaled(1e3, "K");
  return String(Math.round(value));
}

export function formatUsagePercentShort(value: number): string {
  return `${(value * 100).toFixed(1).replace(/\.0$/, "")}%`;
}

export function formatUsageBytes(value: number): string {
  if (value >= 1024 * 1024) return `${(value / (1024 * 1024)).toFixed(1)} MB`;
  if (value >= 1024) return `${(value / 1024).toFixed(1)} KB`;
  return `${value} 字节`;
}

export function formatUsageRows(value: number): string {
  return value.toLocaleString("en-US");
}

// Every non-numeric availability keeps its own word; none of them reads as 0.
function headlineValue(metric: UsageMetric, format: (value: number) => string): string {
  if (metric.value !== null) return format(metric.value);
  if (metric.availability === "empty") return "无样本";
  if (metric.availability === "numeric_unavailable") return "数值不可用";
  return "未知";
}

export function usageCompactMetric(metric: UsageMetric): string {
  return headlineValue(metric, formatUsageCompact);
}

// completed / (completed + failed + interrupted). Cancelled and inflight are
// excluded because neither says whether the service failed. A status filter
// narrows the population, so the ratio would carry no meaning there.
export function usageSuccessRate(metrics: UsageMetrics, statusFiltered: boolean): string {
  if (statusFiltered) return "不适用";
  const parts = [metrics.completed, metrics.failed, metrics.interrupted];
  if (parts.some(part => part.availability !== "available" && part.availability !== "empty")) return "未知";
  if (parts.some(part => part.availability === "available" && part.value === null)) return "未知";
  const completed = metrics.completed.value ?? 0;
  const denominator = completed + (metrics.failed.value ?? 0) + (metrics.interrupted.value ?? 0);
  return denominator === 0 ? "无样本" : formatUsagePercentShort(completed / denominator);
}

export interface UsageHeadline {
  key: "requests" | "tokens" | "cache" | "success" | "speed";
  label: string;
  value: string;
  detail: string;
  title: string;
}

export function usageHeadlines(metrics: UsageMetrics, statusFiltered: boolean): UsageHeadline[] {
  const tokens = metrics.known_tokens, cache = metrics.cache_rate;
  const tokensPartial = tokens.availability === "partial";
  const retry = usageCompactMetric(metrics.retry_succeeded);
  const retryUnknown = metrics.retry_unknown.value ?? 0;
  return [
    {
      key: "requests", label: metrics.logical_requests.availability === "partial" ? "请求（部分）" : "请求",
      value: usageCompactMetric(metrics.logical_requests), detail: "",
      title: `按整次请求计数。${usageMetricSampleText(metrics.logical_requests)}`,
    },
    {
      key: "tokens", label: tokensPartial ? "已知 Token" : "Token", value: usageCompactMetric(tokens),
      detail: tokensPartial ? `${tokens.unknown_samples === null ? "部分" : Math.round(tokens.unknown_samples)} 条用量未知` : tokens.value === null ? "" : `输入 ${usageCompactMetric(metrics.input)} · 输出 ${usageCompactMetric(metrics.output)}`,
      title: `输入含缓存，缓存不重复加总。${usageMetricSampleText(tokens)}`,
    },
    {
      key: "cache", label: "缓存命中", value: headlineValue(cache, formatUsagePercentShort),
      detail: metrics.cached.value === null ? "" : `${usageCompactMetric(metrics.cached)} 已缓存${cache.availability === "partial" ? " · 部分样本" : ""}`,
      title: `缓存合计 ÷ 输入合计。${usageMetricSampleText(cache)}`,
    },
    {
      key: "success", label: "成功率", value: usageSuccessRate(metrics, statusFiltered),
      detail: `重试救回 ${retry}${retryUnknown > 0 ? ` · 另有 ${retryUnknown} 未知` : ""}`,
      title: "完成 ÷（完成 + 失败 + 中断），不计进行中和已取消。",
    },
    {
      key: "speed", label: "速度", value: headlineValue(metrics.throughput, value => `${Math.round(value)} tok/s`),
      detail: metrics.attempt_ttft.value === null ? "" : `首字 ${formatUsageDuration(metrics.attempt_ttft.value)}`,
      title: `记录口径，只算合格样本。速度：${usageMetricSampleText(metrics.throughput)}；首字：${usageMetricSampleText(metrics.attempt_ttft)}`,
    },
  ];
}

export function usageAutoBucket(time: UsageTimeSelection): UsageBucketSize {
  if (time.kind === "today") return "hour";
  if (time.kind !== "custom" || !time.from || !time.to) return "day";
  return Date.parse(time.to) - Date.parse(time.from) <= 48 * 60 * 60 * 1000 ? "hour" : "day";
}

function zoneFormat(ms: number, timezone: string, options: Intl.DateTimeFormatOptions): string {
  try {
    return new Intl.DateTimeFormat("zh-CN", { timeZone: timezone, hourCycle: "h23", ...options }).format(new Date(ms));
  } catch {
    return new Intl.DateTimeFormat("zh-CN", { timeZone: "UTC", hourCycle: "h23", ...options }).format(new Date(ms));
  }
}

export function usageClock(ms: number, timezone: string): string {
  return zoneFormat(ms, timezone, { hour: "2-digit", minute: "2-digit" });
}

export function usageDateClock(ms: number, timezone: string): string {
  return `${zoneFormat(ms, timezone, { month: "numeric", day: "numeric" })} ${usageClock(ms, timezone)}`;
}

function usageDayKey(ms: number, timezone: string): string {
  return zoneFormat(ms, timezone, { year: "numeric", month: "numeric", day: "numeric" });
}

export function usageSameDay(from: number, to: number, timezone: string): boolean {
  return usageDayKey(from, timezone) === usageDayKey(to, timezone);
}

// Apportioning is not a lossy estimate of the total inside a half-hour bucket:
// only the split across a local boundary is assumed to be uniform. Keep the
// wording separate from unknown/incomplete evidence.
export function usageApproxNote(approx: boolean): string {
  return approx
    ? "含近似分摊：被本地边界切开的半小时统计桶按重叠时长计入，总量守恒，但不是逐请求的精确发生时间。"
    : "";
}

export function usageOverlapsDetail(fromMs: number, toMs: number, coverage: UsageCoverage | null | undefined): boolean {
  return !!coverage && Number.isFinite(fromMs) && Number.isFinite(toMs) &&
    fromMs < coverage.detail_to_ms && toMs > coverage.detail_from_ms;
}

// A request export must be fully inside the retained detail window. A merely
// overlapping wider range would silently clip older rows, so it is not offered.
export function usageWithinDetail(fromMs: number, toMs: number, coverage: UsageCoverage | null | undefined): boolean {
  return !!coverage && Number.isFinite(fromMs) && Number.isFinite(toMs) &&
    fromMs >= coverage.detail_from_ms && toMs <= coverage.detail_to_ms;
}

export function usageDetailRetentionText(coverage: UsageCoverage): string {
  if (coverage.detail_to_ms <= coverage.detail_from_ms) return "当前没有可查询的逐请求明细；更早只有历史统计。";
  return `逐请求明细只覆盖最近 ${coverage.detail_retention_hours} 小时；${coverage.history_retention_days} 天历史中更早的部分只有统计，不能列出或导出逐请求。`;
}

export function usageDetailWindowText(coverage: UsageCoverage, timezone: string): string {
  if (coverage.detail_to_ms <= coverage.detail_from_ms) return "逐请求明细范围：空";
  const start = usageDateClock(coverage.detail_from_ms, timezone);
  const end = usageDateClock(coverage.detail_to_ms, timezone);
  return `逐请求明细范围：${start} – ${end}（${timezone}）`;
}

export interface UsageCacheProgressView {
  completedUnits: number;
  totalUnits: number;
  ratio: number;
  percent: number;
}

// Optional measured progress arrives only when Core can prove every unit. The
// ring is indeterminate for absent or invalid details rather than inventing a
// percentage from day or range counts.
export function usageCacheProgressView(status: unknown): UsageCacheProgressView | null {
  if (status === null || typeof status !== "object") return null;
  const progress = (status as { progress?: unknown }).progress;
  if (progress === null || typeof progress !== "object") return null;
  const { completed_units: completed, total_units: total } = progress as { completed_units?: unknown; total_units?: unknown };
  if (typeof completed !== "number" || typeof total !== "number" || !Number.isSafeInteger(completed) ||
    !Number.isSafeInteger(total) || completed < 0 || completed > total || total <= 0) return null;
  const ratio = completed / total;
  const percent = completed === total ? 100 : Math.min(99, Math.round(ratio * 100));
  return { completedUnits: completed, totalUnits: total, ratio, percent };
}

export interface UsageStorageSummaryInput {
  budget_bytes: number;
  used_bytes: number | null;
  state: string;
  recent_bytes?: number | null;
  compressed_bytes?: number | null;
  unknown_bytes?: number | null;
}

export type UsageStorageRowKey = "recent" | "compressed" | "unknown";

export interface UsageStorageSummary {
  label: string;
  rows: { key: UsageStorageRowKey; label: string; bytes: number | null; text: string }[];
  total: string;
  note: string;
  overBudget: boolean;
}

function usageStorageBytes(value: number | null | undefined): number | null {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null;
}

// Storage amounts are shown at MB granularity (and the budget at GB), so a
// nonzero amount never looks like a fake zero and the summary stays comparable.
function usageStorageMB(value: number): string {
  if (value === 0) return "0 MB";
  if (value < 0.1 * 1024 * 1024) return "<0.1 MB";
  return `${(value / (1024 * 1024)).toFixed(1)} MB`;
}

function usageStorageBudget(value: number): string {
  const gb = value / (1024 * 1024 * 1024);
  return gb >= 1 ? `${Number.isInteger(gb) ? gb : gb.toFixed(1)} GB` : usageStorageMB(value);
}

// Detailed attribution is optional and may be computed after the cache itself
// reports ready. Callers use this to ask for one bounded follow-up read without
// treating an older Core's permanently absent fields as a reason to poll.
export function usageStorageSplitKnown(storage: unknown): boolean {
  if (storage === null || typeof storage !== "object") return false;
  const value = storage as { recent_bytes?: unknown; compressed_bytes?: unknown; unknown_bytes?: unknown };
  return usageStorageBytes(value.recent_bytes as number | null | undefined) !== null &&
    usageStorageBytes(value.compressed_bytes as number | null | undefined) !== null &&
    usageStorageBytes(value.unknown_bytes as number | null | undefined) !== null;
}

// The visible line stays a single data-occupancy amount. Honest detail and the
// soft-budget/unavailable note live in the hover/focus tooltip; absent bytes
// stay an em dash instead of becoming a fake zero.
export function usageStorageSummary(storage: UsageStorageSummaryInput | null): UsageStorageSummary | null {
  if (!storage) return null;
  const unavailable = storage.state === "unavailable";
  const used = unavailable ? null : usageStorageBytes(storage.used_bytes);
  const rows = ([
    ["recent", "72小时内", storage.recent_bytes],
    ["compressed", "已压缩", storage.compressed_bytes],
    ["unknown", "未知", storage.unknown_bytes],
  ] as const).map(([key, label, value]) => {
    const bytes = unavailable ? null : usageStorageBytes(value);
    return { key, label, bytes, text: bytes === null ? "—" : usageStorageMB(bytes) };
  });
  const splitKnown = usageStorageSplitKnown(storage);
  const notes: string[] = [];
  if (unavailable) notes.push("存储占用暂不可读，不影响已保留的统计与筛选。");
  else {
    if (storage.state === "over_budget") notes.push("已超过软预算；完整证据和筛选仍优先保留，只淘汰可重建的非活跃缓存。");
    // The backend may still be measuring this attribution, and an older Core
    // omits it permanently. Keep the total authoritative and never zero-fill
    // the absent categories.
    if (!splitKnown) notes.push("存储分类暂不可用，占用总量与已保留的统计不受影响。");
  }
  const note = notes.join(" ");
  return {
    // The trigger text is the visible title. When the optional split is absent
    // (still measuring, a cached miss, or an older Core), say so here instead of
    // making the state discoverable only by hovering the tooltip.
    label: `数据占用 ${used === null ? "—" : usageStorageMB(used)}${used !== null && !splitKnown ? " · 分类暂不可用" : ""}`,
    rows,
    total: `总占用 ${used === null ? "—" : usageStorageMB(used)}/${usageStorageBudget(storage.budget_bytes)}`,
    note,
    overBudget: storage.state === "over_budget",
  };
}

export function usageLegacyCalendarNote(): string {
  return "旧本地日期归档，原时区未知，不能按当前时区重建；与 UTC 统计分开展示，旧日没有逐请求明细。";
}

export function usageRangeText(from: string, to: string, timezone: string, open: boolean): string {
  const start = Date.parse(from), end = Date.parse(to);
  if (!Number.isFinite(start) || !Number.isFinite(end)) return "时间范围未知";
  const dated = (ms: number) => `${zoneFormat(ms, timezone, { month: "long", day: "numeric" })} ${usageClock(ms, timezone)}`;
  if (open) return `${dated(start)} – 现在`;
  return `${dated(start)} – ${usageSameDay(start, end, timezone) ? usageClock(end, timezone) : dated(end)}`;
}

export function usageBucketLabel(bucket: UsageBucket, size: UsageBucketSize, timezone: string, withDate: boolean): string {
  if (size === "hour" && !withDate) return usageClock(bucket.from_ms, timezone);
  if (size === "hour") return usageDateClock(bucket.from_ms, timezone);
  return zoneFormat(bucket.from_ms, timezone, { month: "numeric", day: "numeric" });
}

export type UsageChartMetric = "tokens" | "requests" | "dispatch";
export interface UsageChartSegment { key: string; label: string; value: number; hatched: boolean }
export interface UsageChartBar { segments: UsageChartSegment[]; total: number; unknown: boolean; partial: boolean; empty: boolean }

function chartBar(entries: { key: string; label: string; value: number | null; hatched?: boolean }[], availability: UsageAvailability): UsageChartBar {
  const segments = entries.filter(entry => entry.value !== null && entry.value > 0)
    .map(entry => ({ key: entry.key, label: entry.label, value: entry.value!, hatched: entry.hatched ?? false }));
  const total = segments.reduce((sum, segment) => sum + segment.value, 0);
  const missing = entries.some(entry => entry.value === null);
  return {
    segments, total,
    unknown: availability !== "empty" && missing && segments.length === 0,
    partial: availability === "partial" || missing && segments.length > 0,
    empty: availability === "empty" && segments.length === 0,
  };
}

// Unknown buckets stay marked as unknown; they never become zero-height bars.
export function usageChartBar(series: UsageSeries, metric: UsageChartMetric): UsageChartBar {
  const m = series.metrics;
  if (metric === "requests") return chartBar([{ key: "requests", label: "请求", value: m.logical_requests }], m.counts_availability);
  if (metric === "dispatch") return chartBar([
    { key: "confirmed", label: "已确认派发", value: m.dispatch_confirmed },
    { key: "unknown", label: "派发未知", value: m.dispatch_unknown, hatched: true },
  ], m.counts_availability);
  const availability: UsageAvailability = m.input.availability === "empty" && m.output.availability === "empty" ? "empty"
    : m.input.availability === "available" && m.output.availability === "available" ? "available"
    : m.input.availability === "unknown" && m.output.availability === "unknown" ? "unknown" : "partial";
  return chartBar([
    { key: "input", label: "输入", value: m.input.availability === "empty" ? 0 : m.input.value },
    { key: "output", label: "输出", value: m.output.availability === "empty" ? 0 : m.output.value },
  ], availability);
}

export type UsageHeatMetric = "tokens" | "requests";
export interface UsageHeatCell { bucket: UsageBucket; value: number; requests: number | null; unknown: boolean; partial: boolean; clipped: boolean; level: number }
// `cell` is null for a past day Core no longer retains: that is missing, not zero.
export interface UsageHeatDay { label: string; cell: UsageHeatCell | null }
export interface UsageHeatRow { label: string; days: (UsageHeatDay | null)[] }
export interface UsageHeatmap { rows: UsageHeatRow[]; months: { label: string; column: number; span: number }[]; hasData: boolean; peak: { label: string; value: number } | null }

const HEAT_WEEKS = 53;
const HEAT_DAY_MS = 86_400_000;
const HEAT_WEEKDAYS = ["一", "二", "三", "四", "五", "六", "日"];

// Five shades that stay readable with one huge outlier: quartiles of the non-zero
// values once there are enough to rank, plain proportions of the busiest before that.
export function usageHeatLevels(values: readonly number[]): (value: number) => number {
  const sorted = values.filter(value => value > 0).sort((a, b) => a - b);
  const top = sorted.at(-1);
  if (top === undefined) return () => 0;
  if (sorted.length < 8) return value => value <= 0 ? 0 : Math.min(4, Math.max(1, Math.ceil(4 * value / top - 1e-9)));
  const quartile = (part: number) => sorted[Math.floor(part * sorted.length)]!;
  const [low, middle, high] = [quartile(.25), quartile(.5), quartile(.75)];
  return value => value <= 0 ? 0 : value >= top ? 4 : value <= low ? 1 : value <= middle ? 2 : value <= high ? 3 : 4;
}

// A year as a contribution calendar: one cell a local day, Monday on top, this
// week last. Days after today have no cell at all.
export function usageHeatmap(series: readonly UsageSeries[], metric: UsageHeatMetric, timezone: string, knownTokens = false): UsageHeatmap {
  const known = new Map<number, UsageHeatCell>();
  let today = 0;
  for (const item of series) {
    const { day, hour } = heatPlace(item.bucket.from_ms, timezone);
    const bar = knownTokens && metric === "tokens" ? chartBar([{key:"known",label:"已知 Token",value:item.metrics.known_tokens.value}],item.metrics.known_tokens.availability) : usageChartBar(item, metric);
    known.set(day, { bucket: item.bucket, value: bar.total, requests: item.metrics.logical_requests, unknown: bar.unknown, partial: bar.partial, clipped: hour !== 0, level: 0 });
    today = day;
  }
  const first = today - heatWeekday(today) - 7 * (HEAT_WEEKS - 1);
  const rows: UsageHeatRow[] = HEAT_WEEKDAYS.map((name, row) => ({
    label: `周${name}`,
    days: Array.from({ length: HEAT_WEEKS }, (_, column) => {
      const day = first + column * 7 + row;
      return day > today ? null : { label: heatDayText(day), cell: known.get(day) ?? null };
    }),
  }));
  const cells = [...known.values()];
  const level = usageHeatLevels(cells.map(cell => cell.value));
  let peak: UsageHeatCell | null = null;
  for (const cell of cells) {
    cell.level = level(cell.value);
    if (cell.value > 0 && (!peak || cell.value > peak.value)) peak = cell;
  }
  return {
    rows, months: heatMonths(first),
    hasData: cells.some(cell => cell.value > 0 || cell.unknown),
    peak: peak ? { label: heatDayText(heatPlace(peak.bucket.from_ms, timezone).day), value: peak.value } : null,
  };
}

// A month is named over the first week starting in it, unless that would crowd
// the next name or run out of room at either end of the strip.
function heatMonths(first: number): UsageHeatmap["months"] {
  const months: { label: string; column: number; span: number }[] = [];
  let current = -1;
  for (let column = 0; column < HEAT_WEEKS; column++) {
    const date = new Date((first + column * 7) * HEAT_DAY_MS);
    if (date.getUTCMonth() === current) continue;
    current = date.getUTCMonth();
    const previous = months.at(-1);
    if (column === 0 && date.getUTCDate() > 14 || column === HEAT_WEEKS - 1 || previous && column - previous.column < 3) continue;
    if (previous) previous.span = column - previous.column;
    months.push({ label: `${current + 1}月`, column, span: HEAT_WEEKS - column });
  }
  return months;
}

const heatWeekday = (day: number) => (day + 3) % 7; // Day 0 (1970-01-01) was a Thursday.

function heatDayText(day: number): string {
  const date = new Date(day * HEAT_DAY_MS);
  return `${date.getUTCMonth() + 1}月${date.getUTCDate()}日 周${HEAT_WEEKDAYS[heatWeekday(day)]}`;
}

function heatPlace(ms: number, timezone: string): { day: number; hour: number } {
  const parts = (zone: string) => new Intl.DateTimeFormat("en-CA", { timeZone: zone, hourCycle: "h23", year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit" }).formatToParts(new Date(ms));
  let found: Intl.DateTimeFormatPart[];
  try { found = parts(timezone); } catch { found = parts("UTC"); }
  const part = (type: string) => Number(found.find(item => item.type === type)?.value ?? 0);
  return { day: Date.UTC(part("year"), part("month") - 1, part("day")) / HEAT_DAY_MS, hour: part("hour") % 24 };
}

export function usageHeatmapDayText(day: UsageHeatDay, metric: UsageHeatMetric): string {
  const cell = day.cell;
  if (!cell) return `${day.label} · 没有保留数据`;
  const requests = cell.requests === null ? "请求未知" : `${formatUsageCompact(cell.requests)} 请求`;
  const clipped = cell.clipped ? " · 仅部分时段" : "";
  if (metric === "requests") return `${day.label} · ${cell.unknown ? "请求未知" : requests}${clipped}`;
  const tokens = cell.unknown ? "Token 未知" : `${formatUsageCompact(cell.value)} Token${cell.partial ? "（部分未知）" : ""}`;
  return `${day.label} · ${tokens} · ${requests}${clipped}`;
}

export function usageChartScale(max: number): number {
  if (max <= 1) return 1;
  const power = 10 ** Math.floor(Math.log10(max));
  const step = [1, 2, 5, 10].find(item => item * power >= max) ?? 10;
  return step * power;
}

// Evenly spaced tick positions, always including both ends.
export function usageAxisTicks(count: number, limit = 6): number[] {
  if (count <= limit) return Array.from({ length: count }, (_, index) => index);
  const ticks = new Set<number>();
  for (let index = 0; index < limit; index++) ticks.add(Math.round(index * (count - 1) / (limit - 1)));
  return [...ticks];
}

export function usageProviderName(providers: readonly { id: string; name: string }[] | undefined, id: string): string {
  return providers?.find(provider => provider.id === id)?.name || id;
}

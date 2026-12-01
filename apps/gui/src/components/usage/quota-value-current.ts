// Presentation for the current-cycle quota-value card. Every number comes
// from the Core's result: the selected fixed-price full, its conclusion and
// the forecast state are never re-derived here. The only arithmetic is chart
// placement, plus the token reset point implied by the Core's percentage
// projection because the wire carries no at-reset token total.
import type { QuotaValueCycle, QuotaValuePeriod, QuotaValueReference, QuotaValueResult } from "../../control/quota-value-types";
import { formatUsageCompact } from "../../control/usage-display";

export type QuotaValueUnit = "money" | "tokens";

const DAY_MS = 86_400_000;
const HOUR_MS = 3_600_000;
const SHORT_WINDOW_LIMIT_MS = 36 * HOUR_MS;
const TICK_GAP = 6;
const CJK = /[\u2e80-\u9fff\uf900-\ufaff\uff00-\uffef]/;

function finite(value: number | null | undefined): value is number {
  return typeof value === "number" && Number.isFinite(value);
}

function finiteOrNull(value: number | null | undefined): number | null {
  return finite(value) ? value : null;
}

function clamp(value: number, low: number, high: number): number {
  return Math.min(high, Math.max(low, value));
}

// B identifies the vendor by its stable slug; the card shows the same service
// name the account selector uses instead of exposing that slug.
const VENDOR_NAMES: Record<string, string> = {
  "opencode-go": "OpenCode Go",
  commandcode: "Command Code",
  clinepass: "ClinePass",
  opendesign: "OpenDesign",
  zro: "Zro",
  "amd-radeon-cloud": "AMD Radeon Cloud",
  mistral: "Mistral",
  deepseek: "DeepSeek",
};

export function quotaValueVendor(detail: QuotaValueResult): string {
  const vendor = detail.vendor.trim();
  return VENDOR_NAMES[vendor] ?? (vendor || detail.provider || "提供商");
}

const WINDOW_LABELS: Record<QuotaValuePeriod, string> = {
  five_hour: "5 小时",
  daily: "每日",
  weekly: "每周",
  monthly: "每月",
  unknown: "窗口",
};

export function quotaValueWindowLabel(detail: QuotaValueResult): string {
  return WINDOW_LABELS[detail.window_info.period] ?? "窗口";
}

export function quotaValueShortWindow(detail: QuotaValueResult): boolean {
  const period = detail.window_info.period;
  if (period === "five_hour" || period === "daily") return true;
  if (period === "weekly" || period === "monthly") return false;
  return detail.window_info.duration_ms > 0 && detail.window_info.duration_ms <= SHORT_WINDOW_LIMIT_MS;
}

export function quotaValueCurrencySymbol(currency: string): string {
  if (currency === "USD") return "$";
  if (currency === "CNY") return "¥";
  return currency ? `${currency} ` : "";
}

// The card shows a small fixed-price range, so its money spelling follows the
// sketch: cents below 10, one decimal below 100 and whole units above it.
export function quotaValueMoney(value: number | null, currency: string): string {
  if (!finite(value)) return "未知";
  const absolute = Math.abs(value);
  const digits = absolute >= 100 ? 0 : absolute >= 10 ? 1 : 2;
  const text = absolute >= 10 && absolute < 100
    ? value.toFixed(digits).replace(/\.0$/, "")
    : value.toFixed(digits);
  return `${quotaValueCurrencySymbol(currency)}${text}`;
}

export function quotaValueTokens(value: number | null, suffix = false): string {
  if (!finite(value)) return "未知";
  return `${formatUsageCompact(value)}${suffix ? " tokens" : ""}`;
}

export function quotaValueAmount(value: number | null, unit: QuotaValueUnit, currency: string, tokenSuffix = true): string {
  return unit === "money" ? quotaValueMoney(value, currency) : quotaValueTokens(value, tokenSuffix);
}

export function quotaValuePercent(value: number | null, digits = 0): string {
  return finite(value) ? `${value.toFixed(digits)}%` : "未知";
}

interface CalendarDate {
  year: number;
  month: number;
  day: number;
}

// The chart can hold thousands of samples; constructing formatters per point
// made a refresh needlessly expensive. Cache one formatter per zone, falling
// back to UTC once for an unusable zone.
const DATE_FORMATS = new Map<string, Intl.DateTimeFormat>();
const CLOCK_FORMATS = new Map<string, Intl.DateTimeFormat>();
const WEEKDAY_FORMATS = new Map<string, Intl.DateTimeFormat>();

function dateFormat(timeZone: string): Intl.DateTimeFormat {
  const cached = DATE_FORMATS.get(timeZone);
  if (cached) return cached;
  let format: Intl.DateTimeFormat;
  try {
    format = new Intl.DateTimeFormat("en-CA", { timeZone, year: "numeric", month: "2-digit", day: "2-digit" });
  } catch {
    format = new Intl.DateTimeFormat("en-CA", { timeZone: "UTC", year: "numeric", month: "2-digit", day: "2-digit" });
  }
  DATE_FORMATS.set(timeZone, format);
  return format;
}

function quotaClock(ms: number, timeZone: string): string {
  let format = CLOCK_FORMATS.get(timeZone);
  if (!format) {
    try {
      format = new Intl.DateTimeFormat("zh-CN", { timeZone, hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
    } catch {
      format = new Intl.DateTimeFormat("zh-CN", { timeZone: "UTC", hour: "2-digit", minute: "2-digit", hourCycle: "h23" });
    }
    CLOCK_FORMATS.set(timeZone, format);
  }
  return format.format(new Date(ms));
}

function calendarDate(ms: number, timeZone: string): CalendarDate {
  const parts = dateFormat(timeZone).formatToParts(new Date(ms));
  const value = (type: Intl.DateTimeFormatPartTypes) => parts.find(part => part.type === type)?.value ?? "0";
  return { year: Number(value("year")), month: Number(value("month")), day: Number(value("day")) };
}

export function quotaValueDate(ms: number, timeZone: string): string {
  const date = calendarDate(ms, timeZone);
  return `${date.month}/${date.day}`;
}

function quotaValueWeekday(ms: number, timeZone: string): string {
  let format = WEEKDAY_FORMATS.get(timeZone);
  if (!format) {
    try {
      format = new Intl.DateTimeFormat("zh-CN", { timeZone, weekday: "short" });
    } catch {
      format = new Intl.DateTimeFormat("zh-CN", { timeZone: "UTC", weekday: "short" });
    }
    WEEKDAY_FORMATS.set(timeZone, format);
  }
  return format.format(new Date(ms));
}

function localDayNumber(date: CalendarDate): number {
  return Date.UTC(date.year, date.month - 1, date.day) / DAY_MS;
}

function dayOffset(ms: number, nowMS: number, timeZone: string): number {
  return Math.round(localDayNumber(calendarDate(ms, timeZone)) - localDayNumber(calendarDate(nowMS, timeZone)));
}

// Local labels for the card. A short window says 今天/明天 with a clock; a
// long one uses the local M/D date. The chart's additional ticks use dates only.
export function quotaValueWhen(ms: number, nowMS: number, timeZone: string, withTime: boolean): string {
  const offset = dayOffset(ms, nowMS, timeZone);
  const relative = offset === 0 ? "今天" : offset === 1 ? "明天" : offset === -1 ? "昨天" : null;
  if (withTime) return `${relative ?? quotaValueDate(ms, timeZone)} ${quotaClock(ms, timeZone)}`;
  return relative ?? `${quotaValueDate(ms, timeZone)}（${quotaValueWeekday(ms, timeZone)}）`;
}

export function quotaValueResetLabel(detail: QuotaValueResult, timeZone: string): string | null {
  const resetMS = detail.current?.cycle.reset_ms ?? detail.current?.cycle.end_ms;
  if (!finite(resetMS) || resetMS <= 0) return null;
  if (!quotaValueShortWindow(detail)) return quotaValueDate(resetMS, timeZone);
  const offset = dayOffset(resetMS, detail.as_of_ms, timeZone);
  const day = offset === 0 ? "今天" : offset === 1 ? "明天" : quotaValueDate(resetMS, timeZone);
  return `${day} ${quotaClock(resetMS, timeZone)}`;
}

export function quotaValueUsed(detail: QuotaValueResult, unit: QuotaValueUnit): number | null {
  const cycle = detail.current?.cycle;
  if (!cycle) return null;
  if (unit === "tokens") return finiteOrNull(cycle.tokens.total);
  if (detail.price_basis === "provider" && cycle.provider.currency === detail.currency) {
    return finiteOrNull(cycle.provider.value);
  }
  if (detail.price_basis === "deepseek_low" && cycle.deepseek.currency === detail.currency) {
    return finiteOrNull(cycle.deepseek.low);
  }
  return null;
}

export function quotaValueFull(detail: QuotaValueResult, unit: QuotaValueUnit): number | null {
  const full = detail.estimate.full;
  if (!full) return null;
  return unit === "tokens" ? finiteOrNull(full.tokens?.value) : finiteOrNull(full.money?.value);
}

export interface QuotaValueHeadline {
  used: string;
  full: string;
  usedValue: number | null;
  fullValue: number | null;
}

export function quotaValueHeadline(detail: QuotaValueResult, unit: QuotaValueUnit): QuotaValueHeadline {
  const usedValue = quotaValueUsed(detail, unit);
  const fullValue = quotaValueFull(detail, unit);
  return {
    usedValue,
    fullValue,
    used: quotaValueAmount(usedValue, unit, detail.currency, true),
    full: quotaValueAmount(fullValue, unit, detail.currency, true),
  };
}

export function quotaValueMeta(detail: QuotaValueResult, timeZone: string): string {
  const cycle = detail.current?.cycle;
  const percent = cycle ? quotaValuePercent(finiteOrNull(cycle.used_percent)) : "未知";
  const reset = quotaValueResetLabel(detail, timeZone);
  const suffix = reset === null ? "重置时间未知" : `${reset} 重置`;
  return `${quotaValueVendor(detail)} · ${quotaValueWindowLabel(detail)}额度已用 ${percent} · ${suffix}`;
}

export interface QuotaValueSentence {
  tone: "hit" | "slow" | "info";
  text: string;
}

export function quotaValuePace(detail: QuotaValueResult, unit: QuotaValueUnit, timeZone: string): QuotaValueSentence {
  const forecast = detail.current?.forecast;
  if (!forecast || !forecast.measured || forecast.state === "unknown") {
    return { tone: "info", text: "数据还不够，暂时无法预测" };
  }
  if (forecast.state === "exhausts") {
    if (!finite(forecast.exhausts_at_ms)) {
      return { tone: "hit", text: "照这个速度，会在重置前用完" };
    }
    const short = quotaValueShortWindow(detail);
    const when = quotaValueWhen(forecast.exhausts_at_ms, detail.as_of_ms, timeZone, short);
    return { tone: "hit", text: `照这个速度，${when}${short ? " " : ""}就会用完` };
  }
  const percent = finiteOrNull(forecast.at_reset_used_percent);
  if (percent === null) {
    return { tone: "info", text: "预测的用量比例未知，暂时无法判断" };
  }
  const remaining = unit === "money"
    ? finiteOrNull(forecast.remaining_value)
    : finiteOrNull(forecast.remaining_tokens);
  let text = `照这个速度，到重置时大约用掉 ${quotaValuePercent(percent)}`;
  text += remaining === null
    ? "，剩余额度未知"
    : `，约 ${quotaValueAmount(remaining, unit, detail.currency, true)} 用不上`;
  return { tone: "slow", text };
}

export interface QuotaValueConclusion {
  tone: "ok" | "bad" | "info";
  text: string;
}

export function quotaValueConclusion(detail: QuotaValueResult): QuotaValueConclusion {
  const estimate = detail.estimate;
  if (estimate.conclusion === "insufficient") return { tone: "info", text: "数据还不够" };
  const official = estimate.reference?.type === "official";
  const who = official ? "官方" : "以前";
  if (estimate.conclusion === "normal") {
    return { tone: "ok", text: `✓ 和${who}一致` };
  }
  let diff = finiteOrNull(estimate.diff_percent);
  if (diff === null) {
    const full = finiteOrNull(estimate.full?.money?.value);
    const reference = finiteOrNull(estimate.reference?.value);
    if (full !== null && reference !== null && reference > 0) diff = (full / reference - 1) * 100;
  }
  return { tone: "bad", text: diff === null ? `! 比${who}少` : `! 比${who}少 ${Math.round(Math.abs(diff))}%` };
}

export function quotaValuePriceNote(detail: QuotaValueResult): string {
  if (detail.price_basis === "provider") return `按 ${quotaValueVendor(detail)} 自己的价格算`;
  if (detail.price_basis === "deepseek_low") return `${quotaValueVendor(detail)} 没有公开价格，按 DeepSeek 低峰价算`;
  return "固定价格未知，暂不能估算金额";
}

export function quotaValueAverage(detail: QuotaValueResult, unit: QuotaValueUnit): QuotaValueSentence & { priceNote: string } {
  const speed = detail.current?.forecast.speed;
  if (!speed) return { tone: "info", text: "平均速度还不够，暂时无法估算", priceNote: "" };
  const per = speed.unit === "hour" ? "每小时" : "每天";
  const amount = unit === "money"
    ? speed.currency === detail.currency ? finiteOrNull(speed.value) : null
    : finiteOrNull(speed.tokens);
  const percent = finiteOrNull(speed.percent);
  if (amount === null && percent === null) {
    return { tone: "info", text: `平均${per}速度还不够，暂时无法估算`, priceNote: "" };
  }
  const priceNote = unit === "money" ? quotaValuePriceNote(detail) : "";
  const text = `平均${per}用掉 ${quotaValueAmount(amount, unit, detail.currency, true)}（约 ${quotaValuePercent(percent, 1)}）${priceNote ? ` · ${priceNote}` : ""}`;
  return { tone: "slow", text, priceNote };
}

export function quotaValueTokenMix(detail: QuotaValueResult): string {
  const tokens = detail.current?.cycle.tokens;
  if (!tokens) return "其中缓存命中 未知 · 输入 未知 · 输出 未知";
  return `其中缓存命中 ${quotaValueTokens(finiteOrNull(tokens.cached))} · 输入 ${quotaValueTokens(finiteOrNull(tokens.input))} · 输出 ${quotaValueTokens(finiteOrNull(tokens.output))}`;
}

export interface QuotaValueOfficial {
  value: number;
  label: string;
}

interface OfficialMoneyComparison {
  reference: QuotaValueReference;
  diff: number;
}

// The official comparison is a money judgement first. A token view must keep
// the same comparability, 6% threshold and shortfall direction as the money
// view; the converted token total only places that same line, and only when
// both token values are known.
function officialMoneyComparison(detail: QuotaValueResult): OfficialMoneyComparison | null {
  const reference = detail.estimate.reference;
  if (!reference || reference.type !== "official" || !detail.currency || reference.currency !== detail.currency) return null;
  const full = quotaValueFull(detail, "money");
  const official = finiteOrNull(reference.value);
  if (full === null || full <= 0 || official === null || official <= 0) return null;
  const diff = full / official - 1;
  if (Math.abs(diff) <= 0.06) return null;
  return { reference, diff };
}

export function quotaValueOfficial(detail: QuotaValueResult, unit: QuotaValueUnit): QuotaValueOfficial | null {
  const comparison = officialMoneyComparison(detail);
  if (!comparison) return null;
  if (unit === "money") {
    const official = comparison.reference.value;
    return { value: official, label: `官方 ${quotaValueMoney(official, detail.currency)}` };
  }
  const full = quotaValueFull(detail, "tokens");
  const official = finiteOrNull(comparison.reference.tokens);
  if (full === null || full <= 0 || official === null || official <= 0) return null;
  return { value: official, label: `官方 ≈ ${quotaValueTokens(official)}` };
}

export interface QuotaValuePlotSample {
  at_ms: number;
  value: number | null;
  percent: number | null;
}

export interface QuotaValueXTick {
  x: number;
  left: number;
  right: number;
  label: string;
  bold: boolean;
}

export interface QuotaValueYTick {
  value: number;
  y: number;
  label: string;
}

export interface QuotaValueChartLabel {
  text: string;
  x: number;
  y: number;
  anchor: "start" | "end";
}

export interface QuotaValueForecastChart {
  start: QuotaValuePlotSample & { value: number };
  end: QuotaValuePlotSample & { value: number };
  path: string;
  areaPath: string;
  label: QuotaValueChartLabel;
  speed: { unit: "hour" | "day"; amount: number | null };
}

export interface QuotaValueChartRow {
  kind: "used" | "forecast";
  time: string;
  used: string;
  percent: string;
}

export interface QuotaValueChart {
  width: number;
  height: number;
  plotLeft: number;
  plotRight: number;
  plotTop: number;
  plotBottom: number;
  domainStart: number;
  domainEnd: number;
  nowMS: number;
  nowX: number;
  origin: QuotaValuePlotSample | null;
  usedPaths: string[];
  forecast: QuotaValueForecastChart | null;
  full: { value: number; y: number; label: string; danger: boolean } | null;
  official: { value: number; y: number; label: string } | null;
  yTicks: QuotaValueYTick[];
  xTicks: QuotaValueXTick[];
  yMax: number;
  legend: { kind: "used" | "forecast" | "full" | "official"; label: string }[];
  inspectionStops: number[];
  defaultAtMS: number | null;
  rows: QuotaValueChartRow[];
  rowsOmitted: number;
  ariaLabel: string;
  hasValues: boolean;
  samples: QuotaValuePlotSample[];
}

function niceStep(raw: number): number {
  if (!finite(raw) || raw <= 0) return 1;
  const magnitude = 10 ** Math.floor(Math.log10(raw));
  const fraction = raw / magnitude;
  const step = fraction <= 1 ? 1 : fraction <= 2 ? 2 : fraction <= 2.5 ? 2.5 : fraction <= 5 ? 5 : 10;
  return step * magnitude;
}

function axisTicks(max: number, target = 3): number[] {
  const step = niceStep((finite(max) && max > 0 ? max : 1) / target);
  const count = Math.max(1, Math.ceil((finite(max) && max > 0 ? max : 1) / step));
  return Array.from({ length: count + 1 }, (_, index) => Number((index * step).toPrecision(12)));
}

function labelWidth(label: string): number {
  return [...label].reduce((width, char) => width + (CJK.test(char) ? 12 : char === " " ? 4 : 7), 0) + 2;
}

interface TickCandidate {
  x: number;
  label: string;
  bold: boolean;
  preferredLeft: number;
  order: number;
}

function placeTicks(candidates: TickCandidate[], width: number): QuotaValueXTick[] {
  const placed: QuotaValueXTick[] = [];
  for (const candidate of [...candidates].sort((a, b) => a.order - b.order || a.x - b.x)) {
    const label = labelWidth(candidate.label);
    if (label > width - 4) continue;
    const slots = [candidate.preferredLeft, 2, width - label - 2];
    for (const tick of placed) {
      slots.push(tick.right + TICK_GAP, tick.left - TICK_GAP - label);
    }
    const valid = slots
      .map(left => clamp(left, 2, Math.max(2, width - label - 2)))
      .filter(left => !placed.some(tick => left < tick.right + TICK_GAP && left + label > tick.left - TICK_GAP));
    if (!valid.length) continue;
    const left = valid.sort((a, b) => Math.abs(a - candidate.preferredLeft) - Math.abs(b - candidate.preferredLeft))[0]!;
    placed.push({ x: candidate.x, left, right: left + label, label: candidate.label, bold: candidate.bold });
  }
  return placed.sort((a, b) => a.x - b.x);
}

function chartXTicks(detail: QuotaValueResult, timeZone: string, domainStart: number, domainEnd: number, nowMS: number, width: number, plotLeft: number, plotRight: number): QuotaValueXTick[] {
  const short = quotaValueShortWindow(detail);
  const span = Math.max(1, domainEnd - domainStart);
  const xFor = (ms: number) => plotLeft + (clamp(ms, domainStart, domainEnd) - domainStart) / span * (plotRight - plotLeft);
  const candidates: TickCandidate[] = [];
  const startLabel = short ? quotaClock(domainStart, timeZone) : quotaValueDate(domainStart, timeZone);
  const resetLabel = short ? quotaClock(domainEnd, timeZone) : quotaValueDate(domainEnd, timeZone);
  candidates.push({ x: plotLeft, label: startLabel, bold: false, preferredLeft: plotLeft, order: 0 });
  candidates.push({ x: plotRight, label: resetLabel, bold: false, preferredLeft: plotRight - labelWidth(resetLabel), order: 1 });
  const nowLabel = "现在";
  candidates.push({ x: xFor(nowMS), label: nowLabel, bold: true, preferredLeft: xFor(nowMS) - labelWidth(nowLabel) / 2, order: 2 });
  const period = detail.window_info.period;
  const step = period === "weekly" ? DAY_MS : period === "monthly" ? 7 * DAY_MS : 0;
  if (step > 0) {
    let order = 3;
    for (let at = domainStart + step; at < domainEnd; at += step) {
      const label = quotaValueDate(at, timeZone);
      candidates.push({ x: xFor(at), label, bold: false, preferredLeft: xFor(at) - labelWidth(label) / 2, order: order++ });
    }
  }
  return placeTicks(candidates, width);
}

function usedPaths(samples: QuotaValuePlotSample[], xFor: (ms: number) => number, yFor: (value: number) => number): string[] {
  const paths: string[] = [];
  let current: string[] = [];
  for (const sample of samples) {
    if (sample.value === null) {
      if (current.length) paths.push(current.join(""));
      current = [];
      continue;
    }
    current.push(`${current.length ? "L" : "M"}${xFor(sample.at_ms).toFixed(1)} ${yFor(sample.value).toFixed(1)}`);
  }
  if (current.length) paths.push(current.join(""));
  return paths;
}

interface ForecastEnd {
  at_ms: number;
  value: number;
  percent: number | null;
  kind: "exhausts" | "remains";
}

// The Core's token projection uses the eligible current cycle's own estimate
// and only falls back to the pooled full; plotting against the pooled headline
// would shrink a larger current-cycle capacity. The wire repeats that estimate
// on the current cycle, so mirror the Core's eligibility gate before falling
// back. A missing capacity omits the forecast instead of guessing from the
// rounded remaining-token total.
function forecastTokenCapacity(detail: QuotaValueResult): number | null {
  const cycle = detail.current?.cycle;
  if (cycle && forecastEligible(cycle)) {
    const own = finiteOrNull(cycle.estimate?.tokens?.value);
    if (own !== null && own > 0) return own;
  }
  const pooled = quotaValueFull(detail, "tokens");
  return pooled !== null && pooled > 0 ? pooled : null;
}

// Mirrors the Core's cycleEligible gate: a measured positive advance and none
// of the flags that exclude a cycle from forecast and pooling.
function forecastEligible(cycle: QuotaValueCycle): boolean {
  if (!finite(cycle.advance_percent) || cycle.advance_percent <= 0) return false;
  return !cycle.flags.some(flag => flag === "low_usage" || flag === "external" || flag === "gap" || flag === "sliding");
}

function forecastEnd(detail: QuotaValueResult, unit: QuotaValueUnit, samples: QuotaValuePlotSample[], domainEnd: number): ForecastEnd | null {
  const forecast = detail.current?.forecast;
  const last = samples.at(-1);
  if (!forecast || !forecast.measured || forecast.state === "unknown" || !last || last.value === null) return null;
  const full = quotaValueFull(detail, unit);
  if (forecast.state === "exhausts") {
    if (!finite(forecast.exhausts_at_ms) || full === null) return null;
    if (forecast.exhausts_at_ms < last.at_ms || forecast.exhausts_at_ms > domainEnd) return null;
    return { at_ms: forecast.exhausts_at_ms, value: full, percent: 100, kind: "exhausts" };
  }
  if (forecast.state !== "remains") return null;
  const resetMS = finiteOrNull(detail.current?.cycle.reset_ms) ?? finiteOrNull(detail.current?.cycle.end_ms);
  if (resetMS === null || resetMS < last.at_ms || resetMS > domainEnd) return null;
  let value: number | null = null;
  if (unit === "money") {
    value = finiteOrNull(forecast.at_reset_value);
  } else {
    const percent = finiteOrNull(forecast.at_reset_used_percent);
    const capacity = forecastTokenCapacity(detail);
    if (percent !== null && capacity !== null) value = Math.round(capacity * clamp(percent, 0, 100) / 100);
  }
  if (value === null) return null;
  return { at_ms: resetMS, value, percent: finiteOrNull(forecast.at_reset_used_percent), kind: "remains" };
}

export function quotaValueChart(detail: QuotaValueResult, unit: QuotaValueUnit, timeZone: string, widthInput: number): QuotaValueChart | null {
  const current = detail.current;
  if (!current) return null;
  const cycle = current.cycle;
  let domainStart = finite(cycle.start_ms) ? cycle.start_ms : detail.from_ms;
  let domainEnd = finiteOrNull(cycle.reset_ms) ?? cycle.end_ms;
  if (!finite(domainStart)) domainStart = 0;
  if (!finite(domainEnd) || domainEnd <= domainStart) domainEnd = domainStart + 1;
  const width = Math.max(260, finite(widthInput) && widthInput > 0 ? Math.round(widthInput) : 720);
  const height = width < 520 ? 230 : 270;
  const plotLeft = 48;
  const plotRight = width - 14;
  const plotTop = 26;
  const plotBottom = height - 30;
  const span = Math.max(1, domainEnd - domainStart);
  const xFor = (ms: number) => plotLeft + (clamp(ms, domainStart, domainEnd) - domainStart) / span * (plotRight - plotLeft);
  const samples: QuotaValuePlotSample[] = current.chart.map(point => ({
    at_ms: point.at_ms,
    value: unit === "tokens"
      ? finiteOrNull(point.tokens)
      : point.currency === detail.currency ? finiteOrNull(point.value) : null,
    percent: finiteOrNull(point.used_percent),
  }));
  const last = samples.at(-1) ?? null;
  const origin = last && last.value !== null ? last : null;
  const nowMS = clamp(finite(detail.as_of_ms) && detail.as_of_ms > 0 ? detail.as_of_ms : origin?.at_ms ?? domainStart, domainStart, domainEnd);
  const nowX = xFor(nowMS);
  const fullValue = quotaValueFull(detail, unit);
  const officialBase = quotaValueOfficial(detail, unit);
  const officialComparison = officialMoneyComparison(detail);
  const forecast = forecastEnd(detail, unit, samples, domainEnd);
  const maxValue = Math.max(0,
    ...samples.flatMap(sample => sample.value === null ? [] : [sample.value]),
    ...(forecast ? [forecast.value] : []),
    ...(finite(fullValue) ? [fullValue] : []),
    ...(officialBase ? [officialBase.value] : []));
  const ticks = axisTicks(maxValue > 0 ? maxValue * 1.12 : 1, 3);
  const yMax = ticks.at(-1) ?? 1;
  const yFor = (value: number) => plotTop + (1 - clamp(value, 0, yMax) / yMax) * (plotBottom - plotTop);
  const paths = usedPaths(samples, xFor, yFor);
  const full = finite(fullValue) && fullValue > 0
    ? {
        value: fullValue,
        y: yFor(fullValue),
        label: `用满约 ${quotaValueAmount(fullValue, unit, detail.currency, false)}`,
        danger: officialComparison !== null && officialComparison.diff < 0,
      }
    : null;
  const official = officialBase ? { value: officialBase.value, y: yFor(officialBase.value), label: officialBase.label } : null;
  const originValue = origin?.value ?? null;
  let forecastChart: QuotaValueForecastChart | null = null;
  if (forecast && origin && originValue !== null) {
    const endX = xFor(forecast.at_ms);
    const endY = yFor(forecast.value);
    const startX = xFor(origin.at_ms);
    const startY = yFor(originValue);
    const short = quotaValueShortWindow(detail);
    const labelText = forecast.kind === "exhausts"
      ? `${short ? quotaClock(forecast.at_ms, timeZone) : quotaValueDate(forecast.at_ms, timeZone)} 用完`
      : `到重置约 ${quotaValueAmount(forecast.value, unit, detail.currency, false)}`;
    const nearRight = endX > plotRight - 90;
    forecastChart = {
      start: { ...origin, value: originValue },
      end: { at_ms: forecast.at_ms, value: forecast.value, percent: forecast.percent },
      path: `M${startX.toFixed(1)} ${startY.toFixed(1)}L${endX.toFixed(1)} ${endY.toFixed(1)}`,
      areaPath: `M${startX.toFixed(1)} ${startY.toFixed(1)}L${endX.toFixed(1)} ${endY.toFixed(1)}L${endX.toFixed(1)} ${plotBottom}L${startX.toFixed(1)} ${plotBottom}Z`,
      label: {
        text: labelText,
        x: endX + (nearRight ? -8 : 8),
        y: endY + (forecast.kind === "exhausts" ? 18 : -10),
        anchor: nearRight ? "end" : "start",
      },
      speed: {
        unit: current.forecast.speed.unit,
        amount: unit === "money"
          ? current.forecast.speed.currency === detail.currency ? finiteOrNull(current.forecast.speed.value) : null
          : finiteOrNull(current.forecast.speed.tokens),
      },
    };
  }
  const chart: QuotaValueChart = {
    width,
    height,
    plotLeft,
    plotRight,
    plotTop,
    plotBottom,
    domainStart,
    domainEnd,
    nowMS,
    nowX,
    origin,
    usedPaths: paths,
    forecast: forecastChart,
    full,
    official,
    yTicks: ticks.map(value => ({
      value,
      y: yFor(value),
      label: unit === "money" ? quotaValueMoney(value, detail.currency) : quotaValueTokens(value),
    })),
    xTicks: chartXTicks(detail, timeZone, domainStart, domainEnd, nowMS, width, plotLeft, plotRight),
    yMax,
    legend: [],
    inspectionStops: [],
    defaultAtMS: origin?.at_ms ?? null,
    rows: [],
    rowsOmitted: 0,
    ariaLabel: "",
    hasValues: paths.length > 0 || forecastChart !== null || full !== null || official !== null,
    samples,
  };
  if (paths.length) chart.legend.push({ kind: "used", label: "已用" });
  if (forecastChart) chart.legend.push({ kind: "forecast", label: "预测" });
  if (full) chart.legend.push({ kind: "full", label: "用满" });
  if (official) chart.legend.push({ kind: "official", label: "官方" });
  // A hidden table with every half-hour sample would add thousands of rows to
  // a month view. Representative observations keep the text equivalent useful.
  const rowLimit = 48;
  const rowSamples = samples.length <= rowLimit
    ? samples
    : Array.from({ length: rowLimit }, (_, index) => samples[Math.round(index * (samples.length - 1) / (rowLimit - 1))]!);
  chart.rows = rowSamples.map(sample => ({
    kind: "used",
    time: quotaValueWhen(sample.at_ms, nowMS, timeZone, true),
    used: quotaValueAmount(sample.value, unit, detail.currency, true),
    percent: quotaValuePercent(sample.percent),
  }));
  chart.rowsOmitted = samples.length - new Set(rowSamples).size;
  if (forecastChart) {
    chart.rows.push({
      kind: "forecast",
      time: quotaValueWhen(forecastChart.end.at_ms, nowMS, timeZone, true),
      used: quotaValueAmount(forecastChart.end.value, unit, detail.currency, true),
      percent: quotaValuePercent(forecastChart.end.percent),
    });
  }
  // A sample with a numeric value is always inspectable. Ask the reading
  // helper about 现在 only once: checking every sample through it would make a
  // month-window refresh quadratic in the sampling count.
  const stopTimes = [
    ...samples.filter(sample => sample.value !== null).map(sample => sample.at_ms),
    ...(forecastChart ? [forecastChart.end.at_ms] : []),
  ];
  if (nowMS !== origin?.at_ms && quotaValueChartReading(chart, nowMS) !== null) stopTimes.push(nowMS);
  chart.inspectionStops = [...new Set(stopTimes)].sort((a, b) => a - b);
  const usedText = quotaValueAmount(quotaValueUsed(detail, unit), unit, detail.currency, true);
  const fullText = quotaValueAmount(fullValue, unit, detail.currency, true);
  const parts = [`本周期时间图，${quotaValueDate(domainStart, timeZone)} 至 ${quotaValueDate(domainEnd, timeZone)} 重置`];
  if (quotaValueUsed(detail, unit) !== null) parts.push(`已用 ${usedText}`);
  if (fullValue !== null) parts.push(`用满约 ${fullText}`);
  if (official) parts.push(official.label);
  parts.push(quotaValuePace(detail, unit, timeZone).text);
  if (!chart.hasValues) parts.push(unit === "money" ? "没有可用的固定价格时间序列" : "没有可用的 token 时间序列");
  chart.ariaLabel = `${parts.join("。")}。`;
  return chart;
}

export interface QuotaValueReading {
  at_ms: number;
  kind: "used" | "forecast";
  value: number;
  percent: number | null;
  x: number;
  y: number;
  speed: { unit: "hour" | "day"; amount: number | null } | null;
}

function interpolate(from: number, to: number, fraction: number): number {
  return from + (to - from) * fraction;
}

export function quotaValueChartReading(chart: QuotaValueChart, atMS: number): QuotaValueReading | null {
  const domain = Math.max(1, chart.domainEnd - chart.domainStart);
  const x = chart.plotLeft + (clamp(atMS, chart.domainStart, chart.domainEnd) - chart.domainStart) / domain * (chart.plotRight - chart.plotLeft);
  const yFor = (value: number) => chart.plotTop + (1 - clamp(value, 0, chart.yMax) / chart.yMax) * (chart.plotBottom - chart.plotTop);
  for (let index = 0; index < chart.samples.length; index++) {
    const sample = chart.samples[index]!;
    if (Math.abs(sample.at_ms - atMS) < 0.5) {
      if (sample.value === null) return null;
      return { at_ms: sample.at_ms, kind: "used", value: sample.value, percent: sample.percent, x, y: yFor(sample.value), speed: null };
    }
    const next = chart.samples[index + 1];
    if (next && atMS > sample.at_ms && atMS < next.at_ms) {
      if (sample.value === null || next.value === null) return null;
      const fraction = (atMS - sample.at_ms) / Math.max(1, next.at_ms - sample.at_ms);
      const value = interpolate(sample.value, next.value, fraction);
      const percent = sample.percent === null || next.percent === null ? null : interpolate(sample.percent, next.percent, fraction);
      return { at_ms: atMS, kind: "used", value, percent, x, y: yFor(value), speed: null };
    }
  }
  const forecast = chart.forecast;
  if (forecast && atMS > forecast.start.at_ms && atMS <= forecast.end.at_ms) {
    const fraction = (atMS - forecast.start.at_ms) / Math.max(1, forecast.end.at_ms - forecast.start.at_ms);
    const value = interpolate(forecast.start.value, forecast.end.value, fraction);
    let percent: number | null = null;
    if (atMS >= forecast.end.at_ms) {
      percent = forecast.end.percent;
    } else if (forecast.start.percent !== null && forecast.end.percent !== null) {
      percent = interpolate(forecast.start.percent, forecast.end.percent, fraction);
    }
    return { at_ms: atMS, kind: "forecast", value, percent, x, y: yFor(value), speed: forecast.speed };
  }
  return null;
}

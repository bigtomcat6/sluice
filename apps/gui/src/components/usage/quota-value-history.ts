// Data and small layout helpers for the quota-value history card. Values come
// from the Core's per-cycle estimate; the only arithmetic here is the documented
// DeepSeek low/high split and the missing token-capacity fallback.
import type {
  QuotaValueCurrent,
  QuotaValueCycle,
  QuotaValuePeriod,
  QuotaValueResult,
} from "../../control/quota-value-types";
import { formatUsageCompact } from "../../control/usage-display";
import { currencyAmount } from "../../quotapure";

export type QuotaHistoryUnit = "money" | "tokens";
export type QuotaHistoryPriceBasis = "deepseek" | "provider";

export const HISTORY_WIDE_BARS = 12;
export const HISTORY_NARROW_BARS = 7;
export const HISTORY_NARROW_WIDTH = 520;
const ROUNDING = 1e-6;

export interface QuotaHistorySegment {
  key: "used" | "offpeak" | "peak";
  value: number;
  label: string;
}

export interface QuotaHistoryComposition {
  input: number | null;
  cached: number | null;
  output: number | null;
  total: number | null;
}

export interface QuotaHistoryInfoLine {
  label: string;
  value: string;
}

export interface QuotaHistoryRow {
  index: number;
  startMS: number;
  endMS: number;
  inProgress: boolean;
  current: boolean;
  label: string;
  range: string;
  used: number | null;
  usedComplete: boolean;
  segments: QuotaHistorySegment[];
  peak: number | null;
  peakKnown: boolean;
  unused: number | null;
  unusedLabel: "没用完" | "还剩";
  currency: string;
  composition: QuotaHistoryComposition | null;
  partial: boolean;
  lines: QuotaHistoryInfoLine[];
  aria: string;
}

export interface QuotaHistoryTotals {
  used: number | null;
  peak: number | null;
  unused: number | null;
  closed: number;
}

export interface QuotaHistoryView {
  rows: QuotaHistoryRow[];
  totals: QuotaHistoryTotals;
  currency: string;
  basis: QuotaHistoryPriceBasis;
  unit: QuotaHistoryUnit;
  hasPeak: boolean;
  partial: boolean;
}

export interface QuotaHistoryAvailability {
  deepseek: boolean;
  provider: boolean;
}

export interface QuotaHistoryLabelPlacement {
  index: number;
  text: string;
  x: number;
  left: number;
  right: number;
  visible: boolean;
  current: boolean;
}

export interface QuotaHistoryLegendItem {
  key: "used" | "offpeak" | "peak" | "unused";
  label: string;
}

function finite(value: number | null | undefined): value is number {
  return value !== null && value !== undefined && Number.isFinite(value);
}

function safeAmount(value: number | null | undefined): number | null {
  return finite(value) && value >= 0 ? value : null;
}

function textWidth(text: string): number {
  let width = 0;
  for (const character of text) width += /[^\x00-\xff]/.test(character) ? 11 : 6.2;
  return width + 4;
}

export function historyShortPeriod(period: QuotaValuePeriod): boolean {
  return period === "five_hour" || period === "daily";
}

export function historyBarLimit(period: QuotaValuePeriod, width: number): number {
  if (!historyShortPeriod(period)) return Number.POSITIVE_INFINITY;
  const usableWidth = Number.isFinite(width) && width > 0 ? width : HISTORY_NARROW_WIDTH;
  return usableWidth < HISTORY_NARROW_WIDTH ? HISTORY_NARROW_BARS : HISTORY_WIDE_BARS;
}

function displayedCycles(detail: QuotaValueResult, width: number): QuotaValueCycle[] {
  const limit = historyBarLimit(detail.window_info.period, width);
  if (!Number.isFinite(limit) || limit >= detail.cycles.length) return detail.cycles;
  return detail.cycles.slice(-limit);
}

export function historyTitle(unit: QuotaHistoryUnit): string {
  return unit === "money" ? "每个周期值多少钱" : "每个周期用了多少 token";
}

export function historyLegend(unit: QuotaHistoryUnit, basis: QuotaHistoryPriceBasis): QuotaHistoryLegendItem[] {
  if (unit === "tokens") return [{ key: "used", label: "用了" }, { key: "unused", label: "没用完" }];
  if (basis === "provider") return [{ key: "used", label: "用掉" }, { key: "unused", label: "没用完" }];
  return [
    { key: "offpeak", label: "低峰时用掉" },
    { key: "peak", label: "高峰时用掉（贵一倍）" },
    { key: "unused", label: "没用完" },
  ];
}

export function historyFoot(unit: QuotaHistoryUnit, basis: QuotaHistoryPriceBasis): string {
  if (unit === "tokens") return "token 包括输入、缓存命中和输出三类，悬停可以看每个周期的构成。";
  if (basis === "provider") return "按提供商自己的价格算，不分时段。";
  return "按 DeepSeek 官方价算，高峰时段（工作日北京时间 9–12 点、14–18 点）价格是低峰的 2 倍。没用完的部分按低峰价估。";
}

function zoneFormat(ms: number, timeZone: string, options: Intl.DateTimeFormatOptions): string {
  try {
    return new Intl.DateTimeFormat("zh-CN", { timeZone, hourCycle: "h23", ...options }).format(new Date(ms));
  } catch {
    return new Intl.DateTimeFormat("zh-CN", { timeZone: "UTC", hourCycle: "h23", ...options }).format(new Date(ms));
  }
}

export function historyDayLabel(ms: number, timeZone: string): string {
  return zoneFormat(ms, timeZone, { month: "numeric", day: "numeric" });
}

export function historyClockLabel(ms: number, timeZone: string): string {
  return zoneFormat(ms, timeZone, { hour: "2-digit", minute: "2-digit" });
}

export function historyRangeLabel(cycle: QuotaValueCycle, timeZone: string, short: boolean): string {
  if (short) {
    const start = `${historyDayLabel(cycle.start_ms, timeZone)} ${historyClockLabel(cycle.start_ms, timeZone)}`;
    const end = historyDayLabel(cycle.start_ms, timeZone) === historyDayLabel(cycle.end_ms, timeZone)
      ? historyClockLabel(cycle.end_ms, timeZone)
      : `${historyDayLabel(cycle.end_ms, timeZone)} ${historyClockLabel(cycle.end_ms, timeZone)}`;
    return `${start}–${end}`;
  }
  return `${historyDayLabel(cycle.start_ms, timeZone)}–${historyDayLabel(Math.max(cycle.start_ms, cycle.end_ms - 1), timeZone)}`;
}

function zeroUsage(cycle: QuotaValueCycle): boolean {
  return cycle.tokens.total === 0 && !cycle.tokens.missing;
}

// The wire carries actual (A), all-low (L) and all-high (H) DeepSeek values.
// Only when the mapped rates are complete, H is the expected 2x L and A lies
// inside [L,H] can A be split into off-peak and peak contributions. The split
// sums back to A; tiny negative residues are roundoff and clamp to zero.
export function historyDeepSeekSplit(cycle: QuotaValueCycle): { offpeak: number; peak: number } | null {
  const split = cycle.deepseek;
  const zero = zeroUsage(cycle);
  const rawActual = split.value ?? (zero && split.complete ? 0 : null);
  const actual = safeAmount(rawActual);
  if (!split.complete || actual === null) return null;
  let low = safeAmount(split.low);
  let high = safeAmount(split.high);
  if (low === null || high === null) {
    if (!zero || actual !== 0) return null;
    low = 0;
    high = 0;
  }
  const scale = Math.max(1, Math.abs(actual), Math.abs(low), Math.abs(high));
  const epsilon = scale * ROUNDING;
  if (Math.abs(high - 2 * low) > epsilon) return null;
  if (actual < low - epsilon || actual > high + epsilon) return null;
  const offpeak = Math.min(Math.max(2 * low - actual, 0), actual);
  return { offpeak, peak: actual - offpeak };
}

interface ActualMoney {
  used: number | null;
  complete: boolean;
  currency: string;
}

function actualMoney(cycle: QuotaValueCycle, basis: QuotaHistoryPriceBasis): ActualMoney {
  const split = basis === "provider" ? cycle.provider : cycle.deepseek;
  const zero = zeroUsage(cycle);
  const used = safeAmount(split.value ?? (zero && split.complete ? 0 : null));
  return { used, complete: split.complete && used !== null, currency: split.currency };
}

function commonCurrency(cycles: readonly QuotaValueCycle[], basis: QuotaHistoryPriceBasis): string | null {
  let currency = "";
  for (const cycle of cycles) {
    const actual = actualMoney(cycle, basis);
    if (!actual.complete || actual.used === null || !actual.currency) return null;
    if (!currency) currency = actual.currency;
    else if (currency !== actual.currency) return null;
  }
  return currency || null;
}

function allCyclesAvailable(detail: QuotaValueResult, basis: QuotaHistoryPriceBasis, width: number): boolean {
  const cycles = displayedCycles(detail, width);
  return cycles.length > 0 && commonCurrency(cycles, basis) !== null;
}

// DeepSeek official price is the card's default basis; incomplete cycles stay
// visible with partial markers rather than hiding the basis. Provider price is
// offered only when every displayed cycle has a complete provider basis.
export function historyAvailability(detail: QuotaValueResult, width: number): QuotaHistoryAvailability {
  return {
    deepseek: displayedCycles(detail, width).length > 0,
    provider: allCyclesAvailable(detail, "provider", width),
  };
}

export function historyOccupancy(cycle: QuotaValueCycle): number | null {
  if (finite(cycle.used_percent)) {
    return Math.min(1, Math.max(0, cycle.used_percent / 100));
  }
  if (finite(cycle.used) && finite(cycle.limit) && cycle.limit > 0) {
    return Math.min(1, Math.max(0, cycle.used / cycle.limit));
  }
  return null;
}

export function historyOwnTokenEligible(cycle: QuotaValueCycle): boolean {
  return !cycle.flags.some(flag => flag === "low_usage" || flag === "external" || flag === "gap" || flag === "sliding");
}

// detail.current is authoritative for the one open cycle. History may retain an
// in-progress tail after the provider identity changed; only the exact current
// start/end may borrow the current label or its forecast.
function historyCurrent(detail: QuotaValueResult, cycle: QuotaValueCycle): QuotaValueCurrent | null {
  const current = detail.current;
  if (!current || current.cycle.start_ms !== cycle.start_ms || current.cycle.end_ms !== cycle.end_ms) return null;
  return current;
}

// A cycle's own (or pooled) estimate is the token capacity of the whole window,
// so its remaining share is capacity times the unoccupied fraction. Subtracting
// the tracked tokens would count usage before the first sample twice.
export function historyTokenUnused(detail: QuotaValueResult, cycle: QuotaValueCycle): number | null {
  if (cycle.in_progress) {
    return safeAmount(historyCurrent(detail, cycle)?.forecast.remaining_tokens);
  }
  const occupancy = historyOccupancy(cycle);
  const own = cycle.estimate?.tokens?.value;
  if (historyOwnTokenEligible(cycle) && finite(own) && own > 0 && occupancy !== null) {
    return Math.max(0, Math.round(own * (1 - occupancy)));
  }
  const capacity = detail.estimate.combined?.tokens?.value;
  if (finite(capacity) && capacity > 0 && occupancy !== null) {
    return Math.max(0, Math.round(capacity * (1 - occupancy)));
  }
  return null;
}

function amountText(value: number | null, unit: QuotaHistoryUnit, currency: string): string {
  if (value === null) return "未知";
  return unit === "tokens" ? `${formatUsageCompact(value)} tokens` : currencyAmount(value, currency || undefined);
}

function addLines(
  unit: QuotaHistoryUnit,
  basis: QuotaHistoryPriceBasis,
  used: number | null,
  split: { offpeak: number; peak: number } | null,
  unused: number | null,
  inProgress: boolean,
  currency: string,
  composition: QuotaHistoryComposition | null,
): QuotaHistoryInfoLine[] {
  const lines: QuotaHistoryInfoLine[] = [];
  if (unit === "tokens") {
    if (composition) {
      lines.push({ label: "缓存命中", value: composition.cached === null ? "未知" : formatUsageCompact(composition.cached) });
      lines.push({ label: "输入", value: composition.input === null ? "未知" : formatUsageCompact(composition.input) });
      lines.push({ label: "输出", value: composition.output === null ? "未知" : formatUsageCompact(composition.output) });
    } else {
      lines.push({ label: "token 构成", value: "未知" });
    }
    lines.push({ label: inProgress ? "还剩" : "没用完", value: amountText(unused, unit, currency) });
    return lines;
  }
  if (basis === "deepseek" && split) {
    lines.push({ label: "低峰用掉", value: amountText(split.offpeak, unit, currency) });
    lines.push({ label: "高峰用掉", value: amountText(split.peak, unit, currency) });
  } else if (used !== null) {
    lines.push({ label: "用掉", value: amountText(used, unit, currency) });
    if (basis === "deepseek") lines.push({ label: "高峰拆分", value: "不可用" });
  } else {
    lines.push({ label: "用掉", value: "未知" });
  }
  lines.push({ label: inProgress ? "还剩" : "没用完", value: amountText(unused, unit, currency) });
  return lines;
}

function buildRow(
  detail: QuotaValueResult,
  cycle: QuotaValueCycle,
  index: number,
  basis: QuotaHistoryPriceBasis,
  unit: QuotaHistoryUnit,
  timeZone: string,
  short: boolean,
): QuotaHistoryRow {
  const inProgress = cycle.in_progress;
  const current = inProgress && historyCurrent(detail, cycle) !== null;
  const currentLabel = current ? "本周期" : historyDayLabel(cycle.start_ms, timeZone);
  const range = historyRangeLabel(cycle, timeZone, short);
  let used: number | null = null;
  let usedComplete = false;
  let segments: QuotaHistorySegment[] = [];
  let peak: number | null = null;
  let peakKnown = false;
  let unused: number | null = null;
  let currency = "";
  let composition: QuotaHistoryComposition | null = null;
  let partial = false;
  let lines: QuotaHistoryInfoLine[] = [];

  if (unit === "tokens") {
    used = safeAmount(cycle.tokens.total);
    usedComplete = used !== null && !cycle.tokens.missing;
    composition = {
      input: cycle.tokens.input,
      cached: cycle.tokens.cached,
      output: cycle.tokens.output,
      total: cycle.tokens.total,
    };
    if (!usedComplete) partial = true;
    if (composition.input === null || composition.cached === null || composition.output === null) partial = true;
    unused = historyTokenUnused(detail, cycle);
    if (unused === null) partial = true;
    if (used !== null) segments = [{ key: "used", value: used, label: "用了" }];
    lines = addLines(unit, basis, used, null, unused, inProgress, currency, composition);
  } else {
    const actual = actualMoney(cycle, basis);
    used = actual.used;
    usedComplete = actual.complete;
    currency = actual.currency;
    if (!usedComplete) partial = true;
    if (basis === "deepseek") {
      const split = used === null ? null : historyDeepSeekSplit(cycle);
      if (split) {
        segments = [
          { key: "offpeak", value: split.offpeak, label: "低峰用掉" },
          { key: "peak", value: split.peak, label: "高峰用掉" },
        ];
        peak = split.peak;
        peakKnown = true;
      } else if (used !== null) {
        segments = [{ key: "used", value: used, label: "用掉" }];
        partial = true;
      }
    } else if (used !== null) {
      segments = [{ key: "used", value: used, label: "用掉" }];
    }
    const split = basis === "provider" ? cycle.provider : cycle.deepseek;
    unused = safeAmount(split.unused);
    if (unused === null) partial = true;
    const separated = basis === "deepseek" && peakKnown && peak !== null
      ? { offpeak: segments[0]!.value, peak }
      : null;
    lines = addLines(unit, basis, used, separated, unused, inProgress, currency, null);
  }

  const shownLines = [...lines];
  const ariaParts = [range, ...shownLines.map(line => `${line.label} ${line.value}`)];
  if (partial) ariaParts.push("数据不完整");
  return {
    index,
    startMS: cycle.start_ms,
    endMS: cycle.end_ms,
    inProgress,
    current,
    label: currentLabel,
    range,
    used,
    usedComplete,
    segments,
    peak,
    peakKnown,
    unused,
    unusedLabel: inProgress ? "还剩" : "没用完",
    currency,
    composition,
    partial,
    lines: shownLines,
    aria: ariaParts.join("，"),
  };
}

function sum(values: readonly number[]): number {
  return values.reduce((total, value) => total + value, 0);
}

export function historyRows(
  detail: QuotaValueResult,
  unit: QuotaHistoryUnit,
  basis: QuotaHistoryPriceBasis,
  width: number,
  timeZone: string,
): QuotaHistoryView {
  const short = historyShortPeriod(detail.window_info.period);
  const cycles = displayedCycles(detail, width);
  const rows = cycles.map((cycle, index) => buildRow(detail, cycle, index, basis, unit, timeZone, short));
  const hasPeak = unit === "money" && basis === "deepseek";
  let currency = "";
  if (unit === "money" && rows.length > 0) {
    const first = rows[0]!.currency;
    if (first && rows.every(row => row.currency === first)) currency = first;
  }
  const usedValues = rows.map(row => row.used);
  const peakValues = rows.map(row => row.peak);
  const closed = rows.filter(row => !row.inProgress);
  const used = usedValues.length && rows.every(row => row.usedComplete && row.used !== null)
    ? sum(usedValues as number[])
    : null;
  const peak = hasPeak && peakValues.length && rows.every(row => row.peakKnown && row.peak !== null) ? sum(peakValues as number[]) : null;
  const unused = closed.length > 0 && closed.every(row => row.unused !== null) ? sum(closed.map(row => row.unused as number)) : null;
  const currencyKnown = unit === "tokens" || currency !== "" || rows.length === 0;
  const totals: QuotaHistoryTotals = {
    used: currencyKnown ? used : null,
    peak: currencyKnown ? peak : null,
    unused: currencyKnown ? unused : null,
    closed: closed.length,
  };
  const partial = rows.some(row => row.partial) ||
    totals.used === null ||
    (hasPeak && totals.peak === null) ||
    (closed.length > 0 && totals.unused === null);
  return { rows, totals, currency, basis, unit, hasPeak, partial };
}

export function historySummary(view: QuotaHistoryView): string {
  const count = view.rows.length;
  if (!count) return "还没有可显示的周期。";
  const used = view.totals.used;
  if (used === null) return `最近 ${count} 个周期里有周期用掉数据不完整，合计已省略。`;
  const money = view.unit === "money";
  const usedText = money ? currencyAmount(used, view.currency || undefined) : `${formatUsageCompact(used)} tokens`;
  let text = `最近 ${count} 个周期一共${money ? "用掉" : "用了"} ${usedText}`;
  if (view.hasPeak) {
    text += view.totals.peak === null
      ? "（高峰拆分数据不完整，未合计）"
      : `（其中高峰 ${currencyAmount(view.totals.peak, view.currency || undefined)}）`;
  }
  if (view.totals.closed === 0) {
    text += "，本周期还没结束，没用完不计入合计";
  } else if (view.totals.unused === null) {
    text += "，部分周期没用完的值未知，未合计";
  } else {
    text += `，没用完的约 ${money ? currencyAmount(view.totals.unused, view.currency || undefined) : formatUsageCompact(view.totals.unused)}`;
  }
  return `${text}。`;
}

export function historyAxisTicks(max: number, count = 3): number[] {
  if (!Number.isFinite(max) || max <= 0) return [0];
  const raw = max / Math.max(1, count);
  const magnitude = 10 ** Math.floor(Math.log10(raw));
  const fraction = raw / magnitude;
  const step = (fraction <= 1 ? 1 : fraction <= 2 ? 2 : fraction <= 2.5 ? 2.5 : fraction <= 5 ? 5 : 10) * magnitude;
  const ticks: number[] = [];
  for (let value = 0; value <= max + step * 1e-9 && ticks.length < 16; value += step) ticks.push(Number(value.toFixed(10)));
  if (ticks.length === 0) ticks.push(0);
  if (ticks[ticks.length - 1]! < max) ticks.push(Number((ticks[ticks.length - 1]! + step).toFixed(10)));
  return ticks;
}

export function historyAxisValue(value: number, unit: QuotaHistoryUnit, currency: string): string {
  if (unit === "tokens") return formatUsageCompact(value);
  if (Math.abs(value) < 1000) return currencyAmount(value, currency || undefined);
  return `${formatUsageCompact(value)}${currency ? ` ${currency}` : ""}`;
}

// Place labels from right to left, always keeping the current cycle, and skip
// any label whose box would touch an already placed one. Repeated dates are
// shown once; the per-bar accessible names still carry every period.
export function historyLabelPlacements(
  rows: readonly Pick<QuotaHistoryRow, "label" | "current">[],
  plotLeft: number,
  plotWidth: number,
): QuotaHistoryLabelPlacement[] {
  const count = rows.length;
  if (!count) return [];
  const step = plotWidth / Math.max(1, count);
  const placements = rows.map((row, index) => {
    const half = textWidth(row.label) / 2;
    const center = plotLeft + step * (index + 0.5);
    const x = Math.min(Math.max(center, plotLeft + half), plotLeft + plotWidth - half);
    return {
      index,
      text: row.label,
      x,
      left: x - half,
      right: x + half,
      visible: false,
      current: row.current,
    };
  });
  const order = [...placements].sort((a, b) => Number(b.current) - Number(a.current) || b.index - a.index);
  const kept: QuotaHistoryLabelPlacement[] = [];
  for (const placement of order) {
    if (kept.some(item => item.text === placement.text)) continue;
    if (kept.some(item => placement.left < item.right + 4 && placement.right > item.left - 4)) continue;
    placement.visible = true;
    kept.push(placement);
  }
  return placements;
}

// Presentation for the "开几条最快" card. The Core owns the verdict kind and
// its best point; this module only maps that decision to approved copy and
// places the two series on one shared tok/s axis.
import type { UsageConcurrencyLevel, UsageConcurrencyDetail } from "../../control/concurrency-types";
import {
  usageConcurrencyAxis,
  usageConcurrencyDecimal,
  usageConcurrencyDuration,
  usageConcurrencyLevelLabel,
  usageConcurrencyLevelTitle,
  usageConcurrencyTok,
} from "./usage-concurrency-format";

const CHART_HEIGHT = 336;
const PLOT_LEFT = 52;
const PLOT_RIGHT_GAP = 96;
const PLOT_TOP = 26;
const PLOT_BOTTOM = 238;
const SAMPLE_TOP = 292;
const SAMPLE_BOTTOM = 320;
const ENOUGH_MS = 10 * 60 * 1000;

export type ConcurrencySet = "today" | "avg72";
export type ConcurrencyKey = "total" | "line";

export interface ConcurrencyLevelPoint {
  concurrency: number;
  value: number | null;
  x: number;
  y: number | null;
  enough: boolean;
  hollow: boolean;
}

export interface ConcurrencyLevelSegment {
  fromK: number;
  toK: number;
  d: string;
  faded: boolean;
}

export interface ConcurrencyLevelSeries {
  set: ConcurrencySet;
  key: ConcurrencyKey;
  points: ConcurrencyLevelPoint[];
  segments: ConcurrencyLevelSegment[];
}

export interface ConcurrencyLevelChart {
  width: number;
  height: number;
  plotLeft: number;
  plotRight: number;
  plotTop: number;
  plotBottom: number;
  sampleTop: number;
  sampleBottom: number;
  maxK: number;
  yMax: number;
  series: ConcurrencyLevelSeries[];
  xTicks: { concurrency: number; label: string; x: number }[];
  yTicks: { value: number; label: string; y: number }[];
  bars: { concurrency: number; x: number; y: number; width: number; height: number; opacity: number }[];
  hits: { concurrency: number; x: number; width: number }[];
  best: {
    concurrency: number;
    value: number;
    x: number;
    y: number;
    label: string;
    labelX: number;
    labelY: number;
    anchor: "middle";
  } | null;
  limit: {
    concurrency: number;
    x: number;
    label: string;
    labelX: number;
    labelY: number;
    anchor: "start" | "end";
  } | null;
  ariaLabel: string;
}

export interface ConcurrencyLevelTipRow {
  total: string;
  line: string;
  sample: string;
  enough: boolean;
}

export interface ConcurrencyLevelTip {
  title: string;
  today: ConcurrencyLevelTipRow | null;
  avg72: ConcurrencyLevelTipRow | null;
}

export interface ConcurrencyLevelTableRow {
  concurrency: number;
  todayTotal: string;
  todayLine: string;
  todaySample: string;
  avgTotal: string;
  avgLine: string;
  avgSample: string;
}

const SINGLE_VERDICT = "这 72 小时里这个账号基本只有 1 条线在跑，还看不出并行的影响。";

function enoughLevels(levels: readonly UsageConcurrencyLevel[]): UsageConcurrencyLevel[] {
  return levels.filter(level => level.enough).sort((left, right) => left.concurrency - right.concurrency);
}

export function usageConcurrencyLevelVerdict(detail: UsageConcurrencyDetail): string {
  const verdict = detail.verdict;
  if (verdict.kind === "single" || verdict.best === null) return SINGLE_VERDICT;
  const bestTotal = usageConcurrencyTok(verdict.best_total_tps);
  if (verdict.kind === "at_limit") {
    const limit = detail.limit_concurrency;
    return `已经开到并发上限 ${limit ?? verdict.best} 条，总速度还在涨，可以试着调高上限。`;
  }
  if (verdict.kind === "saturated_drop") {
    return `开到 ${verdict.best} 条总速度就到顶了（约 ${bestTotal} tok/s）；再多开，每条线变慢，总速度反而下降。`;
  }
  if (verdict.kind === "saturated_flat") {
    return `开到 ${verdict.best} 条总速度就基本到顶（约 ${bestTotal} tok/s），再多开只会让每条线变慢。`;
  }
  if (verdict.kind === "scaling_flat") {
    return `开到 ${verdict.best} 条为止每条线几乎不降速，总速度一直在涨（${bestTotal} tok/s），还没摸到这个账号的上限。`;
  }
  const enough = enoughLevels(detail.avg72.levels);
  const first = enough[0], last = enough.at(-1);
  return `开到 ${verdict.best} 条为止总速度还在涨，但每条线已经从 ${usageConcurrencyTok(first?.line_tps)} 降到 ${usageConcurrencyTok(last?.line_tps)} tok/s。`;
}

export function usageConcurrencyLevelSubtitle(detail: UsageConcurrencyDetail): string {
  const today = detail.today.summary, average = detail.avg72.summary;
  if (today.busy_ms < ENOUGH_MS) return "当天样本太少，先只看 72 小时平均。";
  let comparison = "暂时没法比较";
  if (today.line_tps !== null && average.line_tps !== null && average.line_tps > 0) {
    const ratio = today.line_tps / average.line_tps;
    const percent = (ratio - 1) * 100;
    // Compare the unrounded band so 5% remains "about the same"; the rounded
    // value is only the displayed wording. The tiny tolerance absorbs the
    // division's representation error at the inclusive boundary.
    const withinBand = Math.abs(ratio - 1) <= 0.05 + Number.EPSILON * 8;
    comparison = withinBand ? "和 72 小时平均差不多" : ratio < 1 ? `比 72 小时平均慢 ${Math.round(-percent)}%` : `比 72 小时平均快 ${Math.round(percent)}%`;
  }
  return `当天每条线平均 ${usageConcurrencyTok(today.line_tps)} tok/s，${comparison}；忙的时候平均 ${usageConcurrencyDecimal(today.avg_concurrency)} 条同时在跑（72 小时平均 ${usageConcurrencyDecimal(average.avg_concurrency)} 条）。`;
}

function buildSeries(
  set: ConcurrencySet,
  key: ConcurrencyKey,
  levels: readonly UsageConcurrencyLevel[],
  x: (value: number) => number,
  y: (value: number) => number,
): ConcurrencyLevelSeries {
  const sorted = [...levels].sort((left, right) => left.concurrency - right.concurrency);
  const points = sorted.map(level => {
    const value = key === "total" ? level.total_tps : level.line_tps;
    return {
      concurrency: level.concurrency,
      value,
      x: x(level.concurrency),
      y: value === null ? null : y(value),
      enough: level.enough,
      hollow: !level.enough,
    };
  });
  const segments: ConcurrencyLevelSegment[] = [];
  for (let index = 1; index < points.length; index++) {
    const from = points[index - 1]!, to = points[index]!;
    if (from.value === null || to.value === null || from.y === null || to.y === null) continue;
    segments.push({
      fromK: from.concurrency,
      toK: to.concurrency,
      d: `M${from.x.toFixed(1)} ${from.y.toFixed(1)}L${to.x.toFixed(1)} ${to.y.toFixed(1)}`,
      faded: !from.enough || !to.enough,
    });
  }
  return { set, key, points, segments };
}

export function usageConcurrencyLevelChart(detail: UsageConcurrencyDetail, width = 760): ConcurrencyLevelChart {
  const chartWidth = Math.max(320, width);
  const plotLeft = PLOT_LEFT;
  const plotRight = Math.max(plotLeft + 80, chartWidth - PLOT_RIGHT_GAP);
  const plotTop = PLOT_TOP;
  const plotBottom = PLOT_BOTTOM;
  const levels = [...detail.avg72.levels, ...detail.today.levels].filter(level => level.concurrency >= 1);
  const maxK = Math.max(1, ...levels.map(level => level.concurrency));
  const x = (concurrency: number) => plotLeft + (concurrency - 0.5) / maxK * (plotRight - plotLeft);
  const allValues = levels.flatMap(level => [level.total_tps, level.line_tps ?? 0]);
  const axis = usageConcurrencyAxis(Math.max(1, ...allValues), 1.1);
  const y = (value: number) => plotBottom - Math.min(value, axis.max) / axis.max * (plotBottom - plotTop);

  const series = [
    buildSeries("avg72", "total", detail.avg72.levels, x, y),
    buildSeries("avg72", "line", detail.avg72.levels, x, y),
    buildSeries("today", "total", detail.today.levels, x, y),
    buildSeries("today", "line", detail.today.levels, x, y),
  ];

  const bestLevel = detail.verdict.best === null ? null : detail.avg72.levels.find(level => level.concurrency === detail.verdict.best) ?? null;
  const bestValue = detail.verdict.best_total_tps ?? bestLevel?.total_tps ?? null;
  let best: ConcurrencyLevelChart["best"] = null;
  if (detail.verdict.best !== null && bestValue !== null) {
    const kind = detail.verdict.kind;
    const prefix = kind === "scaling_flat" || kind === "scaling_slowing" || kind === "at_limit" ? "最高" : "到顶";
    const bestX = x(detail.verdict.best), bestY = y(bestValue);
    best = {
      concurrency: detail.verdict.best,
      value: bestValue,
      x: bestX,
      y: bestY,
      label: `${prefix} ${usageConcurrencyTok(bestValue)}`,
      labelX: bestX,
      labelY: bestY - 14 > plotTop + 8 ? bestY - 14 : bestY + 18,
      anchor: "middle",
    };
  }

  const limitValue = detail.limit_concurrency;
  const limitX = limitValue === null ? null : Math.min(plotRight, Math.max(plotLeft, x(limitValue)));
  const limit = limitValue === null || limitX === null ? null : {
    concurrency: limitValue,
    x: limitX,
    label: `并发上限 ${limitValue}`,
    labelX: limitX > plotRight - 92 ? limitX - 6 : limitX + 6,
    labelY: plotTop + 12,
    anchor: limitX > plotRight - 92 ? "end" as const : "start" as const,
  };

  const maxSample = Math.max(1, ...detail.avg72.levels.map(level => level.sample_ms));
  const band = (plotRight - plotLeft) / maxK;
  const barWidth = Math.min(24, band * 0.45);
  const bars = [...detail.avg72.levels].sort((left, right) => left.concurrency - right.concurrency).map(level => {
    const height = level.sample_ms <= 0 ? 0 : Math.max(2, level.sample_ms / maxSample * (SAMPLE_BOTTOM - SAMPLE_TOP));
    return {
      concurrency: level.concurrency,
      x: x(level.concurrency) - barWidth / 2,
      y: SAMPLE_BOTTOM - height,
      width: barWidth,
      height,
      opacity: level.enough ? 0.55 : 0.2,
    };
  });

  return {
    width: chartWidth,
    height: CHART_HEIGHT,
    plotLeft,
    plotRight,
    plotTop,
    plotBottom,
    sampleTop: SAMPLE_TOP,
    sampleBottom: SAMPLE_BOTTOM,
    maxK,
    yMax: axis.max,
    series,
    xTicks: Array.from({ length: maxK }, (_, index) => {
      const concurrency = index + 1;
      return { concurrency, label: usageConcurrencyLevelLabel(concurrency), x: x(concurrency) };
    }),
    yTicks: Array.from({ length: Math.round(axis.max / axis.step) + 1 }, (_, index) => {
      const value = Math.min(axis.max, index * axis.step);
      return { value, label: String(value), y: y(value) };
    }),
    bars,
    hits: [...new Set(levels.map(level => level.concurrency))].sort((left, right) => left - right).map(concurrency => ({
      concurrency,
      x: x(concurrency) - band / 2,
      width: band,
    })),
    best,
    limit,
    ariaLabel: "总速度和每条线速度随并行数的变化，使用左右方向键查看每一档",
  };
}

function tipRow(level: UsageConcurrencyLevel | undefined): ConcurrencyLevelTipRow | null {
  if (!level) return null;
  return {
    total: `${usageConcurrencyTok(level.total_tps)} tok/s`,
    line: level.line_tps === null ? "—" : `${usageConcurrencyTok(level.line_tps)} tok/s`,
    sample: usageConcurrencyDuration(level.sample_ms),
    enough: level.enough,
  };
}

export function usageConcurrencyLevelTip(detail: UsageConcurrencyDetail, concurrency: number): ConcurrencyLevelTip {
  return {
    title: usageConcurrencyLevelTitle(concurrency),
    today: tipRow(detail.today.levels.find(level => level.concurrency === concurrency)),
    avg72: tipRow(detail.avg72.levels.find(level => level.concurrency === concurrency)),
  };
}

function tipSummary(row: ConcurrencyLevelTipRow | null): string {
  if (!row) return "没有这个并行数";
  return `总速度 ${row.total}，每条线 ${row.line}，样本 ${row.sample}${row.enough ? "" : "，样本太少，仅供参考"}`;
}

// The focus control carries both periods' numbers: the tooltip is also a
// tooltip, not the only place those values exist.
export function usageConcurrencyLevelAria(detail: UsageConcurrencyDetail, concurrency: number): string {
  const tip = usageConcurrencyLevelTip(detail, concurrency);
  return [
    tip.title,
    `当天${tipSummary(tip.today)}`,
    `72 小时平均${tipSummary(tip.avg72)}`,
    "使用左右方向键查看",
  ].join("；");
}

export function usageConcurrencyLevelTable(detail: UsageConcurrencyDetail): { rows: ConcurrencyLevelTableRow[] } {
  const keys = [...new Set([...detail.today.levels, ...detail.avg72.levels].map(level => level.concurrency))].sort((left, right) => left - right);
  return {
    rows: keys.map(concurrency => {
      const today = detail.today.levels.find(level => level.concurrency === concurrency);
      const average = detail.avg72.levels.find(level => level.concurrency === concurrency);
      return {
        concurrency,
        todayTotal: today ? usageConcurrencyTok(today.total_tps) : "—",
        todayLine: today ? usageConcurrencyTok(today.line_tps) : "—",
        todaySample: today ? usageConcurrencyDuration(today.sample_ms) : "—",
        avgTotal: average ? usageConcurrencyTok(average.total_tps) : "—",
        avgLine: average ? usageConcurrencyTok(average.line_tps) : "—",
        avgSample: average ? usageConcurrencyDuration(average.sample_ms) : "—",
      };
    }),
  };
}

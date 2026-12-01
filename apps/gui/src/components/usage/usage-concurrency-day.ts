// Presentation for the "当天的变化" card. Everything here is today's own
// data: each bucket covers 30 minutes, gaps stay gaps, and the reference lines
// are the Core's summary values rather than anything re-derived here.
import type { UsageConcurrencyDetail } from "../../control/concurrency-types";
import { usageClock } from "../../control/usage-display";
import {
  USAGE_CONCURRENCY_BUCKET_MS,
  usageConcurrencyAxis,
  usageConcurrencyDecimal,
  usageConcurrencyDuration,
  usageConcurrencyLocalInstant,
  usageConcurrencyNextDayStart,
  usageConcurrencyTok,
} from "./usage-concurrency-format";

const MINUTE_MS = 60 * 1000;
const CHART_HEIGHT = 372;
const PLOT_LEFT = 56;
const PLOT_RIGHT_GAP = 100;
const PLOT_TOP = 26;
const PLOT_BOTTOM = 220;
const CONC_TOP = 268;
const CONC_BOTTOM = 330;

export interface DayPoint {
  index: number;
  start_ms: number;
  x: number;
  value: number | null;
  y: number | null;
  busy_ms: number;
  avg_concurrency: number | null;
}

export interface DayPath {
  from: number;
  to: number;
  d: string;
}

export interface DayIsolated {
  index: number;
  x: number;
  y: number;
  value: number;
}

export interface DaySeries {
  points: DayPoint[];
  paths: DayPath[];
  isolated: DayIsolated[];
}

export interface DayAverage {
  key: "total" | "line";
  value: number;
  y: number;
  label: string;
  labelX: number;
  labelY: number;
}

export interface DayBar {
  index: number;
  value: number;
  x: number;
  y: number;
  width: number;
  height: number;
}

export interface DayHit {
  index: number;
  x: number;
  width: number;
}

export interface DayChart {
  width: number;
  height: number;
  dayStart: number;
  dayEnd: number;
  bucketWidth: number;
  plotLeft: number;
  plotRight: number;
  plotTop: number;
  plotBottom: number;
  concTop: number;
  concBottom: number;
  p95: number;
  yMax: number;
  total: DaySeries;
  line: DaySeries;
  averages: DayAverage[];
  bars: DayBar[];
  hits: DayHit[];
  concMax: number;
  concurrencyAverage: { value: number; y: number; label: string } | null;
  limit: { value: number; y: number; label: string } | null;
  xTicks: { hour: number; label: string; x: number }[];
  yTicks: { value: number; label: string; y: number }[];
}

export interface DayTip {
  title: string;
  rows: { label: string; value: string }[];
}

function speed(value: number | null): string {
  return value === null ? "—" : `${usageConcurrencyTok(value)} tok/s`;
}

export function usageConcurrencyDayVerdict(detail: UsageConcurrencyDetail): string {
  const summary = detail.today.summary;
  return `当天跑了 ${usageConcurrencyDuration(summary.busy_ms)}，跑的时候平均 ${usageConcurrencyDecimal(summary.avg_concurrency)} 条同时在跑，总速度 ${speed(summary.total_tps)}，每条线 ${speed(summary.line_tps)}。`;
}

function p95(values: number[]): number {
  if (!values.length) return 0;
  const sorted = [...values].sort((left, right) => left - right);
  return sorted[Math.min(sorted.length - 1, Math.ceil(sorted.length * 0.95) - 1)]!;
}

function daySeries(
  detail: UsageConcurrencyDetail,
  key: "total" | "line",
  x: (ms: number) => number,
  y: (value: number) => number,
  yMax: number,
): DaySeries {
  const points = detail.today.series.map((bucket, index) => {
    const value = key === "total" ? bucket.total_tps : bucket.line_tps;
    return {
      index,
      start_ms: bucket.start_ms,
      x: x(bucket.start_ms + USAGE_CONCURRENCY_BUCKET_MS / 2),
      value,
      y: value === null ? null : y(Math.max(0, Math.min(value, yMax))),
      busy_ms: bucket.busy_ms,
      avg_concurrency: bucket.avg_concurrency,
    };
  });

  const paths: DayPath[] = [];
  const isolated: DayIsolated[] = [];
  let run: { index: number; x: number; y: number }[] = [];
  const flush = () => {
    if (run.length === 0) return;
    if (run.length === 1) {
      const point = run[0]!;
      const value = points[point.index]!.value;
      if (value !== null) isolated.push({ index: point.index, x: point.x, y: point.y, value });
    } else {
      const d = run.map((point, index) => `${index === 0 ? "M" : "L"}${point.x.toFixed(1)} ${point.y.toFixed(1)}`).join("");
      paths.push({ from: run[0]!.index, to: run.at(-1)!.index, d });
    }
    run = [];
  };
  for (const point of points) {
    if (point.value === null || point.y === null) flush();
    else run.push({ index: point.index, x: point.x, y: point.y });
  }
  flush();
  return { points, paths, isolated };
}

export function usageConcurrencyDayChart(detail: UsageConcurrencyDetail, timeZone: string, width = 760): DayChart {
  const chartWidth = Math.max(320, width);
  const plotLeft = PLOT_LEFT;
  const plotRight = Math.max(plotLeft + 80, chartWidth - PLOT_RIGHT_GAP);
  const dayStart = detail.day.from_ms;
  const dayEnd = usageConcurrencyNextDayStart(dayStart, timeZone);
  const domainEnd = Math.max(dayStart + 1, dayEnd);
  const x = (ms: number) => {
    const elapsed = Math.min(domainEnd, Math.max(dayStart, ms)) - dayStart;
    return plotLeft + elapsed / (domainEnd - dayStart) * (plotRight - plotLeft);
  };
  const bucketWidth = (plotRight - plotLeft) * USAGE_CONCURRENCY_BUCKET_MS / (domainEnd - dayStart);

  const values = detail.today.series.flatMap(bucket => [bucket.total_tps, bucket.line_tps])
    .filter((value): value is number => value !== null && Number.isFinite(value) && value >= 0);
  const averageTotal = detail.today.summary.total_tps;
  const averageLine = detail.today.summary.line_tps;
  const axis = usageConcurrencyAxis(
    Math.max(1, p95(values), averageTotal ?? 0, averageLine ?? 0),
    1.15,
  );
  const yPrice = (value: number) => PLOT_BOTTOM - Math.max(0, Math.min(value, axis.max)) / axis.max * (PLOT_BOTTOM - PLOT_TOP);

  const total = daySeries(detail, "total", x, yPrice, axis.max);
  const line = daySeries(detail, "line", x, yPrice, axis.max);

  const averages: DayAverage[] = [];
  if (averageTotal !== null) averages.push({ key: "total", value: averageTotal, y: yPrice(averageTotal), label: `平均 ${usageConcurrencyTok(averageTotal)}`, labelX: plotRight + 8, labelY: yPrice(averageTotal) + 4 });
  if (averageLine !== null) averages.push({ key: "line", value: averageLine, y: yPrice(averageLine), label: `平均 ${usageConcurrencyTok(averageLine)}`, labelX: plotRight + 8, labelY: yPrice(averageLine) + 4 });
  if (averages.length === 2) {
    const gap = Math.abs(averages[0]!.labelY - averages[1]!.labelY);
    if (gap < 14) {
      const upper = averages[0]!.labelY < averages[1]!.labelY ? 0 : 1;
      averages[upper]!.labelY = Math.max(PLOT_TOP + 8, averages[upper]!.labelY - (14 - gap));
    }
  }

  const summaryAverage = detail.today.summary.avg_concurrency;
  const limitValue = detail.limit_concurrency;
  const concMax = Math.max(
    2,
    Math.ceil(Math.max(
      summaryAverage ?? 0,
      limitValue ?? 0,
      ...detail.today.series.map(bucket => bucket.avg_concurrency ?? 0),
    )),
  );
  const yConc = (value: number) => CONC_BOTTOM - Math.max(0, Math.min(value, concMax)) / concMax * (CONC_BOTTOM - CONC_TOP);
  const barWidth = Math.max(1, Math.min(24, bucketWidth * 0.55));
  const bars = detail.today.series.flatMap((bucket, index) => {
    if (bucket.avg_concurrency === null || bucket.avg_concurrency <= 0) return [];
    const point = total.points[index]!;
    const top = yConc(bucket.avg_concurrency);
    return [{
      index,
      value: bucket.avg_concurrency,
      x: point.x - barWidth / 2,
      y: top,
      width: barWidth,
      height: CONC_BOTTOM - top,
    }];
  });
  const hits = total.points.map(point => ({
    index: point.index,
    x: point.x - bucketWidth / 2,
    width: bucketWidth,
  }));
  const concurrencyAverage = summaryAverage === null ? null : {
    value: summaryAverage,
    y: yConc(summaryAverage),
    label: `平均 ${usageConcurrencyDecimal(summaryAverage)} 条`,
  };
  const limit = limitValue === null ? null : {
    value: limitValue,
    y: yConc(limitValue),
    label: `上限 ${limitValue}`,
  };

  return {
    width: chartWidth,
    height: CHART_HEIGHT,
    dayStart,
    dayEnd,
    bucketWidth,
    plotLeft,
    plotRight,
    plotTop: PLOT_TOP,
    plotBottom: PLOT_BOTTOM,
    concTop: CONC_TOP,
    concBottom: CONC_BOTTOM,
    p95: p95(values),
    yMax: axis.max,
    total,
    line,
    averages,
    bars,
    hits,
    concMax,
    concurrencyAverage,
    limit,
    xTicks: Array.from({ length: 9 }, (_, index) => {
      const hour = index * 3;
      const label = `${String(hour).padStart(2, "0")}:00`;
      // The chart ends here even if the next local midnight is skipped.
      if (hour === 24) return { hour, label, x: plotRight };
      const instant = usageConcurrencyLocalInstant(dayStart, hour, timeZone);
      return {
        hour,
        label,
        x: instant === null || instant < dayStart || instant > dayEnd ? plotLeft : x(instant),
      };
    }),
    yTicks: Array.from({ length: Math.round(axis.max / axis.step) + 1 }, (_, index) => {
      const value = Math.min(axis.max, index * axis.step);
      return { value, label: String(value), y: yPrice(value) };
    }),
  };
}

export function usageConcurrencyDayTip(detail: UsageConcurrencyDetail, index: number, timeZone: string): DayTip {
  const bucket = detail.today.series[index];
  if (!bucket) return { title: "—", rows: [] };
  const title = `${usageClock(bucket.start_ms, timeZone)}–${usageClock(bucket.start_ms + USAGE_CONCURRENCY_BUCKET_MS, timeZone)}`;
  if (bucket.busy_ms <= 0) return { title, rows: [{ label: "时长", value: "没有请求" }] };
  if (bucket.busy_ms < MINUTE_MS) return { title, rows: [{ label: "时长", value: "只跑了不到 1 分钟" }] };
  return {
    title,
    rows: [
      { label: "跑了", value: usageConcurrencyDuration(bucket.busy_ms) },
      { label: "平均", value: bucket.avg_concurrency === null ? "—" : `${usageConcurrencyDecimal(bucket.avg_concurrency)} 条同时在跑` },
      { label: "总速度", value: speed(bucket.total_tps) },
      { label: "每条线", value: speed(bucket.line_tps) },
    ],
  };
}

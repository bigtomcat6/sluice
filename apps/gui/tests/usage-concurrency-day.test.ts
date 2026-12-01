// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  usageConcurrencyDayChart,
  usageConcurrencyDayTip,
  usageConcurrencyDayVerdict,
} from "../src/components/usage/usage-concurrency-day";
import type { UsageConcurrencyBucket, UsageConcurrencyDetail } from "../src/control/concurrency-types";
import { concurrencyBucket, concurrencyDetail, concurrencySummary } from "./usage-concurrency-fixture";

const MINUTE = 60_000;
const DAY0 = Date.parse("2026-11-25T00:00:00.000Z");
const AS_OF = DAY0 + 20 * 60 * MINUTE;
const SANTIAGO = "America/Santiago";

function dayDetail(buckets: UsageConcurrencyBucket[], overrides: Partial<UsageConcurrencyDetail> = {}): UsageConcurrencyDetail {
  return concurrencyDetail({
    as_of_ms: AS_OF,
    window: { from_ms: DAY0 - 72 * 60 * MINUTE, to_ms: AS_OF },
    day: { from_ms: DAY0, to_ms: AS_OF },
    today: { levels: [], summary: concurrencySummary(), series: buckets },
    ...overrides,
  });
}

function buckets(values: (number | null)[], start = DAY0): UsageConcurrencyBucket[] {
  return values.map((value, index) => concurrencyBucket(start + index * 30 * MINUTE, {
    total_tps: value,
    line_tps: value === null ? null : value - 20,
  }));
}

describe("concurrency day verdict", () => {
  it("uses only today's summary and never mixes in the 72-hour average", () => {
    const detail = dayDetail([], { today: { levels: [], summary: concurrencySummary(), series: [] } });
    const text = usageConcurrencyDayVerdict(detail);
    expect(text).toBe("当天跑了 2.8 小时，跑的时候平均 2.35 条同时在跑，总速度 230 tok/s，每条线 114 tok/s。");
    expect(text).not.toContain("72");
  });

  it("keeps unknown summary values explicit as a dash", () => {
    const detail = dayDetail([], {
      today: {
        levels: [],
        summary: concurrencySummary({ busy_ms: 0, avg_concurrency: null, total_tps: null, line_tps: null }),
        series: [],
      },
    });
    expect(usageConcurrencyDayVerdict(detail)).toBe("当天跑了 0 分钟，跑的时候平均 — 条同时在跑，总速度 —，每条线 —。");
  });
});

describe("concurrency day chart", () => {
  it("draws both average lines from today's summary and spreads close labels", () => {
    const detail = dayDetail(buckets([120, 118, 116]), {
      today: { levels: [], summary: concurrencySummary({ total_tps: 120, line_tps: 114 }), series: buckets([120, 118, 116]) },
    });
    const chart = usageConcurrencyDayChart(detail, "UTC", 760);
    expect(chart.yMax).toBe(150);
    expect(chart.yTicks.map(tick => tick.value)).toEqual([0, 50, 100, 150]);
    expect(chart.averages.map(item => [item.key, item.value, item.label])).toEqual([
      ["total", 120, "平均 120"],
      ["line", 114, "平均 114"],
    ]);
    expect(Math.abs(chart.averages[0]!.labelY - chart.averages[1]!.labelY)).toBeGreaterThanOrEqual(14);
  });

  it("breaks a line at null and draws an isolated point when both neighbours are null", () => {
    const split = dayDetail(buckets([100, null, 120, 130]));
    const splitChart = usageConcurrencyDayChart(split, "UTC", 760);
    expect(splitChart.total.paths).toHaveLength(1);
    expect(splitChart.total.paths[0]!.from).toBe(2);
    expect(splitChart.total.paths[0]!.to).toBe(3);
    expect(splitChart.total.isolated.map(point => point.index)).toEqual([0]);

    const isolated = dayDetail(buckets([null, 100, null]));
    const isolatedChart = usageConcurrencyDayChart(isolated, "UTC", 760);
    expect(isolatedChart.total.paths).toHaveLength(0);
    expect(isolatedChart.total.isolated).toHaveLength(1);
    expect(isolatedChart.total.isolated[0]).toMatchObject({ index: 1, value: 100 });
  });

  it("takes the y ceiling from p95 and the average lines and clamps values above it", () => {
    const values = [...Array.from({ length: 24 }, (_, index) => 10 + index), 5000];
    const detail = dayDetail(buckets(values), {
      today: { levels: [], summary: concurrencySummary({ total_tps: 200, line_tps: 150 }), series: buckets(values) },
    });
    const chart = usageConcurrencyDayChart(detail, "UTC", 760);
    expect(chart.p95).toBe(33);
    expect(chart.yMax).toBeGreaterThanOrEqual(200 * 1.15);
    expect(chart.yMax).toBeGreaterThanOrEqual(150 * 1.15);
    const top = chart.total.points.find(point => point.index === 24)!;
    expect(top.y).toBe(chart.plotTop);
  });

  it("keeps an early partial day's points, bars and hit bands on the same half-hour scale", () => {
    const detail = dayDetail(buckets([120, 121, 122, 123]));
    const chart = usageConcurrencyDayChart(detail, "UTC", 760);
    const plot = chart.plotRight - chart.plotLeft;
    const bucket = plot / 48;
    expect(chart.bucketWidth).toBeCloseTo(bucket, 6);
    for (let index = 0; index < 4; index++) {
      const point = chart.total.points[index]!;
      expect(point.x).toBeCloseTo(chart.plotLeft + (index + 0.5) * bucket, 6);
      const bar = chart.bars.find(item => item.index === index)!;
      expect(bar.x + bar.width / 2).toBeCloseTo(point.x, 6);
      expect(bar.width).toBeLessThan(bucket);
      const hit = chart.hits[index]!;
      expect(hit.x + hit.width / 2).toBeCloseTo(point.x, 6);
      expect(hit.width).toBeCloseTo(bucket, 6);
    }
    expect(chart.hits[3]!.x + chart.hits[3]!.width).toBeLessThan(chart.plotRight);
  });

  it("draws the 30-minute concurrency bars, today's average and a configured limit", () => {
    const detail = dayDetail(buckets([120, null, 130]), {
      limit_concurrency: 5,
      today: {
        levels: [],
        summary: concurrencySummary({ avg_concurrency: 2.35 }),
        series: [
          concurrencyBucket(DAY0, { avg_concurrency: 2 }),
          concurrencyBucket(DAY0 + 30 * MINUTE, { avg_concurrency: 3 }),
          concurrencyBucket(DAY0 + 60 * MINUTE, { avg_concurrency: null }),
        ],
      },
    });
    const chart = usageConcurrencyDayChart(detail, "UTC", 760);
    expect(chart.bars.map(bar => [bar.index, bar.value])).toEqual([[0, 2], [1, 3]]);
    expect(chart.concurrencyAverage).toMatchObject({ value: 2.35, label: "平均 2.35 条" });
    expect(chart.limit).toMatchObject({ value: 5, label: "上限 5" });
  });

  it("omits the concurrency limit line when none is configured", () => {
    const chart = usageConcurrencyDayChart(dayDetail(buckets([120])), "UTC", 760);
    expect(chart.limit).toBeNull();
  });

  it("labels the x axis from 0 to 24 every three hours", () => {
    const chart = usageConcurrencyDayChart(dayDetail(buckets([120])), "UTC", 760);
    expect(chart.xTicks.map(tick => tick.label)).toEqual([
      "00:00", "03:00", "06:00", "09:00", "12:00", "15:00", "18:00", "21:00", "24:00",
    ]);
  });

  it("uses the configured timezone's next midnight and actual local instants on a 23-hour DST day", () => {
    // Sydney starts daylight saving on 2026-10-04; local midnight is 2026-10-03T14:00Z.
    const springStart = Date.parse("2026-10-03T14:00:00.000Z");
    const spring = dayDetail(buckets(Array.from({ length: 46 }, () => 120), springStart), {
      day: { from_ms: springStart, to_ms: springStart + 20 * 60 * MINUTE },
    });
    const chart = usageConcurrencyDayChart(spring, "Australia/Sydney", 760);
    const hour = chart.plotRight - chart.plotLeft;
    expect(chart.dayStart).toBe(springStart);
    expect(chart.dayEnd).toBe(Date.parse("2026-10-04T13:00:00.000Z"));
    expect(chart.dayEnd! - chart.dayStart!).toBe(23 * 60 * MINUTE);
    const tick3 = chart.xTicks.find(tick => tick.label === "03:00")!;
    expect(tick3.x).toBeCloseTo(chart.plotLeft + 2 / 23 * hour, 6);
    expect(chart.xTicks.at(-1)!.label).toBe("24:00");
    expect(chart.xTicks.at(-1)!.x).toBeCloseTo(chart.plotRight, 6);
  });

  it("places 24:00 at the right edge when Santiago skips the next midnight", () => {
    const start = Date.parse("2026-09-05T04:00:00Z");
    const detail = dayDetail(buckets([120], start), { day: { from_ms: start, to_ms: start + 30 * MINUTE } });
    const chart = usageConcurrencyDayChart(detail, "America/Santiago");
    expect(chart.xTicks[0]).toMatchObject({ label: "00:00", x: chart.plotLeft });
    expect(chart.xTicks.at(-1)).toMatchObject({ label: "24:00", x: chart.plotRight });
  });

  it("keeps the final hour on a 25-hour fall-back day and places labels at actual local instants", () => {
    // Sydney ends daylight saving on 2026-04-05; local midnight is 2026-04-04T13:00Z.
    const fallStart = Date.parse("2026-04-04T13:00:00.000Z");
    const fall = dayDetail(buckets(Array.from({ length: 48 }, () => 120), fallStart), {
      day: { from_ms: fallStart, to_ms: fallStart + 20 * 60 * MINUTE },
    });
    const chart = usageConcurrencyDayChart(fall, "Australia/Sydney", 760);
    const hour = chart.plotRight - chart.plotLeft;
    expect(chart.dayEnd).toBe(Date.parse("2026-04-05T14:00:00.000Z"));
    expect(chart.dayEnd! - chart.dayStart!).toBe(25 * 60 * MINUTE);
    const tick3 = chart.xTicks.find(tick => tick.label === "03:00")!;
    expect(tick3.x).toBeCloseTo(chart.plotLeft + 4 / 25 * hour, 6);
    expect(chart.xTicks.at(-1)!.x).toBeCloseTo(chart.plotRight, 6);
    const late = usageConcurrencyDayChart(dayDetail(buckets([120], fallStart + 24.5 * 60 * MINUTE), {
      day: { from_ms: fallStart, to_ms: fallStart + 25 * 60 * MINUTE },
    }), "Australia/Sydney", 760);
    expect(late.total.points).toHaveLength(1);
    const point = late.total.points[0]!;
    expect(point.x).toBeGreaterThan(chart.plotLeft + 24 / 25 * hour);
    expect(point.x).toBeLessThan(chart.plotRight);
  });

  it("anchors the skipped-midnight day at its first valid instant and ends on the next local midnight", () => {
    const start = Date.parse("2026-09-06T04:00:00.000Z");
    const detail = dayDetail(buckets([120], start), { day: { from_ms: start, to_ms: start + 30 * MINUTE } });
    const chart = usageConcurrencyDayChart(detail, SANTIAGO, 760);
    const plot = chart.plotRight - chart.plotLeft;
    expect(chart.dayStart).toBe(start);
    expect(chart.dayEnd).toBe(Date.parse("2026-09-07T03:00:00.000Z"));
    expect(chart.dayEnd! - chart.dayStart).toBe(23 * 60 * MINUTE);
    expect(chart.xTicks[0]).toMatchObject({ label: "00:00", x: chart.plotLeft });
    expect(chart.xTicks.at(-1)).toMatchObject({ label: "24:00", x: chart.plotRight });
    const tick3 = chart.xTicks.find(tick => tick.label === "03:00")!;
    expect(tick3.x).toBeCloseTo(chart.plotLeft + 2 / 23 * plot, 6);
  });

  it("bounds y ticks and keeps finite geometry for extreme finite rates", () => {
    const extreme = Number.MAX_VALUE;
    const values = [Number.MAX_SAFE_INTEGER + 4096, extreme, 120];
    const detail = dayDetail(buckets(values), {
      today: {
        levels: [],
        summary: concurrencySummary({ total_tps: extreme, line_tps: Number.MAX_SAFE_INTEGER + 4096 }),
        series: buckets(values),
      },
    });
    const chart = usageConcurrencyDayChart(detail, "UTC", 760);
    expect(Number.isFinite(chart.yMax)).toBe(true);
    expect(chart.yMax).toBeGreaterThan(1e300);
    expect(chart.yMax).toBeGreaterThanOrEqual(Number.MAX_SAFE_INTEGER + 4096);
    expect(chart.yTicks.length).toBeLessThanOrEqual(13);
    for (const tick of chart.yTicks) {
      expect(Number.isFinite(tick.value)).toBe(true);
      expect(Number.isFinite(tick.y)).toBe(true);
      expect(tick.y).toBeGreaterThanOrEqual(chart.plotTop);
      expect(tick.y).toBeLessThanOrEqual(chart.plotBottom);
    }
    for (const series of [chart.total, chart.line]) {
      for (const point of series.points) {
        if (point.y === null) continue;
        expect(Number.isFinite(point.y)).toBe(true);
        expect(point.y).toBeGreaterThanOrEqual(chart.plotTop);
        expect(point.y).toBeLessThanOrEqual(chart.plotBottom);
      }
      for (const path of series.paths) expect(path.d).not.toMatch(/Infinity|NaN/);
    }
    for (const average of chart.averages) {
      expect(Number.isFinite(average.y)).toBe(true);
      expect(Number.isFinite(average.labelY)).toBe(true);
    }
  });

  it("shows the bucket range and all five facts in the shared tip", () => {
    const detail = dayDetail([concurrencyBucket(DAY0)]);
    const tip = usageConcurrencyDayTip(detail, 0, "UTC");
    expect(tip.title).toBe("00:00–00:30");
    expect(tip.rows).toEqual([
      { label: "跑了", value: "10 分钟" },
      { label: "平均", value: "2.35 条同时在跑" },
      { label: "总速度", value: "230 tok/s" },
      { label: "每条线", value: "114 tok/s" },
    ]);
  });

  it("explains a bucket that ran for less than a minute instead of drawing zero speeds", () => {
    const detail = dayDetail([concurrencyBucket(DAY0, { busy_ms: 30_000, avg_concurrency: null, total_tps: null, line_tps: null })]);
    const tip = usageConcurrencyDayTip(detail, 0, "UTC");
    expect(tip.rows).toEqual([{ label: "时长", value: "只跑了不到 1 分钟" }]);
  });

  it("keeps unknown bucket values as a dash", () => {
    const detail = dayDetail([concurrencyBucket(DAY0, { busy_ms: 5 * MINUTE, avg_concurrency: null, total_tps: null, line_tps: null })]);
    const tip = usageConcurrencyDayTip(detail, 0, "UTC");
    expect(tip.rows).toEqual([
      { label: "跑了", value: "5 分钟" },
      { label: "平均", value: "—" },
      { label: "总速度", value: "—" },
      { label: "每条线", value: "—" },
    ]);
  });
});

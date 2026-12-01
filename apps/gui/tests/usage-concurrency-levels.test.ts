// @vitest-environment node
import { describe, expect, it } from "vitest";
import {
  usageConcurrencyLevelChart,
  usageConcurrencyLevelSubtitle,
  usageConcurrencyLevelTable,
  usageConcurrencyLevelTip,
  usageConcurrencyLevelVerdict,
} from "../src/components/usage/usage-concurrency-levels";
import type { UsageConcurrencyDetail, UsageConcurrencyVerdictKind } from "../src/control/concurrency-types";
import { concurrencyDetail, concurrencyLevel, concurrencySummary } from "./usage-concurrency-fixture";

function withLevels(
  kind: UsageConcurrencyVerdictKind,
  levels: UsageConcurrencyDetail["avg72"]["levels"],
  overrides: Partial<UsageConcurrencyDetail> = {},
): UsageConcurrencyDetail {
  const last = levels.at(-1)!;
  return concurrencyDetail({
    avg72: { levels, summary: concurrencySummary({ avg_concurrency: 4.2, total_tps: 420, line_tps: 118 }) },
    verdict: { kind, best: kind === "single" ? null : last.concurrency, best_total_tps: kind === "single" ? null : last.total_tps },
    ...overrides,
  });
}

describe("concurrency verdict copy", () => {
  it("maps all six verdict kinds to the approved sentences", () => {
    const single = withLevels("single", [concurrencyLevel(1, { total_tps: 96, line_tps: 114 })]);
    expect(usageConcurrencyLevelVerdict(single)).toBe("这 72 小时里这个账号基本只有 1 条线在跑，还看不出并行的影响。");

    const drop = withLevels("saturated_drop", [
      concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
      concurrencyLevel(4, { total_tps: 397, line_tps: 118 }),
      concurrencyLevel(8, { total_tps: 300, line_tps: 56 }),
    ], { verdict: { kind: "saturated_drop", best: 4, best_total_tps: 397 } });
    expect(usageConcurrencyLevelVerdict(drop)).toBe("开到 4 条总速度就到顶了（约 397 tok/s）；再多开，每条线变慢，总速度反而下降。");

    const flat = withLevels("saturated_flat", [
      concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
      concurrencyLevel(4, { total_tps: 397, line_tps: 110 }),
      concurrencyLevel(8, { total_tps: 360, line_tps: 80 }),
    ], { verdict: { kind: "saturated_flat", best: 4, best_total_tps: 397 } });
    expect(usageConcurrencyLevelVerdict(flat)).toBe("开到 4 条总速度就基本到顶（约 397 tok/s），再多开只会让每条线变慢。");

    const atLimit = withLevels("at_limit", [
      concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
      concurrencyLevel(10, { total_tps: 905, line_tps: 118 }),
    ], { limit_concurrency: 10 });
    expect(usageConcurrencyLevelVerdict(atLimit)).toBe("已经开到并发上限 10 条，总速度还在涨，可以试着调高上限。");

    const scalingFlat = withLevels("scaling_flat", [
      concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
      concurrencyLevel(10, { total_tps: 905, line_tps: 118 }),
    ]);
    expect(usageConcurrencyLevelVerdict(scalingFlat)).toBe("开到 10 条为止每条线几乎不降速，总速度一直在涨（905 tok/s），还没摸到这个账号的上限。");

    const slowing = withLevels("scaling_slowing", [
      concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
      concurrencyLevel(10, { total_tps: 905, line_tps: 60 }),
    ]);
    expect(usageConcurrencyLevelVerdict(slowing)).toBe("开到 10 条为止总速度还在涨，但每条线已经从 114 降到 60 tok/s。");
  });
});

describe("concurrency subtitle", () => {
  it("compares today's per-line speed with the 72-hour average within five percent", () => {
    const detail = concurrencyDetail({
      today: {
        levels: [concurrencyLevel(1)],
        summary: concurrencySummary({ busy_ms: 170 * 60_000, avg_concurrency: 2.35, line_tps: 110 }),
        series: [],
      },
      avg72: { levels: [concurrencyLevel(1)], summary: concurrencySummary({ avg_concurrency: 4.2, line_tps: 114 }) },
    });
    expect(usageConcurrencyLevelSubtitle(detail)).toBe(
      "当天每条线平均 110 tok/s，和 72 小时平均差不多；忙的时候平均 2.35 条同时在跑（72 小时平均 4.2 条）。",
    );
  });

  it("spells out a slower comparison and keeps unknown averages as a dash", () => {
    const detail = concurrencyDetail({
      today: {
        levels: [concurrencyLevel(1)],
        summary: concurrencySummary({ avg_concurrency: null, line_tps: 106 }),
        series: [],
      },
      avg72: { levels: [concurrencyLevel(1)], summary: concurrencySummary({ avg_concurrency: null, line_tps: 114 }) },
    });
    expect(usageConcurrencyLevelSubtitle(detail)).toBe(
      "当天每条线平均 106 tok/s，比 72 小时平均慢 7%；忙的时候平均 — 条同时在跑（72 小时平均 — 条）。",
    );
  });

  it("uses the short-sample sentence when today's busy time is under ten minutes", () => {
    const detail = concurrencyDetail({
      today: { levels: [], summary: concurrencySummary({ busy_ms: 5 * 60_000 }), series: [] },
    });
    expect(usageConcurrencyLevelSubtitle(detail)).toBe("当天样本太少，先只看 72 小时平均。");
  });

  it("compares the unrounded five-percent band before rounding the wording", () => {
    const at = (line_tps: number): UsageConcurrencyDetail => concurrencyDetail({
      today: {
        levels: [],
        summary: concurrencySummary({ busy_ms: 170 * 60_000, avg_concurrency: 2, line_tps }),
        series: [],
      },
      avg72: { levels: [concurrencyLevel(1)], summary: concurrencySummary({ avg_concurrency: 2, line_tps: 100 }) },
    });
    expect(usageConcurrencyLevelSubtitle(at(104.9))).toContain("和 72 小时平均差不多");
    expect(usageConcurrencyLevelSubtitle(at(105))).toContain("和 72 小时平均差不多");
    expect(usageConcurrencyLevelSubtitle(at(105.1))).toContain("比 72 小时平均快 5%");
    expect(usageConcurrencyLevelSubtitle(at(95))).toContain("和 72 小时平均差不多");
    expect(usageConcurrencyLevelSubtitle(at(94.9))).toContain("比 72 小时平均慢 5%");
  });
});

describe("concurrency level chart", () => {
  it("marks hollow points, fades their segments, and labels 16 as 16+", () => {
    const levels = Array.from({ length: 16 }, (_, index) => concurrencyLevel(index + 1, {
      total_tps: 90 * (index + 1),
      line_tps: 114,
      enough: index + 1 !== 7,
      sample_ms: index + 1 === 7 ? 4 * 60_000 : 60 * 60_000,
    }));
    const detail = concurrencyDetail({
      avg72: { levels, summary: concurrencySummary() },
      verdict: { kind: "scaling_flat", best: 16, best_total_tps: 1440 },
      limit_concurrency: 12,
    });
    const chart = usageConcurrencyLevelChart(detail, 760);
    expect(chart.maxK).toBe(16);
    expect(chart.yMax).toBe(2000);
    expect(chart.yTicks.map(tick => tick.value)).toEqual([0, 500, 1000, 1500, 2000]);
    expect(chart.xTicks.map(tick => tick.label)).toEqual(["1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15", "16+"]);
    const hollow = chart.series.find(series => series.set === "avg72" && series.key === "total")!.points.find(point => point.concurrency === 7)!;
    expect(hollow.hollow).toBe(true);
    const faded = chart.series.find(series => series.set === "avg72" && series.key === "total")!.segments
      .filter(segment => segment.fromK === 6 || segment.toK === 8);
    expect(faded.every(segment => segment.faded)).toBe(true);
    expect(chart.limit).toMatchObject({ concurrency: 12, label: "并发上限 12" });
  });

  it("omits the limit marker when no limit is configured", () => {
    const chart = usageConcurrencyLevelChart(concurrencyDetail({ limit_concurrency: null }), 760);
    expect(chart.limit).toBeNull();
  });

  it("labels a knee as 到顶 and a scaling/at-limit result as 最高", () => {
    const drop = concurrencyDetail({
      avg72: {
        levels: [
          concurrencyLevel(1, { total_tps: 96, line_tps: 114 }),
          concurrencyLevel(4, { total_tps: 397, line_tps: 118 }),
          concurrencyLevel(8, { total_tps: 300, line_tps: 56 }),
        ],
        summary: concurrencySummary(),
      },
      verdict: { kind: "saturated_drop", best: 4, best_total_tps: 397 },
    });
    expect(usageConcurrencyLevelChart(drop, 760).best).toMatchObject({ concurrency: 4, label: "到顶 397" });

    const scaling = concurrencyDetail({ verdict: { kind: "scaling_flat", best: 10, best_total_tps: 905 } });
    expect(usageConcurrencyLevelChart(scaling, 760).best).toMatchObject({ concurrency: 10, label: "最高 905" });

    const single = concurrencyDetail({ verdict: { kind: "single", best: null, best_total_tps: null } });
    expect(usageConcurrencyLevelChart(single, 760).best).toBeNull();
  });

  it("breaks a line where a level has no value instead of connecting through it", () => {
    const levels = [
      concurrencyLevel(1, { line_tps: 114 }),
      concurrencyLevel(2, { line_tps: null }),
      concurrencyLevel(3, { line_tps: 116 }),
    ];
    const detail = concurrencyDetail({ avg72: { levels, summary: concurrencySummary() } });
    const chart = usageConcurrencyLevelChart(detail, 760);
    const avgLine = chart.series.find(series => series.set === "avg72" && series.key === "line")!;
    expect(avgLine.segments).toHaveLength(0);
    const avgTotal = chart.series.find(series => series.set === "avg72" && series.key === "total")!;
    expect(avgTotal.segments).toHaveLength(2);
  });

  it("positions sample bars from the 72-hour sample durations and keeps zero values out of the tooltip", () => {
    const detail = concurrencyDetail({
      avg72: {
        levels: [
          concurrencyLevel(1, { sample_ms: 0, total_tps: 0, line_tps: null, enough: false }),
          concurrencyLevel(2, { sample_ms: 60 * 60_000, total_tps: 190, line_tps: 117 }),
        ],
        summary: concurrencySummary(),
      },
      today: { levels: [], summary: concurrencySummary(), series: [] },
    });
    const chart = usageConcurrencyLevelChart(detail, 760);
    expect(chart.bars.map(bar => [bar.concurrency, bar.height > 0])).toEqual([[1, false], [2, true]]);
    const tip = usageConcurrencyLevelTip(detail, 1);
    expect(tip.today).toBeNull();
    expect(tip.avg72?.total).toBe("0 tok/s");
    expect(tip.avg72?.line).toBe("—");
    expect(tip.avg72?.sample).toBe("0 分钟");
  });

  it("shows both today and 72-hour rows in the hover/focus tip", () => {
    const detail = concurrencyDetail();
    const tip = usageConcurrencyLevelTip(detail, 2);
    expect(tip.title).toBe("2 条同时在跑");
    expect(tip.today).toMatchObject({ total: "187 tok/s", line: "113 tok/s", sample: "60 分钟", enough: true });
    expect(tip.avg72).toMatchObject({ total: "190 tok/s", line: "117 tok/s", sample: "5.2 小时", enough: true });
  });

  it("renders all null table cells as a dash", () => {
    const detail = concurrencyDetail({
      today: { levels: [], summary: concurrencySummary({ busy_ms: 0 }), series: [] },
      avg72: { levels: [concurrencyLevel(1, { total_tps: 0, line_tps: null, sample_ms: 0, enough: false })], summary: concurrencySummary() },
    });
    const table = usageConcurrencyLevelTable(detail);
    expect(table.rows).toEqual([{
      concurrency: 1,
      todayTotal: "—", todayLine: "—", todaySample: "—",
      avgTotal: "0", avgLine: "—", avgSample: "0 分钟",
    }]);
  });

  it("keeps hit bands centered on the concurrency level", () => {
    const detail = concurrencyDetail();
    const chart = usageConcurrencyLevelChart(detail, 760);
    const hit = chart.hits.find(item => item.concurrency === 2)!;
    expect(hit.x + hit.width / 2).toBeCloseTo(chart.plotLeft + (1.5 / chart.maxK) * (chart.plotRight - chart.plotLeft), 5);
    expect(chart.ariaLabel).toContain("并行数");
  });

  it("uses the requested chart width and keeps every x coordinate inside the plot", () => {
    const chart = usageConcurrencyLevelChart(concurrencyDetail(), 520);
    expect(chart.width).toBe(520);
    for (const series of chart.series) for (const point of series.points) {
      expect(point.x).toBeGreaterThanOrEqual(chart.plotLeft);
      expect(point.x).toBeLessThanOrEqual(chart.plotRight);
    }
    expect(chart.plotTop).toBeLessThan(chart.plotBottom);
    expect(chart.best!.x).toBeGreaterThanOrEqual(chart.plotLeft);
  });

  it("keeps the sample strip below the plotted series", () => {
    const chart = usageConcurrencyLevelChart(concurrencyDetail(), 760);
    expect(chart.sampleTop).toBeGreaterThan(chart.plotBottom);
    expect(chart.sampleBottom).toBeGreaterThan(chart.sampleTop);
    expect(chart.width).toBeGreaterThan(chart.plotRight);
  });

  it("bounds y ticks and keeps finite geometry for rates above the safe integer", () => {
    const huge = Number.MAX_SAFE_INTEGER + 4096;
    const levels = [
      concurrencyLevel(1, { total_tps: huge, line_tps: huge }),
      concurrencyLevel(2, { total_tps: Number.MAX_VALUE, line_tps: 1e300 }),
    ];
    const detail = concurrencyDetail({
      avg72: { levels, summary: concurrencySummary() },
      today: { levels: [], summary: concurrencySummary(), series: [] },
      verdict: { kind: "scaling_flat", best: 2, best_total_tps: Number.MAX_VALUE },
    });
    const chart = usageConcurrencyLevelChart(detail, 760);
    expect(Number.isFinite(chart.yMax)).toBe(true);
    expect(chart.yMax).toBeGreaterThan(1e300);
    expect(chart.yMax).toBeGreaterThanOrEqual(huge);
    expect(chart.yTicks.length).toBeLessThanOrEqual(13);
    for (const tick of chart.yTicks) {
      expect(Number.isFinite(tick.value)).toBe(true);
      expect(Number.isFinite(tick.y)).toBe(true);
      expect(tick.y).toBeGreaterThanOrEqual(chart.plotTop);
      expect(tick.y).toBeLessThanOrEqual(chart.plotBottom);
    }
    for (const series of chart.series) {
      for (const point of series.points) {
        if (point.y === null) continue;
        expect(Number.isFinite(point.y)).toBe(true);
        expect(point.y).toBeGreaterThanOrEqual(chart.plotTop);
        expect(point.y).toBeLessThanOrEqual(chart.plotBottom);
      }
      for (const segment of series.segments) expect(segment.d).not.toMatch(/Infinity|NaN/);
    }
    expect(chart.best).not.toBeNull();
    expect(Number.isFinite(chart.best!.y)).toBe(true);
    expect(Number.isFinite(chart.best!.labelY)).toBe(true);
  });
});

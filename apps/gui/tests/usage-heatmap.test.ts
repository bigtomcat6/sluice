// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import UsageHeatmap from "../src/components/UsageHeatmap.vue";
import { usageHeatLevels, usageHeatmap, usageHeatmapDayText } from "../src/control/usage-display";
import type { UsageMetric, UsageSeries, UsageSummary } from "../src/control/usage-types";

const DAY = 86_400_000;
const metric = (value: number | null): UsageMetric => ({ value, known_samples: value === null ? 0 : 1, candidate_samples: 1, unknown_samples: value === null ? 1 : 0, availability: value === null ? "unknown" : value === 0 ? "empty" : "available" } as UsageMetric);
function slot(fromMs: number, tokens: number | null, requests: number | null = 1): UsageSeries {
  return {
    bucket: { from_ms: fromMs, to_ms: fromMs + DAY, label: "" },
    metrics: { logical_requests: requests, dispatch_confirmed: requests, dispatch_unknown: 0, counts_availability: requests === null ? "unknown" : "available", input: metric(tokens), output: metric(tokens === null ? null : 0), known_tokens: metric(tokens) },
  } as unknown as UsageSeries;
}
const at = (iso: string) => Date.parse(iso);
const summary = (series: UsageSeries[], timezone = "UTC") => ({ series, resolved_query: { time: { kind: "custom", timezone } } }) as unknown as UsageSummary;

const wrappers: { unmount(): void }[] = [];
afterEach(() => { for (const w of wrappers.splice(0)) w.unmount(); });

describe("usage heatmap data", () => {
  const monday = at("2026-11-02T00:00:00Z"), sunday = at("2026-11-01T00:00:00Z");
  it("lays a year out as weeks of days, Monday on top, this week last, with no cells after today", () => {
    const map = usageHeatmap([slot(sunday, 5), slot(monday, 7)], "tokens", "UTC");
    expect(map.rows.map(row => row.label)).toEqual(["周一", "周二", "周三", "周四", "周五", "周六", "周日"]);
    expect(map.rows.every(row => row.days.length === 53)).toBe(true);
    expect(map.rows[0]!.days[52]?.cell?.value).toBe(7);
    expect(map.rows[0]!.days[52]?.label).toBe("11月2日 周一");
    expect(map.rows[6]!.days[51]?.cell?.value).toBe(5);
    expect(map.rows[1]!.days[52]).toBeNull();
    expect(map.peak).toEqual({ label: "11月2日 周一", value: 7 });
  });
  it("marks past days Core no longer retains as missing, not zero", () => {
    const map = usageHeatmap([slot(monday, 7)], "tokens", "UTC");
    const old = map.rows[0]!.days[0]!;
    expect(old.cell).toBeNull();
    expect(usageHeatmapDayText(old, "tokens")).toContain("没有保留数据");
    expect(usageHeatmapDayText(old, "tokens")).not.toContain("0");
  });
  it("names each month once, along the bottom", () => {
    const { months } = usageHeatmap([slot(monday, 7)], "tokens", "UTC");
    expect(months.length).toBeGreaterThanOrEqual(11);
    expect(months.at(-1)?.label).toBe("10月");
    for (let i = 1; i < months.length; i++) expect(months[i]!.column - months[i - 1]!.column).toBeGreaterThanOrEqual(3);
    expect(months.every(month => month.column + month.span <= 53)).toBe(true);
  });
  it("uses the query zone for the day and says when a day is only partly covered", () => {
    const map = usageHeatmap([slot(at("2026-11-01T13:00:00Z"), 5)], "tokens", "Australia/Sydney");
    const day = map.rows[0]!.days[52]!;
    expect(day.label).toBe("11月2日 周一");
    expect(day.cell?.clipped).toBe(false);
    const clipped = usageHeatmap([slot(at("2026-11-02T05:30:00Z"), 5)], "tokens", "UTC").rows[0]!.days[52]!;
    expect(usageHeatmapDayText(clipped, "tokens")).toContain("仅部分时段");
  });
  it("never turns unknown into zero", () => {
    const map = usageHeatmap([slot(monday, null, null)], "tokens", "UTC");
    const day = map.rows[0]!.days[52]!;
    expect(day.cell?.unknown).toBe(true);
    expect(map.hasData).toBe(true);
    expect(map.peak).toBeNull();
    expect(usageHeatmapDayText(day, "tokens")).toContain("Token 未知");
    expect(usageHeatmapDayText(day, "tokens")).toContain("请求未知");
  });
  it("reports no data when every retained day is really empty", () => {
    expect(usageHeatmap([slot(monday, 0, 0)], "tokens", "UTC").hasData).toBe(false);
  });
  it("keeps quiet days visible next to one huge outlier", () => {
    const few = usageHeatLevels([1, 100]);
    expect([0, 1, 100].map(few)).toEqual([0, 1, 4]);
    const many = usageHeatLevels([1, 2, 3, 4, 5, 6, 7, 8, 1_000_000]);
    expect(many(0)).toBe(0);
    expect(many(1)).toBe(1);
    expect(many(5)).toBeGreaterThan(1);
    expect(many(1_000_000)).toBe(4);
  });
});

describe("usage heatmap view", () => {
  // Thursday 10-29 to Monday 11-02; Saturday 10-31 has no retained record at all.
  const series = [slot(at("2026-10-29T00:00:00Z"), 5), slot(at("2026-10-30T00:00:00Z"), 0, 0), slot(at("2026-11-01T00:00:00Z"), 2), slot(at("2026-11-02T00:00:00Z"), 9)];
  const view = (props: Partial<{ summary: UsageSummary | null; failed: boolean; loading: boolean }> = {}) => {
    const w = mount(UsageHeatmap, { attachTo: document.body, props: { summary: summary(series), failed: false, loading: false, ...props } });
    wrappers.push(w);
    return w;
  };
  const cell = (w: ReturnType<typeof view>, row: number, column: number) => w.get(`[data-heat-row="${row}"][data-heat-column="${column}"]`);

  it("stays out of the way until there is something to show", () => {
    expect(view({ summary: null }).find("[data-usage-heatmap]").exists()).toBe(false);
    expect(view({ summary: summary([slot(at("2026-11-02T00:00:00Z"), 0, 0)]) }).find("[data-usage-heatmap]").exists()).toBe(false);
  });
  it("reports its own failure without claiming there was no usage", () => {
    expect(view({ summary: null, failed: true }).get("[data-usage-heat-error]").text()).toContain("热点图暂不可用");
  });
  it("switches metric, names the peak and describes each day", async () => {
    const w = view();
    expect(w.get("[data-usage-heat-peak]").text()).toContain("11月2日 周一 · 9 Token");
    expect(cell(w, 0, 52).attributes("aria-label")).toContain("9 Token");
    await w.get('[data-segment-value="requests"]').trigger("click");
    expect(cell(w, 0, 52).attributes("aria-label")).toContain("1 请求");
    expect(cell(w, 0, 52).attributes("aria-label")).not.toContain("Token");
  });
  it("shows months under the strip and missing days apart from empty ones", () => {
    const w = view();
    expect(w.get("[data-usage-heat-axis]").text()).toContain("10月");
    const missing = w.findAll('.usage-heat-grid [data-missing]');
    expect(missing.length).toBeGreaterThan(300);
    expect(missing.every(item => item.element.tagName === "SPAN" && item.attributes("aria-label")?.includes("没有保留数据"))).toBe(true);
    expect(cell(w, 4, 51).attributes("data-missing")).toBeUndefined();
    expect(cell(w, 4, 51).attributes("data-level")).toBe("0");
  });
  it("drills into days with usage only", async () => {
    const w = view();
    await cell(w, 4, 51).trigger("click");
    expect(w.emitted("select")).toBeUndefined();
    await cell(w, 0, 52).trigger("click");
    expect(w.emitted("select")).toEqual([[series[3]!.bucket]]);
  });
  it("is one tab stop on the newest day, moved with the arrow keys over missing days", async () => {
    const w = view();
    expect(w.findAll('[data-usage-heat-cell][tabindex="0"]')).toHaveLength(1);
    const newest = cell(w, 0, 52);
    expect(newest.attributes("tabindex")).toBe("0");
    (newest.element as HTMLElement).focus();
    await newest.trigger("keydown", { key: "ArrowLeft" }); await flushPromises();
    expect(document.activeElement).toBe(newest.element);
    await cell(w, 6, 51).trigger("keydown", { key: "ArrowUp" }); await flushPromises();
    expect(document.activeElement).toBe(cell(w, 4, 51).element);
    await cell(w, 4, 51).trigger("keydown", { key: "ArrowUp" }); await flushPromises();
    expect(document.activeElement).toBe(cell(w, 3, 51).element);
    expect(w.findAll('[data-usage-heat-cell][tabindex="0"]')).toHaveLength(1);
  });
});

it("keeps a zero calendar visible and describes no token samples",()=>{
 const empty={value:0,known_samples:0,candidate_samples:0,unknown_samples:0,availability:"empty"};
 const calendar={today:"2026-11-02",days:[{date:"2026-11-02",logical_requests:0,counts_availability:"available",input:empty,output:empty,known_tokens:empty,coverage:"complete",filter_coverage:"complete",detail_state:"none",drill:null}]} as unknown as import("../src/control/usage-calendar").UsageCalendar;
 const w=mount(UsageHeatmap,{props:{calendar,failed:false,loading:false}});wrappers.push(w);
 expect(w.find('[data-usage-heatmap]').exists()).toBe(true);
 expect(w.get('[data-usage-heat-cell]').attributes('aria-label')).toContain('Token 无样本');
});

it("shows summary-only dates without opening an empty request list",async()=>{
 const tokens={value:13,known_samples:1,candidate_samples:1,unknown_samples:0,availability:"available"};
 const calendar={today:"2026-11-02",days:[{date:"2026-11-02",logical_requests:1,counts_availability:"available",known_tokens:tokens,coverage:"complete",filter_coverage:"complete",detail_state:"summary_only",drill:null}]} as unknown as import("../src/control/usage-calendar").UsageCalendar;
 const w=mount(UsageHeatmap,{props:{calendar,failed:false,loading:false}});wrappers.push(w);
 const day=w.get('[data-usage-heat-cell]');expect(day.attributes('aria-label')).toContain('明细已清理');await day.trigger('click');expect(w.emitted('select')).toBeUndefined();
});

it("keeps legacy local-date evidence separate from the rebuilt UTC calendar",async()=>{
 const token=(value:number)=>({value,known_samples:1,candidate_samples:1,unknown_samples:0,availability:"available"});
 const utcCalendar={today:"2026-11-02",source:"utc",timezone:"UTC",days:[{date:"2026-11-02",logical_requests:2,counts_availability:"available",known_tokens:token(20),coverage:"complete",filter_coverage:"complete",detail_state:"retained",drill:{from_ms:at("2026-11-02T00:00:00Z"),to_ms:at("2026-11-03T00:00:00Z")},approx:true}]} as unknown as import("../src/control/usage-calendar").UsageCalendar;
 const legacyCalendar={today:"2026-11-02",source:"legacy",timezone:null,days:[{date:"2026-11-02",logical_requests:9,counts_availability:"available",known_tokens:token(900),coverage:"partial",filter_coverage:"pruned",detail_state:"summary_only",drill:{from_ms:at("2026-11-02T00:00:00Z"),to_ms:at("2026-11-03T00:00:00Z")},approx:false}]} as unknown as import("../src/control/usage-calendar").UsageCalendar;
 const w=mount(UsageHeatmap,{props:{calendar:utcCalendar,legacyCalendar,failed:false,loading:false}});wrappers.push(w);
 expect(w.get("[data-usage-heatmap]").attributes("aria-label")).toBe("使用热点");
 expect(w.get("[data-usage-heat-cell]").attributes("aria-label")).toContain("近似分摊");
 const legacy=w.get("[data-usage-heat-legacy]");
 expect(legacy.text()).toContain("旧本地日期归档");
 expect(legacy.get("[data-usage-legacy-range]").text()).toContain("2026-11-02");
 expect(legacy.get("[data-usage-legacy-note]").text()).toContain("原时区未知");
 expect(legacy.get("[data-usage-legacy-note]").text()).toContain("不能按当前时区重建");
 const cell=legacy.get("[data-legacy-cell]");
 expect(cell.attributes("aria-label")).toContain("原时区未知");
 expect(cell.attributes("aria-label")).toContain("筛选统计不完整");
 expect(cell.attributes("aria-label")).toContain("历史不完整");
 expect(cell.attributes("aria-label")).toContain("明细已清理");
 await cell.trigger("click");
 expect(w.emitted("select")).toBeUndefined();
});

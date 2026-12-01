// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { nextTick } from "vue";
import { mount } from "@vue/test-utils";
import QuotaValueHistory from "../src/components/usage/QuotaValueHistory.vue";
import {
  historyAvailability,
  historyAxisValue,
  historyBarLimit,
  historyDeepSeekSplit,
  historyLabelPlacements,
  historyRows,
  historySummary,
  historyTokenUnused,
} from "../src/components/usage/quota-value-history";
import type { QuotaValueCycle, QuotaValueResult } from "../src/control/quota-value-types";

const HOUR = 3_600_000;
const DAY = 24 * HOUR;
const TZ = "Asia/Shanghai";
const START = Date.parse("2026-11-20T00:00:00Z");

const tokenSplit = (over: Partial<QuotaValueCycle["tokens"]> = {}): QuotaValueCycle["tokens"] => ({
  input: 100, cached: 20, output: 10, total: 130, unpriced: 0, missing: false,
  requests: 1, failed: 0, incomplete_usage: 0, cached_unknown: 0, ...over,
});
const deepseek = (over: Partial<QuotaValueCycle["deepseek"]> = {}): QuotaValueCycle["deepseek"] => ({
  currency: "CNY", value: 3, low: 2, high: 4, unused: 1, complete: true, unpriced_tokens: 0, ...over,
});
const provider = (over: Partial<QuotaValueCycle["provider"]> = {}): QuotaValueCycle["provider"] => ({
  currency: "USD", value: 1.5, low: null, high: null, unused: 0.5, complete: true, unpriced_tokens: 0, ...over,
});

function cycle(over: Partial<QuotaValueCycle> = {}): QuotaValueCycle {
  return {
    start_ms: START, end_ms: START + 5 * HOUR, reset_ms: START + 5 * HOUR, in_progress: false,
    unit: "percent", limit: 100, used: 50, used_percent: 50, advance_percent: 50, resolution: 1, flags: [],
    tokens: tokenSplit(), deepseek: deepseek(), provider: provider(),
    estimate: { money: { value: 6, low: 5, high: 7 }, tokens: { value: 260, low: 240, high: 280 } },
    ...over,
  };
}

function current(cycle: QuotaValueCycle, remainingTokens: number | null = 700) {
  return {
    cycle,
    forecast: {
      state: "remains" as const, measured: true, exhausts_at_ms: null, at_reset_used: 80,
      at_reset_used_percent: 80, at_reset_value: 5, remaining_percent: 20, remaining_value: 1,
      remaining_tokens: remainingTokens, speed: { unit: "hour" as const, percent: 10, value: 1, currency: "CNY", tokens: 100 },
    },
    chart: [],
  };
}

function detail(cycles: QuotaValueCycle[], over: Partial<QuotaValueResult> = {}): QuotaValueResult {
  const last = cycles.at(-1);
  return {
    provider: "p", vendor: "opencode-go", window: "rolling",
    window_info: { mechanism: "rolling", period: "five_hour", duration_ms: 5 * HOUR },
    from_ms: START - DAY, to_ms: START + DAY, as_of_ms: START + DAY,
    currency: "CNY", price_basis: "deepseek_low",
    current: last?.in_progress ? current(last) : null,
    cycles,
    estimate: {
      combined: {
        money: { value: 6, low: 5, high: 7 }, tokens: { value: 1000, low: 900, high: 1100 },
        cycles: 2, current_included: false, start_ms: START - DAY, end_ms: START,
      },
      full: { money: { value: 6, low: 5, high: 7 }, tokens: { value: 1000, low: 900, high: 1100 }, source: "combined" },
      reference: null, diff_percent: null, conclusion: "normal",
    },
    limitations: [], trial: null,
    ...over,
  };
}

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  for (const wrapper of mounted.splice(0)) wrapper.unmount();
  vi.unstubAllGlobals();
});

function show(value: QuotaValueResult, unit: "money" | "tokens" = "money"): ReturnType<typeof mount> {
  const wrapper = mount(QuotaValueHistory, { props: { detail: value, unit, timeZone: TZ } });
  mounted.push(wrapper);
  return wrapper;
}

describe("DeepSeek history split", () => {
  it("splits actual usage into off-peak and peak contributions only for 2x mapped data", () => {
    expect(historyDeepSeekSplit(cycle())).toEqual({ offpeak: 1, peak: 2 });
    const allHigh = cycle({ deepseek: deepseek({ value: 4 }) });
    expect(historyDeepSeekSplit(allHigh)).toEqual({ offpeak: 0, peak: 4 });
    const allLow = cycle({ deepseek: deepseek({ value: 2 }) });
    expect(historyDeepSeekSplit(allLow)).toEqual({ offpeak: 2, peak: 0 });
  });

  it("clamps floating roundoff but refuses a real range or mapping mismatch", () => {
    const rounded = cycle({ deepseek: deepseek({ value: 4.0000001 }) });
    const split = historyDeepSeekSplit(rounded);
    expect(split?.offpeak).toBe(0);
    expect(split?.peak).toBeCloseTo(4.0000001);
    expect(historyDeepSeekSplit(cycle({ deepseek: deepseek({ high: 5 }) }))).toBeNull();
    expect(historyDeepSeekSplit(cycle({ deepseek: deepseek({ value: 1 }) }))).toBeNull();
    expect(historyDeepSeekSplit(cycle({ deepseek: deepseek({ complete: false }) }))).toBeNull();
    expect(historyDeepSeekSplit(cycle({ deepseek: deepseek({ value: null }) }))).toBeNull();
  });

  it("keeps a complete zero-usage cycle recognized as zero", () => {
    const empty = cycle({
      tokens: tokenSplit({ input: 0, cached: 0, output: 0, total: 0, requests: 0 }),
      deepseek: deepseek({ value: null, low: null, high: null, unused: 0 }),
    });
    expect(historyDeepSeekSplit(empty)).toEqual({ offpeak: 0, peak: 0 });
    expect(historyAxisValue(0, "money", "CNY")).toBe("0 CNY");
    expect(historyAxisValue(0.4, "money", "CNY")).toBe("0.4 CNY");
    expect(historyAxisValue(130, "tokens", "")).toBe("130");
  });
});

describe("basis availability and bar limits", () => {
  it("offers provider price only when every displayed cycle has complete actual provider data", () => {
    const complete = detail([cycle()]);
    expect(historyAvailability(complete, 640)).toEqual({ deepseek: true, provider: true });
    const partial = detail([cycle({ provider: provider({ complete: false, value: 0.5 }) })]);
    expect(historyAvailability(partial, 640)).toEqual({ deepseek: true, provider: false });
    const missing = detail([cycle({ provider: provider({ value: null }) })]);
    expect(historyAvailability(missing, 640).provider).toBe(false);
    const mixed = detail([
      cycle(),
      cycle({ start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR, deepseek: deepseek({ complete: false, value: 2 }) }),
    ]);
    expect(historyAvailability(mixed, 640)).toEqual({ deepseek: true, provider: true });
  });

  it("shows 12 or 7 recent short-window cycles but every weekly/monthly cycle", () => {
    const many = Array.from({ length: 14 }, (_, index) => cycle({ start_ms: START + index * 5 * HOUR, end_ms: START + (index + 1) * 5 * HOUR }));
    const five = detail(many);
    expect(historyBarLimit("five_hour", 700)).toBe(12);
    expect(historyBarLimit("daily", 400)).toBe(7);
    expect(historyRows(five, "money", "deepseek", 700, TZ).rows).toHaveLength(12);
    expect(historyRows(five, "money", "deepseek", 400, TZ).rows).toHaveLength(7);
    const weekly = detail(many, { window_info: { mechanism: "anchored", period: "weekly", duration_ms: 7 * DAY } });
    expect(historyRows(weekly, "money", "deepseek", 320, TZ).rows).toHaveLength(14);
  });

  it("labels only non-overlapping period labels, keeping the current cycle", () => {
    const rows = Array.from({ length: 13 }, (_, index) => ({
      label: index === 12 ? "本周期" : `11/${index + 1}`,
      current: index === 12,
    }));
    const placed = historyLabelPlacements(rows, 64, 248);
    const visible = placed.filter(item => item.visible);
    expect(visible.length).toBeLessThan(rows.length);
    expect(visible.some(item => item.current)).toBe(true);
    for (let a = 0; a < visible.length; a++) {
      for (let b = a + 1; b < visible.length; b++) {
        const left = visible[a]!, right = visible[b]!;
        expect(left.left >= right.right + 4 || left.right <= right.left - 4).toBe(true);
      }
    }
    const duplicates = historyLabelPlacements([
      { label: "11/25", current: false }, { label: "11/25", current: false }, { label: "本周期", current: true },
    ], 64, 400).filter(item => item.visible && item.text === "11/25");
    expect(duplicates).toHaveLength(1);
  });
});

describe("history money", () => {
  it("uses DeepSeek values for the official basis and provider values for the provider basis without conversion", () => {
    const rows = historyRows(detail([cycle()]), "money", "deepseek", 640, TZ);
    const row = rows.rows[0]!;
    expect(row.used).toBe(3);
    expect(row.currency).toBe("CNY");
    expect(row.segments.map(segment => [segment.key, segment.value])).toEqual([["offpeak", 1], ["peak", 2]]);
    const providerRows = historyRows(detail([cycle()]), "money", "provider", 640, TZ);
    expect(providerRows.rows[0]!.used).toBe(1.5);
    expect(providerRows.rows[0]!.currency).toBe("USD");
    expect(providerRows.rows[0]!.segments).toEqual([{ key: "used", value: 1.5, label: "用掉" }]);
    expect(historySummary(providerRows)).toBe("最近 1 个周期一共用掉 1.5 USD，没用完的约 0.5 USD。");
  });

  it("refuses to sum money amounts whose splits report different currencies", () => {
    const usd = cycle();
    const eur = cycle({
      start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR,
      provider: provider({ currency: "EUR", value: 2 }),
    });
    const view = historyRows(detail([usd, eur]), "money", "provider", 640, TZ);
    expect(view.rows.map(row => row.currency)).toEqual(["USD", "EUR"]);
    expect(view.currency).toBe("");
    expect(view.totals.used).toBeNull();
    expect(historySummary(view)).toContain("合计已省略");
  });

  it("sums used and closed unused while excluding the in-progress remainder from lost totals", () => {
    const first = cycle({ deepseek: deepseek({ value: 3, low: 2, high: 4, unused: 1 }) });
    const second = cycle({ start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR, deepseek: deepseek({ value: 4, low: 3, high: 6, unused: 3 }) });
    const open = cycle({
      start_ms: START + 10 * HOUR, end_ms: START + 15 * HOUR, in_progress: true,
      deepseek: deepseek({ value: 3, low: 2, high: 4, unused: 100 }),
    });
    const view = historyRows(detail([first, second, open]), "money", "deepseek", 640, TZ);
    expect(view.totals).toEqual({ used: 10, peak: 6, unused: 4, closed: 2 });
    expect(view.rows.at(-1)).toMatchObject({ current: true, label: "本周期", unused: 100, unusedLabel: "还剩" });
    expect(historySummary(view)).toBe("最近 3 个周期一共用掉 10 CNY（其中高峰 6 CNY），没用完的约 4 CNY。");
  });

  it("omits misleading totals when used evidence is incomplete and labels the gap", () => {
    const unknown = cycle({ deepseek: deepseek({ complete: false, value: null }) });
    const view = historyRows(detail([unknown]), "money", "deepseek", 640, TZ);
    expect(view.rows[0]!.used).toBeNull();
    expect(view.rows[0]!.partial).toBe(true);
    expect(historySummary(view)).toBe("最近 1 个周期里有周期用掉数据不完整，合计已省略。");
    expect(historySummary(view)).not.toContain("0 CNY");
    const partial = cycle({ deepseek: deepseek({ complete: false, value: 2 }) });
    const partialView = historyRows(detail([partial]), "money", "deepseek", 640, TZ);
    expect(partialView.rows[0]!.used).toBe(2);
    expect(partialView.rows[0]!.segments).toEqual([{ key: "used", value: 2, label: "用掉" }]);
    expect(partialView.rows[0]!.peakKnown).toBe(false);
    expect(partialView.totals.used).toBeNull();
    expect(historySummary(partialView)).toContain("合计已省略");
  });

  it("keeps a recognized zero total visible and suppresses only the unknown unused total", () => {
    const zero = cycle({
      deepseek: deepseek({ value: 0, low: 0, high: 0, unused: null }),
      tokens: tokenSplit({ input: 0, cached: 0, output: 0, total: 0, requests: 0 }),
    });
    const view = historyRows(detail([zero]), "money", "deepseek", 640, TZ);
    expect(view.totals.used).toBe(0);
    expect(view.totals.unused).toBeNull();
    expect(historySummary(view)).toContain("0 CNY");
    expect(historySummary(view)).toContain("部分周期没用完的值未知，未合计");
  });
});

describe("history tokens", () => {
  it("uses B's total and composition and derives closed unused from an eligible positive own full", () => {
    const view = historyRows(detail([cycle()]), "tokens", "deepseek", 640, TZ);
    const row = view.rows[0]!;
    expect(row.used).toBe(130);
    expect(row.composition).toEqual({ input: 100, cached: 20, output: 10, total: 130 });
    expect(row.unused).toBe(130);
    expect(row.lines.map(line => line.label)).toEqual(["缓存命中", "输入", "输出", "没用完"]);
    expect(historySummary(view)).toBe("最近 1 个周期一共用了 130 tokens，没用完的约 130。");
  });

  it("falls back to combined token capacity and known occupancy without using delta", () => {
    const lowUsage = cycle({
      flags: ["low_usage"], used_percent: 40, used: 40, limit: 100, advance_percent: 90,
      estimate: { money: null, tokens: { value: 260, low: 240, high: 280 } },
    });
    expect(historyTokenUnused(detail([lowUsage]), lowUsage)).toBe(600);
    const absolute = cycle({
      flags: ["gap"], used_percent: null, used: 40, limit: 100, advance_percent: 90,
      estimate: { money: null, tokens: { value: 260, low: 240, high: 280 } },
    });
    expect(historyTokenUnused(detail([absolute]), absolute)).toBe(600);
  });

  it("derives unused from capacity and final occupancy instead of subtracting tracked tokens", () => {
    // First sampled at 60%, ended at 80%: 400K tracked over a 20-point advance
    // implies a 2M window, so the last 20% of the window is 400K unused, not
    // 2M minus the 400K tracked.
    const lateSample = cycle({
      used_percent: 80, used: 80, limit: 100, advance_percent: 20,
      tokens: tokenSplit({ input: 240_000, cached: 60_000, output: 100_000, total: 400_000 }),
      estimate: { money: null, tokens: { value: 2_000_000, low: 1_900_000, high: 2_100_000 } },
    });
    expect(historyTokenUnused(detail([lateSample]), lateSample)).toBe(400_000);
    const view = historyRows(detail([lateSample]), "tokens", "deepseek", 640, TZ);
    expect(view.rows[0]!.unused).toBe(400_000);
    expect(historySummary(view)).toContain("没用完的约 400K");
    expect(historySummary(view)).not.toContain("1.6M");

    // The pooled estimate follows the same capacity-times-unoccupied rule when
    // the cycle's own estimate is not eligible.
    const ineligible = cycle({
      flags: ["low_usage"], used_percent: 80, used: 80, limit: 100, advance_percent: 20,
      tokens: tokenSplit({ input: 240_000, cached: 60_000, output: 100_000, total: 400_000 }),
      estimate: { money: null, tokens: null },
    });
    const pooled = detail([lateSample], {
      estimate: {
        combined: { money: null, tokens: { value: 2_000_000, low: null, high: null }, cycles: 1, current_included: false, start_ms: START, end_ms: START + 5 * HOUR },
        full: null,
        reference: null,
        diff_percent: null,
        conclusion: "insufficient",
      },
    });
    expect(historyTokenUnused(pooled, ineligible)).toBe(400_000);
  });

  it("does not turn missing capacity or occupancy into zero", () => {
    const unknown = cycle({
      flags: ["low_usage"], used_percent: null, used: 40, limit: null,
      estimate: { money: null, tokens: null },
    });
    expect(historyTokenUnused(detail([unknown]), unknown)).toBeNull();
    const noCombined = detail([unknown], { estimate: {
      combined: null,
      full: null,
      reference: null,
      diff_percent: null,
      conclusion: "insufficient",
    } });
    expect(historyTokenUnused(noCombined, unknown)).toBeNull();
    const view = historyRows(noCombined, "tokens", "deepseek", 640, TZ);
    expect(view.rows[0]!.unused).toBeNull();
    expect(historySummary(view)).not.toContain("没用完的约 0");
  });

  it("shows a recognized zero unused value from a fully occupied combined capacity", () => {
    const full = cycle({
      flags: ["low_usage"], used_percent: 100,
      estimate: { money: null, tokens: null },
    });
    const unused = historyTokenUnused(detail([full]), full);
    expect(unused).toBe(0);
    const view = historyRows(detail([full]), "tokens", "deepseek", 640, TZ);
    expect(historySummary(view)).toContain("没用完的约 0");
  });

  it("excludes in-progress remaining tokens and uses the forecast for its own bar", () => {
    const closed = cycle();
    const open = cycle({
      start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR, in_progress: true,
      tokens: tokenSplit({ total: 40, input: 30, cached: 5, output: 5 }),
      estimate: { money: null, tokens: null },
    });
    const view = historyRows(detail([closed, open]), "tokens", "deepseek", 640, TZ);
    expect(view.rows[1]).toMatchObject({ current: true, unused: 700, unusedLabel: "还剩" });
    expect(view.totals.unused).toBe(130);
    expect(historySummary(view)).not.toContain("830");
  });

  it("labels a retained open cycle current only when detail.current matches its time", () => {
    const retained = cycle({
      in_progress: true, used_percent: 80, used: 80, limit: 100,
      tokens: tokenSplit({ total: 400, input: 300, cached: 50, output: 100 }),
      estimate: { money: null, tokens: null },
    });
    const detached = historyRows(detail([retained], { current: null }), "tokens", "deepseek", 640, TZ);
    expect(detached.rows[0]).toMatchObject({ inProgress: true, current: false, label: "11/20" });
    expect(detached.rows[0]!.unused).toBeNull();
    expect(detached.totals).toMatchObject({ closed: 0, unused: null });

    const next = cycle({ start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR, in_progress: true });
    const mismatched = historyRows(detail([retained], { current: current(next) }), "tokens", "deepseek", 640, TZ);
    expect(mismatched.rows[0]).toMatchObject({ current: false, label: "11/20" });
    expect(mismatched.rows[0]!.unused).toBeNull();

    const matched = historyRows(detail([retained]), "tokens", "deepseek", 640, TZ);
    expect(matched.rows[0]).toMatchObject({ current: true, label: "本周期", unused: 700 });
    expect(matched.totals).toMatchObject({ closed: 0, unused: null });
  });

  it("hides the price basis choice and uses the token title and footnote", () => {
    const wrapper = show(detail([cycle()]), "tokens");
    expect(wrapper.find(".foundation-segmented").exists()).toBe(false);
    expect(wrapper.get("h2").text()).toBe("每个周期用了多少 token");
    expect(wrapper.get(".quota-history-foot").text()).toContain("token 包括输入、缓存命中和输出三类");
  });
});

describe("history card", () => {
  it("defaults to DeepSeek prices, disables an incomplete provider choice and exposes the totals copy", () => {
    const partial = cycle({ provider: provider({ complete: false, value: 0.5 }) });
    const wrapper = show(detail([partial]));
    expect(wrapper.get("h2").text()).toBe("每个周期值多少钱");
    expect(wrapper.get("[data-history-summary]").text()).toContain("其中高峰");
    expect(wrapper.findAll("[data-history-bar]")).toHaveLength(1);
    expect(wrapper.find('[data-history-price="provider"]').attributes("disabled")).toBeDefined();
    expect(wrapper.get(".quota-history-foot").text()).toContain("按 DeepSeek 官方价算");
  });

  it("switches to actual provider values only when the complete provider basis is available", async () => {
    const wrapper = show(detail([cycle()]));
    await wrapper.get('[data-history-price="provider"]').trigger("click");
    expect(wrapper.get("[data-history-summary]").text()).toContain("1.5 USD");
    expect(wrapper.get("[data-history-summary]").text()).not.toContain("其中高峰");
    expect(wrapper.get(".quota-history-foot").text()).toContain("按提供商自己的价格算");
  });

  it("keeps DeepSeek as the default even when its evidence is partial", () => {
    const mixed = [
      cycle({ deepseek: deepseek({ complete: false, value: 2 }) }),
      cycle({ start_ms: START + 5 * HOUR, end_ms: START + 10 * HOUR, deepseek: deepseek({ complete: false, value: 3 }) }),
    ];
    const wrapper = show(detail(mixed));
    expect(wrapper.find('[data-history-price="deepseek"]').attributes("disabled")).toBeUndefined();
    expect(wrapper.find('[data-history-price="deepseek"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.find('[data-history-price="provider"]').attributes("disabled")).toBeUndefined();
    expect(wrapper.get("[data-history-summary]").text()).toContain("合计已省略");
  });

  it("supports pointer and keyboard inspection with a complete accessible name", async () => {
    const wrapper = show(detail([cycle()]));
    const bar = wrapper.get("[data-history-bar]");
    expect(bar.attributes("aria-label")).toContain("低峰用掉 1 CNY");
    expect(bar.attributes("aria-label")).toContain("高峰用掉 2 CNY");
    await bar.trigger("pointerdown");
    expect(wrapper.get('[role="tooltip"]').text()).toContain("低峰用掉");
    await bar.trigger("focus");
    await bar.trigger("keydown", { key: "Enter" });
    expect(bar.attributes("aria-pressed")).toBe("true");
  });

  it("follows the unit prop between money and tokens", async () => {
    const wrapper = show(detail([cycle()]));
    expect(wrapper.find(".foundation-segmented").exists()).toBe(true);
    await wrapper.setProps({ unit: "tokens" });
    expect(wrapper.find(".foundation-segmented").exists()).toBe(false);
    expect(wrapper.get("h2").text()).toBe("每个周期用了多少 token");
    expect(wrapper.get("[data-history-summary]").text()).toContain("tokens");
    await wrapper.setProps({ unit: "money" });
    expect(wrapper.find(".foundation-segmented").exists()).toBe(true);
    expect(wrapper.get("h2").text()).toBe("每个周期值多少钱");
  });

  it("uses the measured narrow width to show seven bars", async () => {
    const callbacks: ((entries: { contentRect: { width: number } }[]) => void)[] = [];
    class FakeResizeObserver {
      constructor(callback: (entries: { contentRect: { width: number } }[]) => void) { callbacks.push(callback); }
      observe() {}
      disconnect() {}
    }
    vi.stubGlobal("ResizeObserver", FakeResizeObserver);
    const cycles = Array.from({ length: 10 }, (_, index) => cycle({ start_ms: START + index * 5 * HOUR, end_ms: START + (index + 1) * 5 * HOUR }));
    const wrapper = show(detail(cycles));
    expect(wrapper.findAll("[data-history-bar]")).toHaveLength(10);
    for (const callback of callbacks) callback([{ contentRect: { width: 400 } }]);
    await nextTick();
    expect(wrapper.findAll("[data-history-bar]")).toHaveLength(7);
  });

  it("shows the empty state before the first completed or open cycle exists", () => {
    const wrapper = show(detail([]));
    expect(wrapper.get("[data-history-empty]").text()).toBe("开始记录后，用过一个周期才有数据");
    expect(wrapper.find("[data-history-summary]").exists()).toBe(false);
  });
});

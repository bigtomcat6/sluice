// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { mount, type VueWrapper } from "@vue/test-utils";
import QuotaValueCurrent from "../src/components/usage/QuotaValueCurrent.vue";
import {
  quotaValueAverage, quotaValueChart, quotaValueConclusion, quotaValueMeta, quotaValueOfficial, quotaValueWhen,
} from "../src/components/usage/quota-value-current";
import type {
  QuotaValueChartPoint, QuotaValueCycle, QuotaValueForecast, QuotaValueReference, QuotaValueResult,
} from "../src/control/quota-value-types";

const HOUR = 3_600_000;
const DAY = 86_400_000;
const START = Date.parse("2026-11-21T00:00:00Z");
const ORIGIN = START + 4 * DAY;
const AS_OF = ORIGIN + 2 * HOUR;
const RESET = Date.parse("2026-12-21T00:00:00Z");
const EXHAUST = Date.parse("2026-12-01T04:00:00Z");

function forecast(overrides: Partial<QuotaValueForecast> = {}): QuotaValueForecast {
  return {
    state: "remains",
    measured: true,
    exhausts_at_ms: null,
    at_reset_used: 80,
    at_reset_used_percent: 80,
    at_reset_value: 32,
    remaining_percent: 20,
    remaining_value: 8,
    remaining_tokens: 500_000,
    speed: { unit: "day", percent: 5, value: 2.5, currency: "USD", tokens: 125_000 },
    ...overrides,
  };
}

const UNKNOWN_FORECAST = forecast({
  state: "unknown",
  measured: false,
  at_reset_used: null,
  at_reset_used_percent: null,
  at_reset_value: null,
  remaining_percent: null,
  remaining_value: null,
  remaining_tokens: null,
  speed: { unit: "day", percent: null, value: null, currency: "USD", tokens: null },
});

function chartPoints(): QuotaValueChartPoint[] {
  return [
    { at_ms: START, used_percent: 0, value: 0, currency: "USD", tokens: 0 },
    { at_ms: START + 2 * DAY, used_percent: 20, value: 8, currency: "USD", tokens: 300_000 },
    { at_ms: ORIGIN, used_percent: 63, value: 25, currency: "USD", tokens: 1_000_000 },
  ];
}

function cycle(): QuotaValueCycle {
  return {
    start_ms: START,
    end_ms: RESET,
    reset_ms: RESET,
    in_progress: true,
    unit: "percent",
    limit: 100,
    used: 63,
    used_percent: 63,
    advance_percent: 61,
    resolution: 1,
    flags: [],
    tokens: {
      input: 700_000, cached: 200_000, output: 100_000, total: 1_000_000, unpriced: 0,
      missing: false, requests: 100, failed: 0, incomplete_usage: 0, cached_unknown: 0,
    },
    deepseek: { currency: "CNY", value: 50, low: 40, high: 80, unused: 20, complete: true, unpriced_tokens: 0 },
    provider: { currency: "USD", value: 25, low: null, high: null, unused: 15, complete: true, unpriced_tokens: null },
    estimate: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 1_500_000, low: null, high: null } },
  };
}

function base(): QuotaValueResult {
  const currentCycle = cycle();
  return {
    provider: "go-b",
    vendor: "opencode-go",
    window: "monthly",
    window_info: { mechanism: "anchored", period: "monthly", duration_ms: 30 * DAY },
    from_ms: START - 30 * DAY,
    to_ms: AS_OF,
    as_of_ms: AS_OF,
    currency: "USD",
    price_basis: "provider",
    current: { cycle: currentCycle, forecast: forecast(), chart: chartPoints() },
    cycles: [currentCycle],
    estimate: {
      combined: {
        money: { value: 40, low: 38, high: 42 }, tokens: { value: 1_500_000, low: null, high: null },
        cycles: 2, current_included: true, start_ms: START - 30 * DAY, end_ms: AS_OF,
      },
      full: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 1_500_000, low: null, high: null }, source: "combined" },
      reference: {
        type: "official", value: 12, currency: "USD", source: "opencode.ai/docs/go",
        source_date: "2026-11-01", tokens: 720_000, cycles: 0,
      },
      diff_percent: 233.33,
      conclusion: "normal",
    },
    limitations: [],
    trial: null,
  };
}

function variant(change: (detail: QuotaValueResult) => void): QuotaValueResult {
  const detail = base();
  change(detail);
  return detail;
}

function historyReference(): QuotaValueReference {
  return { type: "history", value: 50, currency: "USD", source: "history_median", source_date: "2026-11-01", tokens: null, cycles: 3 };
}

const wrappers: VueWrapper[] = [];
afterEach(() => {
  for (const wrapper of wrappers.splice(0)) wrapper.unmount();
  vi.unstubAllGlobals();
});

function view(detail = base(), unit: "money" | "tokens" = "money", timeZone = "UTC"): VueWrapper {
  const wrapper = mount(QuotaValueCurrent, { attachTo: document.body, props: { detail, unit, timeZone } });
  wrappers.push(wrapper);
  return wrapper;
}

describe("current quota-value headline and states", () => {
  it("uses the selected fixed-price full and the local reset label", () => {
    const wrapper = view();
    expect(wrapper.get("[data-qvc-used]").text()).toBe("$25");
    expect(wrapper.get("[data-qvc-full]").text()).toBe("$40");
    expect(wrapper.get("[data-qvc-meta]").text()).toBe("OpenCode Go · 每月额度已用 63% · 12/21 重置");
  });

  it("uses the local timezone for a short window reset", () => {
    const detail = variant(value => {
      value.window_info = { mechanism: "rolling", period: "five_hour", duration_ms: 5 * HOUR };
      const current = value.current!.cycle;
      current.start_ms = Date.parse("2026-11-25T00:00:00Z");
      current.end_ms = Date.parse("2026-11-25T05:00:00Z");
      current.reset_ms = current.end_ms;
      value.as_of_ms = Date.parse("2026-11-25T02:00:00Z");
      value.to_ms = value.as_of_ms;
    });
    expect(quotaValueMeta(detail, "Australia/Sydney")).toBe("OpenCode Go · 5 小时额度已用 63% · 今天 16:00 重置");
    expect(quotaValueWhen(Date.parse("2026-11-25T05:00:00Z"), Date.parse("2026-11-25T02:00:00Z"), "Australia/Sydney", true)).toBe("今天 16:00");
  });

  it("shows B's two forecast outcomes and does not invent a curve when B is unknown", () => {
    const remains = view();
    expect(remains.get("[data-qvc-pace]").text()).toBe("照这个速度，到重置时大约用掉 80%，约 $8.00 用不上");
    expect(remains.get("[data-qvc-pace]").attributes("data-tone")).toBe("slow");

    const exhaust = view(variant(value => {
      value.current!.forecast = forecast({
        state: "exhausts",
        exhausts_at_ms: EXHAUST,
        at_reset_used: null,
        at_reset_used_percent: null,
        at_reset_value: null,
        remaining_percent: null,
        remaining_value: null,
        remaining_tokens: null,
      });
    }));
    const exhaustText = exhaust.get("[data-qvc-pace]").text();
    expect(exhaust.get("[data-qvc-pace]").attributes("data-tone")).toBe("hit");
    expect(exhaustText).toContain("照这个速度");
    expect(exhaustText).toContain("12/1");
    expect(exhaustText).toContain("就会用完");

    const unknown = view(variant(value => { value.current!.forecast = UNKNOWN_FORECAST; }));
    expect(unknown.get("[data-qvc-pace]").text()).toBe("数据还不够，暂时无法预测");
    expect(unknown.get("[data-qvc-pace]").attributes("data-tone")).toBe("info");
    expect(unknown.find("[data-qvc-forecast]").exists()).toBe(false);
  });

  it("shows the three conclusion states and official/history wording from B", () => {
    expect(quotaValueConclusion(base())).toEqual({ tone: "ok", text: "✓ 和官方一致" });
    expect(quotaValueConclusion(variant(value => { value.estimate.reference = historyReference(); })))
      .toEqual({ tone: "ok", text: "✓ 和以前一致" });
    expect(quotaValueConclusion(variant(value => {
      value.estimate.conclusion = "reduced";
      value.estimate.diff_percent = -12.3;
    }))).toEqual({ tone: "bad", text: "! 比官方少 12%" });
    expect(quotaValueConclusion(variant(value => {
      value.estimate.reference = historyReference();
      value.estimate.conclusion = "reduced";
      value.estimate.diff_percent = -20;
    }))).toEqual({ tone: "bad", text: "! 比以前少 20%" });
    expect(quotaValueConclusion(variant(value => {
      value.estimate.conclusion = "insufficient";
      value.estimate.reference = null;
      value.estimate.diff_percent = null;
    }))).toEqual({ tone: "info", text: "数据还不够" });
    const wrapper = view();
    expect(wrapper.get("[data-qvc-conclusion]").attributes("data-tone")).toBe("ok");
  });
});

describe("current quota-value units and official marker", () => {
  it("switches money and token headline, mix and price note", () => {
    const money = view();
    expect(money.get("[data-qvc-used]").text()).toBe("$25");
    expect(money.get("[data-qvc-full]").text()).toBe("$40");
    expect(money.find("[data-qvc-mix]").exists()).toBe(false);
    expect(money.get("[data-qvc-average]").text()).toBe("平均每天用掉 $2.50（约 5.0%） · 按 OpenCode Go 自己的价格算");

    const tokens = view(base(), "tokens");
    expect(tokens.get("[data-qvc-used]").text()).toBe("1M tokens");
    expect(tokens.get("[data-qvc-full]").text()).toBe("1.5M tokens");
    expect(tokens.get("[data-qvc-mix]").text()).toBe("其中缓存命中 200K · 输入 700K · 输出 100K");
    expect(tokens.get("[data-qvc-token-note]").text()).toBe("右上角的判断按钱算。缓存命中的 token 比普通输入便宜几十倍，只看 token 数会被使用方式带偏。");
    expect(tokens.get("[data-qvc-average]").text()).toBe("平均每天用掉 125K tokens（约 5.0%）");
    expect(tokens.get("[data-qvc-average]").text()).not.toContain("按 OpenCode Go");
    expect(tokens.find("[data-qvc-official-line]").exists()).toBe(true);

    const deepseek = variant(value => {
      value.price_basis = "deepseek_low";
      value.currency = "CNY";
    });
    expect(quotaValueAverage(deepseek, "money").text).toContain("OpenCode Go 没有公开价格，按 DeepSeek 低峰价算");
  });

  it("draws the official line only for an official, same-currency, numeric comparison over 6%", () => {
    expect(view().find("[data-qvc-official-line]").exists()).toBe(true);
    expect(view().text()).toContain("官方 $12");

    const history = view(variant(value => { value.estimate.reference = historyReference(); }));
    expect(history.find("[data-qvc-official-line]").exists()).toBe(false);

    const close = view(variant(value => {
      value.estimate.reference = { ...value.estimate.reference!, value: 41 };
    }));
    expect(close.find("[data-qvc-official-line]").exists()).toBe(false);

    const currency = view(variant(value => {
      value.estimate.reference = { ...value.estimate.reference!, currency: "CNY" };
    }));
    expect(currency.find("[data-qvc-official-line]").exists()).toBe(false);

    const tokenMissing = view(variant(value => {
      value.estimate.reference = { ...value.estimate.reference!, tokens: null };
    }), "tokens");
    expect(tokenMissing.find("[data-qvc-official-line]").exists()).toBe(false);

    const tokenPresent = view(base(), "tokens");
    expect(tokenPresent.text()).toContain("官方 ≈ 720K");

    const noFull = view(variant(value => { value.estimate.full!.money = null; }));
    expect(noFull.find("[data-qvc-official-line]").exists()).toBe(false);

    expect(view().get("[data-qvc-full-line]").attributes("stroke")).toBe("var(--muted-text)");
    const reduced = view(variant(value => {
      value.estimate.full!.money = { value: 10, low: 9, high: 11 };
      value.estimate.conclusion = "reduced";
      value.estimate.diff_percent = -16.7;
    }));
    expect(reduced.get("[data-qvc-full-line]").attributes("stroke")).toBe("var(--danger)");
  });

  it("keeps the official helper silent for a null token conversion", () => {
    const detail = variant(value => {
      value.estimate.reference = { ...value.estimate.reference!, tokens: null };
    });
    expect(quotaValueOfficial(detail, "tokens")).toBeNull();
    expect(quotaValueOfficial(detail, "money")).not.toBeNull();
  });

  it("keeps official comparability, threshold and direction on B's fixed money diff in token mode", () => {
    const nearMoney = variant(value => {
      value.estimate.full!.money = { value: 41, low: 40, high: 42 };
      value.estimate.full!.tokens = { value: 1_500_000, low: null, high: null };
      value.estimate.reference = { ...value.estimate.reference!, value: 40, tokens: 500_000 };
    });
    expect(quotaValueOfficial(nearMoney, "money")).toBeNull();
    expect(quotaValueOfficial(nearMoney, "tokens")).toBeNull();
    const near = view(nearMoney, "tokens");
    expect(near.find("[data-qvc-official-line]").exists()).toBe(false);
    expect(near.get("[data-qvc-full-line]").attributes("stroke")).toBe("var(--muted-text)");

    const shortInMoney = variant(value => {
      value.estimate.full!.money = { value: 10, low: 9, high: 11 };
      value.estimate.reference = { ...value.estimate.reference!, value: 12, tokens: 500_000 };
    });
    const short = view(shortInMoney, "tokens");
    expect(short.find("[data-qvc-official-line]").exists()).toBe(true);
    expect(short.text()).toContain("官方 ≈ 500K");
    expect(short.get("[data-qvc-full-line]").attributes("stroke")).toBe("var(--danger)");

    const shortInTokensOnly = variant(value => {
      value.estimate.full!.tokens = { value: 500_000, low: null, high: null };
      value.estimate.reference = { ...value.estimate.reference!, tokens: 720_000 };
    });
    const tokenOnly = view(shortInTokensOnly, "tokens");
    expect(tokenOnly.find("[data-qvc-official-line]").exists()).toBe(true);
    expect(tokenOnly.get("[data-qvc-full-line]").attributes("stroke")).toBe("var(--muted-text)");
  });
});

describe("current quota-value chart", () => {
  it("starts the forecast at the last observation while 现在 stays at B's as_of", () => {
    const chart = quotaValueChart(base(), "money", "UTC", 720)!;
    const nowTick = chart.xTicks.find(tick => tick.label === "现在")!;
    const expectedNowX = chart.plotLeft + (AS_OF - START) / (RESET - START) * (chart.plotRight - chart.plotLeft);
    expect(nowTick.x).toBeCloseTo(expectedNowX, 5);
    expect(chart.forecast!.start.at_ms).toBe(ORIGIN);
    expect(chart.origin!.at_ms).toBe(ORIGIN);
    expect(chart.forecast!.end.at_ms).toBe(RESET);
    expect(chart.nowMS).toBe(AS_OF);

    const wrapper = view();
    const svg = wrapper.get("[data-qvc-chart]");
    expect(svg.attributes("data-qvc-forecast-start-ms")).toBe(String(ORIGIN));
    expect(svg.attributes("data-qvc-now-ms")).toBe(String(AS_OF));
    expect(wrapper.findAll("[data-qvc-x-tick]").filter(tick => tick.attributes("data-label") === "现在")).toHaveLength(1);
  });

  it("truncates an exhausting forecast at the full line and uses B's end time", () => {
    const detail = variant(value => {
      value.current!.forecast = forecast({
        state: "exhausts",
        exhausts_at_ms: EXHAUST,
        at_reset_used: null,
        at_reset_used_percent: null,
        at_reset_value: null,
        remaining_percent: null,
        remaining_value: null,
        remaining_tokens: null,
      });
    });
    const wrapper = view(detail);
    const path = wrapper.get("[data-qvc-forecast]");
    const full = wrapper.get("[data-qvc-full-line]");
    expect(path.attributes("data-end-ms")).toBe(String(EXHAUST));
    expect(path.attributes("data-end-value")).toBe("40");
    expect(path.attributes("y2")).toBe(full.attributes("y2"));
    expect(wrapper.text()).toContain("12/1 用完");
  });

  it("puts a token remains endpoint at round(full tokens × reset percent)", () => {
    const chart = quotaValueChart(base(), "tokens", "UTC", 720)!;
    expect(chart.forecast!.end.value).toBe(1_200_000);
    const wrapper = view(base(), "tokens");
    expect(wrapper.get("[data-qvc-forecast]").attributes("data-end-value")).toBe("1200000");
    expect(wrapper.text()).toContain("到重置约 1.2M");
  });

  it("plots the token remains endpoint on B's eligible current capacity, not the pooled headline", () => {
    const detail = variant(value => {
      value.estimate.full!.tokens = { value: 1_000_000, low: null, high: null };
      value.current!.cycle.estimate!.tokens = { value: 2_000_000, low: null, high: null };
      value.current!.forecast = forecast({ at_reset_used_percent: 50, remaining_tokens: 1_000_000 });
    });
    const chart = quotaValueChart(detail, "tokens", "UTC", 720)!;
    expect(chart.forecast!.end.value).toBe(1_000_000);
    const wrapper = view(detail, "tokens");
    expect(wrapper.get("[data-qvc-forecast]").attributes("data-end-value")).toBe("1000000");
    expect(wrapper.get("[data-qvc-pace]").text()).toContain("约 1M tokens 用不上");
  });

  it("falls back to the pooled token capacity when the current cycle is not forecast-eligible", () => {
    const detail = variant(value => {
      value.estimate.full!.tokens = { value: 1_000_000, low: null, high: null };
      value.current!.cycle.estimate!.tokens = { value: 2_000_000, low: null, high: null };
      value.current!.cycle.flags = ["gap"];
      value.current!.forecast = forecast({ at_reset_used_percent: 50 });
    });
    expect(quotaValueChart(detail, "tokens", "UTC", 720)!.forecast!.end.value).toBe(500_000);
  });

  it("omits a token remains endpoint when no forecast capacity basis is known", () => {
    const detail = variant(value => {
      value.estimate.full!.tokens = null;
      value.current!.cycle.estimate = null;
      value.current!.forecast = forecast({ at_reset_used_percent: 50 });
    });
    expect(quotaValueChart(detail, "tokens", "UTC", 720)!.forecast).toBeNull();
  });

  it("drops colliding ticks without dropping start, now or reset", () => {
    for (const width of [720, 420, 300]) {
      const chart = quotaValueChart(base(), "money", "UTC", width)!;
      const sorted = [...chart.xTicks].sort((a, b) => a.left - b.left);
      for (let index = 1; index < sorted.length; index++) {
        expect(sorted[index - 1]!.right + 6).toBeLessThanOrEqual(sorted[index]!.left);
      }
      expect(chart.xTicks.some(tick => tick.label === "现在"), `now at ${width}`).toBe(true);
      expect(chart.xTicks.some(tick => tick.label === "11/21"), `start at ${width}`).toBe(true);
      expect(chart.xTicks.some(tick => tick.label === "12/21"), `reset at ${width}`).toBe(true);
      expect(chart.xTicks.every(tick => tick.left >= 0 && tick.right <= width)).toBe(true);
    }
    expect(quotaValueChart(base(), "money", "UTC", 720)!.xTicks.length).toBeGreaterThan(3);
  });

  it("does not manufacture a chart when the fixed-price or token series is unknown", () => {
    const detail = variant(value => {
      value.price_basis = "none";
      value.currency = "";
      value.estimate.full = null;
      value.current!.forecast = UNKNOWN_FORECAST;
      value.current!.chart = chartPoints().map(point => ({ ...point, value: null, currency: "", tokens: null }));
      value.current!.cycle.provider.value = null;
      value.current!.cycle.deepseek.low = null;
    });
    const wrapper = view(detail);
    expect(wrapper.find("[data-qvc-chart]").exists()).toBe(false);
    expect(wrapper.get("[data-qvc-chart-empty]").text()).toContain("没有可用的固定价格");
    expect(wrapper.get("[data-qvc-used]").text()).toBe("未知");
  });
});

describe("current quota-value inspection", () => {
  it("offers keyboard inspection, a text table and a stable slider label", async () => {
    const wrapper = view();
    const svg = wrapper.get("[data-qvc-chart]");
    expect(svg.attributes("role")).toBe("slider");
    expect(svg.attributes("aria-label")).toBe("本周期已用和预测时间图");
    expect(wrapper.findAll("[data-qvc-row]")).toHaveLength(4);
    expect(wrapper.get("[data-qvc-table]").text()).toContain("预测");

    await svg.trigger("focus");
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("已用");
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("$25");

    await svg.trigger("keydown", { key: "ArrowRight" });
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("预测");
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("平均每天");

    await svg.trigger("keydown", { key: "End" });
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("$32");
    expect(svg.attributes("aria-valuetext")).toContain("预测");

    await svg.trigger("keydown", { key: "Home" });
    expect(wrapper.get("[data-qvc-tip]").text()).toContain("$0.00");
    await svg.trigger("keydown", { key: "Escape" });
    expect(wrapper.find("[data-qvc-tip]").exists()).toBe(false);
  });

  it("supports pointer and touch dragging inspection without network access", async () => {
    const fetched = vi.fn();
    vi.stubGlobal("fetch", fetched);
    const wrapper = view();
    const svg = wrapper.get("[data-qvc-chart]");
    const element = svg.element as SVGSVGElement;
    element.getBoundingClientRect = () => ({
      x: 0, y: 0, left: 0, top: 0, right: 720, bottom: 270, width: 720, height: 270,
      toJSON: () => ({}),
    }) as DOMRect;
    const pointer = (type: string, values: Record<string, unknown>) => {
      const event = new Event(type, { bubbles: true, cancelable: true });
      for (const [key, value] of Object.entries(values)) Object.defineProperty(event, key, { value });
      element.dispatchEvent(event);
    };

    pointer("pointermove", { clientX: 300, pointerType: "mouse" });
    await wrapper.vm.$nextTick();
    expect(wrapper.find("[data-qvc-tip]").exists()).toBe(true);
    const pointerText = wrapper.get("[data-qvc-tip]").text();

    pointer("pointerdown", { clientX: 470, pointerId: 7, pointerType: "touch" });
    await wrapper.vm.$nextTick();
    expect(wrapper.get("[data-qvc-tip]").text()).not.toBe(pointerText);
    pointer("pointermove", { clientX: 520, pointerId: 7, pointerType: "touch" });
    await wrapper.vm.$nextTick();
    const dragged = wrapper.get("[data-qvc-tip]").text();
    pointer("pointerup", { clientX: 520, pointerId: 7, pointerType: "touch" });
    await wrapper.vm.$nextTick();
    expect(wrapper.get("[data-qvc-tip]").text()).toBe(dragged);
    expect(fetched).not.toHaveBeenCalled();
  });
});

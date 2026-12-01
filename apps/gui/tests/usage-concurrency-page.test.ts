// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import { hotSnapshotFixture } from "./control/test-fixtures";
import {
  CONCURRENCY_AS_OF,
  concurrencyBucket,
  concurrencyChoice,
  concurrencyDetail,
  concurrencyEnvelope,
  concurrencyLevel,
  concurrencySummary,
} from "./usage-concurrency-fixture";
import { USAGE_CONCURRENCY_PATH, type UsageConcurrencyBucket, type UsageConcurrencyDetail } from "../src/control/concurrency-types";

const native = vi.hoisted(() => ({
  invoke: vi.fn(),
  handlers: [] as ((event: unknown) => void)[],
}));
vi.mock("@tauri-apps/api/core", () => ({
  invoke: native.invoke,
  Channel: class { constructor(handler: (event: unknown) => void) { native.handlers.push(handler); } },
}));

import { UsageHost } from "./usage-host";
import { CONTROL_URL } from "../src/transport/tauri-fetch";

const wrappers: VueWrapper[] = [];
const MINUTE = 60_000;

function response(value: unknown, status = 200): Response {
  return status === 200 ? new Response(JSON.stringify(value)) : new Response("", { status });
}
function query(url: string): URLSearchParams {
  const index = url.indexOf("?");
  return new URLSearchParams(index < 0 ? "" : url.slice(index + 1));
}
// The synthetic control response follows the requested day exactly, as the
// Core's identity check requires; no test may pin an unrelated day.
function requestedDayStart(url: string): number {
  const value = query(url).get("day_start");
  return value === null ? Number.NaN : Date.parse(value);
}
function detailEnvelope(url: string, detail: (dayStart: number) => UsageConcurrencyDetail): Response {
  return response(concurrencyEnvelope([], detail(requestedDayStart(url))));
}

function snapshot(): Snapshot {
  const base = hotSnapshotFixture();
  return {
    ...base,
    providers: [
      { ...base.providers[0]!, id: "go-b", name: "Go B" },
      { ...base.providers[0]!, id: "mistral", name: "Mistral" },
    ],
  };
}

function pageSeries(dayStart: number): UsageConcurrencyBucket[] {
  return Array.from({ length: 48 }, (_, index) => {
    const start = dayStart + index * 30 * MINUTE;
    if (index < 10) return concurrencyBucket(start, { total_tps: 230 - index * 4, line_tps: 114 - index * 0.2 });
    if (index === 10) return concurrencyBucket(start, { busy_ms: 30_000, avg_concurrency: null, total_tps: null, line_tps: null });
    if (index === 11) return concurrencyBucket(start, { total_tps: 120, line_tps: 100 });
    return concurrencyBucket(start, { busy_ms: 0, avg_concurrency: null, total_tps: null, line_tps: null });
  });
}

function goDetail(dayStart: number): UsageConcurrencyDetail {
  const levels = Array.from({ length: 16 }, (_, index) => concurrencyLevel(index + 1, {
    total_tps: 90 * (index + 1),
    line_tps: 118 - index * 0.5,
    sample_ms: index + 1 === 7 ? 4 * MINUTE : (index + 1) * 7 * MINUTE,
    enough: index + 1 !== 7,
  }));
  return concurrencyDetail({
    provider: "go-b",
    as_of_ms: dayStart + 17 * 60 * MINUTE,
    limit_concurrency: 10,
    window: { from_ms: dayStart - 72 * 60 * MINUTE, to_ms: dayStart + 17 * 60 * MINUTE },
    day: { from_ms: dayStart, to_ms: dayStart + 17 * 60 * MINUTE },
    avg72: {
      levels,
      summary: concurrencySummary({ busy_ms: 900 * MINUTE, avg_concurrency: 4.2, total_tps: 700, line_tps: 118 }),
    },
    today: {
      levels: [
        concurrencyLevel(1, { sample_ms: 75 * MINUTE, total_tps: 92, line_tps: 106 }),
        concurrencyLevel(2, { sample_ms: 59.8 * MINUTE, total_tps: 187, line_tps: 113 }),
        concurrencyLevel(3, { sample_ms: 30.2 * MINUTE, total_tps: 293, line_tps: 116 }),
      ],
      summary: concurrencySummary(),
      series: pageSeries(dayStart),
    },
    verdict: { kind: "at_limit", best: 16, best_total_tps: 1440 },
  });
}

function mistralDetail(dayStart: number): UsageConcurrencyDetail {
  return concurrencyDetail({
    provider: "mistral",
    as_of_ms: dayStart + 17 * 60 * MINUTE,
    limit_concurrency: null,
    window: { from_ms: dayStart - 72 * 60 * MINUTE, to_ms: dayStart + 17 * 60 * MINUTE },
    day: { from_ms: dayStart, to_ms: dayStart + 17 * 60 * MINUTE },
    avg72: {
      levels: [concurrencyLevel(1, { total_tps: 96, line_tps: 114 })],
      summary: concurrencySummary({ busy_ms: 300 * MINUTE, avg_concurrency: 1.2, total_tps: 96, line_tps: 114 }),
    },
    today: {
      levels: [],
      summary: concurrencySummary({ busy_ms: 5 * MINUTE, avg_concurrency: 1.1, total_tps: 90, line_tps: 108 }),
      series: [],
    },
    verdict: { kind: "single", best: null, best_total_tps: null },
  });
}

type PageFixture = {
  discovery?: () => Response | Promise<Response>;
  detail?: (url: string) => Response | Promise<Response>;
};
function pageFetch(options: PageFixture = {}) {
  const calls: string[] = [];
  let usageCalls = 0;
  const choices = [concurrencyChoice("go-b", "opencode-go"), concurrencyChoice("mistral", "mistral")];
  const fetch: FetchLike = async url => {
    if (url === CONTROL_URL + USAGE_CONCURRENCY_PATH) {
      calls.push(url);
      return options.discovery ? options.discovery() : response(concurrencyEnvelope(choices, null));
    }
    if (url.startsWith(CONTROL_URL + USAGE_CONCURRENCY_PATH + "?")) {
      calls.push(url);
      if (options.detail) return options.detail(url);
      const provider = query(url).get("provider");
      return detailEnvelope(url, provider === "mistral" ? mistralDetail : goDetail);
    }
    usageCalls++;
    return response(null, 404);
  };
  return { fetch, calls, usageCalls: () => usageCalls };
}

type UsageHostWrapper = VueWrapper<InstanceType<typeof UsageHost>>;
function mountUsage(fetch: FetchLike, connected = true): UsageHostWrapper {
  const wrapper = mount(UsageHost, { attachTo: document.body, props: { snapshot: snapshot(), connected, active: true, fetch } }) as UsageHostWrapper;
  wrappers.push(wrapper);
  return wrapper;
}
async function openConcurrency(wrapper: UsageHostWrapper): Promise<void> {
  await wrapper.get('[aria-label="用量视图"] [data-segment-value="concurrency"]').trigger("click");
  await flushPromises();
}

beforeEach(() => {
  native.handlers.splice(0);
  native.invoke.mockReset();
});
afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  vi.useRealTimers();
});

describe("Usage concurrency view", () => {
  it("adds the third view option, starts on 明细 and does not read until opened", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.get('[aria-label="用量视图"] [data-segment-value="concurrency"]').text()).toBe("并行速度");
    expect(fixture.calls).toEqual([]);
  });

  it("reads discovery then the first account with a canonical local-midnight day_start", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    const usageBefore = fixture.usageCalls();
    await openConcurrency(wrapper);

    expect(fixture.calls).toHaveLength(2);
    expect(wrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("ready");
    expect(wrapper.get("[data-concurrency-account]").text()).toContain("OpenCode Go · Go B");
    const detailURL = fixture.calls[1]!;
    const params = query(detailURL);
    expect(params.get("provider")).toBe("go-b");
    expect(params.get("day_start")).toMatch(/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$/);
    expect(fixture.usageCalls()).toBe(usageBefore);
    expect(wrapper.get("[data-concurrency-verdict]").text()).toBe("已经开到并发上限 10 条，总速度还在涨，可以试着调高上限。");
  });

  it("rejects a detail whose day does not match the requested local midnight", async () => {
    const fixture = pageFetch({
      detail: url => detailEnvelope(url, dayStart => goDetail(dayStart - 24 * 60 * MINUTE)),
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(wrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("error");
    expect(wrapper.get("[data-concurrency-status]").text()).toBe("并行速度响应无法识别");
    expect(wrapper.find("[data-concurrency-verdict]").exists()).toBe(false);
  });

  it("renders hollow low-sample points, the 16+ label and the configured limit line", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(wrapper.get('[data-concurrency-point][data-set="avg72"][data-key="total"][data-level="7"]').attributes("data-hollow")).toBe("true");
    expect(wrapper.get('[data-concurrency-xtick="16"]').text()).toBe("16+");
    expect(wrapper.find("[data-concurrency-limit]").exists()).toBe(true);
    expect(wrapper.get("[data-concurrency-limit-label]").text()).toContain("并发上限 10");
    expect(wrapper.get("[data-concurrency-chart]").attributes("aria-label")).toContain("总速度和每条线速度");
  });

  it("switches accounts, reads the new provider, and drops the limit line when none is configured", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    await wrapper.get("[data-concurrency-account]").setValue("mistral");
    await flushPromises();

    expect(query(fixture.calls.at(-1)!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-subtitle]").text()).toBe("当天样本太少，先只看 72 小时平均。");
    expect(wrapper.find("[data-concurrency-limit]").exists()).toBe(false);
    expect(wrapper.get("[data-concurrency-verdict]").text()).toBe("这 72 小时里这个账号基本只有 1 条线在跑，还看不出并行的影响。");
  });

  it("shows both the selected day and the 72-hour values in the level tooltip", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    await wrapper.get('[data-concurrency-hit="2"]').trigger("focus");
    await flushPromises();
    const tip = wrapper.get("[data-concurrency-tip]");
    expect(tip.text()).toContain("2 条同时在跑");
    expect(tip.text()).toContain("当天");
    expect(tip.text()).toContain("72 小时平均");
    expect(tip.text()).toContain("187");
    expect(tip.text()).toContain("180");
    await wrapper.get('[data-concurrency-hit="2"]').trigger("blur");
    expect(wrapper.find("[data-concurrency-tip]").exists()).toBe(false);
  });

  it("exposes both periods' numbers on the level focus controls", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const hit = wrapper.get('[data-concurrency-hit="2"]');
    expect(hit.element.tagName).toBe("BUTTON");
    const label = hit.attributes("aria-label")!;
    expect(label).toContain("2 条同时在跑");
    expect(label).toContain("当天");
    expect(label).toContain("187 tok/s");
    expect(label).toContain("72 小时平均");
    expect(label).toContain("180 tok/s");
    expect(label).toContain("左右方向键");

    await hit.trigger("focus");
    await flushPromises();
    expect(wrapper.get("[data-concurrency-tip]").attributes("role")).toBe("tooltip");
    expect(wrapper.get("[data-concurrency-tip]").attributes("aria-hidden")).toBeUndefined();
    expect(wrapper.get("[data-concurrency-tip]").text()).toContain("2 条同时在跑");
    await hit.trigger("keydown", { key: "ArrowRight" });
    await flushPromises();
    expect((document.activeElement as HTMLElement).getAttribute("data-concurrency-hit")).toBe("3");
    expect(wrapper.get("[data-concurrency-tip]").text()).toContain("3 条同时在跑");
    await wrapper.get('[data-concurrency-hit="3"]').trigger("blur");
    expect(wrapper.find("[data-concurrency-tip]").exists()).toBe(false);
  });

  it("keeps a touch tap pinned on the level chart while a mouse leave clears it", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const hit = wrapper.get('[data-concurrency-hit="2"]');
    await hit.trigger("pointerenter", { pointerType: "touch" });
    await hit.trigger("pointerdown", { pointerType: "touch" });
    await hit.trigger("pointerup", { pointerType: "touch" });
    await hit.trigger("pointerleave", { pointerType: "touch" });
    await hit.trigger("click");
    await flushPromises();
    expect(wrapper.get("[data-concurrency-tip]").text()).toContain("2 条同时在跑");

    await hit.trigger("pointerenter", { pointerType: "mouse" });
    await hit.trigger("pointerleave", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.get("[data-concurrency-tip]").text()).toContain("2 条同时在跑");

    await hit.trigger("click");
    await flushPromises();
    expect(wrapper.find("[data-concurrency-tip]").exists()).toBe(false);

    await hit.trigger("pointerenter", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.get("[data-concurrency-tip]").text()).toContain("2 条同时在跑");
    await hit.trigger("pointerleave", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.find("[data-concurrency-tip]").exists()).toBe(false);
  });

  it("draws card two only from today's summary, with average annotations and an isolated point", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const day = wrapper.get("[data-usage-concurrency-day]");
    expect(day.text()).not.toContain("72");
    expect(day.get('[data-concurrency-day-average="total"]').attributes("data-value")).toBe("230");
    expect(day.get('[data-concurrency-day-average-label="total"]').text()).toBe("平均 230");
    expect(day.get('[data-concurrency-day-average-label="line"]').text()).toBe("平均 114");
    expect(day.find('[data-concurrency-day-isolated="total"]').exists()).toBe(true);
    expect(day.get('[data-concurrency-day-concurrency-average]').text()).toContain("平均 2.35 条");
  });

  it("shares the crosshair tip facts and explains a sub-minute bucket", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    await wrapper.get('[data-concurrency-day-hit="0"]').trigger("pointerenter");
    await flushPromises();
    const tip = wrapper.get("[data-concurrency-day-tip]");
    expect(tip.text()).toContain("跑了");
    expect(tip.text()).toContain("10 分钟");
    expect(tip.text()).toContain("总速度");
    expect(tip.text()).toContain("230 tok/s");
    expect(wrapper.get('[data-concurrency-day-crosshair]').attributes("opacity")).toBe("1");

    await wrapper.get('[data-concurrency-day-hit="10"]').trigger("pointerenter");
    await flushPromises();
    expect(wrapper.get("[data-concurrency-day-tip]").text()).toContain("只跑了不到 1 分钟");
  });

  it("keeps a touch tap pinned on the day chart while a mouse leave clears it", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const hit = wrapper.get('[data-concurrency-day-hit="0"]');
    await hit.trigger("pointerenter", { pointerType: "touch" });
    await hit.trigger("pointerdown", { pointerType: "touch" });
    await hit.trigger("pointerup", { pointerType: "touch" });
    await hit.trigger("pointerleave", { pointerType: "touch" });
    await hit.trigger("click");
    await flushPromises();
    expect(wrapper.get("[data-concurrency-day-tip]").text()).toContain("230 tok/s");

    await hit.trigger("pointerenter", { pointerType: "mouse" });
    await hit.trigger("pointerleave", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.get("[data-concurrency-day-tip]").text()).toContain("230 tok/s");

    await hit.trigger("click");
    await flushPromises();
    expect(wrapper.find("[data-concurrency-day-tip]").exists()).toBe(false);

    await hit.trigger("pointerenter", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.get("[data-concurrency-day-tip]").text()).toContain("230 tok/s");
    await hit.trigger("pointerleave", { pointerType: "mouse" });
    await flushPromises();
    expect(wrapper.find("[data-concurrency-day-tip]").exists()).toBe(false);
  });

  it("shows the empty copy when no upstream account ran in the last 72 hours", async () => {
    const fixture = pageFetch({ discovery: () => response(concurrencyEnvelope([], null)) });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(wrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("empty");
    expect(wrapper.get("[data-concurrency-status]").text()).toBe("近 72 小时没有上游请求");
    expect(wrapper.find("[data-concurrency-account]").exists()).toBe(false);
    expect(fixture.calls).toHaveLength(1);
  });

  it("does not duplicate reads when switching away and back, but refreshes reload the pair", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(2);
    await wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(2);
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.calls).toHaveLength(4);
    expect(fixture.calls[2]).toBe(CONTROL_URL + USAGE_CONCURRENCY_PATH);
    expect(query(fixture.calls[3]!).get("provider")).toBe("go-b");
    const callsAfterRefresh = fixture.calls.length;
    await wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(callsAfterRefresh);
  });

  it("retries an explicit refresh interrupted by leaving the view before discovery completes", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(CONCURRENCY_AS_OF);
    let release!: (value: Response) => void;
    let discovery = 0;
    const nextChoices = [concurrencyChoice("mistral", "mistral")];
    const fixture = pageFetch({
      discovery: () => {
        switch (++discovery) {
          case 1: return response(concurrencyEnvelope([concurrencyChoice("go-b", "opencode-go"), ...nextChoices], null));
          case 2: return new Promise<Response>(resolve => { release = resolve; });
          default: return response(concurrencyEnvelope(nextChoices, null));
        }
      },
    });
    const wrapper = mountUsage(fixture.fetch);
    const leave = () => wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await openConcurrency(wrapper);
    expect(wrapper.get("[data-concurrency-account]").text()).toContain("OpenCode Go · Go B");
    expect(wrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("ready");

    await wrapper.get("[data-usage-refresh]").trigger("click");
    expect(fixture.calls).toHaveLength(3);
    await leave();
    release(response(concurrencyEnvelope(nextChoices, null)));
    await flushPromises();

    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(5);
    expect(fixture.calls[3]).toBe(CONTROL_URL + USAGE_CONCURRENCY_PATH);
    expect(query(fixture.calls[4]!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-account]").text()).not.toContain("Go B");
    expect(wrapper.get("[data-concurrency-verdict]").text()).toContain("只有 1 条线");

    await leave();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(5);
  });

  it("keeps an explicit refresh pending when the switched account's detail is interrupted", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(CONCURRENCY_AS_OF);
    let releaseRefreshDiscovery!: (value: Response) => void;
    let releaseSecondMistral!: (value: Response) => void;
    let discovery = 0, mistralDetails = 0;
    const choices = [concurrencyChoice("go-b", "opencode-go"), concurrencyChoice("mistral", "mistral")];
    const fixture = pageFetch({
      discovery: () => {
        discovery++;
        if (discovery === 2) return new Promise<Response>(resolve => { releaseRefreshDiscovery = resolve; });
        return response(concurrencyEnvelope(choices, null));
      },
      detail: url => {
        const provider = query(url).get("provider");
        if (provider === "mistral") {
          mistralDetails++;
          if (mistralDetails === 2) return new Promise<Response>(resolve => { releaseSecondMistral = resolve; });
        }
        return detailEnvelope(url, provider === "mistral" ? mistralDetail : goDetail);
      },
    });
    const wrapper = mountUsage(fixture.fetch);
    const leave = () => wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(2);
    await wrapper.get("[data-concurrency-account]").setValue("mistral");
    await flushPromises();
    await wrapper.get("[data-concurrency-account]").setValue("go-b");
    await flushPromises();
    expect(fixture.calls).toHaveLength(4);

    await wrapper.get("[data-usage-refresh]").trigger("click");
    expect(fixture.calls).toHaveLength(5);
    await wrapper.get("[data-concurrency-account]").setValue("mistral");
    await flushPromises();
    expect(fixture.calls).toHaveLength(6);
    releaseRefreshDiscovery(response(concurrencyEnvelope(choices, null)));
    await flushPromises();
    expect(fixture.calls).toHaveLength(6);
    await leave();
    releaseSecondMistral(detailEnvelope(fixture.calls[5]!, mistralDetail));
    await flushPromises();

    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(8);
    expect(fixture.calls[6]).toBe(CONTROL_URL + USAGE_CONCURRENCY_PATH);
    expect(query(fixture.calls[7]!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-verdict]").text()).toContain("只有 1 条线");

    await leave();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(8);
  });

  it("retries interrupted refresh discovery even after the switched account's detail settles", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(CONCURRENCY_AS_OF);
    let releaseRefreshDiscovery!: (value: Response) => void;
    let discovery = 0;
    const go = concurrencyChoice("go-b", "opencode-go");
    const nextChoices = response(concurrencyEnvelope([go], null));
    const fixture = pageFetch({
      discovery: () => {
        switch (++discovery) {
          case 1: return response(concurrencyEnvelope([go, concurrencyChoice("mistral", "mistral")], null));
          case 2: return new Promise<Response>(resolve => { releaseRefreshDiscovery = resolve; });
          default: return nextChoices;
        }
      },
    });
    const wrapper = mountUsage(fixture.fetch);
    const account = () => wrapper.get("[data-concurrency-account]");
    await openConcurrency(wrapper);
    await account().setValue("mistral");
    await flushPromises();
    await account().setValue("go-b");
    await flushPromises();

    await wrapper.get("[data-usage-refresh]").trigger("click");
    await account().setValue("mistral");
    await flushPromises();
    expect(fixture.calls).toHaveLength(6);
    expect(query(fixture.calls[5]!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-verdict]").text()).toContain("只有 1 条线");

    await wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await openConcurrency(wrapper);
    releaseRefreshDiscovery(response(concurrencyEnvelope([go], null)));
    await flushPromises();

    expect(fixture.calls).toHaveLength(8);
    expect(fixture.calls[6]).toBe(CONTROL_URL + USAGE_CONCURRENCY_PATH);
    expect(query(fixture.calls[7]!).get("provider")).toBe("go-b");
    expect((account().element as HTMLSelectElement).value).toBe("go-b");
    expect(account().text()).not.toContain("Mistral");
  });

  it("remembers the selected account across a view round trip and reads that account once", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    await wrapper.get("[data-concurrency-account]").setValue("mistral");
    await flushPromises();
    expect(fixture.calls).toHaveLength(3);
    expect(query(fixture.calls.at(-1)!).get("provider")).toBe("mistral");

    await wrapper.get('[aria-label="用量视图"] [data-segment-value="quota"]').trigger("click");
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(3);
    expect((wrapper.get("[data-concurrency-account]").element as HTMLSelectElement).value).toBe("mistral");
    expect(query(fixture.calls.at(-1)!).get("provider")).toBe("mistral");
  });

  it("abandons an in-flight account read and starts the newly selected account", async () => {
    let releaseGo!: (value: Response) => void;
    const fixture = pageFetch({
      detail: url => {
        const provider = query(url).get("provider");
        if (provider === "go-b") return new Promise<Response>(resolve => { releaseGo = resolve; });
        return detailEnvelope(url, mistralDetail);
      },
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(2);
    await wrapper.get("[data-concurrency-account]").setValue("mistral");
    await flushPromises();
    expect(query(fixture.calls.at(-1)!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-verdict]").text()).toContain("只有 1 条线");
    releaseGo(detailEnvelope(fixture.calls[1]!, goDetail));
    await flushPromises();
    expect(wrapper.get("[data-concurrency-verdict]").text()).toContain("只有 1 条线");
  });

  it("invalidates a pending old detail when refresh discovery now only offers another account", async () => {
    let release!: (value: Response) => void;
    let discovery = 0;
    const fixture = pageFetch({
      discovery: () => {
        discovery++;
        const choices = discovery === 1
          ? [concurrencyChoice("go-b", "opencode-go"), concurrencyChoice("mistral", "mistral")]
          : [concurrencyChoice("mistral", "mistral")];
        return response(concurrencyEnvelope(choices, null));
      },
      detail: url => query(url).get("provider") === "mistral"
        ? detailEnvelope(url, mistralDetail)
        : new Promise<Response>(resolve => { release = resolve; }),
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    expect(fixture.calls).toHaveLength(2);
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.calls).toHaveLength(4);
    expect(fixture.calls[2]).toBe(CONTROL_URL + USAGE_CONCURRENCY_PATH);
    expect(query(fixture.calls[3]!).get("provider")).toBe("mistral");
    expect(wrapper.get("[data-concurrency-subtitle]").text()).toBe("当天样本太少，先只看 72 小时平均。");

    release!(detailEnvelope(fixture.calls[3]!, goDetail));
    await flushPromises();
    expect(wrapper.get("[data-concurrency-subtitle]").text()).toBe("当天样本太少，先只看 72 小时平均。");
  });

  it("handles loading, an older Core and disconnect like the quota-value view", async () => {
    let release!: (value: Response) => void;
    const loading = pageFetch({ discovery: () => new Promise<Response>(resolve => { release = resolve; }) });
    const loadingWrapper = mountUsage(loading.fetch);
    await flushPromises();
    await openConcurrency(loadingWrapper);
    expect(loadingWrapper.get("[data-concurrency-status]").text()).toBe("正在加载并行速度…");
    expect(loadingWrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("loading");
    expect((loadingWrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(true);
    release(response(concurrencyEnvelope([], null)));
    await flushPromises();

    const oldCore = pageFetch({ discovery: () => response(null, 404) });
    const oldWrapper = mountUsage(oldCore.fetch);
    await flushPromises();
    await openConcurrency(oldWrapper);
    expect(oldWrapper.get("[data-concurrency-status]").text()).toBe("更新 Core 后可用");
    expect(oldWrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("unsupported");
    expect((oldWrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(false);

    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    await wrapper.setProps({ connected: false });
    await flushPromises();
    expect(wrapper.get("[data-usage-concurrency-state]").attributes("data-usage-concurrency-state")).toBe("stale");
    expect(wrapper.get("[data-concurrency-status]").text()).toBe("未连接");
    expect(wrapper.find("[data-concurrency-verdict]").exists()).toBe(true);
    expect((wrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(true);
  });

  it("refreshes only the concurrency view from the toolbar and records the read time", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const usageBefore = fixture.usageCalls();
    expect(wrapper.get("[data-concurrency-updated]").text()).toContain("更新于");
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.calls).toHaveLength(4);
    expect(fixture.usageCalls()).toBe(usageBefore);
  });

  it("keeps the footnote's explicit exclusions and explains why total speed is lower", async () => {
    const wrapper = mountUsage(pageFetch().fetch);
    await flushPromises();
    await openConcurrency(wrapper);
    const foot = wrapper.get("[data-concurrency-footnote]").text();
    expect(foot).toContain("被打断");
    expect(foot).toContain("不计入");
    expect(foot).toContain("等首字");
    expect(foot).toContain("空闲不拉低速度");
  });
});

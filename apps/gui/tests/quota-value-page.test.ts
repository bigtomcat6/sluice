// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { quotaCycle, quotaDetail, quotaEnvelope, quotaWindow, QUOTA_VALUE_TEST_PATH } from "./quota-value-fixture";

const native = vi.hoisted(() => ({
  invoke: vi.fn(),
  handlers: [] as ((event: unknown) => void)[],
}));
vi.mock("@tauri-apps/api/core", () => ({
  invoke: native.invoke,
  Channel: class { constructor(handler: (event: unknown) => void) { native.handlers.push(handler); } },
}));
vi.mock("../src/components/usage/QuotaValueCurrent.vue", async () => {
  const { defineComponent, h } = await import("vue");
  return {
    default: defineComponent({
      name: "MockQuotaValueCurrent",
      props: { detail: { type: Object, required: true }, unit: { type: String, required: true }, timeZone: { type: String, required: true } },
      setup(props) {
        return () => h("div", {
          "data-mock-current": (props.detail as { window: string }).window,
          "data-mock-current-unit": props.unit,
          "data-mock-current-zone": props.timeZone,
          "data-mock-current-currency": (props.detail as { currency: string }).currency,
          "data-mock-current-reads": String((props.detail as { cycles: unknown[] }).cycles.length),
        });
      },
    }),
  };
});
vi.mock("../src/components/usage/QuotaValueHistory.vue", async () => {
  const { defineComponent, h } = await import("vue");
  return {
    default: defineComponent({
      name: "MockQuotaValueHistory",
      props: { detail: { type: Object, required: true }, unit: { type: String, required: true }, timeZone: { type: String, required: true } },
      setup(props) {
        return () => h("div", {
          "data-mock-history": (props.detail as { window: string }).window,
          "data-mock-history-unit": props.unit,
          "data-mock-history-zone": props.timeZone,
          "data-mock-history-cycles": String((props.detail as { cycles: unknown[] }).cycles.length),
        });
      },
    }),
  };
});

import { UsageHost } from "./usage-host";
import { CONTROL_URL } from "../src/transport/tauri-fetch";
import { USAGE_VALUE_PATH } from "../src/control/usage-value-types";

const wrappers: VueWrapper[] = [];
function supportedSnapshot(): Snapshot {
  const base = hotSnapshotFixture();
  return {
    ...base,
    providers: [{ ...base.providers[0]!, id: "m", name: "Mistral", base_url: "https://api.mistral.ai/v1" }],
  };
}

function response(value: unknown, status = 200): Response {
  return status === 200 ? new Response(JSON.stringify(value)) : new Response("", { status });
}

function query(url: string): URLSearchParams {
  const index = url.indexOf("?");
  return new URLSearchParams(index < 0 ? "" : url.slice(index + 1));
}

type QuotaFixture = {
  discovery?: () => Response | Promise<Response>;
  detail?: (url: string) => Response | Promise<Response>;
  value?: () => Response | Promise<Response>;
};

function pageFetch(quota: QuotaFixture = {}) {
  const quotaCalls: string[] = [];
  const valueCalls: string[] = [];
  let usageCalls = 0;
  const allChoices = quotaWindow(
    ["go-b", "opencode-go", "rolling"],
    ["go-b", "opencode-go", "weekly"],
    ["go-b", "opencode-go", "monthly"],
  );
  const fetch: FetchLike = async url => {
    if (url === CONTROL_URL + QUOTA_VALUE_TEST_PATH) {
      quotaCalls.push(url);
      return quota.discovery ? quota.discovery() : response(quotaEnvelope(allChoices));
    }
    if (url.startsWith(CONTROL_URL + QUOTA_VALUE_TEST_PATH + "?")) {
      quotaCalls.push(url);
      if (quota.detail) return quota.detail(url);
      return response(quotaEnvelope([], quotaDetail({ provider: query(url).get("provider")!, window: query(url).get("window")! })));
    }
    if (url === CONTROL_URL + USAGE_VALUE_PATH) {
      valueCalls.push(url);
      return quota.value ? quota.value() : response({ accounts: [] });
    }
    usageCalls++;
    return response(null, 404);
  };
  return { fetch, quotaCalls, valueCalls, usageCalls: () => usageCalls };
}

function mountUsage(fetch: FetchLike, snapshot: Snapshot = hotSnapshotFixture(), connected = true): UsageHostWrapper {
  const wrapper = mount(UsageHost, { attachTo: document.body, props: { snapshot, connected, active: true, fetch } }) as UsageHostWrapper;
  wrappers.push(wrapper);
  return wrapper;
}
type UsageHostWrapper = VueWrapper<InstanceType<typeof UsageHost>>;

async function openQuota(wrapper: UsageHostWrapper): Promise<void> {
  await wrapper.get('[data-segment-value="quota"]').trigger("click");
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

describe("Usage quota-value view", () => {
  it("stays on 明细 by default and preserves its filters and export control", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.find('[aria-label="用量视图"] [data-segment-value="quota"]').exists()).toBe(true);
    expect(wrapper.get('[aria-label="用量视图"] [data-segment-value="quota"]').text()).toBe("USD");
    expect(wrapper.find('[aria-label="时间范围"]').exists()).toBe(true);
    expect(wrapper.find("[data-usage-filters]").exists()).toBe(true);
    expect(wrapper.find("[data-export-start]").exists()).toBe(true);
    expect(wrapper.find("[data-quota-value-account]").exists()).toBe(false);
    expect(fixture.quotaCalls).toEqual([]);
    expect(fixture.valueCalls).toEqual([]);
  });

  it("opens the account/window/unit view, hides detail-only controls, and leaves unit changes local", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    const usageBefore = fixture.usageCalls();
    await openQuota(wrapper);

    expect(fixture.quotaCalls).toHaveLength(2);
    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("ready");
    expect(wrapper.find('[aria-label="时间范围"]').exists()).toBe(false);
    expect(wrapper.find("[data-usage-filters]").exists()).toBe(false);
    expect(wrapper.find("[data-export-start]").exists()).toBe(false);
    expect(wrapper.get("[data-quota-value-account]").text()).toContain("OpenCode Go · go-b");
    expect(wrapper.get('[aria-label="额度窗口"] [data-segment-value="monthly"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.get('[aria-label="额度价值单位"] [data-segment-value="money"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.find("[data-quota-value-trial]").exists()).toBe(true);
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current")).toBe("monthly");
    expect(wrapper.get("[data-mock-history]").attributes("data-mock-history")).toBe("monthly");
    expect(wrapper.get("[data-quota-value-updated]").text()).toContain("更新于");
    expect(fixture.usageCalls()).toBe(usageBefore);

    const reads = fixture.quotaCalls.length;
    const valueReads = fixture.valueCalls.length;
    await wrapper.get('[aria-label="额度价值单位"] [data-segment-value="tokens"]').trigger("click");
    await flushPromises();
    expect(fixture.quotaCalls).toHaveLength(reads);
    expect(fixture.valueCalls).toHaveLength(valueReads);
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current-unit")).toBe("tokens");
    expect(wrapper.get("[data-mock-history]").attributes("data-mock-history-unit")).toBe("tokens");
    const zone = wrapper.get("[data-mock-current]").attributes("data-mock-current-zone");
    expect(zone).toBeTruthy();
  });

  it("refreshes only the quota view from the toolbar", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);
    const quotaReads = fixture.quotaCalls.length;
    const usageReads = fixture.usageCalls();
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.quotaCalls).toHaveLength(quotaReads + 2);
    expect(fixture.usageCalls()).toBe(usageReads);
  });

  it("shows the loading, older Core, empty and error states with their copy", async () => {
    let release!: (value: Response) => void;
    const loading = pageFetch({ discovery: () => new Promise<Response>(resolve => { release = resolve; }) });
    const loadingWrapper = mountUsage(loading.fetch);
    await flushPromises();
    await openQuota(loadingWrapper);
    expect(loadingWrapper.get("[data-quota-value-status]").text()).toBe("正在加载额度价值…");
    expect(loadingWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("loading");
    expect((loadingWrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(true);
    release(response(quotaEnvelope([])));
    await flushPromises();

    const oldCore = pageFetch({ discovery: () => response(null, 404) });
    const oldWrapper = mountUsage(oldCore.fetch);
    await flushPromises();
    await openQuota(oldWrapper);
    expect(oldWrapper.get("[data-quota-value-status]").text()).toBe("更新 Core 后可用");
    expect(oldWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("unsupported");
    // An explicit refresh may retry after the user replaces the Core; the
    // automatic poll stays stopped while the interface is unsupported.
    expect((oldWrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(false);

    const empty = pageFetch({ discovery: () => response(quotaEnvelope([])) });
    const emptyWrapper = mountUsage(empty.fetch);
    await flushPromises();
    await openQuota(emptyWrapper);
    expect(emptyWrapper.get("[data-quota-value-status]").text()).toBe("没有支持额度查询的账号");
    expect(emptyWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("empty");

    const noData = pageFetch({ discovery: () => response(quotaEnvelope([])) });
    const noDataWrapper = mountUsage(noData.fetch, supportedSnapshot());
    await flushPromises();
    await openQuota(noDataWrapper);
    expect(noDataWrapper.get("[data-quota-value-status]").text()).toBe("开始记录后，用过一个周期才有数据");
    expect(noDataWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("no-data");
    expect(noDataWrapper.find("[data-mock-current]").exists()).toBe(false);

    const noReads = pageFetch({
      detail: url => response(quotaEnvelope([], quotaDetail({
        provider: query(url).get("provider")!,
        window: query(url).get("window")!,
        current: null,
        cycles: [],
        estimate: { combined: null, full: null, reference: null, diff_percent: null, conclusion: "insufficient" },
      }))),
    });
    const noReadsWrapper = mountUsage(noReads.fetch);
    await flushPromises();
    await openQuota(noReadsWrapper);
    expect(noReadsWrapper.get("[data-quota-value-status]").text()).toBe("开始记录后，用过一个周期才有数据");
    expect(noReadsWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("no-data");
    expect(noReadsWrapper.find("[data-mock-current]").exists()).toBe(false);

    const failed = pageFetch({ detail: () => response(null, 503) });
    const failedWrapper = mountUsage(failed.fetch);
    await flushPromises();
    await openQuota(failedWrapper);
    expect(failedWrapper.get("[data-quota-value-status]").text()).toBe("额度价值暂时不可用");
    expect(failedWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("error");
    expect(failedWrapper.get("[data-quota-value-status]").attributes("role")).toBe("alert");
  });

  it("shows 数据还不够 when the current cycle is missing but history exists", async () => {
    const fixture = pageFetch({
      detail: url => response(quotaEnvelope([], quotaDetail({
        provider: query(url).get("provider")!,
        window: query(url).get("window")!,
        current: null,
        cycles: [quotaCycle({ in_progress: false, used: 80 })],
        estimate: { combined: null, full: null, reference: null, diff_percent: null, conclusion: "insufficient" },
      }))),
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);
    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("insufficient");
    expect(wrapper.get("[data-quota-value-status]").text()).toBe("数据还不够");
    expect(wrapper.find("[data-mock-current]").exists()).toBe(true);
    expect(wrapper.get("[data-mock-history]").attributes("data-mock-history-cycles")).toBe("1");
  });

  it("retains the same account data on disconnect and marks it stale with the read time", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);
    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("ready");

    await wrapper.setProps({ connected: false });
    await flushPromises();
    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("stale");
    expect(wrapper.get("[data-quota-value-status]").text()).toBe("未连接");
    expect(wrapper.get("[data-quota-value-updated]").text()).toContain("上次读取");
    expect(wrapper.get("[data-quota-value-updated]").text()).toContain("数据已过时");
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current")).toBe("monthly");
    expect((wrapper.get("[data-usage-refresh]").element as HTMLButtonElement).disabled).toBe(true);
  });

  it("returns to 明细 with its controls after leaving the quota view", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);
    expect(wrapper.find("[data-quota-value-account]").exists()).toBe(true);

    await wrapper.get('[aria-label="用量视图"] [data-segment-value="detail"]').trigger("click");
    await flushPromises();
    expect(wrapper.find("[data-quota-value-account]").exists()).toBe(false);
    expect(wrapper.find('[aria-label="时间范围"]').exists()).toBe(true);
    expect(wrapper.find("[data-usage-filters]").exists()).toBe(true);
    expect(wrapper.find("[data-export-start]").exists()).toBe(true);

    // The page stays mounted, so the chosen account/window survives a round trip
    // to the detail view even though the read is refreshed on return.
    await openQuota(wrapper);
    expect(wrapper.get("[data-quota-value-account]").element).toBeTruthy();
    expect(wrapper.get('[aria-label="额度窗口"] [data-segment-value="monthly"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current")).toBe("monthly");
  });

  it("shows USD estimates for accounts without quota windows and keeps zero and partial explicit", async () => {
    const fixture = pageFetch({
      discovery: () => response(quotaEnvelope([])),
      value: () => response({
        accounts: [
          { provider_id: "a", cumulative: { usd: 0, status: "complete" }, last_30_days: { usd: 0.0042, status: "partial" } },
          { provider_id: "orphan", cumulative: { usd: null, status: "unavailable" }, last_30_days: { usd: 12.5, status: "complete" } },
        ],
      }),
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);

    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("empty");
    expect(wrapper.get("[data-quota-value-status]").text()).toBe("没有支持额度查询的账号");
    const first = wrapper.get('[data-usage-value-account="a"]');
    expect(first.text()).toContain("A");
    expect(first.get("[data-usage-value-cumulative]").text()).toBe("$0.00");
    expect(first.get("[data-usage-value-30d]").text()).toBe("$0.0042");
    expect(first.get('[data-usage-value-partial="last_30_days"]').text()).toBe("部分");
    expect(first.find('[data-usage-value-partial="cumulative"]').exists()).toBe(false);

    const second = wrapper.get('[data-usage-value-account="orphan"]');
    expect(second.text()).toContain("orphan");
    expect(second.get("[data-usage-value-cumulative]").text()).toBe("—");
    expect(second.find('[data-usage-value-partial="cumulative"]').exists()).toBe(false);
    expect(second.get("[data-usage-value-30d]").text()).toBe("$12.50");
    expect(wrapper.get("[data-usage-value-note]").text()).toBe("按当前模型映射和 USD 标价估算，仅含保留记录，不代表历史账单。");
    expect(fixture.valueCalls).toEqual([CONTROL_URL + USAGE_VALUE_PATH]);
  });

  it("keeps the quota cards when only the USD estimate read fails", async () => {
    const fixture = pageFetch({ value: () => response(null, 503) });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);

    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("ready");
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current")).toBe("monthly");
    expect(wrapper.get("[data-usage-value-state]").attributes("data-usage-value-state")).toBe("error");
    expect(wrapper.get("[data-usage-value-status]").text()).toBe("USD 估算暂时不可用");
    expect(wrapper.get("[data-usage-value-status]").attributes("role")).toBe("alert");
    expect(wrapper.find("[data-usage-value-note]").exists()).toBe(false);
  });

  it("keeps estimates visible when the quota read fails or the Core predates the add-on", async () => {
    const value = () => response({
      accounts: [{ provider_id: "a", cumulative: { usd: 1.25, status: "complete" }, last_30_days: { usd: 0.5, status: "complete" } }],
    });
    const failedQuota = pageFetch({ discovery: () => response(null, 503), value });
    const failedWrapper = mountUsage(failedQuota.fetch);
    await flushPromises();
    await openQuota(failedWrapper);
    expect(failedWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("error");
    expect(failedWrapper.get('[data-usage-value-account="a"]').text()).toContain("$1.25");

    const oldCore = pageFetch({ value: () => response(null, 404) });
    const oldWrapper = mountUsage(oldCore.fetch);
    await flushPromises();
    await openQuota(oldWrapper);
    expect(oldWrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("ready");
    expect(oldWrapper.get("[data-mock-current]").attributes("data-mock-current")).toBe("monthly");
    expect(oldWrapper.find("[data-usage-value-list]").exists()).toBe(false);
    expect(oldWrapper.find("[data-usage-value-status]").exists()).toBe(false);
  });

  it("keeps the existing CNY quota card amounts separate from USD estimates", async () => {
    const fixture = pageFetch({
      detail: url => response(quotaEnvelope([], quotaDetail({
        provider: query(url).get("provider")!,
        window: query(url).get("window")!,
        currency: "CNY",
      }))),
      value: () => response({
        accounts: [{ provider_id: "a", cumulative: { usd: 3, status: "complete" }, last_30_days: { usd: 1, status: "complete" } }],
      }),
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);

    expect(wrapper.get("[data-quota-value-state]").attributes("data-quota-value-state")).toBe("ready");
    expect(wrapper.get("[data-mock-current]").attributes("data-mock-current-currency")).toBe("CNY");
    expect(wrapper.get('[data-usage-value-account="a"]').text()).toContain("$3.00");
    expect(wrapper.get('[data-usage-value-account="a"]').text()).toContain("$1.00");
  });

  it("refreshes the USD estimate from the toolbar alongside quota", async () => {
    const fixture = pageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await openQuota(wrapper);
    expect(fixture.valueCalls).toHaveLength(1);
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.valueCalls).toHaveLength(2);
  });
});

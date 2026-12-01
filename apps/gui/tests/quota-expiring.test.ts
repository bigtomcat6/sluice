// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { defineComponent, h, ref, toRef, type PropType } from "vue";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import { decodeQuotaExpiring } from "../src/control/quota-expiring-decode";
import { QUOTA_EXPIRING_PATH, type QuotaExpiringWindow } from "../src/control/quota-expiring-types";
import QuotaExpiringTable from "../src/components/usage/QuotaExpiringTable.vue";
import {
  quotaExpiringPeriodLabel, quotaExpiringRemainingPercent, quotaExpiringResetText,
  quotaExpiringRows, quotaExpiringValueText,
} from "../src/components/usage/quota-expiring-format";
import { useQuotaExpiring } from "../src/composables/useQuotaExpiring";
import { decodeRoutingExtensions, NO_ROUTING_EXTENSIONS, readRoutingExtensions } from "../src/control/routing-extensions";

const wrappers: VueWrapper[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); });

function item(overrides: Partial<QuotaExpiringWindow> = {}): QuotaExpiringWindow {
  return {
    provider: "opencode-go-b",
    provider_name: "OpenCode Go B",
    window_id: "weekly",
    period: "week",
    used_percent: 59,
    resets_at: new Date(2026, 11, 1, 18, 0, 0).toISOString(),
    checked_at: new Date(2026, 11, 1, 11, 50, 0).toISOString(),
    stale: false,
    remaining_value_usd: 12.3,
    ...overrides,
  };
}

function response(value: unknown, status = 200): Response {
  return status === 200 ? new Response(JSON.stringify(value)) : new Response("", { status });
}

describe("expiring quota decoding and formatting", () => {
  it("decodes the bounded row shape and rejects unknown or out-of-range fields", () => {
    const rows = decodeQuotaExpiring({ windows: [item()] });
    expect(rows).toHaveLength(1);
    expect(rows[0]!.provider_name).toBe("OpenCode Go B");
    expect(rows[0]!.remaining_value_usd).toBe(12.3);
    expect(() => decodeQuotaExpiring({ windows: [], extra: true })).toThrow();
    expect(() => decodeQuotaExpiring({ windows: [{ ...item(), used_percent: 101 }] })).toThrow();
    expect(() => decodeQuotaExpiring({ windows: [{ ...item(), period: "year" }] })).toThrow();
    expect(() => decodeQuotaExpiring({ windows: [{ ...item(), unknown: true }] })).toThrow();
    expect(() => decodeQuotaExpiring({ windows: [{ ...item(), remaining_value_usd: -1 }] })).toThrow();
  });

  it("sorts by reset deadline and formats labels, remaining percent and values", () => {
    const early = item({ provider: "b", resets_at: new Date(2026, 11, 2, 8, 0, 0).toISOString() });
    const late = item({ provider: "a", resets_at: new Date(2026, 11, 3, 8, 0, 0).toISOString() });
    expect(quotaExpiringRows([late, early]).map(row => row.provider)).toEqual(["b", "a"]);
    expect(quotaExpiringPeriodLabel("short")).toBe("5 小时");
    expect(quotaExpiringPeriodLabel("month")).toBe("月");
    expect(quotaExpiringPeriodLabel("unknown")).toBe("未知");
    expect(quotaExpiringRemainingPercent(item({ used_percent: 59 }))).toBe(41);
    expect(quotaExpiringValueText(12.3)).toBe("$12.30");
    expect(quotaExpiringValueText(null)).toBe("—");
  });

  it("writes today, weekday and calendar reset text", () => {
    const now = new Date(2026, 11, 1, 12, 0, 0).getTime();
    expect(quotaExpiringResetText(item({ resets_at: new Date(2026, 11, 1, 18, 0, 0).toISOString() }), now)).toBe("今天 18:00 · 6 小时");
    expect(quotaExpiringResetText(item({ resets_at: new Date(2026, 11, 3, 8, 0, 0).toISOString() }), now)).toBe("周四 08:00");
    expect(quotaExpiringResetText(item({ resets_at: new Date(2026, 11, 10, 0, 0, 0).toISOString() }), now)).toBe("12/10 00:00");
  });

  it("renders sorted rows, the stale tag and an explicit empty value", async () => {
    const now = new Date(2026, 11, 1, 12, 0, 0).getTime();
    const wrapper = mount(QuotaExpiringTable, {
      props: {
        now,
        items: [
          item({ provider: "late", provider_name: "late", resets_at: new Date(2026, 11, 3, 8, 0, 0).toISOString() }),
          item({ provider: "early", provider_name: "early", resets_at: new Date(2026, 11, 1, 18, 0, 0).toISOString(), stale: true, remaining_value_usd: null }),
        ],
      },
    });
    wrappers.push(wrapper);
    expect(wrapper.get("[data-quota-expiring]").text()).toContain("7 天内会重置的额度");
    const rows = wrapper.findAll("tbody tr");
    expect(rows[0]!.text()).toContain("early");
    expect(rows[0]!.text()).toContain("数据较旧");
    expect(rows[0]!.get("[data-quota-expiring-value]").attributes("data-quota-expiring-value")).toBe("null");
    expect(rows[0]!.get("[data-quota-expiring-value]").text()).toBe("—");
    expect(rows[1]!.get("[data-quota-expiring-value]").text()).toBe("$12.30");
    const hidden = mount(QuotaExpiringTable, { props: { items: [item()], enabled: false } });
    wrappers.push(hidden);
    expect(hidden.find("[data-quota-expiring]").exists()).toBe(false);
    const empty = mount(QuotaExpiringTable, { props: { items: [] } });
    wrappers.push(empty);
    expect(empty.find("[data-quota-expiring]").exists()).toBe(false);
  });
});

const ExpiringProbe = defineComponent({
  props: {
    fetch: { type: Function as PropType<FetchLike>, required: true },
    active: { type: Boolean, default: true },
    connected: { type: Boolean, default: true },
    enabled: { type: Boolean, default: true },
  },
  setup(props, { expose }) {
    const flow = useQuotaExpiring({
      fetch: props.fetch,
      active: toRef(props, "active"),
      connected: toRef(props, "connected"),
      enabled: toRef(props, "enabled"),
    });
    expose({ flow });
    return () => h("div");
  },
});
describe("expiring quota reads and capability gate", () => {
  it("reads the 168-hour list once and hides on 404", async () => {
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      return response({ windows: [item()] });
    };
    const wrapper = mount(ExpiringProbe, { props: { fetch } });
    wrappers.push(wrapper);
    const flow = (wrapper.vm as unknown as { flow: ReturnType<typeof useQuotaExpiring> }).flow;
    await flushPromises();
    expect(calls).toEqual([`tauri-control://core${QUOTA_EXPIRING_PATH}?within_hours=168`]);
    expect(flow.windows.value).toHaveLength(1);

    const missing = mount(ExpiringProbe, { props: { fetch: async () => response({}, 404) } });
    wrappers.push(missing);
    await flushPromises();
    const unsupported = (missing.vm as unknown as { flow: ReturnType<typeof useQuotaExpiring> }).flow;
    expect(unsupported.phase.value).toBe("unsupported");
    expect(unsupported.windows.value).toEqual([]);
  });

  it("treats extensions false, 404 and transport failure as hidden", async () => {
    // The gate is the shared declaration App refreshes; an older Core's 404 and
    // a transport failure both leave every feature false, and an unknown future
    // key must not disturb the known flag.
    expect(decodeRoutingExtensions({ version: 1, quota_expiring: true, future: 1 }).quota_expiring).toBe(true);
    expect(decodeRoutingExtensions({ version: 1, quota_expiring: false }).quota_expiring).toBe(false);
    expect(decodeRoutingExtensions({ version: 1 }).quota_expiring).toBe(false);
    expect(decodeRoutingExtensions(null).quota_expiring).toBe(false);
    expect(NO_ROUTING_EXTENSIONS.quota_expiring).toBe(false);
    const read = (fetch: FetchLike) => readRoutingExtensions({ fetch, signal: new AbortController().signal, baseUrl: "", token: "" });
    expect((await read(async () => response({}, 404))).quota_expiring).toBe(false);
    expect((await read(async () => response({ version: 1, quota_expiring: true }))).quota_expiring).toBe(true);
    await expect(read(async () => { throw new Error("route missing"); })).rejects.toThrow();
  });
});

// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { computed, ref } from "vue";
import { mount } from "@vue/test-utils";
import ProviderQuotaSummary from "../src/components/ProviderQuotaSummary.vue";
import type { ProviderQuotaModel } from "../src/composables/useProviderQuota";
import type { QuotaReport, QuotaVendor, QuotaWindow } from "../src/control/quota-client";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
});

// All instants are built in local time, so the expectations follow the machine
// timezone instead of assuming UTC.
const at = (year: number, month: number, day: number, hour: number, minute: number, second = 0) =>
  new Date(year, month - 1, day, hour, minute, second).getTime();
const iso = (year: number, month: number, day: number, hour: number, minute: number, second = 0) =>
  new Date(year, month - 1, day, hour, minute, second).toISOString();
const NOW = at(2026, 12, 2, 13, 50);

const report = (windows: QuotaWindow[], vendor: QuotaVendor = "opencode-go", over: Partial<QuotaReport> = {}): QuotaReport => ({
  provider: "a", vendor, config_revision: "a".repeat(64), status: "ready",
  checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z", plan: null, windows, balances: [], exhaustion: null, ...over,
});

function summary(windows: QuotaWindow[], vendor: QuotaVendor = "opencode-go", over: Partial<QuotaReport> = {}, now = NOW): ReturnType<typeof mount> {
  const visible = ref<QuotaReport | null>(report(windows, vendor, over));
  const model = {
    visible, loading: ref(false), status: computed(() => "额度已更新"), warning: computed(() => ""), queued: ref(false),
  } as unknown as ProviderQuotaModel;
  const wrapper = mount(ProviderQuotaSummary, { props: { model, now } });
  mounted.push(wrapper);
  return wrapper;
}

const win = (over: Partial<QuotaWindow> = {}): QuotaWindow => ({
  id: "rolling", unit: "percent", used: 0, limit: 100, remaining: 100, used_percent: 0, limited: false, resets_at: null, ...over,
});
const plan = (resetsAt: string | null, autoRenew?: boolean): NonNullable<QuotaReport["plan"]> => ({
  id: "individual", resets_at: resetsAt, ...(autoRenew === undefined ? {} : { auto_renew: autoRenew }),
});
const timeTexts = (w: ReturnType<typeof mount>) => w.findAll(".provider-quota-time").map(node => node.text());
const leftTexts = (w: ReturnType<typeof mount>) => w.findAll(".provider-quota-left").map(node => node.text());

describe("provider quota summary layout", () => {
  it("puts the label, meter, percentage and reset time on one aligned line per window", () => {
    const w = summary([
      win({ id: "rolling", used: 0, used_percent: 0, remaining: 100, resets_at: null }),
      win({ id: "weekly", used: 10, used_percent: 10, remaining: 90, resets_at: iso(2026, 12, 7, 9, 0) }),
      win({ id: "monthly", used: 50, used_percent: 50, remaining: 50, resets_at: iso(2026, 12, 21, 9, 0) }),
    ]);
    expect(w.findAll(".provider-quota-label").map(label => label.text())).toEqual(["5 小时", "每周", "每月"]);
    expect(w.findAll("meter").map(meter => meter.attributes("value"))).toEqual(["100", "90", "50"]);
    expect(leftTexts(w)).toEqual(["100%", "90%", "50%"]);
    expect(timeTexts(w)).toEqual(["未开始", "4 天 19 小时后重置", "12/21 重置 · 18 天"]);
    expect(w.findAll(".provider-quota-time")[0]!.attributes("title")).toBe("第一次使用后开始计时");
    expect(w.findAll(".provider-quota-time")[1]!.attributes("title")).toContain("2026");
  });

  it("keeps CommandCode's monthly row on the subscription clock and tests all renewal states", () => {
    const windows = [
      win({ id: "rolling", unit: "credits", used: 10, used_percent: 10, remaining: 90, resets_at: null }),
      win({ id: "weekly", unit: "credits", used: 20, used_percent: 20, remaining: 80, resets_at: null }),
    ];
    const balances = [{ id: "monthly", unit: "credits", remaining: 35 } as const];

    const renewed = summary(windows, "commandcode", { plan: plan(iso(2026, 12, 19, 10, 58), true), balances });
    expect(renewed.findAll(".provider-quota-label").map(label => label.text())).toEqual(["5 小时", "每周", "每月", "订阅"]);
    expect(leftTexts(renewed)).toEqual(["90%", "80%", "50%"]);
    expect(renewed.findAll(".provider-quota-time").map(node => node.text())).toEqual([
      "重置时间未知", "重置时间未知", "随订阅重置", "12/19 续费 · 16 天",
    ]);
    expect(renewed.get(".provider-quota-subscription .foundation-status-tag").text()).toBe("自动续费");
    expect(renewed.get(".provider-quota-subscription .provider-quota-time").attributes("data-tone")).toBe("normal");

    const cancelled = summary(windows, "commandcode", { plan: plan(iso(2026, 12, 19, 10, 58), false), balances });
    expect(timeTexts(cancelled).at(-2)).toBe("随订阅到期");
    expect(cancelled.findAll(".provider-quota-subscription .foundation-status-tag")).toHaveLength(0);
    expect(cancelled.findAll(".provider-quota-time").at(-2)!.attributes("data-tone")).toBe("warning");
    expect(cancelled.findAll(".provider-quota-time").at(-1)!.attributes("data-tone")).toBe("warning");
    expect(timeTexts(cancelled).at(-1)).toBe("12/19 到期 · 16 天");

    const unknown = summary(windows, "commandcode", { plan: plan(iso(2026, 12, 19, 10, 58)), balances });
    expect(timeTexts(unknown).at(-2)).toBe("随订阅重置");
    expect(unknown.findAll(".provider-quota-subscription .foundation-status-tag")).toHaveLength(0);
    expect(timeTexts(unknown).at(-1)).toBe("12/19 本期结束 · 16 天");
    expect(unknown.findAll(".provider-quota-time").at(-1)!.attributes("data-tone")).toBe("normal");

    const noPlan = summary(windows, "commandcode", { plan: null, balances });
    expect(noPlan.find(".provider-quota-subscription").exists()).toBe(false);
    expect(noPlan.findAll(".provider-quota-label").map(label => label.text())).toEqual(["5 小时", "每周"]);
  });

  it("adds an OpenDesign subscription row after its windows", () => {
    const w = summary([
      win({ id: "rolling", unit: "credits", used_exact: "1", limit_exact: "2", remaining_exact: "1", used: null, limit: null, remaining: null, used_percent: null, resets_at: iso(2026, 12, 2, 18, 49) }),
    ], "opendesign", { plan: plan(iso(2026, 12, 24, 4, 30)) });
    expect(w.find(".provider-quota-subscription").exists()).toBe(true);
    expect(w.get(".provider-quota-subscription .provider-quota-label").text()).toBe("订阅");
    expect(w.get(".provider-quota-subscription .provider-quota-time").text()).toBe("12/24 本期结束 · 21 天");
    const rows = w.findAll(".provider-quota-bar");
    expect(rows.at(-1)!.classes()).toContain("provider-quota-subscription");
  });

  it("names an exhausted ClinePass month with 恢复 and the danger treatment", () => {
    const w = summary([
      win({ id: "monthly", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: iso(2026, 12, 16, 10, 52) }),
    ], "clinepass");
    const row = w.get(".provider-quota-bar");
    expect(row.classes()).toContain("provider-quota-empty");
    expect(w.get(".provider-quota-left").text()).toBe("0%");
    expect(w.get(".provider-quota-time").text()).toBe("12/16 恢复 · 13 天");
    expect(w.get(".provider-quota-time").attributes("data-tone")).toBe("normal");
    expect(w.get(".provider-quota-time").element.closest(".provider-quota-empty")).not.toBeNull();
  });

  it("merges the two middle cells when an AMD cap is unknown", () => {
    const w = summary([
      win({ id: "daily", unit: "pts", used: 0.5, limit: null, remaining: null, used_percent: null, limited: null, resets_at: iso(2026, 12, 3, 0, 0) }),
    ], "amd-radeon-cloud");
    const row = w.get(".provider-quota-bar");
    expect(row.find("meter").exists()).toBe(false);
    const value = row.get(".provider-quota-left");
    expect(value.text()).toBe("已用 0.5 pts");
    expect(value.attributes("data-merged")).toBeDefined();
    expect(timeTexts(w)).toEqual(["明天 00:00 · 10小时10分"]);
  });

  it("keeps Mistral's paid-usage row as merged text instead of a meter", () => {
    const w = summary([
      win({ id: "monthly-vibe", unit: "currency", used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, resets_at: iso(2026, 12, 16, 10, 52), currency: "EUR", payg_enabled: true }),
    ], "mistral");
    const row = w.get(".provider-quota-bar");
    expect(row.find("meter").exists()).toBe(false);
    expect(row.get(".provider-quota-left").text()).toBe("按量付费中");
    expect(row.get(".provider-quota-left").attributes("data-merged")).toBeDefined();
    expect(timeTexts(w)).toEqual(["12/16 重置 · 13 天"]);
  });

  it("switches to the passed-reset wording when the injected clock crosses the reset", async () => {
    const reset = iso(2026, 12, 2, 14, 49);
    const w = summary([win({ id: "monthly", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: reset })], "clinepass");
    expect(w.get(".provider-quota-left").text()).toBe("0%");
    expect(w.get(".provider-quota-time").text()).toBe("14:49 恢复 · 59分钟");
    expect(w.get(".provider-quota-bar").classes()).toContain("provider-quota-empty");
    await w.setProps({ now: at(2026, 12, 2, 14, 50) });
    expect(w.get(".provider-quota-left").text()).toBe("—");
    expect(w.get(".provider-quota-time").text()).toBe("已重置 · 等待刷新");
    expect(w.get(".provider-quota-bar").classes()).not.toContain("provider-quota-empty");
    expect(w.find("meter").exists()).toBe(false);
    expect(w.find(".provider-quota-unknown").exists()).toBe(true);
  });

  it("drops the stale AMD spend and tooltip once the reset passed", () => {
    const w = summary([
      win({ id: "daily", unit: "pts", used: 0.5, limit: null, remaining: null, used_percent: null, limited: null, resets_at: iso(2026, 12, 1, 9, 0) }),
    ], "amd-radeon-cloud");
    const row = w.get(".provider-quota-bar");
    expect(row.find("meter").exists()).toBe(false);
    const value = row.get(".provider-quota-left");
    expect(value.text()).toBe("—");
    expect(value.attributes("data-merged")).toBeDefined();
    expect(row.text()).not.toContain("已用 0.5 pts");
    expect(row.attributes("title")).toContain("重置");
    expect(row.attributes("title")).not.toContain("0.5");
    expect(row.get(".service-sr").text()).toContain("重置");
    expect(row.get(".service-sr").text()).not.toContain("0.5");
    expect(row.get(".provider-quota-time").text()).toBe("已重置 · 等待刷新");
  });

  it("drops a stale Mistral PAYG row without adding a meter", () => {
    const w = summary([
      win({ id: "monthly-vibe", unit: "currency", used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, currency: "EUR", payg_enabled: true, resets_at: iso(2026, 12, 1, 9, 0) }),
    ], "mistral");
    const row = w.get(".provider-quota-bar");
    expect(row.find("meter").exists()).toBe(false);
    expect(row.find(".provider-quota-unknown").exists()).toBe(false);
    const value = row.get(".provider-quota-left");
    expect(value.text()).toBe("—");
    expect(value.attributes("data-merged")).toBeDefined();
    expect(row.text()).not.toContain("按量付费中");
    expect(row.attributes("title")).toContain("重置");
    expect(row.attributes("title")).not.toContain("EUR");
    expect(row.get(".service-sr").text()).not.toContain("EUR");
  });

  it("clears a metered budget and its amount tooltip after the reset", () => {
    const w = summary([
      win({ id: "monthly-vibe", unit: "currency", used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, currency: "EUR", payg_enabled: false, resets_at: iso(2026, 12, 1, 9, 0) }),
    ], "mistral");
    const row = w.get(".provider-quota-bar");
    expect(row.find("meter").exists()).toBe(false);
    expect(row.find(".provider-quota-unknown").exists()).toBe(true);
    expect(row.get(".provider-quota-left").text()).toBe("—");
    expect(row.attributes("title")).toContain("重置");
    expect(row.attributes("title")).not.toContain("EUR");
    expect(row.get(".service-sr").text()).not.toContain("EUR");
  });

  it("drops an uncomputable monthly estimate once its reset passed", () => {
    const w = summary([win()], "commandcode", {
      plan: plan(iso(2026, 12, 1, 9, 0), false),
      balances: [{ id: "monthly", unit: "credits", remaining: 100 }],
    });
    const estimate = w.get(".provider-quota-estimate");
    const value = estimate.get(".provider-quota-left");
    expect(value.text()).toBe("—");
    expect(value.attributes("data-merged")).toBeDefined();
    expect(estimate.text()).not.toContain("剩余未估算");
    expect(estimate.get(".provider-quota-time").text()).toBe("已重置 · 等待刷新");
  });

  it("keeps the muted unknown-time tone on an exhausted window", () => {
    const w = summary([win({ id: "weekly", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: null })]);
    expect(w.get(".provider-quota-bar").classes()).toContain("provider-quota-empty");
    expect(w.get(".provider-quota-time").text()).toBe("重置时间未知");
    expect(w.get(".provider-quota-time").attributes("data-tone")).toBe("muted");
  });

  it("keeps the warning tone for a cancelled monthly renewal at zero", () => {
    const w = summary([
      win({ id: "rolling", unit: "credits", used: 0, used_percent: 0, remaining: 100, resets_at: null }),
    ], "commandcode", { plan: plan(iso(2026, 12, 19, 10, 58), false), balances: [{ id: "monthly", unit: "credits", remaining: 0 }] });
    const estimate = w.get(".provider-quota-estimate");
    expect(estimate.classes()).toContain("provider-quota-empty");
    expect(estimate.get(".provider-quota-left").text()).toBe("0%");
    expect(estimate.get(".provider-quota-time").text()).toBe("随订阅到期");
    expect(estimate.get(".provider-quota-time").attributes("data-tone")).toBe("warning");
  });

  it("keeps a long subscription time in one cell without dropping text", () => {
    const w = summary([win()], "opendesign", { plan: plan(iso(2026, 12, 3, 11, 0)) }, at(2026, 12, 2, 13, 1));
    expect(w.get(".provider-quota-subscription .provider-quota-time").text()).toBe("明天 11:00 本期结束 · 21小时59分");
  });

  it("always shows the free label so a single free window keeps the four cells aligned", () => {
    const w = summary([win({ id: "free", used: 40, used_percent: 40, remaining: 60, resets_at: iso(2026, 12, 3, 0, 0) })], "zro");
    expect(w.findAll(".provider-quota-label").map(label => label.text())).toEqual(["免费"]);
    expect(leftTexts(w)).toEqual(["60%"]);
  });

  it("shows the full timestamp on the time cell while the row keeps its amount title", () => {
    const w = summary([
      win({ id: "monthly-vibe", unit: "currency", used: 127.5, limit: 300, remaining: 172.5, used_percent: 42.5, resets_at: iso(2026, 12, 2, 14, 49), currency: "EUR", payg_enabled: false }),
    ], "mistral");
    const row = w.get(".provider-quota-bar");
    expect(row.attributes("title")).toContain("172.5 EUR");
    expect(row.get(".provider-quota-time").attributes("title")).toContain("2026");
    expect(row.get(".provider-quota-time").attributes("title")).toContain(":49:00");
    expect(row.get(".provider-quota-time").text()).toBe("14:49 · 59分钟");
  });

  it("marks a zero remainder with the danger treatment", () => {
    const w = summary([win({ id: "weekly", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: null })]);
    expect(w.get(".provider-quota-bar").classes()).toContain("provider-quota-empty");
    expect(w.get(".provider-quota-left").text()).toBe("0%");
    expect(w.get(".provider-quota-time").text()).toBe("重置时间未知");
  });

  it("keeps the label on one line and gives the percentage and time their own columns", () => {
    const css = readFileSync("src/services.css", "utf8");
    expect(css).toMatch(/\.provider-quota-label \{[^}]*white-space: nowrap;[^}]*overflow: hidden;[^}]*text-overflow: ellipsis;/);
    expect(css).toMatch(/\.provider-quota-bar \{[^}]*grid-template-columns: 40px minmax\(24px, 1fr\) 36px 140px;/);
    expect(css).toMatch(/\.provider-quota-left\[data-merged\] \{[^}]*grid-column: 2 \/ 4;/);
    // The time cell wraps inside its own column instead of clipping a long
    // subscription phrase, while the four-column row grid stays intact.
    const timeRule = css.match(/\.provider-quota-time \{[^}]*\}/)?.[0] ?? "";
    expect(timeRule).toContain("white-space: normal");
    expect(timeRule).toContain("overflow-wrap: anywhere");
    expect(timeRule).not.toContain("white-space: nowrap");
    expect(timeRule).not.toContain("text-overflow: ellipsis");
    // Only the normal recovery time turns red on an exhausted row; the warning
    // and muted tones keep their own colors.
    const emptyTimeRule = css.match(/\.provider-quota-bar\.provider-quota-empty \.provider-quota-time[^{]*\{[^}]*\}/)?.[0] ?? "";
    expect(emptyTimeRule).toContain("[data-tone=normal]");
    expect(emptyTimeRule).not.toContain("[data-tone=warning]");
    expect(emptyTimeRule).not.toContain("[data-tone=muted]");
  });
});

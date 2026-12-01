// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { computed, ref } from "vue";
import { mount } from "@vue/test-utils";
import ProviderQuotaSummary from "../src/components/ProviderQuotaSummary.vue";
import type { ProviderQuotaModel } from "../src/composables/useProviderQuota";
import type { QuotaReport, QuotaVendor, QuotaWindow } from "../src/control/quota-client";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  vi.useRealTimers();
});

const report = (windows: QuotaWindow[], vendor: QuotaVendor = "amd-radeon-cloud"): QuotaReport => ({
  provider: "a", vendor, config_revision: "a".repeat(64), status: "ready",
  checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z", plan: null, windows, balances: [], exhaustion: null,
});

function summary(windows: QuotaWindow[], vendor: QuotaVendor = "amd-radeon-cloud"): ReturnType<typeof mount> {
  const visible = ref<QuotaReport | null>(report(windows, vendor));
  const model = {
    visible, loading: ref(false), status: computed(() => "额度已更新"), warning: computed(() => ""), queued: ref(false),
  } as unknown as ProviderQuotaModel;
  const wrapper = mount(ProviderQuotaSummary, { props: { model } });
  mounted.push(wrapper);
  return wrapper;
}

const mistralWindow = (over: Partial<QuotaWindow> = {}): QuotaWindow => ({
  id: "monthly-vibe", unit: "currency", used: 127.5, limit: 300, remaining: 172.5, used_percent: 42.5,
  limited: null, resets_at: "2026-12-01T00:00:00Z", currency: "EUR", payg_enabled: false, ...over,
});

describe("provider quota summary", () => {
  it("moves a points reset into the row title while keeping it in the screen-reader copy", () => {
    const w = summary([{ id: "daily", unit: "pts", used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: "2026-11-21T00:00:00Z" }]);
    const row = w.get(".provider-quota-bar"), left = row.get(".provider-quota-left");
    expect(left.text()).toBe("剩余 3.75 pts");
    expect(left.text()).not.toContain("重置");
    expect(row.attributes("title")).toContain("重置");
    expect(row.get(".service-sr").text()).toContain("重置");
    expect(row.text()).toContain("重置");
  });

  it("marks a window with no remaining allowance for the danger treatment", () => {
    const w = summary([{ id: "weekly", unit: "percent", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: null }]);
    expect(w.get(".provider-quota-bar").classes()).toContain("provider-quota-empty");
    expect(w.get(".provider-quota-left").text()).toBe("剩余 0%");
  });

  it("keeps both Mistral budgets to a percentage and puts the amounts in the title", () => {
    const w = summary([
      mistralWindow(),
      mistralWindow({ id: "monthly-studio", used: 50, limit: 50, remaining: 0, used_percent: 100, limited: true, informational: true, payg_enabled: false }),
    ], "mistral");
    expect(w.findAll(".provider-quota-label").map(label => label.text())).toEqual(["Vibe 月", "API 月"]);
    expect(w.findAll(".provider-quota-left").map(left => left.text())).toEqual(["剩余 57.5%", "剩余 0%"]);
    const [vibe, api] = w.findAll(".provider-quota-bar");
    expect(vibe!.attributes("title")).toContain("172.5 EUR");
    expect(vibe!.attributes("title")).toContain("重置");
    expect(api!.attributes("title")).toContain("0 EUR");
    for (const left of w.findAll(".provider-quota-left")) {
      expect(left.text()).not.toContain("EUR");
      expect(left.text()).not.toContain("重置");
    }
  });

  it("uses the paid-usage label instead of a percentage once a PAYG budget is exhausted", () => {
    // The reset must still be ahead of the clock: once it passes, the report
    // reads as refilled and the row shows its 0% remainder instead of PAYG.
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-11-20T12:00:00Z"));
    const w = summary([mistralWindow({ used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, payg_enabled: true })], "mistral");
    expect(w.get(".provider-quota-left").text()).toBe("按量付费中");
    expect(w.get("meter").attributes("aria-valuetext")).toBe("0%（按量付费继续）");
  });

  it("never repeats a reset in the visible value for any supported vendor fixture", () => {
    const fixtures: [QuotaVendor, QuotaWindow[]][] = [
      ["opencode-go", [{ id: "rolling", unit: "percent", used: 25, limit: 100, remaining: 75, used_percent: 25, limited: false, resets_at: "2026-11-21T00:00:00Z" }]],
      ["commandcode", [{ id: "weekly", unit: "credits", used: 20, limit: 100, remaining: 80, used_percent: 20, limited: false, resets_at: "2026-11-22T00:00:00Z" }]],
      ["zro", [{ id: "plan", unit: "units", used: 7.5, limit: 10, remaining: 2.5, used_percent: null, limited: false, resets_at: "2026-11-23T00:00:00Z" }]],
      ["amd-radeon-cloud", [{ id: "daily", unit: "pts", used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: "2026-11-24T00:00:00Z" }]],
      ["mistral", [mistralWindow()]],
    ];
    for (const [vendor, windows] of fixtures) {
      const w = summary(windows, vendor);
      for (const left of w.findAll(".provider-quota-left")) expect(left.text()).not.toContain("重置");
      w.unmount();
      mounted.splice(mounted.indexOf(w), 1);
    }
  });

  it("keeps the label on one line so a narrow row cannot stack its characters", () => {
    const css = readFileSync("src/services.css", "utf8");
    expect(css).toMatch(/\.provider-quota-label \{[^}]*white-space: nowrap;[^}]*overflow: hidden;[^}]*text-overflow: ellipsis;/);
    expect(css).toMatch(/\.provider-quota-left \{[^}]*white-space: nowrap;/);
  });
});

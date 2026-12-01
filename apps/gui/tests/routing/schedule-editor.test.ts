// @vitest-environment jsdom
// Condition and timezone editing moved from the target-group editor to the
// schedule editor (spec §8.6); these cases carry over unchanged.
import { afterEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import RuleConditionEditor from "../../src/components/targetgroups/RuleConditionEditor.vue";
import ScheduleEditor from "../../src/components/routing/ScheduleEditor.vue";
import type { Schedule } from "../../src/control/config-client";
import { scheduleIssues } from "../../src/composables/usePolicyDraft";
import { TIMEZONE_RECENT_KEY, usableZone } from "../../src/targetgroups/timezones";
import { peak } from "./policy-harness";

const flow = { preview: () => new Promise<never>(() => {}) };
function editor(timezone = "Asia/Shanghai") { return mount(ScheduleEditor, { props: { schedule: { ...structuredClone(peak), timezone } as Schedule, disabled: false, flow, debounce: 0 } }); }
const wrappers: ReturnType<typeof mount>[] = [];
function track<T extends ReturnType<typeof mount>>(w: T): T { wrappers.push(w); return w; }
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); localStorage.clear(); vi.restoreAllMocks(); vi.useRealTimers(); });

describe("recursive condition editor", () => {
  it("supports all five node kinds and keeps empty combinations visibly invalid", async () => {
    let condition: any = { all: [] };
    const w = track(mount(RuleConditionEditor, { props: { condition, depth: 1 } }));
    expect(w.get('[data-condition-kind="all"]').text()).toContain("全部满足");
    expect(w.text()).toContain("至少添加一个条件");
    await w.setProps({ condition: { any: [{ weekday: [1, 2] }, { time: { start: "09:00", end: "24:00" } }, { date: { op: "not_in", values: [] } }] } });
    expect(w.get('[data-condition-kind="any"]').text()).toContain("任意满足");
    expect(w.text()).toContain("周一至周二");
    expect(w.text()).toContain("09:00–24:00");
    expect(w.text()).toContain("尚未填写");
  });
});

describe("cross-midnight explanation", () => {
  it("shows same-day intervals and the current-local-weekday rule in the editor and summary", () => {
    const condition: any = { all: [
      { weekday: [1] },
      { time: { start: "23:00", end: "02:00" } },
    ] };
    const w = track(mount(RuleConditionEditor, { props: { condition, depth: 1 } }));
    expect(w.get(".tg-summary").text()).toBe("周一 且（23:00–24:00 或 00:00–02:00，均为当前本地日期）");
    expect(w.get(".tg-summary").text()).not.toContain("次日");
    const note = w.get("[data-cross-midnight-note]").text();
    expect(note).toContain("00:00–02:00");
    expect(note).toContain("23:00–24:00");
    expect(note).toContain("同一天");
    expect(note).toContain("周一凌晨");
    expect(note).toContain("不包含周二凌晨");
  });
});

describe("date input limits", () => {
  function dates(start: string, count: number): string[] {
    return Array.from({ length: count }, (_, index) => {
      const value = new Date(`${start}T00:00:00Z`);
      value.setUTCDate(value.getUTCDate() + index);
      return value.toISOString().slice(0, 10);
    });
  }

  it("retains all 513 pasted dates instead of silently truncating the authored exception", async () => {
    const w = track(mount(RuleConditionEditor, { props: { condition: { date: { op: "not_in", values: [] } }, depth: 1 } }));
    const values = dates("2026-01-01", 513);
    await w.get("[data-date-values]").setValue(values.join("\n"));
    const emitted = w.emitted("update:condition")!.at(-1)![0] as any;
    expect(emitted.date.values).toHaveLength(513);
    expect(emitted.date.values[0]).toBe(values[0]);
    expect(emitted.date.values[512]).toBe(values[512]);
  });
});

describe("searchable timezone picker", () => {
  it("shows the IANA name and current offset, searches numeric offsets and saves only the chosen IANA name", async () => {
    const w = track(editor());
    const input = w.get("[data-group-timezone]");
    expect((input.element as HTMLInputElement).value).toBe("Asia/Shanghai");
    expect(w.get("[data-zone-offset-note]").text()).toContain("UTC+08:00");
    expect(w.get("[data-zone-offset-note]").text()).toContain("可能随夏令时变化");
    expect(input.attributes("role")).toBe("combobox");
    await input.trigger("focus");
    expect(input.attributes("aria-expanded")).toBe("true");
    expect(w.get('[role="listbox"]').attributes("role")).toBe("listbox");
    expect(w.get('[data-zone-option="Asia/Shanghai"]').attributes("role")).toBe("option");
    await input.setValue("+05:45");
    const kathmandu = w.findAll("[data-zone-option]");
    expect(kathmandu.length).toBeGreaterThan(0);
    expect(kathmandu.every(option => option.text().includes("UTC+05:45"))).toBe(true);
    expect(w.find('[data-zone-option="Asia/Shanghai"]').exists()).toBe(false);
    await input.setValue("zzzz");
    expect(w.text()).toContain("没有匹配的时区");
    await input.trigger("keydown", { key: "Escape" });
    expect(input.attributes("aria-expanded")).toBe("false");
    expect(w.emitted("update:schedule")).toBeUndefined();

    await input.trigger("focus");
    await input.setValue("+08:00");
    await input.trigger("blur");
    expect(w.emitted("update:schedule")).toBeUndefined();
    expect((input.element as HTMLInputElement).value).toBe("Asia/Shanghai");
    await input.trigger("focus");
    await input.setValue("UTC");
    await input.trigger("keydown", { key: "ArrowDown" });
    expect(input.attributes("aria-activedescendant")).toContain("option");
    await input.trigger("keydown", { key: "Enter" });
    const emitted = w.emitted("update:schedule")!.at(-1)![0] as Schedule;
    expect(emitted.timezone).toBe("UTC");
    expect(emitted.timezone).not.toContain("+");
  });

  it("never offers or emits a bare offset for numeric queries", async () => {
    vi.spyOn(Intl, "supportedValuesOf").mockReturnValue(["UTC", "Asia/Shanghai", "Asia/Kolkata", "Asia/Katmandu", "America/Bogota"]);
    const offset = /^[+-]\d{2}(?::?\d{2})?$/;
    const variants = ["+08", "+08:00", "+05:30", "+05:45", "+0530", "-05:00", "+8", "-5"];
    for (const query of variants) {
      for (const keys of [["Enter"], ["ArrowDown", "Enter"]] as const) {
        const w = track(editor("UTC"));
        try {
          const input = w.get("[data-group-timezone]");
          await input.trigger("focus");
          await input.setValue(query);
          const options = w.findAll("[data-zone-option]").map(option => option.attributes("data-zone-option") ?? "");
          expect(options.length, query).toBeGreaterThan(0);
          expect(options.filter(zone => offset.test(zone)), query).toEqual([]);
          for (const key of keys) await input.trigger("keydown", { key });
          const emitted = w.emitted("update:schedule")?.at(-1)?.[0] as Schedule | undefined;
          expect(emitted, `${query} ${keys.join("+")}`).toBeTruthy();
          expect(emitted!.timezone, `${query} ${keys.join("+")}`).toMatch(/^[A-Za-z]/);
          expect(usableZone(emitted!.timezone), emitted!.timezone).toBe(true);
        } finally {
          w.unmount();
          wrappers.splice(wrappers.indexOf(w), 1);
        }
      }
    }
  });

  it("does not present a stored bare offset as a selectable or current IANA choice", async () => {
    const w = track(editor("+05:45"));
    const input = w.get("[data-group-timezone]");
    expect((input.element as HTMLInputElement).value).toBe("+05:45");
    expect(w.get("[data-zone-offset-note]").text()).toContain("偏移未知");
    await input.trigger("focus");
    expect(w.find('[data-zone-option="+05:45"]').exists()).toBe(false);
    expect(w.findAll("[data-zone-option]").some(option => /^[+-]/.test(option.attributes("data-zone-option") ?? ""))).toBe(false);
    expect(w.emitted("update:schedule")).toBeUndefined();
  });

  it("allows an exact valid IANA name when the platform directory is unavailable", async () => {
    vi.spyOn(Intl, "supportedValuesOf").mockImplementation(() => { throw new Error("unsupported"); });
    const w = track(editor());
    const input = w.get("[data-group-timezone]");
    await input.trigger("focus");
    await input.setValue("Europe/Paris");
    expect(w.find('[data-zone-option="Europe/Paris"]').exists()).toBe(true);
    await input.trigger("keydown", { key: "ArrowDown" });
    await input.trigger("keydown", { key: "Enter" });
    const emitted = w.emitted("update:schedule")!.at(-1)![0] as Schedule;
    expect(emitted.timezone).toBe("Europe/Paris");
  });

  it("orders de-duplicated recent zones first and keeps a legacy valid value visible without replacing it", async () => {
    localStorage.setItem(TIMEZONE_RECENT_KEY, JSON.stringify({ version: 1, recent: ["America/New_York", "UTC", "America/New_York"] }));
    const recent = track(editor());
    await recent.get("[data-group-timezone]").trigger("focus");
    const options = recent.findAll("[data-zone-option]");
    expect(options.slice(0, 2).map(option => option.attributes("data-zone-option"))).toEqual(["America/New_York", "UTC"]);
    expect(options.filter(option => option.attributes("data-zone-option") === "UTC")).toHaveLength(1);

    vi.spyOn(Intl, "supportedValuesOf").mockImplementation(() => { throw new Error("unsupported"); });
    const legacy = track(editor("Asia/Calcutta"));
    const input = legacy.get("[data-group-timezone]");
    expect((input.element as HTMLInputElement).value).toBe("Asia/Calcutta");
    expect(legacy.get("[data-zone-offset-note]").text()).toContain("UTC+05:30");
    await input.trigger("focus");
    expect(legacy.get('[data-zone-option="Asia/Calcutta"]').attributes("aria-selected")).toBe("true");
    expect(legacy.find("[data-zone-limited]").exists()).toBe(true);
    expect(legacy.emitted("update:schedule")).toBeUndefined();
  });
});

describe("schedule condition limits", () => {
  it("blocks more than 512 date values in one schedule, counted across leaves", () => {
    const dates = (start: string, count: number) => Array.from({ length: count }, (_, i) => { const d = new Date(`${start}T00:00:00Z`); d.setUTCDate(d.getUTCDate() + i); return d.toISOString().slice(0, 10); });
    const s = (when: any): Schedule => ({ ...structuredClone(peak), when });
    expect(scheduleIssues(s({ all: [{ date: { op: "not_in", values: dates("2026-01-01", 300) } }, { date: { op: "not_in", values: dates("2027-01-01", 213) } }] }))).toEqual(["时段 高峰 的日期值合计最多 512 个（当前 513 个）"]);
    expect(scheduleIssues(s({ date: { op: "not_in", values: dates("2026-01-01", 512) } }))).toEqual([]);
    expect(scheduleIssues(s({ all: [] }))).toEqual(["时段 高峰 的条件不完整或超出上限（最多 128 个节点、8 层）"]);
  });
});

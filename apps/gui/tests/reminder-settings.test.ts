// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import NotificationSettings from "../src/components/NotificationSettings.vue";
import Settings from "../src/pages/Settings.vue";
import { NO_ROUTING_EXTENSIONS, setRoutingExtensions } from "../src/control/routing-extensions";
import { decodeReminderSettings, type ReminderSettingsView } from "../src/transport/reminders";

vi.mock("@tauri-apps/api/event", () => ({
  listen: async (event: string, listener: (event: { payload: unknown }) => void) => {
    listeners.set(event, listener);
    return () => listeners.delete(event);
  },
}));

const listeners = new Map<string, (event: { payload: unknown }) => void>();
const wrappers: { unmount(): void }[] = [];
afterEach(() => {
  for (const wrapper of wrappers.splice(0)) wrapper.unmount();
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
});

function view(overrides: Partial<ReminderSettingsView> = {}): ReminderSettingsView {
  return { enabled: true, hours_before: 12, min_remaining_percent: 30, periods: ["week", "month"], permission: "granted", ...overrides };
}

function harness(initial = view()) {
  let current = initial;
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  const invoke = vi.fn(async (command: string, args?: Record<string, unknown>) => {
    calls.push({ command, args });
    if (command === "reminders_get") return { ...current };
    if (command === "reminders_set") {
      const next = args!.settings as ReminderSettingsView;
      if (next.hours_before < 1 || next.hours_before > 72 || next.min_remaining_percent < 5 || next.min_remaining_percent > 95) throw new Error("private settings_invalid");
      current = { ...next, permission: current.permission };
      return { ...current };
    }
    throw new Error("unexpected command");
  });
  const wrapper = mount(NotificationSettings, { props: { invoke } });
  wrappers.push(wrapper);
  return { wrapper, calls, setCurrent(value: ReminderSettingsView) { current = value; } };
}

describe("reminder settings decoding", () => {
  it("accepts the exact native view and rejects unknown keys, ranges and permissions", () => {
    expect(decodeReminderSettings(view())).toEqual(view());
    expect(() => decodeReminderSettings({ ...view(), extra: true })).toThrow();
    expect(() => decodeReminderSettings(view({ hours_before: 0 }))).toThrow();
    expect(() => decodeReminderSettings(view({ min_remaining_percent: 96 }))).toThrow();
    expect(() => decodeReminderSettings(view({ periods: ["year" as never] }))).toThrow();
    expect(() => decodeReminderSettings(view({ periods: ["week", "week"] }))).toThrow();
    expect(decodeReminderSettings(view({ permission: "unknown" })).permission).toBe("unknown");
    expect(() => decodeReminderSettings(view({ permission: "other" as never }))).toThrow();
  });
});

describe("notification settings", () => {
  it("loads and writes only through the two reminder commands", async () => {
    const x = harness();
    await flushPromises();
    expect(x.calls).toEqual([{ command: "reminders_get", args: undefined }]);
    expect(x.wrapper.get<HTMLInputElement>("[data-reminder-enabled]").element.checked).toBe(true);
    expect(x.wrapper.get<HTMLInputElement>("[data-reminder-hours]").element.value).toBe("12");
    expect(x.wrapper.get<HTMLInputElement>("[data-reminder-min]").element.value).toBe("30");

    const day = x.wrapper.get<HTMLInputElement>('[data-reminder-period="day"]');
    await day.setValue(true);
    await flushPromises();
    expect((x.calls.at(-1)!.args!.settings as { periods: string[] }).periods).toEqual(["week", "month", "day"]);

    const hours = x.wrapper.get<HTMLInputElement>("[data-reminder-hours]");
    await hours.setValue("24");
    await flushPromises();
    expect((x.calls.at(-1)!.args!.settings as { hours_before: number }).hours_before).toBe(24);

    await x.wrapper.get<HTMLInputElement>("[data-reminder-enabled]").setValue(false);
    await flushPromises();
    expect(x.calls.at(-1)).toEqual({
      command: "reminders_set",
      args: { settings: { enabled: false, hours_before: 24, min_remaining_percent: 30, periods: ["week", "month", "day"] } },
    });
    expect(x.wrapper.get<HTMLInputElement>("[data-reminder-enabled]").element.checked).toBe(false);
  });

  it("refuses invalid ranges without writing and shows a sanitized message", async () => {
    const x = harness();
    await flushPromises();
    const before = x.calls.length;
    const hours = x.wrapper.get<HTMLInputElement>("[data-reminder-hours]");
    await hours.setValue("0");
    await flushPromises();
    expect(x.calls).toHaveLength(before);
    expect(x.wrapper.get("[data-reminder-error]").text()).toContain("1–72");
    expect(x.wrapper.text()).not.toContain("private");

    const minimum = x.wrapper.get<HTMLInputElement>("[data-reminder-min]");
    await minimum.setValue("96");
    await flushPromises();
    expect(x.calls).toHaveLength(before);
    expect(x.wrapper.get("[data-reminder-error]").text()).toContain("5–95");
  });

  it("shows the denied system permission without re-requesting", async () => {
    const x = harness(view({ permission: "denied" }));
    await flushPromises();
    expect(x.wrapper.get("[data-reminder-permission]").text()).toBe("系统通知权限未开");
    expect(x.calls.filter(call => call.command === "reminders_get")).toHaveLength(1);
  });

  it("does not claim an undetermined permission was denied", async () => {
    const x = harness(view({ permission: "unknown" }));
    await flushPromises();
    expect(x.wrapper.find("[data-reminder-permission]").exists()).toBe(false);
  });

  it("updates the mounted warning as the OS permission changes without resetting a draft", async () => {
    const x = harness(view({ permission: "unknown" }));
    await flushPromises();
    const hours = x.wrapper.get<HTMLInputElement>("[data-reminder-hours]");
    hours.element.value = "27";
    await hours.trigger("input");
    listeners.get("quota-reminder-permission")?.({ payload: "denied" });
    await flushPromises();
    expect(x.wrapper.get("[data-reminder-permission]").text()).toBe("系统通知权限未开");
    expect(hours.element.value).toBe("27");
    listeners.get("quota-reminder-permission")?.({ payload: "granted" });
    await flushPromises();
    expect(x.wrapper.find("[data-reminder-permission]").exists()).toBe(false);
  });
});

describe("notification settings wiring on the settings page", () => {
  function settingsHarness() {
    const calls: { command: string; args?: Record<string, unknown> }[] = [];
    const invoke = async (command: string, args?: Record<string, unknown>) => {
      calls.push({ command, args });
      if (command === "settings_get") return { settings: { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: false }, authority_revision: "1" };
      if (command === "settings_inspect") return { router_source: "bundled", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
      if (command === "autostart_status") return false;
      if (command === "settings_get_lightweight_mode") return false;
      if (command === "reminders_get") return view();
      throw new Error(`unexpected command ${command}`);
    };
    setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
    const wrapper = mount(Settings, { props: { settingsInvoke: invoke } });
    wrappers.push(wrapper);
    return { wrapper, calls };
  }

  it("reads the shared quota_expiring gate without a duplicate capability read", async () => {
    const x = settingsHarness();
    await flushPromises();
    expect(x.wrapper.find("[data-reminder-settings]").exists()).toBe(false);
    expect(x.calls.some(call => call.command.startsWith("reminders_"))).toBe(false);

    // App owns the one capability read; a live declaration update must reveal
    // the settings without remounting Settings or issuing another fetch.
    setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [], quota_expiring: true });
    await flushPromises();
    expect(x.wrapper.find("[data-reminder-settings]").exists()).toBe(true);
    expect(x.calls.filter(call => call.command === "reminders_get")).toHaveLength(1);
    expect(x.calls.filter(call => call.command === "settings_get")).toHaveLength(1);
  });
});

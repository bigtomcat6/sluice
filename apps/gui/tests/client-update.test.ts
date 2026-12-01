// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, nextTick, ref } from "vue";
import App from "../src/App.vue";
import Settings from "../src/pages/Settings.vue";
import { fakeControl } from "./fake-control";
import { fakeCore } from "./fake-core";
import {
  CLIENT_UPDATE_POLL_MS,
  CLIENT_UPDATE_STARTUP_POLLS,
  clientUpdateCoreStates,
  clientUpdateStates,
  decodeClientUpdate,
  useClientUpdate,
} from "../src/composables/useClientUpdate";

const wrappers: { unmount(): void }[] = [];
afterEach(() => {
  for (const wrapper of wrappers.splice(0)) wrapper.unmount();
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

type Reply = unknown | (() => unknown | Promise<unknown>);
type Command = "updater_status" | "updater_check" | "updater_authorize" | "updater_install";

function resolve(reply: Reply): unknown | Promise<unknown> {
  return typeof reply === "function" ? (reply as () => unknown | Promise<unknown>)() : reply;
}

function settingsHarness(options: { replies?: Partial<Record<Command, Reply>> } = {}) {
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  const invoke = async (command: string, args?: Record<string, unknown>) => {
    calls.push({ command, args });
    if (command === "settings_get") return { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: false };
    if (command === "settings_inspect") return { router_source: "bundled", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
    if (command === "autostart_status") return false;
    if (command === "settings_get_lightweight_mode") return false;
    if (command === "settings_set" || command === "settings_set_lightweight_mode") return null;
    if (command === "updater_status") return resolve(options.replies?.updater_status ?? { state: "current", version: "0.1.23" });
    if (command === "updater_check") return resolve(options.replies?.updater_check ?? { state: "current", version: "0.1.23" });
    if (command === "updater_authorize") return resolve(options.replies?.updater_authorize ?? { state: "authorization_required" });
    if (command === "updater_install") return resolve(options.replies?.updater_install ?? { state: "installing" });
    throw new Error(`unexpected command ${command}`);
  };
  return { calls, invoke };
}

function settingsPage(options: { disabled?: boolean; replies?: Partial<Record<Command, Reply>> } = {}) {
  const { calls, invoke } = settingsHarness(options);
  const w = mount(Settings, { attachTo: document.body, props: { disabled: options.disabled, settingsInvoke: invoke } });
  wrappers.push(w);
  return {
    w,
    calls,
    commands: () => calls.map(call => call.command),
    updaterCalls: () => calls.filter(call => call.command.startsWith("updater_")),
    button: () => w.get<HTMLButtonElement>("[data-settings-updates]"),
    click: async (selector: string) => { await w.get(selector).trigger("click"); await flushPromises(); },
    close: () => {
      const index = wrappers.indexOf(w);
      if (index >= 0) wrappers.splice(index, 1);
      w.unmount();
    },
  };
}

// Mirrors App's root ownership: one controller outlives the conditional
// Settings page, so remounting cannot reset an in-flight check or stale offer.
function settingsHost(options: { replies?: Partial<Record<Command, Reply>> } = {}) {
  const { calls, invoke } = settingsHarness(options);
  const open = ref(true);
  const Host = defineComponent({
    setup() {
      const clientUpdate = useClientUpdate(invoke);
      return () => open.value ? h(Settings, { settingsInvoke: invoke, clientUpdate }) : null;
    },
  });
  const w = mount(Host, { attachTo: document.body });
  wrappers.push(w);
  return {
    w,
    calls,
    updaterCalls: () => calls.filter(call => call.command.startsWith("updater_")),
    button: () => w.get<HTMLButtonElement>("[data-settings-updates]"),
    click: async (selector: string) => { await w.get(selector).trigger("click"); await flushPromises(); },
    showSettings: async (value: boolean) => { open.value = value; await nextTick(); await flushPromises(); },
  };
}

// The real App wiring, used to prove the controller it passes is the root one
// and not recreated with the Settings page.
function appPage(options: { replies?: Partial<Record<Command, Reply>> } = {}) {
  const { calls, invoke } = settingsHarness(options);
  const settingsInvoke = async (command: string, args?: Record<string, unknown>) => {
    try {
      return await invoke(command, args);
    } catch (error) {
      if (command.startsWith("updater_")) throw error;
      return null;
    }
  };
  const control = fakeControl();
  const w = mount(App, {
    attachTo: document.body,
    props: {
      transport: control.transport,
      settingsInvoke,
      coreIpc: fakeCore().ipc,
      trayIpc: { update: async () => {}, listen: async () => () => {} },
    },
  });
  wrappers.push(w);
  return {
    w,
    calls,
    updaterCalls: () => calls.filter(call => call.command.startsWith("updater_")),
    button: () => w.get<HTMLButtonElement>("[data-settings-updates]"),
    open: async (page: string) => { await w.get(`[data-page="${page}"]`).trigger("click"); await flushPromises(); },
    click: async (selector: string) => { await w.get(selector).trigger("click"); await flushPromises(); },
  };
}

// Raw fixture values stay untyped on purpose: each one must pass the decoder,
// not satisfy the renderer's post-decode type by construction.
const status = (value: unknown) => value;

describe("client update wire decoding", () => {
  it("accepts every agreed primitive state and core value", () => {
    for (const state of clientUpdateStates) expect(decodeClientUpdate({ state }).state).toBe(state);
    for (const core of clientUpdateCoreStates) expect(decodeClientUpdate({ state: "installing", core }).core).toBe(core);
    expect(decodeClientUpdate({ state: "available", version: "0.1.24", offer_id: "offer_2026.11.24-1", core: "waiting_idle" }))
      .toEqual({ state: "available", version: "0.1.24", offerId: "offer_2026.11.24-1", core: "waiting_idle" });
    expect(decodeClientUpdate({ state: "current", startup_pending: true }))
      .toEqual({ state: "current", startupPending: true });
    expect(decodeClientUpdate({ state: "current", startup_pending: false })).toEqual({ state: "current" });
  });

  it("rejects unknown fields, values, shapes, and unbounded strings", () => {
    const invalid: unknown[] = [
      null, undefined, [], "current", {}, { state: "up_to_date" }, { state: "current", extra: true },
      { state: 1 }, { state: "current", version: "" }, { state: "current", version: 1 },
      { state: "current", version: "a".repeat(65) }, { state: "current", version: "1.0\n2" },
      { state: "current", offer_id: "offer id" }, { state: "current", offer_id: "o".repeat(257) },
      { state: "current", core: "complete" }, { state: "current", core: null },
      { state: "current", startup_pending: "true" }, { state: "current", startup_pending: 1 },
      { state: "current", startup_pending: null },
    ];
    for (const value of invalid) expect(() => decodeClientUpdate(value)).toThrow();
  });
});

describe("About update path", () => {
  it("reads the current native status on mount, claims no check, and issues no mutation", async () => {
    const open = vi.spyOn(window, "open");
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: status({ state: "current", version: "0.1.23" }),
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.button().text()).toBe("更新 Sluice");
    expect(x.commands().filter(command => command.startsWith("updater_"))).toEqual(["updater_status"]);
    expect(x.w.text()).not.toContain("管理更新");
    expect(x.w.findAll("a")).toHaveLength(0);
    expect(x.w.text()).not.toContain("Finder");
    expect(x.w.text()).not.toContain("DMG");
    expect(open).not.toHaveBeenCalled();
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-status]").text()).toBe("已是最新版本 0.1.23。");
    expect(x.updaterCalls().filter(call => call.command === "updater_authorize" || call.command === "updater_install")).toHaveLength(0);
    await x.click("[data-settings-services]");
    expect(x.w.emitted("services")).toHaveLength(1);
  });

  it("reads native status on reopening without checking, authorizing, or installing", async () => {
    const first = settingsPage({ replies: {
      updater_status: status({ state: "restart_pending", version: "0.1.24" }),
    } });
    await flushPromises();
    expect(first.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
    expect(first.button().element.disabled).toBe(true);
    expect(first.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    first.close();

    const second = settingsPage({ replies: {
      updater_status: status({ state: "activated", version: "0.1.24", core: "updated" }),
    } });
    await flushPromises();
    expect(second.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(second.w.get("[data-client-update-core]").text()).toBe("内置 Core：已更新。");
    expect(second.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    expect(second.w.text()).not.toContain("完成");
    second.close();

    const third = settingsPage({ replies: {
      updater_status: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
    } });
    await flushPromises();
    expect(third.w.get("[data-client-update-status]").text()).toBe("可更新到 0.1.24。");
    expect(third.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    await third.click("[data-settings-updates]");
    expect(third.w.get("[data-client-update-confirm]").text()).toContain("0.1.24");
    expect(third.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    expect(third.commands()).not.toContain("updater_check");
    expect(third.commands()).not.toContain("updater_authorize");
    expect(third.commands()).not.toContain("updater_install");
  });

  it("does not claim the latest version from a versionless native current state", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current" }),
      updater_check: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.w.text()).not.toContain("已是最新版本");
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-confirm]").text()).toContain("0.1.24");
  });

  it("checks read-only, asks exactly once, and installs only after confirmation", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
      updater_install: status({ state: "installing", offer_id: "offer_24" }),
    } });
    await flushPromises();
    expect(x.w.text()).not.toContain("短暂中断");
    await x.click("[data-settings-updates]");
    expect(x.commands().filter(command => command === "updater_check")).toHaveLength(1);
    expect(x.commands()).not.toContain("updater_install");
    const dialog = x.w.get("[data-client-update-confirm]");
    expect(dialog.text()).toContain("0.1.24");
    // Switching is optional: only an eligible bundled Core is switched, and
    // the warning is stated once without promising every update switches it.
    expect(dialog.text()).toContain("如当前运行的是符合条件的 App 内置 Core");
    expect(dialog.text()).toContain("更新后会在空闲时切换");
    expect(dialog.text()).toContain("届时服务可能短暂中断");
    expect(dialog.text()).not.toContain("App 内置 Core 会在空闲时切换");
    expect(dialog.text().match(/短暂中断/g)).toHaveLength(1);
    expect(x.w.text().match(/短暂中断/g)).toHaveLength(1);
    expect(dialog.findAll("input")).toHaveLength(0);
    await x.click("[data-client-update-cancel]");
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(false);
    expect(x.commands()).not.toContain("updater_install");
    expect(x.w.get("[data-client-update-status]").text()).toBe("可更新到 0.1.24。");

    await x.click("[data-settings-updates]");
    expect(x.commands().filter(command => command === "updater_check")).toHaveLength(1);
    await x.click("[data-client-update-install]");
    expect(x.updaterCalls().filter(call => call.command === "updater_install")).toEqual([
      { command: "updater_install", args: { offerId: "offer_24" } },
    ]);
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(false);
    expect(x.w.get("[data-client-update-status]").text()).toBe("正在下载并安装更新…");
  });

  it("keeps an outstanding check across a Settings remount and never starts a second", async () => {
    let releaseCheck!: (value: unknown) => void;
    const checkPending = new Promise(resolve => { releaseCheck = resolve; });
    const x = settingsHost({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: () => checkPending,
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    expect(x.button().text()).toBe("正在检查…");
    expect(x.button().element.disabled).toBe(true);
    expect(x.updaterCalls().filter(call => call.command === "updater_check")).toHaveLength(1);

    await x.showSettings(false);
    expect(x.w.find("[data-settings-updates]").exists()).toBe(false);
    await x.showSettings(true);
    expect(x.button().text()).toBe("正在检查…");
    expect(x.button().element.disabled).toBe(true);
    // Remounting reuses the root controller and its mount read; it must not
    // issue a second status read or reset the outstanding action.
    expect(x.updaterCalls().filter(call => call.command === "updater_status")).toHaveLength(1);
    await x.click("[data-settings-updates]");
    expect(x.updaterCalls().filter(call => call.command === "updater_check")).toHaveLength(1);

    releaseCheck({ state: "current", version: "0.1.23" });
    await flushPromises();
    expect(x.button().element.disabled).toBe(false);
    expect(x.w.get("[data-client-update-status]").text()).toBe("已是最新版本 0.1.23。");

    await x.showSettings(false);
    await x.showSettings(true);
    expect(x.w.get("[data-client-update-status]").text()).toBe("已是最新版本 0.1.23。");
    expect(x.updaterCalls().filter(call => call.command === "updater_check")).toHaveLength(1);
  });

  it("keeps an outstanding check when the real App leaves and reopens Settings", async () => {
    let releaseCheck!: (value: unknown) => void;
    const checkPending = new Promise(resolve => { releaseCheck = resolve; });
    const x = appPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: () => checkPending,
    } });
    await flushPromises();
    await x.open("设置");
    // App's root controller already read the status once; opening the page
    // neither reads it again nor starts a check.
    expect(x.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    await x.click("[data-settings-updates]");
    expect(x.button().text()).toBe("正在检查…");
    await x.open("路由");
    expect(x.w.find("[data-settings-updates]").exists()).toBe(false);
    await x.open("设置");
    expect(x.button().text()).toBe("正在检查…");
    expect(x.button().element.disabled).toBe(true);
    expect(x.updaterCalls().filter(call => call.command === "updater_status")).toHaveLength(1);
    await x.click("[data-settings-updates]");
    expect(x.updaterCalls().filter(call => call.command === "updater_check")).toHaveLength(1);
    releaseCheck({ state: "current", version: "0.1.23" });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("已是最新版本 0.1.23。");
  });

  it("keeps read-only install polling while the Settings page is closed", async () => {
    vi.useFakeTimers();
    let releaseInstall!: (value: unknown) => void;
    const installPending = new Promise(resolve => { releaseInstall = resolve; });
    let statusReads = 0;
    const x = settingsHost({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1
          ? { state: "available", version: "0.1.24", offer_id: "offer_24" }
          : { state: "installing", version: "0.1.24", core: "waiting_idle" };
      },
      updater_install: () => installPending,
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    const installing = x.w.get("[data-client-update-install]").trigger("click");
    await flushPromises();
    await x.showSettings(false);
    const before = x.calls.length;
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    // With the page gone only the read-only status endpoint may be called.
    expect(x.calls.slice(before).map(call => call.command)).toEqual(["updater_status"]);
    await x.showSettings(true);
    expect(x.w.get("[data-client-update-status]").text()).toBe("正在下载并安装更新…");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");
    expect(x.updaterCalls().filter(call => call.command === "updater_install")).toHaveLength(1);
    releaseInstall({ state: "restart_pending", version: "0.1.24" });
    await installing;
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
  });

  it("keeps the update dialog usable across a Settings remount", async () => {
    const x = settingsHost({ replies: {
      updater_status: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
    } });
    await flushPromises();
    const button = x.button();
    button.element.focus();
    await x.click("[data-settings-updates]");
    expect(document.activeElement).toBe(x.w.get("[data-client-update-confirm]").element);
    await x.showSettings(false);
    await x.showSettings(true);
    expect(x.w.get("[data-client-update-confirm]").text()).toContain("0.1.24");
    expect(document.activeElement).toBe(x.w.get("[data-client-update-confirm]").element);
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    await flushPromises();
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(false);
    expect(document.activeElement).toBe(x.button().element);
    expect(x.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
  });

  it("keeps a rejected offer stale across a Settings remount instead of asking again", async () => {
    let statusReads = 0;
    const x = settingsHost({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1
          ? { state: "available", version: "0.1.24", offer_id: "offer_24" }
          : { state: "available", version: "0.1.25", offer_id: "offer_25" };
      },
      updater_install: () => { throw "PRIVATE install_failure"; },
      updater_check: status({ state: "available", version: "0.1.26", offer_id: "offer_26" }),
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-confirm]").text()).toContain("0.1.24");
    await x.click("[data-client-update-install]");
    expect(x.w.get("[data-client-update-error]").text()).toBe("更新没有开始或结果未确认，请重新检查。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("可更新到 0.1.25。");
    expect(x.w.text()).not.toContain("PRIVATE");

    await x.showSettings(false);
    await x.showSettings(true);
    // The rejected offer stays stale, so the next click performs one fresh
    // read-only check instead of presenting the same offer again.
    await x.click("[data-settings-updates]");
    expect(x.updaterCalls().filter(call => call.command === "updater_check")).toHaveLength(1);
    expect(x.w.get("[data-client-update-confirm]").text()).toContain("0.1.26");
  });

  it("does not claim the latest release when a rejected install recovers to native current", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
      updater_install: () => { throw "PRIVATE install_failure"; },
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    await x.click("[data-client-update-install]");
    expect(x.w.get("[data-client-update-error]").text()).toBe("更新没有开始或结果未确认，请重新检查。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.w.text()).not.toContain("已是最新版本");
    expect(x.w.text()).not.toContain("PRIVATE");
  });

  it("does not claim the latest release after a newer check fails", async () => {
    let checks = 0;
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: () => {
        checks++;
        if (checks === 1) return status({ state: "current", version: "0.1.23" });
        throw "PRIVATE check_failure";
      },
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-status]").text()).toBe("已是最新版本 0.1.23。");
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-error]").text()).toBe("检查更新失败，请稍后重试。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.w.text()).not.toContain("已是最新版本");
    expect(x.w.text()).not.toContain("PRIVATE");
  });

  it("shows install progress while the native install command is still running", async () => {
    vi.useFakeTimers();
    let releaseInstall!: (value: unknown) => void;
    const installPending = new Promise(resolve => { releaseInstall = resolve; });
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1
          ? { state: "available", version: "0.1.24", offer_id: "offer_24" }
          : { state: "installing", version: "0.1.24", core: "waiting_idle" };
      },
      updater_install: () => installPending,
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    const installing = x.w.get("[data-client-update-install]").trigger("click");
    await flushPromises();
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(false);
    // The command is still outstanding, so nothing claims an install yet.
    expect(x.w.text()).not.toContain("正在下载并安装更新");
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("正在下载并安装更新…");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");
    expect(x.w.text()).not.toContain("原生已确认新版本正在运行");
    releaseInstall({ state: "restart_pending", version: "0.1.24" });
    await installing;
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
    expect(x.commands().filter(command => command === "updater_install")).toHaveLength(1);
  });

  it("drops a poll answer that was requested before a newer native result", async () => {
    vi.useFakeTimers();
    let releaseInstall!: (value: unknown) => void;
    let releasePoll!: (value: unknown) => void;
    const installPending = new Promise(resolve => { releaseInstall = resolve; });
    const pollPending = new Promise(resolve => { releasePoll = resolve; });
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1 ? { state: "available", version: "0.1.24", offer_id: "offer_24" } : pollPending;
      },
      updater_install: () => installPending,
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    const installing = x.w.get("[data-client-update-install]").trigger("click");
    await flushPromises();
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(statusReads).toBe(2);
    // The install settles with a newer native result while the older status
    // read is still outstanding.
    releaseInstall({ state: "restart_pending", version: "0.1.24" });
    await installing;
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
    releasePoll({ state: "installing", version: "0.1.24" });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
  });

  it("shows install progress without claiming completion before a restart", async () => {
    vi.useFakeTimers();
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1 ? { state: "installing", version: "0.1.24" } : { state: "restart_pending", version: "0.1.24" };
      },
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("正在下载并安装更新…");
    expect(x.w.text()).not.toContain("完成");
    expect(x.w.text()).not.toContain("原生已确认新版本正在运行");
    expect(x.button().element.disabled).toBe(true);

    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
    expect(x.w.text()).not.toContain("完成");
    expect(x.w.text()).not.toContain("原生已确认新版本正在运行");
    expect(x.button().element.disabled).toBe(true);

    const statusCalls = x.commands().filter(command => command === "updater_status").length;
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * 3);
    await flushPromises();
    expect(x.commands().filter(command => command === "updater_status")).toHaveLength(statusCalls);
  });

  it("does not claim the latest version from a read-only status poll", async () => {
    vi.useFakeTimers();
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1
          ? { state: "installing", version: "0.1.24" }
          : { state: "current", version: "0.1.23" };
      },
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("正在下载并安装更新…");
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    // The poll reports native progress, not a release check; `current` here
    // must fall back to the unchecked label instead of claiming latest.
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.w.text()).not.toContain("已是最新版本");
    expect(x.button().element.disabled).toBe(false);
    expect(x.commands()).not.toContain("updater_check");
    expect(x.commands().filter(command => command === "updater_status")).toHaveLength(2);
  });

  it("shows the built-in Core handoff independently only after native activation proof", async () => {
    vi.useFakeTimers();
    let statusReads = 0;
    const polled = [
      { state: "activated", version: "0.1.24", core: "switching" },
      { state: "activated", version: "0.1.24", core: "updated" },
    ];
    const x = settingsPage({ replies: {
      updater_status: () => {
        const value = statusReads++ === 0
          ? { state: "activated", version: "0.1.24", core: "waiting_idle" }
          : polled[Math.min(statusReads - 2, polled.length - 1)];
        return value;
      },
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");
    expect(x.w.text()).not.toContain("完成");
    expect(x.button().element.disabled).toBe(true);

    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在切换。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.button().element.disabled).toBe(true);

    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：已更新。");
    expect(x.w.text()).not.toContain("完成");
    expect(x.button().element.disabled).toBe(false);

    const statusCalls = x.commands().filter(command => command === "updater_status").length;
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * 3);
    await flushPromises();
    expect(x.commands().filter(command => command === "updater_status")).toHaveLength(statusCalls);
  });

  it("follows a pending startup proof from the root to the postproof terminal Core state when Settings opens", async () => {
    vi.useFakeTimers();
    const reads = [
      { state: "current", startup_pending: true },
      { state: "activated", version: "0.1.24", core: "waiting_idle" },
      { state: "activated", version: "0.1.24", core: "updated" },
    ];
    let statusReads = 0;
    const x = appPage({ replies: {
      updater_status: () => reads[Math.min(statusReads++, reads.length - 1)],
    } });
    await flushPromises();
    await x.open("设置");
    // The root read happened before the asynchronous proof and must not claim
    // either the latest release or a terminal update state.
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    expect(x.button().element.disabled).toBe(true);
    expect(x.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);

    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");

    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：已更新。");
    expect(x.button().element.disabled).toBe(false);

    const settled = x.updaterCalls().map(call => call.command);
    expect(settled).toEqual(["updater_status", "updater_status", "updater_status"]);
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * 5);
    await flushPromises();
    expect(x.updaterCalls().map(call => call.command)).toEqual(settled);
    expect(x.calls.map(call => call.command)).not.toContain("updater_check");
    expect(x.calls.map(call => call.command)).not.toContain("updater_authorize");
    expect(x.calls.map(call => call.command)).not.toContain("updater_install");
  });

  it("keeps observing a pending startup proof while Settings is closed and shows it on reopening", async () => {
    vi.useFakeTimers();
    const reads = [
      { state: "current", startup_pending: true },
      { state: "activated", version: "0.1.24", core: "waiting_idle" },
      { state: "activated", version: "0.1.24", core: "updated" },
    ];
    let statusReads = 0;
    const x = settingsHost({ replies: {
      updater_status: () => reads[Math.min(statusReads++, reads.length - 1)],
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    await x.showSettings(false);
    const before = x.updaterCalls().length;
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    // With the page gone only the root controller's read-only status poll runs.
    expect(x.updaterCalls().slice(before).map(call => call.command)).toEqual(["updater_status"]);
    await x.showSettings(true);
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：已更新。");
    expect(x.calls.map(call => call.command)).not.toContain("updater_check");
    expect(x.calls.map(call => call.command)).not.toContain("updater_authorize");
    expect(x.calls.map(call => call.command)).not.toContain("updater_install");
  });

  it.each(["pending", "rejected"])("unblocks updates when the last bounded startup poll is %s", async finalReply => {
    vi.useFakeTimers();
    let reads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        if (++reads === CLIENT_UPDATE_STARTUP_POLLS + 1 && finalReply === "rejected") throw new Error("status unavailable");
        return { state: "current", startup_pending: true };
      },
    } });
    await flushPromises();
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * (CLIENT_UPDATE_STARTUP_POLLS - 1));
    expect(x.button().element.disabled).toBe(true);
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    expect(x.button().element.disabled).toBe(false);
    expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
    // The mount read plus the bounded poll budget.
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * 10);
    expect(x.updaterCalls().map(call => call.command)).toEqual(Array(CLIENT_UPDATE_STARTUP_POLLS + 1).fill("updater_status"));
  });

  it.each(["before", "after"])("observes a delayed startup proof that settles %s reopening Settings", async settles => {
    vi.useFakeTimers();
    const pending = { state: "current", startup_pending: true };
    const activated = { state: "activated", version: "0.1.24", core: "waiting_idle" };
    let native: unknown = pending;
    const x = appPage({ replies: { updater_status: () => native } });
    await flushPromises();
    await x.open("设置");
    expect(x.updaterCalls().map(call => call.command)).toEqual(["updater_status"]);
    await x.open("路由");
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * (CLIENT_UPDATE_STARTUP_POLLS + 5));
    const bounded = CLIENT_UPDATE_STARTUP_POLLS + 1;
    expect(x.updaterCalls().map(call => call.command)).toEqual(Array(bounded).fill("updater_status"));

    if (settles === "before") native = activated;
    await x.open("设置");
    expect(x.updaterCalls().slice(bounded).map(call => call.command)).toEqual(["updater_status"]);
    if (settles === "after") {
      expect(x.w.get("[data-client-update-status]").text()).toBe("尚未检查更新。");
      expect(x.button().element.disabled).toBe(true);
      native = activated;
      await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    }
    expect(x.w.get("[data-client-update-status]").text()).toBe("原生已确认新版本正在运行：0.1.24");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：正在等待空闲后切换。");

    native = { ...activated, core: "updated" };
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：已更新。");
    expect(x.button().element.disabled).toBe(false);
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS * 5);
    expect(x.updaterCalls().slice(bounded).map(call => call.command)).toEqual(Array(settles === "before" ? 2 : 3).fill("updater_status"));
  });

  it("closes the single confirmation with Escape and restores the update button", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
    } });
    await flushPromises();
    const button = x.button();
    button.element.focus();
    await x.click("[data-settings-updates]");
    expect(document.activeElement).toBe(x.w.get("[data-client-update-confirm]").element);
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
    await flushPromises();
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(false);
    expect(document.activeElement).toBe(button.element);
    expect(x.commands()).not.toContain("updater_install");
  });

  it("authorizes through the native input only, then asks once before installing", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "authorization_required" }),
      updater_authorize: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
      updater_install: status({ state: "installing", offer_id: "offer_24" }),
    } });
    await flushPromises();
    expect(x.button().element.disabled).toBe(false);
    expect(x.w.find('input[type="password"]').exists()).toBe(false);
    await x.click("[data-settings-updates]");
    expect(x.updaterCalls().filter(call => call.command === "updater_authorize")).toEqual([{ command: "updater_authorize", args: undefined }]);
    expect(x.commands()).not.toContain("updater_install");
    expect(x.w.get("[data-client-update-confirm]").text()).toContain("0.1.24");
    await x.click("[data-client-update-install]");
    expect(x.updaterCalls().filter(call => call.command === "updater_install")).toEqual([
      { command: "updater_install", args: { offerId: "offer_24" } },
    ]);
  });

  it("offers authorization after a read-only check asks for it, with no token field", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: status({ state: "authorization_required" }),
      updater_authorize: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }),
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-status]").text()).toBe("需要完成本机授权；点「更新 Sluice」打开本机输入。");
    expect(x.commands()).not.toContain("updater_authorize");
    await x.click("[data-settings-updates]");
    expect(x.commands()).toContain("updater_authorize");
    expect(x.w.find("[data-client-update-confirm]").exists()).toBe(true);
    expect(x.w.find('input[type="password"]').exists()).toBe(false);
  });

  it("recovers the native status after a rejected install without claiming success", async () => {
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        return statusReads === 1
          ? { state: "available", version: "0.1.24", offer_id: "offer_24" }
          : { state: "recovery_required" };
      },
      updater_install: () => { throw "PRIVATE install_failure"; },
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    await x.click("[data-client-update-install]");
    expect(x.w.get("[data-client-update-error]").text()).toBe("更新没有开始或结果未确认，请重新检查。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("上次更新需要恢复；尚未确认新版本正在运行。");
    expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.w.text()).not.toContain("完成");
  });

  it("keeps a fixed install error when an older status poll resolves during recovery", async () => {
    vi.useFakeTimers();
    let rejectInstall!: (reason?: unknown) => void;
    let resolvePoll!: (value: unknown) => void;
    let resolveRecovery!: (value: unknown) => void;
    const installPending = new Promise<never>((_resolve, reject) => { rejectInstall = reject; });
    const pollPending = new Promise<unknown>(resolve => { resolvePoll = resolve; });
    const recoveryPending = new Promise<unknown>(resolve => { resolveRecovery = resolve; });
    let statusReads = 0;
    const x = settingsPage({ replies: {
      updater_status: () => {
        statusReads++;
        if (statusReads === 1) return status({ state: "available", version: "0.1.24", offer_id: "offer_24" });
        return statusReads === 2 ? pollPending : recoveryPending;
      },
      updater_install: () => installPending,
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    const installing = x.w.get("[data-client-update-install]").trigger("click");
    await flushPromises();
    await vi.advanceTimersByTimeAsync(CLIENT_UPDATE_POLL_MS);
    await flushPromises();
    expect(statusReads).toBe(2);

    rejectInstall("PRIVATE install_failure");
    await flushPromises();
    expect(statusReads).toBe(3);

    // The install has already failed, so this older poll must not clear the
    // fixed error while the read-only recovery status is still outstanding.
    resolvePoll({ state: "installing", version: "0.1.24" });
    await flushPromises();
    resolveRecovery({ state: "recovery_required" });
    await flushPromises();
    await installing;

    expect(x.w.get("[data-client-update-error]").text()).toBe("更新没有开始或结果未确认，请重新检查。");
    expect(x.w.get("[data-client-update-status]").text()).toBe("上次更新需要恢复；尚未确认新版本正在运行。");
    expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.w.text()).not.toContain("完成");
  });

  it("shows the explicit native error state and retries only through a read-only check", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "error" }),
      updater_check: status({ state: "error" }),
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新操作失败；请重新检查。");
    expect(x.w.text()).not.toContain("完成");
    expect(x.button().element.disabled).toBe(false);
    await x.click("[data-settings-updates]");
    expect(x.updaterCalls().map(call => call.command)).toEqual(["updater_status", "updater_check"]);
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新操作失败；请重新检查。");
    expect(x.commands()).not.toContain("updater_install");
  });

  it("keeps native error states explicit and never shows a completion claim", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "restart_pending", core: "failed" }),
      updater_install: status({ state: "error" }),
    } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("更新已安装，等待 App 重启后生效。");
    expect(x.w.get("[data-client-update-core]").text()).toBe("内置 Core：更新失败。");
    expect(x.w.text()).not.toContain("完成");
    expect(x.button().element.disabled).toBe(true);
  });

  it("surfaces only fixed renderer errors when native calls reject or answer an invalid shape", async () => {
    const x = settingsPage({ replies: {
      updater_status: status({ state: "current", version: "0.1.23" }),
      updater_check: () => { throw "PRIVATE updater_failure"; },
    } });
    await flushPromises();
    await x.click("[data-settings-updates]");
    expect(x.w.get("[data-client-update-error]").text()).toBe("检查更新失败，请稍后重试。");
    expect(x.w.text()).not.toContain("PRIVATE");

    const y = settingsPage({ replies: { updater_status: () => { throw new Error("PRIVATE status"); } } });
    await flushPromises();
    expect(y.w.get("[data-client-update-error]").text()).toBe("无法读取更新状态，请稍后重试。");
    expect(y.w.text()).not.toContain("PRIVATE");

    const z = settingsPage({ replies: { updater_status: { state: "current", unexpected: true }, updater_check: { state: "current", unexpected: true } } });
    await flushPromises();
    expect(z.w.get("[data-client-update-error]").text()).toBe("无法读取更新状态，请稍后重试。");
    await z.click("[data-settings-updates]");
    expect(z.w.get("[data-client-update-error]").text()).toBe("检查更新失败，请稍后重试。");
    expect(z.commands()).not.toContain("updater_install");
  });

  it("disables the update path for a build without updater support while keeping the Services entry", async () => {
    const x = settingsPage({ replies: { updater_status: status({ state: "disabled" }) } });
    await flushPromises();
    expect(x.w.get("[data-client-update-status]").text()).toBe("这个 App 构建未启用应用内更新。");
    expect(x.button().element.disabled).toBe(true);
    expect(x.w.find("[data-settings-services]").exists()).toBe(true);
    await x.click("[data-settings-services]");
    expect(x.w.emitted("services")).toHaveLength(1);
  });

  it("disables the native update action with the page's disabled prop", async () => {
    const x = settingsPage({ disabled: true, replies: { updater_status: status({ state: "available", version: "0.1.24", offer_id: "offer_24" }) } });
    await flushPromises();
    expect(x.button().element.disabled).toBe(true);
  });
});

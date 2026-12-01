// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import Settings from "../src/pages/Settings.vue";
import { decodeLightweightMode } from "../src/transport/settings";
import { privacyHarness, reply } from "./privacy-harness";
import { document as doc } from "./control/privacy-fixtures";

const wrappers: { unmount(): void }[] = [];
afterEach(() => { for (const w of wrappers.splice(0)) w.unmount(); });

function settingsPage(options: {
  fail?: boolean; configError?: string; lightweight?: boolean;
  settingsGet?: () => Promise<unknown> | unknown;
  lightweightGet?: () => Promise<unknown> | unknown;
  lightweightSet?: (enabled: boolean) => Promise<unknown> | unknown;
  inspect?: () => Promise<unknown> | unknown;
} = {}) {
  let current: Record<string, unknown> = { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: false };
  let revision = 1, failing = options.fail ?? false, lightweight = options.lightweight ?? false;
  const calls: { command: string; args?: Record<string, unknown> }[] = [];
  const w = mount(Settings, { props: { settingsInvoke: async (command: string, args?: Record<string, unknown>) => {
    calls.push({ command, args });
    if (command === "settings_get") return options.settingsGet ? options.settingsGet() : { settings: current, authority_revision: String(revision) };
    if (command === "settings_set") { if (failing) throw "PRIVATE settings_conflict"; current = args!.settings as Record<string, unknown>; revision++; return null; }
    if (command === "settings_get_lightweight_mode") return options.lightweightGet ? options.lightweightGet() : lightweight;
    if (command === "settings_set_lightweight_mode") {
      if (options.lightweightSet) return options.lightweightSet(args!.enabled as boolean);
      if (failing) throw "PRIVATE settings_conflict";
      lightweight = args!.enabled as boolean;
      return lightweight;
    }
    if (command === "settings_inspect") return options.inspect ? options.inspect() : { router_source: "bundled", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: options.configError ?? null, token: "ok" };
    if (command === "autostart_status") return false;
    return null;
  } } });
  wrappers.push(w);
  const shown = (name: string) => (w.get(`[data-settings-section="${name}"]`).element as HTMLElement).style.display !== "none";
  return {
    w, calls, shown,
    sets: () => calls.filter(c => c.command === "settings_set"),
    lightweightGets: () => calls.filter(c => c.command === "settings_get_lightweight_mode"),
    lightweightSets: () => calls.filter(c => c.command === "settings_set_lightweight_mode"),
    setFailing: (v: boolean) => { failing = v; },
  };
}

describe("settings sections", () => {
  it("opens on general and only opens advanced by itself for a configuration problem", async () => {
    const x = settingsPage(); await flushPromises();
    expect(x.shown("general")).toBe(true); expect(x.shown("advanced")).toBe(false);
    const y = settingsPage({ configError: "config_invalid" }); await flushPromises();
    expect(y.shown("advanced")).toBe(true); expect(y.w.text()).toContain("config_invalid");
  });
  it("writes the Core auto start switch alone with its revision and never publishes saved or an advanced draft", async () => {
    const x = settingsPage(); await flushPromises();
    await x.w.get('input[name="auto_start_core"]').setValue(true); await flushPromises();
    expect(x.sets()).toEqual([{ command: "settings_set", args: { settings: { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: true }, expected_revision: "1" } }]);
    expect(x.w.emitted("saved")).toBeUndefined(); expect(x.w.emitted("autoStart")).toHaveLength(1);
    await x.w.get('input[name="config_path"]').setValue("/draft/config");
    const toggle = x.w.get<HTMLInputElement>('input[name="auto_start_core"]');
    expect(toggle.element.disabled).toBe(true); expect(x.w.text()).toContain("先保存或放弃高级设置");
    expect((x.w.vm as unknown as { hasUnsaved(): boolean }).hasUnsaved()).toBe(true);
  });
  it("rolls the switch back to the re-read state and reports a sanitized error when writing fails", async () => {
    const x = settingsPage({ fail: true }); await flushPromises();
    const toggle = x.w.get<HTMLInputElement>('input[name="auto_start_core"]');
    await toggle.setValue(true); await flushPromises();
    expect(toggle.element.checked).toBe(false);
    expect(x.w.get("[data-auto-start-error]").text()).toContain("没有保存"); expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.w.emitted("autoStart")).toBeUndefined();
    expect(x.calls.filter(c => c.command === "settings_get")).toHaveLength(2);
  });
  it("asks for reconnect only through the advanced save and clears unsaved state afterwards", async () => {
    const x = settingsPage(); await flushPromises();
    await x.w.get('input[name="config_path"]').setValue("/next/config");
    await x.w.get("form").trigger("submit"); await flushPromises();
    expect(x.w.emitted("saved")).toHaveLength(1);
    expect((x.w.vm as unknown as { hasUnsaved(): boolean }).hasUnsaved()).toBe(false);
  });
});

describe("lightweight mode", () => {
  it("decodes the dedicated reply as a strict boolean", () => {
    expect(decodeLightweightMode(true)).toBe(true);
    expect(decodeLightweightMode(false)).toBe(false);
    for (const value of [undefined, null, 0, "true", {}, []]) expect(() => decodeLightweightMode(value)).toThrow();
  });
  it("renders off by default, documents close behavior, and writes only through its dedicated command", async () => {
    const x = settingsPage(); await flushPromises();
    const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
    expect(x.lightweightGets()).toEqual([{ command: "settings_get_lightweight_mode" }]);
    expect(input.element.checked).toBe(false);
    expect(input.element.disabled).toBe(false);
    expect(x.w.get(".settings-page").text()).toContain("关闭窗口会退出桌面 App（包括菜单栏图标）");
    expect(x.w.get(".settings-page").text()).toContain("Router 继续运行");
    expect(x.w.get(".settings-page").text()).toContain("再次正常打开 App 会重新连接");
    await input.setValue(true); await flushPromises();
    expect(x.lightweightSets()).toEqual([{ command: "settings_set_lightweight_mode", args: { enabled: true } }]);
    expect(x.sets()).toHaveLength(0);
    expect(input.element.checked).toBe(true);
    expect(x.w.emitted("saved")).toBeUndefined(); expect(x.w.emitted("autoStart")).toBeUndefined();
    const persisted = settingsPage({ lightweight: true }); await flushPromises();
    expect(persisted.w.get<HTMLInputElement>('input[name="lightweight_mode"]').element.checked).toBe(true);
  });
  it("loads independently of the settings basis and router inspection", async () => {
    const x = settingsPage({
      settingsGet: () => { throw "settings_invalid"; },
      inspect: () => { throw "connect_failed"; },
      lightweight: true,
    }); await flushPromises();
    const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
    expect(input.element.checked).toBe(true);
    expect(input.element.disabled).toBe(false);
    await input.setValue(false); await flushPromises();
    expect(x.lightweightSets()).toEqual([{ command: "settings_set_lightweight_mode", args: { enabled: false } }]);
    expect(input.element.checked).toBe(false);
    expect(x.sets()).toHaveLength(0);
  });
  it("keeps the toggle disabled and reports unavailable when the independent read fails or is invalid", async () => {
    for (const lightweightGet of [() => Promise.reject("PRIVATE settings_conflict"), () => "true"]) {
      const x = settingsPage({ lightweightGet }); await flushPromises();
      const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
      expect(input.element.disabled).toBe(true);
      expect(input.element.checked).toBe(false);
      expect(x.w.get("[data-lightweight-error]").text()).toContain("无法读取轻量模式设置");
      expect(x.w.text()).not.toContain("PRIVATE");
      expect(x.lightweightSets()).toHaveLength(0);
    }
  });
  it("keeps the toggle inert until the independent read acknowledges", async () => {
    let release!: (value: unknown) => void;
    const pending = new Promise(resolve => { release = resolve; });
    const x = settingsPage({ lightweightGet: () => pending }); await flushPromises();
    const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
    expect(input.element.disabled).toBe(true);
    expect(x.lightweightSets()).toHaveLength(0);
    release(true); await flushPromises();
    expect(input.element.disabled).toBe(false);
    expect(input.element.checked).toBe(true);
  });
  it("acknowledges only the preference without applying a Settings response or erasing an advanced draft", async () => {
    let release!: (value: unknown) => void;
    const pending = new Promise(resolve => { release = resolve; });
    const x = settingsPage({ lightweightSet: () => pending }); await flushPromises();
    const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
    const draft = x.w.get<HTMLInputElement>('input[name="config_path"]');
    await draft.setValue("/draft/config");
    expect(input.element.disabled).toBe(false);
    const before = x.calls.filter(c => c.command === "settings_get").length;
    await input.setValue(true); await flushPromises();
    expect(input.element.disabled).toBe(true);
    expect(draft.element.value).toBe("/draft/config");
    release(true); await flushPromises();
    expect(input.element.checked).toBe(true);
    expect(draft.element.value).toBe("/draft/config");
    expect((x.w.vm as unknown as { hasUnsaved(): boolean }).hasUnsaved()).toBe(true);
    expect(x.calls.filter(c => c.command === "settings_get")).toHaveLength(before);
    expect(x.sets()).toHaveLength(0);
    expect(x.w.emitted("saved")).toBeUndefined();
    await x.w.get("form").trigger("submit"); await flushPromises();
    expect(x.sets()).toEqual([{ command: "settings_set", args: {
      settings: { router_source: "bundled", router_path: "", config_path: "/draft/config", state_dir: null, auto_start_core: false },
      expected_revision: "1",
    } }]);
  });
  it("rolls back through the independent read and keeps the draft when the dedicated write fails", async () => {
    const x = settingsPage({
      lightweight: true,
      lightweightGet: () => true,
      lightweightSet: () => { throw "PRIVATE settings_conflict"; },
    }); await flushPromises();
    await x.w.get('input[name="config_path"]').setValue("/draft/config");
    const input = x.w.get<HTMLInputElement>('input[name="lightweight_mode"]');
    await input.setValue(false); await flushPromises();
    expect(input.element.checked).toBe(true);
    expect(x.w.get("[data-lightweight-error]").text()).toContain("没有保存");
    expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.calls.filter(c => c.command === "settings_get")).toHaveLength(1);
    expect(x.lightweightGets()).toHaveLength(2);
    expect(x.w.get<HTMLInputElement>('input[name="config_path"]').element.value).toBe("/draft/config");
    expect(x.w.emitted("saved")).toBeUndefined();
  });
});

describe("privacy section", () => {
  it("disables the policy with the master switch but keeps its values and the preview", async () => {
    const x = privacyHarness(async () => reply(doc())); wrappers.push(x.w); await flushPromises();
    const policy = x.w.get<HTMLFieldSetElement>("[data-privacy-policy]");
    expect(policy.element.disabled).toBe(true);
    expect(x.w.get<HTMLInputElement>('[name="privacy-secrets"]').element.checked).toBe(true);
    expect(x.w.get('[name="privacy-enabled"]').attributes("disabled")).toBeUndefined();
    await x.w.get('[name="privacy-enabled"]').setValue(true);
    expect(policy.element.disabled).toBe(false);
  });
  it("only shows the save bar while there are changes, and discard re-reads the document", async () => {
    let gets = 0;
    const x = privacyHarness(async (_, init) => { if (init.method === "GET") gets++; return reply(doc()); }); wrappers.push(x.w); await flushPromises();
    expect(x.w.find("[data-privacy-save-bar]").exists()).toBe(false); expect(x.w.text()).not.toContain("rev-1");
    await x.w.get('[name="privacy-enabled"]').setValue(true);
    expect(x.w.find("[data-privacy-save-bar]").exists()).toBe(true);
    const before = gets;
    await x.w.get("[data-privacy-discard]").trigger("click"); await flushPromises();
    expect(gets).toBeGreaterThan(before); expect(x.p.dirty.value).toBe(false); expect(x.w.find("[data-privacy-save-bar]").exists()).toBe(false);
  });
  it("keeps the summary rows and count hints readable without opening details", async () => {
    const x = privacyHarness(async () => reply(doc())); wrappers.push(x.w); await flushPromises();
    expect(x.w.get('[data-privacy-group="words"] summary').text()).toContain("0 个词 · 0 条规则");
    expect(x.w.find(".supporting").exists()).toBe(true);
    await x.w.get('[name="privacy-words"]').setValue("alpha\nbeta");
    expect(x.w.get('[data-privacy-group="words"] summary').text()).toContain("2 个词");
    expect(x.w.text()).toContain("2 / 200 项");
  });
});

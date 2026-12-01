// @vitest-environment jsdom
// Settings is the only place the appearance preferences are edited. Each
// control must write the shared reactive preference object, the last visible
// navigation page must stay, and the start page must offer only visible rows.
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { nextTick, reactive } from "vue";
import Settings from "../src/pages/Settings.vue";
import type { Accent, Zoom } from "../src/composables/useAppearance";
import type { NavPage } from "../src/navigation";

const PAGES = [
  ["路由", "路由流水线"], ["实时路由", "实时路由"], ["提供商", "AI 服务"], ["模型", "模型"],
  ["运行状态", "用量"], ["脱敏", "脱敏"], ["应用连接", "应用连接"], ["OpenCode 配置", "OpenCode 配置"],
] as const;
const wrappers: { unmount(): void }[] = [];
afterEach(() => { for (const w of wrappers.splice(0)) w.unmount(); });

function settingsPage(overrides: Partial<{
  accent: Accent; zoom: Zoom; hiddenPages: NavPage[]; startPage: NavPage;
  sidebar: "expanded" | "collapsed"; narrow: boolean;
}> = {}) {
  const appearance = reactive({
    theme: "system" as const, density: "comfortable" as const, motion: "system" as const, sidebar: "expanded" as const,
    accent: "indigo" as Accent, zoom: 1 as Zoom, hiddenPages: [] as NavPage[], startPage: "路由" as NavPage,
    ...overrides,
  });
  const w = mount(Settings, { props: {
    appearance, narrow: overrides.narrow ?? false,
    settingsInvoke: async (command: string) => {
      if (command === "settings_get") return { settings: { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: false }, authority_revision: "1" };
      if (command === "settings_get_lightweight_mode") return false;
      if (command === "settings_inspect") return { router_source: "bundled", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
      if (command === "autostart_status") return false;
      return null;
    },
  } });
  wrappers.push(w);
  return { w, appearance };
}

describe("appearance settings", () => {
  it("edits accent with six swatched segments and zoom with four size segments", async () => {
    const x = settingsPage(); await flushPromises();
    const accent = x.w.get("[data-settings-accent]");
    expect(accent.findAll("button").map(button => button.text())).toEqual(["靛蓝", "蓝", "青绿", "橙", "玫红", "石墨"]);
    expect(accent.findAll(".foundation-segment-swatch").map(dot => dot.attributes("style"))).toEqual([
      "background: var(--accent-indigo-ink);", "background: var(--accent-blue-ink);", "background: var(--accent-teal-ink);",
      "background: var(--accent-orange-ink);", "background: var(--accent-rose-ink);", "background: var(--accent-graphite-ink);",
    ]);
    expect(accent.get('[data-segment-value="indigo"]').attributes("aria-pressed")).toBe("true");
    await accent.get('[data-segment-value="teal"]').trigger("click");
    expect(x.appearance.accent).toBe("teal");

    const zoom = x.w.get("[data-settings-zoom]");
    expect(zoom.findAll("button").map(button => button.text())).toEqual(["90%", "100%", "110%", "125%"]);
    await zoom.get('[data-segment-value="1.25"]').trigger("click");
    expect(x.appearance.zoom).toBe(1.25);
    await zoom.get('[data-segment-value="0.9"]').trigger("click");
    expect(x.appearance.zoom).toBe(0.9);
  });

  it("shows the sidebar shortcut, edits the default state and explains the narrow override", async () => {
    const x = settingsPage(); await flushPromises();
    expect(x.w.get(".settings-page").text()).toContain("快捷键 ⌃⌘S");
    expect(x.w.text()).not.toContain("窗口较窄时总是收起");
    await x.w.get('[aria-label="侧栏默认状态"] [data-segment-value="collapsed"]').trigger("click");
    expect(x.appearance.sidebar).toBe("collapsed");

    const narrow = settingsPage({ narrow: true }); await flushPromises();
    expect(narrow.w.text()).toContain("窗口较窄时总是收起");
    expect(narrow.w.get('[aria-label="侧栏默认状态"] [data-segment-value="expanded"]').attributes("disabled")).toBeUndefined();
  });

  it("lists the eight navigation pages in sidebar order and hides an unchecked page", async () => {
    const x = settingsPage(); await flushPromises();
    const boxes = x.w.findAll("input[data-settings-nav-page]");
    expect(boxes.map(box => box.attributes("data-settings-nav-page"))).toEqual(PAGES.map(([key]) => key));
    expect(boxes.every(box => (box.element as HTMLInputElement).checked)).toBe(true);

    await x.w.get('[data-settings-nav-page="模型"]').setValue(false);
    expect(x.appearance.hiddenPages).toEqual(["模型"]);
    await x.w.get('[data-settings-nav-page="模型"]').setValue(true);
    expect(x.appearance.hiddenPages).toEqual([]);
  });

  it("disables the only remaining visible page", async () => {
    const hidden = PAGES.map(([key]) => key).filter(key => key !== "提供商");
    const x = settingsPage({ hiddenPages: hidden }); await flushPromises();
    const only = x.w.get<HTMLInputElement>('[data-settings-nav-page="提供商"]');
    expect(only.element.checked).toBe(true);
    expect(only.element.disabled).toBe(true);
    expect(x.w.get('[data-settings-nav-page="提供商"]').attributes("title")).toBe("至少保留一个页面");
  });

  it("offers only visible pages as the start page and writes the choice", async () => {
    const x = settingsPage({ hiddenPages: ["提供商", "模型"] }); await flushPromises();
    const select = x.w.get<HTMLSelectElement>('[aria-label="打开时显示"]');
    expect([...select.element.options].map(option => option.value)).toEqual(["路由", "实时路由", "运行状态", "脱敏", "应用连接", "OpenCode 配置"]);
    expect(x.w.text()).toContain("下次打开时生效");
    await select.setValue("脱敏");
    expect(x.appearance.startPage).toBe("脱敏");
    await nextTick();
  });
});

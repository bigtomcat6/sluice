// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { nextTick } from "vue";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";

const KEY = "sluice.appearance.v1";
const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  localStorage.clear();
  document.documentElement.removeAttribute("data-theme");
  document.documentElement.removeAttribute("data-density");
  document.documentElement.removeAttribute("data-motion");
  vi.useRealTimers();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

class FakeMedia extends EventTarget {
  matches: boolean;
  readonly media = "(max-width: 700px)";
  constructor(matches: boolean) { super(); this.matches = matches; }
  set(matches: boolean) { this.matches = matches; this.dispatchEvent(new Event("change")); }
}

function stubMedia(media: FakeMedia) {
  vi.stubGlobal("matchMedia", (query: string) => query === media.media ? media : Object.assign(new EventTarget(), { matches: false, media: query }));
}

async function setup(media?: FakeMedia) {
  if (media) stubMedia(media);
  const control = fakeControl(fixture()), core = fakeCore(coreState());
  const tools = { migrationStatus: vi.fn(async () => false), migrate: vi.fn(async () => {}), integrate: vi.fn(async () => "synthetic") };
  const w = mount(App, {
    attachTo: document.body,
    props: {
      transport: control.transport,
      coreIpc: core.ipc,
      coreToolsIpc: tools,
      settingsInvoke: async command => command === "settings_get"
        ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false }
        : command === "autostart_status" ? false
          : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" },
      trayIpc: { update: async () => {}, listen: async () => () => {} },
    },
  });
  mounted.push(w);
  await flushPromises();
  return { w, core, control };
}

it("collapses from the fixed toggle, updates its ARIA state and restores the saved state", async () => {
  const x = await setup();
  const shell = x.w.get(".app-shell"), toggle = x.w.get(".sidebar-toggle");
  expect(shell.attributes("data-sidebar")).toBe("expanded");
  expect(toggle.attributes("aria-label")).toBe("收起侧栏");
  expect(toggle.attributes("aria-expanded")).toBe("true");
  expect(toggle.attributes("aria-controls")).toBe("app-sidebar");
  expect(toggle.attributes("disabled")).toBeUndefined();

  await toggle.trigger("click");
  expect(shell.attributes("data-sidebar")).toBe("collapsed");
  expect(toggle.attributes("aria-label")).toBe("展开侧栏");
  expect(toggle.attributes("aria-expanded")).toBe("false");
  expect(JSON.parse(localStorage.getItem(KEY)!).sidebar).toBe("collapsed");

  x.w.unmount(); mounted.pop();
  const y = await setup();
  expect(y.w.get(".app-shell").attributes("data-sidebar")).toBe("collapsed");
});

it("treats an invalid saved sidebar state as expanded", async () => {
  localStorage.setItem(KEY, JSON.stringify({ sidebar: "invalid" }));
  const x = await setup();
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("expanded");
});

it("toggles with Control-Command-S but ignores the shortcut while a dialog is open", async () => {
  const x = await setup();
  const shortcut = new KeyboardEvent("keydown", { code: "KeyS", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true });
  document.dispatchEvent(shortcut);
  await nextTick();
  expect(shortcut.defaultPrevented).toBe(true);
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("collapsed");

  await x.w.get('[data-card="model"]').trigger("click");
  await flushPromises();
  expect(x.w.find("[data-route-dialog]").exists()).toBe(true);
  expect(x.w.get(".sidebar-toggle").attributes("disabled")).toBeDefined();
  document.dispatchEvent(new KeyboardEvent("keydown", { code: "KeyS", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
  await nextTick();
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("collapsed");
});

it("forces a narrow window collapsed and restores the saved state when it widens", async () => {
  const media = new FakeMedia(false);
  const x = await setup(media);
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("expanded");

  media.set(true);
  await nextTick();
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("collapsed");
  expect(x.w.get(".sidebar-toggle").attributes("disabled")).toBeDefined();
  expect(x.w.get(".sidebar-toggle").attributes("title")).toBe("窗口较窄，侧栏保持收起");

  document.dispatchEvent(new KeyboardEvent("keydown", { code: "KeyS", ctrlKey: true, metaKey: true, bubbles: true, cancelable: true }));
  await nextTick();
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("collapsed");

  media.set(false);
  await nextTick();
  expect(x.w.get(".app-shell").attributes("data-sidebar")).toBe("expanded");
  expect(x.w.get(".sidebar-toggle").attributes("disabled")).toBeUndefined();
  expect(x.w.get(".sidebar-toggle").attributes("title")).toBeUndefined();
});

it("keeps drag regions on the two empty bars and nowhere else, with no brand row", async () => {
  const x = await setup();
  expect(x.w.get(".sidebar-top").attributes("data-tauri-drag-region")).toBeDefined();
  expect(x.w.get(".window-drag").attributes("data-tauri-drag-region")).toBeDefined();
  expect(x.w.findAll("button").filter(b => b.attributes("data-tauri-drag-region") !== undefined)).toHaveLength(0);
  expect(x.w.get(".workspace").element.firstElementChild).toBe(x.w.get(".window-drag").element);
  expect(x.w.find(".workspace-brand").exists()).toBe(false);
  expect(x.w.get("aside").text()).not.toContain("Sluice");
});

it("shows a page-name tooltip after 300ms only while collapsed, and hides it on leave, focus loss, click and scroll", async () => {
  const x = await setup();
  vi.useFakeTimers();
  await x.w.get('[data-page="提供商"]').trigger("mouseover");
  await vi.advanceTimersByTimeAsync(300);
  expect(x.w.find(".sidebar-tip").exists()).toBe(false);

  await x.w.get(".sidebar-toggle").trigger("click");
  await x.w.get('[data-page="提供商"]').trigger("mouseover");
  await vi.advanceTimersByTimeAsync(299);
  expect(x.w.find(".sidebar-tip").exists()).toBe(false);
  await vi.advanceTimersByTimeAsync(1);
  expect(x.w.get(".sidebar-tip").text()).toBe("AI 服务");

  await x.w.get('[data-page="提供商"]').trigger("mouseout", { relatedTarget: document.body });
  expect(x.w.find(".sidebar-tip").exists()).toBe(false);

  const provider = x.w.get('[data-page="提供商"]');
  await provider.trigger("focusin");
  await vi.advanceTimersByTimeAsync(300);
  expect(x.w.get(".sidebar-tip").text()).toBe("AI 服务");
  document.dispatchEvent(new Event("scroll"));
  await nextTick();
  expect(x.w.find(".sidebar-tip").exists()).toBe(false);

  await provider.trigger("focusin");
  await vi.advanceTimersByTimeAsync(300);
  expect(x.w.find(".sidebar-tip").exists()).toBe(true);
  await provider.trigger("click");
  await flushPromises();
  expect(x.w.find(".sidebar-tip").exists()).toBe(false);
});

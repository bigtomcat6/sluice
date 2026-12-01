// @vitest-environment jsdom
// App turns the saved appearance into a real sidebar, start page, zoom and
// keyboard tiers. Hidden pages disappear from the rail only: in-page jumps and
// the page itself still work, as labels every other page relies on.
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore } from "./fake-core";

const KEY = "sluice.appearance.v1";
const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => {
  wrappers.splice(0).forEach(w => w.unmount());
  document.body.replaceChildren();
  localStorage.clear();
  for (const name of ["accent", "theme", "density", "motion"]) document.documentElement.removeAttribute(`data-${name}`);
  document.documentElement.style.removeProperty("--ui-zoom");
  vi.restoreAllMocks();
});

function setup(webviewZoom?: (factor: number) => Promise<void>) {
  const control = fakeControl(fixture());
  const w = mount(App, { attachTo: document.body, props: {
    transport: control.transport,
    coreIpc: fakeCore().ipc,
    settingsInvoke: async (command: string) => command === "settings_get"
      ? { router_path: "/fake/router", config_path: null, state_dir: null }
      : command === "autostart_status" ? false
        : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
    ...(webviewZoom ? { webviewZoom } : {}),
  } });
  wrappers.push(w);
  return w;
}

const page = (w: ReturnType<typeof mount>) => w.get("h1").text();

describe("sidebar page visibility", () => {
  it("drops a hidden page's button and keeps its group while another page remains", async () => {
    localStorage.setItem(KEY, JSON.stringify({ hiddenPages: ["模型"] }));
    const w = setup(); await flushPromises();
    expect(w.find('[data-page="模型"]').exists()).toBe(false);
    expect(w.find('[data-page="提供商"]').exists()).toBe(true);
    expect(w.findAll(".nav-group-label").map(label => label.text())).toContain("资源");
  });

  it("removes a group whose every page is hidden", async () => {
    localStorage.setItem(KEY, JSON.stringify({ hiddenPages: ["应用连接", "OpenCode 配置"] }));
    const w = setup(); await flushPromises();
    expect(w.find('[data-page="应用连接"]').exists()).toBe(false);
    expect(w.find('[data-page="OpenCode 配置"]').exists()).toBe(false);
    expect(w.findAll(".nav-group-label").map(label => label.text())).not.toContain("接入");
  });

  it("still opens a hidden page from an in-page jump", async () => {
    localStorage.setItem(KEY, JSON.stringify({ hiddenPages: ["OpenCode 配置"], startPage: "应用连接" }));
    const w = setup(); await flushPromises();
    expect(page(w)).toBe("应用连接");
    expect(w.find('[data-page="OpenCode 配置"]').exists()).toBe(false);
    await w.get("[data-app-configure]").trigger("click"); await flushPromises();
    expect(page(w)).toBe("OpenCode 配置");
    expect(w.findAll('.nav-groups [aria-current="page"]')).toHaveLength(0);
  });
});

describe("start page", () => {
  it("opens on the saved page", async () => {
    localStorage.setItem(KEY, JSON.stringify({ startPage: "脱敏" }));
    const w = setup(); await flushPromises();
    expect(page(w)).toBe("脱敏");
  });

  it("falls back to the first visible page when the start page is hidden", async () => {
    localStorage.setItem(KEY, JSON.stringify({ hiddenPages: ["路由"], startPage: "路由" }));
    const w = setup(); await flushPromises();
    expect(page(w)).toBe("实时路由");
  });
});

describe("zoom controls", () => {
  it("uses the four tiers from the keyboard, stops at the ends and persists each step", async () => {
    const w = setup(); await flushPromises();
    const keyboard = (key: string, code: string, extra: KeyboardEventInit = {}) => {
      const event = new KeyboardEvent("keydown", { key, code, metaKey: true, bubbles: true, cancelable: true, ...extra });
      document.dispatchEvent(event);
      return event;
    };

    const up = keyboard("=", "Equal");
    await flushPromises();
    expect(up.defaultPrevented).toBe(true);
    const saved = JSON.parse(localStorage.getItem(KEY)!);
    expect(saved.zoom).toBe(1.1);
    expect(document.documentElement.style.getPropertyValue("--ui-zoom")).toBe("1.1");

    keyboard("+", "Equal", { shiftKey: true }); await flushPromises();
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1.25);
    const atMax = keyboard("=", "Equal"); await flushPromises();
    expect(atMax.defaultPrevented).toBe(true);
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1.25);

    keyboard("-", "Minus"); await flushPromises();
    keyboard("-", "Minus"); await flushPromises();
    keyboard("-", "Minus"); await flushPromises();
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(0.9);
    keyboard("-", "Minus"); await flushPromises();
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(0.9);

    keyboard("0", "Digit0"); await flushPromises();
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1);
    expect(keyboard("=", "Equal", { ctrlKey: true }).defaultPrevented).toBe(false);
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1);
  });

  it("pushes each tier to the injected native zoom", async () => {
    const setZoom = vi.fn(async () => {});
    setup(setZoom); await flushPromises();
    expect(setZoom.mock.calls).toEqual([[1]]);
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "=", code: "Equal", metaKey: true, bubbles: true, cancelable: true }));
    await flushPromises();
    expect(setZoom.mock.calls).toEqual([[1], [1.1]]);
  });

  it("applies the accent and zoom chosen in Settings", async () => {
    const setZoom = vi.fn(async () => {});
    const w = setup(setZoom); await flushPromises();
    await w.get('[data-page="设置"]').trigger("click"); await flushPromises();
    await w.get('[data-settings-accent] [data-segment-value="teal"]').trigger("click");
    expect(document.documentElement.dataset.accent).toBe("teal");
    await w.get('[data-settings-zoom] [data-segment-value="1.25"]').trigger("click"); await flushPromises();
    expect(document.documentElement.style.getPropertyValue("--ui-zoom")).toBe("1.25");
    expect(setZoom.mock.calls.at(-1)).toEqual([1.25]);
    expect(JSON.parse(localStorage.getItem(KEY)!).accent).toBe("teal");
  });

  it("keeps the settings usable when native zoom rejects", async () => {
    const w = setup(async () => { throw new Error("denied"); }); await flushPromises();
    await w.get('[data-page="设置"]').trigger("click"); await flushPromises();
    expect(w.get("h1").text()).toBe("设置");
    document.dispatchEvent(new KeyboardEvent("keydown", { key: "=", code: "Equal", metaKey: true, bubbles: true, cancelable: true }));
    await flushPromises();
    expect(JSON.parse(localStorage.getItem(KEY)!).zoom).toBe(1.1);
  });
});

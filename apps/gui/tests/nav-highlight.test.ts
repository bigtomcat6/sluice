// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore } from "./fake-core";

// jsdom has no layout: every offset is 0. A page's box comes from this table,
// so the highlight code sees distinct rows without a real renderer.
type Box = { left: number; top: number; width: number; height: number };
const layout = new Map<string, Box>();
// The highlight's reflow read is the one moment .placing is on screen; record
// its classes there instead of guessing at the final state.
const readouts: string[] = [];
const original: PropertyDescriptor[] = [];
const keys = ["offsetTop", "offsetLeft", "offsetWidth", "offsetHeight"] as const;

function row(top: number): Box {
  return { left: 0, top, width: 168, height: 36 };
}
function arrange() {
  layout.clear();
  readouts.splice(0);
  const tops: Record<string, number> = { 路由: 0, 实时路由: 44, 提供商: 100, 模型: 144, 运行状态: 200, 脱敏: 244, 应用连接: 300, "OpenCode 配置": 344 };
  for (const [page, top] of Object.entries(tops)) layout.set(page, row(top));
}
function installLayout() {
  for (const key of keys) {
    original.push(Object.getOwnPropertyDescriptor(HTMLElement.prototype, key)!);
    Object.defineProperty(HTMLElement.prototype, key, {
      configurable: true,
      get(this: HTMLElement) {
        const page = (this as HTMLElement).dataset?.page;
        const box = page ? layout.get(page) : undefined;
        if (key === "offsetWidth" && this.classList?.contains("nav-highlight")) readouts.push(this.className);
        return box?.[key === "offsetTop" ? "top" : key === "offsetLeft" ? "left" : key === "offsetWidth" ? "width" : "height"] ?? 0;
      },
    });
  }
}
function uninstallLayout() {
  while (original.length) Object.defineProperty(HTMLElement.prototype, keys[original.length - 1]!, original.pop()!);
  layout.clear();
  readouts.splice(0);
}

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = [];
  targets = new Set<Element>();
  constructor(readonly callback: ResizeObserverCallback) { FakeResizeObserver.instances.push(this); }
  observe(target: Element) { this.targets.add(target); }
  unobserve(target: Element) { this.targets.delete(target); }
  disconnect() { this.targets.clear(); }
}

const wrappers: ReturnType<typeof mount>[] = [];
function setup() {
  const control = fakeControl(fixture());
  const wrapper = mount(App, {
    attachTo: document.body,
    props: {
      transport: control.transport,
      coreIpc: fakeCore().ipc,
      settingsInvoke: async (command: string) => command === "settings_get"
        ? { router_path: "/fake/router", config_path: null, state_dir: null }
        : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: "127.0.0.1:18788", config_error: null, token: "missing" },
      trayIpc: { update: async () => {}, listen: async () => () => {} },
    },
  });
  wrappers.push(wrapper);
  const go = async (name: string) => {
    await wrapper.get(`nav [data-page="${name}"]`).trigger("click");
    await flushPromises();
  };
  return { wrapper, go };
}

beforeEach(() => { arrange(); installLayout(); });
afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  uninstallLayout();
  delete (globalThis as { ResizeObserver?: unknown }).ResizeObserver;
  vi.restoreAllMocks();
});

describe("navigation highlight", () => {
  it("appears in place on the current row and glides to the next page", async () => {
    const { wrapper, go } = setup();
    await flushPromises();
    const groups = wrapper.get(".nav-groups");
    const highlight = wrapper.get(".nav-highlight");
    expect(highlight.attributes("aria-hidden")).toBe("true");
    expect(highlight.classes()).toContain("on");
    expect(groups.classes()).toContain("glide");
    expect(highlight.element.getAttribute("style")).toContain("translate(0px, 0px)");
    expect((highlight.element as HTMLElement).style.width).toBe("168px");
    expect((highlight.element as HTMLElement).style.height).toBe("36px");
    // The first show is placed without a slide, so it fades in where it belongs.
    expect(readouts.some(classes => classes.includes("placing"))).toBe(true);

    await go("提供商");
    expect(wrapper.findAll('.nav-groups [aria-current="page"]')).toHaveLength(1);
    expect(wrapper.get('[data-page="提供商"]').attributes("aria-current")).toBe("page");
    expect((highlight.element as HTMLElement).style.transform).toBe("translate(0px, 100px)");
    expect(highlight.classes()).toContain("on");

    const before = readouts.length;
    await go("模型");
    expect((highlight.element as HTMLElement).style.transform).toBe("translate(0px, 144px)");
    // A row-to-row change glides from the old place: no snap.
    expect(readouts.slice(before)).toHaveLength(0);
  });

  it("hides on 设置, which has no grouped row, and comes back placed", async () => {
    const { wrapper, go } = setup();
    await flushPromises();
    const groups = wrapper.get(".nav-groups");
    const highlight = wrapper.get(".nav-highlight");

    await go("设置");
    expect(wrapper.findAll('.nav-groups [aria-current="page"]')).toHaveLength(0);
    expect(wrapper.get('[data-page="设置"]').attributes("aria-current")).toBe("page");
    expect(highlight.classes()).not.toContain("on");
    expect(groups.classes()).not.toContain("glide");

    const before = readouts.length;
    await go("路由");
    expect((highlight.element as HTMLElement).style.transform).toBe("translate(0px, 0px)");
    expect(highlight.classes()).toContain("on");
    expect(groups.classes()).toContain("glide");
    // Returning from a page without a row snaps into place rather than sliding.
    expect(readouts.slice(before).some(classes => classes.includes("placing"))).toBe(true);
  });

  it("re-places without a slide when the sidebar's layout changes", async () => {
    vi.stubGlobal("ResizeObserver", FakeResizeObserver);
    const { wrapper, go } = setup();
    await flushPromises();
    const groups = wrapper.get(".nav-groups");
    const highlight = wrapper.get(".nav-highlight");
    await go("提供商");
    const observer = FakeResizeObserver.instances.find(instance => instance.targets.has(groups.element))!;
    expect(observer).toBeDefined();

    layout.set("提供商", row(140));
    const before = readouts.length;
    observer.callback([], observer as unknown as ResizeObserver);
    expect((highlight.element as HTMLElement).style.transform).toBe("translate(0px, 140px)");
    expect(readouts.slice(before).some(classes => classes.includes("placing"))).toBe(true);
    expect(highlight.classes()).toContain("on");
  });
});

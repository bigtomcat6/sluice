// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { nextTick } from "vue";
import { mount } from "@vue/test-utils";
import ServiceStatus from "../src/components/ServiceStatus.vue";
import type { Light } from "../src/composables/useServices";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

const lights: Light[] = [
  { label: "Core", color: "green", mark: "✓", reason: "运行中" },
  { label: "提供商", color: "yellow", mark: "!", reason: "有路由的当前目标还没检查凭据" },
  { label: "OpenCode", color: "red", mark: "×", reason: "读不懂这个文件" },
];
const sentences = ["Core 运行中", "服务状态未知", "读不懂这个文件"];

function setup(extra: Partial<InstanceType<typeof ServiceStatus>["$props"]> = {}) {
  const wrapper = mount(ServiceStatus, {
    attachTo: document.body,
    props: { lights, sentences, coreMemory: 256 * 1024 * 1024, privacyRunning: false, privacyMemory: null, disabled: false, ...extra },
  });
  mounted.push(wrapper);
  return wrapper;
}

it("keeps only three horizontal status dots on the first row and Core memory on the second", () => {
  const wrapper = setup();
  expect(wrapper.find(".service-title").exists()).toBe(false);
  expect(wrapper.findAll(".service-light")).toHaveLength(3);
  expect(wrapper.findAll(".service-light .visually-hidden")).toHaveLength(3);
  expect(wrapper.get("[data-service-core-memory]").text()).toBe("256 MB");
  expect(wrapper.find("[data-service-privacy-memory]").exists()).toBe(false);
  expect(wrapper.get("[data-services-entry]").attributes("aria-label")).toContain("服务：");
  expect(wrapper.get("[data-services-entry]").attributes("aria-label")).toContain("Core 运存 256 MB");
});

it("shows the third row only while the privacy helper actually runs, including unavailable memory", async () => {
  const wrapper = setup({ privacyRunning: true, privacyMemory: 1536 * 1024 * 1024 });
  expect(wrapper.get("[data-service-privacy-memory]").text()).toBe("1.5 GB");
  await wrapper.setProps({ privacyMemory: null });
  expect(wrapper.get("[data-service-privacy-memory]").text()).toBe("—");
  await wrapper.setProps({ privacyRunning: false, privacyMemory: 1536 * 1024 * 1024 });
  expect(wrapper.find("[data-service-privacy-memory]").exists()).toBe(false);
});

it("opens one right-side detail tooltip on hover and keeps it open while the pointer moves inside it", async () => {
  const wrapper = setup({ privacyRunning: true, privacyMemory: 512 * 1024 * 1024 });
  const root = wrapper.get(".service-status");
  await root.trigger("mouseenter");
  const tooltip = wrapper.get("[role='tooltip']");
  expect(tooltip.text()).toContain("Core");
  expect(tooltip.text()).toContain("提供商");
  expect(tooltip.text()).toContain("OpenCode");
  expect(tooltip.text()).toContain("脱敏模型");
  expect(tooltip.text()).toContain("运存 256 MB");
  expect(tooltip.text()).toContain("运存 512 MB");
  expect(wrapper.get("[data-services-entry]").attributes("aria-expanded")).toBe("true");

  // Moving into the tooltip is a move inside the same wrapper, not a leave.
  await tooltip.trigger("mouseenter");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(true);
  await root.trigger("mouseleave");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(false);
});

it("opens on keyboard focus, closes on blur/Escape, and Escape does not reopen in the same hover/focus session", async () => {
  const wrapper = setup();
  const root = wrapper.get(".service-status");
  await root.trigger("focusin");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(true);

  await root.trigger("keydown", { key: "Escape" });
  expect(wrapper.find("[role='tooltip']").exists()).toBe(false);
  await root.trigger("mouseenter");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(false);

  await root.trigger("mouseleave");
  await root.trigger("mouseenter");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(true);

  await root.trigger("focusout", { relatedTarget: document.body });
  expect(wrapper.find("[role='tooltip']").exists()).toBe(false);
  await root.trigger("focusin");
  expect(wrapper.find("[role='tooltip']").exists()).toBe(true);
});

it("retains the original click-to-services action and its disabled guard", async () => {
  const wrapper = setup();
  await wrapper.get("[data-services-entry]").trigger("click");
  expect(wrapper.emitted("open")).toHaveLength(1);
  await wrapper.setProps({ disabled: true });
  expect(wrapper.get("[data-services-entry]").attributes("disabled")).toBeDefined();
  await wrapper.get("[data-services-entry]").trigger("click");
  expect(wrapper.emitted("open")).toHaveLength(1);
});

it("marks the entry with the worst light and exposes the collapsed dot state", async () => {
  const wrapper = setup();
  expect(wrapper.get("[data-worst]").attributes("data-worst")).toBe("red");
  expect(wrapper.find(".service-dot").exists()).toBe(true);
  expect(wrapper.get(".service-status").attributes("data-collapsed")).toBeUndefined();

  const green = { ...lights[0]!, color: "green" as const }, yellow = { ...lights[1]!, color: "yellow" as const }, gray = { ...lights[2]!, color: "gray" as const };
  await wrapper.setProps({ lights: [green, yellow, green] });
  expect(wrapper.get("[data-worst]").attributes("data-worst")).toBe("yellow");
  await wrapper.setProps({ lights: [green, gray, green] });
  expect(wrapper.get("[data-worst]").attributes("data-worst")).toBe("green");
  await wrapper.setProps({ lights: [gray, gray, gray] });
  expect(wrapper.get("[data-worst]").attributes("data-worst")).toBe("gray");
  await wrapper.setProps({ collapsed: true });
  expect(wrapper.get(".service-status").attributes("data-collapsed")).toBeDefined();
});

it("anchors the fixed detail tooltip to the entry and keeps it inside the viewport", async () => {
  vi.stubGlobal("innerWidth", 1200);
  vi.stubGlobal("innerHeight", 600);
  const wrapper = setup();
  vi.spyOn(wrapper.get("[data-services-entry]").element as HTMLElement, "getBoundingClientRect")
    .mockReturnValue({ left: 100, right: 344, top: 480, bottom: 536, width: 244, height: 56, x: 100, y: 480, toJSON: () => ({}) } as DOMRect);
  await wrapper.get(".service-status").trigger("mouseenter");
  expect(wrapper.get(".service-popover").attributes("style")).toContain("left: 344px");
  expect(wrapper.get(".service-popover").attributes("style")).toContain("bottom: 64px");
  expect(wrapper.get(".service-popover-panel").attributes("style")).toContain("max-height: 528px");
});

class FakeResizeObserver {
  static instances: FakeResizeObserver[] = [];
  target: Element | null = null;
  disconnected = false;
  constructor(readonly callback: ResizeObserverCallback) { FakeResizeObserver.instances.push(this); }
  observe(target: Element) { this.target = target; }
  unobserve() {}
  disconnect() { this.disconnected = true; this.target = null; }
}

it("keeps the open tooltip anchored while the sidebar rail resizes", async () => {
  vi.stubGlobal("ResizeObserver", FakeResizeObserver);
  vi.stubGlobal("innerWidth", 1200);
  vi.stubGlobal("innerHeight", 600);
  FakeResizeObserver.instances.length = 0;
  const wrapper = setup();
  const entry = wrapper.get("[data-services-entry]");
  let rect = { left: 148, right: 184, top: 480, bottom: 536, width: 36, height: 56, x: 148, y: 480, toJSON: () => ({}) } as DOMRect;
  vi.spyOn(entry.element as HTMLElement, "getBoundingClientRect").mockImplementation(() => rect);

  await wrapper.get(".service-status").trigger("mouseenter");
  const popover = () => wrapper.get(".service-popover").attributes("style")!;
  expect(popover()).toContain("left: 184px");
  const observer = [...FakeResizeObserver.instances].find(instance => instance.target === entry.element);
  expect(observer).toBeDefined();

  rect = { left: 148, right: 344, top: 440, bottom: 500, width: 196, height: 60, x: 148, y: 440, toJSON: () => ({}) } as DOMRect;
  observer!.callback([], observer as unknown as ResizeObserver);
  await nextTick();
  expect(popover()).toContain("left: 344px");
  expect(popover()).toContain("bottom: 100px");

  await wrapper.get(".service-status").trigger("mouseleave");
  expect(observer!.disconnected).toBe(true);
});

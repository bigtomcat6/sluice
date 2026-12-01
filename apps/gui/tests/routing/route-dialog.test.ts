// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import RoutePill from "../../src/components/RoutePill.vue";
import { contentRect, flip } from "../../src/routing/flip";
import { q, routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });
async function open(card: "model" | "target") {
  const x = routeHarness(); mounted.push(x); await flushPromises();
  q(`[data-row="build"] .region [data-card="${card}"]`)!.click(); await flushPromises();
  return x;
}
const area = () => q(".route-dialog")?.dataset.area;

describe("RoutePill", () => {
  const base = { route: "build", kind: "target" as const, title: "a", label: "a", tip: "a", disabled: false };
  it.each([["pin", "置顶"], ["cooling", "冷却"], ["unavailable", "首选不可用"]])("shows the %s badge on its own", (badge, text) => {
    const w = mount(RoutePill, { props: { ...base, badges: { [badge]: true, count: 1 } } });
    expect(w.findAll("[data-badge]").map(b => b.text())).toEqual([text]);
    w.unmount();
  });
  it("counts the list and has no expand button", () => {
    const w = mount(RoutePill, { props: { ...base, badges: { count: 3 } } });
    expect(w.find("[data-badge=count]").text()).toBe("3");
    expect(w.find(".exp").exists()).toBe(false);
    expect(w.find("[data-expand]").exists()).toBe(false);
    w.unmount();
  });
  it("mutes only a follow thinking level and keeps other levels neutral", () => {
    for (const [level, tone] of [["follow", "muted"], ["off", "neutral"], ["high", "neutral"]] as const) {
      const w = mount(RoutePill, { props: { ...base, thinking: { level, source: "全局" } } });
      const tag = w.get(".thb");
      expect(tag.text()).toBe({ follow: "跟随", off: "off", high: "high" }[level]);
      expect(tag.attributes("data-tone")).toBe(tone);
      w.unmount();
    }
  });
});

describe("route dialog shell", () => {
  it("opens on model or target pill with that area lit", async () => {
    const x = await open("model");
    expect(area()).toBe("model");
    expect(q('[data-area-section="model"]')!.classList.contains("on")).toBe(true);
    expect(q('[data-dialog-tab="model"] [role=tab]')!.getAttribute("aria-selected")).toBe("true");
    expect(q('[data-row="build"]')!.classList.contains("dialog-open")).toBe(true);
    expect(x.flow.edit.value).toMatchObject({ id: "build", region: "switch" });
    q("[data-dialog-close]")!.click(); await flushPromises();
    expect(q(".route-dialog")).toBeNull();
    q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
    expect(area()).toBe("target");
  });

  it("strip click swaps area", async () => {
    await open("model");
    q('[data-strip="target"]')!.click(); await flushPromises();
    expect(area()).toBe("target");
    q('[data-dialog-tab="model"] button')!.click(); await flushPromises();
    expect(area()).toBe("model");
  });

  it("escape and backdrop stash", async () => {
    const x = await open("target");
    x.flow.edit.value!.intent.attempts = 3; await flushPromises();
    q('[role="dialog"][aria-modal="true"]')!.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true })); await flushPromises();
    expect(x.flow.edit.value).toBeNull();
    expect(x.flow.local.value.stash["build:switch"].intent.attempts).toBe(3);
    expect(q(".route-dialog")).toBeNull();
    q('[data-resume="build:switch"]')!.click(); await flushPromises();
    expect(x.flow.edit.value?.intent.attempts).toBe(3);
    q("[data-dialog-backdrop]")!.click(); await flushPromises();
    expect(x.flow.edit.value).toBeNull();
    expect(x.flow.local.value.stash["build:switch"]).toBeDefined();
    expect(x.calls.filter(c => c.method === "PUT")).toHaveLength(0);
  });

  it("footer shows 关闭 when unchanged", async () => {
    await open("model");
    expect(q("[data-dialog-close]")?.textContent).toBe("关闭");
    expect(q("[data-dialog-apply]")).toBeNull();
    expect(q("[data-dialog-discard]")).toBeNull();
  });

  it("discard drops the draft and apply publishes it", async () => {
    const x = await open("target");
    x.flow.edit.value!.intent.attempts = 3; await flushPromises();
    expect(q("[data-dialog-apply]")?.hasAttribute("disabled")).toBe(false);
    q("[data-dialog-discard]")!.click(); await flushPromises();
    expect(x.flow.local.value.stash["build:switch"]).toBeUndefined();
    q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
    x.flow.edit.value!.intent.attempts = 4; await flushPromises();
    q("[data-dialog-apply]")!.click(); await flushPromises();
    expect(JSON.parse(x.calls.find(c => c.method === "PUT")!.body!).links[0].attempts).toBe(4);
  });

  it("apply disabled with block reason when incompatible", async () => {
    const x = await open("target");
    x.flow.edit.value!.intent.route = [{ provider: "a" }, { provider: "c" }]; await flushPromises();
    expect(q("[data-dialog-apply]")!.hasAttribute("disabled")).toBe(true);
    expect(q("[data-block-reason]")!.textContent).toContain("不支持");
    expect(q('[data-strip-item="c"]')!.classList.contains("bad")).toBe(true);
    expect(q('[data-dialog-tab="target"] [data-badge="bad"]')!.textContent).toBe("1 项不支持");
  });

  it("row target pill reflects the snapshot routing", async () => {
    const x = routeHarness(); mounted.push(x); await flushPromises();
    const s = structuredClone(x.state.value.snapshot!);
    s.selections[0].routing = { plan: [{ provider: "a", source: [{ kind: "route", index: 0 }] }], attempts: 2, pin: { provider: "b", pinned_at: "2026-11-05T01:00:00Z", expires_at: null }, primary: { provider: "b", by: "pin" }, unavailable: [{ provider: "a", reason: "cooling" }], next_change: null, schedule_errors: [] };
    x.state.value = { ...x.state.value, snapshot: s }; await flushPromises();
    const pill = q('[data-row="build"] .region [data-card="target"]')!;
    expect(pill.textContent).toContain("b");
    expect([...pill.querySelectorAll("[data-badge]")].map(b => b.getAttribute("data-badge"))).toEqual(["pin", "cooling"]);
  });
});

describe("motion", () => {
  it("animates the header from the row and back", async () => {
    const animate = vi.fn(() => ({ finished: Promise.resolve() }) as unknown as Animation);
    HTMLElement.prototype.animate = animate as any;
    await open("model");
    expect(animate).toHaveBeenCalledTimes(1);
    expect((animate.mock.calls[0] as any)[1]).toMatchObject({ duration: 400 });
    q("[data-dialog-close]")!.click(); await flushPromises(); await flushPromises();
    expect(animate).toHaveBeenCalledTimes(2);
    expect((animate.mock.calls[1] as any)[1]).toMatchObject({ duration: 320, fill: "forwards" });
    expect(q(".route-dialog")).toBeNull();
    delete (HTMLElement.prototype as any).animate;
  });

  it("reduced motion skips animations", async () => {
    vi.stubGlobal("matchMedia", (query: string) => ({ matches: query.includes("reduce"), media: query, addEventListener() {}, removeEventListener() {} }));
    const animate = vi.fn();
    HTMLElement.prototype.animate = animate as any;
    await open("model");
    expect(q(".route-dialog")!.classList.contains("reduced")).toBe(true);
    q("[data-dialog-close]")!.click(); await flushPromises();
    expect(animate).not.toHaveBeenCalled();
    expect(q(".route-dialog")).toBeNull();
    delete (HTMLElement.prototype as any).animate;
  });

  it("flip corrects for app zoom", () => {
    const el = document.createElement("div");
    Object.defineProperty(el, "offsetWidth", { value: 200 });
    el.getBoundingClientRect = () => new DOMRect(100, 100, 400, 40);
    const animate = vi.fn(); (el as any).animate = animate;
    flip(el, new DOMRect(300, 500, 400, 40), false);
    expect((animate.mock.calls[0] as any)[0][0].transform).toBe("translate(100px, 200px) scale(1)");
    expect(flip(el, new DOMRect(0, 0, 1, 1), true)).toBeNull();
  });

  it("targets the row content box instead of its padded region box", () => {
    const el = document.createElement("div");
    el.style.padding = "6px";
    el.style.border = "2px solid transparent";
    Object.defineProperty(el, "offsetWidth", { value: 200 });
    el.getBoundingClientRect = () => new DOMRect(100, 100, 400, 56);
    // 2x app zoom: 8 CSS px of chrome on each side becomes 16 rect px.
    const rect = contentRect(el);
    expect([rect.left, rect.top, rect.width, rect.height]).toEqual([116, 116, 368, 24]);
  });

  it("opens the header from the row content box", async () => {
    const animate = vi.fn(() => ({ finished: Promise.resolve() }) as unknown as Animation);
    HTMLElement.prototype.animate = animate as any;
    vi.spyOn(Element.prototype, "getBoundingClientRect").mockImplementation(function (this: Element) {
      if (this.classList.contains("region")) return new DOMRect(100, 200, 400, 56);
      if (this.classList.contains("rd-fly")) return new DOMRect(0, 0, 384, 40);
      return new DOMRect();
    });
    const x = routeHarness(); mounted.push(x); await flushPromises();
    const region = q('[data-row="build"] .region')!;
    region.style.padding = "6px";
    region.style.border = "2px solid transparent";
    q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
    expect((animate.mock.calls[0] as any)[0][0].transform).toBe("translate(108px, 208px) scale(1)");
    delete (HTMLElement.prototype as any).animate;
  });
});

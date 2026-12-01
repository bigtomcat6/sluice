// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import RouteSpotlight, { type SpotlightRect } from "../src/components/RouteSpotlight.vue";

const group: SpotlightRect = { x: 200, y: 220, width: 600, height: 60, radius: 16 };
const model: SpotlightRect = { x: 200, y: 160, width: 280, height: 420, radius: 22 };
const target: SpotlightRect = { ...model, x: 520 };
const wrappers: ReturnType<typeof mount>[] = [];
function setup(reduced = false) {
  let time = 0, id = 0;
  const callbacks = new Map<number, FrameRequestCallback>();
  vi.spyOn(performance, "now").mockImplementation(() => time);
  vi.stubGlobal("matchMedia", () => ({ matches: reduced }));
  vi.stubGlobal("requestAnimationFrame", (callback: FrameRequestCallback) => { callbacks.set(++id, callback); return id; });
  vi.stubGlobal("cancelAnimationFrame", (key: number) => callbacks.delete(key));
  const w = mount(RouteSpotlight, { props: { target: { group, focus: model } } }); wrappers.push(w);
  return { w, callbacks, async frame(ms: number) {
    time = ms; const pending = [...callbacks.values()]; callbacks.clear(); pending.forEach(callback => callback(ms)); await w.vm.$nextTick();
  }, rect() {
    const a = w.get("[data-spotlight-aperture]");
    return { x: Number(a.attributes("x")), y: Number(a.attributes("y")), width: Number(a.attributes("width")), height: Number(a.attributes("height")), radius: Number(a.attributes("rx")) };
  } };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.restoreAllMocks(); vi.unstubAllGlobals(); });

it("animates from the group, retargets from the current opening, and restores the group", async () => {
  const x = setup(); expect(x.rect()).toEqual(group);
  await x.frame(140);
  expect(x.rect().width).toBeLessThan(group.width); expect(x.rect().width).toBeGreaterThan(model.width);
  const midway = x.rect();
  await x.w.setProps({ target: { group, focus: target } });
  expect(x.rect()).toEqual(midway); expect(x.callbacks.size).toBe(1);
  await x.frame(420); expect(x.rect()).toEqual(target);
  await x.w.setProps({ target: { group, focus: group } });
  await x.frame(700); expect(x.rect()).toEqual(group);
});

it("does not cancel motion for duplicate geometry from ResizeObserver", async () => {
  const x = setup(); await x.frame(70); const midway = x.rect();
  await x.w.setProps({ target: { group, focus: { ...model }, instant: true } });
  expect(x.rect()).toEqual(midway); expect(x.callbacks.size).toBe(1);
  await x.frame(280); expect(x.rect()).toEqual(model);
});

it("tracks viewport changes immediately and cancels pending frames on unmount", async () => {
  const x = setup();
  await x.w.setProps({ target: { group, focus: target, instant: true } });
  expect(x.rect()).toEqual(target); expect(x.callbacks.size).toBe(0);
  await x.w.setProps({ target: { group, focus: group } }); expect(x.callbacks.size).toBe(1);
  x.w.unmount(); expect(x.callbacks.size).toBe(0);
});


it("keeps the spotlight aperture stable when a target-group label replaces the selected target", async () => {
  const x = setup();
  await x.w.setProps({ target: { group, focus: target, instant: true } });
  expect(x.rect()).toEqual(target);
  await x.w.setProps({ target: { group, focus: { ...target }, instant: true } });
  expect(x.rect()).toEqual(target);
  expect(x.callbacks.size).toBe(0);
});

it("honors reduced motion without scheduling animation", async () => {
  const x = setup(true); expect(x.rect()).toEqual(model); expect(x.callbacks.size).toBe(0);
  await x.w.setProps({ target: { group, focus: group } }); expect(x.rect()).toEqual(group);
});

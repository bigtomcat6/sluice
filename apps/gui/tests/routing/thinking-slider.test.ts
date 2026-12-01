// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import ThinkingSlider from "../../src/components/routing/ThinkingSlider.vue";
import { q, routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); });

it("clicking a label picks that level; 跟随 explains itself", async () => {
  const w = mount(ThinkingSlider, { props: { levels: ["follow", "off", "high"], value: "off", label: "x" } });
  await w.find('[data-stop="high"]').trigger("click");
  expect(w.emitted("update")).toEqual([["high"]]);
  expect(w.find('[data-stop="follow"]').attributes("title")).toBe("按 agent 请求里的设置");
  await w.find('[data-stop="off"]').trigger("click");
  expect(w.emitted("update")).toHaveLength(1);
  w.unmount();
});

it("offers only levels supported by the route targets, even if another provider supports more", async () => {
  const x = routeHarness({ change(wire) {
    wire.links[0].route = [{ provider: "a" }];
    wire.providers[0].models[0].thinking_levels = ["follow", "off", "high", "max"];
  } });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  expect(q('[data-stop="high"]')).not.toBeNull();
  expect(q('[data-stop="low"]')).toBeNull();
});

it("saves a valid replacement for the legacy unsupported level", async () => {
  const x = routeHarness({ change(wire) {
    wire.links[0].thinking = { big: "low" };
    wire.providers[0].models[0].thinking_levels = ["follow", "high"];
  } });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  q('[data-stop="high"]')!.click(); await flushPromises();
  await x.flow.apply();
  const put = x.calls.find(c => c.method === "PUT");
  expect(put && JSON.parse(put.body!).links[0].thinking).toEqual({ big: "high" });
});

it("saves instance thinking under the leaf model, not the client alias", async () => {
  const x = routeHarness({ change(wire) {
    wire.router_version = 7;
    Object.assign(wire.links[0], { models: ["big"], spec_mode: "min", route: [{ provider: "a", model: "small" }] });
  } });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  q('[data-stop="high"]')!.click(); await flushPromises();
  await x.flow.apply();
  const put = x.calls.find(c => c.method === "PUT");
  expect(put && JSON.parse(put.body!).links[0].thinking).toEqual({ small: "high" });
});

it("confirms global thinking impact on other routes using the same instance model", async () => {
  const x = routeHarness({ change(wire) {
    wire.router_version = 7;
    Object.assign(wire.links[0], { models: ["big"], spec_mode: "min", route: [{ provider: "a", model: "small" }] });
    wire.links.push(
      { ...wire.links[0], id: "peer" },
      { ...wire.links[0], id: "override", thinking: { small: "off" } },
      { ...wire.links[0], id: "public-only", models: ["big", "small"], route: [{ provider: "a", model: "big" }] },
    );
  } });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  q('[data-stop="high"]')!.click(); await flushPromises();
  q('[data-scope="global"]')!.click(); await flushPromises();
  const summary = q(".rd-sum .chg")!.textContent;
  expect(summary).toContain("也会影响 peer");
  expect(summary).toContain("override 有单独设置，不受影响");
  expect(summary).not.toContain("public-only");
});

it("dragging the slider turns off 跟随全局设置 and writes only this route", async () => {
  const x = routeHarness(); mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  const sw = q("[data-follow-global]")!;
  expect(sw.getAttribute("aria-checked")).toBe("true");
  expect(sw.textContent).toContain("跟随全局设置（现在是跟随 OpenCode）");
  const range = q<HTMLInputElement>("[data-thinking-range]")!;
  range.value = "3"; range.dispatchEvent(new Event("input")); await flushPromises();
  expect(sw.getAttribute("aria-checked")).toBe("false");
  expect(x.flow.edit.value!.intent.local).toEqual({ big: "high" });
  expect(q("[data-thinking-value]")!.textContent).toBe("高");
  expect(q("[data-thinking-note]")!.textContent).toBe("只对 build 生效。这个模型还没收录，先用默认档位。");
  q('[data-scope="global"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent).toMatchObject({ local: { big: "inherit" }, global: { big: "high" } });
  expect(q("[data-thinking-note]")!.textContent).toContain("改全局：所有跟随全局设置的路由都会变");
  sw.click(); await flushPromises();
  expect(sw.getAttribute("aria-checked")).toBe("true");
  expect(x.flow.edit.value!.intent.global).toEqual({});
  expect(q("[data-dialog-close]")).not.toBeNull();
});

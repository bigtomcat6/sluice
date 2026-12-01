// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { q } from "./harness";
import { CONVERSION_KEY, conversionDigest } from "../../src/routing/conversion";
import type { StorageLike } from "../../src/targetgroups/storage";
import { defineComponent, h } from "vue";
import { mount } from "@vue/test-utils";
import Routes from "../../src/pages/Routes.vue";
import { decodeConfig } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";

const report = { from_version: 4, converted_at: "2026-11-05T01:00:00Z", dropped_members: { auto: ["c"] }, unused_failover: { build: ["b"] }, merged_schedules: {}, routes: { build: { route: [{ provider: "a" }], attempts: 2 } } };
const mounted: { unmount(): void }[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); localStorage.clear(); });
function routes(storage?: StorageLike) {
  const w: any = configFixture(); w.conversion = report;
  const document = decodeConfig(w);
  const flow: any = { edit: { value: null }, busy: { value: false }, local: { stash: {} }, created: { value: "" }, message: { value: "" }, open: () => false, exit: () => {} };
  const wrapper = mount(defineComponent({ setup: () => () => h(Routes, { document: { ...document, links: [] }, flow, disabled: false, blockedReason: "", canStart: false, storage }) }), { attachTo: globalThis.document.body });
  mounted.push(wrapper);
  return { wrapper, document };
}
const settle = async () => { for (let i = 0; i < 5; i++) { await new Promise(r => setTimeout(r, 0)); await flushPromises(); } };

it("opens the conversion report by itself once per report, and on request after that", async () => {
  const first = routes(); await settle();
  expect(q("[data-conversion-note]")!.textContent).toContain("从第 4 版转换");
  expect(q("[data-conversion-route]")!.textContent).toBe("build：a，最多试 2 个");
  expect(localStorage.getItem(CONVERSION_KEY)).toBe(await conversionDigest(first.document.conversionText!));
  q("[data-conversion-close]")!.click(); await settle();
  expect(q("[data-conversion-note]")).toBeNull();
  expect(document.activeElement).toBe(q("[data-conversion-open]"));
  mounted.pop()!.unmount();
  routes(); await settle();
  expect(q("[data-conversion-note]")).toBeNull();
  q("[data-conversion-open]")!.click(); await settle();
  expect(q("[data-conversion-note]")).not.toBeNull();
});

it("still opens when local storage throws", async () => {
  const broken: StorageLike = { getItem: () => { throw new Error("denied"); }, setItem: () => { throw new Error("denied"); } };
  routes(broken); await settle();
  expect(q("[data-conversion-note]")).not.toBeNull();
});

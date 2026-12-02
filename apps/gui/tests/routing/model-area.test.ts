// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises } from "@vue/test-utils";
import ModelArea from "../../src/components/routing/ModelArea.vue";
import { q, routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); vi.useRealTimers(); });
const DS = { id: "deepseek-v4-pro", name: "DeepSeek V4 Pro", context_limit: 1048576, output_limit: 65536, thinking_levels: ["follow", "off", "high", "max"], thinking_known: true };
async function open(recency?: unknown) {
  const x = routeHarness({ change: w => { w.models.push(DS); w.providers[1].models.push({ model: DS.id }); }, recency });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  return x;
}
const texts = (sel: string) => [...document.querySelectorAll(sel)].map(e => e.textContent?.trim());

it("全部 shows vendor heads; a vendor shows only its models", async () => {
  await open();
  expect(texts("[data-vendor-head]")).toEqual(["DeepSeek", "其他"]);
  q('[data-rail="deepseek"]')!.click(); await flushPromises();
  expect(texts("[data-vendor-head]")).toEqual([]);
  expect([...document.querySelectorAll("[data-model-row]")].map(e => e.getAttribute("data-model-row"))).toEqual([DS.id]);
  q('[data-rail="all"]')!.click(); await flushPromises();
  expect(texts("[data-vendor-head]")).toEqual(["DeepSeek", "其他"]);
});

it("shows TypeSafe AI as the developer of Jev served by OpenCode Zen", async () => {
  const x = routeHarness({ change: w => {
    w.models.push({ id: "jev-1.14", name: "Jev 1.14", context_limit: 64000, output_limit: 64000, thinking_levels: ["follow"], thinking_known: false });
    w.providers.push({ protocol: "system-one", id: "zen", name: "OpenCode Zen", preset: null,
      base_url: "https://opencode.ai/inference/systemone/v1", cache_ttl_seconds: 0,
      auth: { type: "api", has_key: false, key_hint: "" }, models: [{ model: "jev-1.14" }] });
  } });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="model"]')!.click(); await flushPromises();
  q('[data-model-row="jev-1.14"]')!.dispatchEvent(new MouseEvent("mouseenter")); await flushPromises();
  expect(texts('[data-panel="hover"] .ma-dl dd')[0]).toBe("TypeSafe AI");
  expect(texts('[data-panel="hover"] .ma-nm b')).toEqual(["Jev 1.14"]);
  expect(texts('[data-panel="hover"] .ma-pn')).toEqual(["OpenCode Zen"]);
  expect(texts("[data-vendor-head]")).toEqual(["TypeSafe AI", "其他"]);
});

it("hovering another model swaps the panel and leaving returns after 80ms", async () => {
  await open();
  vi.useFakeTimers();
  expect(q('[data-panel="selected"]')!.textContent).toContain("大模型");
  q('[data-model-row="small"]')!.dispatchEvent(new MouseEvent("mouseenter")); await flushPromises();
  expect(q('[data-panel="hover"]')!.textContent).toContain("small");
  expect(q('[data-panel="hover"]')!.textContent).toContain("点左边这一行即可选用；思考强度在选用后设置。");
  expect(q('[data-panel="hover"] [data-thinking-box]')).toBeNull();
  q(".ma-list")!.dispatchEvent(new MouseEvent("mouseleave")); await flushPromises();
  expect(q('[data-panel="hover"]')).not.toBeNull();
  vi.advanceTimersByTime(80); await flushPromises();
  expect(q('[data-panel="hover"]')).toBeNull();
});

it("clicking a row selects it; an incompatible model is reported and blocks 生效", async () => {
  const x = await open();
  q('[data-model-row="small"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.model).toBe("small");
  expect(q('[data-dialog-tab="model"]')!.textContent).toContain("small");
  q(`[data-model-row="${DS.id}"]`)!.click(); await flushPromises();
  expect(x.wrapper.findComponent(ModelArea).emitted("incompatible")!.at(-1)).toEqual([["a"]]);
  expect(q("[data-fit]")!.textContent).toBe("名单里 a 不支持它：在目标区域移出或换掉后才能生效。");
  expect(q("[data-dialog-apply]")!.hasAttribute("disabled")).toBe(true);
  q('[data-model-row="big"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.model).toBeUndefined();
  expect(q("[data-dialog-close]")).not.toBeNull();
});

it("the selected panel lists providers by recency and marks the list", async () => {
  await open({ oldest_record_at: "2026-10-01T00:00:00Z", truncated: false, items: [{ model: "big", provider: "b", last_used_at: new Date(Date.now() - 5 * 60000).toISOString() }] });
  const rows = [...document.querySelectorAll('[data-panel="selected"] .ma-prov')].map(r => [...r.querySelectorAll(".ma-pn,.ma-in,.ma-used")].map(e => e.textContent).join("|"));
  expect(rows).toEqual(["b|5 分钟前用过", "a|在名单里|没有使用记录"]);
});

it("an uncatalogued model says so", async () => {
  await open();
  expect(q('[data-panel="selected"]')!.textContent).toContain("这个模型还没收录");
});

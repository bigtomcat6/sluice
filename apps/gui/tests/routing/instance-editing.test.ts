// @vitest-environment jsdom
// Instance editing surfaces on the merged main: independent provider-model
// specs, explicit min/max spec_mode (never allocation mode), conversion drafts
// and instance-distinct actual order. Main's allocation editor/tree must keep
// its own mode and behavior.
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import ActualOrder from "../../src/components/routing/ActualOrder.vue";
import GroupEditor from "../../src/components/routing/GroupEditor.vue";
import { buildConfigPut, decodeConfig, MAX_INSTANCE_LIMIT, type ConfigDocument, type ConfigProvider, type PolicyGroup } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";
import { mountProviderSetup } from "../provider-setup-host";
import { q, routeHarness } from "./harness";

const mounted: { unmount(): void }[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const sub = <T extends { unmount(): void }>(w: T) => { mounted.push(w as unknown as { unmount(): void }); return w; };

function instanceDoc() {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true } };
  raw.providers.push({ protocol: "openai-chat", id: "eco", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "big", spec: { context_limit: 60000, output_limit: 6000, tools: false } }] });
  return decodeConfig(raw);
}

it("edits a concrete provider-model spec with numeric bounds and materializes it on first input", async () => {
  const document = reactive(decodeConfig(configFixture())), provider = document.providers[0]!;
  const w = sub(mountProviderSetup(document, { providerId: "a" }).wrapper);
  await flushPromises();
  const spec = w.get('[data-model-spec="big"]');
  expect(spec.get("summary").text()).toContain("未实体化 · 显示当前生效");
  const context = spec.get("[data-spec-context]");
  expect(context.attributes("max")).toBe(String(MAX_INSTANCE_LIMIT));
  expect((context.element as HTMLInputElement).value).toBe("200000");
  await context.setValue("180000");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 180000, output_limit: 20000, tools: true });
  await spec.get("[data-spec-output]").setValue("300000");
  expect(w.get('[data-spec-error="big"]').text()).toContain("输出不能超过上下文");
  expect(provider.models[0]!.spec!.output_limit).toBe(20000);
  await spec.get("[data-spec-context]").setValue("300000");
  await spec.get("[data-spec-output]").setValue("250000");
  await spec.get("[data-spec-images]").setValue("on");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 300000, output_limit: 250000, tools: true, images: true });
  expect(w.get("[data-spec-images-note]").text()).toContain("图片输入默认跟随上游模型列表");
  const next = JSON.parse(JSON.stringify(document)); next.providers[0] = JSON.parse(JSON.stringify(provider)) as ConfigProvider;
  const put = buildConfigPut(document, next);
  expect(put.router_version).toBe(7);
  expect(put.providers[0]!.models[0]!.spec).toEqual({ context_limit: 300000, output_limit: 250000, tools: true, images: true });
});

it("edits an optional instance input limit without inferring it from context", async () => {
  const document = reactive(decodeConfig(configFixture())), provider = document.providers[0]!;
  const w = sub(mountProviderSetup(document, { providerId: "a" }).wrapper);
  await flushPromises();
  const spec = w.get('[data-model-spec="big"]');
  const input = spec.get("[data-spec-input]");
  expect((input.element as HTMLInputElement).value).toBe("");
  expect(input.attributes("placeholder")).toContain("未声明");
  // A context edit alone never invents an input cap.
  await spec.get("[data-spec-context]").setValue("180000");
  expect(provider.models[0]!.spec).not.toHaveProperty("input_limit");
  // Typing an input cap materializes the effective context/output and capabilities.
  await input.setValue("90000");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 180000, output_limit: 20000, tools: true, input_limit: 90000 });
  // It can never exceed the instance context, in either edit direction.
  await input.setValue("190000");
  expect(w.get('[data-spec-error="big"]').text()).toContain("输入不能超过上下文");
  expect(provider.models[0]!.spec!.input_limit).toBe(90000);
  await spec.get("[data-spec-context]").setValue("80000");
  expect(w.get('[data-spec-error="big"]').text()).toContain("输入不能超过上下文");
  expect(provider.models[0]!.spec!.context_limit).toBe(180000);
  // Clearing the optional cap keeps the materialized required limits.
  await input.setValue("");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 180000, output_limit: 20000, tools: true });
  expect(provider.models[0]!.spec).not.toHaveProperty("input_limit");
  // A saved cap round-trips through the draft and PUT.
  await input.setValue("120000");
  const next = JSON.parse(JSON.stringify(document)); next.providers[0] = JSON.parse(JSON.stringify(provider)) as ConfigProvider;
  expect(buildConfigPut(document, next).providers[0]!.models[0]!.spec).toEqual({ context_limit: 180000, output_limit: 20000, tools: true, input_limit: 120000 });
});

function editor(group: PolicyGroup, doc: ConfigDocument = instanceDoc()) {
  const w = sub(mount(GroupEditor, { props: { group, document: doc, disabled: false }, attachTo: document.body }));
  return w;
}
const last = (w: any) => w.emitted("update:group")!.at(-1)![0] as PolicyGroup;

it("edits same-model instances in one group, shows their specs and keeps the order", async () => {
  const group: PolicyGroup = { id: "mix", name: "混合", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "eco", model: "big" }] };
  const w = editor(structuredClone(group));
  expect(w.findAll("[data-member]").map(r => r.attributes("data-member"))).toEqual(["provider:a/big", "provider:eco/big"]);
  expect(w.get('[data-member="provider:a/big"] [data-member-spec]').text()).toContain("独立规格");
  const mode = w.get("[data-group-mode]");
  expect(mode.get('[data-segment-value="min"]').attributes("aria-pressed")).toBe("true");
  expect(w.get('[data-member="provider:eco/big"] [data-member-spec]').text()).toContain("上下文 59K / 输出 6K");
  await w.get('[data-member="provider:a/big"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  expect(last(w)).toMatchObject({ spec_mode: "min", members: [{ provider: "eco", model: "big" }, { provider: "a", model: "big" }] });
  await w.setProps({ group: last(w) });
  await w.get('[data-group-mode] [data-segment-value="max"]').trigger("click");
  expect((last(w) as { spec_mode?: string }).spec_mode).toBe("max");
  await w.setProps({ group: last(w) });
  expect(w.get("[data-group-mode-note]").text()).toContain("可选范围");
  await w.get("[data-open-member-picker]").trigger("click");
  expect(w.findAll("[data-member-add]").map(b => b.attributes("data-member-add"))).toContain("provider:b/small");
});

it("prepares a legacy group conversion on reorder and requires a concrete model per member", async () => {
  const group: PolicyGroup = { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }, { provider: "eco" }] };
  const w = editor(structuredClone(group));
  expect(w.get("[data-group-mode] [data-segment-value='legacy']").attributes("aria-pressed")).toBe("true");
  await w.get('[data-member="provider:a"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  const converted = last(w);
  expect(converted).toMatchObject({ spec_mode: "min", members: [{ provider: "eco" }, { provider: "a" }] });
  await w.setProps({ group: converted });
  expect(w.get("[data-group-pending]").text()).toContain("没有选择具体模型");
  const first = w.findAll("[data-member-model]")[0]!;
  await first.setValue("big");
  expect((last(w) as any).members).toEqual([{ provider: "eco", model: "big" }, { provider: "a" }]);
});

it("shows instance specs and hides pin controls in the target area", async () => {
  const x = routeHarness({ change: w => { w.router_version = 7; w.links[0].spec_mode = "min"; w.links[0].route = [{ provider: "a", model: "big" }, { provider: "b", model: "small" }]; w.providers[0].models[0].spec = { context_limit: 100000, output_limit: 10000, tools: true }; } });
  mounted.push(x.wrapper); await flushPromises();
  const s = structuredClone(x.state.value.snapshot!);
  s.selections[0]!.routing = { plan: [], attempts: 2, pin: { provider: "a", pinned_at: "2026-11-05T01:00:00Z", expires_at: null }, primary: { provider: "a", by: "pin" }, unavailable: [], next_change: null, schedule_errors: [] };
  x.state.value = { ...x.state.value, snapshot: s }; await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  expect([...document.querySelectorAll("[data-list-row]")].map(e => e.getAttribute("data-list-row"))).toEqual(["a/big", "b/small"]);
  expect(q('[data-list-row="a/big"] [data-instance-spec]')!.textContent).toContain("独立规格");
  expect(q('[data-list-row="b/small"] [data-instance-spec]')!.textContent).toContain("未实体化 · 当前生效");
  expect(q("[data-temp-switch]")).toBeNull(); expect(q("[data-restore-order]")).toBeNull();
  expect(q("[data-instance-note]")!.textContent).toContain("移到前面");
  expect(q("[data-target-now]")!.textContent).not.toContain("置顶");
  expect(q("[data-trial-note]")!.textContent).toContain("UTF-8 字节数 + 1024");
  const mode = q("[data-route-mode]") as HTMLSelectElement;
  expect(mode.value).toBe("min");
  mode.value = "max"; mode.dispatchEvent(new Event("change")); await flushPromises();
  expect(x.flow.edit.value!.intent.spec_mode).toBe("max");
  expect(x.flow.changes.value!.items).toContain("聚合模式 min → max");
  expect(q("[data-mode-note]")!.textContent).toContain("可选范围");
});

it("converts a legacy target list on reorder and blocks saving until every model is chosen", async () => {
  const x = routeHarness({ change: w => { w.links[0].route = [{ provider: "a" }, { provider: "b" }]; } });
  mounted.push(x.wrapper); await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  q('[data-list-row="a"] [data-down]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.spec_mode).toBe("min");
  expect([...document.querySelectorAll("[data-list-row]")].map(e => e.getAttribute("data-list-row"))).toEqual(["b", "a"]);
  expect(q('[data-list-row="b"] [data-pick-model]')).not.toBeNull();
  expect(q('[data-list-row="b"] [data-bad-text]')!.textContent).toContain("还没选具体模型");
  expect(q("[data-dialog-apply]")!.hasAttribute("disabled")).toBe(true);
  const pick = q('[data-list-row="b"] [data-pick-model]') as HTMLSelectElement;
  pick.value = "big"; pick.dispatchEvent(new Event("change")); await flushPromises();
  expect(q('[data-list-row="b"] [data-bad-text]')).toBeNull();
  expect(q('[data-list-row="a"] [data-bad-text]')!.textContent).toContain("还没选具体模型");
});

function actualOrder(link: any, doc: any, pin: string | null = null) {
  const preview = { route: { spec_mode: "min", order: [{ provider: "a", model: "big", source: [{ kind: "route", index: 0 }] }, { provider: "a", model: "small", source: [{ kind: "route", index: 1 }] }], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [] } };
  const calls: any[] = [];
  const w = sub(mount(ActualOrder, { props: { flow: { preview: (req: any) => { calls.push(req); return Promise.resolve(preview) as any; } }, doc, routeId: "build", link, pin, debounce: 0, clock: () => new Date(2026, 10, 5, 10, 0) } }));
  return { w, calls };
}
const settle = async () => { await new Promise(r => setTimeout(r, 0)); await flushPromises(); };

it("saves an instance route without pinning or deleting the saved legacy pin", async () => {
  const x = routeHarness({ change: w => { w.router_version = 7; w.links[0].spec_mode = "min"; w.links[0].route = [{ provider: "a", model: "big" }]; } });
  mounted.push(x.wrapper); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(true);
  x.flow.edit.value!.intent.route = [{ provider: "b", model: "small" }];
  await flushPromises();
  expect(x.flow.changes.value!.block).toBe("");
  await x.flow.apply(); await flushPromises();
  const writes = x.calls.filter(c => c.method !== "GET").map(c => [c.method, c.url.replace(/^.*\/api\/v3\//, "")]);
  expect(writes).toEqual([["PUT", "config"]]);
  const put = JSON.parse(x.calls.find(c => c.method === "PUT")!.body!);
  expect(put.router_version).toBe(7);
  expect(put.links[0]).toMatchObject({ spec_mode: "min", route: [{ provider: "b", model: "small" }] });
});

it("numbers same-provider models as separate instance rows and never claims pin or capacity filtering", async () => {
  const doc = instanceDoc();
  const link = { id: "build", models: ["big", "small"], model: "big", spec_mode: "min" as const, route: [{ provider: "a", model: "big" }, { provider: "a", model: "small" }], attempts: 2 };
  const { w, calls } = actualOrder(link, doc, "a");
  await settle();
  expect(calls[0].draft.links[0].spec_mode).toBe("min");
  expect(calls[0].subject).toEqual({ route: "build" });
  const rows = w.findAll("[data-order-item]").map(r => r.attributes("data-order-item"));
  expect(rows).toEqual(["a/big", "a/small"]);
  expect(w.findAll(".ao-n").map(n => n.text())).toEqual(["1", "2"]);
  expect(w.find("[data-order-static]").text()).toContain("声明顺序");
  expect(w.text()).not.toContain("手动置顶");
  const names = w.findAll(".ao-name").map(n => n.text()).join(" ");
  expect(names).toContain("大模型"); expect(names).toContain("small");
});

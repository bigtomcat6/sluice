// @vitest-environment jsdom
// Capability overrides, imported directory snapshots and effective-capability
// precedence are one wire contract shared with Core. No network or real config.
import { expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import ModelForm from "../src/components/ModelForm.vue";
import { buildConfigPut, configIssues, decodeConfig, effectiveCapabilities, resolveCapabilities, type ConfigDocument } from "../src/control/config-client";
import { importDocument, type CatalogItem } from "../src/control/model-catalog-client";
import type { Snapshot } from "../src/control/api/schema";
import { configFixture } from "./config-fixture";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { mountProviderSetup } from "./provider-setup-host";

const item = (upstream: string): CatalogItem => ({ upstream_id: upstream, suggested_id: "new", importable: true, conflict: false, ambiguous: false, name: null, context_limit: null, output_limit: null, declared_capabilities: { tools: true, vision: true, reasoning: null }, source_metadata: {}, list_price: null });

function v7() {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.models[0].capabilities = { tools: false, images: null };
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true, images: false, reasoning: null }, declared_capabilities: { tools: true, images: false, reasoning: null } };
  return raw;
}

function capabilitySnapshot(): Snapshot {
  const snapshot = hotSnapshotFixture();
  snapshot.providers = [{ ...snapshot.providers[0]!, id: "a", models: [{ id: "big", upstream: "big-upstream", context_limit: 200000, output_limit: 20000, capabilities: {
    tools: true, images: true, reasoning: true, image_upstream: null, input_modalities: null, output_modalities: null,
  } }] }];
  return snapshot;
}

it("strictly decodes and roundtrips capability overrides, snapshots and spec reasoning", () => {
  const base = decodeConfig(v7());
  expect(base.models[0]!.capabilities).toEqual({ tools: false, images: null });
  expect(base.providers[0]!.models[0]!.declared_capabilities).toEqual({ tools: true, images: false, reasoning: null });
  expect(base.providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true, images: false, reasoning: null });
  const put = buildConfigPut(base, base);
  expect(put.models[0]!.capabilities).toEqual({ tools: false, images: null });
  expect(put.providers[0]!.models[0]!.declared_capabilities).toEqual({ tools: true, images: false, reasoning: null });
  expect(put.providers[0]!.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true, images: false, reasoning: null });
  // An omitted object preserves the older saved value instead of inventing it.
  const legacy = decodeConfig(configFixture());
  expect(buildConfigPut(legacy, legacy).models[0]).not.toHaveProperty("capabilities");
  expect(buildConfigPut(legacy, legacy).providers[0]!.models[0]).not.toHaveProperty("declared_capabilities");
  // Core omits nil members, so an all-inherit object may arrive as {}.
  const empty = v7(); empty.models[0].capabilities = {}; empty.providers[0].models[0].declared_capabilities = {};
  const decodedEmpty = decodeConfig(empty);
  expect(decodedEmpty.models[0]!.capabilities).toEqual({});
  expect(buildConfigPut(decodedEmpty, decodedEmpty).models[0]!.capabilities).toEqual({});
});

it("rejects malformed capability decoders instead of guessing", () => {
  const cases: ((x: any) => void)[] = [
    x => x.models[0].capabilities = { tools: "yes" },
    x => x.models[0].capabilities = { audio: true },
    x => x.models[0].capabilities = [],
    x => x.models[0].capabilities = { tools: 1 },
    x => x.providers[0].models[0].spec.reasoning = "yes",
    x => x.providers[0].models[0].spec.reasoning = 0,
    x => x.providers[0].models[0].declared_capabilities = { vision: true },
    x => x.providers[0].models[0].declared_capabilities = { images: "no" },
  ];
  for (const change of cases) { const raw = v7(); change(raw); expect(() => decodeConfig(raw)).toThrow("配置数据无效"); }
  // A draft object is validated before it can reach the wire.
  const base = decodeConfig(configFixture()), draft = structuredClone(base);
  draft.models[0]!.capabilities = { tools: "no" } as any;
  expect(configIssues(draft).join()).toContain("能力覆盖无效");
  expect(() => buildConfigPut(base, draft)).toThrow("配置数据无效");
});

it("import writes vision to the images snapshot and never overwrites saved values", () => {
  const base = decodeConfig(configFixture());
  const first = importDocument(base, "a", [{ item: item("big-upstream"), id: "big", context: 999999, output: 99999 }]);
  const mapping = first.providers[0]!.models.find(m => m.model === "big")!;
  expect(mapping.declared_capabilities).toEqual({ tools: true, images: true, reasoning: null });
  expect(first.models.find(m => m.id === "big")).toMatchObject({ context_limit: 200000, output_limit: 20000 });
  expect(first.models.find(m => m.id === "big")).not.toHaveProperty("capabilities");
  // A saved snapshot (including explicit nulls) wins on every later import.
  const saved: ConfigDocument = JSON.parse(JSON.stringify(first));
  saved.providers[0]!.models.find(m => m.model === "big")!.declared_capabilities = { tools: null, images: false, reasoning: null };
  saved.models.find(m => m.id === "big")!.capabilities = { tools: false };
  const again = importDocument(saved, "a", [{ item: { ...item("big-upstream"), declared_capabilities: { tools: true, vision: true, reasoning: true } }, id: "big", context: 999999, output: 99999 }]);
  expect(again.providers[0]!.models.find(m => m.model === "big")!.declared_capabilities).toEqual({ tools: null, images: false, reasoning: null });
  expect(again.models.find(m => m.id === "big")!.capabilities).toEqual({ tools: false });
});

it("evaluates global false, explicit instance, global true, snapshot and defaults in order", () => {
  const doc = decodeConfig(v7());
  const a = doc.providers[0]!;
  // Global false closes even an explicit spec true.
  expect(effectiveCapabilities(doc, "a", "big")).toEqual({ tools: false, images: false, reasoning: false });
  // Global true cannot override an explicit instance false, and older specs
  // without tools/images mean false; reasoning with no spec answer follows global.
  doc.models[0]!.capabilities = { tools: true, images: true, reasoning: true };
  a.models[0]!.spec = { context_limit: 100000, output_limit: 10000, tools: false };
  expect(effectiveCapabilities(doc, "a", "big")).toEqual({ tools: false, images: true, reasoning: true });
  // Legacy spec without tools/images means false, not inherit.
  expect(resolveCapabilities({ tools: true }, { context_limit: 1, output_limit: 1 }, { tools: true, images: true })).toEqual({ tools: false, images: true, reasoning: false });
  // Snapshot then defaults when no override is present.
  expect(resolveCapabilities(undefined, undefined, { tools: false, images: true, reasoning: null })).toEqual({ tools: false, images: true, reasoning: false });
  expect(resolveCapabilities(undefined, undefined, { tools: null, images: null, reasoning: null })).toEqual({ tools: true, images: false, reasoning: false });
  // The refreshed upstream image declaration sits below user/global answers and
  // above the older imported snapshot. Unknown falls through to the snapshot.
  expect(resolveCapabilities(undefined, undefined, { images: false }, true)).toMatchObject({ images: true });
  expect(resolveCapabilities({ images: true }, undefined, { images: false }, false)).toMatchObject({ images: true });
  expect(resolveCapabilities(undefined, { context_limit: 1, output_limit: 1, images: false }, { images: true }, true)).toMatchObject({ images: false });
  expect(resolveCapabilities(undefined, undefined, { images: true }, null)).toMatchObject({ images: true });
});

it("ModelForm edits one override while carrying the others and explains the closed controls", async () => {
  const model = reactive({ id: "big", context_limit: 1000, output_limit: 100, capabilities: { tools: true as boolean | null, images: null, reasoning: false as boolean | null } });
  const w = mount(ModelForm, { props: { model, existing: true } });
  const select = (key: string) => w.get(`[data-capability="${key}"]`).element as HTMLSelectElement;
  expect(select("tools").value).toBe("on");
  expect(select("images").value).toBe("inherit");
  expect(select("reasoning").value).toBe("off");
  await w.get('[data-capability="images"]').setValue("off");
  expect(model.capabilities).toEqual({ tools: true, images: false, reasoning: false });
  await w.get('[data-capability="reasoning"]').setValue("inherit");
  expect(model.capabilities).toEqual({ tools: true, images: false, reasoning: null });
  expect(w.get("[data-text-capability]").text()).toContain("文本输入始终开启，没有开关");
  expect(w.text()).toContain("能力声明受实际路由支持限制；严格实例暂不支持图片");
  expect(w.text()).toContain("全局关闭会关闭所有实例");
  expect(w.text()).toContain("全局开启不能覆盖实例的明确不支持");
  // Text is fixed, not a fourth capability control.
  expect(w.find('[data-capability="text"]').exists()).toBe(false);
});

it("materializes a first instance spec from the effective answer without freezing images", async () => {
  const document = reactive(decodeConfig(configFixture()));
  document.providers[0]!.models[0]!.declared_capabilities = { tools: false, images: true, reasoning: null };
  const { wrapper: w } = mountProviderSetup(document, { providerId: "a" });
  await flushPromises();
  const provider = document.providers[0]!;
  const wire = () => provider.models[0]!;
  const global = document.models.find(m => m.id === "big");
  const before = resolveCapabilities(global?.capabilities, wire().spec, wire().declared_capabilities);
  expect(before).toEqual({ tools: false, images: true, reasoning: false });
  const spec = w.get('[data-model-spec="big"]');
  expect((spec.get("[data-spec-tools]").element as HTMLInputElement).checked).toBe(false);
  expect((spec.get("[data-spec-images]").element as HTMLSelectElement).value).toBe("inherit");
  // Inherit on a legacy wire already is the saved state, so it must not create a spec.
  await spec.get("[data-spec-reasoning]").setValue("inherit");
  expect(wire().spec).toBeUndefined();
  await spec.get("[data-spec-reasoning]").setValue("on");
  // Images stay unset: the catalog snapshot cannot become a manual value when
  // another field first materializes the spec.
  expect(wire().spec).toEqual({ context_limit: 200000, output_limit: 20000, tools: false, reasoning: true });
  const current = wire().spec;
  expect(current && "images" in current).toBe(false);
});

it("does not carry a global image override into a newly materialized spec", async () => {
  const document = reactive(decodeConfig(configFixture()));
  document.models[0]!.capabilities = { tools: false, images: true };
  document.providers[0]!.models[0]!.declared_capabilities = { tools: true, images: false, reasoning: null };
  const { wrapper: w } = mountProviderSetup(document, { providerId: "a" });
  await flushPromises();
  const provider = document.providers[0]!;
  const wire = () => provider.models[0]!;
  const spec = w.get('[data-model-spec="big"]');
  await spec.get("[data-spec-context]").setValue("150000");
  // The global answer still resolves at runtime; it is not frozen into the
  // instance's manual images member.
  expect(wire().spec).toEqual({ context_limit: 150000, output_limit: 20000, tools: false });
  const current = wire().spec;
  expect(current && "images" in current).toBe(false);
});

it("ProviderSetup edits tri-state images without freezing a first materialization", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const { wrapper: w } = mountProviderSetup(document, { providerId: "a" });
  await flushPromises();
  const provider = document.providers[0]!;
  const wire = () => provider.models[0]!;
  const spec = w.get('[data-model-spec="big"]');
  const images = spec.get("[data-spec-images]").element as HTMLSelectElement;
  expect(images.value).toBe("inherit");
  // Materializing another field from a fresh wire leaves images following the
  // upstream answer instead of freezing the current default.
  await spec.get("[data-spec-context]").setValue("150000");
  expect(wire().spec).not.toHaveProperty("images");
  await spec.get("[data-spec-images]").setValue("off");
  expect(wire().spec?.images).toBe(false);
  await spec.get("[data-spec-images]").setValue("inherit");
  expect(wire().spec?.images).toBeNull();
});

it("ProviderSetup shows same-version snapshot effective flags and unknown otherwise", async () => {
  const document = reactive(decodeConfig(v7()));
  document.models[0]!.capabilities = { reasoning: true };
  document.providers[0]!.models[0]!.spec = { context_limit: 100000, output_limit: 10000, tools: true, images: true };
  document.providers[0]!.models[0]!.declared_capabilities = { tools: true, images: false, reasoning: null };
  const { wrapper: w } = mountProviderSetup(document, { providerId: "a", snapshot: capabilitySnapshot() });
  await flushPromises();
  const provider = document.providers[0]!;
  const spec = w.get('[data-model-spec="big"]');
  expect(spec.get("[data-spec-reasoning]").element).toMatchObject({ value: "inherit" });
  expect(spec.get("[data-spec-effective]").text()).toContain("目录快照：工具 开 · 图片 关 · 推理 未知");
  expect(spec.get("[data-spec-effective]").text()).toContain("当前生效：工具 开 · 图片 开 · 推理 开");
  await spec.get("[data-spec-reasoning]").setValue("off");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true, images: true, reasoning: false });
  await spec.get("[data-spec-reasoning]").setValue("inherit");
  expect(provider.models[0]!.spec).toEqual({ context_limit: 100000, output_limit: 10000, tools: true, images: true, reasoning: null });
  expect(spec.get("[data-spec-images-note]").text()).toContain("图片输入默认跟随上游模型列表");
  expect(spec.get("[data-spec-images-note]").text()).not.toContain("当前网关仅支持文本");
  // Without the current snapshot the same draft shows unknown, never a static
  // recomputation labelled current.
  const unknown = mountProviderSetup(document, { providerId: "a" }).wrapper;
  await flushPromises();
  expect(unknown.get("[data-model-spec='big'] [data-spec-effective]").text()).toContain("当前生效：未知（当前 Core 快照未提供）");
});

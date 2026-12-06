// @vitest-environment jsdom
// System One decision models have no output limit. The GUI keeps the ordinary
// context/output wire invariant by writing output_limit = context_limit, hides
// the meaningless output editor for decision-only models, and keeps Chat forms
// untouched.
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { reactive } from "vue";
import ConfigEditor from "../src/components/ConfigEditor.vue";
import ModelForm from "../src/components/ModelForm.vue";
import ModelImportDrawer from "../src/components/ModelImportDrawer.vue";
import ProviderModelSpec from "../src/components/ProviderModelSpec.vue";
import ProviderSetup from "../src/components/ProviderSetup.vue";
import { buildConfigPut, configIssues, decodeConfig, systemOneOnlyModel, type ConfigDocument } from "../src/control/config-client";
import { buildImportDraft, importDocument, type CatalogItem } from "../src/control/model-catalog-client";
import { SYSTEM_ONE_VENDORS } from "../src/models/system-one";
import { configFixture } from "./config-fixture";
import { mountProviderSetup } from "./provider-setup-host";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); document.body.replaceChildren(); vi.useRealTimers(); });

function newProviderSetup(fetchCalls: string[] = []) {
  const base = decodeConfig(configFixture());
  const document = reactive(JSON.parse(JSON.stringify(base))) as ConfigDocument;
  const wrapper = mount(ProviderSetup, {
    props: {
      document, base, existing: false, busy: false, available: true,
      fetch: async (url: string) => { fetchCalls.push(url); throw new Error("unexpected discovery"); },
    } as any,
  });
  wrappers.push(wrapper);
  return { wrapper, document, base };
}

function systemOneRaw(options: { baseUrl?: string; models?: string[] } = {}) {
  const models = options.models ?? [];
  return {
    router_version: 6, revision: "a".repeat(64),
    models: models.map(id => ({ id, context_limit: 200000, output_limit: 20000, thinking_levels: ["follow", "off"], thinking_known: false })),
    providers: [{
      protocol: "system-one", id: "sys", name: "System One 决策", preset: null,
      base_url: options.baseUrl ?? "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
      auth: { type: "api", has_key: true, key_hint: "abcd" },
      models: models.map(model => ({ model, upstream: `wire-${model}` })),
    }],
    links: [] as any[], schedules: [] as any[], groups: [] as any[], presets: [] as any[], max_concurrent_requests: 32,
  };
}

function systemOneDocument(options: { baseUrl?: string; models?: string[] } = {}): ConfigDocument {
  return decodeConfig(systemOneRaw(options));
}

it("lists the requested System One vendor quick fills and marks only TypeSafe/Zen verified", () => {
  const vendor = (key: string) => SYSTEM_ONE_VENDORS.find(item => item.key === key)!;
  expect(vendor("typesafe")).toMatchObject({ base_url: "https://api.typesafe.ai/v1", verified: true, models: [{ upstream: "jev-latest" }, { upstream: "jev-preview" }] });
  expect(vendor("opencode-zen")).toMatchObject({
    base_url: "https://opencode.ai/inference/systemone/v1", verified: true,
    models: [
      { upstream: "jev-1.14", context_limit: 64000 }, { upstream: "jev-1.13", context_limit: 64000 }, { upstream: "jev-1.13-free", context_limit: 64000 },
      { upstream: "gemini-decision-1", context_limit: 262144 }, { upstream: "gpt-6-luna-decision", context_limit: 1050000 },
    ],
  });
  expect(vendor("vercel")).toMatchObject({ base_url: "https://ai-gateway.vercel.sh/typesafe/v1", verified: false, models: [{ upstream: "typesafe-ai/jev" }] });
  expect(vendor("bailian-beijing")).toMatchObject({ base_url: "https://<WorkspaceId>.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", verified: false, models: [{ upstream: "decision-model-preview" }] });
  expect(vendor("bailian-singapore")).toMatchObject({ base_url: "https://<WorkspaceId>.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1", verified: false, models: [{ upstream: "decision-model-preview" }] });
  expect(vendor("bailian-token-plan")).toMatchObject({ base_url: "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1", verified: false, models: [{ upstream: "decision-model-preview" }] });
  expect(vendor("qianwen")).toMatchObject({ base_url: "https://maas.qianwenaiapi.com/compatible-mode/v1", verified: false, models: [{ upstream: "decision-model-preview" }] });
  expect(SYSTEM_ONE_VENDORS.filter(item => item.verified).map(item => item.key)).toEqual(["typesafe", "opencode-zen"]);
});

it("quick-fills the OpenCode Zen base and saves jev-1.13 output_limit as its 64000 context", async () => {
  const fetchCalls: string[] = [];
  const x = newProviderSetup(fetchCalls);
  await x.wrapper.get('[data-provider-tile="protocol:system-one"]').trigger("click");
  await flushPromises();
  const provider = x.document.providers.at(-1)!;
  expect(provider).toMatchObject({ protocol: "system-one", preset: null });
  expect(provider.base_url).toBe("");
  expect(provider.models).toEqual([]);

  await x.wrapper.get("[data-system-one-vendor]").setValue("opencode-zen");
  await flushPromises();
  expect(provider.preset).toBeNull();
  expect(provider.base_url).toBe("https://opencode.ai/inference/systemone/v1");
  // Selecting a vendor only suggests models; it never creates or discovers any.
  expect(provider.models).toEqual([]);
  expect(fetchCalls).toEqual([]);

  await x.wrapper.get('[data-system-one-suggestion="jev-1.13"]').trigger("click");
  await flushPromises();
  expect(provider.models.map(model => model.model)).toEqual(["jev-1.13"]);
  expect(x.wrapper.find('[data-row-output]').exists()).toBe(false);
  expect(x.wrapper.get("[data-system-one-output-note]").text()).toContain("决策模型没有输出上限");

  const put = buildConfigPut(x.base, x.document, { [provider.id]: { type: "api", key: "SYNTHETIC_KEY" } });
  expect(put.providers.at(-1)).toMatchObject({
    protocol: "system-one", preset: null, base_url: "https://opencode.ai/inference/systemone/v1",
  });
  expect(put.models.find(model => model.id === "jev-1.13")).toMatchObject({ context_limit: 64000, output_limit: 64000 });
});

function providerEditor(base: ConfigDocument, id: string) {
  const wrapper = mount(ConfigEditor, {
    props: { session: { kind: "provider", id, deleting: false, base }, busy: false, available: true, message: "" } as any,
  });
  wrappers.push(wrapper);
  return wrapper;
}

function chatDocument(): ConfigDocument {
  return decodeConfig({
    router_version: 6, revision: "a".repeat(64),
    models: [{ id: "big", context_limit: 200000, output_limit: 20000, thinking_levels: ["follow", "off"], thinking_known: false }],
    providers: [{
      protocol: "openai-chat", id: "chat", name: "Chat", preset: null, base_url: "https://chat.invalid/v1", cache_ttl_seconds: 300,
      auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "big", upstream: "wire-big" }],
    }],
    links: [] as any[], schedules: [] as any[], groups: [] as any[], presets: [] as any[], max_concurrent_requests: 32,
  });
}

it("does not rewrite saved limits on open and normalizes only the final System One save", async () => {
  const exclusiveBase = systemOneDocument({ models: ["decision"] });
  exclusiveBase.models.push({ id: "other", context_limit: 64000, output_limit: 8000 });
  const primary = exclusiveBase.providers[0]!;
  primary.models[0]!.spec = { context_limit: 32000, output_limit: 4000, tools: false };
  exclusiveBase.providers.push({ ...primary, id: "other-sys", models: [
    { model: "other" }, { model: "decision", spec: { context_limit: 48000, output_limit: 6000, tools: false } },
  ] });
  const exclusive = reactive(JSON.parse(JSON.stringify(exclusiveBase))) as ConfigDocument;
  const exclusiveWrapper = mountProviderSetup(exclusive, { providerId: "sys", base: exclusiveBase });
  wrappers.push(exclusiveWrapper.wrapper);
  await flushPromises();
  // Opening the provider form must not rewrite the saved model's output.
  expect(exclusive.models[0]!.output_limit).toBe(20000);

  const editor = providerEditor(exclusiveBase, "sys");
  await editor.get("form").trigger("submit");
  expect(editor.emitted("save")).toHaveLength(1);
  const saved = editor.emitted("save")![0]![0] as ConfigDocument;
  expect(saved.models[0]).toMatchObject({ context_limit: 200000, output_limit: 200000 });
  expect(saved.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 32000, output_limit: 32000 });
  expect(saved.models[1]!.output_limit).toBe(8000);
  expect(saved.providers[1]!.models).toEqual(exclusiveBase.providers[1]!.models);
  expect(exclusiveBase.models[0]!.output_limit).toBe(20000);

  const sharedRaw: any = systemOneRaw({ models: ["shared"] });
  sharedRaw.providers.push({
    protocol: "openai-chat", id: "chat", preset: null, base_url: "https://chat.invalid/v1", cache_ttl_seconds: 300,
    auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "shared" }],
  });
  const sharedBase = decodeConfig(sharedRaw);
  const shared = reactive(JSON.parse(JSON.stringify(sharedBase))) as ConfigDocument;
  const sharedWrapper = mountProviderSetup(shared, { providerId: "sys", base: sharedBase });
  wrappers.push(sharedWrapper.wrapper);
  await flushPromises();
  expect(shared.models[0]!.output_limit).toBe(20000);
  const sharedEditor = providerEditor(sharedBase, "sys");
  await sharedEditor.get("form").trigger("submit");
  const sharedSaved = sharedEditor.emitted("save")![0]![0] as ConfigDocument;
  expect(sharedSaved.models[0]).toMatchObject({ context_limit: 200000, output_limit: 20000 });
});

it("normalizes by the final protocol across both switch directions", async () => {
  const fromSystemOne = systemOneDocument({ models: ["big"] });
  const toChat = providerEditor(fromSystemOne, "sys");
  await toChat.get('select[name="protocol"]').setValue("openai-chat");
  await toChat.get("form").trigger("submit");
  const chatSaved = toChat.emitted("save")![0]![0] as ConfigDocument;
  expect(chatSaved.providers[0]).toMatchObject({ protocol: "openai-chat" });
  expect(chatSaved.models[0]).toMatchObject({ context_limit: 200000, output_limit: 20000 });

  const fromChat = chatDocument();
  const toSystemOne = providerEditor(fromChat, "chat");
  await toSystemOne.get('select[name="protocol"]').setValue("system-one");
  await toSystemOne.get("[data-spec-context]").setValue("16000");
  await toSystemOne.get("form").trigger("submit");
  const systemSaved = toSystemOne.emitted("save")![0]![0] as ConfigDocument;
  expect(systemSaved.providers[0]).toMatchObject({ protocol: "system-one" });
  expect(systemSaved.models[0]).toMatchObject({ context_limit: 200000, output_limit: 200000 });
  expect(systemSaved.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 16000, output_limit: 16000 });
});

it("retains independent instance output across Chat → System One → Chat and saves the edits", async () => {
  const base = chatDocument();
  base.providers[0]!.models[0]!.spec = { context_limit: 80000, output_limit: 8000, input_limit: 32000, tools: false };
  const editor = providerEditor(base, "chat");
  const protocol = editor.get('select[name="protocol"]');
  await protocol.setValue("system-one");
  expect(editor.find("[data-spec-output]").exists()).toBe(false);
  await editor.get("[data-spec-context]").setValue("64000");
  await editor.get("[data-spec-input]").setValue("48000");
  await editor.get("[data-spec-reasoning]").setValue("on");
  await protocol.setValue("openai-chat");
  expect(editor.get<HTMLInputElement>("[data-spec-output]").element.value).toBe("8000");
  await editor.get("form").trigger("submit");
  const saved = editor.emitted<[ConfigDocument]>("save")![0]![0];
  const put = buildConfigPut(base, saved);
  expect(put.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 64000, output_limit: 8000, input_limit: 48000, reasoning: true });
  expect(put.models[0]!.output_limit).toBe(20000);
});

it("keeps a new Chat row's output when its context is edited in System One mode", async () => {
  const base = chatDocument();
  const editor = providerEditor(base, "chat");
  await editor.get("[data-manual-upstream]").setValue("vendor/manual");
  await editor.get("[data-manual-add]").trigger("click");
  await editor.get("[data-row-context]").setValue("64000");
  await editor.get("[data-row-output]").setValue("8000");
  const protocol = editor.get('select[name="protocol"]');
  await protocol.setValue("system-one");
  await editor.get("[data-row-context]").setValue("48000");
  await protocol.setValue("openai-chat");
  expect(editor.get<HTMLInputElement>("[data-row-output]").element.value).toBe("8000");
  await editor.get("form").trigger("submit");
  const saved = editor.emitted<[ConfigDocument]>("save")![0]![0];
  expect(buildConfigPut(base, saved).models.find(model => model.id === "manual")).toMatchObject({ context_limit: 48000, output_limit: 8000 });
});

it("uses the saved model's actual context when a 64k suggestion is repointed", async () => {
  const raw: any = configFixture();
  raw.models.push({ id: "existing32k", context_limit: 32000, output_limit: 1000, thinking_levels: ["follow", "off"], thinking_known: false });
  const base = decodeConfig(raw);
  const editor = mount(ConfigEditor, {
    props: { session: { kind: "provider", base, deleting: false }, busy: false, available: true, message: "" } as any,
  });
  wrappers.push(editor);
  await editor.get('[data-provider-tile="protocol:system-one"]').trigger("click");
  await flushPromises();
  await editor.get("[data-system-one-vendor]").setValue("opencode-zen");
  await editor.get('[data-system-one-suggestion="jev-1.13"]').trigger("click");
  await flushPromises();
  const local = editor.get('[data-model-settings="jev-1.13"] input');
  await local.setValue("existing32k");
  await local.trigger("change");
  await flushPromises();
  await editor.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await editor.get("form").trigger("submit");
  expect(editor.emitted("save")).toHaveLength(1);
  const saved = editor.emitted("save")![0]![0] as ConfigDocument;
  expect(saved.models.find(model => model.id === "existing32k")).toMatchObject({ context_limit: 32000, output_limit: 32000 });
  expect(saved.providers.at(-1)!.models).toEqual([{ model: "existing32k", upstream: "jev-1.13" }]);
});

it("keeps the Chat output editor and the manual output value unchanged", async () => {
  const x = newProviderSetup();
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/chat-model");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await flushPromises();
  expect(x.wrapper.find("[data-system-one-vendor]").exists()).toBe(false);
  expect(x.wrapper.find('[data-row-output]').exists()).toBe(true);
  await x.wrapper.get('[data-row-context]').setValue("32000");
  await x.wrapper.get('[data-row-output]').setValue("4000");
  await flushPromises();
  expect(x.document.models.find(model => model.id === "chat-model")).toMatchObject({ context_limit: 32000, output_limit: 4000 });
});

it("treats a model as System One-only only when every referencing provider is System One", () => {
  const raw: any = systemOneRaw({ models: ["decision", "shared", "unreferenced"] });
  raw.providers[0].models = raw.providers[0].models.filter((model: any) => model.model !== "unreferenced");
  raw.providers.push({
    protocol: "openai-chat", id: "chat", preset: null, base_url: "https://chat.invalid/v1", cache_ttl_seconds: 300,
    auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "shared" }],
  });
  const document = decodeConfig(raw);
  expect(systemOneOnlyModel(document, "decision")).toBe(true);
  expect(systemOneOnlyModel(document, "shared")).toBe(false);
  expect(systemOneOnlyModel(document, "unreferenced")).toBe(false);
});

it("ModelForm hides output and saves the edited decision model without changing other limits", async () => {
  const document = systemOneDocument({ models: ["big", "other"] });
  document.providers[0]!.models[0]!.spec = { context_limit: 80000, output_limit: 8000, tools: true };
  const editor = mount(ConfigEditor, {
    props: { session: { kind: "model", id: "big", deleting: false, base: document }, busy: false, available: true, message: "" } as any,
  });
  wrappers.push(editor);
  expect(editor.find('input[name="output_limit"]').exists()).toBe(false);
  const note = editor.get("[data-system-one-output]");
  expect(note.text()).toContain("决策模型没有输出上限");
  expect(note.text()).toContain("手动填 0 不能保存");

  const model = { id: "big", context_limit: 200000, output_limit: 20000 };
  const form = mount(ModelForm, { props: { model, existing: true, systemOneOnly: true } });
  wrappers.push(form);
  expect(model.output_limit).toBe(20000);
  await form.get('input[name="context_limit"]').setValue("64000");
  expect(model.output_limit).toBe(20000);

  await editor.get('input[name="context_limit"]').setValue("0");
  await editor.get("form").trigger("submit");
  expect(editor.emitted("save")).toBeUndefined();
  await editor.get('input[name="context_limit"]').setValue("16000");
  await editor.get("form").trigger("submit");
  const saved = editor.emitted<[ConfigDocument]>("save")![0]![0];
  expect(saved.models[0]).toMatchObject({ context_limit: 16000, output_limit: 16000 });
  expect(saved.models[1]!.output_limit).toBe(20000);
  expect(saved.providers[0]!.models[0]!.spec!.output_limit).toBe(8000);
});

it("hides the nested instance output for System One without overwriting its draft value", async () => {
  const document = systemOneDocument({ models: ["big"] });
  const provider = document.providers[0]!;
  const wire = provider.models[0]!;
  const wrapper = mount(ProviderModelSpec, { props: { wire, provider, document } });
  wrappers.push(wrapper);
  expect(wrapper.find("[data-spec-output]").exists()).toBe(false);
  expect(wrapper.get("[data-spec-system-one-output]").text()).toContain("决策模型没有输出上限");
  await wrapper.get("[data-spec-context]").setValue("16000");
  expect(wire.spec).toMatchObject({ context_limit: 16000, output_limit: 20000 });

  const chatBase = decodeConfig(configFixture());
  const chatProvider = chatBase.providers.find(item => item.id === "a")!;
  const chatWire = chatProvider.models.find(item => item.model === "big")!;
  const chat = mount(ProviderModelSpec, { props: { wire: chatWire, provider: chatProvider, document: chatBase } });
  wrappers.push(chat);
  expect(chat.find("[data-spec-output]").exists()).toBe(true);
  await chat.get("[data-spec-context]").setValue("64000");
  expect(chatWire.spec).toMatchObject({ context_limit: 64000, output_limit: 20000 });
});

const importItem: CatalogItem = {
  upstream_id: "vendor/imported", suggested_id: "imported", importable: true, conflict: false, ambiguous: false,
  name: null, context_limit: 64000, output_limit: 8000, declared_capabilities: { tools: null, vision: null, reasoning: null },
  source_metadata: {}, list_price: null,
};

it("leaves saved System One limits untouched in a Chat import", () => {
  const base = systemOneDocument({ models: ["decision"] });
  base.providers[0]!.models[0]!.spec = { context_limit: 48000, output_limit: 6000, tools: false };
  const chat = chatDocument();
  base.providers.push(...chat.providers);
  base.models.push(...chat.models);
  const selection = [{ item: importItem, id: "imported", context: 64000, output: 8000, input: 32000 }];
  const draft = importDocument(base, "chat", selection);
  expect(draft.models[0]).toEqual(base.models[0]);
  expect(draft.providers[0]).toEqual(base.providers[0]);
  const put = buildImportDraft(base, "chat", selection);
  expect(put.models.find(model => model.id === "imported")).toMatchObject({ context_limit: 64000, output_limit: 8000 });
  expect(put.providers[1]!.models[1]!.spec).toMatchObject({ context_limit: 64000, output_limit: 8000, input_limit: 32000 });
  expect(put.models[0]!.output_limit).toBe(20000);
  expect(put.providers[0]!.models[0]!.spec!.output_limit).toBe(6000);
});

it("only normalizes selected models and specs in a System One import", () => {
  const base = systemOneDocument({ models: ["decision", "untargeted"] });
  base.providers[0]!.models[0]!.spec = { context_limit: 48000, output_limit: 6000, tools: false };
  base.providers[0]!.models[1]!.spec = { context_limit: 32000, output_limit: 4000, tools: true };
  const put = buildImportDraft(base, "sys", [
    { item: { ...importItem, upstream_id: "wire-decision" }, id: "decision", context: 64000, output: null, input: 32000 },
    { item: importItem, id: "imported", context: 64000, output: null },
  ]);
  expect(put.models[0]).toMatchObject({ context_limit: 200000, output_limit: 200000 });
  expect(put.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 48000, output_limit: 48000, input_limit: 32000 });
  expect(put.models[1]!.output_limit).toBe(20000);
  expect(put.providers[0]!.models[1]!.spec!.output_limit).toBe(4000);
  expect(put.models.find(model => model.id === "imported")).toMatchObject({ context_limit: 64000, output_limit: 64000 });
});

it("normalizes a reused decision model and its input-cap spec on import", () => {
  const raw: any = systemOneRaw();
  raw.models.push({ id: "decision-model-preview", context_limit: 64000, output_limit: 8000, thinking_levels: ["follow", "off"], thinking_known: false });
  const base = decodeConfig(raw);
  const item = {
    upstream_id: "vendor/decision", suggested_id: "preview", importable: true, conflict: false, ambiguous: false,
    name: null, context_limit: 64000, output_limit: 8000, declared_capabilities: { tools: true, vision: null, reasoning: null },
    source_metadata: {}, list_price: null,
  };
  const saved = importDocument(base, "sys", [{ item, id: "decision-model-preview", context: 64000, output: 8000, input: 32000 }]);
  expect(saved.models.find(model => model.id === "decision-model-preview")).toMatchObject({ context_limit: 64000, output_limit: 64000 });
  expect(saved.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 64000, output_limit: 64000, input_limit: 32000 });
  const put = buildConfigPut(base, saved);
  expect(put.models.find(model => model.id === "decision-model-preview")).toMatchObject({ context_limit: 64000, output_limit: 64000 });
  expect(put.providers[0]!.models[0]!.spec).toMatchObject({ context_limit: 64000, output_limit: 64000, input_limit: 32000 });
});

it("leaves a Chat-shared model's output alone while normalizing the decision spec", () => {
  const raw: any = configFixture();
  raw.models.push({ id: "shared", context_limit: 64000, output_limit: 8000, thinking_levels: ["follow", "off"], thinking_known: false });
  raw.providers.push({
    protocol: "system-one", id: "sys", name: "System One", preset: null, base_url: "https://api.typesafe.ai/v1", cache_ttl_seconds: 0,
    auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [],
  });
  raw.providers[0].models.push({ model: "shared" });
  const base = decodeConfig(raw);
  const item = {
    upstream_id: "vendor/shared", suggested_id: "shared", importable: true, conflict: false, ambiguous: false,
    name: null, context_limit: 64000, output_limit: 8000, declared_capabilities: { tools: true, vision: null, reasoning: null },
    source_metadata: {}, list_price: null,
  };
  const saved = importDocument(base, "sys", [{ item, id: "shared", context: 64000, output: 8000, input: 32000 }]);
  expect(saved.models.find(model => model.id === "shared")!.output_limit).toBe(8000);
  expect(saved.providers.find(provider => provider.id === "sys")!.models[0]!.spec).toMatchObject({ context_limit: 64000, output_limit: 64000, input_limit: 32000 });
});

it("keeps the Chat ModelForm output editor and validation hint", () => {
  const base = decodeConfig(configFixture());
  const model = base.models.find(item => item.id === "big")!;
  const wrapper = mount(ModelForm, { props: { model, existing: true } });
  wrappers.push(wrapper);
  expect(wrapper.find('input[name="output_limit"]').exists()).toBe(true);
  expect(wrapper.text()).toContain("两项都须为正整数");
  expect(wrapper.find("[data-system-one-output]").exists()).toBe(false);
});

it("ModelImportDrawer blocks System One catalog actions before any request", async () => {
  const base = systemOneDocument();
  const calls: string[] = [];
  const wrapper = mount(ModelImportDrawer, {
    props: {
      base, identity: `epoch/${base.revision}`, busy: false, available: true, message: "",
      fetch: async (url: string) => { calls.push(url); return new Response("{}", { status: 500 }); },
    },
  });
  wrappers.push(wrapper);
  await flushPromises();
  expect(calls).toEqual([]);
  expect(wrapper.get("[data-decision-catalog]").text()).toContain("不支持模型目录");
  // The decision account keeps its provider selector reachable; only discovery
  // and import are refused.
  expect(wrapper.get("fieldset").attributes("disabled")).toBeUndefined();
  expect(wrapper.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeDefined();
  expect(wrapper.find('[data-model-row="decision-model-preview"]').exists()).toBe(false);
});

it("ModelImportDrawer rejects a new decision protocol before any catalog request", async () => {
  const raw: any = configFixture();
  raw.providers = [{
    protocol: "openai-decisions", id: "decision", name: "OpenAI Decisions", preset: null, base_url: "https://api.openai.com/v1",
    cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [{ model: "small" }],
  }];
  raw.links[0]!.models = ["small"];
  raw.links[0]!.model = "small";
  raw.links[0]!.route = [{ provider: "decision" }];
  const base = decodeConfig(raw);
  const calls: string[] = [];
  const wrapper = mount(ModelImportDrawer, {
    props: {
      base, identity: `epoch/${base.revision}`, busy: false, available: true, message: "",
      fetch: async (url: string) => { calls.push(url); return new Response("{}", { status: 500 }); },
    },
  });
  wrappers.push(wrapper);
  await flushPromises();
  expect(calls).toEqual([]);
  expect(wrapper.get("[data-decision-catalog]").text()).toContain("不支持模型目录");
  expect(wrapper.get("[data-decision-catalog]").text()).toContain("本地 models.dev");
  expect(wrapper.get("form").text()).toContain("手动");
});

it("keeps decision account navigation usable and only blocks its catalog actions", async () => {
  const raw: any = {
    router_version: 6, revision: "a".repeat(64), models: [], providers: [
      { protocol: "openai-decisions", id: "decision-a", name: "Decision A", preset: null, base_url: "https://api.openai.com/v1", cache_ttl_seconds: 120, auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [] },
      { protocol: "openai-decisions", id: "decision-b", name: "Decision B", preset: null, base_url: "https://api.openai.com/v1", cache_ttl_seconds: 120, auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [] },
      { protocol: "openai-chat", id: "chat", name: "Chat", preset: null, base_url: "https://chat.invalid/v1", cache_ttl_seconds: 120, auth: { type: "api", has_key: true, key_hint: "abcd" }, models: [] },
    ], links: [], schedules: [], groups: [], presets: [], max_concurrent_requests: 32,
  };
  const base = decodeConfig(raw);
  const calls: string[] = [];
  const fetch = async (url: string) => {
    calls.push(url);
    return Response.json({
      provider: "chat", config_revision: base.revision, status: "loaded", updated_at: "2026-12-06T00:00:00Z",
      items: [{
        upstream_id: "vendor/model", suggested_id: "model", importable: true, conflict: false, ambiguous: false,
        name: "Model", context_limit: 64000, output_limit: 8000,
        declared_capabilities: { tools: null, vision: null, reasoning: null }, source_metadata: {}, list_price: null,
      }],
      next_cursor: null, total: 1, truncated: false, list_source: "provider",
      reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [],
    });
  };
  const wrapper = mount(ModelImportDrawer, {
    props: { base, identity: `epoch/${base.revision}`, busy: false, available: true, message: "", fetch },
  });
  wrappers.push(wrapper);
  await flushPromises();
  expect(calls).toEqual([]);
  expect(wrapper.get("fieldset").attributes("disabled")).toBeUndefined();
  expect(wrapper.get("[data-decision-catalog]").text()).toContain("不支持模型目录");
  const account = wrapper.get<HTMLSelectElement>("[data-account-select]");
  expect(account.element.disabled).toBe(false);
  const importButton = () => wrapper.findAll("button").find(button => button.text() === "导入")!;
  expect(importButton().attributes("disabled")).toBeDefined();
  expect(wrapper.get("[data-refresh]").attributes("disabled")).toBeDefined();
  expect(wrapper.get("[data-refresh-reference]").attributes("disabled")).toBeDefined();

  // Switching decision accounts is local and never touches the network.
  await account.setValue("decision-b");
  await flushPromises();
  expect(calls).toEqual([]);

  // A conversation account is selectable, loads its catalog and replaces the
  // decision banner; returning to a decision account makes no request and
  // leaves the provider list and account selector enabled.
  const chatGroup = wrapper.findAll("[data-provider-group]").find(node => node.text().includes("Chat"))!;
  expect(chatGroup.attributes("disabled")).toBeUndefined();
  await chatGroup.trigger("click");
  await flushPromises();
  expect(calls).toHaveLength(1);
  expect(calls[0]).toContain("/providers/chat/models/catalog");
  expect(wrapper.find("[data-decision-catalog]").exists()).toBe(false);
  expect(wrapper.find('[data-model-row="vendor/model"]').exists()).toBe(true);
  const decisionGroup = wrapper.findAll("[data-provider-group]").find(node => node.text().includes("Decision A"))!;
  await decisionGroup.trigger("click");
  await flushPromises();
  expect(calls).toHaveLength(1);
  expect(wrapper.get("[data-decision-catalog]").text()).toContain("不支持模型目录");
  expect(importButton().attributes("disabled")).toBeDefined();
  expect(wrapper.get("fieldset").attributes("disabled")).toBeUndefined();
  wrapper.unmount();
});

it("rejects saving an unreplaced WorkspaceId placeholder before any save event", async () => {
  const base = systemOneDocument();
  base.providers[0]!.base_url = "https://<workspaceid>.cn-beijing.maas.aliyuncs.com/compatible-mode/v1";
  const wrapper = mount(ConfigEditor, {
    props: { session: { kind: "provider", id: "sys", deleting: false, base }, busy: false, available: true, message: "" } as any,
  });
  wrappers.push(wrapper);
  await wrapper.get("form").trigger("submit");
  expect(wrapper.emitted("save")).toBeUndefined();
  expect(wrapper.text()).toContain("请修正上方校验问题");
  expect(wrapper.text()).toContain("<WorkspaceId>");
  expect(configIssues(base).join()).toContain("<WorkspaceId>");
  expect(() => buildConfigPut(base, base)).toThrow("配置数据无效");
});

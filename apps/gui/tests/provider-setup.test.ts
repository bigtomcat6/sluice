// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { reactive, ref } from "vue";
import ProviderSetup from "../src/components/ProviderSetup.vue";
import { buildConfigPut, configIssues, decodeConfig, PROTOCOL_META, type ConfigDocument } from "../src/control/config-client";
import type { FetchLike } from "../src/control/api/client";
import { configFixture } from "./config-fixture";
import { mountProviderSetup } from "./provider-setup-host";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); document.body.replaceChildren(); });

function setup(options: { fetch?: FetchLike; mutate?: (raw: any) => void; existing?: string } = {}) {
  const raw: any = configFixture();
  raw.presets.push({
    id: "openrouter", name: "OpenRouter", base_url: "https://openrouter.ai/api/v1", verified: true,
    models: [{ id: "big", upstream: "recommended/big", context_limit: 200000, output_limit: 20000 }, { id: "unsaved", upstream: "never-add", context_limit: 10, output_limit: 1 }],
  });
  options.mutate?.(raw);
  const base = decodeConfig(raw);
  const document = reactive(JSON.parse(JSON.stringify(base))) as ConfigDocument;
  const password = ref(""), authType = ref<"api" | "opencode" | "env">("api"), reference = ref(""), authChanged = ref(false);
  const wrapper = mount(ProviderSetup, {
    props: {
      document, base, providerId: options.existing, existing: !!options.existing, busy: false, available: true,
      fetch: options.fetch ?? (async () => new Response("{}", { status: 404 })),
    } as any,
  });
  wrappers.push(wrapper);
  const models = {
    password: (value: string) => password.value = value,
    authType: (value: "api" | "opencode" | "env") => authType.value = value,
    reference: (value: string) => reference.value = value,
  };
  return { wrapper, document, base, password, authType, reference, authChanged, models };
}

const declaredDetails = {
  source: "provider", context_window: 64000, max_input_tokens: null, max_output_tokens: 8000,
  input_modalities: null, output_modalities: null, tools: true, vision: null, reasoning: false,
  comparison: { status: "unknown", official_provider: null, official_id: null, differing_fields: [], reference_source: "models.dev" },
};
function wireItem(over: Record<string, unknown> = {}) {
  return {
    upstream_id: "vendor/catalog", suggested_id: "catalog", importable: true, conflict: false, ambiguous: false, name: "Catalog Model",
    context_limit: null, output_limit: null, declared_capabilities: { tools: true, vision: null, reasoning: false },
    source_metadata: {}, list_price: null, ...over,
  };
}
function catalogPage(provider: string, revision: string, items: unknown[], next: string | null = null) {
  return {
    provider, config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", items,
    next_cursor: next, total: items.length, truncated: false, list_source: "provider",
    reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [],
  };
}
function refreshReceipt(provider: string, revision: string) {
  return { provider, config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", total: 1 };
}
function customAPIFixture(): any {
  const raw: any = configFixture();
  raw.providers.push({
    protocol: "openai-chat", id: "d", preset: null, base_url: "https://api.invalid/v1",
    cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [],
  });
  return raw;
}

it("shows the approved three sections and starts a provider from a tile", async () => {
  const x = setup();
  expect(x.wrapper.get('[data-provider-tile="openrouter"]').text()).toContain("OpenRouter");
  expect(x.wrapper.get('[data-provider-section="custom"]').text()).toContain("OpenAI 兼容");
  await x.wrapper.get('[data-provider-tile="openrouter"]').trigger("click");
  await flushPromises();
  const provider = x.document.providers.at(-1)!;
  expect(provider).toMatchObject({ preset: "openrouter", protocol: "openai-chat", name: "OpenRouter", id: "openrouter", cache_ttl_seconds: 300 });
  expect(provider).not.toHaveProperty("base_url");
  // Both preset models are selected by default and materialized in the draft.
  expect(provider.models.map(model => model.model)).toEqual(["big", "unsaved"]);
  expect(provider.models.find(model => model.model === "big")?.upstream).toBe("recommended/big");
  expect(x.document.models.find(model => model.id === "unsaved")).toMatchObject({ context_limit: 10, output_limit: 1 });
  expect(x.wrapper.get('[data-provider-save]').text()).toBe("添加提供商和 2 个模型");
  expect(x.wrapper.get('[name="id"]').element).toMatchObject({ value: "openrouter", disabled: false });
});

it("starts OpenKodo from its documented preset and saves the preset identity with its model", async () => {
  const x = setup({ mutate: raw => {
    raw.presets.push({
      id: "openkodo", name: "OpenKodo", base_url: "https://api.openkodo.dev/v1", verified: false,
      models: [{ id: "deepseek-v4.1-flash", upstream: "deepseek-v4.1-flash-1017", context_limit: 1000000, output_limit: 65536 }],
    });
  } });
  await x.wrapper.get('[data-provider-tile="openkodo"]').trigger("click");
  await flushPromises();
  const provider = x.document.providers.at(-1)!;
  expect(provider).toMatchObject({ preset: "openkodo", protocol: "openai-chat", name: "OpenKodo", id: "openkodo", cache_ttl_seconds: 300 });
  expect(provider).not.toHaveProperty("base_url");
  expect(provider.models).toEqual([{ model: "deepseek-v4.1-flash", upstream: "deepseek-v4.1-flash-1017" }]);
  expect(x.document.models.find(model => model.id === "deepseek-v4.1-flash")).toMatchObject({ context_limit: 1000000, output_limit: 65536 });
  expect(configIssues(x.document)).toEqual([]);
  const saved = buildConfigPut(x.base, x.document, { openkodo: { type: "api", key: "SYNTHETIC_OPENKODO_KEY" } }).providers.at(-1)!;
  expect(saved).toMatchObject({ preset: "openkodo", protocol: "openai-chat", models: [{ model: "deepseek-v4.1-flash", upstream: "deepseek-v4.1-flash-1017" }] });
  expect(saved).not.toHaveProperty("base_url");
});

it("renders custom protocol tiles without an icon or fallback initial", () => {
  const x = setup();
  const custom = x.wrapper.get('[data-provider-section="custom"]').findAll('[data-provider-tile]');
  expect(custom.length).toBeGreaterThan(0);
  for (const tile of custom) {
    expect(tile.find(".brand-logo").exists()).toBe(false);
    expect(tile.classes()).toContain("setup-tile--custom");
  }
  const preset = x.wrapper.get('[data-provider-tile="openrouter"]');
  expect(preset.classes()).not.toContain("setup-tile--custom");
  expect(preset.find(".setup-tile-logo img").exists()).toBe(true);
  expect(x.wrapper.get('[data-provider-tile="opendesign"]').find(".setup-tile-logo img").exists()).toBe(true);
});

it.each(["openai-decisions", "gemini-decisions", "openrouter-decisions"] as const)("creates %s from its custom tile and keeps credential-free describe available", async protocol => {
  const calls: string[] = [];
  const fetch: FetchLike = async url => {
    calls.push(url);
    if (url.endsWith("/models/describe")) {
      return Response.json({ items: [{ id: "vendor/manual", context_limit: 64000, output_limit: 8000, match: "exact" }] });
    }
    throw new Error(`unexpected ${url}`);
  };
  const x = setup({ fetch });
  await x.wrapper.get(`[data-provider-tile="protocol:${protocol}"]`).trigger("click");
  await flushPromises();
  const provider = x.document.providers.at(-1)!;
  expect(provider).toMatchObject({ protocol, preset: null, base_url: "" });
  expect(x.wrapper.find("[data-read-models]").exists()).toBe(false);
  expect(x.wrapper.find("[data-decision-models]").exists()).toBe(true);
  expect(x.wrapper.find("[data-row-output]").exists()).toBe(false);
  await x.wrapper.get('input[name="base_url"]').setValue(PROTOCOL_META[protocol].base);
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await flushPromises();
  expect(calls.some(url => url.endsWith("/models/preview"))).toBe(false);
  expect(calls.some(url => url.endsWith("/models/describe"))).toBe(true);
  expect(x.wrapper.find("[data-row-output]").exists()).toBe(true);
  expect(x.wrapper.text()).toContain("docs/decision-protocols.md");
});

it("deduplicates the default name and id for a second provider of the same service", async () => {
  const x = setup({ mutate: raw => { raw.providers.push({ ...raw.providers[0], id: "openrouter", name: "OpenRouter", preset: "openrouter" }); } });
  await x.wrapper.get('[data-provider-tile="openrouter"]').trigger("click");
  await flushPromises();
  expect(x.document.providers.at(-1)).toMatchObject({ name: "OpenRouter 2", id: "openrouter-2" });
});

it("asks for a key before reading models and shows the exact hint inside the box", async () => {
  const x = setup();
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get("[data-read-models]").trigger("click");
  expect(x.wrapper.get("[data-read-error]").text()).toBe("先填 key 再读取模型列表。");
});

it("reads with preview, keeps the checked count, and marks a free model", async () => {
  const calls: any[] = [];
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return new Response(JSON.stringify({ status: "loaded", total: 2, truncated: false, items: [
      { upstream_id: "vendor/free", suggested_id: "free", importable: true, conflict: false, ambiguous: false, name: "Free Model", context_limit: 32000, output_limit: 4000, declared_capabilities: { tools: true, vision: null, reasoning: true }, source_metadata: {}, list_price: { currency: "USD", per_tokens: 1000000, input: "0", output: "0", cache_read: null, cache_write: null } },
      { upstream_id: "vendor/paid", suggested_id: "paid", importable: true, conflict: false, ambiguous: false, name: "Paid Model", context_limit: 200000, output_limit: 20000, declared_capabilities: { tools: null, vision: false, reasoning: null }, source_metadata: {}, list_price: { currency: "USD", per_tokens: 1000000, input: "1", output: "2", cache_read: null, cache_write: null } },
    ] }));
  };
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(calls[0]!.url).toContain("/api/v3/models/preview");
  expect(JSON.parse(calls[0]!.init.body).credential).toEqual({ type: "api", key: "SYNTHETIC_KEY" });
  expect(x.wrapper.get("[data-model-selected-count]").text()).toBe("已选 0 个");
  expect(x.wrapper.get('[data-model-free]').text()).toBe("Free");
  await x.wrapper.get('input[name="model-free"]').setValue(true);
  await flushPromises();
  await x.wrapper.get('[data-row-context]').setValue("32000");
  await x.wrapper.get('[data-row-output]').setValue("4000");
  await flushPromises();
  expect(x.wrapper.get("[data-model-selected-count]").text()).toBe("已选 1 个");
  expect(x.wrapper.get("[data-provider-save]").text()).toBe("添加提供商和 1 个模型");
  const provider = x.document.providers.at(-1)!;
  expect(provider.models.find(model => model.model === "free")).toMatchObject({ upstream: "vendor/free", declared_capabilities: { tools: true, images: null, reasoning: true } });
  expect(x.document.models.find(model => model.id === "free")).toMatchObject({ name: "Free Model", context_limit: 32000, output_limit: 4000 });
});

it("degrades unknown preview routes and credential failures without leaking the key", async () => {
  const base = decodeConfig(configFixture());
  const document = reactive(JSON.parse(JSON.stringify(base)));
  const password = ref("SYNTHETIC_KEY"), authType = ref<"api" | "opencode" | "env">("api"), reference = ref(""), authChanged = ref(false);
  const wrapper = mount(ProviderSetup, {
    props: {
      document, base, existing: false, busy: false, available: true, fetch: async () => { throw new Error("invalid_request"); },
    } as any,
  });
  wrappers.push(wrapper);
  await wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(wrapper.get("[data-read-error]").text()).toBe("当前 Core 版本不支持保存前读取。可以先保存，之后在编辑里读取模型。");
  expect(wrapper.text()).not.toContain("SYNTHETIC_KEY");
});

it("filters the grid by name, address or description and reports no matches", async () => {
  const x = setup();
  await x.wrapper.get(".setup-search").setValue("cline");
  expect(x.wrapper.find('[data-provider-tile="clinepass"]').exists()).toBe(true);
  expect(x.wrapper.find('[data-provider-tile="openrouter"]').exists()).toBe(false);
  await x.wrapper.get(".setup-search").setValue("no-such-provider");
  expect(x.wrapper.get(".setup-no-match").text()).toBe("没有匹配的服务商，可以在『自定义』里按协议添加。");
});

it("clears the grid search before Escape closes the dialog", async () => {
  const x = setup();
  await x.wrapper.get(".setup-search").setValue("openrouter");
  document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
  await flushPromises();
  expect((x.wrapper.get(".setup-search").element as HTMLInputElement).value).toBe("");
  document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }));
  expect(x.wrapper.emitted("close")).toHaveLength(1);
});

it("uses the saved catalog when an edit keeps the connection and shows the address-change hint otherwise", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const calls: string[] = [];
  const item = {
    upstream_id: "vendor/catalog", suggested_id: "catalog", importable: true, conflict: false, ambiguous: false, name: "Catalog Model",
    context_limit: 64000, output_limit: 8000, declared_capabilities: { tools: true, vision: null, reasoning: null }, source_metadata: {},
    list_price: { currency: "USD", per_tokens: 1000000, input: "1", output: "2", cache_read: null, cache_write: null },
  };
  const fetch: FetchLike = async (url, init) => {
    calls.push(url);
    if (url.endsWith("/providers/c/models/refresh")) return new Response(JSON.stringify({ provider: "c", config_revision: document.revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", total: 1 }));
    if (url.includes("/providers/c/models/catalog")) return new Response(JSON.stringify({ provider: "c", config_revision: document.revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", items: [item], next_cursor: null, total: 1, truncated: false, list_source: "provider", reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [] }));
    throw new Error(`unexpected ${url} ${init.method}`);
  };
  const x = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  await flushPromises();
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(calls[0]).toContain("/providers/c/models/refresh");
  expect(calls[1]).toContain("/providers/c/models/catalog");
  expect(calls.some(url => url.endsWith("/models/preview"))).toBe(false);
  expect(x.wrapper.find('input[name="model-catalog"]').exists()).toBe(true);

  const changed = reactive(decodeConfig(configFixture()));
  const y = mountProviderSetup(changed, { providerId: "c" });
  await flushPromises();
  await y.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  await y.wrapper.get("[data-read-models]").trigger("click");
  expect(y.wrapper.get("[data-read-error]").text()).toBe("改了地址需要重新填 key 才能读取，或者先保存");
});

it("reports a missing Core credential from preview without echoing the key", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const wrapper = mount(ProviderSetup, {
    props: {
      document, base: document, existing: false, busy: false, available: true,
      fetch: async () => new Response(JSON.stringify({ error: { code: "credential_unavailable", message: "provider c: credential is unavailable" } }), { status: 503 }),
    } as any,
  });
  wrappers.push(wrapper);
  await wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(wrapper.get("[data-read-error]").text()).toBe("Core 读不到这个凭据");
  expect(wrapper.text()).not.toContain("SYNTHETIC_KEY");
});

it("returns to the grid without leaving the provider or its new models in the draft", async () => {
  const x = setup();
  await x.wrapper.get(".setup-search").setValue("openrouter");
  await x.wrapper.get('[data-provider-tile="openrouter"]').trigger("click");
  await flushPromises();
  expect(x.document.providers.some(provider => provider.id === "openrouter")).toBe(true);
  expect(x.document.models.some(model => model.id === "unsaved")).toBe(true);
  await x.wrapper.get("[data-provider-back]").trigger("click");
  await flushPromises();
  expect(x.document.providers.some(provider => provider.id === "openrouter")).toBe(false);
  expect(x.document.models.some(model => model.id === "unsaved")).toBe(false);
  expect(x.wrapper.get('[data-provider-setup]').attributes("data-provider-setup")).toBe("grid");
  // The search term is preserved when returning from a tile.
  expect((x.wrapper.get(".setup-search").element as HTMLInputElement).value).toBe("openrouter");
});

it("never previews any unchanged saved credential at a changed destination", async () => {
  const cases = [
    { providerId: "d", authType: "api", reference: "" },
    { providerId: "b", authType: "env", reference: "" },
    { providerId: "c", authType: "opencode", reference: "saved-key" },
  ] as const;
  for (const item of cases) {
    const document = reactive(decodeConfig(customAPIFixture())) as ConfigDocument;
    const calls: string[] = [];
    const mounted = mountProviderSetup(document, {
      providerId: item.providerId, authType: item.authType, reference: item.reference,
      fetch: async url => { calls.push(url); return new Response("{}", { status: 500 }); },
    });
    await flushPromises();
    await mounted.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
    await mounted.wrapper.get("[data-read-models]").trigger("click");
    await flushPromises();
    expect(calls).toEqual([]);
    expect(mounted.wrapper.get("[data-read-error]").text()).toBe("改了地址需要重新填 key 才能读取，或者先保存");
    mounted.wrapper.unmount();
  }
});

it("treats equivalent destination spellings as the same saved destination", async () => {
  const raw = customAPIFixture(), base = decodeConfig(raw);
  const document = reactive(JSON.parse(JSON.stringify(base))) as ConfigDocument;
  const calls: string[] = [];
  const fetch: FetchLike = async url => {
    calls.push(url);
    return new Response(JSON.stringify(url.endsWith("/providers/d/models/refresh") ? refreshReceipt("d", document.revision) : catalogPage("d", document.revision, [])), { status: 200 });
  };
  const mounted = mountProviderSetup(document, { providerId: "d", authType: "api", fetch });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  await mounted.wrapper.get('input[name="base_url"]').setValue("https://API.invalid:443/v1/");
  await mounted.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(calls[0]).toContain("/providers/d/models/refresh");
  expect(calls.some(url => url.endsWith("/models/preview"))).toBe(false);
  expect(mounted.wrapper.find("[data-read-error]").exists()).toBe(false);
});

it("previews an explicitly changed OpenCode reference after a destination change", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const calls: { url: string; init: any }[] = [];
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, init });
    return new Response(JSON.stringify({ status: "loaded", items: [], total: 0, truncated: false }), { status: 200 });
  };
  const mounted = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  await mounted.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  await mounted.wrapper.get('input[name="ref"]').setValue("different-ref");
  await mounted.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(calls).toHaveLength(1);
  expect(calls[0]!.url).toContain("/api/v3/models/preview");
  expect(JSON.parse(calls[0]!.init.body).credential).toEqual({ type: "opencode", ref: "different-ref" });
});

it("drops catalog rows and selections when the connection identity changes, keeping manual and saved entries", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const fetch: FetchLike = async url => {
    if (url.endsWith("/providers/c/models/refresh")) return new Response(JSON.stringify(refreshReceipt("c", document.revision)));
    if (url.includes("/providers/c/models/catalog")) return new Response(JSON.stringify(catalogPage("c", document.revision, [wireItem({ details: declaredDetails })])));
    throw new Error(`unexpected ${url}`);
  };
  const mounted = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  await mounted.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  const provider = document.providers.find(item => item.id === "c")!;
  await mounted.wrapper.get('input[name="model-catalog"]').setValue(true);
  await flushPromises();
  expect(provider.models.find(item => item.model === "catalog")?.upstream).toBe("vendor/catalog");
  expect(document.models.some(item => item.id === "catalog")).toBe(true);

  await mounted.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await mounted.wrapper.get("[data-manual-add]").trigger("click");
  await flushPromises();
  expect(provider.models.some(item => item.upstream === "vendor/manual")).toBe(true);

  await mounted.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  await flushPromises();
  expect(mounted.wrapper.find('input[name="model-catalog"]').exists()).toBe(false);
  expect(provider.models.some(item => item.model === "catalog")).toBe(false);
  expect(document.models.some(item => item.id === "catalog")).toBe(false);
  expect(provider.models.some(item => item.upstream === "vendor/manual")).toBe(true);
  expect(provider.models.some(item => item.model === "small")).toBe(true);
  expect(mounted.wrapper.find("[data-read-error]").exists()).toBe(false);
});

it("ignores an error that arrives after the connection identity changed", async () => {
  let finish!: () => void;
  const pending = new Promise<Response>(resolve => { finish = () => resolve(new Response(JSON.stringify({ error: { code: "credential_unavailable", message: "provider c: credential is unavailable" } }), { status: 503 })); });
  const y = setup({ fetch: () => pending });
  await y.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await y.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await y.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await y.wrapper.get("[data-read-models]").trigger("click");
  await y.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  await flushPromises();
  finish();
  await flushPromises();
  expect(y.wrapper.find("[data-read-error]").exists()).toBe(false);
});

it("stops catalog pagination when the connection identity changes", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const calls: string[] = [];
  let release!: () => void;
  const fetch: FetchLike = async url => {
    calls.push(url);
    if (url.endsWith("/providers/c/models/refresh")) return new Response(JSON.stringify(refreshReceipt("c", document.revision)));
    if (!url.includes("cursor=")) return new Promise<Response>(resolve => {
      release = () => resolve(new Response(JSON.stringify(catalogPage("c", document.revision, [wireItem()], "next"))));
    });
    throw new Error(`unexpected cursor request ${url}`);
  };
  const mounted = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  await mounted.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(calls).toHaveLength(2);
  await mounted.wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  await flushPromises();
  release();
  await flushPromises();
  expect(calls).toHaveLength(2);
  expect(mounted.wrapper.find('input[name="model-catalog"]').exists()).toBe(false);
  expect(document.providers.find(item => item.id === "c")!.models.some(item => item.model === "catalog")).toBe(false);
});

it.each(["refresh", "first page", "second page"])("rejects a different config revision at %s without merging any pages", async staleAt => {
  const document = reactive(decodeConfig(configFixture()));
  const baseRevision = document.revision, newerRevision = "b".repeat(64);
  const calls: string[] = [];
  const fetch: FetchLike = async url => {
    calls.push(url);
    if (url.endsWith("/models/describe")) return new Response("{}", { status: 404 });
    if (url.endsWith("/models/refresh")) return Response.json(refreshReceipt("c", staleAt === "refresh" ? newerRevision : baseRevision));
    if (url.includes("cursor=next")) return Response.json(catalogPage("c", newerRevision, [wireItem()]));
    return Response.json(catalogPage("c", staleAt === "first page" ? newerRevision : baseRevision,
      [wireItem({ upstream_id: "vendor/manual", details: declaredDetails })], "next"));
  };
  const { wrapper } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await wrapper.get("[data-manual-add]").trigger("click");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  // Manual add triggers one describe probe before the catalog read.
  expect(calls).toHaveLength((staleAt === "refresh" ? 1 : staleAt === "first page" ? 2 : 3) + 1);
  expect(wrapper.find("[data-read-error]").element?.textContent).toContain("配置已变化");
  expect(wrapper.find('input[name="model-catalog"]').exists()).toBe(false);
  expect(document.models.map(model => model.id)).toEqual(["big", "small", "manual"]);
  expect(document.providers.find(provider => provider.id === "c")!.models).toEqual([{ model: "small" }, { model: "manual", upstream: "vendor/manual" }]);
});

it.each([
  { edited: "context", value: "64000", automatic: "output", replacement: "16000", context: 64000, output: 16000 },
  { edited: "output", value: "16000", automatic: "context", replacement: "128000", context: 128000, output: 16000 },
])("clears an automatic manual-row $automatic from the draft but retains the edited $edited", async ({ edited, value, automatic, replacement, context, output }) => {
  const document = reactive(decodeConfig(configFixture()));
  const fetch: FetchLike = async url => url.endsWith("/models/refresh")
    ? Response.json(refreshReceipt("c", document.revision))
    : Response.json(catalogPage("c", document.revision, [wireItem({ upstream_id: "vendor/manual", details: declaredDetails })]));
  const { wrapper, base } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await wrapper.get("[data-manual-add]").trigger("click");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(document.models.find(model => model.id === "manual")).toMatchObject({ context_limit: 64000, output_limit: 8000 });
  const field = (key: string) => wrapper.get<HTMLInputElement>(`[data-model-settings="manual"] [data-row-${key}]`);
  await field(edited).setValue(value);
  await wrapper.get('input[name="base_url"]').setValue("https://changed.invalid/v1");
  expect(field(edited).element.value).toBe(value);
  expect(field(automatic).element.value).toBe("");
  expect(wrapper.get<HTMLButtonElement>("[data-provider-save]").element.disabled).toBe(true);
  expect(document.models).toEqual(base.models);
  expect(document.providers.find(provider => provider.id === "c")!.models).toEqual([{ model: "small" }, { model: "manual", upstream: "vendor/manual" }]);
  await field(automatic).setValue(replacement);
  expect(document.models.find(model => model.id === "manual")).toMatchObject({ context_limit: context, output_limit: output });
  expect(wrapper.get<HTMLButtonElement>("[data-provider-save]").element.disabled).toBe(false);
});

it("does not refill explicitly cleared limits or leave their former values in the draft", async () => {
  const document = reactive(decodeConfig(configFixture()));
  const fetch: FetchLike = async url => url.endsWith("/models/refresh")
    ? Response.json(refreshReceipt("c", document.revision))
    : Response.json(catalogPage("c", document.revision, [wireItem({ upstream_id: "vendor/manual", details: declaredDetails })]));
  const { wrapper } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await wrapper.get("[data-manual-add]").trigger("click");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  const field = wrapper.get<HTMLInputElement>("[data-row-output]");
  expect(field.element.value).toBe("8000");
  await field.setValue("");
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(field.element.value).toBe("");
  expect(document.models.some(model => model.id === "manual")).toBe(false);
});

it("keeps limits editable for a model created by this draft and propagates edits", async () => {
  const item = wireItem({
    upstream_id: "vendor/prefilled", suggested_id: "prefilled", name: "Prefilled", details: declaredDetails,
  });
  const fetch: FetchLike = async () => new Response(JSON.stringify({ status: "loaded", items: [item], total: 1, truncated: false }));
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="model-prefilled"]').setValue(true);
  await flushPromises();
  expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("64000");
  await x.wrapper.get("[data-row-context]").setValue("128000");
  await x.wrapper.get("[data-row-output]").setValue("16000");
  await flushPromises();
  expect(x.document.models.find(model => model.id === "prefilled")).toMatchObject({ context_limit: 128000, output_limit: 16000 });
  expect(x.document.providers.at(-1)!.models.find(model => model.model === "prefilled")).toMatchObject({ upstream: "vendor/prefilled" });
});

it("keeps a shared existing model read-only and does not delete it when deselected", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const mounted = mountProviderSetup(document, { providerId: "a" });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  expect(mounted.wrapper.find('[data-model-settings="big"]').exists()).toBe(true);
  expect(mounted.wrapper.find("[data-row-context]").exists()).toBe(false);
  await mounted.wrapper.get('input[name="model-big"]').setValue(false);
  await flushPromises();
  expect(document.models.find(model => model.id === "big")).toMatchObject({ context_limit: 200000, output_limit: 20000 });
  expect(document.providers.find(provider => provider.id === "a")!.models.some(model => model.model === "big")).toBe(false);
});

it("keeps preset defaults when only an unselected global candidate shares the wire id", async () => {
  const x = setup({ mutate: raw => { raw.models.push({ id: "never-add", context_limit: 1000, output_limit: 100, thinking_levels: ["follow", "off"], thinking_known: false }); } });
  await x.wrapper.get('[data-provider-tile="openrouter"]').trigger("click");
  await flushPromises();
  const provider = x.document.providers.at(-1)!;
  expect(provider.models.map(model => model.model)).toEqual(["big", "unsaved"]);
  expect(provider.models.find(model => model.model === "unsaved")).toMatchObject({ upstream: "never-add" });
  expect(x.document.models.some(model => model.id === "unsaved")).toBe(true);
});

it.each(["  vendor/big  ", "   ", " 型号 "])("preserves an untouched saved upstream %j in the save payload", async upstream => {
  const raw: any = configFixture();
  raw.providers[0].models[0].upstream = upstream;
  const base = decodeConfig(raw);
  const document = reactive(structuredClone(base));
  const { wrapper } = mountProviderSetup(document, { providerId: "a", base });
  wrappers.push(wrapper);
  await flushPromises();
  expect(wrapper.get<HTMLButtonElement>("[data-provider-save]").element.disabled).toBe(false);
  const savedModels = () => buildConfigPut(base, document).providers.find(provider => provider.id === "a")!.models;
  expect(savedModels().find(model => model.model === "big")?.upstream).toBe(upstream);
  expect(savedModels().find(model => model.model === "small")).not.toHaveProperty("upstream");
  await wrapper.get('input[name="upstream-big"]').setValue("");
  expect(savedModels().find(model => model.model === "big")).not.toHaveProperty("upstream");
});

it.each(["  vendor/catalog  ", "   "])("saves catalog upstream %j exactly until the user edits it", async upstream => {
  const document = reactive(decodeConfig(configFixture()));
  const fetch: FetchLike = async url => url.endsWith("/models/refresh")
    ? Response.json(refreshReceipt("c", document.revision))
    : Response.json(catalogPage("c", document.revision, [wireItem({ upstream_id: upstream, details: declaredDetails })]));
  const { wrapper, base } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await wrapper.get('input[name="model-catalog"]').setValue(true);
  const saved = () => buildConfigPut(base, document).providers.find(provider => provider.id === "c")!.models.find(model => model.model === "catalog");
  expect(saved()?.upstream).toBe(upstream);
  await wrapper.get('input[name="upstream-catalog"]').setValue("  vendor/edited  ");
  expect(saved()?.upstream).toBe("vendor/edited");
});

it("matches catalog rows to a selected provider mapping before a global candidate", async () => {
  const raw: any = configFixture();
  raw.models.push({ id: "wire", context_limit: 1000, output_limit: 100, thinking_levels: ["follow", "off"], thinking_known: false });
  raw.providers[2].models = [{ model: "big", upstream: "wire" }];
  const document = reactive(decodeConfig(raw)) as ConfigDocument;
  const item = wireItem({ upstream_id: "wire", suggested_id: "wire", name: "Catalog Wire", list_price: { currency: "USD", per_tokens: 1000000, input: "0", output: "0", cache_read: null, cache_write: null } });
  const fetch: FetchLike = async url => {
    if (url.endsWith("/providers/c/models/refresh")) return new Response(JSON.stringify(refreshReceipt("c", document.revision)));
    if (url.includes("/providers/c/models/catalog")) return new Response(JSON.stringify(catalogPage("c", document.revision, [item])));
    throw new Error(`unexpected ${url}`);
  };
  const mounted = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(mounted.wrapper);
  await flushPromises();
  await mounted.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  const mappedLine = mounted.wrapper.get('input[name="model-big"]').element.closest(".ma-rowline")!;
  const candidateLine = mounted.wrapper.get('input[name="model-wire"]').element.closest(".ma-rowline")!;
  expect(mappedLine.querySelector("[data-model-free]")).not.toBeNull();
  expect(candidateLine.querySelector("[data-model-free]")).toBeNull();
});

it("does not add duplicate catalog rows for a repeated upstream", async () => {
  const item = wireItem({ upstream_id: "vendor/dup", suggested_id: "dup" });
  const fetch: FetchLike = async () => new Response(JSON.stringify({ status: "loaded", items: [item, item], total: 2, truncated: false }));
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  expect(x.wrapper.find('input[name="model-dup"]').exists()).toBe(true);
  expect(x.wrapper.find('input[name="model-dup-2"]').exists()).toBe(false);
});
it("describes a manual model with the selected base_url and treats output_defaulted as a capped default", async () => {
  const calls: { url: string; body: any }[] = [];
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, body: init.body ? JSON.parse(init.body) : null });
    if (url.endsWith("/models/describe")) return Response.json({ items: [{ id: "vendor/manual", context_limit: 8192, output_limit: 8192, match: "exact" }], output_defaulted: true });
    return new Response("{}", { status: 404 });
  };
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await flushPromises();
  expect(calls[0]!.url).toContain("/api/v3/models/describe");
  expect(calls[0]!.body).toEqual({ base_url: "https://provider.invalid/v1", ids: ["vendor/manual"] });
  expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("8192");
  expect((x.wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("8192");
  expect(x.wrapper.get('[data-model-settings="manual"]').text()).toContain("models.dev");
  expect(x.wrapper.get('[data-model-settings="manual"]').text()).toContain("默认");
});

it("describes a manual model without base_url when the address is unknown", async () => {
  const bodies: any[] = [];
  const fetch: FetchLike = async (url, init) => {
    if (url.endsWith("/models/describe")) { bodies.push(JSON.parse(init.body as string)); return Response.json({ items: [{ id: "vendor/manual", context_limit: 64000, output_limit: null, match: "same_model" }] }); }
    return new Response("{}", { status: 404 });
  };
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await flushPromises();
  expect(bodies).toHaveLength(1);
  expect(bodies[0]).toEqual({ ids: ["vendor/manual"] });
  expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("64000");
  expect((x.wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("32000");
});

it("keeps defaults when manual describe is unsupported or 404", async () => {
  for (const error of [new Response("{}", { status: 404 }), new Error("invalid_request"), new Error("unsupported")]) {
    const fetch: FetchLike = async url => {
      if (url.endsWith("/models/describe")) { if (error instanceof Response) return error; throw error; }
      return new Response("{}", { status: 404 });
    };
    const x = setup({ fetch });
    await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
    await flushPromises();
    await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
    await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
    await x.wrapper.get("[data-manual-add]").trigger("click");
    await flushPromises();
    expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("128000");
    expect((x.wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("32000");
    expect(x.wrapper.get('[data-model-settings="manual"]').text()).toContain("默认");
  }
});

it("applies a pending credential-free manual describe after the provider key changes", async () => {
  let release!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { release = resolve; });
  const fetch: FetchLike = async url => url.endsWith("/models/describe") ? pending : new Response("{}", { status: 404 });
  const x = mountProviderSetup(reactive(decodeConfig(customAPIFixture())), { providerId: "d", fetch });
  wrappers.push(x.wrapper);
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  release(Response.json({ items: [{ id: "vendor/manual", context_limit: 64000, output_limit: 8000, match: "exact" }] }));
  await flushPromises();
  expect(x.wrapper.get<HTMLInputElement>("[data-row-context]").element.value).toBe("64000");
  expect(x.wrapper.get<HTMLInputElement>("[data-row-output]").element.value).toBe("8000");
});

it("ignores a late manual describe after the provider address changes", async () => {
  let release!: (response: Response) => void;
  const pending = new Promise<Response>(resolve => { release = resolve; });
  const fetch: FetchLike = async url => url.endsWith("/models/describe") ? pending : new Response("{}", { status: 404 });
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://one.invalid/v1");
  await x.wrapper.get("[data-manual-upstream]").setValue("vendor/manual");
  await x.wrapper.get("[data-manual-add]").trigger("click");
  await x.wrapper.get('input[name="base_url"]').setValue("https://two.invalid/v1");
  await flushPromises();
  release(Response.json({ items: [{ id: "vendor/manual", context_limit: 64000, output_limit: 2048, match: "exact" }] }));
  await flushPromises();
  expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("128000");
  expect((x.wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("32000");
});

it("falls back from provider zeros to catalog/default and leaves saved rows untouched", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const fetch: FetchLike = async url => {
    if (url.endsWith("/providers/c/models/refresh")) return Response.json(refreshReceipt("c", document.revision));
    if (url.includes("/providers/c/models/catalog")) return Response.json(catalogPage("c", document.revision, [wireItem({
      upstream_id: "vendor/zero", suggested_id: "zero", details: { ...declaredDetails, context_window: 0, max_output_tokens: 0 },
      catalog_match: "exact", context_limit: 8192, output_limit: null,
      source_metadata: { context_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" } },
    })]));
    throw new Error(`unexpected ${url}`);
  };
  const { wrapper, base } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await wrapper.get('input[name="model-zero"]').setValue(true);
  await flushPromises();
  expect((wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("8192");
  expect((wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("8192");
  expect(document.models.find(model => model.id === "small")).toMatchObject({ context_limit: 50000, output_limit: 5000 });
  expect(buildConfigPut(base, document).models.find(model => model.id === "zero")).toMatchObject({ context_limit: 8192, output_limit: 8192 });
});

it("applies batch limits only to selected editable rows", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const fetch: FetchLike = async url => url.endsWith("/models/refresh")
    ? Response.json(refreshReceipt("c", document.revision))
    : Response.json(catalogPage("c", document.revision, [
      wireItem({ upstream_id: "vendor/a", suggested_id: "a", context_limit: 8192, output_limit: 1024, catalog_match: "exact", source_metadata: { context_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" }, output_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" } } }),
      wireItem({ upstream_id: "vendor/b", suggested_id: "b", context_limit: 4096, output_limit: 512, catalog_match: "exact", source_metadata: { context_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" }, output_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" } } }),
    ]));
  const { wrapper } = mountProviderSetup(document, { providerId: "c", authType: "opencode", reference: "saved-key", fetch });
  wrappers.push(wrapper);
  await wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await wrapper.get('input[name="model-small"]').setValue(true);
  await wrapper.get('input[name="model-a"]').setValue(true);
  await flushPromises();
  await wrapper.get("[data-bulk-context]").setValue("64k");
  await wrapper.get("[data-bulk-output]").setValue("8k");
  await wrapper.get("[data-bulk-apply]").trigger("click");
  await flushPromises();
  expect((wrapper.get('[data-model-settings="a"] [data-row-context]').element as HTMLInputElement).value).toBe("64000");
  expect((wrapper.get('[data-model-settings="a"] [data-row-output]').element as HTMLInputElement).value).toBe("8000");
  // The saved shared row is not editable and keeps its own values.
  expect(document.models.find(model => model.id === "small")).toMatchObject({ context_limit: 50000, output_limit: 5000 });
  // The unselected catalog row was not changed.
  await wrapper.get('input[name="model-b"]').setValue(true);
  await flushPromises();
  expect((wrapper.get('[data-model-settings="b"] [data-row-context]').element as HTMLInputElement).value).toBe("4096");
  expect((wrapper.get('[data-model-settings="b"] [data-row-output]').element as HTMLInputElement).value).toBe("512");
});

it("consumes preview output_defaulted as a default capped by the catalog context", async () => {
  const fetch: FetchLike = async () => Response.json({ status: "loaded", total: 1, truncated: false, output_defaulted: true, items: [wireItem({
    upstream_id: "vendor/synth", suggested_id: "synth", context_limit: 8192, output_limit: 8192,
    catalog_match: "exact", source_metadata: { context_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" }, output_limit: { source: "catalog", status: "fresh", fetched_at: "2026-11-25T00:00:00Z" } },
  })] });
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="model-synth"]').setValue(true);
  await flushPromises();
  expect((x.wrapper.get("[data-row-context]").element as HTMLInputElement).value).toBe("8192");
  expect((x.wrapper.get("[data-row-output]").element as HTMLInputElement).value).toBe("8192");
  expect(x.wrapper.get('[data-model-settings="synth"]').text()).toContain("models.dev");
  expect(x.wrapper.get('[data-model-settings="synth"]').text()).toContain("默认");
});

it("parses k/M shorthand in editable row limits and keeps invalid text as an error", async () => {
  const document = reactive(decodeConfig(configFixture())) as ConfigDocument;
  const fetch: FetchLike = async () => Response.json({ status: "loaded", total: 1, truncated: false, items: [wireItem({ upstream_id: "vendor/short", suggested_id: "short", context_limit: 8192, output_limit: 1024 })] });
  const x = setup({ fetch });
  await x.wrapper.get('[data-provider-tile="protocol:openai-chat"]').trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="base_url"]').setValue("https://provider.invalid/v1");
  await x.wrapper.get('input[name="password"]').setValue("SYNTHETIC_KEY");
  await x.wrapper.get("[data-read-models]").trigger("click");
  await flushPromises();
  await x.wrapper.get('input[name="model-short"]').setValue(true);
  await flushPromises();
  await x.wrapper.get("[data-row-context]").setValue("96k");
  await x.wrapper.get("[data-row-output]").setValue("16k");
  await flushPromises();
  expect(x.document.models.find(model => model.id === "short")).toMatchObject({ context_limit: 96000, output_limit: 16000 });
  await x.wrapper.get("[data-row-context]").setValue("abc");
  await flushPromises();
  expect(x.wrapper.get("[data-models-invalid]").text()).toContain("上下文和输出上限");
});

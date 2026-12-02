// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { nextTick } from "vue";
import ModelImportDrawer from "../src/components/ModelImportDrawer.vue";
import type { ConfigDocument, ConfigProvider } from "../src/control/config-client";
import type { CatalogItem, CatalogItemDetails } from "../src/control/model-catalog-client";
import type { FetchLike } from "../src/control/api/client";

const revision = "a".repeat(64);
const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(wrapper => wrapper.unmount()); vi.useRealTimers(); });

const provider = (id: string, name: string): ConfigProvider => ({
  id, name, preset: "openrouter", protocol: "openai-chat", cache_ttl_seconds: 300,
  auth: { type: "api", has_key: true, key_hint: "safe" }, models: [],
});
const document = (providers: ConfigProvider[], models: { id: string; context_limit: number; output_limit: number }[] = []): ConfigDocument => ({
  router_version: 6, revision, providers, models, links: [], schedules: [], groups: [], max_concurrent_requests: 32,
  presets: [{ id: "openrouter", name: "OpenRouter", base_url: "https://openrouter.ai/api/v1", verified: true, models: [] }],
});
const detailsOf = (over: Partial<CatalogItemDetails> = {}): CatalogItemDetails => ({
  source: "provider", context_window: null, max_input_tokens: null, max_output_tokens: null,
  input_modalities: null, output_modalities: null, tools: null, vision: null, reasoning: null,
  comparison: { status: "unknown", official_provider: null, official_id: null, differing_fields: [], reference_source: "models.dev" },
  ...over,
});
const catalogItem = (upstream: string, extra: Partial<CatalogItem> = {}): CatalogItem => ({
  upstream_id: upstream, suggested_id: "model", importable: true, conflict: false, ambiguous: false,
  name: "目录名称", context_limit: 8192, output_limit: 1024,
  declared_capabilities: { tools: null, vision: null, reasoning: null }, source_metadata: {}, list_price: null, ...extra,
});
const page = (providerID: string, items: CatalogItem[], updatedAt = "2026-10-28T00:00:00Z") => ({
  provider: providerID, config_revision: revision, status: "loaded", updated_at: updatedAt,
  items, next_cursor: null, total: items.length, truncated: false,
});
const referenceItem = (upstream: string, suggested: string, name = "参考模型"): CatalogItem => ({
  upstream_id: upstream, suggested_id: suggested, importable: true, conflict: false, ambiguous: false,
  name, context_limit: null, output_limit: null,
  declared_capabilities: { tools: null, vision: null, reasoning: null },
  source_metadata: { upstream_id: { source: "catalog", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
  list_price: null,
});
const referencePage = (
  providerID: string, selection: string | null, items: CatalogItem[],
  over: Partial<ReturnType<typeof page>> & Record<string, unknown> = {},
) => ({
  ...page(providerID, items),
  list_source: "models.dev", reference_provider: selection,
  reference_updated_at: "2026-10-28T00:00:05Z", reference_version: "models.dev-2026-10-28",
  reference_providers: [{ id: "openrouter", name: "OpenRouter" }, { id: "deepseek", name: "DeepSeek" }],
  ...over,
});
const referenceSelect = (wrapper: ReturnType<typeof mount>) => wrapper.get<HTMLSelectElement>("[data-reference-select]");
const mounted = (props: { base: ConfigDocument; identity: string; fetch: FetchLike }) => {
  const wrapper = mount(ModelImportDrawer, { props: { busy: false, available: true, message: "", ...props } });
  wrappers.push(wrapper);
  return wrapper;
};

it("acquisition lists backend reference choices even when live rows win and sends only the selected reference directory", async () => {
  const base = document([provider("openrouter-main", "主账号"), provider("openrouter-backup", "备用账号")]);
  const calls: { method: string; url: string }[] = [];
  const fetch = vi.fn(async (url: string, init: { method: string }) => {
    calls.push({ method: init.method, url });
    if (init.method === "POST") return new Response(JSON.stringify({ provider: "openrouter-main", config_revision: revision, status: "loaded", updated_at: "2026-10-28T00:00:00Z", total: 1 }));
    const selected = new URL(url).searchParams.get("catalog_provider");
    return new Response(JSON.stringify(selected
      ? referencePage("openrouter-main", selected, [referenceItem("vendor/reference", "reference-model")], { reference_provider: selected, reference_version: "models.dev-v1" })
      : { ...page("openrouter-main", [catalogItem("vendor/live")]), list_source: "provider", reference_updated_at: "2026-10-28T00:00:00Z", reference_version: "models.dev-v1", reference_providers: [{ id: "openrouter", name: "OpenRouter" }, { id: "deepseek", name: "DeepSeek" }] }));
  });
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["vendor/live"]);
  const select = referenceSelect(w);
  expect(select.element.value).toBe("");
  expect(select.findAll("option").map(option => option.text())).toEqual(["自动匹配", "OpenRouter · openrouter", "DeepSeek · deepseek"]);
  expect(w.get<HTMLSelectElement>("[data-account-select]").element.value).toBe("openrouter-main");
  await w.get("article input[type=checkbox]").setValue(true);
  await w.get('[data-model-row="vendor/live"]').trigger("click");
  expect(w.text()).toContain("已选 1 个");

  await select.setValue("deepseek");
  await flushPromises();
  expect(w.get<HTMLSelectElement>("[data-account-select]").element.value).toBe("openrouter-main");
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["vendor/reference"]);
  expect(w.text()).toContain("已选 0 个");
  expect(w.find("[data-import-settings]").exists()).toBe(false);
  expect(w.get("[data-reference-unverified]").text()).toContain("参考目录；当前账号可用性未验证");
  expect(w.get("[data-reference-meta]").text()).toContain("models.dev 参考");
  expect(w.get("[data-reference-meta]").text()).toContain("models.dev-v1");
  expect(calls.at(-1)!.method).toBe("GET");
  expect(calls.at(-1)!.url).toContain("/providers/openrouter-main/models/catalog");
  expect(calls.at(-1)!.url).toContain("catalog_provider=deepseek");

  await w.get("[data-refresh]").trigger("click");
  await flushPromises();
  const refresh = calls.find(call => call.method === "POST" && call.url.includes("/models/refresh"));
  expect(refresh?.url).toContain("/providers/openrouter-main/models/refresh");
  expect(refresh?.url).not.toContain("catalog_provider");
  expect(calls.at(-1)!.url).toContain("catalog_provider=deepseek");
});

it("acquisition imports reference-only rows with GUI defaults and never borrows capabilities", async () => {
  const base = document([provider("openrouter-main", "主账号")]);
  const reference = referenceItem("vendor/reference", "reference-model");
  const fetch = async () => new Response(JSON.stringify({
    ...referencePage("openrouter-main", null, [reference], { reference_provider: "openrouter", reference_updated_at: "2026-10-28T00:00:05Z" }),
    updated_at: null,
  }));
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  const panel = w.get('[data-model-detail="vendor/reference"]');
  expect(panel.get("[data-reference-unverified]").text()).toContain("参考目录；当前账号可用性未验证");
  expect(panel.get("[data-provider-details]").text()).toContain("参考目录不含服务商能力信息");
  expect(panel.text()).toContain("未提供");
  expect(panel.find('[data-fill="context"]').exists()).toBe(false);
  const box = w.get('[aria-label="导入 vendor/reference"]');
  expect(box.attributes("disabled")).toBeUndefined();
  await box.setValue(true);
  const apply = w.findAll("button").find(button => button.text() === "导入")!;
  // A reference directory has no limits, so the GUI defaults make it saveable
  // without typing and label both values 默认.
  expect(apply.attributes("disabled")).toBeUndefined();
  const settings = w.get("[data-import-settings]");
  expect(settings.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("128000");
  expect(settings.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("32000");
  expect(settings.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(settings.get('[data-limit-origin="output"]').text()).toBe("默认");
  await w.get("form").trigger("submit");
  const saved = w.emitted("save")![0][0] as ConfigDocument;
  expect(saved.providers.find(item => item.id === "openrouter-main")?.models).toEqual([{ model: "reference-model", upstream: "vendor/reference", declared_capabilities: { tools: null, images: null, reasoning: null } }]);
  expect(saved.models.find(model => model.id === "reference-model")).toEqual({ id: "reference-model", context_limit: 128000, output_limit: 32000 });
});

it("acquisition keeps a failed provider refresh prominent while the reference fallback loads and its success age does not advance", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
  vi.setSystemTime(new Date("2026-10-28T00:00:05Z"));
  const base = document([provider("openrouter-main", "主账号")]);
  let refreshed = false;
  const fetch = vi.fn(async (_url: string, init: { method: string }) => {
    if (init.method === "POST") {
      if (_url.includes("/api/v3/catalog/refresh")) return new Response(JSON.stringify({ status: "loaded", updated_at: "2026-10-29T00:00:00Z", revision: "b".repeat(64) }));
      refreshed = true;
      return new Response("", { status: 401 });
    }
    return new Response(JSON.stringify(refreshed
      ? { ...referencePage("openrouter-main", null, [referenceItem("vendor/reference", "reference-model")], { reference_updated_at: "2026-10-29T00:00:00Z" }), updated_at: "2026-10-28T00:00:00Z" }
      : { ...page("openrouter-main", [catalogItem("vendor/live")]), list_source: "provider", reference_updated_at: "2026-10-28T00:00:00Z", reference_version: "models.dev-v1", reference_providers: [{ id: "openrouter", name: "OpenRouter" }] }));
  });
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  expect(w.get("[data-catalog-age]").text()).toContain("5 秒前");
  vi.advanceTimersByTime(60_000);
  await nextTick();
  expect(w.get("[data-catalog-age]").text()).toContain("1 分钟前");
  await w.get("[data-refresh]").trigger("click");
  await flushPromises();
  const error = w.get("[data-provider-refresh-error]");
  expect(error.text()).toContain("401");
  expect(w.get("[data-catalog-age]").text()).toContain("1 分钟前");
  expect(w.get<HTMLInputElement>('article input[type=checkbox]').attributes("disabled")).toBeUndefined();
  expect(w.get("[data-reference-unverified]").text()).toContain("参考目录；当前账号可用性未验证");
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  await w.get("article input[type=checkbox]").setValue(true);
  const limits = w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]');
  await limits[0]!.setValue("2048");
  await limits[1]!.setValue("256");
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
  await w.get("[data-refresh-reference]").trigger("click");
  await flushPromises();
  expect(w.get("[data-provider-refresh-error]").text()).toContain("401");
  expect(w.get("[data-catalog-age]").text()).toContain("1 分钟前");
});

it("acquisition resets the reference choice and checked rows on an account switch or a new config epoch", async () => {
  const base = document([provider("openrouter-main", "主账号"), provider("openrouter-backup", "备用账号")]);
  const calls: string[] = [];
  const fetch = vi.fn(async (url: string, init: { method: string }) => {
    calls.push(`${init.method} ${url}`);
    const account = url.includes("/openrouter-backup/") ? "openrouter-backup" : "openrouter-main";
    return new Response(JSON.stringify({
      ...page(account, [catalogItem("vendor/model")]),
      list_source: "provider", reference_updated_at: "2026-10-28T00:00:00Z", reference_version: "models.dev-v1",
      reference_providers: [{ id: "deepseek", name: "DeepSeek" }],
    }));
  });
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  await referenceSelect(w).setValue("deepseek");
  await flushPromises();
  expect(referenceSelect(w).element.value).toBe("deepseek");
  await w.get<HTMLSelectElement>("[data-account-select]").setValue("openrouter-backup");
  await flushPromises();
  expect(referenceSelect(w).element.value).toBe("");
  expect(calls.at(-1)).toContain("/providers/openrouter-backup/models/catalog");
  expect(calls.at(-1)).not.toContain("catalog_provider");
  await referenceSelect(w).setValue("deepseek");
  await flushPromises();
  await w.setProps({ identity: "newEpoch/" + revision });
  await flushPromises();
  expect(referenceSelect(w).element.value).toBe("");
  expect(calls.at(-1)).not.toContain("catalog_provider");
  expect(w.find("[data-provider-refresh-error]").exists()).toBe(false);
});

it("acquisition resets accumulated rows, checked rows, detail and cursor when a page changes source", async () => {
  const base = document([provider("openrouter-main", "主账号")]);
  let call = 0;
  const fetch = async (_url: string) => {
    call++;
    if (call === 1) return new Response(JSON.stringify({
      ...page("openrouter-main", [catalogItem("vendor/live")]),
      list_source: "provider", next_cursor: "c1", reference_updated_at: "2026-10-28T00:00:00Z",
      reference_version: "models.dev-v1", reference_providers: [{ id: "deepseek", name: "DeepSeek" }],
    }));
    return new Response(JSON.stringify(referencePage("openrouter-main", null, [referenceItem("vendor/reference", "reference-model")], { reference_version: "models.dev-v2" })));
  };
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get("article input[type=checkbox]").setValue(true);
  await w.get('[data-model-row="vendor/live"]').trigger("click");
  expect(w.text()).toContain("已选 1 个");
  await w.findAll("button").find(button => button.text() === "加载下一页")!.trigger("click");
  await flushPromises();
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["vendor/reference"]);
  expect(w.text()).toContain("已选 0 个");
  expect(w.find("[data-import-settings]").exists()).toBe(false);
  expect(w.find('[data-model-row="vendor/live"]').exists()).toBe(false);
  expect(w.get("[data-reference-unverified]").text()).toContain("参考目录；当前账号可用性未验证");
  expect(w.findAll("button").some(button => button.text() === "加载下一页")).toBe(false);
});

it("acquisition leaves old Core pages without reference fields unchanged and offers the existing reference update", async () => {
  const base = document([provider("openrouter-main", "主账号")]);
  const w = mounted({ base, identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [catalogItem("vendor/model")]))) });
  await flushPromises();
  expect(w.find("[data-reference-select]").exists()).toBe(false);
  expect(w.find("[data-reference-meta]").exists()).toBe(false);
  expect(w.find("[data-reference-unverified]").exists()).toBe(false);
  expect(w.get("[data-reference-empty]").text()).toBe("更新 models.dev 参考");
  expect(w.get("[data-refresh-reference]").text()).toBe("更新 models.dev 参考");
});

it("acquisition labels the OpenDesign pinned plugin source and its fixed version without an age", async () => {
  const base = document([provider("openrouter-main", "主账号")]);
  const version = "0.1.13+commit397da020de21218dd01916cc22500d8b92a17007";
  const w = mounted({ base, identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(referencePage("openrouter-main", null, [referenceItem("vendor/reference", "reference-model")], { list_source: "opendesign-plugin", reference_provider: null, reference_updated_at: null, reference_version: version, reference_providers: [] }))) });
  await flushPromises();
  expect(w.find("[data-reference-select]").exists()).toBe(false);
  const meta = w.get("[data-reference-meta]");
  expect(meta.text()).toContain("OpenDesign");
  expect(meta.text()).toContain(version);
  expect(meta.text()).toContain("无更新时间");
  expect(meta.text()).toContain("运行时 Key");
  expect(meta.text()).toContain("控制 Key");
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  expect(w.get("[data-reference-unverified]").text()).toContain("参考目录；当前账号可用性未验证");
});

it("acquisition deduplicates saved service accounts, keeps a valid target and imports only that provider", async () => {
  const base = document([provider("openrouter-main", "主账号"), provider("openrouter-backup", "备用账号")]);
  const fetch = vi.fn(async (url: string, init: { method: string }) => {
    if (init.method === "POST") return new Response(JSON.stringify({ provider: "openrouter-backup", config_revision: revision, status: "loaded", updated_at: "2026-10-28T00:00:00Z", total: 1 }));
    const target = url.includes("/openrouter-backup/") ? "openrouter-backup" : "openrouter-main";
    return new Response(JSON.stringify(page(target, [catalogItem("vendor/model")])));
  });
  const w = mounted({ base, identity: "epoch/" + revision, fetch });
  await flushPromises();
  expect(w.findAll("[data-provider-group]")).toHaveLength(1);
  expect(w.get("[data-provider-group]").text()).toBe("OpenRouter2");
  const account = w.get<HTMLSelectElement>("[data-account-select]");
  expect(account.element.value).toBe("openrouter-main");
  expect(account.findAll("option").map(option => option.text())).toEqual(["主账号", "备用账号"]);
  await account.setValue("openrouter-backup");
  await flushPromises();
  expect(w.get<HTMLSelectElement>("[data-account-select]").element.value).toBe("openrouter-backup");
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["vendor/model"]);

  await w.get('[data-model-row="vendor/model"]').trigger("click");
  expect(w.find("[data-import-settings]").exists()).toBe(false);
  await w.get("article input[type=checkbox]").setValue(true);
  expect(w.find("[data-import-settings]").exists()).toBe(true);
  await w.get('[data-fill="context-reference"]').trigger("click");
  await w.get('[data-fill="output-reference"]').trigger("click");
  await w.get("form").trigger("submit");
  const saved = w.emitted("save")![0][0] as ConfigDocument;
  expect(saved.providers.find(item => item.id === "openrouter-backup")?.models).toEqual([{ model: "model", upstream: "vendor/model", declared_capabilities: { tools: null, images: null, reasoning: null } }]);
  expect(saved.providers.find(item => item.id === "openrouter-main")?.models).toEqual([]);
});

it("acquisition ignores a late catalog result after the target account changes", async () => {
  let release!: (response: Response) => void;
  const fetch = vi.fn(async (url: string) => {
    if (url.includes("/openrouter-main/")) return new Promise<Response>(resolve => { release = resolve; });
    return new Response(JSON.stringify(page("openrouter-backup", [catalogItem("backup/model", { suggested_id: "backup-model" })])));
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号"), provider("openrouter-backup", "备用账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get("[data-account-select]").setValue("openrouter-backup");
  await flushPromises();
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["backup/model"]);
  release(new Response(JSON.stringify(page("openrouter-main", [catalogItem("main/model")]))));
  await flushPromises();
  expect(w.findAll("[data-model-row]").map(row => row.attributes("data-model-row"))).toEqual(["backup/model"]);
  expect(w.text()).not.toContain("main/model");
});

it("acquisition refresh spin and live last-success age survive a failed refresh without advancing", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
  vi.setSystemTime(new Date("2026-10-28T00:00:05Z"));
  let release!: (response: Response) => void;
  const fetch = vi.fn(async (_url: string, init: { method: string }) => {
    if (init.method === "POST") return new Promise<Response>(resolve => { release = resolve; });
    return new Response(JSON.stringify(page("openrouter-main", [catalogItem("vendor/model")])));
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  expect(w.get("[data-catalog-age]").text()).toContain("5 秒前");
  vi.advanceTimersByTime(60_000);
  await nextTick();
  expect(w.get("[data-catalog-age]").text()).toContain("1 分钟前");
  await w.get("[data-refresh]").trigger("click");
  await nextTick();
  expect(w.get("[data-refresh]").attributes("disabled")).toBeDefined();
  expect(w.get("[data-refresh] svg").classes()).toContain("spin");
  release(new Response("", { status: 500 }));
  await flushPromises();
  expect(w.get("[data-refresh]").attributes("aria-busy")).toBe("false");
  expect(w.get("[data-refresh] svg").classes()).not.toContain("spin");
  expect(w.get("[data-catalog-age]").text()).toContain("1 分钟前");
  expect(w.find("[data-stale-cache]").exists()).toBe(true);
});

it("acquisition offers a separate models.dev reference refresh without refreshing the provider list or advancing its age", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
  vi.setSystemTime(new Date("2026-10-28T00:00:05Z"));
  const calls: string[] = [];
  const fetch = vi.fn(async (url: string, init: { method: string }) => {
    calls.push(`${init.method} ${url}`);
    if (url.includes("/api/v3/catalog/refresh")) return new Response(JSON.stringify({ status: "loaded", updated_at: "2026-10-29T00:00:00Z", revision: "b".repeat(64) }));
    return new Response(JSON.stringify(page("openrouter-main", [catalogItem("vendor/model")])));
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  const tools = [...w.get(".ma-tools").element.children].map(node => node.hasAttribute("data-model-search") ? "search" : node.hasAttribute("data-catalog-age") ? "age" : node.tagName === "DETAILS" ? "more" : "refresh");
  expect(tools).toEqual(["search", "age", "refresh", "more"]);
  expect(w.get("[data-refresh]").classes()).toContain("icon-button");
  expect(w.get(".acq-menu summary").classes()).toContain("icon-button");
  expect(w.find("[data-account-select]").exists()).toBe(false);
  expect(w.get("[data-catalog-age]").text()).toContain("5 秒前");
  const reference = w.get("[data-refresh-reference]");
  expect(reference.element.closest("details")).not.toBeNull();
  expect(reference.text()).toBe("更新 models.dev 参考");
  await reference.trigger("click");
  await flushPromises();
  expect(calls.some(call => call.startsWith("POST ") && call.includes("/api/v3/catalog/refresh"))).toBe(true);
  expect(calls.some(call => call.includes("/models/refresh"))).toBe(false);
  expect(w.get("[data-catalog-age]").text()).toContain("5 秒前");
  expect(w.get("[data-refresh]").attributes("aria-busy")).toBe("false");
  expect(w.get("[data-refresh] svg").classes()).not.toContain("spin");
  expect(w.get("[data-refresh-reference]").attributes("aria-busy")).toBe("false");
});

it("acquisition detail uses only the exact provider row and warns only on known differences", async () => {
  const details: CatalogItemDetails = {
    source: "provider", context_window: 0, max_input_tokens: null, max_output_tokens: 0,
    input_modalities: [], output_modalities: ["text"], tools: false, vision: null, reasoning: true,
    comparison: { status: "different", official_provider: "vendor", official_id: "vendor/known", differing_fields: ["tools"], reference_source: "models.dev" },
  };
  const known = catalogItem("vendor/known", { name: "目录名称", context_limit: 9999, output_limit: 777, details, source_metadata: { name: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" }, details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } } });
  const unknown = catalogItem("vendor/unknown", { name: "未知声明", suggested_id: "unknown", importable: false, context_limit: 1234, output_limit: 321 });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [known, unknown]))) });
  await flushPromises();

  expect(w.get('[aria-label="导入 vendor/unknown"]').attributes("disabled")).toBeDefined();
  expect(w.find('[data-detail-warning="vendor/unknown"]').exists()).toBe(false);
  await w.get('[data-model-row="vendor/known"]').trigger("click");
  const knownPanel = w.get('[data-model-detail="vendor/known"]');
  expect(knownPanel.get("[data-exact-provider-id]").text()).toBe("vendor/known");
  expect(knownPanel.get("[data-source-note]").attributes("title")).toContain("名称来自该服务商列表，仅用于显示");
  expect(knownPanel.get('[data-fact="输入"]').text()).toBe("无");
  expect(knownPanel.get('[data-fact="上下文"]').text()).toBe("0");
  expect(knownPanel.get('[data-fact="最大输入"]').text()).toBe("未提供");
  expect(knownPanel.get("[data-provider-details]").text()).toContain("不支持");
  expect(knownPanel.get("[data-provider-details]").text()).not.toContain("9,999");
  expect(knownPanel.get("[data-provider-details]").text()).not.toContain("777");
  expect(knownPanel.get("[data-reference-baseline]").text()).toBe("与官方 vendor/known 不同：工具");
  const warning = w.get('[data-detail-warning="vendor/known"]');
  expect(warning.attributes("title")).toContain("models.dev");
  expect(warning.attributes("title")).toContain("vendor/known");

  await w.get('[data-model-row="vendor/unknown"]').trigger("click");
  const unknownPanel = w.get('[data-model-detail="vendor/unknown"]');
  expect(unknownPanel.get("[data-source-note]").attributes("title")).toContain("名称仅用于显示");
  expect(unknownPanel.get("[data-provider-details]").text()).toBe("服务商没有提供能力信息");
  expect(unknownPanel.find("[data-comparison-status]").exists()).toBe(false);
  expect(unknownPanel.get("[data-provider-details]").text()).not.toContain("1,234");
  expect(unknownPanel.get("[data-provider-details]").text()).not.toContain("321");
  expect(w.find('[data-detail-warning="vendor/unknown"]').exists()).toBe(false);
});

it("acquisition rows show the display name, a plain ID only when it differs, and keep the ID tail", async () => {
  const items = [
    catalogItem("anthropic/claude-sonnet-4.5", { suggested_id: "claude-sonnet-4-5", name: "Anthropic: Claude Sonnet 4.5" }),
    catalogItem("qwen/qwen3-coder:free", { suggested_id: "qwen3-coder-free", name: "Other: Qwen3 Coder (free)" }),
    catalogItem("deepseek-v4-pro", { suggested_id: "deepseek-v4-pro", name: "DeepSeek-V4-Pro" }),
    catalogItem("mistral/mistral-large-4", { suggested_id: "mistral-large-4", name: "Mistral: Mistral Large 4" }),
  ];
  const base = document([provider("openrouter-main", "主账号")]);
  base.providers.push({ id: "lab", name: "本地实验", preset: null, protocol: "openai-chat", base_url: "http://127.0.0.1:1234/v1", cache_ttl_seconds: 0, auth: { type: "api", has_key: true, key_hint: "safe" }, models: [] });
  const w = mounted({ base, identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", items))) });
  await flushPromises();
  expect(w.findAll("[data-provider-group]").map(node => node.text())).toEqual(["OpenRouter", "本地实验"]);
  expect(w.find("[data-vendor-head]").exists()).toBe(false);
  expect(w.get('[data-model-row="anthropic/claude-sonnet-4.5"] .ma-name').text()).toBe("Claude Sonnet 4.5");
  // A prefix that does not match the logo's vendor stays.
  expect(w.get('[data-model-row="qwen/qwen3-coder:free"] .ma-name').text()).toBe("Other: Qwen3 Coder (free)");
  expect(w.get('[data-model-row="qwen/qwen3-coder:free"] .acq-id-tail').text()).toBe("coder:free");
  expect(w.find('[data-model-row="deepseek-v4-pro"] .acq-id').exists()).toBe(false);
  expect(w.get('[data-model-row="mistral/mistral-large-4"] .ma-name').text()).toBe("Mistral Large 4");
  expect(w.get('[data-model-row="mistral/mistral-large-4"] .acq-id-tail').text()).toBe("al-large-4");
  expect(w.get('[data-panel="empty"]').text()).toBe("选择一个模型查看详情");
  expect(w.find("[data-stale-cache]").exists()).toBe(false);
});

it("acquisition prefills editable limits from a fresh provider declaration and keeps them editable", async () => {
  const live = catalogItem("vendor/detail", {
    name: "明细模型", suggested_id: "detail-model", context_limit: null, output_limit: null,
    details: detailsOf({ context_window: 128000, max_output_tokens: 8192 }),
    source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [live]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/detail"]').trigger("click");
  expect(w.get('[data-fact="上下文"]').text()).toBe("125K");
  await w.get('[aria-label="导入 vendor/detail"]').setValue(true);
  const settings = w.get("[data-import-settings]");
  const [context, output] = settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]');
  // The provider declared both limits for this exact row, so a new entry opens
  // with them already editable and import enabled; nothing has to be retyped.
  expect(context!.element.value).toBe("128000");
  expect(output!.element.value).toBe("8192");
  expect(settings.find('[data-fill="context"]').exists()).toBe(false);
  expect(settings.find('[data-fill="output"]').exists()).toBe(false);
  expect(settings.find("[data-limit-help]").exists()).toBe(false);
  const apply = w.findAll("button").find(button => button.text() === "导入")!;
  expect(apply.attributes("disabled")).toBeUndefined();
  // A manual correction survives and only offers the provider value back.
  await context!.setValue("64000");
  await flushPromises();
  expect(apply.attributes("disabled")).toBeUndefined();
  expect(settings.get('[data-fill="context"]').text()).toBe("填入 125K");
  expect(settings.get('[data-fill="context"]').attributes("title")).toContain("服务商声明的上下文窗口");
  await w.get("form").trigger("submit");
  const saved = w.emitted("save")![0][0] as ConfigDocument;
  expect(saved.models.find(model => model.id === "detail-model")).toEqual({ id: "detail-model", context_limit: 64000, output_limit: 8192 });
});

it("acquisition keeps an explicit provider zero visible as unusable instead of borrowing the catalog limit", async () => {
  const live = catalogItem("vendor/zero", {
    suggested_id: "zero-model", context_limit: 9999, output_limit: 777,
    details: detailsOf({ context_window: 0, max_output_tokens: 4096 }),
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [live]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/zero"]').trigger("click");
  expect(w.get('[data-fact="上下文"]').text()).toBe("0");
  await w.get('[aria-label="导入 vendor/zero"]').setValue(true);
  const settings = w.get("[data-import-settings]");
  expect(settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').map(input => input.element.value)).toEqual(["128000", "4096"]);
  expect(settings.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(settings.find('[data-limit-note="context"]').exists()).toBe(false);
  expect(settings.find('[data-fill="context"]').exists()).toBe(false);
  expect(settings.find('[data-fill="output"]').exists()).toBe(false);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
  await w.get("form").trigger("submit");
  const saved = w.emitted("save")![0][0] as ConfigDocument;
  expect(saved.models.find(model => model.id === "zero-model")).toEqual({ id: "zero-model", context_limit: 128000, output_limit: 4096 });
});

it("acquisition keeps a manually edited limit across row selection and offers an input cap on request", async () => {
  const first = catalogItem("vendor/first", { suggested_id: "first-model", details: detailsOf({ context_window: 128000, max_output_tokens: 4096 }) });
  const second = catalogItem("vendor/second", { suggested_id: "second-model", details: detailsOf({ max_input_tokens: 64000, max_output_tokens: 2048 }) });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [first, second]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/first"]').trigger("click");
  await w.get('[aria-label="导入 vendor/first"]').setValue(true);
  await w.get('[aria-label="导入 vendor/second"]').setValue(true);
  const context = w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]')[0]!;
  await context.setValue("48000");
  await w.get('[data-model-row="vendor/second"]').trigger("click");
  const settings = w.get("[data-import-settings]");
  // The provider declared only an input cap: it stays a separate explicit
  // action and never becomes the context window, which is still missing.
  expect(settings.find('[data-fill="context"]').exists()).toBe(false);
  expect(settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]')[0]!.element.value).toBe("128000");
  expect(settings.get<HTMLInputElement>('[data-limit="input"]').element.value).toBe("");
  expect(settings.get('[data-fill="input"]').text()).toBe("填入最大输入 64K");
  expect(settings.get('[data-limit-note="input"]').text()).toContain("不是完整上下文窗口");
  await w.get('[data-model-row="vendor/first"]').trigger("click");
  expect(w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]')[0]!.element.value).toBe("48000");
  expect(w.get("[data-import-settings]").find('[data-fill="context"]').text()).toBe("填入 125K");
});

it("acquisition applies a provider input cap only on request and saves it to the instance spec", async () => {
  const live = catalogItem("vendor/input", {
    suggested_id: "input-model", context_limit: 128000, output_limit: 8192,
    details: detailsOf({ context_window: 128000, max_input_tokens: 64000, max_output_tokens: 8192 }),
    source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
  });
  const plain = catalogItem("vendor/plain", {
    suggested_id: "plain-model", context_limit: 32768, output_limit: 4096,
    details: detailsOf({ context_window: 32768, max_input_tokens: 16000, max_output_tokens: 4096 }),
    source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [live, plain]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/input"]').trigger("click");
  await w.get('[aria-label="导入 vendor/input"]').setValue(true);
  await w.get('[aria-label="导入 vendor/plain"]').setValue(true);
  const settings = w.get("[data-import-settings]");
  const input = settings.get<HTMLInputElement>('[data-limit="input"]');
  // The total window still comes only from context_window; an input cap is not
  // a total window, is never prefilled, and is not written to the global model.
  expect(settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2).map(field => field.element.value)).toEqual(["128000", "8192"]);
  expect(input.element.value).toBe("");
  expect(settings.find('[data-fill="input"]').text()).toBe("填入最大输入 64K");
  expect(settings.find('[data-fill="input"]').attributes("title")).toContain("不是完整上下文窗口");
  expect(settings.get('[data-limit-note="input"]').text()).toContain("不是完整上下文窗口");
  expect(settings.get('[data-limit-note="input"]').text()).toContain("不会自动");
  await settings.get('[data-fill="input"]').trigger("click");
  await flushPromises();
  expect(input.element.value).toBe("64000");
  expect(settings.find('[data-limit-note="input"]').exists()).toBe(false);
  // The apply action is still a required explicit step; an out-of-range cap
  // keeps the import disabled and says why.
  await input.setValue("128001");
  await flushPromises();
  expect(settings.get('[data-limit-note="range"]').text()).toContain("输入上限不能大于上下文上限");
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeDefined();
  await input.setValue("64000");
  await flushPromises();
  await w.get("form").trigger("submit");
  const saved = w.emitted("save")![0][0] as ConfigDocument;
  expect(saved.models.find(model => model.id === "input-model")).toEqual({ id: "input-model", context_limit: 128000, output_limit: 8192 });
  expect(saved.models.find(model => model.id === "plain-model")).toEqual({ id: "plain-model", context_limit: 32768, output_limit: 4096 });
  const applied = saved.providers.find(item => item.id === "openrouter-main")!.models.find(m => m.model === "input-model")!;
  expect(applied.spec).toEqual({ context_limit: 128000, output_limit: 8192, tools: true, input_limit: 64000 });
  // A row the user did not apply an input cap to keeps no spec at all.
  expect(saved.providers.find(item => item.id === "openrouter-main")!.models.find(m => m.model === "plain-model")!).not.toHaveProperty("spec");
});

it("acquisition falls back to defaults from a stale provider cache and keeps the explicit fill", async () => {
  vi.useFakeTimers({ toFake: ["Date", "setInterval", "clearInterval"] });
  vi.setSystemTime(new Date("2026-10-28T02:00:00Z"));
  const live = catalogItem("vendor/stale", {
    suggested_id: "stale-model", context_limit: null, output_limit: null,
    details: detailsOf({ context_window: 128000, max_output_tokens: 4096 }),
    source_metadata: { details: { source: "provider", status: "stale", fetched_at: "2026-10-28T00:00:00Z" } },
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify({ ...page("openrouter-main", [live]), status: "expired" })) });
  await flushPromises();
  await w.get('[data-model-row="vendor/stale"]').trigger("click");
  await w.get('[aria-label="导入 vendor/stale"]').setValue(true);
  const settings = w.get("[data-import-settings]");
  // An unusable stale declaration falls through to the GUI defaults.
  expect(settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(settings.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(settings.find('[data-limit-note="context"]').exists()).toBe(false);
  // The explicit stale provider fill remains available for output.
  expect(settings.get('[data-fill="output"]').attributes("title")).toContain("缓存可能已过期");
  await settings.get('[data-fill="output"]').trigger("click");
  await flushPromises();
  expect(settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]')[1]!.element.value).toBe("4096");
});

it("acquisition explains an acquired pair whose output exceeds the context instead of silently disabling import", async () => {
  const live = catalogItem("vendor/mismatch", {
    suggested_id: "mismatch-model", context_limit: null, output_limit: null,
    details: detailsOf({ context_window: 8192, max_output_tokens: 16384 }),
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [live]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/mismatch"]').trigger("click");
  await w.get('[aria-label="导入 vendor/mismatch"]').setValue(true);
  const settings = w.get("[data-import-settings]");
  const [context, output] = settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]');
  expect(context!.element.value).toBe("8192");
  expect(output!.element.value).toBe("16384");
  expect(settings.get('[data-limit-note="range"]').text()).toContain("输出上限不能大于上下文上限");
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeDefined();
  await output!.setValue("4096");
  await flushPromises();
  expect(settings.find('[data-limit-note="range"]').exists()).toBe(false);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
});

it("acquisition recomputes only untouched prefilled limits after a successful provider refresh", async () => {
  let refreshed = false;
  const fetch = vi.fn(async (_url: string, init: { method: string }) => {
    if (init.method === "POST") {
      refreshed = true;
      return new Response(JSON.stringify({ provider: "openrouter-main", config_revision: revision, status: "loaded", updated_at: "2026-10-28T00:00:01Z", total: 4 }));
    }
    const details = refreshed
      ? detailsOf({ context_window: 8192, max_output_tokens: 1024 })
      : detailsOf({ context_window: 65536, max_output_tokens: 4096 });
    const item = (upstream: string, suggested: string) => catalogItem(upstream, {
      suggested_id: suggested, context_limit: null, output_limit: null, details,
      source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
    });
    return new Response(JSON.stringify(page("openrouter-main", [
      item("vendor/auto", "auto-model"), item("vendor/manual", "manual-model"), item("vendor/cleared", "cleared-model"), item("vendor/picked", "picked-model"),
    ])));
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  const open = async (id: string) => { await w.get(`[data-model-row="${id}"]`).trigger("click"); };
  const check = async (id: string) => { await w.get(`[aria-label="导入 ${id}"]`).setValue(true); };
  const numbers = () => w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2);
  await open("vendor/auto"); await check("vendor/auto");
  expect(numbers().map(input => input.element.value)).toEqual(["65536", "4096"]);
  await open("vendor/manual"); await check("vendor/manual");
  await numbers()[0]!.setValue("32000");
  await numbers()[1]!.setValue("2048");
  await open("vendor/cleared"); await check("vendor/cleared");
  await numbers()[0]!.setValue("");
  await open("vendor/picked"); await check("vendor/picked");
  await numbers()[0]!.setValue("32000");
  await w.get('[data-fill="context"]').trigger("click");
  await flushPromises();
  expect(numbers().map(input => input.element.value)).toEqual(["65536", "4096"]);
  await w.get("[data-refresh]").trigger("click");
  await flushPromises();
  await open("vendor/auto");
  expect(numbers().map(input => input.element.value)).toEqual(["8192", "1024"]);
  await open("vendor/manual");
  expect(numbers().map(input => input.element.value)).toEqual(["32000", "2048"]);
  await open("vendor/cleared");
  // The cleared field is an explicit manual value; the untouched output follows the refresh.
  expect(numbers().map(input => input.element.value)).toEqual(["", "1024"]);
  await open("vendor/picked");
  // An explicit primary fill is a user decision even though the refresh changed the provider value.
  expect(numbers().map(input => input.element.value)).toEqual(["65536", "1024"]);
});

it("acquisition keeps saved limits unchanged and never overwrites them with a refresh", async () => {
  let refreshed = false;
  const savedProvider = provider("openrouter-main", "主账号");
  savedProvider.models = [{ model: "saved-model", upstream: "vendor/saved", declared_capabilities: { tools: null, images: null, reasoning: null } }];
  const fetch = vi.fn(async (_url: string, init: { method: string }) => {
    if (init.method === "POST") {
      refreshed = true;
      return new Response(JSON.stringify({ provider: "openrouter-main", config_revision: revision, status: "loaded", updated_at: "2026-10-28T00:00:01Z", total: 1 }));
    }
    return new Response(JSON.stringify(page("openrouter-main", [catalogItem("vendor/saved", {
      suggested_id: "saved-model", context_limit: null, output_limit: null,
      details: detailsOf(refreshed ? { context_window: 8192, max_output_tokens: 1024 } : { context_window: 65536, max_output_tokens: 4096 }),
      source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
    })])));
  });
  const w = mounted({ base: document([savedProvider], [{ id: "saved-model", context_limit: 50000, output_limit: 2000 }]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/saved"]').trigger("click");
  await w.get('[aria-label="导入 vendor/saved"]').setValue(true);
  const numbers = () => w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2);
  expect(numbers().map(input => input.element.value)).toEqual(["50000", "2000"]);
  expect(w.find("[data-import-settings]").text()).toContain("已有模型");
  await w.get("[data-refresh]").trigger("click");
  await flushPromises();
  expect(numbers().map(input => input.element.value)).toEqual(["50000", "2000"]);
});

it("acquisition drops automatic limits on conflict, stale or missing refresh data and keeps explicit fill available", async () => {
  let refreshed = false;
  const providerItem = (upstream: string, suggested: string, details: CatalogItemDetails, extra: Partial<CatalogItem> = {}) => catalogItem(upstream, {
    suggested_id: suggested, context_limit: null, output_limit: null, details,
    source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } }, ...extra,
  });
  const first = [
    providerItem("vendor/conflict", "conflict-model", detailsOf({ context_window: 65536, max_output_tokens: 4096 })),
    providerItem("vendor/stale", "stale-model", detailsOf({ context_window: 32768, max_output_tokens: 2048 })),
    providerItem("vendor/missing", "missing-model", detailsOf({ context_window: 16384, max_output_tokens: 1024 })),
  ];
  const next = [
    providerItem("vendor/conflict", "conflict-model", detailsOf({ context_window: 65536, max_output_tokens: 4096 }), { conflict: true }),
    providerItem("vendor/stale", "stale-model", detailsOf({ context_window: 32768, max_output_tokens: 2048 }), { source_metadata: { details: { source: "provider", status: "stale", fetched_at: "2026-10-28T00:00:00Z" } } }),
    catalogItem("vendor/missing", { suggested_id: "missing-model", context_limit: null, output_limit: null, details: undefined }),
  ];
  const fetch = vi.fn(async (_url: string, init: { method: string }) => {
    if (init.method === "POST") {
      refreshed = true;
      return new Response(JSON.stringify({ provider: "openrouter-main", config_revision: revision, status: "loaded", updated_at: "2026-10-28T00:00:01Z", total: 3 }));
    }
    return new Response(JSON.stringify(page("openrouter-main", refreshed ? next : first)));
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  const open = async (id: string) => { await w.get(`[data-model-row="${id}"]`).trigger("click"); };
  const check = async (id: string) => { await w.get(`[aria-label="导入 ${id}"]`).setValue(true); };
  const numbers = () => w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2);
  for (const [id, context, output] of [["vendor/conflict", "65536", "4096"], ["vendor/stale", "32768", "2048"], ["vendor/missing", "16384", "1024"]]) {
    await open(id!); await check(id!);
    expect(numbers().map(input => input.element.value)).toEqual([context, output]);
    await w.get(`[aria-label="导入 ${id}"]`).setValue(false);
  }
  await w.get("[data-refresh]").trigger("click");
  await flushPromises();
  await open("vendor/conflict"); await check("vendor/conflict");
  expect(w.get("[data-limit-conflict]").text()).toContain("重复声明");
  expect(w.get("[data-limit-conflict-note]").text()).toContain("不会自动填入");
  // A duplicate declaration suppresses provider/catalog values, but the GUI
  // defaults still make the row saveable.
  expect(numbers().map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(w.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(w.get('[data-limit-origin="output"]').text()).toBe("默认");
  await w.get('[data-fill="context"]').trigger("click");
  await w.get('[data-fill="output"]').trigger("click");
  await flushPromises();
  expect(numbers().map(input => input.element.value)).toEqual(["65536", "4096"]);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
  await open("vendor/stale"); await check("vendor/stale");
  // Unusable stale declarations fall through to defaults.
  expect(numbers().map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(w.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(w.get('[data-fill="output"]').attributes("title")).toContain("缓存可能已过期");
  await open("vendor/missing"); await check("vendor/missing");
  // No provider/catalog value at all: defaults.
  expect(numbers().map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(w.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(w.find('[data-limit-note="context"]').exists()).toBe(false);
  expect(w.find('[data-fill="context"]').exists()).toBe(false);
  expect(w.find('[data-fill="output"]').exists()).toBe(false);
  await w.get('[aria-label="导入 vendor/missing"]').setValue(false);
});

it("acquisition never prefills a row Core already marks as a duplicate upstream ID", async () => {
  const conflicted = catalogItem("vendor/duplicate", {
    suggested_id: "duplicate-model", conflict: true, context_limit: 8192, output_limit: 1024,
    details: detailsOf({ context_window: 65536, max_output_tokens: 4096 }),
    source_metadata: { details: { source: "provider", status: "fresh", fetched_at: "2026-10-28T00:00:00Z" } },
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [conflicted]))) });
  await flushPromises();
  await w.get('[data-model-row="vendor/duplicate"]').trigger("click");
  await w.get('[aria-label="导入 vendor/duplicate"]').setValue(true);
  expect(w.get("[data-limit-conflict]").text()).toContain("不会自动填入");
  expect(w.get("[data-limit-conflict-note]").text()).toContain("不会自动填入");
  const settings = w.get("[data-import-settings]");
  const numbers = settings.findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2);
  // Conflict suppresses the declaration and catalog values, but defaults keep
  // the row saveable and are labelled 默认.
  expect(numbers.map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(settings.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(settings.get('[data-limit-origin="output"]').text()).toBe("默认");
  // The live declaration and the models.dev reference stay explicit.
  expect(settings.get('[data-fill="context"]').text()).toBe("填入 64K");
  expect(settings.get('[data-fill="context-reference"]').text()).toBe("models.dev 参考上下文 8K");
  await settings.get('[data-fill="context"]').trigger("click");
  await settings.get('[data-fill="output"]').trigger("click");
  await flushPromises();
  expect(numbers.map(input => input.element.value)).toEqual(["65536", "4096"]);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
});

it("acquisition offers an explicit input cap beside the models.dev reference when no total window exists", async () => {
  const fresh = { details: { source: "provider" as const, status: "fresh" as const, fetched_at: "2026-10-28T00:00:00Z" } };
  const inputOnly = catalogItem("vendor/input", {
    suggested_id: "input-model", context_limit: 8192, output_limit: 1024,
    details: detailsOf({ max_input_tokens: 64000 }), source_metadata: fresh,
  });
  const inputSame = catalogItem("vendor/input-same", {
    suggested_id: "input-same-model", context_limit: 8192, output_limit: 1024,
    details: detailsOf({ max_input_tokens: 8192 }), source_metadata: fresh,
  });
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch: async () => new Response(JSON.stringify(page("openrouter-main", [inputOnly, inputSame]))) });
  await flushPromises();
  const open = async (id: string) => { await w.get(`[data-model-row="${id}"]`).trigger("click"); };
  const check = async (id: string) => { await w.get(`[aria-label="导入 ${id}"]`).setValue(true); };
  const numbers = () => w.get("[data-import-settings]").findAll<HTMLInputElement>('[data-limit="context"],[data-limit="output"]').slice(0, 2);
  await open("vendor/input"); await check("vendor/input");
  // max_input_tokens is not a total window, so context/output fall back to the
  // GUI defaults; models.dev remains an explicit alternative.
  expect(numbers().map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(w.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(w.find('[data-limit-note="context"]').exists()).toBe(false);
  expect(w.find('[data-fill="context"]').exists()).toBe(false);
  expect(w.get('[data-fill="context-reference"]').text()).toBe("models.dev 参考上下文 8K");
  // The cap has its own explicit action; the context field is never filled from it.
  const input = w.get<HTMLInputElement>('[data-limit="input"]');
  expect(input.element.value).toBe("");
  expect(w.get('[data-fill="input"]').text()).toBe("填入最大输入 64K");
  expect(w.get('[data-fill="input"]').attributes("title")).toContain("服务商声明的最大输入");
  expect(w.get('[data-fill="input"]').attributes("title")).toContain("不是完整上下文窗口");
  await w.get('[data-fill="input"]').trigger("click");
  await flushPromises();
  expect(numbers()[0]!.element.value).toBe("128000");
  expect(input.element.value).toBe("64000");
  // The cap cannot exceed the context eventually chosen for the instance.
  await numbers()[0]!.setValue("32000");
  await flushPromises();
  expect(w.get('[data-limit-note="range"]').text()).toContain("输入上限不能大于上下文上限");
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeDefined();
  await numbers()[0]!.setValue("64000");
  await flushPromises();
  // The cap now fits and the default output is present, so import is enabled.
  expect(w.find('[data-limit-note="range"]').exists()).toBe(false);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
  // No provider output exists, so models.dev stays an explicit alternative and
  // never takes the primary provider chip.
  expect(w.find('[data-fill="output"]').exists()).toBe(false);
  expect(w.get('[data-fill="output-reference"]').text()).toBe("models.dev 参考输出 1K");
  expect(w.get('[data-fill="output-reference"]').attributes("title")).toContain("models.dev 目录参考");
  await w.get('[data-fill="output-reference"]').trigger("click");
  await flushPromises();
  expect(numbers().map(input => input.element.value)).toEqual(["64000", "1024"]);
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeUndefined();
  await w.get('[data-fill="context-reference"]').trigger("click");
  await flushPromises();
  // A context smaller than the applied cap is refused, not silently repaired.
  expect(numbers()[0]!.element.value).toBe("8192");
  expect(w.get('[data-limit-note="range"]').text()).toContain("输入上限不能大于上下文上限");
  expect(w.findAll("button").find(button => button.text() === "导入")!.attributes("disabled")).toBeDefined();
  await open("vendor/input-same"); await check("vendor/input-same");
  // Equal numbers do not make an input cap a context window: the defaults,
  // the cap and the models.dev context reference stay separately visible.
  expect(numbers().map(input => input.element.value)).toEqual(["128000", "32000"]);
  expect(w.get('[data-limit-origin="context"]').text()).toBe("默认");
  expect(w.get('[data-fill="input"]').text()).toBe("填入最大输入 8K");
  expect(w.get('[data-fill="context-reference"]').text()).toBe("models.dev 参考上下文 8K");
  expect(w.get('[data-fill="output-reference"]').text()).toBe("models.dev 参考输出 1K");
});

it.each([
  { source: "厂商", limits: { details: detailsOf({ context_window: 64000, max_output_tokens: 8000 }) } },
  { source: "models.dev", limits: { catalog_match: "same_model" as const, context_limit: 64000, output_limit: 8000 } },
])("acquisition keeps both $source limits without a describe lookup", async ({ source, limits }) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  let describes = 0;
  const fetch: FetchLike = async url => {
    if (url.endsWith("/models/describe")) {
      describes++;
      return Response.json({ items: [{ id: "vendor/model", context_limit: null, output_limit: null, match: null }] });
    }
    return Response.json(page("openrouter-main", [catalogItem("vendor/model", limits)]));
  };
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/model"]').trigger("click");
  await w.get('[aria-label="导入 vendor/model"]').setValue(true);
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(w.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("64000");
  expect(w.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("8000");
  expect(w.get('[data-limit-origin="context"]').text()).toBe(source);
  expect(w.get('[data-limit-origin="output"]').text()).toBe(source);
  expect(describes).toBe(0);
});

it.each([
  {
    source: "provider context", limits: { details: detailsOf({ context_window: 8192 }) },
    outputDefaulted: true, pair: ["8192", "8192"], origins: ["厂商", "默认"],
  },
  {
    source: "matched catalog output", limits: { catalog_match: "exact" as const, context_limit: null, output_limit: 8000 },
    outputDefaulted: false, pair: ["64000", "8000"], origins: ["models.dev", "models.dev"],
  },
])("acquisition describes only the missing field alongside $source", async ({ limits, outputDefaulted, pair, origins }) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const fetch: FetchLike = async url => url.endsWith("/models/describe")
    ? Response.json({ items: [{ id: "vendor/model", context_limit: 64000, output_limit: 2048, match: "same_model", output_defaulted: outputDefaulted }] })
    : Response.json(page("openrouter-main", [catalogItem("vendor/model", limits)]));
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/model"]').trigger("click");
  await w.get('[aria-label="导入 vendor/model"]').setValue(true);
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(w.findAll<HTMLInputElement>('[data-limit="context"], [data-limit="output"]').map(field => field.element.value)).toEqual(pair);
  expect(w.findAll("[data-limit-origin]").map(label => label.text())).toEqual(origins);
});

it("acquisition retains a described row without requerying it when another page arrives", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  let describes = 0;
  const fetch: FetchLike = async url => {
    if (url.endsWith("/models/describe")) {
      describes++;
      return Response.json({ items: [{ id: "vendor/first", context_limit: 64000, output_limit: 8000, match: "same_model" }] });
    }
    if (new URL(url).searchParams.has("cursor")) return Response.json(page("openrouter-main", [referenceItem("vendor/second", "second")]));
    return Response.json({ ...page("openrouter-main", [referenceItem("vendor/first", "first")]), next_cursor: "c1", total: 2 });
  };
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/first"]').trigger("click");
  await w.get('[aria-label="导入 vendor/first"]').setValue(true);
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  expect(w.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("64000");
  await w.findAll("button").find(button => button.text() === "加载下一页")!.trigger("click");
  await flushPromises();
  expect(w.find('[data-model-row="vendor/second"]').exists()).toBe(true);
  expect(w.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("64000");
  await vi.advanceTimersByTimeAsync(400);
  expect(describes).toBe(1);
});

it("acquisition describes a selected reference row with the provider base_url and caps a defaulted output", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date", "setInterval", "clearInterval"] });
  const calls: { url: string; method: string; body: any }[] = [];
  const fetch = async (url: string, init: { method: string; body?: string }) => {
    calls.push({ url, method: init.method, body: init.body ? JSON.parse(init.body) : null });
    if (url.endsWith("/models/describe")) return Response.json({ items: [{ id: "vendor/reference", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true });
    return Response.json(referencePage("openrouter-main", "openrouter", [referenceItem("vendor/reference", "reference-model")]));
  };
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  await w.get('[aria-label="导入 vendor/reference"]').setValue(true);
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  const describe = calls.find(call => call.url.endsWith("/models/describe"))!;
  expect(describe.body).toEqual({ base_url: "https://openrouter.ai/api/v1", ids: ["vendor/reference"] });
  const settings = w.get("[data-import-settings]");
  expect(settings.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("64000");
  expect(settings.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("32000");
  expect(settings.get('[data-limit-origin="context"]').text()).toBe("models.dev");
  expect(settings.get('[data-limit-origin="output"]').text()).toBe("默认");
});

it("acquisition preserves a user-edited context while a defaulted describe result arrives", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date", "setInterval", "clearInterval"] });
  const fetch = async (url: string) => url.endsWith("/models/describe")
    ? Response.json({ items: [{ id: "vendor/reference", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true })
    : Response.json(referencePage("openrouter-main", "openrouter", [referenceItem("vendor/reference", "reference-model")]));
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  await w.get('[aria-label="导入 vendor/reference"]').setValue(true);
  await w.get<HTMLInputElement>('[data-limit="context"]').setValue("48000");
  await vi.advanceTimersByTimeAsync(400);
  await flushPromises();
  const settings = w.get("[data-import-settings]");
  expect(settings.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("48000");
  expect(settings.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("32000");
  expect(settings.find('[data-limit-origin="context"]').exists()).toBe(false);
  expect(settings.get('[data-limit-origin="output"]').text()).toBe("默认");
});

it("acquisition discards a late describe after the row is unchecked", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date", "setInterval", "clearInterval"] });
  const pending: Array<(response: Response) => void> = [];
  const fetch = async (url: string) => url.endsWith("/models/describe")
    ? new Promise<Response>(resolve => pending.push(resolve))
    : Response.json(referencePage("openrouter-main", "openrouter", [referenceItem("vendor/reference", "reference-model")]));
  const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
  await flushPromises();
  await w.get('[data-model-row="vendor/reference"]').trigger("click");
  await w.get('[aria-label="导入 vendor/reference"]').setValue(true);
  await vi.advanceTimersByTimeAsync(400);
  expect(pending).toHaveLength(1);
  await w.get('[aria-label="导入 vendor/reference"]').setValue(false);
  pending[0]!(Response.json({ items: [{ id: "vendor/reference", context_limit: 64000, output_limit: 64000, match: "exact" }], output_defaulted: true }));
  await flushPromises();
  await w.get('[aria-label="导入 vendor/reference"]').setValue(true);
  await flushPromises();
  expect(w.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("128000");
  expect(w.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("32000");
});

it("acquisition keeps defaults when describe is a 404 or the old bridge rejects the route", async () => {
  for (const failure of [new Response("{}", { status: 404 }), new Error("invalid_request"), new Error("unsupported")]) {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout", "Date", "setInterval", "clearInterval"] });
    const fetch = async (url: string) => {
      if (url.endsWith("/models/describe")) { if (failure instanceof Response) return failure; throw failure; }
      return Response.json(referencePage("openrouter-main", "openrouter", [referenceItem("vendor/reference", "reference-model")]));
    };
    const w = mounted({ base: document([provider("openrouter-main", "主账号")]), identity: "epoch/" + revision, fetch });
    await flushPromises();
    await w.get('[data-model-row="vendor/reference"]').trigger("click");
    await w.get('[aria-label="导入 vendor/reference"]').setValue(true);
    await vi.advanceTimersByTimeAsync(400);
    await flushPromises();
    const settings = w.get("[data-import-settings]");
    expect(settings.get<HTMLInputElement>('[data-limit="context"]').element.value).toBe("128000");
    expect(settings.get<HTMLInputElement>('[data-limit="output"]').element.value).toBe("32000");
    expect(settings.get('[data-limit-origin="context"]').text()).toBe("默认");
    w.unmount();
  }
});

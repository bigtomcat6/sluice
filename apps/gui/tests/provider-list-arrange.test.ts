// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import type { FetchLike } from "../src/control/api/client";
import type { QuotaWindow } from "../src/control/quota-client";
import type { StorageLike } from "../src/targetgroups/storage";
import { PROVIDER_ARRANGE_KEY } from "../src/models/provider-arrange";
import { clearProviderRefreshCooldowns, markProviderRefreshed, providerRefreshRemaining } from "../src/composables/useProviderRefresh";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => {
  mounted.splice(0).forEach(w => w.unmount());
  clearProviderRefreshCooldowns();
  vi.useRealTimers();
  localStorage.clear();
});

function memoryStorage(value?: string) {
  const values = new Map<string, string>();
  if (value !== undefined) values.set(PROVIDER_ARRANGE_KEY, value);
  const store: StorageLike & { values: Map<string, string> } = {
    values,
    getItem: key => values.get(key) ?? null,
    setItem: (key, item) => { values.set(key, item); },
  };
  return store;
}

function report(id: string, revision: string, windows: QuotaWindow[]) {
  return new Response(JSON.stringify({ provider: id, vendor: "opencode-go", config_revision: revision, status: "ready", checked_at: "2026-11-25T00:00:00Z", updated_at: "2026-11-25T00:00:00Z", plan: null, windows, balances: [] }));
}

const window = (remaining: number): QuotaWindow => ({ id: "rolling", unit: "percent", used: 100 - remaining, limit: 100, remaining, used_percent: 100 - remaining, limited: false, resets_at: "2026-11-25T01:00:00Z" });

function mountProviders(configure: (raw: any) => void = () => {}, storage: StorageLike = memoryStorage(), quotaFetch?: FetchLike, options: { disabled?: boolean; now?: () => number; connected?: boolean } = {}) {
  const raw = configFixture();
  configure(raw);
  raw.links.splice(0);
  const doc = decodeConfig(raw);
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot: fixture(), connected: options.connected ?? true, disabled: options.disabled ?? false, storage, quotaFetch, now: options.now ?? (() => Date.parse("2026-11-25T00:00:00Z")) } });
  mounted.push(w);
  return { w, doc };
}

const visibleRows = (w: ReturnType<typeof mount>) => w.findAll("[data-provider-select]").filter(row => row.isVisible()).map(row => row.attributes("data-provider-select"));
const selectedSort = (w: ReturnType<typeof mount>) => w.findAll(".provider-arrange .foundation-segment").find(button => button.attributes("aria-pressed") === "true")?.attributes("data-segment-value");
const stored = (store: StorageLike) => JSON.parse(store.getItem(PROVIDER_ARRANGE_KEY) ?? "null");

function groupedPair(raw: any, prefix = "openrouter", names = ["乙账户", "甲账户"]) {
  raw.providers.splice(0, raw.providers.length,
    { protocol: "openai-chat", id: "a", preset: prefix, name: names[0], cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "small" }] },
    { protocol: "openai-chat", id: "b", preset: prefix, name: names[1], cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
  );
}

describe("provider list toolbar and arrange controls", () => {
  it("moves creation actions into the toolbar and keeps defaults", async () => {
    const { w } = mountProviders();
    expect(w.get(".service-page-heading").text()).toContain("AI 服务");
    expect(w.find(".service-page-heading button").exists()).toBe(false);
    expect(w.findAll(".service-toolbar-actions button").map(button => button.text())).toEqual(["刷新", "新建提供商"]);
    expect(w.get("[data-provider-list-refresh]").attributes("aria-label")).toBe("刷新所有提供商的额度");
    expect(w.get(".service-toolbar-actions .primary-action").attributes("disabled")).toBeUndefined();
    expect(selectedSort(w)).toBe("quota");
    expect(w.get("[data-provider-group-toggle]").attributes("aria-pressed")).toBe("true");
    expect(w.get("[data-provider-group-toggle]").text()).toBe("按服务商分组");
  });

  it("keeps both creation actions reachable before the first provider exists", async () => {
    const { w } = mountProviders(raw => { raw.providers.splice(0); });
    expect(w.get(".empty-state").text()).toContain("还没有提供商");
    const actions = w.findAll(".service-toolbar-actions button");
    expect(actions.map(button => button.text())).toEqual(["刷新", "新建提供商"]);
    // Reads stay available without a provider; only the creation action remains
    // the subject of this test.
    for (const button of actions.slice(1)) expect(button.attributes("disabled")).toBeUndefined();
    await actions[1].trigger("click");
    expect(w.emitted("edit")).toHaveLength(1);
  });

  it("keeps the creation actions disabled before the first provider when editing is blocked", async () => {
    const { w } = mountProviders(raw => { raw.providers.splice(0); }, memoryStorage(), undefined, { disabled: true });
    expect(w.findAll(".service-toolbar-actions button").map(button => button.attributes("disabled"))).toEqual([undefined, ""]);
  });

  it("falls back to quota priority with grouping for absent or invalid saved choices", async () => {
    for (const storage of [memoryStorage(), memoryStorage("{"), memoryStorage(JSON.stringify({ sort: "size", grouped: false, order: ["b"] }))]) {
      const { w } = mountProviders(() => {}, storage);
      expect(selectedSort(w)).toBe("quota");
      expect(w.get("[data-provider-group-toggle]").attributes("aria-pressed")).toBe("true");
      w.unmount();
    }
  });

  it("remembers sort and grouping immediately", async () => {
    const storage = memoryStorage();
    const { w } = mountProviders(() => {}, storage);
    expect(stored(storage)).toBeNull();
    await w.get('[data-provider-group-toggle]').trigger("click");
    expect(w.get("[data-provider-group-toggle]").attributes("aria-pressed")).toBe("false");
    expect(stored(storage)).toEqual({ sort: "quota", grouped: false, order: ["a", "b", "c"] });
    await w.get('[data-segment-value="name"]').trigger("click");
    expect(selectedSort(w)).toBe("name");
    expect(stored(storage)).toMatchObject({ sort: "name", grouped: false });
  });
});

describe("stable row ownership", () => {
  it("keeps the same keyed rows mounted through sort, group and search", async () => {
    const quotaFetch = vi.fn(async (url: string) => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return report(id, "a".repeat(64), [window(id === "a" ? 40 : 60)]);
    });
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "First", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "Second", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })), quotaFetch);
    await flushPromises();
    const rows = () => Object.fromEntries(w.findAll("[data-provider-select]").map(row => [row.attributes("data-provider-select"), row.element]));
    const before = rows();
    await w.get('[data-segment-value="name"]').trigger("click");
    await w.get('[data-provider-group-toggle]').trigger("click");
    await w.get('[aria-label="搜索提供商"]').setValue("First");
    await flushPromises();
    const after = rows();
    expect(after.a).toBe(before.a);
    expect(after.b).toBe(before.b);
    expect(quotaFetch).toHaveBeenCalledTimes(2);
    expect(w.findAll(".provider-group-heading")).toHaveLength(1);
  });
});

describe("flat list order", () => {
  it("renders ungrouped interleaved suppliers in the visual order and keeps every row owner", async () => {
    const quotaFetch = vi.fn(async (url: string) => {
      const id = /\/providers\/([a-d])\//.exec(url)?.[1] ?? "a";
      return report(id, "a".repeat(64), [window(60)]);
    });
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://api.commandcode.ai/provider/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "C", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "d", preset: null, base_url: "https://api.commandcode.ai/provider/v1", name: "D", cache_ttl_seconds: 300, auth: { type: "env", env: "D_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(JSON.stringify({ sort: "manual", grouped: false, order: ["a", "b", "c", "d"] })), quotaFetch);
    await flushPromises();
    const rows = () => w.findAll("[data-provider-select]");
    const ids = () => rows().map(row => row.attributes("data-provider-select"));
    const elements = () => Object.fromEntries(rows().map(row => [row.attributes("data-provider-select"), row.element]));
    expect(ids()).toEqual(["a", "b", "c", "d"]);
    expect(quotaFetch).toHaveBeenCalledTimes(4);
    const before = elements();
    await w.get("[data-provider-group-toggle]").trigger("click");
    await flushPromises();
    expect(ids()).toEqual(["a", "c", "b", "d"]);
    expect(w.findAll(".provider-group-heading").map(heading => heading.text())).toEqual(["opencode.ai · 2 个 · 2 个有额度", "api.commandcode.ai · 2 个 · 2 个有额度"]);
    const grouped = elements();
    for (const id of ["a", "b", "c", "d"]) expect(grouped[id]).toBe(before[id]);
    await w.get("[data-provider-group-toggle]").trigger("click");
    await flushPromises();
    expect(ids()).toEqual(["a", "b", "c", "d"]);
    const flat = elements();
    for (const id of ["a", "b", "c", "d"]) expect(flat[id]).toBe(before[id]);
    expect(quotaFetch).toHaveBeenCalledTimes(4);
  });
});

describe("saved provider changes", () => {
  function setupEditable() {
    const reading = { revision: "a".repeat(64) };
    const remaining = new Map([["a", 25], ["b", 75]]);
    const reads: { id: string; revision: string }[] = [];
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      reads.push({ id, revision: reading.revision });
      return report(id, reading.revision, [window(remaining.get(id)!)]);
    };
    let raw: any = null;
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] }));
    const { w } = mountProviders(list => {
      raw = list;
      list.providers.splice(0, list.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "5678" }, models: [{ model: "small" }] },
      );
    }, storage, quotaFetch);
    return { w, raw, reading, remaining, reads };
  }
  const savedRevision = "b".repeat(64);
  const order = (w: ReturnType<typeof mount>) => w.findAll("[data-provider-select]").map(row => row.attributes("data-provider-select"));
  async function reloadWith(x: ReturnType<typeof setupEditable>, mutate: (providers: any[]) => void = () => {}) {
    const next = structuredClone(x.raw);
    next.revision = savedRevision;
    mutate(next.providers);
    x.reading.revision = savedRevision;
    await x.w.setProps({ document: decodeConfig(next), snapshot: { ...fixture(), config_revision: savedRevision } });
    await flushPromises(); await flushPromises();
  }
  const newReads = (x: ReturnType<typeof setupEditable>) => x.reads.filter(read => read.revision === savedRevision).map(read => read.id).sort();

  it("uses the new revision's ranks after a key replacement with identical redacted fields", async () => {
    const x = setupEditable();
    await flushPromises();
    expect(order(x.w)).toEqual(["b", "a"]);
    x.w.findAllComponents({ name: "ProviderListItem" }).find(row => (row.props("item") as any).id === "a")!.vm.$emit("edit", "a");
    x.remaining.set("a", 95); x.remaining.set("b", 60);
    await reloadWith(x);
    expect(newReads(x)).toEqual(["a", "b"]);
    expect(order(x.w)).toEqual(["a", "b"]);
  });

  it("uses the new revision's ranks after a credential-only save", async () => {
    const x = setupEditable();
    await flushPromises();
    expect(order(x.w)).toEqual(["b", "a"]);
    x.remaining.set("a", 95); x.remaining.set("b", 60);
    await reloadWith(x, providers => { providers[0].auth.key_hint = "9999"; });
    expect(newReads(x)).toEqual(["a", "b"]);
    expect(order(x.w)).toEqual(["a", "b"]);
  });

  it("uses the new revision's ranks after a model-only save", async () => {
    const x = setupEditable();
    await flushPromises();
    expect(order(x.w)).toEqual(["b", "a"]);
    x.remaining.set("a", 95); x.remaining.set("b", 60);
    await reloadWith(x, providers => { providers[0].models.push({ model: "big", upstream: "second" }); });
    expect(newReads(x)).toEqual(["a", "b"]);
    expect(order(x.w)).toEqual(["a", "b"]);
  });

  it("holds the arrangement until the edited provider's new revision answers", async () => {
    vi.useFakeTimers();
    const pending: (() => void)[] = [];
    let revision = "a".repeat(64);
    const remaining = new Map([["a", 25], ["b", 75]]);
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      if (revision === savedRevision) return new Promise<Response>(resolve => { pending.push(() => resolve(report(id, revision, [window(remaining.get(id)!)]))); });
      return report(id, revision, [window(remaining.get(id)!)]);
    };
    let raw: any = null;
    const { w } = mountProviders(list => {
      raw = list;
      list.providers.splice(0, list.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "5678" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })), quotaFetch);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(order(w)).toEqual(["b", "a"]);
    w.findAllComponents({ name: "ProviderListItem" }).find(row => (row.props("item") as any).id === "a")!.vm.$emit("edit", "a");
    remaining.set("a", 95); remaining.set("b", 60);
    revision = savedRevision;
    const next = structuredClone(raw);
    next.revision = savedRevision;
    await w.setProps({ document: decodeConfig(next), snapshot: { ...fixture(), config_revision: savedRevision } });
    await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("true");
    expect(pending).toHaveLength(2);
    pending.forEach(resolve => resolve());
    await flushPromises(); await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("false");
    expect(order(w)).toEqual(["a", "b"]);
  });

  it("does not rearrange or re-read quota when the same revision reloads", async () => {
    const x = setupEditable();
    await flushPromises();
    expect(order(x.w)).toEqual(["b", "a"]);
    const reads = x.reads.length;
    await x.w.setProps({ document: decodeConfig(structuredClone(x.raw)), snapshot: fixture() });
    await flushPromises(); await flushPromises();
    expect(x.reads).toHaveLength(reads);
    expect(order(x.w)).toEqual(["b", "a"]);
    expect(x.w.get(".provider-simple-list").attributes("aria-busy")).toBe("false");
  });
});

describe("quota priority waits once and keeps its order through refreshes", () => {
  it("shows configuration order, then reorders once every row settles", async () => {
    const pending: (() => void)[] = [], reads: string[] = [];
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] }));
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      reads.push(id);
      return new Promise<Response>(resolve => { pending.push(() => resolve(report(id, "a".repeat(64), [window(id === "a" ? 25 : 75)]))); });
    };
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
      );
    }, storage, quotaFetch);
    await flushPromises();
    const ordered = () => w.findAll(".provider-simple-entry").filter(entry => entry.isVisible()).sort((a, b) => Number((a.element as HTMLElement).style.order) - Number((b.element as HTMLElement).style.order)).map(entry => entry.get("[data-provider-select]").attributes("data-provider-select"));
    expect(visibleRows(w)).toEqual(["a", "b"]);
    expect(reads).toEqual(["a", "b"]);
    pending.forEach(resolve => resolve());
    await flushPromises(); await flushPromises();
    expect(ordered()).toEqual(["b", "a"]);
    expect(w.findAll(".provider-simple-entry").map(entry => entry.element)).toHaveLength(2);
    expect(reads).toEqual(["a", "b"]);
  });

  it("never moves rows after a later quota refresh", async () => {
    vi.useFakeTimers();
    const remaining = new Map([["a", 80], ["b", 20]]);
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] }));
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return report(id, "a".repeat(64), [window(remaining.get(id)!)]);
    };
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
      );
    }, storage, quotaFetch);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const ordered = () => w.findAll(".provider-simple-entry").sort((a, b) => Number((a.element as HTMLElement).style.order) - Number((b.element as HTMLElement).style.order)).map(entry => entry.get("[data-provider-select]").attributes("data-provider-select"));
    expect(ordered()).toEqual(["a", "b"]);
    remaining.set("a", 5); remaining.set("b", 95);
    await vi.advanceTimersByTimeAsync(60000); await flushPromises();
    expect(ordered()).toEqual(["a", "b"]);
  });
});

describe("heading counts", () => {
  it("keeps the frozen row order while heading counts follow a later refresh", async () => {
    vi.useFakeTimers();
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: true, order: ["a", "b"] }));
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return report(id, "a".repeat(64), [window(id === "a" ? 70 : 80)]);
    };
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage, quotaFetch);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(w.get(".provider-group-heading").text()).toBe("opencode.ai · 2 个 · 2 个有额度");
    const before = w.findAll(".provider-simple-entry").map(entry => (entry.element as HTMLElement).style.order);
    const rows = w.findAllComponents({ name: "ProviderListItem" });
    rows[0].vm.$emit("rank", "a", { tier: 5, score: 0, recoverAt: null, settled: true });
    await flushPromises();
    expect(w.findAll(".provider-simple-entry").map(entry => (entry.element as HTMLElement).style.order)).toEqual(before);
    expect(w.get(".provider-group-heading").text()).toBe("opencode.ai · 2 个 · 1 个有额度 · 1 个已耗尽");
    rows[0].vm.$emit("rank", "a", { tier: 1, score: 30, recoverAt: null, settled: true });
    await flushPromises();
    expect(w.get(".provider-group-heading").text()).toBe("opencode.ai · 2 个 · 2 个有额度");
  });
});

describe("name sorting and grouping", () => {
  it("sorts names without waiting for quota", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "name", grouped: false, order: ["a", "b"] }));
    const { w } = mountProviders(raw => groupedPair(raw), storage);
    await flushPromises();
    expect(visibleRows(w)).toEqual(["b", "a"]);
    expect(w.get('[data-segment-value="name"]').attributes("aria-pressed")).toBe("true");
  });

  it("keeps a configured multi-member group heading through search and counts visible members", async () => {
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      const exhausted = id === "b";
      return report(id, "a".repeat(64), [{ ...window(exhausted ? 0 : 70), limited: exhausted }, ...(exhausted ? [{ id: "weekly", unit: "percent", used: 0, limit: 0, remaining: null, used_percent: null, limited: false, resets_at: null } as QuotaWindow] : [])]);
    };
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "1234" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: null, base_url: "https://elsewhere.example/v1", name: "其他", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(), quotaFetch);
    await flushPromises();
    const headings = w.findAll(".provider-group-heading");
    expect(headings).toHaveLength(1);
    expect(headings[0].text()).toBe("opencode.ai · 2 个 · 1 个有额度 · 1 个已耗尽");
    expect(w.get('[data-provider-select="a"]').element.closest(".provider-group")?.getAttribute("role")).toBe("group");
    await w.get('[aria-label="搜索提供商"]').setValue("B");
    await flushPromises();
    expect(w.findAll(".provider-group-heading")).toHaveLength(1);
    expect(w.get(".provider-group-heading").text()).toBe("opencode.ai · 1 个 · 0 个有额度 · 1 个已耗尽");
    await w.get('[aria-label="搜索提供商"]').setValue("其他地方");
    await flushPromises();
    expect(w.findAll(".provider-group-heading")).toHaveLength(0);
    await w.get('[aria-label="搜索提供商"]').setValue("");
    await flushPromises();
    expect(w.findAll(".provider-group-heading")).toHaveLength(1);
  });
});

describe("arrangement timing", () => {
  it("stops waiting at 15 seconds without moving rows when a late answer arrives", async () => {
    vi.useFakeTimers();
    const pending: (() => void)[] = [];
    const quotaFetch: FetchLike = async () => new Promise<Response>(resolve => { pending.push(() => resolve(report("a", "a".repeat(64), [window(80)]))); });
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "B 账户", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })), quotaFetch);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("true");
    await vi.advanceTimersByTimeAsync(15000); await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("false");
    pending.forEach(resolve => resolve());
    await flushPromises();
    expect(w.findAll(".provider-simple-entry").map(entry => (entry.element as HTMLElement).style.order)).toEqual(["0", "1"]);
  });

  it("settles a failed passive read without waiting for the 15s limit", async () => {
    const quotaFetch: FetchLike = async () => new Response("{}", { status: 404 });
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://elsewhere.example/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(), quotaFetch);
    await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("false");
  });

  it("does not keep waiting on a disconnected Core", async () => {
    const raw = configFixture() as any;
    raw.providers.splice(0, raw.providers.length,
      { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
    );
    raw.links.splice(0);
    const doc = decodeConfig(raw);
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot: fixture(), connected: false, disabled: false, storage: memoryStorage(), now: () => 0 } });
    mounted.push(w);
    await flushPromises();
    expect(w.get(".provider-simple-list").attributes("aria-busy")).toBe("false");
    expect(w.find("meter").exists()).toBe(false);
  });

  it("applies a sort switch immediately once quota data is already known", async () => {
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return report(id, "a".repeat(64), [window(id === "a" ? 20 : 90)]);
    };
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "Alpha", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "Beta", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })), quotaFetch);
    await flushPromises();
    const visual = () => w.findAll(".provider-simple-entry").sort((a, b) => Number((a.element as HTMLElement).style.order) - Number((b.element as HTMLElement).style.order)).map(entry => entry.get("[data-provider-select]").attributes("data-provider-select"));
    expect(visual()).toEqual(["b", "a"]);
    await w.get('[data-segment-value="name"]').trigger("click");
    await flushPromises();
    expect(visual()).toEqual(["a", "b"]);
    await w.get('[data-segment-value="quota"]').trigger("click");
    await flushPromises();
    expect(visual()).toEqual(["b", "a"]);
  });
});

describe("drag integration", () => {
  function rect(element: Element, top: number, height = 50) {
    Object.defineProperty(element, "getBoundingClientRect", { configurable: true, value: () => new DOMRect(0, top, 240, height) });
  }
  function pointer(target: EventTarget, type: string, y: number) {
    const event = new MouseEvent(type, { bubbles: true, cancelable: true, button: 0, clientX: 40, clientY: y });
    Object.defineProperty(event, "pointerId", { value: 1 });
    Object.defineProperty(event, "pointerType", { value: "mouse" });
    Object.defineProperty(event, "isPrimary", { value: true });
    target.dispatchEvent(event);
    return event;
  }
  it("switches to manual after a drag, remembers the order and swallows the click", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: false, order: ["a", "b", "c"] }));
    const { w } = mountProviders(raw => {
      groupedPair(raw);
      raw.providers.push({ protocol: "openai-chat", id: "c", preset: null, base_url: "https://elsewhere.example/v1", name: "C", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] });
    }, storage);
    await flushPromises();
    const entries = w.findAll(".provider-simple-entry");
    rect(entries[0].element, 0); rect(entries[1].element, 50); rect(entries[2].element, 100);
    const row = w.get('[data-provider-select="a"]');
    pointer(row.element, "pointerdown", 20);
    pointer(document, "pointermove", 90);
    expect(entries[0].element.classList.contains("drag-reorder-lifted")).toBe(true);
    pointer(document, "pointerup", 90);
    await flushPromises();
    expect(selectedSort(w)).toBe("manual");
    expect(stored(storage).order).toEqual(["b", "a", "c"]);
    const click = new MouseEvent("click", { bubbles: true, cancelable: true, button: 0 });
    row.element.dispatchEvent(click);
    expect(w.find("dialog").exists()).toBe(false);
    expect(w.get(".service-sr[aria-live]").text()).toBe("已移到第 2 位");
  });

  it("supports Alt+Arrow on a focused row and disables dragging while searching", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: false, order: ["a", "b"] }));
    const { w } = mountProviders(raw => groupedPair(raw, "openrouter", ["A", "B"]), storage);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    row.element.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", altKey: true, bubbles: true, cancelable: true }));
    await flushPromises();
    expect(stored(storage).order).toEqual(["b", "a"]);
    const before = stored(storage).order;
    await w.get('[aria-label="搜索提供商"]').setValue("First");
    const searchRow = w.get('[data-provider-select="a"]');
    pointer(searchRow.element, "pointerdown", 20);
    pointer(document, "pointermove", 80);
    pointer(document, "pointerup", 80);
    await flushPromises();
    expect(stored(storage).order).toEqual(before);
  });

  it("starts from the visible quota order and switches to manual", async () => {
    const quotaFetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return report(id, "a".repeat(64), [window(id === "a" ? 20 : 80)]);
    };
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b", "c"] }));
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "Bravo", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://opencode.ai/zen/go/v1", name: "Alpha", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: null, base_url: "https://elsewhere.example/v1", name: "Charlie", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage, quotaFetch);
    await flushPromises(); await flushPromises();
    const entries = w.findAll(".provider-simple-entry").sort((left, right) => Number((left.element as HTMLElement).style.order) - Number((right.element as HTMLElement).style.order));
    expect(entries.map(entry => entry.get("[data-provider-select]").attributes("data-provider-select")).sort()).toEqual(["a", "b", "c"]);
    rect(entries[0].element, 0); rect(entries[1].element, 50); rect(entries[2].element, 100);
    // Quota: b (80), c (no row quota, tier 3), a (20). Drag b to the end.
    pointer(w.get('[data-provider-select="b"]').element, "pointerdown", 20);
    pointer(document, "pointermove", 260);
    pointer(document, "pointerup", 260);
    await flushPromises();
    expect(selectedSort(w)).toBe("manual");
    expect(stored(storage)).toMatchObject({ sort: "manual", order: ["a", "c", "b"] });
  });

  it("starts from the visible name order and switches to manual", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "name", grouped: false, order: ["a", "b", "c"] }));
    const { w } = mountProviders(raw => {
      groupedPair(raw, "openrouter", ["Bravo", "Alpha"]);
      raw.providers.push({ protocol: "openai-chat", id: "c", preset: null, base_url: "https://elsewhere.example/v1", name: "Charlie", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] });
    }, storage);
    await flushPromises();
    // Alpha (b), Bravo (a), Charlie (c)
    const entries = w.findAll(".provider-simple-entry").sort((left, right) => Number((left.element as HTMLElement).style.order) - Number((right.element as HTMLElement).style.order));
    rect(entries[0].element, 0); rect(entries[1].element, 50); rect(entries[2].element, 100);
    pointer(w.get('[data-provider-select="b"]').element, "pointerdown", 20);
    pointer(document, "pointermove", 260);
    pointer(document, "pointerup", 260);
    await flushPromises();
    expect(selectedSort(w)).toBe("manual");
    expect(stored(storage)).toMatchObject({ sort: "manual", order: ["a", "c", "b"] });
  });

  it("lifts and moves the whole group wrapper without remounting member rows", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: true, order: ["a", "b", "c", "d", "e"] }));
    const { w } = mountProviders(raw => {
      raw.presets.push({ id: "svc-b", name: "服务 B", base_url: "https://b.example/v1", verified: true, models: [] });
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: "openrouter", name: "A1", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: "openrouter", name: "A2", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: "svc-b", name: "B1", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "d", preset: "svc-b", name: "B2", cache_ttl_seconds: 300, auth: { type: "env", env: "D_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "e", preset: null, base_url: "https://e.example/v1", name: "E", cache_ttl_seconds: 300, auth: { type: "env", env: "E_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage);
    await flushPromises();
    const groups = w.findAll(".provider-group"), headings = w.findAll(".provider-group-heading");
    const rowsBefore = Object.fromEntries(w.findAll("[data-provider-select]").map(row => [row.attributes("data-provider-select"), row.element]));
    rect(w.get(".provider-simple-list").element, 0, 218);
    rect(groups[0].element, 0, 100); rect(groups[1].element, 110, 48); rect(groups[2].element, 168, 50);
    rect(headings[0].element, 0, 30);
    const capture = vi.fn();
    Object.assign(headings[0].element, { setPointerCapture: capture, releasePointerCapture: () => {}, hasPointerCapture: () => true });
    pointer(headings[0].element, "pointerdown", 30);
    pointer(document, "pointermove", 180);
    expect(groups[0].element.classList.contains("drag-reorder-lifted")).toBe(true);
    expect(groups[1].element.classList.contains("drag-reorder-shifting")).toBe(true);
    expect(headings[0].element.classList.contains("drag-reorder-lifted")).toBe(false);
    expect((groups[0].element as HTMLElement).style.transform).toBe("translateY(150px)");
    expect((groups[1].element as HTMLElement).style.transform).toBe("translateY(-110px)");
    expect((groups[2].element as HTMLElement).style.transform).toBe("translateY(-110px)");
    expect((headings[0].element as HTMLElement).style.transform).toBe("");
    expect(capture).toHaveBeenCalled();
    pointer(document, "pointerup", 180);
    await flushPromises();
    expect(stored(storage).order).toEqual(["c", "d", "e", "a", "b"]);
    expect(groups[0].element.classList.contains("drag-reorder-lifted")).toBe(false);
    const rowsAfter = Object.fromEntries(w.findAll("[data-provider-select]").map(row => [row.attributes("data-provider-select"), row.element]));
    for (const id of ["a", "b", "c", "d", "e"]) expect(rowsAfter[id]).toBe(rowsBefore[id]);
  });

  it("moves a whole group from its heading with the keyboard", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: true, order: ["a", "b", "c", "d"] }));
    const { w } = mountProviders(raw => {
      raw.presets.push({ id: "svc-b", name: "服务 B", base_url: "https://b.example/v1", verified: true, models: [] });
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: "openrouter", name: "A1", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: "openrouter", name: "A2", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: "svc-b", name: "B1", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "d", preset: "svc-b", name: "B2", cache_ttl_seconds: 300, auth: { type: "env", env: "D_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage);
    await flushPromises();
    const headings = w.findAll(".provider-group-heading");
    expect(headings.map(heading => heading.text())).toEqual(["OpenRouter · 2 个", "服务 B · 2 个"]);
    headings[0].element.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", altKey: true, bubbles: true, cancelable: true }));
    await flushPromises();
    expect(stored(storage).order).toEqual(["c", "d", "a", "b"]);
    expect(w.get(".service-sr[aria-live]").text()).toBe("已移到第 2 位");
  });

  it("moves a one-member group by its row and lifts the group wrapper", async () => {
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: true, order: ["a", "b"] }));
    const { w } = mountProviders(raw => {
      raw.providers.splice(0, raw.providers.length,
        { protocol: "openai-chat", id: "a", preset: null, base_url: "https://a.example/v1", name: "A", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: null, base_url: "https://b.example/v1", name: "B", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage);
    await flushPromises();
    const groups = w.findAll(".provider-group");
    const row = w.get<HTMLButtonElement>('[data-provider-select="a"]').element;
    rect(w.get(".provider-simple-list").element, 0, 135);
    rect(groups[0].element, 0, 60); rect(groups[1].element, 65, 70);
    rect(row, 0, 40);
    const capture = vi.fn();
    Object.assign(row, { setPointerCapture: capture, releasePointerCapture: () => {}, hasPointerCapture: () => true });
    pointer(row, "pointerdown", 20);
    pointer(document, "pointermove", 95);
    expect(groups[0].element.classList.contains("drag-reorder-lifted")).toBe(true);
    expect(row.classList.contains("drag-reorder-lifted")).toBe(false);
    expect((groups[0].element as HTMLElement).style.transform).toBe("translateY(75px)");
    expect((groups[1].element as HTMLElement).style.transform).toBe("translateY(-65px)");
    expect(row.style.transform).toBe("");
    expect(capture).toHaveBeenCalled();
    pointer(document, "pointerup", 95);
    await flushPromises();
    expect(stored(storage).order).toEqual(["b", "a"]);
  });

  it("keeps member drags inside their group and cancels a drop outside it", async () => {
    const raw = configFixture();
    const storage = memoryStorage(JSON.stringify({ sort: "manual", grouped: true, order: ["a", "b", "c", "d"] }));
    const { w } = mountProviders(list => {
      list.presets.push({ id: "svc-b", name: "服务 B", base_url: "https://b.example/v1", verified: true, models: [] } as any);
      list.providers.splice(0, list.providers.length,
        { protocol: "openai-chat", id: "a", preset: "openrouter", name: "A1", cache_ttl_seconds: 300, auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "b", preset: "openrouter", name: "A2", cache_ttl_seconds: 300, auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "c", preset: "svc-b", name: "B1", cache_ttl_seconds: 300, auth: { type: "env", env: "C_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
        { protocol: "openai-chat", id: "d", preset: "svc-b", name: "B2", cache_ttl_seconds: 300, auth: { type: "env", env: "D_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] },
      );
    }, storage);
    await flushPromises();
    const groupA = w.findAll(".provider-group").find(group => group.text().includes("OpenRouter"))!;
    rect(groupA.element, 0, 90);
    const entries = groupA.findAll(".provider-simple-entry"); rect(entries[0].element, 0); rect(entries[1].element, 50);
    pointer(w.get('[data-provider-select="a"]').element, "pointerdown", 20);
    pointer(document, "pointermove", 300);
    pointer(document, "pointerup", 300);
    await flushPromises();
    expect(stored(storage).order).toEqual(["a", "b", "c", "d"]);
    expect(selectedSort(w)).toBe("manual");
    pointer(w.get('[data-provider-select="a"]').element, "pointerdown", 20);
    pointer(document, "pointermove", 80);
    pointer(document, "pointerup", 80);
    await flushPromises();
    expect(stored(storage).order).toEqual(["b", "a", "c", "d"]);
  });
});

const EPOCH = "e".repeat(32);
function listQuotaProvider(id: string, name: string) {
  return { protocol: "openai-chat", id, preset: null, base_url: "https://opencode.ai/zen/go/v1", name, cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "1234" }, models: [{ model: "small" }] };
}
interface RefreshMountOptions {
  order?: string[];
  initialPending?: string[];
  post?: (id: string, revision: string) => Response | Promise<Response>;
}
function mountRefreshList(initial: Record<string, number>, refreshed: Record<string, number>, storage: StorageLike = memoryStorage(), options: RefreshMountOptions = {}) {
  const raw: any = configFixture();
  const order = options.order ?? ["a", "b"];
  raw.providers.splice(0, raw.providers.length, ...order.map(id => listQuotaProvider(id, id === "a" ? "甲" : "乙")));
  raw.links.splice(0);
  const doc = decodeConfig(raw), snapshot = fixture();
  snapshot.server_epoch = EPOCH;
  snapshot.config_revision = doc.revision;
  let clock = Date.parse("2026-11-25T00:00:00Z");
  const requests: { id: string; method: string }[] = [], pending: { id: string; release: () => void }[] = [], pendingInitial: { id: string; release: () => void }[] = [];
  let active = 0, maxActive = 0;
  const report = (id: string, remaining: number) => new Response(JSON.stringify({
    provider: id, vendor: "opencode-go", config_revision: doc.revision, status: "ready", checked_at: "2026-11-25T00:00:00Z", updated_at: "2026-11-25T00:00:00Z", plan: null,
    windows: [{ id: "rolling", unit: "percent", used: 100 - remaining, limit: 100, remaining, used_percent: 100 - remaining, limited: false, resets_at: "2026-11-25T01:00:00Z" }], balances: [], exhaustion: null,
  }));
  const fetch: FetchLike = async (url, init) => {
    const id = /providers\/([a-z]+)\/quota/.exec(url)?.[1] ?? "";
    requests.push({ id, method: init.method });
    if (init.method !== "POST") {
      if (options.initialPending?.includes(id)) return new Promise<Response>(resolve => pendingInitial.push({ id, release: () => resolve(report(id, initial[id] ?? 0)) }));
      return report(id, initial[id] ?? 0);
    }
    if (options.post) return options.post(id, doc.revision);
    active += 1;
    maxActive = Math.max(maxActive, active);
    return new Promise<Response>(resolve => pending.push({ id, release: () => { active -= 1; resolve(report(id, refreshed[id] ?? 0)); } }));
  };
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, storage, quotaFetch: fetch, now: () => clock } });
  mounted.push(w);
  const advance = async (ms: number) => { clock += ms; await vi.advanceTimersByTimeAsync(ms); };
  return { w, doc, requests, pending, pendingInitial, maxActive: () => maxActive, clock: () => clock, advance };
}

describe("provider list refresh", () => {
  it("refreshes rows one at a time, shows progress and then holds the ten-second cooldown", async () => {
    vi.useFakeTimers();
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 });
    await flushPromises();
    const button = list.w.get("[data-provider-list-refresh]");
    expect(button.text()).toBe("刷新");
    await button.trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    expect(button.text()).toBe("刷新中 0/2");
    expect(list.maxActive()).toBe(1);
    list.pending.shift()!.release();
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["b"]);
    expect(button.text()).toBe("刷新中 1/2");
    expect(list.maxActive()).toBe(1);
    list.pending.shift()!.release();
    await flushPromises();
    expect(button.text()).toBe("10s");
    expect(button.attributes("disabled")).toBeDefined();
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["a", "b"]);
    await list.advance(5000);
    expect(button.text()).toBe("5s");
    await list.advance(5000);
    expect(button.text()).toBe("刷新");
    expect(button.attributes("disabled")).toBeUndefined();
  });

  it("skips a provider still inside the dialog's ten-second cooldown", async () => {
    vi.useFakeTimers();
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 });
    await flushPromises();
    markProviderRefreshed("a", list.clock());
    await list.w.get("[data-provider-list-refresh]").trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["b"]);
    list.pending.shift()!.release();
    await flushPromises();
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["b"]);
  });

  it("shows a final passive-read collision as skipped during cooldown", async () => {
    vi.useFakeTimers();
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 }, memoryStorage(), { initialPending: ["b"] });
    await flushPromises();
    const button = list.w.get("[data-provider-list-refresh]");
    await button.trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    expect(button.text()).toBe("刷新中 0/2");
    list.pending.shift()!.release();
    await flushPromises();
    // b's passive read still owns the final row when the run reaches it.
    expect(button.text()).toBe("10s · 跳过 1");
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["a"]);
    expect(providerRefreshRemaining("a", list.clock())).toBeGreaterThan(0);
    expect(providerRefreshRemaining("b", list.clock())).toBe(0);
  });

  it("shows Core's final queued marker during cooldown and lets the row retry", async () => {
    vi.useFakeTimers();
    const queued = (id: string, revision: string) => new Response(JSON.stringify({
      provider: id, vendor: "opencode-go", config_revision: revision, status: "unavailable", checked_at: "2026-11-25T00:00:00Z", updated_at: null,
      plan: null, windows: [], balances: [], error_code: "queued",
    }));
    const ready = (id: string, revision: string) => new Response(JSON.stringify({
      provider: id, vendor: "opencode-go", config_revision: revision, status: "ready", checked_at: "2026-11-25T00:00:00Z", updated_at: "2026-11-25T00:00:00Z", plan: null,
      windows: [{ id: "rolling", unit: "percent", used: 30, limit: 100, remaining: 70, used_percent: 30, limited: false, resets_at: "2026-11-25T01:00:00Z" }], balances: [], exhaustion: null,
    }));
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 }, memoryStorage(), {
      post: (id, revision) => id === "a" ? ready(id, revision) : queued(id, revision),
    });
    await flushPromises();
    const button = list.w.get("[data-provider-list-refresh]");
    await button.trigger("click");
    await flushPromises();
    expect(button.text()).toBe("10s · 排队 1");
    // A queued answer is Core's wait, not this provider's completed refresh.
    expect(providerRefreshRemaining("a", list.clock())).toBeGreaterThan(0);
    expect(providerRefreshRemaining("b", list.clock())).toBe(0);
    // The useQuota owner still performs its single GET retry after three seconds.
    const beforeRetry = list.requests.filter(request => request.id === "b" && request.method === "GET").length;
    await list.advance(3000);
    await flushPromises();
    expect(list.requests.filter(request => request.id === "b" && request.method === "GET").length).toBe(beforeRetry + 1);
    expect(button.text()).toBe("7s · 排队 1");
  });

  it("invalidates an in-flight run on a tab change without starting the cooldown", async () => {
    vi.useFakeTimers();
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 });
    await flushPromises();
    await list.w.get("[data-provider-list-refresh]").trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    await list.w.get('[data-provider-tab="groups"]').trigger("click");
    await flushPromises();
    list.pending.shift()!.release();
    await flushPromises();
    await list.w.get('[data-provider-tab="providers"]').trigger("click");
    await flushPromises();
    const button = list.w.get("[data-provider-list-refresh]");
    expect(button.text()).toBe("刷新");
    expect(button.attributes("disabled")).toBeUndefined();
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["a"]);
  });

  it("invalidates an in-flight run when the Core connection identity changes", async () => {
    vi.useFakeTimers();
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 70, b: 10 });
    await flushPromises();
    await list.w.get("[data-provider-list-refresh]").trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    await list.w.setProps({ connected: false });
    await flushPromises();
    list.pending.shift()!.release();
    await flushPromises();
    const disconnected = list.w.get("[data-provider-list-refresh]");
    expect(disconnected.text()).toBe("刷新");
    expect(disconnected.attributes("disabled")).toBeDefined();
    await list.w.setProps({ connected: true });
    await flushPromises();
    const ready = list.w.get("[data-provider-list-refresh]");
    expect(ready.text()).toBe("刷新");
    expect(ready.attributes("disabled")).toBeUndefined();
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["a"]);
  });

  it.each(["epoch change", "disconnect and reconnect", "settle timeout"])("resumes a pending quota arrangement after cancellation: %s", async transition => {
    vi.useFakeTimers();
    const storage = memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["b", "a"] }));
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 0, b: 90 }, storage, { order: ["b", "a"], initialPending: ["b"] });
    const button = list.w.get("[data-provider-list-refresh]");
    const busy = () => list.w.get(".provider-simple-list").attributes("aria-busy");
    await flushPromises();
    expect(busy()).toBe("true");
    expect(visibleRows(list.w)).toEqual(["b", "a"]);
    await button.trigger("click");
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    expect(busy()).toBe("false");

    if (transition === "disconnect and reconnect") {
      await list.w.setProps({ connected: false });
      await list.w.setProps({ connected: true });
    } else {
      const snapshot = fixture();
      snapshot.server_epoch = "f".repeat(32);
      snapshot.config_revision = list.doc.revision;
      await list.w.setProps({ snapshot });
    }
    await flushPromises();
    expect(busy()).toBe("true");
    expect(list.pendingInitial.map(item => item.id)).toEqual(["b", "b"]);
    if (transition === "settle timeout") await list.advance(15000);
    else list.pendingInitial[1].release();
    await flushPromises();
    expect(busy()).toBe("false");
    expect(visibleRows(list.w)).toEqual(["a", "b"]);

    // Late results from the cancelled context must not affect this view or
    // launch the next manual request, even after the list is usable again.
    list.pending.shift()!.release();
    list.pendingInitial[0].release();
    await flushPromises();
    expect(visibleRows(list.w)).toEqual(["a", "b"]);
    expect(button.text()).toBe("刷新");
    expect(button.attributes("disabled")).toBeUndefined();
    expect(list.requests.filter(request => request.method === "POST").map(request => request.id)).toEqual(["a"]);
    expect(providerRefreshRemaining("a", list.clock())).toBe(0);
  });

  it("captures the visible order, not pending live ranks, when the run starts", async () => {
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 5, b: 90 }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })), { order: ["b", "a"], initialPending: ["b"] });
    await flushPromises();
    // b's first answer is still pending, so the quota sort is not ready and the
    // configuration order is what the user sees. Its live rank is provisional.
    expect(visibleRows(list.w)).toEqual(["b", "a"]);
    await list.w.get("[data-provider-list-refresh]").trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    expect(visibleRows(list.w)).toEqual(["b", "a"]);
    list.pending.shift()!.release();
    await flushPromises();
    // Once the run stops, the latest ranks apply once: a is settled at 5%, while
    // b is still provisional.
    expect(visibleRows(list.w)).toEqual(["a", "b"]);
  });

  it("keeps the visible quota order frozen until the run completes, then reorders once", async () => {
    const list = mountRefreshList({ a: 80, b: 20 }, { a: 5, b: 90 }, memoryStorage(JSON.stringify({ sort: "quota", grouped: false, order: ["a", "b"] })));
    await flushPromises();
    expect(visibleRows(list.w)).toEqual(["a", "b"]);
    await list.w.get("[data-provider-list-refresh]").trigger("click");
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["a"]);
    list.pending.shift()!.release();
    await flushPromises();
    expect(list.pending.map(item => item.id)).toEqual(["b"]);
    // The first row's new 5% must not move it while the run is still reading.
    expect(visibleRows(list.w)).toEqual(["a", "b"]);
    list.pending.shift()!.release();
    await flushPromises();
    expect(visibleRows(list.w)).toEqual(["b", "a"]);
  });

  it("disables the toolbar refresh while disconnected", async () => {
    const { w } = mountProviders(() => {}, memoryStorage(), undefined, { connected: false });
    expect(w.get("[data-provider-list-refresh]").attributes("disabled")).toBeDefined();
  });
});

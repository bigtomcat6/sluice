// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { computed, defineComponent, h, ref, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import RequestLimitSettings from "../src/components/RequestLimitSettings.vue";
import { useRequestLimit, type RequestLimitController } from "../src/composables/useRequestLimit";
import { decodeConfig, type ConfigDocument } from "../src/control/config-client";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import Settings from "../src/pages/Settings.vue";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { barrier } from "./privacy-harness";

const wrappers: { unmount(): void }[] = [];
afterEach(() => { for (const w of wrappers.splice(0)) w.unmount(); });

type LimitDocument = Omit<ConfigDocument, "max_concurrent_requests"> & { max_concurrent_requests?: number; providers: (ConfigDocument["providers"][number] & { limits?: { concurrency?: number } })[] };

// The v4 wire shape: GET always returns the effective global limit, and
// providers may carry their own concurrency limit. Building it on the decoded
// fixture keeps buildConfigPut on its normal product path.
function limitDocument(limit: number | undefined, providers: (number | undefined)[] = [], revision = "a".repeat(64), exclusive?: boolean): ConfigDocument {
  const document = decodeConfig(configFixture()) as unknown as LimitDocument;
  document.revision = revision;
  if (limit === undefined) delete document.max_concurrent_requests; else document.max_concurrent_requests = limit;
  if (exclusive === undefined) delete document.upstream_account_exclusive; else document.upstream_account_exclusive = exclusive;
  document.providers.forEach((provider, index) => { const concurrency = providers[index]; if (concurrency !== undefined) (provider as LimitDocument["providers"][number]).limits = { concurrency }; });
  return document as ConfigDocument;
}
const receipt = (revision: string) => new Response(JSON.stringify({ revision, warnings: [], selections: {} }));

function harness(options: { connected?: boolean; initial?: ConfigDocument | null } = {}) {
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: options.connected === false ? "disconnected" : "connected", generation: 1, snapshot: fixture() });
  const document = shallowRef<ConfigDocument | null>(options.initial === undefined ? limitDocument(undefined) : options.initial);
  const successes: string[] = [], errors: string[] = [], puts: { body: Record<string, unknown>; signal: AbortSignal }[] = [];
  let reloads = 0, reloadImpl: () => Promise<boolean> = async () => true, putImpl: () => Promise<Response> = async () => receipt("b".repeat(64));
  const config = {
    available: computed(() => state.value.phase === "connected" && !state.value.stale),
    currentDocument: computed(() => document.value),
    reload: async () => { reloads++; return reloadImpl(); },
    // This harness exercises the existing limit flow; the real capability
    // gate is covered by allocation-save-gate.test.ts through useConfiguration.
    saveGate: () => ({ ok: true, reason: "" }),
  };
  const fetch: FetchLike = async (url, init) => {
    if (!url.endsWith("/api/v3/config") || init.method !== "PUT") throw new Error("unexpected synthetic request");
    puts.push({ body: JSON.parse(init.body!) as Record<string, unknown>, signal: init.signal });
    return putImpl();
  };
  const w = mount(defineComponent({ setup() {
    const controller = useRequestLimit(state, config, fetch, { begin: () => ({ success: text => successes.push(text), error: text => errors.push(text), update: () => {} }) });
    return () => h(RequestLimitSettings, { controller, disabled: false });
  } }));
  wrappers.push(w);
  const input = () => w.get<HTMLInputElement>("#request-limit-input"), save = () => w.get<HTMLButtonElement>("[data-request-limit-save]");
  const exclusiveInput = () => w.get<HTMLInputElement>("[data-request-exclusive-input]"), exclusiveSave = () => w.get<HTMLButtonElement>("[data-request-exclusive-save]");
  return {
    w, successful: successes, errors, puts, input, save, exclusiveInput, exclusiveSave,
    get reloads() { return reloads; },
    get generation() { return state.value.generation; },
    setDocument(next: ConfigDocument | null) { document.value = next; },
    setGeneration(generation: number) { state.value = { ...state.value, generation }; },
    setReload(next: () => Promise<boolean>) { reloadImpl = next; },
    setPut(next: () => Promise<Response>) { putImpl = next; },
  };
}

describe("request limit settings", () => {
  it("shows the effective value with default 32 and rejects values outside 1–128", async () => {
    const x = harness(); await flushPromises();
    expect(x.input().element.value).toBe("32");
    expect(x.w.get("[data-request-limit-effective]").text()).toBe("32");
    expect(x.w.text()).toContain("默认 32");
    const stored = harness({ initial: limitDocument(8) }); await flushPromises();
    expect(stored.input().element.value).toBe("8");
    expect(stored.w.get("[data-request-limit-effective]").text()).toBe("8");
    await x.input().setValue("");
    expect(x.w.get("[data-request-limit-invalid]").text()).toContain("请输入 1–128 的整数");
    expect(x.save().element.disabled).toBe(true);
    for (const raw of ["0", "129", "1.5"]) { await x.input().setValue(raw); expect(x.save().element.disabled).toBe(true); }
    await x.input().setValue("1"); expect(x.save().element.disabled).toBe(false);
    await x.input().setValue("128"); expect(x.save().element.disabled).toBe(false);
    await x.input().setValue("32"); expect(x.save().element.disabled).toBe(true);
    expect(x.puts).toEqual([]);
  });

  it("shows the exclusive switch off by default and requires confirmation before enabling it", async () => {
    const x = harness(); await flushPromises();
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    expect(x.exclusiveInput().element.checked).toBe(false);
    expect(x.exclusiveSave().element.disabled).toBe(true);
    expect(x.w.text()).toContain("按协议、域名和端口区分上游，不按路径");
    expect(x.w.text()).toContain("只限制代理推理");
    expect(x.w.text()).toContain("新请求沿用正在通信的账号，同账号仍可并发");
    expect(x.w.text()).toContain("所有通信结束后才可切换账号");
    expect(x.w.text()).toContain("热开启不会终止在途请求");
    expect(x.w.text()).toContain("其他上游互不影响");
    await x.exclusiveInput().setValue(true);
    expect(x.exclusiveSave().element.disabled).toBe(false);
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    const gate = barrier<void>();
    x.setReload(async () => { await gate.promise; x.setDocument(limitDocument(32, [], "b".repeat(64), true)); return true; });
    await x.exclusiveSave().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    expect(x.puts[0].body).toMatchObject({ base_revision: "a".repeat(64), max_concurrent_requests: 32, upstream_account_exclusive: true });
    expect(x.w.get("[data-request-limit-status]").text()).toContain("等待 Core 确认");
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    expect(x.successful).toEqual([]);
    gate.resolve(); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("请求设置已保存，立即生效");
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("开");
    expect(x.exclusiveInput().element.checked).toBe(true);
    expect(x.successful).toEqual(["请求设置已保存，立即生效"]);
  });

  it("sends an explicit false when turning the exclusive switch off", async () => {
    const x = harness({ initial: limitDocument(32, [], "a".repeat(64), true) }); await flushPromises();
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("开");
    expect(x.exclusiveInput().element.checked).toBe(true);
    await x.exclusiveInput().setValue(false);
    x.setReload(async () => { x.setDocument(limitDocument(32, [], "b".repeat(64), false)); return true; });
    await x.exclusiveSave().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    expect(x.puts[0].body.upstream_account_exclusive).toBe(false);
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    expect(x.exclusiveInput().element.checked).toBe(false);
    expect(x.successful).toEqual(["请求设置已保存，立即生效"]);
  });

  it("restores the authoritative switch when another publication replaces a pending toggle", async () => {
    const x = harness(); await flushPromises();
    x.setReload(async () => false);
    await x.exclusiveInput().setValue(true);
    await x.exclusiveSave().trigger("click"); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("已保存，正在等待 Core 确认…");
    expect(x.exclusiveInput().element.checked).toBe(true);
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    x.setDocument(limitDocument(32, [], "e".repeat(64), false)); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("配置已被其他地方修改，已刷新");
    expect(x.errors).toEqual(["配置已被其他地方修改，已刷新"]);
    expect(x.exclusiveInput().element.checked).toBe(false);
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
    expect(x.successful).toEqual([]);
  });

  it("ignores a pending exclusive toggle after the connection identity changed", async () => {
    const x = harness(); await flushPromises();
    const gate = barrier<void>(), target = 1;
    x.setReload(async () => { await gate.promise; if (x.generation === target) x.setDocument(limitDocument(32, [], "b".repeat(64), true)); return true; });
    await x.exclusiveInput().setValue(true);
    await x.exclusiveSave().trigger("click"); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toContain("等待 Core 确认");
    x.setGeneration(2); x.setDocument(limitDocument(32, [], "c".repeat(64), false)); await flushPromises();
    gate.resolve(); await flushPromises();
    expect(x.successful).toEqual([]); expect(x.errors).toEqual([]);
    expect(x.exclusiveInput().element.checked).toBe(false);
    expect(x.w.get("[data-request-exclusive-effective]").text()).toBe("关");
  });

  it("warns without blocking when the new value is below the provider concurrency sum", async () => {
    const x = harness({ initial: limitDocument(32, [3, 4, undefined]) }); await flushPromises();
    await x.input().setValue("6");
    expect(x.w.get("[data-request-limit-sum]").text()).toContain("7");
    expect(x.w.get("[data-request-limit-sum]").text()).toContain("提供商的并发上限可能用不满");
    expect(x.save().element.disabled).toBe(false);
    await x.input().setValue("7");
    expect(x.w.find("[data-request-limit-sum]").exists()).toBe(false);
    expect(x.save().element.disabled).toBe(false);
  });

  it("publishes with base_revision and only treats the value as effective after the receipt and matching reload", async () => {
    const x = harness(); await flushPromises();
    const gate = barrier<void>();
    x.setReload(async () => { await gate.promise; x.setDocument(limitDocument(64, [], "b".repeat(64))); return true; });
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    expect(x.puts[0].body.base_revision).toBe("a".repeat(64));
    expect(x.puts[0].body.max_concurrent_requests).toBe(64);
    expect(x.puts[0].body).not.toHaveProperty("upstream_account_exclusive");
    expect(x.w.get("[data-request-limit-status]").text()).toContain("等待 Core 确认");
    expect(x.w.get("[data-request-limit-effective]").text()).toBe("32");
    expect(x.successful).toEqual([]);
    gate.resolve(); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("请求设置已保存，立即生效");
    expect(x.successful).toEqual(["请求设置已保存，立即生效"]);
    expect(x.w.get("[data-request-limit-effective]").text()).toBe("64");
    expect(x.input().element.value).toBe("64");
  });

  it("preserves saved System One limits in a concurrency-only PUT", async () => {
    const initial = limitDocument(32);
    initial.models.push({ id: "decision", context_limit: 64000, output_limit: 8000 });
    initial.providers.push({
      ...initial.providers[1]!, id: "decision", protocol: "system-one", base_url: "https://decision.invalid/v1",
      models: [{ model: "decision", spec: { context_limit: 32000, output_limit: 4000, tools: false } }],
    });
    const x = harness({ initial });
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    expect(x.puts[0].body).toMatchObject({
      max_concurrent_requests: 64,
      models: expect.arrayContaining([{ id: "decision", context_limit: 64000, output_limit: 8000 }]),
      providers: expect.arrayContaining([expect.objectContaining({ id: "decision", models: [expect.objectContaining({
        spec: { context_limit: 32000, output_limit: 4000, tools: false },
      })] })]),
    });
  });

  it("keeps waiting when the immediate reload is superseded, then confirms on the next matching document", async () => {
    const x = harness(); await flushPromises();
    x.setReload(async () => false);
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("已保存，正在等待 Core 确认…");
    expect(x.errors).toEqual([]);
    expect(x.save().element.disabled).toBe(true);
    x.setDocument(limitDocument(64, [], "b".repeat(64))); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("请求设置已保存，立即生效");
    expect(x.successful).toEqual(["请求设置已保存，立即生效"]);
  });

  it("refreshes when another publication replaces the pending value before confirmation", async () => {
    const x = harness(); await flushPromises();
    x.setReload(async () => false);
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("已保存，正在等待 Core 确认…");
    x.setDocument(limitDocument(40, [], "e".repeat(64))); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toBe("配置已被其他地方修改，已刷新");
    expect(x.errors).toEqual(["配置已被其他地方修改，已刷新"]);
    expect(x.input().element.value).toBe("40");
    expect(x.successful).toEqual([]);
  });

  it("refreshes the authoritative value on a revision conflict with the spec notice", async () => {
    const x = harness(); await flushPromises();
    x.setPut(async () => new Response(JSON.stringify({ error: { code: "config_revision_conflict", message: "PRIVATE prose" } }), { status: 409 }));
    x.setReload(async () => { x.setDocument(limitDocument(40, [], "d".repeat(64))); return true; });
    await x.input().setValue("6");
    await x.save().trigger("click"); await flushPromises();
    expect(x.reloads).toBe(1);
    expect(x.w.get("[data-request-limit-status]").text()).toBe("配置已被其他地方修改，已刷新");
    expect(x.errors).toEqual(["配置已被其他地方修改，已刷新"]);
    expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.input().element.value).toBe("40");
    expect(x.w.get("[data-request-limit-effective]").text()).toBe("40");
    expect(x.successful).toEqual([]);
  });

  it("does not retry or claim success when publishing fails", async () => {
    const x = harness(); await flushPromises();
    x.setPut(async () => new Response("PRIVATE", { status: 500 }));
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    expect(x.w.get("[data-request-limit-status]").text()).toBe("保存请求设置失败，请明确重试（不会自动重试）");
    expect(x.errors).toEqual(["保存请求设置失败，请明确重试（不会自动重试）"]);
    expect(x.w.text()).not.toContain("PRIVATE");
    expect(x.w.get("[data-request-limit-effective]").text()).toBe("32");
  });

  it("is disabled and explains why when Core is not connected or the document is missing", async () => {
    const off = harness({ connected: false }); await flushPromises();
    expect(off.input().element.disabled).toBe(true);
    expect(off.save().element.disabled).toBe(true);
    expect(off.w.get("[data-request-limit-hint]").text()).toBe("连接 Core 后可修改");
    await off.save().trigger("click"); expect(off.puts).toEqual([]);

    const missing = harness({ initial: null }); await flushPromises();
    expect(missing.input().element.disabled).toBe(true);
    expect(missing.w.get("[data-request-limit-hint]").text()).toBe("配置尚未加载，暂时不能修改");
  });

  it("ignores a publish result that arrives after the connection identity changed", async () => {
    const x = harness(); await flushPromises();
    const gate = barrier<Response>();
    x.setPut(() => gate.promise);
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.puts).toHaveLength(1);
    x.setGeneration(2); x.setDocument(limitDocument(10, [], "c".repeat(64))); await flushPromises();
    gate.resolve(receipt("b".repeat(64))); await flushPromises();
    expect(x.successful).toEqual([]); expect(x.errors).toEqual([]);
    expect(x.reloads).toBe(0);
    expect(x.input().element.value).toBe("10");
  });

  it("ignores a confirmation that arrives after the connection identity changed", async () => {
    const x = harness(); await flushPromises();
    const gate = barrier<void>(), target = 1;
    x.setReload(async () => { await gate.promise; if (x.generation === target) x.setDocument(limitDocument(64, [], "b".repeat(64))); return true; });
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    expect(x.w.get("[data-request-limit-status]").text()).toContain("等待 Core 确认");
    x.setGeneration(2); x.setDocument(limitDocument(10, [], "c".repeat(64))); await flushPromises();
    gate.resolve(); await flushPromises();
    expect(x.successful).toEqual([]);
    expect(x.input().element.value).toBe("10");
  });

  it("drops a late publish result after unmount", async () => {
    const x = harness(); await flushPromises();
    const gate = barrier<Response>();
    x.setPut(() => gate.promise);
    await x.input().setValue("64");
    await x.save().trigger("click"); await flushPromises();
    x.w.unmount(); gate.resolve(receipt("b".repeat(64))); await flushPromises();
    expect(x.successful).toEqual([]); expect(x.errors).toEqual([]);
  });
});

describe("settings integration", () => {
  function settingsInvoke(command: string) {
    return Promise.resolve(command === "settings_get" ? { settings: { router_source: "bundled", router_path: "", config_path: null, state_dir: null, auto_start_core: false }, authority_revision: "1" }
      : command === "settings_inspect" ? { router_source: "bundled", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" }
      : command === "autostart_status" ? false : null);
  }
  it("adds the request group in 通用 and reflects draft and saving state", async () => {
    const dirty = ref(false), busy = ref(false), available = ref(false);
    const controller = { input: ref("32"), exclusive: ref(false), dirty, busy, available, document: ref(null), effective: ref(32), effectiveExclusive: ref(false), validation: computed(() => ""),
      sumWarning: computed(() => ""), hint: computed(() => "连接 Core 后可修改"), status: ref(""), statusError: ref(false), setInput: () => {}, setExclusive: () => {}, discard: () => {}, save: async () => false } as unknown as RequestLimitController;
    const w = mount(Settings, { props: { requestLimit: controller, disabled: true, settingsInvoke } }); wrappers.push(w);
    await flushPromises();
    const group = w.get("[data-settings-request]");
    expect(group.text()).toContain("同时处理的请求上限");
    expect(group.text()).toContain("同一上游只允许一个账号");
    expect(group.text()).toContain("默认关闭");
    expect(group.text()).toContain("按协议、域名和端口区分上游，不按路径");
    expect(group.text()).toContain("所有通信结束后才可切换账号");
    expect(group.text()).toContain("试用");
    expect(group.text()).toContain("默认 32");
    expect(group.text()).toContain("超过时排队，最多等 60 秒");
    expect(group.text()).toContain("调低上限不会中断正在跑的请求");
    expect(w.get<HTMLInputElement>("#request-limit-input").element.disabled).toBe(true);
    expect(group.text()).toContain("连接 Core 后可修改");
    expect((w.vm as unknown as { hasUnsaved(): boolean }).hasUnsaved()).toBe(false);
    dirty.value = true; await flushPromises();
    expect((w.vm as unknown as { hasUnsaved(): boolean }).hasUnsaved()).toBe(true);
    busy.value = true; await flushPromises();
    expect(w.emitted("saving")?.at(-1)).toEqual([true]);
    busy.value = false; await flushPromises();
    expect(w.emitted("saving")?.at(-1)).toEqual([false]);
  });
});

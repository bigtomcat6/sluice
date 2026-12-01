// @vitest-environment jsdom
// Provider detail dialog: header, one explicit refresh, passive quota reuse,
// extracted health, effective capabilities and the collapsed connection block.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { flushPromises, mount } from "@vue/test-utils";
import { computed, defineComponent, h, ref } from "vue";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import type { FetchLike } from "../src/control/api/client";
import type { ModelConfig, Snapshot } from "../src/control/api/schema";
import type { QuotaReport, QuotaWindow } from "../src/control/quota-client";
import { clearProviderHealthCache } from "../src/composables/useProviderHealth";
import { clearProviderRefreshCooldowns, providerRefreshRemaining, useProviderRefresh } from "../src/composables/useProviderRefresh";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";

const mounted: ReturnType<typeof mount>[] = [];
const EPOCH = "e".repeat(32);
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); });
beforeEach(() => {
  clearProviderHealthCache();
  clearProviderRefreshCooldowns();
  localStorage.clear();
});

function json(value: unknown, status = 200) { return new Response(JSON.stringify(value), { status }); }
function observation(over: Record<string, unknown> = {}) {
  return { model: "big", state: "healthy", observed_at: "2026-10-29T00:00:00Z", retry_at: null, status: 200, error_code: null, window_start: "2026-10-29T00:00:00Z", requests: 5, errors: 0, ttft_ms: 820, ...over };
}
function quotaReport(revision: string, over: Partial<QuotaReport> = {}): QuotaReport {
  return {
    provider: "a", vendor: "opencode-go", config_revision: revision, status: "ready", checked_at: "2026-10-29T00:00:00Z", updated_at: "2026-10-29T00:00:00Z",
    plan: { id: "go", resets_at: null },
    windows: [{ id: "rolling", unit: "percent", used: 25, limit: 100, remaining: 75, used_percent: 25, limited: false, resets_at: null }],
    balances: [], exhaustion: null, ...over,
  };
}

interface SetupOptions {
  windows?: QuotaWindow[];
  observations?: Record<string, unknown>[];
  healthStatus?: number;
  truncated?: boolean;
  credential?: string;
  runtime?: unknown;
  snapshotModels?: ModelConfig[];
  capabilities?: { tools: boolean; images: boolean; reasoning: boolean; image_upstream: boolean | null; input_modalities: string[] | null; output_modalities: string[] | null };
  baseURL?: string;
  preset?: string | null;
  holdHealth?: boolean;
  holdQuota?: boolean;
  catalog?: (url: string, revision: string) => Response | Promise<Response>;
}

function setup(options: SetupOptions = {}) {
  const raw = configFixture();
  raw.providers[0]!.preset = options.preset === undefined ? null : options.preset;
  Object.assign(raw.providers[0]!, { base_url: options.baseURL ?? "https://opencode.ai/zen/go/v1", name: "Go 账户" });
  const doc = decodeConfig(raw);
  const snapshot: Snapshot = fixture();
  snapshot.server_epoch = EPOCH;
  snapshot.config_revision = doc.revision;
  if (options.credential) snapshot.providers[0]!.credential_state = options.credential as Snapshot["providers"][number]["credential_state"];
  snapshot.providers[0]!.models = options.snapshotModels ?? [{ id: "deepseek", upstream: "deepseek", context_limit: 8192, output_limit: 4096 }];
  snapshot.providers[0]!.name = "Go 账户";

  const calls: { url: string; method: string }[] = [];
  let healthReads = 0, quotaReads = 0, quotaPosts = 0;
  let releaseHealth: ((response: Response) => void) | undefined;
  let releaseQuota: ((response: Response) => void) | undefined;
  const healthResponse = () => json({ provider: "a", server_epoch: EPOCH, config_revision: doc.revision, as_of: "2026-10-29T00:00:00Z", observations: options.observations ?? [], truncated: options.truncated ?? false });
  const quotaResponse = () => json(quotaReport(doc.revision, options.windows ? { windows: options.windows } : {}));
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method });
    if (url.endsWith("/api/v3/providers/a/health")) {
      healthReads++;
      if (options.healthStatus) return new Response("", { status: options.healthStatus });
      if (options.holdHealth && releaseHealth === undefined) return new Promise<Response>(resolve => { releaseHealth = resolve; });
      return healthResponse();
    }
    if (url.endsWith("/api/v3/runtime/image-refusals")) return json(options.runtime ?? { refusals: [] });
    if (url.includes("/models/catalog")) return options.catalog ? options.catalog(url, doc.revision) : new Response("", { status: 404 });
    if (url.includes("/quota")) {
      if (init.method === "POST") quotaPosts++; else quotaReads++;
      if (options.holdQuota && init.method !== "POST" && releaseQuota === undefined) return new Promise<Response>(resolve => { releaseQuota = resolve; });
      return quotaResponse();
    }
    return new Response("", { status: 404 });
  };
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
  mounted.push(w);
  return { w, doc, snapshot, fetch, calls, healthReads: () => healthReads, quotaReads: () => quotaReads, quotaPosts: () => quotaPosts, releaseHealth: () => { const release = releaseHealth; releaseHealth = undefined; release?.(healthResponse()); }, releaseQuota: () => { const release = releaseQuota; releaseQuota = undefined; release?.(quotaResponse()); } };
}

async function open(w: ReturnType<typeof mount>, id = "a") {
  await w.get(`[data-provider-select="${id}"]`).trigger("click");
  await flushPromises();
}
function detail(w: ReturnType<typeof mount>) { return w.get("[data-provider-detail]"); }

describe("provider details", () => {
  it("renders the name once and reuses the row's passive quota read", async () => {
    const { w, healthReads, quotaReads, quotaPosts } = setup({ observations: [observation()] });
    await flushPromises();
    expect(quotaReads()).toBe(1);
    await open(w);
    expect(healthReads()).toBe(1);
    expect(quotaReads()).toBe(1);
    expect(quotaPosts()).toBe(0);
    const panel = detail(w);
    expect(panel.text().split("Go 账户").length - 1).toBe(1);
    expect(panel.findAll("[data-detail-refresh]")).toHaveLength(1);
    expect(panel.get("[data-detail-refresh]").attributes("aria-label")).toBe("刷新额度和健康");
    expect(panel.find("[data-quota-status]").exists()).toBe(false);
    expect(panel.text()).not.toContain("订阅：go");
    expect(panel.get(".quota-window-value").text()).toBe("剩余 75%");
    expect(document.activeElement).toBe(panel.get("dialog").element);
    const notes = panel.get("[data-quota-notes]");
    expect(notes.isVisible()).toBe(false);
    await panel.get("[data-quota-notes-toggle]").trigger("click");
    expect(panel.get("[data-quota-notes-toggle]").attributes("aria-expanded")).toBe("true");
    expect(notes.isVisible()).toBe(true);
    expect(notes.text()).toContain("5 小时额度：已用 25% · 剩余 75%");
    expect(notes.text()).toContain("多个 key 可能共享账户额度，不要相加。");
    expect(panel.text()).not.toContain("刷新额度");
    expect(panel.text()).not.toContain("查看健康观察");
    expect(panel.text()).not.toContain("刷新本地观察");
    const body = panel.element.querySelector(".detail-dialog-body > .provider-detail-body") as HTMLElement;
    const order = [...body.querySelectorAll(":scope > section, :scope > details")].map(node => node.tagName === "DETAILS" ? "连接" : node.getAttribute("aria-label"));
    expect(order).toEqual(["订阅额度", "模型", "使用", "连接"]);
  });

  it("shows one refresh in progress and enforces the ten-second cooldown", async () => {
    vi.useFakeTimers();
    const { w, healthReads, quotaPosts } = setup({ observations: [observation()] });
    await flushPromises();
    await open(w);
    expect(healthReads()).toBe(1);
    const button = w.get("[data-detail-refresh]");
    expect(button.text()).toBe("10s");
    expect(button.attributes("disabled")).toBeDefined();
    expect(button.attributes("title")).toBe("10 秒内只能刷新一次");
    await vi.advanceTimersByTimeAsync(5000);
    expect(button.text()).toBe("5s");
    await vi.advanceTimersByTimeAsync(5000);
    expect(button.text()).toBe("");
    expect(button.attributes("title")).toBeUndefined();
    await button.trigger("click");
    await flushPromises();
    expect(healthReads()).toBe(2);
    expect(quotaPosts()).toBe(1);
    expect(w.get("[data-detail-refresh]").text()).toBe("10s");
  });

  it("keeps the toolbar blocked while a passive quota read is in flight", async () => {
    vi.useFakeTimers();
    const { w, healthReads, quotaPosts, releaseQuota } = setup({ observations: [observation()], holdQuota: true });
    await flushPromises();
    await open(w);
    expect(w.get("[data-quota-status]").text()).toBe("正在查询额度…");
    // Opening still reads health once; only the explicit refresh waits for the
    // passive quota GET, otherwise its quota POST would be silently dropped.
    expect(healthReads()).toBe(1);
    await vi.advanceTimersByTimeAsync(10_000);
    const blocked = w.get("[data-detail-refresh]");
    // Only the icon remains; nothing but the cooldown paints a second label.
    expect(blocked.text()).toBe("");
    expect(blocked.attributes("disabled")).toBeDefined();
    expect(blocked.attributes("title")).toBe("额度正在读取，暂时无法刷新");
    await blocked.trigger("click");
    await flushPromises();
    expect(healthReads()).toBe(1);
    expect(quotaPosts()).toBe(0);
    releaseQuota();
    await flushPromises();
    const ready = w.get("[data-detail-refresh]");
    expect(ready.attributes("disabled")).toBeUndefined();
    expect(ready.attributes("title")).toBeUndefined();
    await ready.trigger("click");
    await flushPromises();
    expect(healthReads()).toBe(2);
    expect(quotaPosts()).toBe(1);
    expect(w.get("[data-detail-refresh]").text()).toBe("10s");
  });

  it("reuses completed health across a cooldown reopen and never posts quota on open", async () => {
    vi.useFakeTimers();
    const { w, healthReads, quotaPosts } = setup({ observations: [observation()] });
    await flushPromises();
    await open(w);
    expect(w.get("[data-provider-detail]").text()).toContain("正常 · 首字 820ms");
    await w.get('[aria-label="关闭提供商详情"]').trigger("click");
    await flushPromises();
    expect(w.find("[data-provider-detail]").exists()).toBe(false);
    await open(w);
    expect(healthReads()).toBe(1);
    expect(quotaPosts()).toBe(0);
    expect(w.get("[data-provider-detail]").text()).toContain("正常 · 首字 820ms");
    expect(w.get("[data-detail-refresh]").text()).toBe("10s");
  });

  it("refreshes health without posting quota for an unbound OpenDesign provider", async () => {
    vi.useFakeTimers();
    const raw = configFixture();
    raw.providers[0]!.preset = null;
    Object.assign(raw.providers[0]!, { base_url: "https://amr-link.open-design.ai/v1", name: "OpenDesign" });
    const doc = decodeConfig(raw);
    const snapshot: Snapshot = fixture();
    snapshot.server_epoch = EPOCH;
    snapshot.config_revision = doc.revision;
    let healthReads = 0, quotaCalls = 0;
    let releaseAuth: ((response: Response) => void) | undefined;
    const unbound = { provider: "a", config_revision: doc.revision, status: "none", binding_revision: "", account_label: "", workspace_label: "", attempt: null, error_code: "", warnings: [] };
    const fetch: FetchLike = async (url, init) => {
      // The unbound account read stays pending; it must not block the
      // health-only refresh, because no quota request would be sent anyway.
      if (url.endsWith("/quota-auth")) return new Promise<Response>(resolve => { releaseAuth = resolve; });
      if (url.endsWith("/api/v3/providers/a/health")) {
        healthReads++;
        return json({ provider: "a", server_epoch: EPOCH, config_revision: doc.revision, as_of: "2026-10-29T00:00:00Z", observations: [], truncated: false });
      }
      if (url.endsWith("/api/v3/runtime/image-refusals")) return json({ refusals: [] });
      if (url.includes("/quota")) { if (init.method === "POST") quotaCalls++; return json(quotaReport(doc.revision)); }
      return new Response("", { status: 404 });
    };
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    await open(w);
    expect(healthReads).toBe(1);
    expect(quotaCalls).toBe(0);
    await vi.advanceTimersByTimeAsync(10_000);
    const button = w.get("[data-detail-refresh]");
    expect(button.attributes("disabled")).toBeUndefined();
    await button.trigger("click");
    await flushPromises();
    expect(healthReads).toBe(2);
    expect(quotaCalls).toBe(0);
    releaseAuth?.(json(unbound));
    await flushPromises();
    expect(quotaCalls).toBe(0);
  });

  it("reads health exactly once when the dialog opens, not once per model", async () => {
    const { w, healthReads } = setup({ observations: [observation()] });
    await flushPromises();
    await open(w);
    expect(healthReads()).toBe(1);
  });

  it("renders effective capability icons and the keyboard popover, not stale snapshot booleans", async () => {
    const raw = configFixture();
    raw.providers[0]!.preset = null;
    Object.assign(raw.providers[0]!, { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
    Object.assign(raw.providers[0]!.models[0]!, { model: "big", upstream: "big-upstream", spec: { context_limit: 200000, output_limit: 64000, input_limit: 128000, tools: true, images: true, reasoning: true } });
    Object.assign(raw.models[0]!, { capabilities: { tools: true, images: true, reasoning: true } });
    raw.router_version = 7;
    const doc = decodeConfig(raw);
    const snapshot: Snapshot = fixture();
    snapshot.server_epoch = EPOCH;
    snapshot.config_revision = doc.revision;
    // This snapshot is stale for the same local model: it must never supply the
    // capability flags shown for the current wire model.
    snapshot.providers[0]!.models = [{ id: "big", upstream: "old-upstream", context_limit: 1000, output_limit: 100, capabilities: { tools: false, images: false, reasoning: false, image_upstream: false, input_modalities: null, output_modalities: null } }];
    const calls: string[] = [];
    const fetch: FetchLike = async (url, init) => {
      calls.push(`${init.method} ${url}`);
      if (url.endsWith("/api/v3/providers/a/health")) return json({ provider: "a", server_epoch: EPOCH, config_revision: doc.revision, as_of: "2026-10-29T00:00:00Z", observations: [observation()], truncated: false });
      if (url.endsWith("/api/v3/runtime/image-refusals")) return json({ refusals: [{ provider: "a", model: "big", upstream_model: "big-upstream", first_refused_at: "2026-11-24T10:00:00Z" }] });
      if (url.includes("/quota")) return json(quotaReport(doc.revision));
      return new Response("", { status: 404 });
    };
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    await open(w);
    const panel = detail(w);
    expect(panel.text()).toContain("正常 · 首字 820ms");
    expect(panel.text()).toContain("200K 上下文");
    expect(panel.text()).toContain("64K 输出");
    expect(panel.text()).toContain("big → big-upstream");
    const firstModel = panel.get(".model-row");
    expect(firstModel.findAll("[data-capability-icon]").map(node => node.attributes("data-capability-icon"))).toEqual(["reasoning", "tools", "image"]);
    const cell = panel.get("[data-capability-cell]");
    await cell.trigger("focus");
    await flushPromises();
    const popover = w.get("[data-capability-popover]");
    expect(popover.findAll("[data-capability-row]").map(node => node.attributes("data-capability-row"))).toEqual(["text", "image", "reasoning", "tools"]);
    expect(popover.get("[data-capability-row='text']").text()).toContain("输入和输出");
    expect(popover.get("[data-capability-row='image']").text()).toContain("输入");
    expect(popover.get("[data-capability-row='image']").text()).toContain("当前图片声明：支持");
    expect(popover.get("[data-capability-row='image']").text()).toContain("运行时拒图：2026-11-24T10:00:00Z（首次，Core 本次运行）");
    expect(popover.get("[data-capability-row='image']").text()).toContain("你的设置：支持");
    expect(popover.get("[data-capability-row='image']").text()).toContain("上游结果：未知");
    expect(popover.get("[data-capability-row='reasoning']").text()).toContain("✓");
    expect(popover.get("[data-capability-row='reasoning']").text()).toContain("高");
    expect(popover.get("[data-capability-row='tools']").text()).toContain("✓");
    expect(popover.get("[data-capability-limits]").text()).toContain("上下文 200K · 最大输出 64K · 输入上限 128K");
    const escape = new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true });
    document.dispatchEvent(escape);
    expect(escape.defaultPrevented).toBe(true);
    await flushPromises();
    expect(w.find("[data-capability-popover]").exists()).toBe(false);
    expect(w.find("[data-provider-detail]").exists()).toBe(true);
  });

  it("uses a same-revision snapshot's effective capability flags when they are exact", async () => {
    const raw = configFixture();
    raw.providers[0]!.preset = null;
    Object.assign(raw.providers[0]!, { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
    Object.assign(raw.models[0]!, { capabilities: { tools: true, images: true, reasoning: true } });
    const doc = decodeConfig(raw);
    const snapshot: Snapshot = fixture();
    snapshot.server_epoch = EPOCH;
    snapshot.config_revision = doc.revision;
    snapshot.providers[0]!.models = [{ id: "big", upstream: "big-upstream", context_limit: 200000, output_limit: 20000, capabilities: { tools: false, images: false, reasoning: false, image_upstream: null, input_modalities: null, output_modalities: null } }];
    const fetch: FetchLike = async (url, init) => url.endsWith("/api/v3/providers/a/health")
      ? json({ provider: "a", server_epoch: EPOCH, config_revision: doc.revision, as_of: "2026-10-29T00:00:00Z", observations: [], truncated: false })
      : url.endsWith("/api/v3/runtime/image-refusals") ? json({ refusals: [] })
      : url.includes("/quota") ? json(quotaReport(doc.revision)) : new Response("", { status: 404 });
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    await open(w);
    expect(detail(w).get(".model-row").findAll("[data-capability-icon]").map(node => node.attributes("data-capability-icon"))).toEqual([]);
  });

  it("separates usage tags, the collapsed connection summary and the System One note", async () => {
    const { w } = setup();
    await flushPromises();
    await open(w);
    const panel = detail(w);
    expect(panel.get("[data-provider-current-routes]").text()).toContain("deepseek");
    expect(panel.get("[data-provider-references]").text()).toContain("build");
    expect(panel.get("[data-provider-groups]").text()).toBe("暂无");
    const connection = panel.get(".connection-section");
    expect(connection.attributes("open")).toBeUndefined();
    expect(connection.get("summary").text()).toContain("opencode.ai");
    expect(connection.get("summary").text()).toContain("OpenAI Chat");
    expect(connection.get("summary").text()).toContain("••••1234");
    expect(connection.get("[data-provider-protocol]").text()).toContain("openai-chat");
  });

  it("shows a System One note only for that protocol", async () => {
    const raw = configFixture();
    (raw.providers[1] as { protocol: string }).protocol = "system-one";
    raw.providers[1]!.base_url = "https://api.typesafe.ai/v1";
    const doc = decodeConfig(raw);
    const snapshot: Snapshot = fixture();
    snapshot.server_epoch = EPOCH;
    snapshot.config_revision = doc.revision;
    const fetch: FetchLike = async (url, init) => url.endsWith("/api/v3/runtime/image-refusals") ? json({ refusals: [] })
      : url.includes("/quota") ? json(quotaReport(doc.revision, { provider: "b" })) : new Response("", { status: 404 });
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    await open(w, "b");
    const panel = detail(w);
    const note = panel.get("[data-system-one-detail]");
    expect(note.text()).toContain("原生 decision");
    expect(note.text()).toContain("不与对话协议互转");
    expect(note.text()).toContain("/systemone");
    expect(note.text()).toContain("privacy_blocked");
    expect(note.text()).toContain("10000");
    expect(note.text()).toContain("14 天");
  });

  it("tones the credential state and includes its observation explanation", async () => {
    const { w } = setup({ credential: "locally_available" });
    await flushPromises();
    await open(w);
    const tag = detail(w).get(".detail-dialog-subtitle .foundation-status-tag");
    expect(detail(w).get(".detail-dialog-subtitle").text()).toContain("go");
    expect(tag.attributes("data-tone")).toBe("success");
    expect(tag.text()).toBe("本机可读取");
    expect(tag.attributes("title")).toContain("最近一次本地观察");
    expect(tag.attributes("title")).toContain("不代表服务那边已经验证通过");
    expect(detail(w).text().split("Go 账户").length - 1).toBe(1);
  });

  it("substitutes unknown tone and read failure without inventing health", async () => {
    const { w } = setup({ credential: "unavailable", healthStatus: 404 });
    await flushPromises();
    await open(w);
    const panel = detail(w);
    expect(panel.get(".detail-dialog-subtitle .foundation-status-tag").attributes("data-tone")).toBe("danger");
    expect(panel.get("[data-health-summary]").text()).toBe("健康观察暂不可用");
    expect(panel.get("[data-health-summary]").classes()).toContain("warning");
    expect(panel.find("[data-health-error]").exists()).toBe(false);
    expect(panel.get(".model-row .model-meta").text()).not.toContain("读取失败");
    expect(panel.text()).not.toContain("正常");
    // The instance has no spec; the global model's limits remain a valid
    // display fallback even when the snapshot's provider model differs.
    expect(panel.get(".model-row .model-limits").text()).toContain("200K");
  });

  it("disables the refresh button while a read is in flight and spins the icon", async () => {
    const { w, releaseHealth } = setup({ observations: [observation()], holdHealth: true });
    await flushPromises();
    await open(w);
    const button = w.get("[data-detail-refresh]");
    expect(button.text()).toBe("");
    expect(button.get(".refresh-icon").classes()).toContain("spinning");
    expect(button.attributes("disabled")).toBeDefined();
    releaseHealth();
    await flushPromises();
    expect(w.get("[data-detail-refresh]").text()).toBe("10s");
    expect(w.get("[data-detail-refresh]").get(".refresh-icon").classes()).not.toContain("spinning");
    expect(w.get("[data-detail-refresh]").attributes("disabled")).toBeDefined();
  });

  it("keeps a truncated observation notice", async () => {
    const { w } = setup({ observations: [observation()], truncated: true });
    await flushPromises();
    await open(w);
    expect(detail(w).get("[data-health-truncated]").text()).toBe("观察列表已截断");
  });

  it("leads a currency budget with its percentage and shows two decimals below", async () => {
    const raw = configFixture();
    raw.providers[0]!.preset = null;
    Object.assign(raw.providers[0]!, { base_url: "https://api.mistral.ai/v1", name: "Mistral" });
    const doc = decodeConfig(raw), snapshot: Snapshot = fixture();
    snapshot.server_epoch = EPOCH;
    snapshot.config_revision = doc.revision;
    const fetch: FetchLike = async (url, init) => {
      if (url.endsWith("/api/v3/providers/a/health")) return json({ provider: "a", server_epoch: EPOCH, config_revision: doc.revision, as_of: "2026-11-25T00:00:00Z", observations: [], truncated: false });
      if (url.endsWith("/api/v3/runtime/image-refusals")) return json({ refusals: [] });
      if (url.includes("/models/catalog")) return json({ provider: "a", config_revision: doc.revision, status: "not_loaded", updated_at: null, items: [], total: 0, truncated: false, next_cursor: null });
      if (url.includes("/quota")) {
        if (init.method === "POST") return json({ error: { code: "unexpected" } }, 500);
        return json({
          provider: "a", vendor: "mistral", config_revision: doc.revision, status: "ready", checked_at: "2026-11-25T00:00:00Z", updated_at: "2026-11-25T00:00:00Z",
          plan: { id: "Pro", resets_at: "2027-01-01T00:00:00Z" },
          windows: [
            { id: "monthly-vibe", unit: "currency", used: 15.56, limit: 150, remaining: 134.44, used_percent: 10.37, limited: null, resets_at: "2026-12-01T00:00:00Z", currency: "USD", payg_enabled: false },
            { id: "monthly-studio", unit: "currency", used: 0, limit: 50, remaining: 50, used_percent: 0, limited: null, resets_at: null, currency: "USD", informational: true },
          ],
          balances: [], exhaustion: null,
        });
      }
      return new Response("", { status: 404 });
    };
    const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot, connected: true, disabled: false, fetch, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    await open(w);
    const panel = detail(w);
    const values = panel.findAll(".quota-window-value");
    expect(values[0]!.text()).toBe("剩余 89.63%");
    expect(values[1]!.text()).toBe("剩余 100%");
    expect(panel.get("[data-mistral-budget]").text()).toContain("剩余 134.44 USD / 共 150.00 USD");
    expect(panel.get("[data-mistral-budget]").text()).toContain("重置");
    expect(panel.text()).not.toContain("订阅：Pro");
    expect(panel.get("[data-quota-notes]").text()).toContain("套餐重置");
    expect(panel.get("[data-quota-notes]").text()).toContain("剩余 134.44 USD");
    expect(panel.text()).toContain("这个 key 不消耗这份额度");
  });

  it("opens the model editor from the model heading", async () => {
    const { w } = setup();
    await flushPromises();
    await open(w);
    await detail(w).get("[data-add-models]").trigger("click");
    await flushPromises();
    expect(w.emitted("edit")?.at(-1)).toEqual(["a", false]);
  });

  it("keeps the add-model entry a 44px coarse-pointer target", () => {
    const source = readFileSync("src/components/ProviderDetails.vue", "utf8");
    expect(source).toMatch(/@media\(pointer:coarse\) \{ [^}]*\[data-add-models\][^}]*min-height: 44px/);
  });

  it("shows Free only for a configured upstream ID with a zero two-sided list price", async () => {
    const { w } = setup({
      catalog: (_url, revision) => json({
        provider: "a", config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z",
        list_source: "provider", reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [],
        // "big" is the local model ID, not this instance's wire model: only the
        // exact upstream ID may match.
        items: [catalogItem("big", "0", "0"), catalogItem("big-upstream", "1", "0"), catalogItem("small", "0.00", "0.000")],
        next_cursor: null, total: 3, truncated: false,
      }),
    });
    await flushPromises();
    await open(w);
    const rows = detail(w).findAll(".model-row");
    expect(rows[0]!.text()).toContain("big");
    expect(rows[0]!.find("[data-model-free]").exists()).toBe(false);
    expect(rows[1]!.get("[data-model-free]").text()).toBe("Free");
    expect(rows[1]!.get("[data-model-free]").attributes("data-tone")).toBe("muted");
    expect(rows[1]!.get("[data-model-free]").attributes("title")).toBe("models.dev 标价：输入 $0、输出 $0（每百万 token）");
  });

  it("shows no Free badge for a reference catalog or a failed read", async () => {
    const reference = setup({ catalog: (_url, revision) => json({ provider: "a", config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", list_source: "models.dev", reference_provider: "openrouter", items: [], next_cursor: null, total: 0, truncated: false }) });
    await flushPromises();
    await open(reference.w);
    expect(detail(reference.w).find("[data-model-free]").exists()).toBe(false);
    expect(detail(reference.w).text()).not.toContain("读取失败");

    const failed = setup({ catalog: () => new Response("", { status: 500 }) });
    await flushPromises();
    await open(failed.w);
    expect(detail(failed.w).find("[data-model-free]").exists()).toBe(false);
    expect(detail(failed.w).text()).not.toContain("目录");
  });

  it("reads at most five catalog pages and stops once every configured model matched", async () => {
    let paged = 0;
    const pagedSetup = setup({ catalog: (_url, revision) => {
      paged += 1;
      return json({ provider: "a", config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", list_source: "provider", reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [], items: [], next_cursor: `page-${paged}`, total: 0, truncated: false });
    } });
    await flushPromises();
    await open(pagedSetup.w);
    await flushPromises();
    await pagedSetup.w.unmount();
    mounted.splice(mounted.indexOf(pagedSetup.w), 1);
    expect(paged).toBe(5);

    let early = 0;
    const earlySetup = setup({ catalog: (_url, revision) => {
      early += 1;
      return json({ provider: "a", config_revision: revision, status: "loaded", updated_at: "2026-11-25T00:00:00Z", list_source: "provider", reference_provider: null, reference_updated_at: null, reference_version: null, reference_providers: [], items: [catalogItem("big-upstream", "0", "0"), catalogItem("small", "0", "0")], next_cursor: "more", total: 2, truncated: false });
    } });
    await flushPromises();
    await open(earlySetup.w);
    await flushPromises();
    await earlySetup.w.unmount();
    mounted.splice(mounted.indexOf(earlySetup.w), 1);
    expect(early).toBe(1);
  });
});

function catalogItem(upstream: string, input: string | null, output: string | null) {
  return {
    upstream_id: upstream, suggested_id: "big", importable: true, conflict: false, ambiguous: false, name: null,
    context_limit: null, output_limit: null, declared_capabilities: { tools: null, vision: null, reasoning: null }, source_metadata: {},
    list_price: input === null || output === null ? null : { currency: "USD", per_tokens: 1000000, input, output, cache_read: null, cache_write: null },
  };
}

describe("provider refresh guard", () => {
  it("neither runs nor restarts the cooldown while another read owns the refresh", async () => {
    const blocked = ref(true);
    const runs: string[] = [];
    const Host = defineComponent({
      setup() {
        const refresh = useProviderRefresh({ provider: computed(() => "guard"), read: async () => {}, run: async () => { runs.push("run"); }, enabled: () => true, blocked: () => blocked.value });
        return () => h("button", { "data-refresh": "", onClick: () => void refresh.refresh() }, refresh.label.value);
      },
    });
    const w = mount(Host);
    mounted.push(w);
    await w.get("[data-refresh]").trigger("click");
    await flushPromises();
    expect(runs).toEqual([]);
    expect(providerRefreshRemaining("guard", Date.now())).toBe(0);
    blocked.value = false;
    await flushPromises();
    await w.get("[data-refresh]").trigger("click");
    await flushPromises();
    expect(runs).toEqual(["run"]);
    expect(providerRefreshRemaining("guard", Date.now())).toBeGreaterThan(0);
  });
});

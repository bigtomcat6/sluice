// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import Providers from "../src/pages/Providers.vue";
import { decodeConfig } from "../src/control/config-client";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import type { FetchLike } from "../src/control/api/client";
import type { QuotaBalance, QuotaReport, QuotaWindow } from "../src/control/quota-client";

const mounted: ReturnType<typeof mount>[] = [];
// The fixtures below carry near-future reset instants. Freezing the clock keeps
// the percentage and reset wording stable wherever and whenever the suite runs;
// only Date is faked here.
beforeEach(() => { vi.useFakeTimers({ toFake: ["Date"] }); vi.setSystemTime(new Date(2026, 10, 19, 0, 0, 0)); });
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); });
function setup(windows: QuotaWindow[] = [{ id: "rolling", unit: "percent", used: 25, limit: 100, remaining: 75, used_percent: 25, limited: false, resets_at: null }], exhaustion?: unknown) {
  const raw = configFixture();
  raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
  const doc = decodeConfig(raw), reads: { url: string; signal: AbortSignal }[] = [];
  const fetch: FetchLike = async (url, init) => {
    reads.push({ url, signal: init.signal });
    return new Response(JSON.stringify({ provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "ready", checked_at: "2026-10-29T00:00:00Z", updated_at: "2026-10-29T00:00:00Z", plan: null, windows, balances: [], ...(exhaustion === undefined ? {} : { exhaustion }) }));
  };
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  return { w, reads };
}
function setupZro(windows: QuotaWindow[] = [
  { id: "free", unit: "percent", used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: "2026-11-20T00:00:00Z" },
  { id: "plan", unit: "units", used: 7.5, limit: 10, remaining: 2.5, used_percent: null, limited: false, resets_at: null },
], balances: QuotaBalance[] = [{ id: "purchased", unit: "units", remaining: 5 }]) {
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://zro.moonmath.ai/v1", name: "Zro" });
  const doc = decodeConfig(raw), reads: string[] = [];
  const fetch: FetchLike = async url => {
    reads.push(url);
    return new Response(JSON.stringify({ provider: "a", vendor: "zro", config_revision: doc.revision, status: "ready", checked_at: "2026-11-19T00:00:00Z", updated_at: "2026-11-19T00:00:00Z",
      plan: { id: "plan_2026", resets_at: null }, windows, balances }));
  };
  const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  return { w, reads };
}
function setupAmd(windows: QuotaWindow[] = [
  { id: "daily", unit: "pts", used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: "2026-11-21T00:00:00Z",
    by_model: [{ model: "DeepSeek-V4-Flash", requests: 0, total_tokens: 0, cost: 0 }, { model: "GLM-5.3-Flash", requests: 12, total_tokens: 345, cost: 1.25 }] },
], overrides: Partial<QuotaReport> = {}) {
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://developer.amd.com.cn/radeon/api/v1", name: "AMD Radeon" });
  const doc = decodeConfig(raw), reads: string[] = [];
  const fetch: FetchLike = async url => {
    reads.push(url);
    return new Response(JSON.stringify({ provider: "a", vendor: "amd-radeon-cloud", config_revision: doc.revision, status: "ready", checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z",
      plan: null, windows, balances: [], ...overrides }));
  };
  const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  return { w, reads };
}
function setupCommandCode(overrides: Partial<QuotaReport> = {}, frozenUntil?: string) {
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://api.commandcode.ai/provider/v1", name: "CommandCode" });
  const doc = decodeConfig(raw), reads: string[] = [];
  const fetch: FetchLike = async url => {
    reads.push(url);
    return new Response(JSON.stringify({ provider: "a", vendor: "commandcode", config_revision: doc.revision, status: "ready", checked_at: "2026-11-02T00:00:00Z", updated_at: "2026-11-02T00:00:00Z",
      plan: { id: "individual", resets_at: "2026-12-01T00:00:00Z" },
      windows: [
        { id: "rolling", unit: "credits", used: 10, limit: 100, remaining: 90, used_percent: 10, limited: false, resets_at: null },
        { id: "weekly", unit: "credits", used: 20, limit: 100, remaining: 80, used_percent: 20, limited: false, resets_at: null },
      ],
      balances: [{ id: "monthly", unit: "credits", remaining: 35 }, { id: "purchased", unit: "credits", remaining: 12.5 }, { id: "free", unit: "credits", remaining: 3 }], ...overrides }));
  };
  const snapshot = fixture();
  if (frozenUntil) snapshot.providers[0].quota_frozen_until = frozenUntil;
  const w = mount(Providers, { props: { document: doc, snapshot, connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  return { w, reads };
}

function setupMistral(overrides: Partial<QuotaReport> & { informational_window?: unknown } = {}, windowOverrides: Partial<QuotaWindow> = {}) {
  const raw = configFixture(); raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://api.mistral.ai/v1", name: "Mistral" });
  const doc = decodeConfig(raw), reads: string[] = [];
  const fetch: FetchLike = async url => {
    reads.push(url);
    return new Response(JSON.stringify({ provider: "a", vendor: "mistral", config_revision: doc.revision, status: "ready", checked_at: "2026-11-24T00:00:00Z", updated_at: "2026-11-24T00:00:00Z",
      plan: { id: "Pro", resets_at: null },
      windows: [{ id: "monthly-vibe", unit: "currency", used: 127.5, limit: 300, remaining: 172.5, used_percent: 42.5, limited: null, resets_at: "2099-12-01T00:00:00Z", currency: "EUR", payg_enabled: false, ...windowOverrides }],
      balances: [], ...overrides }));
  };
  const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
  mounted.push(w);
  return { w, reads };
}

it("shows a runtime image refusal first instant in provider details without changing the declaration", async () => {
  const raw = configFixture();
  raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
  const doc = decodeConfig(raw);
  const runtime = { refusals: [{ provider: "a", model: "big", upstream_model: "big-upstream", first_refused_at: "2026-11-24T10:00:00Z" }] };
  const quota = { provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "ready", checked_at: "2026-10-29T00:00:00Z", updated_at: "2026-10-29T00:00:00Z", plan: null, windows: [], balances: [] };
  const fetch: FetchLike = async url => url.endsWith("/api/v3/runtime/image-refusals")
    ? new Response(JSON.stringify(runtime))
    : new Response(JSON.stringify(quota));
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot: fixture(), connected: true, disabled: false, fetch, quotaFetch: fetch } });
  mounted.push(w);
  await flushPromises();
  await w.get("[data-provider-select='a']").trigger("click");
  await flushPromises();
  const cell = document.body.querySelector("[data-capability-cell]") as HTMLElement;
  cell.focus();
  await flushPromises();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("运行时拒图：2026-11-24T10:00:00Z（首次，Core 本次运行）");
  expect(image.textContent).toContain("当前图片声明：");
});

it("does not show an old runtime image refusal after rebinding the wire model", async () => {
  const raw = configFixture();
  raw.providers[0].preset = null;
  Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
  raw.providers[0].models[0] = { model: "big", upstream: "new-upstream" };
  const doc = decodeConfig(raw);
  const runtime = { refusals: [{ provider: "a", model: "big", upstream_model: "big-upstream", first_refused_at: "2026-11-24T10:00:00Z" }] };
  const quota = { provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "ready", checked_at: "2026-10-29T00:00:00Z", updated_at: "2026-10-29T00:00:00Z", plan: null, windows: [], balances: [] };
  const fetch: FetchLike = async url => url.endsWith("/api/v3/runtime/image-refusals")
    ? new Response(JSON.stringify(runtime))
    : new Response(JSON.stringify(quota));
  const w = mount(Providers, { attachTo: document.body, props: { document: doc, snapshot: fixture(), connected: true, disabled: false, fetch, quotaFetch: fetch } });
  mounted.push(w);
  await flushPromises();
  await w.get("[data-provider-select='a']").trigger("click");
  await flushPromises();
  const cell = document.body.querySelector("[data-capability-cell]") as HTMLElement;
  cell.focus();
  await flushPromises();
  const image = document.body.querySelector("[data-capability-row='image']") as HTMLElement;
  expect(image.textContent).toContain("运行时拒图：未知（Core 重启后不保留）");
  expect(image.textContent).not.toContain("2026-11-24T10:00:00Z");
});

describe("simple provider list", () => {
  it("treats AMD's manual display cap as local, not as group exhaustion", async () => {
    const raw = configFixture(), [cloudEntry, chromeEntry] = raw.providers;
    cloudEntry.preset = null; chromeEntry.preset = null;
    Object.assign(cloudEntry, { base_url: "https://developer.amd.com.cn/radeon/api/v1", name: "AMD Radeon Cloud", auth: { type: "env", env: "A_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] });
    Object.assign(chromeEntry, { base_url: "https://developer.amd.com.cn/radeon/api/v1", name: "AMD Radeon Chrome", auth: { type: "env", env: "B_KEY", has_key: false, key_hint: "" }, models: [{ model: "small" }] });
    raw.providers.splice(2);
    raw.links[0] = { ...raw.links[0], models: ["small"], model: "small", route: [{ provider: "a" }] };
    const doc = decodeConfig(raw);
    const fetch: FetchLike = async url => {
      const id = url.includes("/providers/b/") ? "b" : "a";
      return new Response(JSON.stringify({ provider: id, vendor: "amd-radeon-cloud", config_revision: doc.revision, status: "ready", checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z", plan: null, exhaustion: null,
        windows: [{ id: "daily", unit: "pts", used: id === "a" ? 5 : 0.2074, limit: 5, remaining: id === "a" ? 0 : 0.7926, used_percent: id === "a" ? 100 : 4.15, limited: false, resets_at: "2026-11-21T00:00:00Z", limit_source: "local", by_model: [] }], balances: [] }));
    };
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    const cloud = w.get('[data-provider-select="a"]'), chrome = w.get('[data-provider-select="b"]');
    expect(cloud.text()).not.toContain("额度已耗尽");
    expect(cloud.get(".provider-quota-left").text()).toBe("0%");
    expect(cloud.get("meter").attributes("aria-valuetext")).toBe("剩余 0 pts（本地上限）");
    expect(chrome.text()).not.toContain("额度已耗尽");
    expect(chrome.get(".provider-quota-left").text()).toBe("95.85%");
    expect(chrome.get("meter").attributes("aria-valuetext")).toBe("剩余 0.7926 pts（本地上限）");
    expect(w.get(".provider-group-heading").text()).toBe("developer.amd.com.cn · 2 个 · 1 个有额度");
  });

  it("shows the badge for a vendor stop even when an AMD display cap is saved", async () => {
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://developer.amd.com.cn/radeon/api/v1", name: "AMD Radeon Cloud" });
    const doc = decodeConfig(raw);
    const fetch: FetchLike = async url => new Response(JSON.stringify({ provider: "a", vendor: "amd-radeon-cloud", config_revision: doc.revision, status: "ready", checked_at: "2026-11-20T00:00:00Z", updated_at: "2026-11-20T00:00:00Z", plan: null, exhaustion: { windows: ["daily"], resets_at: null },
      windows: [{ id: "daily", unit: "pts", used: 5, limit: 10, remaining: 5, used_percent: 50, limited: null, resets_at: "2026-11-21T00:00:00Z", limit_source: "local", by_model: [] }], balances: [] }));
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get(".provider-quota-left").text()).toBe("50%");
    expect(row.get("meter").attributes("aria-valuetext")).toBe("剩余 5 pts（本地上限）");
    expect(row.text()).toContain("额度已耗尽");
  });

  it("shows the Core's confirmed runtime freeze badge without a reader or quota report", async () => {
    const raw = configFixture();
    raw.providers.splice(2);
    for (const provider of raw.providers) {
      provider.preset = null;
      Object.assign(provider, { base_url: "https://quota.example.invalid/v1", name: provider.id === "a" ? "Frozen" : "Other" });
    }
    const doc = decodeConfig(raw), snapshot = fixture();
    for (const provider of snapshot.providers) provider.base_url = "https://quota.example.invalid/v1";
    snapshot.providers[0].quota_frozen_until = "2027-01-01T00:00:00Z";
    const reads: string[] = [];
    const fetch: FetchLike = async url => { reads.push(url); return new Response("", { status: 404 }); };
    const w = mount(Providers, { props: { document: doc, snapshot, connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    expect(w.get('[data-provider-select="a"]').text()).toContain("额度已耗尽");
    expect(w.get('[data-provider-select="b"]').text()).not.toContain("额度已耗尽");
    expect(w.get(".provider-group-heading").text()).toContain("1 个已耗尽");
    // Neither row has a list-capable reader, so no quota report was requested.
    expect(reads).toHaveLength(0);
  });

  it("shows no exhaustion badge without an exhaustion projection", async () => {
    const { w, reads } = setup();
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).not.toContain('额度已耗尽');
    expect(row.find('.provider-simple-copy .foundation-status-tag').exists()).toBe(false);
    expect(row.get('.provider-simple-copy b').element.nextElementSibling?.tagName).toBe('SMALL');
    expect(reads).toHaveLength(1);
  });

  it("renders the danger badge immediately after the title without another read", async () => {
    const { w, reads } = setup(undefined, { windows: ['weekly'], resets_at: null });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    const copy = row.get('.provider-simple-copy'), title = copy.get('b'), badge = copy.get('.foundation-status-tag');
    expect(badge.text()).toBe('额度已耗尽');
    expect(badge.attributes('data-tone')).toBe('danger');
    expect(title.element.nextElementSibling).toBe(badge.element);
    expect(copy.element.lastElementChild?.tagName).toBe('SMALL');
    expect(reads).toHaveLength(1);
  });

  it("keeps an explicit null exhaustion without a badge", async () => {
    const { w } = setup(undefined, null);
    await flushPromises();
    expect(w.get('[data-provider-select="a"]').text()).not.toContain('额度已耗尽');
  });

  it("shows remaining quota before opening a floating detail and reuses the same read", async () => {
    const { w, reads } = setup();
    await flushPromises();
    expect(w.find('[data-provider-detail]').exists()).toBe(false);
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('meter').attributes('value')).toBe('75');
    expect(row.get('.provider-quota-left').text()).toBe('75%');
    expect(reads).toHaveLength(1);
    await row.trigger('click'); await flushPromises();
    expect(w.get('dialog').attributes('open')).toBeDefined();
    expect(w.get('[data-provider-detail]').text()).toContain('Go 账户');
    expect(reads).toHaveLength(1);
    await w.get('[aria-label="关闭提供商详情"]').trigger('click'); await flushPromises();
    expect(w.find('[data-provider-detail]').exists()).toBe(false);
    expect(w.get('[data-provider-select="a"] meter').attributes('value')).toBe('75');
    expect(reads).toHaveLength(1);
  });

  it("preserves unknown versus exhausted windows in the simple list", async () => {
    const { w } = setup([
      { id: "rolling", unit: "percent", used: null, limit: null, remaining: null, used_percent: null, limited: false, resets_at: null },
      { id: "weekly", unit: "percent", used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: null },
    ]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('meter')).toHaveLength(1);
    expect(row.get('meter').attributes('value')).toBe('0');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['剩余未知', '0%']);
  });

  it("shows Zro's free, plan and usage pack separately with percentages and explicit pack USD", async () => {
    const { w, reads } = setupZro();
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['免费', '套餐']);
    expect(row.findAll('meter').map(meter => meter.attributes('value'))).toEqual(['60', '25']);
    expect(row.get('[aria-label="套餐额度剩余百分比"]').attributes('aria-valuetext')).toBe('25%');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['60%', '25%']);
    expect(row.findAll('.provider-quota-balance').map(balance => balance.text())).toEqual(['用量包 5 USD']);
    expect(reads).toHaveLength(1);
  });

  it("shows an isolated Zro free percentage with its label", async () => {
    const { w } = setupZro([
      { id: 'free', unit: 'percent', used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null },
    ], []);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['免费']);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['60%']);
    expect(row.findAll('meter')).toHaveLength(1);
    expect(row.get('meter').attributes('value')).toBe('60');
    expect(row.get('meter').attributes('aria-valuetext')).toBe('60%');
    expect(row.find('[aria-label="免费额度剩余百分比"]').exists()).toBe(true);
    expect(row.text()).not.toContain('剩余');
  });

  it("keeps an isolated Zro free percentage beside a usage pack", async () => {
    const { w } = setupZro([
      { id: 'free', unit: 'percent', used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null },
    ], [{ id: 'purchased', unit: 'units', remaining: 5 }]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['免费']);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['60%']);
    expect(row.findAll('meter').map(meter => meter.attributes('value'))).toEqual(['60']);
    expect(row.get('[aria-label="免费额度剩余百分比"]').attributes('aria-valuetext')).toBe('60%');
    expect(row.findAll('.provider-quota-balance').map(balance => balance.text())).toEqual(['用量包 5 USD']);
  });

  it("keeps a units window's USD remainder when there is no denominator", async () => {
    const { w } = setupZro([
      { id: 'free', unit: 'percent', used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: null },
      { id: 'plan', unit: 'units', used: null, limit: null, remaining: 2.5, used_percent: null, limited: false, resets_at: null },
    ], []);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['剩余未知', '剩余 2.5 USD']);
    expect(row.findAll('meter')).toHaveLength(0);
  });

  it("keeps a zero Zro bucket distinct from an unknown one", async () => {
    const { w } = setupZro([
      { id: 'free', unit: 'percent', used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: '2026-11-20T00:00:00Z' },
      { id: 'plan', unit: 'units', used: 10, limit: 10, remaining: 0, used_percent: null, limited: true, resets_at: null },
    ], [{ id: 'purchased', unit: 'units', remaining: 0 }]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['免费', '套餐']);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['剩余未知', '0%']);
    expect(row.findAll('.provider-quota-balance').map(balance => balance.text())).toEqual(['用量包 0 USD']);
    expect(row.findAll('meter')).toHaveLength(1);
    expect(row.get('meter').attributes('value')).toBe('0');
  });

  it("keeps CommandCode's reported estimate while showing the confirmed freeze badge", async () => {
    const { w } = setupCommandCode({
      plan: { id: "individual-goat", resets_at: "2099-12-01T00:00:00Z" },
      balances: [{ id: "monthly", unit: "credits", remaining: 0.0840296077 }, { id: "purchased", unit: "credits", remaining: 0 }, { id: "free", unit: "credits", remaining: 0 }],
    }, "2099-01-01T00:00:00Z");
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).toContain("额度已耗尽");
    // The freeze adds a badge only: the original 0.12% remaining estimate and
    // every window number stay exactly as the Core report projected them.
    expect(row.findAll('.provider-quota-left').at(-1)!.text()).toBe("0.12%");
    expect(row.findAll("meter").length).toBeGreaterThan(0);
  });

  it("shows CommandCode's monthly quota in the list and shares its estimate with the detail", async () => {
    const { w, reads } = setupCommandCode();
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['5 小时', '每周', '每月', '订阅']);
    expect(row.findAll('meter').map(meter => meter.attributes('value'))).toEqual(['90', '80', '50']);
    expect(row.get('[aria-label="每月额度剩余百分比（估算）"]').attributes('aria-valuetext')).toBe('50%');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['90%', '80%', '50%']);
    expect(row.findAll('.provider-quota-time').map(node => node.text()).at(-2)).toBe('随订阅重置');
    expect(row.findAll('.provider-quota-time').map(node => node.text()).at(-1)).toContain('本期结束');
    expect(row.text()).not.toContain('剩余 35');
    expect(row.findAll('.provider-quota-balance').map(balance => balance.text())).toEqual(['余额 12.5 credits', '余额 3 credits']);
    expect(w.find('[data-provider-detail]').exists()).toBe(false);
    await row.trigger('click'); await flushPromises();
    expect(w.get('.quota-estimate meter').attributes('value')).toBe('50');
    expect(w.get('.quota-estimate').text()).toContain('剩余 35 credits');
    expect(reads).toHaveLength(1);
  });

  it.each([{ remaining: 0, percent: '0' }, { remaining: 70, percent: '100' }])("shows CommandCode's $remaining-credit balance as $percent% remaining", async ({ remaining, percent }) => {
    const { w } = setupCommandCode({ balances: [{ id: 'monthly', unit: 'credits', remaining }] });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('[aria-label="每月额度剩余百分比（估算）"]').attributes('value')).toBe(percent);
    expect(row.findAll('.provider-quota-left').at(-1)!.text()).toBe(`${percent}%`);
    expect(row.text()).not.toContain(`剩余 ${remaining}`);
  });

  it.each([{ remaining: 85, text: '剩余未估算' }, { remaining: null, text: '剩余未知' }])("does not show raw monthly credits for an uncomputable $remaining-credit balance", async ({ remaining, text }) => {
    const { w } = setupCommandCode({ balances: remaining === null ? [] : [{ id: 'monthly', unit: 'credits', remaining }] });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toContain('每月');
    expect(row.findAll('meter')).toHaveLength(2);
    expect(row.findAll('.provider-quota-left').at(-1)!.text()).toBe(text);
    expect(row.text()).not.toContain('剩余 85');
  });

  it("keeps CommandCode's raw monthly balance without estimating an unconfirmed subscription", async () => {
    const { w } = setupCommandCode({ plan: null, windows: [] });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.find('meter').exists()).toBe(false);
    expect(row.text()).toContain('余额 35 credits');
  });

  it.each(['partial', 'stale'] as const)("keeps the monthly estimate and its %s warning in the list", async status => {
    const { w } = setupCommandCode({ status });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('[aria-label="每月额度剩余百分比（估算）"]').attributes('value')).toBe('50');
    expect(row.text()).toContain(status === 'partial' ? '部分额度暂不可用' : '上次额度，已过时');
  });

  it("suspends list reads and discards late results on tab change", async () => {
    let complete!: (r: Response) => void;
    let signal!: AbortSignal;
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1" });
    const w = mount(Providers, { props: { document: decodeConfig(raw), snapshot: fixture(), connected: true, disabled: false,
      quotaFetch: async (_url, init) => { signal = init.signal; return new Promise(resolve => { complete = resolve; }); } } });
    mounted.push(w);
    await w.get('[data-provider-tab="groups"]').trigger('click');
    expect(signal.aborted).toBe(true);
    complete(new Response('{}')); await flushPromises();
    expect(w.find('meter').exists()).toBe(false);
  });

  it("shows AMD's daily remaining pts and known reset, then reuses the read for the model detail", async () => {
    const { w, reads } = setupAmd();
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['每日']);
    expect(row.findAll('meter').map(meter => meter.attributes('value'))).toEqual(['75']);
    expect(row.get('meter').attributes('aria-valuetext')).toBe('剩余 3.75 pts');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['75%']);
    expect(row.text()).not.toContain('USD');
    expect(reads).toHaveLength(1);
    await row.trigger('click'); await flushPromises();
    expect(w.get('[data-provider-detail] .quota-models tbody').text()).toContain('GLM-5.3-Flash');
    expect(w.get('[data-provider-detail]').text()).toContain('已用 1.25 pts / 上限 5 pts · 剩余 3.75 pts');
    expect(reads).toHaveLength(1);
  });

  it("marks an AMD cap as local in the list and detail and keeps it out of the default read", async () => {
    const { w, reads } = setupAmd([{ id: 'daily', unit: 'pts', used: 1.25, limit: 5, remaining: 3.75, used_percent: 25, limited: false, resets_at: '2026-11-21T00:00:00Z', limit_source: 'local', by_model: [] }]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('meter').attributes('aria-valuetext')).toBe('剩余 3.75 pts（本地上限）');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['75%']);
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    expect(detail.get('[data-limit-source="local"]').text()).toBe('本地上限');
    expect(detail.text()).toContain('已用 1.25 pts / 上限 5 pts（本地上限） · 剩余 3.75 pts');
    expect(detail.get('[data-local-limit-note]').text()).toContain('本地上限来自本机设置');
    expect(detail.get('[data-local-limit-note]').text()).toContain('不改变路由、请求上限或 AMD 返回的用量');
    expect(reads).toHaveLength(1);
  });

  it.each([
    { limit: null, remaining: null, used_percent: null, limited: null },
    { limit: 0, remaining: 0, used_percent: 100, limited: true },
  ])("shows only reported spend for AMD's zero cap ($limit) and never a remaining, percentage or limit claim", async cap => {
    const { w } = setupAmd([{ id: 'daily', unit: 'pts', used: 0.5, ...cap, resets_at: null, by_model: [] }] as QuotaWindow[]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.find('meter').exists()).toBe(false);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['已用 0.5 pts']);
    expect(row.text()).not.toContain('剩余');
    expect(row.text()).not.toContain('%');
    expect(row.text()).toContain('重置时间未知');
    expect(row.text()).not.toContain('已达限额');
    expect(row.text()).not.toContain('USD');
  });

  it.each(['partial', 'stale'] as const)("keeps AMD's %s warning beside the reported daily amount", async status => {
    const { w } = setupAmd(undefined, { status });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('.provider-quota-bar').attributes('title')).toContain('剩余 3.75 pts');
    expect(row.text()).toContain(status === 'partial' ? '部分额度暂不可用' : '上次额度，已过时');
  });

  it("does not show AMD's badge for an exhausted projection past its reset", async () => {
    const expired = '2020-01-01T00:00:00Z';
    const { w } = setupAmd(
      [{ id: 'daily', unit: 'pts', used: 5, limit: 5, remaining: 0, used_percent: 100, limited: true, resets_at: expired, by_model: [] }],
      { status: 'stale', exhaustion: { windows: ['daily'], resets_at: expired } },
    );
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).not.toContain('额度已耗尽');
  });

  it("drops AMD's badge after its reset when a later refresh fails", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(Date.parse('2026-11-25T11:59:00Z'));
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: 'https://developer.amd.com.cn/radeon/api/v1', name: 'AMD Radeon' });
    const doc = decodeConfig(raw);
    let calls = 0;
    const fetch: FetchLike = async () => {
      calls += 1;
      if (calls === 1) return new Response(JSON.stringify({ provider: 'a', vendor: 'amd-radeon-cloud', config_revision: doc.revision, status: 'ready', checked_at: '2026-11-25T11:59:00Z', updated_at: '2026-11-25T11:59:00Z', plan: null,
        exhaustion: { windows: ['daily'], resets_at: '2026-11-25T12:00:00Z' },
        windows: [{ id: 'daily', unit: 'pts', used: 5, limit: 5, remaining: 0, used_percent: 100, limited: true, resets_at: '2026-11-25T12:00:00Z', by_model: [] }], balances: [] }));
      throw new Error('quota_network');
    };
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).toContain('额度已耗尽');
    vi.setSystemTime(Date.parse('2026-11-25T12:01:00Z'));
    await vi.advanceTimersByTimeAsync(60000);
    await flushPromises();
    expect(calls).toBeGreaterThanOrEqual(2);
    expect(row.text()).not.toContain('额度已耗尽');
  });

  it("keeps a tiny positive local AMD remainder out of the red empty state", async () => {
    const { w } = setupAmd([{ id: 'daily', unit: 'pts', used: 999.96, limit: 1000, remaining: 0.04, used_percent: 99.996, limited: false, resets_at: null, limit_source: 'local', by_model: [] }]);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get('meter').attributes('aria-valuetext')).toBe('剩余 0.04 pts（本地上限）');
    expect(row.get('.provider-quota-left').text()).toBe('<0.01%');
    expect(row.get('meter').attributes('value')).toBe('0');
    expect(row.get('.provider-quota-bar').classes()).not.toContain('provider-quota-empty');
  });

  it.each(['auth_required', 'unavailable'] as const)("does not invent AMD zeros for a %s report", async status => {
    const { w } = setupAmd([], { status, updated_at: null });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.find('meter').exists()).toBe(false);
    expect(row.text()).not.toContain('0 pts');
    expect(row.text()).not.toContain('剩余');
    expect(row.text()).toContain(status === 'auth_required' ? '凭据无效或无权查询额度' : '额度暂不可用');
  });

  it("uses exact credit ratios and keeps wallet dollars separate from progress", async () => {
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://amr-link.open-design.ai/v1" });
    const doc = decodeConfig(raw), binding = '1'.repeat(32);
    const fetch: FetchLike = async url => new Response(JSON.stringify(url.endsWith('/quota-auth') ? {
      provider:'a',config_revision:doc.revision,status:'bound',binding_revision:binding,account_label:'示例账户',workspace_label:'示例工作区',attempt:null,error_code:'',warnings:[],
    } : {provider:'a',vendor:'opendesign',config_revision:doc.revision,binding_revision:binding,status:'ready',checked_at:'2026-10-29T00:00:00Z',updated_at:'2026-10-29T00:00:00Z',plan:null,
      windows:[{id:'rolling',unit:'credits',used:null,limit:null,remaining:null,used_percent:null,limited:false,resets_at:null,used_exact:'75000000000000000000',limit_exact:'100000000000000000000',remaining_exact:'25000000000000000000'},
        {id:'weekly',unit:'credits',used:null,limit:null,remaining:null,used_percent:null,limited:false,resets_at:null,used_exact:'99999999999999999999',limit_exact:'100000000000000000000',remaining_exact:'1'}],
      balances:[{id:'wallet',unit:'USD',remaining:null,exact_decimal:'0.00000001'}]}));
    const w = mount(Providers,{props:{document:doc,snapshot:fixture(),connected:true,disabled:false,quotaFetch:fetch}}); mounted.push(w);
    await flushPromises();
    const row=w.get('[data-provider-select="a"]');
    expect(row.findAll('meter')).toHaveLength(2);
    expect(row.findAll('meter')[0].attributes('value')).toBe('25');
    expect(row.text()).toContain('<0.01%');
    expect(row.text()).toContain('0.00000001 USD');
  });

  it("shows a negative wallet decimal in the list without converting it to zero", async () => {
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://amr-link.open-design.ai/v1" });
    const doc = decodeConfig(raw), binding = '1'.repeat(32);
    const fetch: FetchLike = async url => new Response(JSON.stringify(url.endsWith('/quota-auth') ? {
      provider:'a',config_revision:doc.revision,status:'bound',binding_revision:binding,account_label:'示例账户',workspace_label:'示例工作区',attempt:null,error_code:'',warnings:[],
    } : {provider:'a',vendor:'opendesign',config_revision:doc.revision,binding_revision:binding,status:'ready',checked_at:'2026-10-29T00:00:00Z',updated_at:'2026-10-29T00:00:00Z',plan:null,
      windows:[{id:'rolling',unit:'credits',used:null,limit:null,remaining:null,used_percent:null,limited:false,resets_at:null,used_exact:'100',limit_exact:'100',remaining_exact:'0'}],
      balances:[{id:'wallet',unit:'USD',remaining:null,exact_decimal:'-0.0012'}]}));
    const w = mount(Providers,{props:{document:doc,snapshot:fixture(),connected:true,disabled:false,quotaFetch:fetch}}); mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).toContain('钱包 -0.0012 USD');
  });

  it("cancels a detail-owned login on close and does not poll it from the passive row", async () => {
    vi.useFakeTimers();
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: 'https://amr-link.open-design.ai/v1' });
    const revision = raw.revision, calls: string[] = [];
    const none = {provider:'a',config_revision:revision,status:'none',binding_revision:'',account_label:'',workspace_label:'',attempt:null,error_code:'',warnings:[]};
    let current: unknown = none;
    const fetch: FetchLike = async (url, init) => {
      calls.push(`${init.method} ${url.split('/providers/a/')[1]}`);
      if (url.endsWith('/start')) current={...none,status:'pending',attempt:{id:'3'.repeat(32),user_code:'DEMO-1234',activation_url:'https://open-design.ai/cloud/cli/activate?deviceId=demo&userCode=DEMO-1234',expires_at:'2030-01-01T00:00:00Z',poll_after_seconds:2,account_label:'',workspace_label:''}};
      if (url.endsWith('/cancel')) current=none;
      return new Response(JSON.stringify(current));
    };
    const w=mount(Providers,{props:{document:decodeConfig(raw),snapshot:fixture(),connected:true,disabled:false,quotaFetch:fetch}});mounted.push(w);
    await flushPromises();
    expect(calls).toEqual(['GET quota-auth']);
    await w.get('[data-provider-select="a"]').trigger('click');await flushPromises();
    await w.get('[data-od-start]').trigger('click');await flushPromises();
    await w.get('[aria-label="关闭提供商详情"]').trigger('click');await flushPromises();
    await vi.advanceTimersByTimeAsync(10000);await flushPromises();
    expect(calls.filter(c=>c==='POST quota-auth/cancel')).toHaveLength(1);
    expect(calls.filter(c=>c==='POST quota-auth/poll')).toHaveLength(0);
    expect(w.find('[data-od-start]').exists()).toBe(false);
  });

  it("does not rapidly retry a failed passive binding read", async () => {
    vi.useFakeTimers();
    const raw=configFixture();raw.providers[0].preset=null;Object.assign(raw.providers[0],{base_url:'https://amr-link.open-design.ai/v1'});
    const fetch=vi.fn(async()=>new Response('{}',{status:503}));
    const w=mount(Providers,{props:{document:decodeConfig(raw),snapshot:fixture(),connected:true,disabled:false,quotaFetch:fetch}});mounted.push(w);
    await flushPromises();await vi.advanceTimersByTimeAsync(10000);await flushPromises();
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("names the queue in the collapsed row while retained meters and balances stay visible", async () => {
    vi.useFakeTimers();
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
    const doc = decodeConfig(raw);
    const ready = { provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "ready", checked_at: "2026-10-29T00:00:00Z", updated_at: "2026-10-29T00:00:00Z", plan: null,
      windows: [{ id: "weekly", unit: "percent", used: 40, limit: 100, remaining: 60, used_percent: 40, limited: false, resets_at: null }], balances: [{ id: "purchased", unit: "credits", remaining: 12.5 }] };
    const queued = { provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "unavailable", checked_at: "2026-10-29T00:00:00Z", updated_at: null, plan: null, windows: [], balances: [], error_code: "queued" };
    let reply: unknown = ready;
    const fetch: FetchLike = async () => new Response(JSON.stringify(reply));
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get("meter").attributes("value")).toBe("60");
    expect(row.findAll(".provider-quota-summary-note")).toHaveLength(0);

    reply = queued;
    await vi.advanceTimersByTimeAsync(60000);
    await flushPromises();
    // The retained projection still renders the collapsed row's meter and pack...
    expect(row.get("meter").attributes("value")).toBe("60");
    expect(row.findAll(".provider-quota-balance").map(balance => balance.text())).toEqual(["余额 12.5 credits"]);
    // ...and the queued wait is named beside them, not hidden by their presence.
    expect(row.findAll(".provider-quota-summary-note").map(node => node.text())).toEqual(["排队查询中"]);

    // The floating detail shares the same projection: its status names the wait
    // while the retained window stays rendered.
    await row.trigger("click");
    await flushPromises();
    const detail = w.get("[data-provider-detail]");
    expect(detail.get("[data-quota-status]").text()).toBe("排队查询中");
    expect(detail.text()).toContain("每周额度");
    expect(detail.text()).toContain("剩余 60%");
    expect(detail.text()).toContain("12.5 credits");
    expect(detail.get("meter").attributes("value")).toBe("60");
    await w.get('[aria-label="关闭提供商详情"]').trigger("click");
    await flushPromises();

    reply = ready;
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(row.findAll(".provider-quota-summary-note")).toHaveLength(0);
    expect(row.get("meter").attributes("value")).toBe("60");
  });

  it("shows only one queued label when nothing is retained in the collapsed row", async () => {
    vi.useFakeTimers();
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
    const doc = decodeConfig(raw);
    const fetch: FetchLike = async () => new Response(JSON.stringify({ provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "unavailable", checked_at: "2026-10-29T00:00:00Z", updated_at: null, plan: null, windows: [], balances: [], error_code: "queued" }));
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch } });
    mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll(".provider-quota-summary-note").map(node => node.text())).toEqual(["排队查询中"]);
    expect(row.find("meter").exists()).toBe(false);
  });

  it("shows the official Mistral Vibe month with native currency and reset, then reuses it for the detail", async () => {
    const { w, reads } = setupMistral();
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['Vibe 月']);
    expect(row.findAll('meter').map(meter => meter.attributes('value'))).toEqual(['57.5']);
    expect(row.get('meter').attributes('aria-valuetext')).toBe('57.5%');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['57.5%']);
    expect(row.get('.provider-quota-bar').attributes('title')).toContain('172.5 EUR');
    expect(row.get('.provider-quota-bar').attributes('title')).toContain('重置');
    expect(row.text()).toContain('重置');
    expect(row.text()).not.toContain('USD');
    expect(reads).toHaveLength(1);
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    expect(detail.text()).not.toContain('订阅：Pro');
    expect(detail.text()).toContain('Vibe 月度额度');
    expect(detail.get('.quota-window-value').text()).toBe('剩余 57.5%');
    expect(detail.get('[aria-label="Vibe 月度额度剩余百分比"]').attributes('value')).toBe('57.5');
    expect(detail.text()).toContain('已用 127.5 EUR / 上限 300 EUR · 剩余 172.5 EUR');
    expect(detail.text()).toContain('重置时间');
    expect(detail.text()).toContain('2099');
    expect(detail.get('[data-mistral-payg]').text()).toBe('按量付费：未启用（额度用尽后停止）');
    expect(detail.text()).not.toContain('USD');
    expect(reads).toHaveLength(1);
  });

  it("labels a Studio month without mixing it with Vibe and leaves an unknown currency unitless", async () => {
    const { w } = setupMistral(undefined, { id: 'monthly-studio', currency: undefined, payg_enabled: undefined });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['API 月']);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['57.5%']);
    expect(row.text()).not.toContain('EUR');
    expect(row.text()).not.toContain('USD');
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    expect(detail.text()).toContain('API 月度额度（Included API usage）');
    expect(detail.get('.quota-window-value').text()).toBe('剩余 57.5%');
    expect(detail.text()).toContain('已用 127.5 / 上限 300 · 剩余 172.5（币种未标明）');
    expect(detail.get('[data-mistral-payg]').text()).toBe('按量付费：未知（服务端未标明额度用尽后是否继续计费）');
    expect(detail.text()).not.toContain('USD');
  });

  it("keeps PAYG true at zero as continued paid usage and never raises an exhaustion badge", async () => {
    const { w } = setupMistral({ exhaustion: { windows: ['monthly-vibe'], resets_at: null } },
      { used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, payg_enabled: true });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).not.toContain('额度已耗尽');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['按量付费中']);
    expect(row.find('meter').exists()).toBe(false);
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    expect(detail.get('.quota-window-value').classes()).not.toContain('danger');
    expect(detail.text()).not.toContain('已达限额');
    expect(detail.text()).toContain('已达预算，继续按量付费');
    expect(detail.get('[data-mistral-payg]').text()).toBe('按量付费：已启用（超出预算后继续按量计费）');
  });

  it("uses danger styling only for Mistral's active hard stop", async () => {
    const { w } = setupMistral({ exhaustion: { windows: ['monthly-vibe'], resets_at: null } },
      { used: 300, remaining: 0, used_percent: 100, limited: true, payg_enabled: false });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).toContain('额度已耗尽');
    expect(row.get('.provider-quota-bar').classes()).toContain('provider-quota-empty');
    await row.trigger('click'); await flushPromises();
    const value = w.get('[data-provider-detail] .quota-window-value');
    expect(value.classes()).toContain('danger');
    expect(value.text()).toContain('已达限额');
  });

  it("keeps PAYG unknown at zero as a warning and keeps zero distinct from no data", async () => {
    const { w } = setupMistral(undefined, { used: 300, limit: 300, remaining: 0, used_percent: 100, limited: true, payg_enabled: undefined });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['0%']);
    expect(row.text()).not.toContain('已用完');
    expect(row.text()).not.toContain('按量付费继续');
    expect(row.get('meter').attributes('value')).toBe('0');
    const none = setupMistral(undefined, { used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: null, currency: undefined, payg_enabled: undefined });
    await flushPromises();
    const empty = none.w.get('[data-provider-select="a"]');
    expect(empty.findAll('.provider-quota-left').map(left => left.text())).toEqual(['剩余未知']);
    expect(empty.find('meter').exists()).toBe(false);
  });

  it("keeps a tiny nonzero remainder out of a hard stop and PAYG continuation", async () => {
    const { w } = setupMistral(undefined, { used: 99.999, limit: 100, remaining: 0.001, used_percent: 99.999, limited: false, payg_enabled: false });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).not.toContain('额度已耗尽');
    expect(row.text()).not.toContain('已用完');
    expect(row.text()).not.toContain('按量付费继续');
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['<0.01%']);
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    expect(detail.text()).toContain('剩余 0.001 EUR');
    expect(detail.text()).not.toContain('已达限额');
    expect(detail.text()).not.toContain('已达预算');
  });

  it("does not preserve a stale hard stop past its reset", async () => {
    const expired = "2020-01-01T00:00:00Z";
    const { w } = setupMistral({ status: 'stale', exhaustion: { windows: ['monthly-vibe'], resets_at: expired } },
      { used: 100, limit: 100, remaining: 0, used_percent: 100, limited: true, resets_at: expired, payg_enabled: false });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.text()).not.toContain('额度已耗尽');
    expect(row.text()).not.toContain('已用完');
    expect(row.text()).not.toContain('按量付费继续');
    await row.trigger('click'); await flushPromises();
    expect(w.get('[data-provider-detail]').text()).not.toContain('已达限额');
  });

  it("renders Mistral's second allowance without letting its zero raise an exhausted badge", async () => {
    const { w } = setupMistral({
      windows: [
        { id: 'monthly-vibe', unit: 'currency', used: 127.5, limit: 300, remaining: 172.5, used_percent: 42.5, limited: null, resets_at: '2099-12-01T00:00:00Z', currency: 'EUR', payg_enabled: false },
      ],
      informational_window: { id: 'monthly-studio', unit: 'currency', used: 50, limit: 50, remaining: 0, used_percent: 100, limited: true, resets_at: '2099-12-01T00:00:00Z', currency: 'USD', payg_enabled: false, informational: true },
      exhaustion: { windows: ['monthly-studio'], resets_at: null },
    });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.findAll('.provider-quota-label').map(label => label.text())).toEqual(['Vibe 月', 'API 月']);
    expect(row.findAll('.provider-quota-left').map(left => left.text())).toEqual(['57.5%', '0%']);
    expect(row.text()).not.toContain('额度已耗尽');
    expect(row.findAll('.provider-quota-bar.provider-quota-empty')).toHaveLength(0);
    await row.trigger('click'); await flushPromises();
    const detail = w.get('[data-provider-detail]');
    const values = detail.findAll('.quota-window-value');
    expect(values[0]!.classes()).not.toContain('danger');
    expect(values[1]!.text()).toBe('剩余 0%');
    expect(values[1]!.classes()).not.toContain('danger');
    expect(detail.get('[data-informational-note]').text()).toBe('这个 key 不消耗这份额度');
    expect(detail.text()).toContain('API 月度额度（Included API usage）');
  });

  it("appends a known reset even when usage is unknown", async () => {
    const { w } = setupMistral(undefined, { used: null, limit: null, remaining: null, used_percent: null, limited: null, resets_at: '2099-12-01T00:00:00Z', currency: undefined, payg_enabled: undefined });
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    const text = row.findAll('.provider-quota-left').map(left => left.text())[0];
    expect(text).toBe('剩余未知');
    expect(row.get('.provider-quota-bar').attributes('title')).toContain('重置');
    expect(row.get('.service-sr').text()).toContain('重置');
    expect(row.find('meter').exists()).toBe(false);
  });

  it("resamples an injected clock on the shared minute tick and visibility change", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(2026, 11, 2, 13, 50, 10));
    const raw = configFixture(); raw.providers[0].preset = null;
    Object.assign(raw.providers[0], { base_url: "https://opencode.ai/zen/go/v1", name: "Go 账户" });
    const doc = decodeConfig(raw);
    const reset = new Date(2026, 11, 2, 14, 49, 10).toISOString(), reportedAt = new Date().toISOString();
    const fetch: FetchLike = async () => new Response(JSON.stringify({
      provider: "a", vendor: "opencode-go", config_revision: doc.revision, status: "ready",
      checked_at: reportedAt, updated_at: reportedAt, plan: null,
      windows: [{ id: "rolling", unit: "percent", used: 10, limit: 100, remaining: 90, used_percent: 10, limited: false, resets_at: reset }],
      balances: [],
    }));
    const w = mount(Providers, { props: { document: doc, snapshot: fixture(), connected: true, disabled: false, quotaFetch: fetch, now: () => Date.now() } });
    mounted.push(w);
    await flushPromises();
    const row = w.get('[data-provider-select="a"]');
    expect(row.get(".provider-quota-time").text()).toBe("14:49 · 59分钟");
    await vi.advanceTimersByTimeAsync(50_000);
    await flushPromises();
    expect(row.get(".provider-quota-time").text()).toBe("14:49 · 58分钟");
    vi.setSystemTime(new Date(2026, 11, 2, 13, 52, 10));
    document.dispatchEvent(new Event("visibilitychange"));
    await flushPromises();
    expect(row.get(".provider-quota-time").text()).toBe("14:49 · 57分钟");
  });
});

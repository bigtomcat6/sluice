// @vitest-environment jsdom
// OpenDesign login/binding UI flow. Every test injects its own control
// transport and system opener: no test connects to a real Core, opens a real
// browser or reads a credential.
import { readFileSync } from "node:fs";
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import ProviderQuota from "../src/components/ProviderQuota.vue";
import OpenDesignQuotaAuth from "../src/components/OpenDesignQuotaAuth.vue";
import { QUOTA_TEST_REFRESH, mountQuotaWithToolbar } from "./quota-host";
import Providers from "../src/pages/Providers.vue";
import App from "../src/App.vue";
import { fakeControl } from "./fake-control";
import { fakeCore as fakeCoreIpc } from "./fake-core";
import { decodeConfig } from "../src/control/config-client";
import { decodeQuotaAuthState } from "../src/control/quota-auth-client";
import { officialOpenDesignBase } from "../src/composables/useOpenDesignAuth";
import type { FetchLike, HttpResponse } from "../src/control/api/client";
import { configFixture } from "./config-fixture";
import { hotSnapshotFixture } from "./control/test-fixtures";

const rev = "a".repeat(64), otherRev = "b".repeat(64), epoch = "epoch-1";
const bindingA = "1".repeat(32), bindingB = "2".repeat(32), attemptB = "3".repeat(32);
const base = "https://amr-link.open-design.ai/v1";
const activation = "https://open-design.ai/cloud/cli/activate?deviceId=dev-1&userCode=ABCD-1234";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => {
  wrappers.splice(0).forEach(w => { if (w.exists()) w.unmount(); });
  document.body.replaceChildren();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

function json(value: unknown, status = 200): HttpResponse {
  return {
    ok: status >= 200 && status < 300,
    status,
    body: new ReadableStream({ start(controller) { controller.enqueue(new TextEncoder().encode(JSON.stringify(value))); controller.close(); } }),
  };
}

function deferred<T>() {
  let resolve!: (value: T) => void, reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}

const attempt = (over: Record<string, unknown> = {}) => ({
  id: attemptB, user_code: "ABCD-1234", activation_url: activation,
  expires_at: "2026-10-27T08:10:00Z", poll_after_seconds: 2, account_label: "", workspace_label: "", ...over,
});
const authRaw = (over: Record<string, unknown> = {}) => ({
  provider: "od", config_revision: rev, status: "none", binding_revision: "",
  account_label: "", workspace_label: "", attempt: null, error_code: "", warnings: [], ...over,
});
const pendingRaw = { status: "pending", attempt: attempt() };
const awaitingRaw = { status: "awaiting_binding", attempt: attempt({ account_label: "B 账户", workspace_label: "B 工作区" }) };
const boundARaw = { status: "bound", binding_revision: bindingA, account_label: "A 账户", workspace_label: "A 工作区", attempt: null };
const boundBRaw = { status: "bound", binding_revision: bindingB, account_label: "B 账户", workspace_label: "B 工作区", attempt: null };

const windowRaw = (over: Record<string, unknown> = {}) => ({
  id: "rolling", unit: "credits", used: null, limit: null, remaining: null, used_percent: null,
  limited: null, resets_at: null, duration_seconds: 18000, reset_mode: "anchored_recurring",
  used_exact: "9007199254740993", limit_exact: "9007199254740994", remaining_exact: "1",
  updated_at: "2026-10-27T08:04:00Z", ...over,
});
const reportRaw = (binding: string, over: Record<string, unknown> = {}) => ({
  provider: "od", vendor: "opendesign", config_revision: rev, binding_revision: binding,
  status: "ready", checked_at: "2026-10-27T08:00:00Z", updated_at: "2026-10-27T08:05:00Z",
  plan: null, windows: [windowRaw()], balances: [{ id: "wallet", unit: "USD", remaining: null, exact_decimal: "0.00000001", updated_at: "2026-10-27T08:02:00Z" }],
  ...over,
});
const authRequiredRaw = () => ({
  provider: "od", vendor: "opendesign", config_revision: rev, status: "auth_required",
  checked_at: "2026-10-27T08:00:00Z", updated_at: null, plan: null, windows: [], balances: [],
});
const queuedReportRaw = (binding: string) => ({
  provider: "od", vendor: "opendesign", config_revision: rev, binding_revision: binding,
  status: "unavailable", checked_at: "2026-10-27T08:00:00Z", updated_at: null,
  plan: null, windows: [], balances: [], error_code: "queued",
});
const reportLegacy = () => ({
  provider: "a", vendor: "opencode-go", config_revision: rev, status: "ready",
  checked_at: "2026-10-27T08:00:00Z", updated_at: "2026-10-27T08:00:00Z", plan: null,
  windows: [{ id: "weekly", unit: "percent", used: 0, limit: 100, remaining: 100, used_percent: 0, limited: false, resets_at: null }],
  balances: [],
});

interface Seen { url: string; method: string; body?: string; signal: AbortSignal }
type Step = () => Promise<HttpResponse>;

function fakeCore(initial: Record<string, unknown>, initialReport: (binding: string) => unknown = reportRaw) {
  let current: Record<string, unknown> = { ...initial };
  let revision = rev, report = initialReport;
  const calls: Seen[] = [];
  const handlers = new Map<string, Step>();
  // A pending/awaiting attempt is in Core memory and belongs to one revision;
  // an existing binding survives cancel, a revision change and unrelated
  // re-login, while a Core restart (epoch change) drops attempts only.
  const binding = () => {
    const value = current.binding_revision;
    return typeof value === "string" && value ? { binding_revision: value, account_label: current.account_label, workspace_label: current.workspace_label } : { binding_revision: "", account_label: "", workspace_label: "" };
  };
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method, body: init.body, signal: init.signal });
    const special = handlers.get(`${init.method} ${url}`);
    if (special) return special();
    const requested = /\/providers\/([^/]+)\//.exec(url)?.[1] ?? "od";
    const path = url.slice(url.indexOf("/quota"));
    if (path === "/quota-auth" && init.method === "GET") return json({ ...current, provider: requested, config_revision: revision });
    if (path === "/quota-auth" && init.method === "DELETE") { current = authRaw(); return json({ ...current, provider: requested, config_revision: revision }); }
    if (path === "/quota-auth/start") { current = { ...authRaw(), ...binding(), ...pendingRaw }; return json({ ...current, provider: requested, config_revision: revision }); }
    if (path === "/quota-auth/poll") return json({ ...current, provider: requested, config_revision: revision });
    if (path === "/quota-auth/confirm") { current = { ...authRaw(), ...boundBRaw }; return json({ ...current, provider: requested, config_revision: revision }); }
    if (path === "/quota-auth/cancel") { current = { ...authRaw(), ...binding() }; return json({ ...current, provider: requested, config_revision: revision }); }
    if (path === "/quota" || path === "/quota/refresh") return json(report(String(current.binding_revision)));
    throw new Error(`unexpected request ${url}`);
  };
  return {
    fetch, calls, handlers,
    setState(state: Record<string, unknown>) { current = { ...state }; },
    advanceRevision(value: string) { revision = value; current = { ...authRaw(), ...binding() }; },
    restart() { current = { ...authRaw(), ...binding() }; },
    setReport(value: (binding: string) => unknown) { report = value; },
    count(method: string, suffix: string) { return calls.filter(call => call.method === method && call.url.endsWith(suffix)).length; },
    last(method: string, suffix: string) { return [...calls].reverse().find(call => call.method === method && call.url.endsWith(suffix)); },
  };
}

const mountQuota = (fetch: FetchLike, open: (url: string) => Promise<void> = async () => {}) => {
  const wrapper = mountQuotaWithToolbar({ provider: "od", revision: rev, epoch, connected: true, baseURL: base, fetch, open }, { attachTo: document.body });
  wrappers.push(wrapper);
  return wrapper;
};

describe("official OpenDesign provider recognition", () => {
  it("issues no quota-auth request for the two legacy vendors", async () => {
    const calls: string[] = [];
    const fetch: FetchLike = async url => { calls.push(url); return json(reportLegacy()); };
    const w = mount(ProviderQuota, { attachTo: document.body, props: { provider: "a", revision: rev, epoch, connected: true, baseURL: "https://opencode.ai/zen/go/v1", fetch } });
    wrappers.push(w);
    await flushPromises();
    expect(w.find(".od-auth").exists()).toBe(false);
    expect(calls.some(url => url.includes("quota-auth"))).toBe(false);
    expect(calls).toEqual([`tauri-control://core/api/v3/providers/a/quota`]);
    w.unmount();
  });

  it("accepts only the exact canonical aliases", () => {
    for (const accepted of [base, `${base}/`, "https://amr-link.open-design.ai:443/v1", "HTTPS://AMR-LINK.OPEN-DESIGN.AI/v1"]) {
      expect(officialOpenDesignBase(accepted)).toBe(base);
    }
    for (const rejected of [
      "http://amr-link.open-design.ai/v1", "https://amr-link.open-design.ai/v2", "https://amr-link.open-design.ai/v1?x=1",
      "https://amr-link.open-design.ai/v1#x", "https://amr-link.open-design.ai:8443/v1", "https://amr-link.open-design.ai.evil/v1",
      "https://user@amr-link.open-design.ai/v1", "https://amr-link.open-design.ai//v1", "https://amr-link.open-design.ai/v1/v2", "",
    ]) expect(officialOpenDesignBase(rejected)).toBeNull();
  });
});

describe("OpenDesign login, confirm, quota and local removal", () => {
  it("creates a device only on click, opens only on click, confirms only after approval and keeps the inference key", async () => {
    vi.useFakeTimers();
    const fake = fakeCore(authRaw());
    const open = vi.fn(async () => {});
    const w = mountQuota(fake.fetch, open);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/start")).toBe(0);
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);
    expect(open).not.toHaveBeenCalled();
    expect(w.text()).toContain("登录 OpenDesign 查询额度");
    expect(w.text()).toContain("控制 Key");
    expect(w.text()).toContain("推理仍可使用");

    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/start")).toBe(1);
    expect(w.text()).toContain("ABCD-1234");
    expect(w.text()).toContain("登录后返回授权页批准");
    expect(w.text()).toContain("2026");
    expect(w.find("[data-od-confirm]").exists()).toBe(false);
    expect(open).not.toHaveBeenCalled();

    await w.get("[data-od-open]").trigger("click");
    await flushPromises();
    expect(open).toHaveBeenCalledTimes(1);
    expect(open).toHaveBeenCalledWith(activation);

    // The very first poll waits for the interval the server asked for.
    await vi.advanceTimersByTimeAsync(1999);
    expect(fake.count("POST", "/quota-auth/poll")).toBe(0);
    fake.setState({ ...authRaw(), ...awaitingRaw });
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    expect(w.text()).toContain("B 账户");
    expect(w.find("[data-od-confirm]").exists()).toBe(true);
    expect(w.text()).toContain("控制 Key");
    expect(w.text()).toContain("同一账户");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);

    await w.get("[data-od-confirm]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/confirm")).toBe(1);
    expect(fake.last("POST", "/quota-auth/confirm")?.body).toContain(attemptB);
    expect(w.text()).toContain("B 工作区");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(true);
    expect(w.text()).toContain("9007199254740993");
    expect(w.text()).toContain("0.00000001 USD");

    await w.get("[data-od-remove]").trigger("click");
    expect(w.text()).toContain("仅移除本地绑定");
    expect(w.text()).toContain("服务端授权未撤销");
    expect(w.text()).toContain("推理 Key");
    expect(fake.calls.some(call => call.method === "DELETE")).toBe(false);
    const quotaReadsBeforeRemoval = fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length;
    await w.get("[data-od-remove-confirm]").trigger("click");
    await flushPromises();
    expect(fake.count("DELETE", "/quota-auth")).toBe(1);
    expect(fake.last("DELETE", "/quota-auth")?.body).toContain(bindingB);
    expect(w.text()).not.toContain("9007199254740993");
    expect(w.text()).toContain("登录 OpenDesign 查询额度");
    // The removed binding revision is never queried again.
    expect(fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length).toBe(quotaReadsBeforeRemoval);
    // Local removal never touches configuration or inference credentials.
    expect(fake.calls.every(call => !call.url.includes("/config"))).toBe(true);
    expect(fake.calls.every(call => !(call.body ?? "").toLowerCase().includes("key"))).toBe(true);
  });

  it("keeps A bound through a canceled re-login and drops late B results", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("9007199254740993");

    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("9007199254740993");
    expect(w.text()).toContain("等待批准");

    const gate = deferred<HttpResponse>();
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/poll`, () => gate.promise);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);

    await w.get("[data-od-cancel]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("9007199254740993");
    expect(w.text()).not.toContain("B 账户");

    gate.resolve(json({ ...authRaw(), ...awaitingRaw }));
    await flushPromises();
    expect(w.text()).not.toContain("B 工作区");
    expect(w.text()).toContain("A 账户");
    w.unmount();
  });

  it("never confirms before the Core reports approval", async () => {
    const fake = fakeCore({ ...authRaw(), status: "pending", attempt: attempt() });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    // A pending attempt has no confirmation control at all, so approval cannot
    // be assumed from having opened or signed in to the activation page.
    expect(w.find("[data-od-confirm]").exists()).toBe(false);
    expect(w.find("[data-od-open]").exists()).toBe(true);
    expect(fake.count("POST", "/quota-auth/confirm")).toBe(0);
    w.unmount();
  });

  it("retries a pending attempt after a transient poll failure at the server interval", async () => {
    vi.useFakeTimers();
    const fake = fakeCore(authRaw());
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () => json({ ...authRaw(), status: "pending", attempt: attempt({ poll_after_seconds: 3 }) }));
    let failures = 1;
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/poll`, async () => {
      if (failures-- > 0) throw new Error("network");
      return json({ ...authRaw(), ...awaitingRaw });
    });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    // The page-owned attempt is retained, so a bounded retry follows.
    expect(w.text()).toContain("登录状态查询失败");
    await vi.advanceTimersByTimeAsync(2999);
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(2);
    expect(w.find("[data-od-confirm]").exists()).toBe(true);
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(0);
    w.unmount();
  });

  it("keeps the confirmed binding and its quota when a re-login start is unavailable", async () => {
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("9007199254740993");

    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () =>
      json({ error: { code: "service_unavailable", message: "SECRET" } }, 503));
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/start")).toBe(1);
    expect(w.text()).toContain("额度登录服务暂不可用");
    expect(w.text()).not.toContain("SECRET");
    // A transient failure does not erase the authoritative confirmed binding.
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("A 工作区");
    expect(w.text()).toContain("9007199254740993");
    expect(w.find("[data-od-cancel]").exists()).toBe(false);

    // A still owns the quota identity, so an explicit refresh keeps reading it.
    const before = fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length;
    await w.get(QUOTA_TEST_REFRESH).trigger("click");
    await flushPromises();
    expect(fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length).toBe(before + 1);
    expect(w.text()).toContain("9007199254740993");
    w.unmount();
  });

  it("names the queue while a confirmed binding waits instead of a transient re-login failure", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    // A ready report no longer repeats "额度已更新"; the heading's updated time
    // already carries it.
    expect(w.find("[data-quota-status]").exists()).toBe(false);

    fake.setReport(binding => queuedReportRaw(binding));
    await vi.advanceTimersByTimeAsync(60000);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");

    // A transient re-login failure belongs to the separate login panel. While
    // A stays bound and its read is queued, the quota status keeps naming the wait.
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () =>
      json({ error: { code: "service_unavailable", message: "SECRET" } }, 503));
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("额度登录服务暂不可用");
    expect(w.text()).not.toContain("SECRET");
    expect(w.text()).toContain("A 账户");
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");

    // The fixed follow-up GET keeps both the queued name and the retained data.
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toBe("排队查询中");
    expect(w.text()).toContain("9007199254740993");

    // Once the read answers, the preserved ordinary priority returns: the login
    // failure keeps its place in the separate panel and the quota status line.
    fake.setReport(binding => reportRaw(binding));
    await vi.advanceTimersByTimeAsync(3000);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toBe("额度登录服务暂不可用");
    expect(w.text()).toContain("额度登录服务暂不可用");
    expect(w.text()).toContain("9007199254740993");
    w.unmount();
  });

  it("keeps A bound and retries after failed pending B polls", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("等待批准");

    const pollKey = `POST tauri-control://core/api/v3/providers/od/quota-auth/poll`;
    fake.handlers.set(pollKey, async () => { throw new Error("network"); });
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    expect(w.text()).toContain("登录状态查询失败");
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("A 工作区");
    expect(w.text()).toContain("9007199254740993");
    expect(w.find("[data-od-cancel]").exists()).toBe(true);

    let unavailable = 1;
    fake.handlers.set(pollKey, async () => {
      if (unavailable-- > 0) return json({ error: { code: "service_unavailable" } }, 503);
      return json({ ...authRaw(), ...boundARaw, ...awaitingRaw });
    });
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(2);
    expect(w.text()).toContain("额度登录服务暂不可用");
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("9007199254740993");

    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(3);
    expect(w.find("[data-od-confirm]").exists()).toBe(true);
    expect(w.text()).toContain("A 账户");
    expect(w.text()).toContain("A 工作区");
    expect(w.text()).toContain("9007199254740993");
    w.unmount();
  });

  it("switches to the new binding revision only after a committed confirmation", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    fake.handlers.set(`GET tauri-control://core/api/v3/providers/od/quota-auth`, async () => json({ ...authRaw(), ...boundARaw }));
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.text()).toContain("A 工作区");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(true);

    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    fake.setState({ ...authRaw(), ...boundARaw, ...awaitingRaw });
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(w.text()).toContain("B 工作区");
    // Nothing is bound yet: the confirmed A binding (and its quota) is intact.
    expect(w.text()).toContain("A 账户");
    const beforeConfirm = fake.calls.filter(call => /\/quota$/.test(call.url)).length;

    await w.get("[data-od-confirm]").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("B 账户");
    expect(w.text()).not.toContain("A 账户");
    expect(fake.calls.filter(call => /\/quota$/.test(call.url)).length).toBe(beforeConfirm + 1);
    expect(String(fake.count("DELETE", "/quota-auth"))).toBe("0");
    w.unmount();
  });

  it("recovers a lost confirm response with GET, never optimistically bound and never repeats confirmation", async () => {
    const fake = fakeCore({ ...authRaw(), ...awaitingRaw });
    const gate = deferred<HttpResponse>();
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/confirm`, () => gate.promise);
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.find("[data-od-confirm]").exists()).toBe(true);
    await w.get("[data-od-confirm]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/confirm")).toBe(1);
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);
    expect(w.text()).not.toContain("9007199254740993");

    fake.setState({ ...authRaw(), ...boundBRaw });
    gate.reject(new Error("io"));
    await flushPromises();
    expect(fake.count("GET", "/quota-auth")).toBe(2);
    expect(w.text()).toContain("B 工作区");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(true);
    expect(w.text()).toContain("9007199254740993");
    expect(fake.count("POST", "/quota-auth/confirm")).toBe(1);
    w.unmount();
  });

  it("keeps the failure visible when the recovery GET does not prove the effect", async () => {
    const fake = fakeCore({ ...authRaw(), ...awaitingRaw });
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/confirm`, async () => { throw new Error("io"); });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    await w.get("[data-od-confirm]").trigger("click");
    await flushPromises();
    // The Core still reports the same pending attempt, so nothing is assumed bound.
    expect(fake.count("GET", "/quota-auth")).toBe(2);
    expect(fake.count("POST", "/quota-auth/confirm")).toBe(1);
    expect(w.text()).toContain("确认绑定");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);
    expect(w.text()).toContain("登录状态查询失败");
    w.unmount();
  });
});

describe("OpenDesign authoritative recovery failures", () => {
  const d = "tauri-control://core/api/v3/providers/od/quota-auth";
  const cases = [
    { name: "confirm", state: { ...authRaw(), ...awaitingRaw }, method: "POST", path: "/confirm", action: "[data-od-confirm]" },
    { name: "cancel", state: { ...authRaw(), ...boundARaw, ...pendingRaw }, method: "POST", path: "/cancel", action: "[data-od-cancel]" },
    { name: "remove", state: { ...authRaw(), ...boundBRaw }, method: "DELETE", path: "", action: "[data-od-remove-confirm]" },
  ] as const;
  // The same three mutations while an account is already bound, so the
  // authoritative recovery answer has a stale local binding to replace.
  const boundCases = [
    { name: "confirm", state: { ...authRaw(), ...boundARaw, ...awaitingRaw }, method: "POST", path: "/confirm", action: "[data-od-confirm]", bound: "A 账户" },
    { name: "cancel", state: { ...authRaw(), ...boundARaw, ...pendingRaw }, method: "POST", path: "/cancel", action: "[data-od-cancel]", bound: "A 账户" },
    { name: "remove", state: { ...authRaw(), ...boundBRaw }, method: "DELETE", path: "", action: "[data-od-remove-confirm]", bound: "B 账户" },
  ] as const;
  const quotaCalls = (fake: ReturnType<typeof fakeCore>) => fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length;

  it("clears a stale binding when the recovery GET is authoritatively empty", async () => {
    // A bound, B awaiting. The inference reference rotates for the same config
    // revision while Confirm is in flight, so the Core can no longer verify the
    // stored binding; its recovery answer carries auth_required/no binding.
    for (const answer of [
      { name: "auth_required", raw: () => ({ ...authRaw(), status: "error", error_code: "auth_required" }), prompt: "重新登录" },
      { name: "empty binding", raw: () => ({ ...authRaw(), status: "none" }), prompt: "未绑定额度账户" },
    ]) {
      const fake = fakeCore({ ...authRaw(), ...boundARaw, ...awaitingRaw });
      const w = mountQuota(fake.fetch);
      await flushPromises();
      expect(w.text(), answer.name).toContain("A 账户");
      expect(w.text(), answer.name).toContain("9007199254740993");
      const before = quotaCalls(fake);
      expect(before, answer.name).toBe(1);

      fake.handlers.set(`POST ${d}/confirm`, async () => { throw new Error("io"); });
      fake.handlers.set(`GET ${d}`, async () => json(answer.raw()));
      await w.get("[data-od-confirm]").trigger("click");
      await flushPromises();
      expect(fake.count("POST", "/quota-auth/confirm"), answer.name).toBe(1);
      expect(fake.count("GET", "/quota-auth"), answer.name).toBe(2);

      // The authoritative answer removed the binding: no stale label, no stale
      // quota, and no request for the revision the Core no longer holds.
      expect(w.text(), answer.name).not.toContain("A 账户");
      expect(w.text(), answer.name).not.toContain("9007199254740993");
      expect(w.find("[data-od-remove]").exists(), answer.name).toBe(false);
      expect(w.find("[data-od-confirm]").exists(), answer.name).toBe(false);
      expect(w.text(), answer.name).not.toContain("额度账户已绑定");
      // The panel is back to an unbound, re-login-able state.
      expect(w.text(), answer.name).toContain(answer.prompt);
      // The status line keeps the original mutation failure rather than
      // reporting a successful bind; it never claims the account is bound.
      expect(w.get("[data-quota-status]").text(), answer.name).toContain("登录状态查询失败");
      expect(w.find("[data-od-start]").exists(), answer.name).toBe(true);
      expect(quotaCalls(fake), answer.name).toBe(before);

      // No automatic re-confirmation.
      expect(fake.count("POST", "/quota-auth/confirm"), answer.name).toBe(1);
      w.unmount();
    }
  });

  it("projects a newer authoritative binding without claiming an unproven mutation succeeded", async () => {
    // A bound and B pending; cancel of B fails ambiguously. The recovery answer
    // is authoritative for a newer binding D but still reports B pending, so the
    // cancel's effect is unproven: D is projected and the failure stays.
    const bindingD = "4".repeat(32);
    const newer = { ...authRaw(), status: "pending", attempt: attempt(), binding_revision: bindingD, account_label: "D 账户", workspace_label: "D 工作区" };
    const fake = fakeCore({ ...authRaw(), ...boundARaw, ...pendingRaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.text()).toContain("A 账户");
    const before = quotaCalls(fake);
    fake.setState(newer);
    fake.handlers.set(`POST ${d}/cancel`, async () => { throw new Error("io"); });
    await w.get("[data-od-cancel]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);
    expect(fake.count("GET", "/quota-auth")).toBe(2);
    // D is the authoritative account now; the stale A binding is gone, and the
    // quota follows D's revision.
    expect(w.text()).toContain("D 账户");
    expect(w.text()).not.toContain("A 账户");
    expect(quotaCalls(fake)).toBe(before + 1);
    expect(w.text()).toContain("9007199254740993");
    // The attempt is still pending, so the cancel is not reported as successful.
    expect(w.text()).toContain("等待批准");
    expect(w.text()).toContain("登录状态查询失败");
    expect(w.text()).not.toContain("额度账户已绑定");
    w.unmount();
  });

  it("treats a recovery GET 404 as the fatal unsupported provider", async () => {
    for (const item of boundCases) {
      const fake = fakeCore(item.state);
      const w = mountQuota(fake.fetch);
      await flushPromises();
      expect(w.text(), item.name).toContain(item.bound);
      const before = quotaCalls(fake);
      fake.handlers.set(`${item.method} ${d}${item.path}`, async () => { throw new Error("io"); });
      fake.handlers.set(`GET ${d}`, async () => json({ error: { code: "provider_not_found", message: "SECRET" } }, 404));
      if (item.name === "remove") await w.get("[data-od-remove]").trigger("click");
      await w.get(item.action).trigger("click");
      await flushPromises();
      // The mutation failed and the authoritative read says the provider does
      // not support quota auth: the existing fatal path wins over the network
      // error, so the stale binding and its quota are gone and no retry starts.
      expect(w.text(), item.name).toContain("此提供商不支持 OpenDesign 额度登录");
      expect(w.text(), item.name).not.toContain("登录状态查询失败");
      expect(w.text(), item.name).not.toContain("SECRET");
      expect(w.text(), item.name).not.toContain(item.bound);
      expect(w.find("[data-od-remove]").exists(), item.name).toBe(false);
      expect(w.text(), item.name).not.toContain("9007199254740993");
      expect(quotaCalls(fake), item.name).toBe(before);
      const starts = fake.count("POST", "/quota-auth/start");
      const start = w.find("[data-od-start]");
      if (start.exists()) await start.trigger("click");
      await flushPromises();
      expect(fake.count("POST", "/quota-auth/start"), item.name).toBe(starts);
      w.unmount();
    }
  });

  it("names a Core auth_required projection instead of claiming no binding", async () => {
    // The Core's safe reauthorization projection has no binding and no attempt;
    // it must read as "log in again", not as "never bound".
    const fake = fakeCore({ ...authRaw(), status: "error", error_code: "auth_required" });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.get("[data-quota-status]").text()).toContain("额度账户需要重新登录");
    expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);
    expect(w.find("[data-od-start]").exists()).toBe(true);
    w.unmount();
  });

  it("stops immediately on a direct mutation 401/403 without a recovery GET", async () => {
    for (const status of [401, 403]) {
      for (const item of cases) {
        const fake = fakeCore(item.state);
        fake.handlers.set(`${item.method} ${d}${item.path}`, async () => json({ error: { code: "authentication_required", message: "SECRET" } }, status));
        const w = mountQuota(fake.fetch);
        await flushPromises();
        const getsBefore = fake.count("GET", "/quota-auth");
        if (item.name === "remove") await w.get("[data-od-remove]").trigger("click");
        await w.get(item.action).trigger("click");
        await flushPromises();
        expect(fake.count(item.method, item.path || "/quota-auth")).toBe(1);
        // 401/403 is authoritative: no recovery read is attempted.
        expect(fake.count("GET", "/quota-auth")).toBe(getsBefore);
        expect(w.text()).toContain("控制连接需要重新认证");
        expect(w.text()).not.toContain("SECRET");
        expect(w.text()).not.toContain("A 账户");
        expect(w.text()).not.toContain("B 账户");
        // A fatal control-auth failure cannot be resubmitted from the page.
        const starts = fake.count("POST", "/quota-auth/start");
        const start = w.find("[data-od-start]");
        if (start.exists()) await start.trigger("click");
        await flushPromises();
        expect(fake.count("POST", "/quota-auth/start")).toBe(starts);
        w.unmount();
      }
    }
  });

  it("propagates a recovery GET 401/403 to a fatal stop and cannot resubmit", async () => {
    for (const status of [401, 403]) {
      for (const item of cases) {
        const fake = fakeCore(item.state);
        fake.handlers.set(`${item.method} ${d}${item.path}`, async () => { throw new Error("io"); });
        const w = mountQuota(fake.fetch);
        await flushPromises();
        const getsBefore = fake.count("GET", "/quota-auth");
        if (item.name === "remove") await w.get("[data-od-remove]").trigger("click");
        fake.handlers.set(`GET ${d}`, async () => json({ error: { code: "authentication_required", message: "SECRET" } }, status));
        await w.get(item.action).trigger("click");
        await flushPromises();
        // One recovery read observed the authoritative failure.
        expect(fake.count("GET", "/quota-auth")).toBe(getsBefore + 1);
        expect(w.text()).toContain("控制连接需要重新认证");
        expect(w.text()).not.toContain("SECRET");
        // The confirmed binding is cleared and no retry follows.
        expect(w.text()).not.toContain("A 账户");
        expect(w.text()).not.toContain("B 账户");
        expect(w.find("[data-od-confirm]").exists()).toBe(false);
        expect(fake.count(item.method, item.path || "/quota-auth")).toBe(1);
        const starts = fake.count("POST", "/quota-auth/start");
        const start = w.find("[data-od-start]");
        if (start.exists()) await start.trigger("click");
        await flushPromises();
        expect(fake.count("POST", "/quota-auth/start")).toBe(starts);
        w.unmount();
      }
    }
  });

  it("aborts the tracked recovery GET on identity changes and unmount", async () => {
    const startRecovery = async () => {
      const fake = fakeCore({ ...authRaw(), ...awaitingRaw });
      const gate = deferred<HttpResponse>();
      const w = mountQuota(fake.fetch);
      await flushPromises();
      fake.handlers.set(`POST ${d}/confirm`, async () => { throw new Error("io"); });
      fake.handlers.set(`GET ${d}`, () => gate.promise);
      await w.get("[data-od-confirm]").trigger("click");
      await flushPromises();
      const recovery = fake.last("GET", "/quota-auth");
      expect(recovery).toBeDefined();
      expect(recovery?.signal.aborted).toBe(false);
      return { fake, gate, w, recovery };
    };

    const lifecycle: Array<[string, (w: ReturnType<typeof mount>, fake: ReturnType<typeof fakeCore>) => Promise<void> | void]> = [
      ["provider", async w => { await w.setProps({ provider: "other" }); }],
      ["revision", async w => { await w.setProps({ revision: otherRev }); }],
      ["epoch", async w => { await w.setProps({ epoch: "epoch-2" }); }],
      ["disconnect", async w => { await w.setProps({ connected: false }); }],
    ];
    for (const [name, change] of lifecycle) {
      const { fake, gate, w, recovery } = await startRecovery();
      fake.handlers.delete(`GET ${d}`);
      await change(w, fake);
      await flushPromises();
      expect(recovery?.signal.aborted, name).toBe(true);
      gate.resolve(json({ ...authRaw(), ...boundBRaw }));
      await flushPromises();
      expect(fake.count("POST", "/quota-auth/confirm"), name).toBe(1);
      // A late recovery result never becomes a confirmed binding nor a quota read.
      expect(fake.calls.some(call => /\/quota$/.test(call.url)), name).toBe(false);
      expect(w.find("[data-od-remove]").exists(), name).toBe(false);
      expect(w.text(), name).not.toContain("额度账户已绑定");
      w.unmount();
    }

    {
      const { fake, gate, w, recovery } = await startRecovery();
      w.unmount();
      await flushPromises();
      expect(recovery?.signal.aborted).toBe(true);
      gate.resolve(json({ ...authRaw(), ...boundBRaw }));
      await flushPromises();
      expect(fake.count("POST", "/quota-auth/confirm")).toBe(1);
      expect(fake.calls.some(call => /\/quota$/.test(call.url))).toBe(false);
      wrappers.splice(wrappers.indexOf(w), 1);
    }
  });
});

describe("OpenDesign lifecycle and retry boundaries", () => {
  it("invalidates on provider/revision/disconnect/unmount and cancels a page-owned attempt exactly once", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();

    // An in-flight poll for the old identity is aborted and its late result is
    // dropped instead of replacing the new provider's state.
    fake.setState({ ...authRaw(), status: "pending", attempt: attempt() });
    const gate = deferred<HttpResponse>();
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/poll`, () => gate.promise);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    const pendingPoll = fake.last("POST", "/quota-auth/poll");
    expect(pendingPoll?.signal.aborted).toBe(false);
    await w.setProps({ provider: "other" });
    await flushPromises();
    expect(pendingPoll?.signal.aborted).toBe(true);
    gate.resolve(json({ ...authRaw(), ...awaitingRaw }));
    await flushPromises();
    expect(w.text()).not.toContain("B 账户");
    expect(w.find("[data-od-confirm]").exists()).toBe(false);
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);
    expect(fake.last("POST", "/quota-auth/cancel")?.body).toContain(attemptB);
    // The cleanup request must not reuse the aborted request signal.
    expect(fake.last("POST", "/quota-auth/cancel")?.signal.aborted).toBe(false);

    fake.advanceRevision(otherRev);
    await w.setProps({ revision: otherRev });
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);

    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    await w.setProps({ connected: false });
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(2);
    expect(w.text()).toContain("Core 未连接");

    await w.setProps({ connected: true });
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    w.unmount();
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(3);
    wrappers.splice(wrappers.indexOf(w), 1);
  });

  it("resumes polling a pending attempt reported by the Core but never cancels one it did not create", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), status: "pending", attempt: attempt({ poll_after_seconds: 2 }) });
    const w = mountQuota(fake.fetch, () => { throw new Error("open must not be called"); });
    await flushPromises();
    // A reloaded page must not create a device request or open a page on its own.
    expect(fake.count("POST", "/quota-auth/start")).toBe(0);
    expect(w.text()).toContain("ABCD-1234");
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/poll")).toBe(1);
    await w.setProps({ provider: "other" });
    await flushPromises();
    // Only an attempt this page started is canceled on teardown; the Core owns
    // the rest through its TTL and the operator can cancel it in the panel.
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(0);
    w.unmount();
  });

  it("tolerates a failed cleanup cancel and still drops the old attempt", async () => {
    vi.useFakeTimers();
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/cancel`, async () => { throw new Error("io"); });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    fake.restart();
    await w.setProps({ epoch: "epoch-2" });
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);
    expect(w.find("[data-od-cancel]").exists()).toBe(false);
    w.unmount();
  });

  it("cancels an in-flight page attempt when leaving the provider tab for target groups", async () => {
    const raw = configFixture();
    (raw.providers as unknown[]).push({ protocol: "openai-chat", id: "od", preset: null, base_url: base, cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "9999" }, models: [{ model: "small" }] });
    const doc = decodeConfig(JSON.parse(JSON.stringify(raw)));
    const fake = fakeCore(authRaw());
    const w = mount(Providers, { attachTo: document.body, props: {
      document: doc, snapshot: { ...hotSnapshotFixture(), config_revision: doc.revision }, connected: true, disabled: false,
      quotaFetch: fake.fetch, quotaOpen: async () => {},
    } });
    wrappers.push(w);
    await flushPromises();
    await w.get('[data-provider-select="od"]').trigger("click");
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/start")).toBe(1);
    await w.get('[data-provider-tab="groups"]').trigger("click");
    await flushPromises();
    expect(fake.count("POST", "/quota-auth/cancel")).toBe(1);
    expect(w.find("[data-od-start]").exists()).toBe(false);
    expect(w.get('[data-provider-tab="groups"]').attributes("aria-selected")).toBe("true");
  });

  it("stops after a control 401/403 and clears quota when the provider reports auth_required", async () => {
    vi.useFakeTimers();
    for (const status of [401, 403]) {
      const fetch = vi.fn(async (url: string) => url.endsWith("/quota-auth") ? json({ error: { code: "authentication_required", message: "SECRET" } }, status) : json({}));
      const w = mountQuota(fetch as unknown as FetchLike);
      await flushPromises();
      expect(w.text()).toContain("重新认证");
      expect(w.text()).not.toContain("SECRET");
      await vi.advanceTimersByTimeAsync(120000);
      await flushPromises();
      expect(fetch).toHaveBeenCalledTimes(1);
      w.unmount();
    }
    // A workspace-wide 403 arrives as the Core's whole-account auth_required
    // projection: the ready windows and wallet disappear, the panel clearly asks
    // for a login, and no further automatic refresh queries the rejected scope.
    const fake = fakeCore({ ...authRaw(), ...boundARaw });
    const w = mountQuota(fake.fetch);
    await flushPromises();
    expect(w.text()).toContain("9007199254740993");
    const quotaCalls = () => fake.calls.filter(call => /\/quota(\/refresh)?$/.test(call.url)).length;
    const afterReady = quotaCalls();
    fake.setReport(() => ({ ...authRequiredRaw(), error_code: "forbidden" }));
    await vi.advanceTimersByTimeAsync(60000);
    await flushPromises();
    expect(w.text()).not.toContain("9007199254740993");
    expect(w.text()).not.toContain("0.00000001");
    expect(w.text()).toContain("重新登录");
    const afterForbidden = quotaCalls();
    expect(afterForbidden).toBe(afterReady + 1);
    await vi.advanceTimersByTimeAsync(180000);
    await flushPromises();
    expect(quotaCalls()).toBe(afterForbidden);
    // A fresh login/binding resumes reads under the new binding revision.
    expect(w.find("[data-od-start]").exists()).toBe(true);
    fake.setReport(binding => reportRaw(binding));
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    fake.setState({ ...authRaw(), ...awaitingRaw });
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(w.find("[data-od-confirm]").exists()).toBe(true);
    await w.get("[data-od-confirm]").trigger("click");
    await flushPromises();
    expect(quotaCalls()).toBeGreaterThan(afterForbidden);
    expect(w.text()).toContain("9007199254740993");
    expect(w.find("[data-quota-status]").exists()).toBe(false);
    expect(w.text()).not.toContain("额度账户需要重新登录");
    w.unmount();
  });

  it("polls no faster than the server interval and never below two seconds", async () => {
    vi.useFakeTimers();
    const slow = fakeCore(authRaw());
    slow.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () => json({ ...authRaw(), status: "pending", attempt: attempt({ poll_after_seconds: 5 }) }));
    const w = mountQuota(slow.fetch);
    await flushPromises();
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(w.text()).toContain("ABCD-1234");
    await vi.advanceTimersByTimeAsync(4999);
    expect(slow.count("POST", "/quota-auth/poll")).toBe(0);
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(slow.count("POST", "/quota-auth/poll")).toBe(1);
    w.unmount();

    const fast = fakeCore(authRaw());
    fast.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () => json({ ...authRaw(), status: "pending", attempt: attempt({ poll_after_seconds: 0 }) }));
    const f = mountQuota(fast.fetch);
    await flushPromises();
    await f.get("[data-od-start]").trigger("click");
    await flushPromises();
    await vi.advanceTimersByTimeAsync(1999);
    expect(fast.count("POST", "/quota-auth/poll")).toBe(0);
    await vi.advanceTimersByTimeAsync(1);
    await flushPromises();
    expect(fast.count("POST", "/quota-auth/poll")).toBe(1);
    f.unmount();
  });
});

describe("OpenDesign quota presentation", () => {
  it("shows exact huge credits and the tiny USD wallet independently, keeps unknown apart from zero and exposes window metadata", async () => {
    const report = reportRaw(bindingA, {
      status: "partial",
      windows: [
        windowRaw(),
        windowRaw({ id: "weekly", duration_seconds: undefined, reset_mode: undefined, used_exact: undefined, limit_exact: undefined, remaining_exact: undefined, updated_at: undefined }),
        windowRaw({ id: "monthly", used: 0, limit: 100, remaining: 100, used_exact: "0", limit_exact: "100", remaining_exact: "100", reset_mode: "fixed_utc", duration_seconds: 2592000 }),
      ],
    });
    const fake = fakeCore({ ...authRaw(), ...boundARaw }, () => report);
    const w = mountQuota(fake.fetch);
    await flushPromises();
    const text = w.text();
    expect(text).toContain("9007199254740993");
    expect(text).toContain("9007199254740994");
    expect(text).not.toContain("9,007,199,254,740,993");
    expect(text).toContain("0.00000001 USD");
    expect(text).toContain("剩余 1 credits");
    expect(text).toContain("剩余 未知");
    expect(text).toContain("剩余 100 credits");
    expect(w.findAll(".quota-window-value").map(node => node.text())).toEqual(["剩余 1 credits", "剩余 未知", "剩余 100 credits"]);
    expect(text).toContain("anchored_recurring");
    expect(text).toContain("fixed_utc");
    expect(text).toContain("时长 未知");
    expect(text).toContain("重置方式 未知");
    expect(text).toContain("5 小时");
    expect(text).toContain("18000 秒");
    expect(text).toContain("30 天");
    expect(text).toContain("窗口更新于");
    expect(text).toContain("钱包更新于");
    expect(text).toContain("部分额度暂不可用");
    expect(text).toContain("各侧");
    expect(w.get(".quota-data-notes").attributes("open")).toBeUndefined();
    expect(w.findAll("meter")).toHaveLength(0);
    w.unmount();
  });
  it("renders a negative wallet decimal verbatim in the detail and keeps the windows", async () => {
    const report = reportRaw(bindingA, { balances: [{ id: "wallet", unit: "USD", remaining: null, exact_decimal: "-0.0012", updated_at: "2026-10-27T08:02:00Z" }] });
    const fake = fakeCore({ ...authRaw(), ...boundARaw }, () => report);
    const w = mountQuota(fake.fetch);
    await flushPromises();
    const text = w.text();
    expect(text).toContain("-0.0012 USD");
    expect(text).toContain("9007199254740993");
    expect(w.find("[data-quota-status]").exists()).toBe(false);
    expect(w.get(".quota-updated").text()).toMatch(/^\d{2}:\d{2} 更新$/);
    w.unmount();
  });
});

describe("OpenDesign accessibility", () => {
  it("marks both the auth and quota status lines as polite live regions", async () => {
    // A ready report hides the duplicate quota line; a partial read keeps it.
    const fake = fakeCore({ ...authRaw(), ...boundARaw }, binding => reportRaw(binding, { status: "partial" }));
    const w = mountQuota(fake.fetch);
    await flushPromises();
    for (const selector of ["[data-quota-status]", "[data-od-status]"]) {
      const status = w.get(selector);
      expect(status.attributes("role")).toBe("status");
      expect(status.attributes("aria-live")).toBe("polite");
    }
    w.unmount();
  });

  it("uses focusable buttons, an aria-live status and no focus stealing during polling", async () => {
    const state = decodeQuotaAuthState({ ...authRaw(), ...awaitingRaw, warnings: ["quota_accounts_directory_sync_failed"] }, "od", rev);
    const w = mount(OpenDesignQuotaAuth, { attachTo: document.body, props: { state, loading: false, failure: "" } });
    wrappers.push(w);
    // A committed-but-unsynced binding is reported as a warning, not as success
    // without qualification or as a raw internal code.
    expect(w.text()).toContain("绑定已保存，但目录同步失败");
    expect(w.text()).not.toContain("quota_accounts_directory_sync_failed");
    const buttons = w.findAll("button");
    expect(buttons.length).toBeGreaterThan(0);
    for (const button of buttons) {
      expect(button.element.tagName).toBe("BUTTON");
      expect(button.attributes("type")).toBe("button");
      expect(button.attributes("tabindex")).not.toBe("-1");
    }
    const status = w.get("[data-od-status]");
    expect(status.attributes("role")).toBe("status");
    expect(status.attributes("aria-live")).toBe("polite");
    const confirm = w.get("[data-od-confirm]");
    (confirm.element as HTMLElement).focus();
    expect(document.activeElement).toBe(confirm.element);
    await confirm.trigger("click");
    expect(w.emitted("confirm")).toHaveLength(1);

    vi.useFakeTimers();
    const fake = fakeCore(authRaw());
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/start`, async () => json({ ...authRaw(), ...pendingRaw }));
    fake.handlers.set(`POST tauri-control://core/api/v3/providers/od/quota-auth/poll`, async () => json({ ...authRaw(), ...pendingRaw }));
    const s = decodeQuotaAuthState({ ...authRaw(), ...pendingRaw }, "od", rev);
    const p = mount(OpenDesignQuotaAuth, { attachTo: document.body, props: { state: s, loading: false, failure: "" } });
    wrappers.push(p);
    // A page-created attempt owns the login controls; starting a second device
    // request is not offered while one is pending.
    expect(p.find("[data-od-start]").exists()).toBe(false);
    expect(p.find("[data-od-cancel]").exists()).toBe(true);
    p.unmount();

    const quota = mountQuota(fake.fetch);
    await flushPromises();
    await quota.get("[data-od-start]").trigger("click");
    await flushPromises();
    const cancel = quota.get("[data-od-cancel]");
    expect(cancel.attributes("disabled")).toBeUndefined();
    expect(quota.find("[data-od-start]").exists()).toBe(false);
    (cancel.element as HTMLElement).focus();
    expect(document.activeElement).toBe(cancel.element);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();
    expect(document.activeElement).toBe(cancel.element);
  });

  it("keeps narrow-window text wrapping enabled", () => {
    const auth = readFileSync("src/components/OpenDesignQuotaAuth.vue", "utf8");
    const quota = readFileSync("src/components/ProviderQuota.vue", "utf8");
    for (const source of [auth, quota]) {
      expect(source).toContain("overflow-wrap:anywhere");
      expect(source).toContain("min-width:0");
    }
  });

  it("receives the page opener from App and only opens on the user's click", async () => {
    const snapshot = hotSnapshotFixture();
    snapshot.providers.push({ ...snapshot.providers[0], id: "od", name: "od", base_url: base });
    const control = fakeControl(snapshot);
    const fetch: FetchLike = async (url, init) => {
      if (url.endsWith("/quota-auth") && init.method === "GET") return json(authRaw());
      if (url.endsWith("/quota-auth/start")) return json({ ...authRaw(), status: "pending", attempt: attempt() });
      if (url.endsWith("/quota-auth")) return json(authRaw());
      if (/\/quota$/.test(url)) return json(reportRaw(bindingA));
      return control.transport.fetch(url, init);
    };
    const opened: string[] = [];
    const w = mount(App, { attachTo: document.body, props: {
      transport: { fetch, lastError: control.transport.lastError }, coreIpc: fakeCoreIpc().ipc,
      trayIpc: { update: async () => {}, listen: async () => () => {} },
      quotaOpen: async url => { opened.push(url); },
    } });
    wrappers.push(w);
    await flushPromises();
    await w.get('[data-page="提供商"]').trigger("click");
    await flushPromises();
    await w.get('[data-provider-select="od"]').trigger("click");
    await flushPromises();
    expect(opened).toEqual([]);
    await w.get("[data-od-start]").trigger("click");
    await flushPromises();
    expect(opened).toEqual([]);
    await w.get("[data-od-open]").trigger("click");
    await flushPromises();
    expect(opened).toEqual([activation]);
  });
});

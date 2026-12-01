// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { ref } from "vue";
import type { FetchLike } from "../src/control/api/client";
import { decodeHistoryDetail } from "../src/control/history-client";
import { useRequestHistory } from "../src/composables/useRequestHistory";
import RecentFailures from "../src/components/RecentFailures.vue";
import LiveRouting from "../src/pages/LiveRouting.vue";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";
import { liveFixture } from "./live-fixture";

const EPOCH = "0".repeat(32), START = "2026-10-07T08:00:00Z";
const trace = { version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] };
const failed = (i = 1) => [{ ...requestFixture(i), status: "failed", error_code: "upstream_unavailable", upstream_status: 503 }];
const page = (items: unknown[]) => ({ server_epoch: EPOCH, as_of: START, items, next_cursor: null, coverage: { configured_retention_days: 14, terminal_cap: 50000, live: true } });
const attempt = (number: number, upstream_error?: unknown) => ({ number, provider: "a", model: "deepseek", upstream_model: "vendor/deepseek", config_revision: "b".repeat(64), reason: "initial", started_at_ms: 1793145599000, finished_at_ms: 1793145600000, recovered_at_ms: null, ttft_ms: null, upstream_status: 503, status: "failed", error_code: "upstream_unavailable", downstream_commit_state: "no", prompt_tokens: null, cached_tokens: null, output_tokens: null, usage_state: null, dispatch_started: true, ...(upstream_error === undefined ? {} : { upstream_error }) });
const detail = (attempts: unknown[]) => ({ request: requestFixture(), decision: trace, attempts, skips: [], attempt_usage: null, dispatch_started: null });
const json = (body: unknown) => new Response(JSON.stringify(body));
const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); vi.unstubAllGlobals(); });

describe("upstream error wire and plain rendering", () => {
  it("accepts only a complete object: both fields required, at most 2048 UTF-8 bytes", () => {
    const value = { message: "上游拒绝：'quoted' <b>x</b>\n第二行", truncated: false };
    expect(decodeHistoryDetail(detail([attempt(1, value)])).attempts[0]!.upstream_error).toEqual(value);
    expect(decodeHistoryDetail(detail([attempt(1)])).attempts[0]).not.toHaveProperty("upstream_error");
    for (const bad of [null, "text", {}, { message: "x" }, { truncated: true }, { message: null, truncated: true }, { message: "x", truncated: "no" }, { message: "x".repeat(2049), truncated: true }])
      expect(() => decodeHistoryDetail(detail([attempt(1, bad)]))).toThrow();
    // UTF-8 length, not UTF-16 code units: 1024 two-byte glyphs fit exactly.
    expect(decodeHistoryDetail(detail([attempt(1, { message: "é".repeat(1024), truncated: true })])).attempts[0]!.upstream_error!.message).toHaveLength(1024);
    expect(() => decodeHistoryDetail(detail([attempt(1, { message: "é".repeat(1025), truncated: true })]))).toThrow();
    expect(() => decodeHistoryDetail(detail([attempt(1, { message: "错".repeat(683), truncated: true })]))).toThrow();
    // Unknown properties are dropped, never forwarded to the typed attempt.
    const kept = decodeHistoryDetail(detail([attempt(1, { message: "x", truncated: false, private: "DROP" })]));
    expect(kept.attempts[0]!.upstream_error).toEqual({ message: "x", truncated: false });
    expect(JSON.stringify(kept)).not.toContain("DROP");
  });
  it("shows the original text per attempt without HTML, console or diagnostics", async () => {
    const { default: RequestDecision } = await import("../src/components/RequestDecision.vue");
    const error = vi.spyOn(console, "error").mockImplementation(() => {}), warn = vi.spyOn(console, "warn").mockImplementation(() => {}), log = vi.spyOn(console, "log").mockImplementation(() => {});
    const raw = `<img src=x onerror="alert(1)"> 上游说：配额用完 & 请稍后`;
    const decoded = decodeHistoryDetail(detail([attempt(1, { message: raw, truncated: true }), attempt(2, { message: "second", truncated: false }), attempt(3)]));
    const w = mount(RequestDecision, { props: { detail: decoded } }); wrappers.push(w);
    const lines = w.findAll('section[aria-label="全部尝试"] ol > li');
    expect(lines[0]!.get("[data-upstream-error]").text()).toBe(`上游错误（已脱敏）：${raw}（已截断）`);
    expect(lines[1]!.get("[data-upstream-error]").text()).toBe("上游错误（已脱敏）：second");
    expect(lines[2]!.get("[data-upstream-error]").text()).toBe("无可用上游错误：可能未采集、安全过滤或已失效");
    expect(w.html()).not.toContain("<img");
    expect(lines.every(line => !line.html().includes("v-html"))).toBe(true);
    expect(console.error).not.toHaveBeenCalled(); expect(console.warn).not.toHaveBeenCalled(); expect(console.log).not.toHaveBeenCalled();
    error.mockRestore(); warn.mockRestore(); log.mockRestore();
    w.unmount(); wrappers.splice(wrappers.indexOf(w), 1);
  });
  it("strips terminal control sequences from the upstream message before rendering", async () => {
    const { default: RequestDecision } = await import("../src/components/RequestDecision.vue");
    const decoded = decodeHistoryDetail(detail([attempt(1, { message: "bad\u001b[31mcolor\u0000ok", truncated: false })]));
    const w = mount(RequestDecision, { props: { detail: decoded } }); wrappers.push(w);
    const line = w.get('section[aria-label="全部尝试"] ol > li [data-upstream-error]');
    expect(line.text()).toBe("上游错误（已脱敏）：badcolorok");
    expect(line.element.querySelectorAll("*")).toHaveLength(0);
    w.unmount(); wrappers.splice(wrappers.indexOf(w), 1);
  });
});

describe("request history list options", () => {
  function mountHistory(fetch: FetchLike, active = ref(true)) {
    const snapshot = ref({ ...liveFixture(), server_epoch: EPOCH }), set: { active?: typeof active } = { active };
    let flow!: ReturnType<typeof useRequestHistory>;
    const w = mount({ setup() { flow = useRequestHistory(snapshot, active, fetch, { fixed: { status: "failed", limit: 50 }, retainOnInactive: true }); return () => null; } });
    wrappers.push(w);
    return { flow: () => flow, active: set.active!, snapshot };
  }
  it("applies the fixed failed filter without exposing it, and keeps a detail across a quiet refresh", async () => {
    const seen: Record<string, unknown>[] = []; let call = 0;
    const fetch: FetchLike = async (url, init) => {
      const id = /[a-f0-9]{32}$/.exec(url)?.[0];
      if (id) return json(detail([attempt(1, { message: "x", truncated: false })]));
      seen.push(JSON.parse(init.body as string) as Record<string, unknown>);
      return json(page(call++ === 0 ? failed(1) : failed(2)));
    };
    const h = mountHistory(fetch); await flushPromises();
    expect(seen[0]).toMatchObject({ status: "failed", limit: 50 });
    expect(h.flow().filters.value).toEqual({});
    await h.flow().openDetail(requestFixture(1).request_id); await flushPromises();
    expect(h.flow().detail.value?.request.request_id).toBe(requestFixture(1).request_id);
    await h.flow().refreshQuiet(); await flushPromises();
    expect(h.flow().rows.value.map(r => r.request_id)).toEqual([requestFixture(2).request_id]);
    expect(h.flow().detail.value?.request.request_id).toBe(requestFixture(1).request_id);
  });
  it("a keyed request read ignores a late superseded response", async () => {
    const releases: ((r: Response) => void)[] = [];
    const fetch: FetchLike = async () => new Promise<Response>(resolve => releases.push(resolve));
    const h = mountHistory(fetch); await flushPromises(); expect(releases).toHaveLength(1);
    const second = h.flow().refreshQuiet(); await flushPromises(); expect(releases).toHaveLength(2);
    releases[0]!(json(page(failed(1)))); await flushPromises(); expect(h.flow().rows.value).toEqual([]);
    releases[1]!(json(page(failed(2)))); await second; await flushPromises();
    expect(h.flow().rows.value.map(r => r.request_id)).toEqual([requestFixture(2).request_id]);
  });
  it("retains rows while inactive and reads at once on reconnect, never while offline", async () => {
    let calls = 0;
    const fetch: FetchLike = async (url) => { calls++; return url.endsWith("/query") ? json(page(failed(1))) : json(detail([attempt(1)])); };
    const h = mountHistory(fetch); await flushPromises(); expect(calls).toBe(1);
    h.active.value = false; await flushPromises();
    const retained = h.flow().rows.value.slice();
    await h.flow().refreshQuiet(); await flushPromises(); expect(calls).toBe(1);
    expect(h.flow().rows.value).toEqual(retained);
    h.active.value = true; await flushPromises(); expect(calls).toBe(2);
    expect(h.flow().rows.value.map(r => r.request_id)).toEqual([requestFixture(1).request_id]);
  });
  it("a Core epoch change drops old rows and rejects a late result from the previous epoch", async () => {
    const releases: ((r: Response) => void)[] = [];
    const fetch: FetchLike = async () => new Promise<Response>(resolve => releases.push(resolve));
    const snapshot = ref({ ...liveFixture(), server_epoch: EPOCH });
    let flow!: ReturnType<typeof useRequestHistory>;
    const w = mount({ setup() { flow = useRequestHistory(snapshot, ref(true), fetch, { fixed: { status: "failed" }, retainOnInactive: true }); return () => null; } });
    wrappers.push(w); await flushPromises(); expect(releases).toHaveLength(1);
    snapshot.value = { ...liveFixture(), server_epoch: "f".repeat(32) }; await flushPromises();
    expect(flow.rows.value).toEqual([]); expect(releases).toHaveLength(2);
    releases[0]!(json(page([{ ...failed(1)[0]!, request_id: requestFixture(1).request_id }]))); await flushPromises();
    expect(flow.rows.value).toEqual([]);
    releases[1]!(json({ ...page(failed(2)), server_epoch: "f".repeat(32) })); await flushPromises();
    expect(flow.rows.value.map(r => r.request_id)).toEqual([requestFixture(2).request_id]);
  });
  it("names an authentication failure instead of a generic read error", async () => {
    const fetch: FetchLike = async () => new Response("", { status: 401 });
    const h = mountHistory(fetch); await flushPromises();
    expect(h.flow().error.value).toBe("控制连接认证失败，请重新连接");
    expect(h.flow().rows.value).toEqual([]);
  });
  it("an authentication failure cancels a pending detail and blocks reads until reconnect", async () => {
    const releases: ((r: Response) => void)[] = [];
    let listCalls = 0;
    const fetch: FetchLike = async (url) => {
      if (!url.endsWith("/query")) return new Promise<Response>(resolve => releases.push(resolve));
      listCalls++;
      if (listCalls === 2) return new Response("", { status: 401 });
      return json(page(failed(listCalls === 1 ? 1 : 2)));
    };
    const h = mountHistory(fetch); await flushPromises(); expect(listCalls).toBe(1);
    const pending = h.flow().openDetail(requestFixture(1).request_id); await flushPromises();
    expect(releases).toHaveLength(1);
    await h.flow().refreshQuiet(); await flushPromises();
    expect(h.flow().error.value).toBe("控制连接认证失败，请重新连接");
    // The already-running detail read must not surface after the 401.
    releases[0]!(json(detail([attempt(1)]))); await pending; await flushPromises();
    expect(h.flow().detail.value).toBeNull();
    // No automatic or manual read keeps hitting a rejected credential.
    await h.flow().refresh(); await h.flow().refreshQuiet(); await flushPromises();
    expect(listCalls).toBe(2);
    // A reconnect is a new authentication context and resumes reads.
    h.active.value = false; await flushPromises();
    h.active.value = true; await flushPromises();
    expect(listCalls).toBe(3);
    expect(h.flow().error.value).toBe("");
    expect(h.flow().rows.value.map(r => r.request_id)).toEqual([requestFixture(2).request_id]);
  });
  it("an authentication failure from a detail read also stops list refreshes", async () => {
    let listCalls = 0;
    const fetch: FetchLike = async (url) => {
      if (!url.endsWith("/query")) return new Response("", { status: 403 });
      listCalls++;
      return json(page(failed(1)));
    };
    const h = mountHistory(fetch); await flushPromises();
    await h.flow().openDetail(requestFixture(1).request_id); await flushPromises();
    expect(h.flow().error.value).toBe("控制连接认证失败，请重新连接");
    expect(h.flow().detailError.value).toBe("");
    await h.flow().refreshQuiet(); await flushPromises();
    expect(listCalls).toBe(1);
  });
  it("a new Core epoch after an authentication failure is another unlock path", async () => {
    let calls = 0, rejected = true;
    const nextEpoch = "f".repeat(32);
    const fetch: FetchLike = async (url) => {
      if (!url.endsWith("/query")) return json(detail([attempt(1)]));
      calls++;
      return rejected ? new Response("", { status: 401 }) : json({ ...page(failed(1)), server_epoch: nextEpoch });
    };
    const h = mountHistory(fetch); await flushPromises();
    expect(calls).toBe(1);
    expect(h.flow().authBlocked.value).toBe(true);
    rejected = false;
    h.snapshot.value = { ...h.snapshot.value!, server_epoch: nextEpoch };
    await flushPromises();
    expect(calls).toBe(2);
    expect(h.flow().authBlocked.value).toBe(false);
    expect(h.flow().error.value).toBe("");
    expect(h.flow().rows.value.map(r => r.request_id)).toEqual([requestFixture(1).request_id]);
  });
});

describe("recent failures page section", () => {
  function mountSection(connected = true, items = failed(1), active = connected) {
    const fetch: FetchLike = async (url) => url.endsWith("/api/v3/history/requests/query") ? json(page(items)) : /[a-f0-9]{32}$/.test(url) ? json(detail([attempt(1, { message: "original & <b>", truncated: false })])) : json({});
    const w = mount(RecentFailures, { attachTo: document.body, props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, connected, active, fetch } }); wrappers.push(w);
    return w;
  }
  it("lists failures with time, route, service and a classified summary, then opens the detail drawer", async () => {
    const w = mountSection(); await flushPromises();
    expect(w.findAll("[data-recent-row]")).toHaveLength(1);
    const row = w.get("[data-recent-row]");
    expect(row.findAll("td")[1]!.text()).toBe("deepseek");
    expect(row.findAll("td")[2]!.text()).toContain("A");
    expect(row.findAll("td")[2]!.text()).toContain("HTTP 503");
    expect(row.findAll("td")[3]!.text()).toBe("服务暂时不可用");
    await row.trigger("click"); await flushPromises();
    const drawer = w.get("[data-recent-failure-drawer]");
    expect(drawer.text()).toContain("失败请求"); expect(drawer.find("[aria-label=\"请求详情\"]").exists()).toBe(true);
    expect(drawer.get("[data-upstream-error]").text()).toBe("上游错误（已脱敏）：original & <b>");
    expect(drawer.html()).not.toContain("original & <b>");
    await drawer.trigger("keydown", { key: "Escape" }); await flushPromises();
    expect(w.find("[data-recent-failure-drawer]").exists()).toBe(false);
  });
  it("shows the empty state, the offline warning and keeps existing rows after a disconnect", async () => {
    const w = mountSection(true, []); await flushPromises();
    expect(w.get("[data-recent-empty]").text()).toBe("没有最近失败记录。");
    expect(w.attributes("data-recent-failures")).toBe("");
    const live = mountSection(true, failed(4)); await flushPromises();
    expect(live.findAll("[data-recent-row]")).toHaveLength(1);
    await live.setProps({ active: false, connected: false }); await flushPromises();
    expect(live.get("[data-recent-offline]").text()).toBe("连接中断，数据可能过期。");
    expect(live.findAll("[data-recent-row]")).toHaveLength(1);
    expect(live.get("[data-recent-refresh]").attributes("disabled")).toBeDefined();
    expect(live.get("[data-recent-row]").attributes("tabindex")).toBe("-1");
    expect(live.find("[data-recent-empty]").exists()).toBe(false);
    // Opening a row is refused offline; an already-open, loaded detail stays.
    await live.get("[data-recent-row]").trigger("click"); await flushPromises();
    expect(live.find("[data-recent-failure-drawer]").exists()).toBe(false);
    await live.setProps({ active: true, connected: true }); await flushPromises();
    await live.get("[data-recent-row]").trigger("click"); await flushPromises();
    expect(live.find("[data-recent-failure-drawer]").exists()).toBe(true);
    await live.setProps({ active: false, connected: false }); await flushPromises();
    expect(live.find("[data-recent-failure-drawer]").exists()).toBe(true);
    expect(live.get("[data-recent-failure-drawer]").text()).toContain("上游错误（已脱敏）：original & <b>");
  });
  it("explains the offline empty list once, without an empty-success claim", async () => {
    const fetch: FetchLike = async () => new Promise<Response>(() => {});
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, connected: false, fetch } }); wrappers.push(w);
    await flushPromises();
    expect(w.get("[data-recent-offline]").text()).toBe("连接中断，数据可能过期。");
    expect(w.find("[data-recent-empty]").exists()).toBe(false);
    expect(w.find("[data-recent-row]").exists()).toBe(false);
  });
  it("shows the first-load failure without an empty claim or a stale drawer", async () => {
    let first = true;
    const fetch: FetchLike = async () => first ? (first = false, new Response("", { status: 503 })) : json(page(failed(1)));
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await flushPromises();
    expect(w.get("[data-recent-error]").text()).toBe("请求历史暂不可用");
    expect(w.find("[data-recent-empty]").exists()).toBe(false);
    await w.get("[data-recent-refresh]").trigger("click"); await flushPromises();
    expect(w.find("[data-recent-error]").exists()).toBe(false);
    expect(w.findAll("[data-recent-row]")).toHaveLength(1);
  });
  it("reports an old Core clearly exactly once and does not invent rows", async () => {
    const fetch: FetchLike = async () => new Response("", { status: 404 });
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await flushPromises();
    expect(w.get("[data-recent-error]").text()).toBe("当前 Core 不支持请求历史，请升级 Core");
    expect(w.find("[data-recent-row]").exists()).toBe(false);
    expect(w.find("[data-recent-empty]").exists()).toBe(false);
    expect(w.get("[data-recent-refresh]").attributes("disabled")).toBeDefined();
  });
  it("keeps a selected detail open across a quiet refresh that still contains it", async () => {
    vi.useFakeTimers();
    const fetch: FetchLike = async (url) => url.endsWith("/api/v3/history/requests/query") ? json(page(failed(1))) : json(detail([attempt(1, { message: "kept", truncated: false })]));
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    await w.get("[data-recent-row]").trigger("click"); await flushPromises();
    const drawer = w.get("[data-recent-failure-drawer]").element;
    await w.setProps({ snapshot: { ...hotSnapshotFixture(), sequence: "2", server_epoch: EPOCH } });
    await vi.advanceTimersByTimeAsync(6000); await flushPromises();
    expect(w.get("[data-recent-failure-drawer]").element).toBe(drawer);
    expect(w.get("[data-recent-failure-drawer]").text()).toContain("kept");
  });
  it("refreshes at most once per five seconds from snapshots and once on reconnect", async () => {
    vi.useFakeTimers();
    const calls: string[] = [];
    const fetch: FetchLike = async (url) => { calls.push(url); return url.endsWith("/query") ? json(page(failed(1))) : json(detail([attempt(1)])); };
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await vi.advanceTimersByTimeAsync(0); await flushPromises();
    const queries = () => calls.filter(u => u.endsWith("/history/requests/query"));
    expect(queries()).toHaveLength(1);
    // Several snapshots inside the window share one deferred read.
    for (let i = 2; i < 6; i++) { await w.setProps({ snapshot: { ...hotSnapshotFixture(), sequence: String(i), server_epoch: EPOCH } }); await vi.advanceTimersByTimeAsync(200); }
    expect(queries()).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(4200); await flushPromises();
    expect(queries()).toHaveLength(2);
    // A manual refresh restarts the window, so another one waits.
    await w.get("[data-recent-refresh]").trigger("click"); await flushPromises();
    expect(queries()).toHaveLength(3);
    await w.setProps({ snapshot: { ...hotSnapshotFixture(), sequence: "7", server_epoch: EPOCH } });
    await vi.advanceTimersByTimeAsync(1000); expect(queries()).toHaveLength(3);
    // Disconnecting stops the timer; reconnecting reads once immediately.
    await w.setProps({ active: false }); await vi.advanceTimersByTimeAsync(6000); expect(queries()).toHaveLength(3);
    await w.setProps({ active: true, snapshot: { ...hotSnapshotFixture(), sequence: "9", server_epoch: EPOCH } }); await flushPromises();
    expect(queries()).toHaveLength(4);
  });
  it("stops automatic refresh after an authentication failure until reconnect", async () => {
    vi.useFakeTimers();
    let queries = 0, rejected = false;
    const fetch: FetchLike = async (url) => {
      if (!url.endsWith("/query")) return json(detail([attempt(1)]));
      queries++;
      return rejected ? new Response("", { status: 401 }) : json(page(failed(1)));
    };
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await vi.advanceTimersByTimeAsync(0); await flushPromises(); expect(queries).toBe(1);
    rejected = true;
    await w.get("[data-recent-refresh]").trigger("click"); await flushPromises();
    expect(w.get("[data-recent-error]").text()).toBe("控制连接认证失败，请重新连接");
    expect(w.get("[data-recent-refresh]").attributes("disabled")).toBeDefined();
    // Snapshots and a would-be manual click cannot keep retrying the same rejection.
    await w.setProps({ snapshot: { ...hotSnapshotFixture(), sequence: "2", server_epoch: EPOCH } });
    await vi.advanceTimersByTimeAsync(6000); await flushPromises();
    await w.get("[data-recent-refresh]").trigger("click"); await vi.advanceTimersByTimeAsync(6000); await flushPromises();
    expect(queries).toBe(2);
    // Reconnecting is the unlock path.
    rejected = false;
    await w.setProps({ active: false }); await flushPromises();
    await w.setProps({ active: true }); await flushPromises();
    expect(queries).toBe(3);
    expect(w.find("[data-recent-error]").exists()).toBe(false);
  });
  it("retries a detail whose read was cancelled while the window was hidden", async () => {
    const releases: ((r: Response) => void)[] = [];
    let detailReads = 0;
    const fetch: FetchLike = async (url) => {
      if (url.endsWith("/query")) return json(page(failed(1)));
      detailReads++;
      return new Promise<Response>(resolve => releases.push(resolve));
    };
    const w = mount(RecentFailures, { props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH }, active: true, fetch } }); wrappers.push(w);
    await flushPromises();
    await w.get("[data-recent-row]").trigger("click"); await flushPromises();
    expect(detailReads).toBe(1);
    expect(w.get("[data-recent-failure-drawer]").text()).toContain("正在读取详情…");
    Object.defineProperty(document, "hidden", { configurable: true, value: true });
    document.dispatchEvent(new Event("visibilitychange"));
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    document.dispatchEvent(new Event("visibilitychange"));
    await flushPromises();
    expect(detailReads).toBe(2);
    releases[0]!(json(detail([attempt(1, { message: "stale", truncated: false })])));
    await flushPromises();
    expect(w.get("[data-recent-failure-drawer]").text()).toContain("正在读取详情…");
    releases[1]!(json(detail([attempt(1, { message: "fresh", truncated: false })])));
    await flushPromises();
    expect(w.get("[data-recent-failure-drawer]").text()).toContain("上游错误（已脱敏）：fresh");
    // An already-loaded detail is kept and not read again after visibility returns.
    Object.defineProperty(document, "hidden", { configurable: true, value: true });
    document.dispatchEvent(new Event("visibilitychange"));
    Object.defineProperty(document, "hidden", { configurable: true, value: false });
    document.dispatchEvent(new Event("visibilitychange"));
    await flushPromises();
    expect(detailReads).toBe(2);
    expect(w.get("[data-recent-failure-drawer]").text()).toContain("上游错误（已脱敏）：fresh");
  });
});

describe("live page placement", () => {
  it("places the independent section below the live panels and leaves it unfiltered by the route segment", async () => {
    const fetch: FetchLike = async () => json(page(failed(8)));
    const moved = liveFixture(); moved.server_epoch = EPOCH;
    const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: { ...moved, recent_requests: [requestFixture(1)] }, connected: true, historyConnected: true, historyFetch: fetch } }); wrappers.push(w);
    await flushPromises();
    const section = w.get("[data-recent-failures]");
    expect(section.classes()).toContain("recent-failures");
    expect(section.findAll("[data-recent-row]")).toHaveLength(1);
    await w.get('[data-segment-value="tester"]').trigger("click"); await flushPromises();
    expect(w.get("[data-recent-failures]").findAll("[data-recent-row]")).toHaveLength(1);
  });
});

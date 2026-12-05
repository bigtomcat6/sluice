// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { nextTick } from "vue";
import type { Capacity, CapacityScope } from "../src/control/api/schema";
import type { HistoryDetail } from "../src/control/history-client";
import { decodeHistoryDetail } from "../src/control/history-client";
import { compactDuration, compactNumber } from "../src/control/compact-number";
import { quotaDisplay } from "../src/quotapure";
import { requestResult } from "../src/livepure";
import LiveRouting from "../src/pages/LiveRouting.vue";
import AllocationTree from "../src/components/routing/AllocationTree.vue";
import RequestDecision from "../src/components/RequestDecision.vue";
import { liveFixture, NOW, request, session, stats } from "./live-fixture";
import { requestFixture } from "./control/test-fixtures";

const wrappers: ReturnType<typeof mount>[] = [];
let resize: ResizeObserverCallback;
beforeEach(() => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal("ResizeObserver", class { constructor(cb: ResizeObserverCallback) { resize = cb; } observe() {} disconnect() {} });
});
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });
async function width(n: number) { resize([{ contentRect: { width: n } } as ResizeObserverEntry], {} as ResizeObserver); await nextTick(); }
const mountLive = (snapshot = liveFixture(), extra: Record<string, unknown> = {}) => {
  const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot, connected: true, ...extra } }); wrappers.push(w); return w;
};

describe("compact number formatting", () => {
  it.each([
    [999, "999"], [999.6, "1.00k"], [1000, "1.00k"], [1049, "1.05k"], [1234.567, "1.23k"],
    [999_999, "1.00M"], [1_000_000, "1.00M"], [1_234_567, "1.23M"], [1e9, "1.00B"], [1e12, "1.00T"],
  ])("formats %s as %s", (value, text) => expect(compactNumber(value)).toBe(text));
  it("keeps the caller's precision below the compact boundary", () => {
    expect(compactNumber(12.345, value => value.toFixed(1))).toBe("12.3");
    expect(compactDuration(999.6)).toBe("1.0 秒");
    expect(compactDuration(500)).toBe("500 ms");
    expect(compactDuration(1500)).toBe("1.5 秒");
    expect(compactDuration(1_500_000)).toBe("1.50k 秒");
  });
});

describe("live routing compact stats", () => {
  it("compacts card, summary and session counts above 1000", async () => {
    const s = liveFixture();
    s.sessions = [session(1, { inflight_requests: 1500, last_activity_at: new Date(NOW - 60000).toISOString() })];
    const w = mountLive(s); await width(1000);
    const counts = w.get('[data-link="deepseek"] [data-link-stat="inflight"]');
    expect(counts.get(".live-link-count-main").text()).toBe("1"); expect(counts.get(".live-link-count-active").text()).toBe("1"); expect(w.get('[data-link="deepseek"] [data-link-requests] .live-link-count-requests').text()).toBe("1.50k"); expect(w.get('[data-link="deepseek"] [data-link-requests] .live-link-count-total').text()).toBe("1.50k");
    expect(counts.attributes("title")).toContain("在途 1 会话"); expect(counts.attributes("title")).toContain("近 30 分钟活跃 1 会话"); expect(counts.attributes("title")).toContain("在途 1.50k 个请求"); expect(counts.attributes("title")).toContain("缓存未过期 0 个请求");
    expect(w.get('[data-row-link="deepseek"] [data-session-inflight]').text()).toBe("在途 1.50k 请求");
    await w.get('[data-session="000001"]').trigger("click");
    expect(w.get("[data-live-drawer] [data-session-inflight]").text()).toBe("1.50k 请求");
    s.sessions = Array.from({ length: 1001 }, (_, i) => session(i + 1, { last_activity_at: new Date(NOW - 60000).toISOString() }));
    s.truncated.sessions = true;
    await w.setProps({ snapshot: structuredClone(s) });
    expect(w.get('[data-stat="sessions"] b').text()).toBe("1.00k");
    expect(w.get(".live-sessions summary").text()).toContain("已观测 1.00k 个");
  });

  it("compacts throughput, tokens and long request durations in cards and request text", async () => {
    const s = liveFixture(); s.route_stats = [stats({ speed_output_tokens: 1500, generation_ms: 1000 })];
    const w = mountLive(s); await width(1000);
    expect(w.get('[data-link="deepseek"] [data-metric="tps"]').text()).toBe("1.50k tok/s");
    expect(w.get('[data-route="a|deepseek"] [data-metric="tps"]').text()).toBe("1.50k tok/s");
    const big = request(1, { duration_ms: 1_500_000, ttft_ms: 10, usage: { state: "complete", prompt_tokens: 2000, cached_tokens: 1000, output_tokens: 500 } });
    s.recent_requests = [big]; await w.setProps({ snapshot: structuredClone(s) });
    expect(w.get("[data-latest]").text()).toContain("耗时 1.50k 秒");
    expect(w.get("[data-latest]").text()).toContain("缓存命中 1.00k / 2.00k token（50%）");
    expect(requestResult(big, true)).toContain("缓存命中 1.00k / 2.00k token");
  });

  it("compacts capacity rates, observed request count, queue and truncation totals", async () => {
    const s = liveFixture();
    s.status.inflight_requests = 1000; s.sessions[0]!.inflight_requests = 1000;
    s.recent_requests = Array.from({ length: 1000 }, (_, i) => request(i + 1, { session_hash: s.sessions[0]!.session_hash, status: "inflight", finished_at: null, active_provider: "a" }));
    const scope: CapacityScope = {
      provider: "a", model: null,
      concurrency: { limit: 2000, in_flight: 1000, strong_holds: 1000, weak_holds: 1000 },
      rates: [{ unit: "tokens", per: "second", limit: 1_000_000, used: 1_234_567 }],
      waiting: 1000, retry_at: new Date(NOW + 5000).toISOString(),
    };
    s.capacity = { scopes: [scope], holds: [], holds_total: 1500 } satisfies Capacity;
    const w = mountLive(s);
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-concurrency]').text()).toBe("保留 2.00k / 上限 2.00k");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-rates]').text()).toBe("TPS 1.23M/1.00M");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-waiting]').text()).toBe("1.00k");
    expect(w.get("[data-holds-truncated]").text()).toContain("共 1.50k 条");
    expect(w.get('[data-route="a|deepseek"] [data-status-part="inflight"]').text()).toBe("1.00k");
    expect(w.get('[data-route="a|deepseek"] [data-status-group="queue"] [data-status-part="queue"]').text()).toBe("1.00k");
    expect(w.get('[data-route="a|deepseek"] [data-status-group="retry"] [data-status-part="retry"]').text()).toBe("5 秒");
    expect(w.get('[data-route="a|deepseek"] [data-capacity-part="cap"]').text()).toBe("2.00k");
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("排队 1.00k");
  });

  it("compacts live quota amounts without changing the provider-page helpers", async () => {
    const s = liveFixture(); s.providers[0].base_url = "https://opencode.ai/zen/go/v1";
    const report = { provider: "a", vendor: "opencode-go", config_revision: s.config_revision, status: "ready", checked_at: "2026-10-07T08:00:00Z", updated_at: "2026-10-07T08:00:00Z", plan: null, windows: [], balances: [{ id: "free", unit: "credits", remaining: 1234.5678 }] };
    const fetch = async () => ({ ok: true, status: 200, body: new ReadableStream({ start(c) { c.enqueue(new TextEncoder().encode(JSON.stringify(report))); c.close(); } }) }) as never;
    const w = mountLive(s, { quotaFetch: fetch });
    await flushPromises(); await vi.advanceTimersByTimeAsync(0); await flushPromises();
    expect(w.get('[data-route="a|deepseek"] [data-metric="quota"]').text()).toBe("余 1.23k");
    expect(w.get('[data-route="a|deepseek"]').attributes("title")).toContain("余额：1.23k credits");
    expect(quotaDisplay(report as never)!.text).toBe("余 1234.5678");
  });

  it("compacts live allocation waits only in the live-mode child", () => {
    const observation = {
      state: "bound", scope: "allocation", reason: "initial", path: null, attempts: [],
      waits: [{ attempt: 1, kind: "capacity", elapsed_ms: "1250" }], revision: "5", generation: "9",
    };
    const compact = mount(AllocationTree, { props: { observation: observation as never, compact: true } }); wrappers.push(compact);
    expect(compact.get('[data-wait="capacity"]').text()).toContain("1.25k 毫秒");
    const plain = mount(AllocationTree, { props: { observation: observation as never } }); wrappers.push(plain);
    expect(plain.get('[data-wait="capacity"]').text()).toContain("1250 毫秒");
  });

  it("compacts live request-detail tokens only in the live-mode child", () => {
    const detail = decodeHistoryDetail({
      request: { ...requestFixture(), usage: { state: "complete", prompt_tokens: 1500, cached_tokens: 0, output_tokens: 1000 } },
      decision: { version: 1, state: "unavailable", source: "unknown", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] },
      attempts: [], skips: [], attempt_usage: { known: true, prompt_tokens: 1500, cached_tokens: 0, output_tokens: 1000 }, dispatch_started: true,
    }) as HistoryDetail;
    const compact = mount(RequestDecision, { props: { detail, compact: true } }); wrappers.push(compact);
    expect(compact.get("[data-request-summary]").text()).toContain("输入 1.50k · 缓存 0 · 输出 1.00k");
    expect(compact.get("section[aria-label='最终响应']").text()).toContain("输入 1.50k / 缓存 0 / 输出 1.00k");
    const plain = mount(RequestDecision, { props: { detail } }); wrappers.push(plain);
    expect(plain.get("[data-request-summary]").text()).toContain("输入 1.5K · 缓存 0 · 输出 1K");
  });
});

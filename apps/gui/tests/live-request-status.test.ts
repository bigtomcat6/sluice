// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { nextTick } from "vue";
import type { Capacity, CapacityScope, RoutingRequest, Snapshot } from "../src/control/api/schema";
import { projectLive } from "../src/livepure";
import LiveRouting from "../src/pages/LiveRouting.vue";
import { liveFixture, NOW, options, request, session } from "./live-fixture";

const at = (ms: number) => new Date(NOW + ms).toISOString();
const scope = (overrides: Partial<CapacityScope> = {}): CapacityScope => ({
  provider: "a", model: null,
  concurrency: { limit: 3, in_flight: 1, strong_holds: 1, weak_holds: 0 },
  rates: [], waiting: 0, retry_at: null, ...overrides,
});
function withCapacity(scopes: CapacityScope[]): Snapshot {
  const snapshot = liveFixture();
  snapshot.capacity = { scopes, holds: [], holds_total: 0 } satisfies Capacity;
  return snapshot;
}
const target = (snapshot: Snapshot, key: string) => projectLive(snapshot, options).allRoutes.find(route => route.key === key)!;
// Core writes no response fact until an attempt finishes, so a live in-flight
// row keeps only its send: the completed-row fixture would otherwise claim a
// first byte, HTTP 200 and a commit that cannot exist yet.
function live(i: number, overrides: Partial<RoutingRequest> = {}): RoutingRequest {
  return request(i, {
    status: "inflight", finished_at: null, dispatch_at: at(0), first_byte_at: null,
    duration_ms: null, ttft_ms: null, upstream_status: null, commit_state: "no",
    usage: { prompt_tokens: null, cached_tokens: null, output_tokens: null, state: null },
    ...overrides,
  });
}
function inflight(snapshot: Snapshot): Snapshot {
  snapshot.status.inflight_requests = 1;
  snapshot.sessions[0]!.inflight_requests = 1;
  snapshot.recent_requests = [live(1, { started_at: at(0), active_provider: "a" })];
  return snapshot;
}

let resize: ResizeObserverCallback;
beforeEach(() => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  Object.defineProperty(document, "hidden", { configurable: true, value: false });
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
  vi.stubGlobal("ResizeObserver", class { constructor(cb: ResizeObserverCallback) { resize = cb; } observe() {} disconnect() {} });
});
afterEach(() => { document.body.replaceChildren(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

const mountLive = (snapshot: Snapshot) => mount(LiveRouting, { attachTo: document.body, props: { snapshot, connected: true } });
async function width(n: number) { resize([{ contentRect: { width: n } } as ResizeObserverEntry], {} as ResizeObserver); await nextTick(); }

describe("live target request status projection", () => {
  it("shows the observed in-flight request count for every unlimited target and idle when none is in flight", () => {
    const s = inflight(liveFixture());
    const a = target(s, "a|deepseek"), b = target(s, "b|deepseek");
    expect(a.capacity).toBeNull(); expect(a.capacityStatus).toBeNull();
    expect(a.requestStatus).toEqual({
      short: "在途 1",
      title: "服务 A · 模型 deepseek · 当前 1 个在途请求",
      groups: [{ key: "request", parts: [{ kind: "inflight", icon: "player-play", text: "1", title: "服务 A · 模型 deepseek · 当前 1 个在途请求" }] }],
    });
    expect(b.requestStatus).toEqual({
      short: "空闲",
      title: "服务 B · 模型 deepseek · 当前没有在途请求",
      groups: [{ key: "request", parts: [{ kind: "idle", icon: null, text: "空闲", title: "服务 B · 模型 deepseek · 当前没有在途请求" }] }],
    });
  });

  it("keeps a session's remaining in-flight requests on the link count, not its bound target", () => {
    const s = liveFixture();
    s.status.inflight_requests = 2; s.sessions[0]!.inflight_requests = 2;
    const a = target(s, "a|deepseek");
    // The session's count is still observed on the left link, but no target claims
    // the unlisted requests: they may be running anywhere.
    expect(projectLive(s, options).allLinks.find(link => link.id === "deepseek")?.counts.inflightRequests).toBe(2);
    expect(a.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "unknown", text: "未知" });
    expect(a.requestStatus?.title).toContain("无法确认没有在途请求");
    expect(a.requestStatus?.short).not.toContain("空闲");
  });

  it("sums known requests actively sending on the same target across links", () => {
    const s = liveFixture();
    s.status.inflight_requests = 2; s.sessions[0]!.inflight_requests = 1; s.sessions[2]!.inflight_requests = 1;
    s.recent_requests = [
      live(1, { active_provider: "a" }),
      live(3, { endpoint: "tester", active_provider: "a" }),
    ];
    const a = target(s, "a|deepseek");
    expect(a.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "2" });
    expect(a.requestStatus?.title).toBe("服务 A · 模型 deepseek · 当前 2 个在途请求");
  });

  it("keeps a known undispatched request off every target while its link still counts it", () => {
    const s = inflight(liveFixture());
    const row = s.recent_requests[0]!;
    // Explicit null is the decoder's accepted shape; Core itself omits the
    // field (see the limited-target case below).
    row.active_provider = null;
    row.dispatch_at = null;
    expect(projectLive(s, options).allLinks.find(link => link.id === "deepseek")?.counts.inflightRequests).toBe(1);
    // All of Core's one request is known and none is missing from a target: the
    // request simply has not been sent yet, so both targets are exactly idle.
    expect(target(s, "a|deepseek").requestStatus?.short).toBe("空闲");
    expect(target(s, "b|deepseek").requestStatus?.short).toBe("空闲");
  });

  it("keeps a positive observed count but never claims idle when the windows may omit requests", () => {
    const s = inflight(liveFixture());
    s.status.inflight_requests = 2; s.truncated.requests = true;
    const a = target(s, "a|deepseek"), b = target(s, "b|deepseek");
    expect(a.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "1" });
    expect(a.requestStatus?.title).toContain("已观测 1 个在途请求");
    expect(a.requestStatus?.title).toContain("实际可能更多");
    expect(b.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "unknown", text: "未知" });
    expect(b.requestStatus?.short).toBe("请求状态未知");
    expect(b.requestStatus?.title).toContain("无法确认没有在途请求");
    expect(b.requestStatus?.short).not.toContain("空闲");
  });

  it("treats an observed distribution matching Core's total as complete even when a window is truncated", () => {
    const s = inflight(liveFixture());
    s.status.inflight_requests = 1; s.truncated.requests = true;
    expect(target(s, "b|deepseek").requestStatus?.short).toBe("空闲");
  });

  it("reports unknown for every target when local request records are unavailable", () => {
    const s = liveFixture();
    s.data_state = "unavailable"; s.sessions = []; s.recent_requests = []; s.status.inflight_requests = 3;
    for (const key of ["a|deepseek", "b|deepseek"]) {
      const status = target(s, key).requestStatus;
      expect(status?.groups[0]!.parts[0]).toMatchObject({ kind: "unknown", text: "未知" });
      expect(status?.title).toContain("本地请求记录不可用");
    }
  });

  it("scopes a shared target's count to the visible link under a filter", () => {
    const s = liveFixture();
    s.status.inflight_requests = 2;
    s.sessions[0]!.inflight_requests = 1;
    s.sessions[2]!.inflight_requests = 1;
    s.recent_requests = [
      live(1, { active_provider: "a" }),
      live(3, { endpoint: "tester", active_provider: "a" }),
    ];
    expect(target(s, "a|deepseek").requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "2" });
    const filtered = projectLive(s, { ...options, filter: "deepseek" });
    const route = filtered.allRoutes.find(route => route.key === "a|deepseek")!;
    // Same population as the left link count, so the two sides agree.
    expect(filtered.allLinks.find(link => link.id === "deepseek")?.counts.inflightRequests).toBe(1);
    expect(route.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "1" });
  });

  it("shows observed in-flight requests instead of capacity occupancy on a limited target", () => {
    const s = liveFixture();
    s.status.inflight_requests = 5;
    s.sessions[0]!.inflight_requests = 5;
    s.recent_requests = Array.from({ length: 5 }, (_, i) => live(i + 1, { session_hash: s.sessions[0]!.session_hash, active_provider: "a" }));
    s.capacity = { scopes: [scope({ concurrency: { limit: 6, in_flight: 4, strong_holds: 1, weak_holds: 0 } })], holds: [], holds_total: 0 };
    const a = target(s, "a|deepseek"), status = a.capacityStatus!;
    // The request count replaces the capacity engine's in-flight occupancy in
    // place; the two numbers can differ because one is requests and the other
    // is admitted concurrency.
    expect(status.groups[0]!.key).toBe("request");
    expect(status.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "5" });
    expect(status.short).toBe("在途 5 · 保留 1");
    expect(status.title).toContain("当前 5 个在途请求");
    expect(status.title).not.toContain("在跑 4");
    // Reserve stays as its own hint, and the limit stays in row 2.
    expect(status.groups.find(group => group.key === "service")!.parts).toEqual([
      { kind: "reserve", icon: "player-pause", text: "1", title: "服务 A · 保留 1 个并发名额" },
    ]);
    expect(status.groups.some(group => group.parts.some(part => part.kind === "running"))).toBe(false);
    expect(a.capacity?.short).toBe("上限 6");
    expect(a.requestStatus).toBeNull();
  });

  it("keeps a limited target's observed count and unknown zero under a truncated window", () => {
    const s = liveFixture();
    s.status.inflight_requests = 2;
    s.sessions[0]!.inflight_requests = 1;
    s.recent_requests = [live(1, { active_provider: "a" })];
    s.truncated.requests = true;
    s.capacity = { scopes: [scope()], holds: [], holds_total: 0 };
    const a = target(s, "a|deepseek"), b = target(s, "b|deepseek");
    expect(a.capacityStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "1" });
    expect(a.capacityStatus?.title).toContain("已观测 1 个在途请求");
    expect(a.capacityStatus?.title).toContain("实际可能更多");
    // No capacity scope means the plain request status, but the same exactness rule applies.
    expect(b.capacityStatus).toBeNull();
    expect(b.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "unknown", text: "未知" });
    expect(b.requestStatus?.short).not.toContain("空闲");
  });

  it("keeps the capacity hints but sources a limited target's count from observed requests", () => {
    const s = inflight(withCapacity([scope()]));
    const a = target(s, "a|deepseek"), b = target(s, "b|deepseek");
    expect(a.capacityStatus?.groups.map(group => group.key)).toEqual(["request", "service"]);
    expect(a.capacityStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "1" });
    expect(a.requestStatus).toBeNull();
    expect(b.requestStatus?.short).toBe("空闲");
  });

  it("attributes a limited target only its actively sending requests, not undispatched or unlisted ones", () => {
    const s = liveFixture();
    s.status.inflight_requests = 6;
    // Four known requests are actually sending on A; one known request is still
    // waiting for dispatch and names no target; one session bound to A still has
    // a request outside the recent-request window, running on B.
    s.sessions = [session(1, { provider: "a", inflight_requests: 5 }), session(2, { provider: "a", inflight_requests: 1 })];
    const pending = live(5, { session_hash: s.sessions[0]!.session_hash, provider: "a", dispatch_at: null });
    // Core omits active_provider (omitempty) for a request it has not sent yet.
    delete pending.active_provider;
    s.recent_requests = [
      ...Array.from({ length: 4 }, (_, i) => live(i + 1, { session_hash: s.sessions[0]!.session_hash, active_provider: "a" })),
      pending,
    ];
    s.truncated.requests = true;
    s.capacity = { scopes: [scope({ concurrency: { limit: 4, in_flight: 4, strong_holds: 0, weak_holds: 0 } })], holds: [], holds_total: 0 };
    const a = target(s, "a|deepseek"), b = target(s, "b|deepseek");
    // Two of the six requests cannot be placed on a target: the undispatched one
    // and the session's unlisted remainder. A shows only its four observed sends.
    expect(a.capacityStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "inflight", text: "4" });
    expect(a.capacityStatus?.title).toContain("已观测 4 个在途请求");
    expect(a.capacityStatus?.title).toContain("实际可能更多");
    // B gains nothing from A's binding or from the undispatched request; the
    // unlisted remainder could be there, so its zero is unconfirmed.
    expect(b.requestStatus?.groups[0]!.parts[0]).toMatchObject({ kind: "unknown", text: "未知" });
    expect(b.requestStatus?.short).not.toContain("空闲");
    expect(projectLive(s, options).allLinks.find(link => link.id === "deepseek")?.counts.inflightRequests).toBe(6);
  });
});

describe("live target request status rendering", () => {
  it("puts a request status pill beside the model pill on every target card", async () => {
    const w = mountLive(liveFixture()); await width(1000);
    for (const key of ["a|deepseek", "b|deepseek"]) {
      const line = w.get(`[data-route="${key}"] .live-model-line`), status = line.get("[data-capacity-status]");
      expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request"]);
      expect(status.get('[data-status-part="idle"]').text()).toBe("空闲");
      expect(status.attributes("title")).toContain("当前没有在途请求");
      expect(status.attributes("aria-label")).toBe(status.attributes("title"));
      expect(w.get(`[data-route="${key}"]`).attributes("title")).toContain(status.attributes("title"));
    }
    // The row-2 limit pill stays reserved for configured limits.
    expect(w.find('[data-route="a|deepseek"] [data-capacity]').exists()).toBe(false);

    const s = inflight(liveFixture());
    await w.setProps({ snapshot: s });
    const a = w.get('[data-route="a|deepseek"]'), b = w.get('[data-route="b|deepseek"]');
    expect(a.get('[data-status-part="inflight"]').text()).toBe("1");
    expect(a.get("[data-capacity-status]").attributes("title")).toBe("服务 A · 模型 deepseek · 当前 1 个在途请求");
    expect(b.get('[data-status-part="idle"]').text()).toBe("空闲");
    expect(a.find("[data-capacity-status]").exists()).toBe(true);

    await width(450); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("3");
    expect(a.get("[data-capacity-status]").element.isConnected).toBe(true);
  });

  it("puts a limited target's observed request count in place of capacity occupancy", async () => {
    const s = liveFixture();
    s.status.inflight_requests = 5;
    s.sessions[0]!.inflight_requests = 5;
    s.recent_requests = Array.from({ length: 5 }, (_, i) => live(i + 1, { session_hash: s.sessions[0]!.session_hash, active_provider: "a" }));
    s.capacity = { scopes: [scope({ concurrency: { limit: 6, in_flight: 4, strong_holds: 1, weak_holds: 0 } })], holds: [], holds_total: 0 };
    const w = mountLive(s); await width(1000);
    const a = w.get('[data-route="a|deepseek"]'), b = w.get('[data-route="b|deepseek"]'), status = a.get("[data-capacity-status]");
    expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "service"]);
    expect(status.get('[data-status-part="inflight"]').text()).toBe("5");
    expect(status.get('[data-status-part="reserve"]').text()).toBe("1");
    expect(status.find('[data-status-part="running"]').exists()).toBe(false);
    expect(status.text()).not.toContain("4");
    expect(status.attributes("title")).toContain("当前 5 个在途请求");
    expect(status.attributes("title")).not.toContain("在跑 4");
    // Row 2 still carries only the configured limit.
    expect(a.get("[data-capacity]").text()).toBe("6");
    expect(b.get('[data-status-part="idle"]').text()).toBe("空闲");
  });

  it("keeps a limited target's reserve hint beside the request count", async () => {
    const s = withCapacity([scope()]);
    s.status.inflight_requests = 1; s.sessions[0]!.inflight_requests = 1;
    s.recent_requests = [live(1, { started_at: at(0), active_provider: "a" })];
    const w = mountLive(s); await width(1000);
    const a = w.get('[data-route="a|deepseek"]'), b = w.get('[data-route="b|deepseek"]');
    expect(a.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "service"]);
    expect(a.get('[data-status-part="inflight"]').text()).toBe("1");
    expect(a.get('[data-status-part="reserve"]').text()).toBe("1");
    expect(a.find('[data-status-part="running"]').exists()).toBe(false);
    expect(a.get('.live-model-line [data-capacity-status]').attributes("title")).toContain("当前 1 个在途请求");
    expect(a.get("[data-capacity]").text()).toBe("3");
    expect(b.get('[data-status-part="idle"]').text()).toBe("空闲");
  });
});

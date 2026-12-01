// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { nextTick } from "vue";
import type { Capacity, CapacityHold, CapacityScope, Snapshot } from "../src/control/api/schema";
import { projectLive } from "../src/livepure";
import LiveRouting from "../src/pages/LiveRouting.vue";
import liveSource from "../src/pages/LiveRouting.vue?raw";
import { liveFixture, NOW, options, request, session } from "./live-fixture";

const at = (ms: number) => new Date(NOW + ms).toISOString();
const providerScope = (overrides: Partial<CapacityScope> = {}): CapacityScope => ({
  provider: "a", model: null,
  concurrency: { limit: 3, in_flight: 2, strong_holds: 1, weak_holds: 0 },
  rates: [
    { unit: "requests", per: "minute", limit: 60, used: 12 },
    { unit: "tokens", per: "second", limit: 1_000, used: null },
  ],
  waiting: 2, retry_at: at(5_000), ...overrides,
});
const modelScope = (overrides: Partial<CapacityScope> = {}): CapacityScope => ({
  provider: "a", model: "deepseek",
  concurrency: { limit: 2, in_flight: 1, strong_holds: 0, weak_holds: 1 },
  rates: [{ unit: "requests", per: "second", limit: 5, used: 0 }],
  waiting: 0, retry_at: null, ...overrides,
});
const hold = (s: Snapshot, index: number, strength: "strong" | "weak" = "strong"): CapacityHold => ({
  session_hash: s.sessions[index]!.session_hash, endpoint: s.sessions[index]!.endpoint,
  provider: s.sessions[index]!.provider, model: s.sessions[index]!.model,
  strength, expires_at: at(30_000),
});
function withCapacity(scopes: CapacityScope[] = [providerScope(), modelScope()], holds: CapacityHold[] = [], total = holds.length): Snapshot {
  const snapshot = liveFixture();
  snapshot.capacity = { scopes, holds, holds_total: total } satisfies Capacity;
  return snapshot;
}

let motion: EventTarget & { matches: boolean; addEventListener: typeof EventTarget.prototype.addEventListener; removeEventListener: typeof EventTarget.prototype.removeEventListener };
let resize: ResizeObserverCallback;
beforeEach(() => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  Object.defineProperty(document, "hidden", { configurable: true, value: false });
  motion = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal("matchMedia", () => motion);
  vi.stubGlobal("ResizeObserver", class { constructor(cb: ResizeObserverCallback) { resize = cb; } observe() {} disconnect() {} });
});
afterEach(() => { document.body.replaceChildren(); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

const mountLive = (snapshot: Snapshot) => mount(LiveRouting, { attachTo: document.body, props: { snapshot, connected: true } });
async function width(n: number) { resize([{ contentRect: { width: n } } as ResizeObserverEntry], {} as ResizeObserver); await nextTick(); }

describe("live capacity projection", () => {
  it("maps provider and model scopes onto their target card, with explicit unknown rate usage", () => {
    const v = projectLive(withCapacity(), options), a = v.allRoutes.find(route => route.key === "a|deepseek")!;
    expect(a.capacity?.short).toBe("上限 3 · 模型 上限 2");
    expect(a.capacity?.title).toContain("RPM 12/60 · TPS 未知/1.00k");
    expect(a.capacity?.title).toContain("模型");
    expect(a.capacity?.title).toContain("RPS 0/5");
    expect(a.capacityStatus?.short).toContain("空闲 · 保留 1");
    expect(a.capacityStatus?.short).toContain("模型 保留 1");
    expect(a.capacityStatus?.short).toContain("排队 2");
    expect(a.capacityStatus?.short).toContain("预计最早约 5 秒后有额度");
    expect(a.capacityStatus?.title).toContain("不是这个请求的预计等待");
    expect(v.allRoutes.find(route => route.key === "b|deepseek")?.capacity).toBeNull();
    const provider = v.capacityScopes.find(scope => scope.key === "a|")!;
    expect(provider.concurrency).toBe("保留 1 / 上限 3");
    expect(provider.holds).toBe("强 1 · 弱 0");
    expect(provider.rates).toBe("RPM 12/60 · TPS 未知/1.00k");
    expect(v.capacityScopes.find(scope => scope.key === "a|deepseek")?.rates).toBe("RPS 0/5");
    expect(v.holdsTruncated).toBe(false);
  });

  it("exposes each split summary and title as structured icon fragments", () => {
    const v = projectLive(withCapacity(), options), route = v.allRoutes.find(route => route.key === "a|deepseek")!;
    const capacity = route.capacity!, status = route.capacityStatus!;
    // The limit view keeps only limits; the status view keeps only request-time values.
    expect(capacity.short).toBe("上限 3 · 模型 上限 2");
    expect(capacity.title).toContain("服务 A · 上限 3");
    expect(capacity.title).toContain("模型 deepseek · 上限 2");
    expect(capacity.groups.map(group => group.key)).toEqual(["service", "model"]);
    expect(capacity.groups.map(group => group.parts.filter(part => part.text).map(part => part.text))).toEqual([["3"], ["2"]]);
    expect(capacity.groups.map(group => group.parts.map(part => part.icon))).toEqual([["arrow-bar-to-up"], ["box", "arrow-bar-to-up"]]);
    expect(status.short).toBe("空闲 · 保留 1 · 模型 保留 1 · 排队 2 · 预计最早约 5 秒后有额度");
    expect(status.title).toContain("服务 A · 模型 deepseek · 当前没有在途请求");
    expect(status.title).toContain("服务 A · 保留 1");
    expect(status.title).toContain("模型 deepseek · 保留 1");
    expect(status.groups.map(group => group.key)).toEqual(["request", "service", "model", "queue", "retry"]);
    expect(status.groups.map(group => group.parts.filter(part => part.text).map(part => part.text))).toEqual([["空闲"], ["1"], ["1"], ["2"], ["5 秒"]]);
    expect(status.groups.map(group => group.parts.map(part => part.icon))).toEqual([
      [null], ["player-pause"], ["box", "player-pause"], ["hourglass"], ["clock"],
    ]);
    // Units stay in the fragment title/aria only, never in the visible value,
    // the pure summary/title or the capacity table strings.
    expect(capacity.groups[0]!.parts.map(part => part.title)).toEqual(["服务 A · 上限 3 个并发名额"]);
    expect(status.groups[0]!.parts.map(part => part.title)).toEqual(["服务 A · 模型 deepseek · 当前没有在途请求"]);
    expect(status.groups[1]!.parts.map(part => part.title)).toEqual(["服务 A · 保留 1 个并发名额"]);
    expect(capacity.short).not.toContain("个并发名额"); expect(capacity.title).not.toContain("个并发名额");
    expect(status.short).not.toContain("个并发名额"); expect(status.title).not.toContain("个并发名额");
    expect(status.groups[2]!.parts[0]!.title).toBe("模型 deepseek");
    expect(status.groups[2]!.parts[1]!.title).toBe("服务 A · 模型 deepseek · 保留 1 个并发名额");
    expect(v.capacityScopes.find(scope => scope.key === "a|")?.concurrency).toBe("保留 1 / 上限 3");
  });

  it("keeps RPM/TPM fallback strings and omits the retry fragment when retry_at is absent", () => {
    const snapshot = withCapacity([providerScope({ concurrency: null, rates: [
      { unit: "requests", per: "minute", limit: 60, used: 12 },
      { unit: "tokens", per: "minute", limit: 1_000, used: null },
    ], waiting: 3, retry_at: null })]);
    const route = projectLive(snapshot, options).allRoutes.find(route => route.key === "a|deepseek")!;
    const capacity = route.capacity!, status = route.capacityStatus!;
    expect(capacity.short).toContain("RPM 12/60 · TPM 未知/1.00k");
    expect(capacity.groups.find(group => group.key === "service")!.parts).toEqual([
      { kind: "rates", icon: null, text: "RPM 12/60 · TPM 未知/1.00k", title: "服务 A · RPM 12/60 · TPM 未知/1.00k" },
    ]);
    expect(status.short).toContain("排队 3");
    expect(status.short).not.toContain("预计时间未知");
    expect(status.groups.find(group => group.key === "queue")!.parts[0]).toMatchObject({
      icon: "hourglass", text: "3", title: "服务 A · 排队 3 个请求",
    });
    expect(status.groups.some(group => group.key === "retry")).toBe(false);
  });

  it("shows a pending token estimate with 约 and drops the marker after settlement", () => {
    const rates: CapacityScope["rates"] = [
      { unit: "requests", per: "second", limit: 22, used: 5 },
      { unit: "tokens", per: "minute", limit: 10_000_000, used: null, estimated_used: 8_780_000 },
    ];
    const pending = withCapacity([providerScope({ concurrency: null, rates, waiting: 0, retry_at: null })]);
    const capacity = projectLive(pending, options).allRoutes.find(route => route.key === "a|deepseek")!.capacity!;
    expect(capacity.short).toBe("RPS 5/22 · TPM 约 8.78M/10.00M");
    expect(capacity.groups.find(group => group.key === "service")!.parts).toEqual([
      { kind: "rates", icon: null, text: "RPS 5/22 · TPM 约 8.78M/10.00M", title: "服务 A · RPS 5/22 · TPM 约 8.78M/10.00M" },
    ]);
    const settled = withCapacity([providerScope({ concurrency: null, rates: [
      { unit: "requests", per: "second", limit: 22, used: 5 },
      { unit: "tokens", per: "minute", limit: 10_000_000, used: 8_780_000 },
    ], waiting: 0, retry_at: null })]);
    expect(projectLive(settled, options).allRoutes.find(route => route.key === "a|deepseek")!.capacity!.short)
      .toBe("RPS 5/22 · TPM 8.78M/10.00M");
    const legacy = withCapacity([providerScope({ concurrency: null, rates: [
      { unit: "requests", per: "second", limit: 22, used: 5 },
      { unit: "tokens", per: "minute", limit: 10_000_000, used: null },
    ], waiting: 0, retry_at: null })]);
    expect(projectLive(legacy, options).allRoutes.find(route => route.key === "a|deepseek")!.capacity!.short)
      .toBe("RPS 5/22 · TPM 未知/10.00M");
  });

  it("omits the ETA and retry hint when a queued scope has no usable retry_at", () => {
    const snapshot = withCapacity([providerScope({ concurrency: null, rates: [{ unit: "requests", per: "second", limit: 60, used: null }], waiting: 3, retry_at: null })]);
    const v = projectLive(snapshot, options), route = v.allRoutes.find(r => r.key === "a|deepseek")!;
    expect(route.capacity!.short).toContain("RPS 未知/60");
    expect(route.capacity!.groups.map(group => group.key)).toEqual(["service"]);
    expect(route.capacityStatus!.short).toContain("排队 3");
    expect(route.capacityStatus!.short).not.toContain("预计时间未知");
    expect(route.capacityStatus!.short).not.toContain("预计最早");
    expect(route.capacity!.short).not.toMatch(/RPS 0\//);
    expect(route.capacityStatus!.groups.map(group => group.key)).toEqual(["request", "queue"]);
    expect(v.capacityScopes[0]!.rates).toBe("RPS 未知/60");
    expect(v.capacityScopes[0]!.retry).toBeNull();
    expect(v.capacityScopes[0]!.retryTitle).toBeNull();
    expect(v.capacityScopes[0]!.retryClock).toBeNull();
    const idle = projectLive(withCapacity([providerScope({ waiting: 0, retry_at: null })]), options);
    expect(idle.capacityScopes[0]!.retry).toBeNull();
    const invalid = projectLive(withCapacity([providerScope({ waiting: 3, retry_at: "not-a-time" })]), options);
    expect(invalid.capacityScopes[0]!.retry).toBeNull();
    expect(invalid.allRoutes.find(r => r.key === "a|deepseek")!.capacityStatus?.groups.some(group => group.key === "retry")).toBe(false);
  });

  it("names concurrency saturation in the queue hover only when the counts prove it", () => {
    const saturated = projectLive(withCapacity([providerScope({
      concurrency: { limit: 3, in_flight: 2, strong_holds: 1, weak_holds: 0 }, waiting: 2, retry_at: null,
    })]), options).allRoutes.find(r => r.key === "a|deepseek")!.capacityStatus!;
    expect(saturated.short).toBe("空闲 · 保留 1 · 排队 2");
    expect(saturated.groups.find(group => group.key === "queue")!.parts[0]).toEqual({
      kind: "queue", icon: "hourglass", text: "2", title: "服务 A · 排队 2 个请求 · 等待并发位释放",
    });
    expect(saturated.title).toContain("排队 2");
    expect(saturated.title).toContain("等待并发位释放");
    expect(saturated.groups.some(group => group.key === "retry")).toBe(false);

    const notSaturated = projectLive(withCapacity([providerScope({
      concurrency: { limit: 3, in_flight: 1, strong_holds: 1, weak_holds: 1 }, waiting: 2, retry_at: null,
    })]), options).allRoutes.find(r => r.key === "a|deepseek")!.capacityStatus!;
    expect(notSaturated.groups.find(group => group.key === "queue")!.parts[0]!.title).toBe("服务 A · 排队 2 个请求");
    expect(notSaturated.title).not.toContain("等待并发位释放");
  });

  it("keeps a model's concurrency reason out of a rate-limited provider's queue detail", () => {
    // The provider waits on its rate limit and is not concurrency-full; only
    // the model is. The provider's waiters must not borrow the model's reason,
    // and the model queue must keep its own count and hover detail.
    const status = projectLive(withCapacity([
      providerScope({ concurrency: { limit: 3, in_flight: 1, strong_holds: 1, weak_holds: 1 }, waiting: 3, retry_at: null }),
      modelScope({ concurrency: { limit: 2, in_flight: 1, strong_holds: 1, weak_holds: 0 }, waiting: 1, retry_at: null }),
    ]), options).allRoutes.find(route => route.key === "a|deepseek")!.capacityStatus!;
    expect(status.short).toBe("空闲 · 保留 2 · 模型 保留 1 · 排队 3");
    expect(status.groups.find(group => group.key === "queue")!.parts[0]).toEqual({
      kind: "queue", icon: "hourglass", text: "3",
      title: "服务 A · 排队 3 个请求；服务 A · 模型 deepseek · 排队 1 个请求 · 等待并发位释放",
    });
    expect(status.title).not.toContain("服务 A · 排队 3 个请求 · 等待并发位释放");
    expect(status.title).toContain("服务 A · 模型 deepseek · 排队 1 个请求 · 等待并发位释放");
  });

  it("marks strong and weak holds by session_hash+endpoint, and a complete list proves no hold", () => {
    const snapshot = withCapacity([], []);
    snapshot.capacity!.holds = [hold(snapshot, 0, "strong"), hold(snapshot, 1, "weak")];
    snapshot.capacity!.holds_total = 2;
    const v = projectLive(snapshot, options);
    expect(v.sessions.find(s => s.shortId === "000001")?.hold).toMatchObject({ state: "strong", text: "强保留" });
    expect(v.sessions.find(s => s.shortId === "000002")?.hold).toMatchObject({ state: "weak", text: "弱保留" });
    expect(v.sessions.find(s => s.shortId === "000003")?.hold).toMatchObject({ state: "none" });
    snapshot.capacity!.holds = [{ ...hold(snapshot, 0), endpoint: "tester" }];
    snapshot.capacity!.holds_total = 1;
    expect(projectLive(snapshot, options).sessions.find(s => s.shortId === "000001")?.hold?.state).toBe("none");
  });

  it("does not turn an absent truncated hold row into a known no-hold", () => {
    const snapshot = withCapacity([], []);
    snapshot.capacity!.holds = [hold(snapshot, 0)];
    snapshot.capacity!.holds_total = 257;
    const v = projectLive(snapshot, options);
    expect(v.holdsTruncated).toBe(true);
    expect(v.sessions.find(s => s.shortId === "000001")?.hold?.state).toBe("strong");
    expect(v.sessions.find(s => s.shortId === "000002")?.hold).toMatchObject({ state: "unknown", text: "保留未知" });
    expect(v.sessions.find(s => s.shortId === "000002")?.hold?.title).toContain("截断");
  });

  it("treats an expired listed hold as gone when the complete list is current", () => {
    const snapshot = withCapacity([], []);
    snapshot.capacity!.holds = [{ ...hold(snapshot, 0), expires_at: at(-1) }];
    snapshot.capacity!.holds_total = 1;
    expect(projectLive(snapshot, options).sessions.find(s => s.shortId === "000001")?.hold?.state).toBe("none");
  });
});

describe("live capacity rendering", () => {
  it("shows the split status and limit pills, all configured rate usage, queue, retry hint, trial label and session holds", async () => {
    const snapshot = withCapacity([providerScope(), modelScope()], [hold(liveFixture(), 0, "strong"), hold(liveFixture(), 1, "weak")]);
    const w = mountLive(snapshot);
    const route = w.get('[data-route="a|deepseek"]'), capacity = route.get("[data-capacity]"), status = route.get("[data-capacity-status]");
    // Row 1's request status keeps only request-time values; row 2 keeps only limits.
    expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "service", "model", "queue", "retry"]);
    expect(capacity.findAll("[data-capacity-group]").map(group => group.attributes("data-capacity-group"))).toEqual(["service", "model"]);
    const texts = (group: string) => route.findAll(`[data-status-group="${group}"] [data-status-part]`).map(part => part.text()).filter(Boolean);
    expect(texts("request")).toEqual(["空闲"]); expect(texts("service")).toEqual(["1"]); expect(texts("model")).toEqual(["1"]);
    expect(texts("queue")).toEqual(["2"]); expect(texts("retry")).toEqual(["5 秒"]);
    const serviceReserve = route.get('[data-status-group="service"] [data-status-part="reserve"]'), serviceCap = route.get('[data-capacity-group="service"] [data-capacity-part="cap"]');
    expect(serviceReserve.attributes("title")).toContain("服务 A · 保留 1 个并发名额"); expect(serviceReserve.attributes("aria-label")).toBe(serviceReserve.attributes("title")); expect(serviceReserve.find("svg").exists()).toBe(true);
    expect(route.find('[data-status-part="running"]').exists()).toBe(false);
    expect(serviceCap.attributes("title")).toContain("服务 A · 上限 3 个并发名额"); expect(serviceCap.attributes("aria-label")).toBe(serviceCap.attributes("title")); expect(serviceCap.find("svg").exists()).toBe(true);
    const modelBox = route.get('[data-status-group="model"] [data-status-part="model"]');
    expect(modelBox.text()).toBe(""); expect(modelBox.attributes("title")).toBe("模型 deepseek"); expect(modelBox.find("svg").exists()).toBe(true);
    const queue = route.get('[data-status-group="queue"] [data-status-part="queue"]'), retry = route.get('[data-status-group="retry"] [data-status-part="retry"]');
    expect(queue.attributes("title")).toContain("排队 2 个请求"); expect(queue.find("svg").exists()).toBe(true);
    expect(retry.attributes("title")).toContain("预计最早约 5 秒后有额度"); expect(retry.find("svg").exists()).toBe(true);
    const icon = (part: ReturnType<typeof route.get>) => part.get("svg path").attributes("d");
    expect(icon(serviceReserve)?.startsWith("M6 6a1")).toBe(true); expect(icon(serviceCap)?.startsWith("M12 10")).toBe(true);
    expect(icon(modelBox)?.startsWith("M12 3l8")).toBe(true); expect(icon(queue)?.startsWith("M6.5 7")).toBe(true); expect(icon(retry)?.startsWith("M3 12a9")).toBe(true);
    expect(route.attributes("title")).toContain("RPM 12/60 · TPS 未知/1.00k");
    expect(route.attributes("title")).toContain("预计最早约 5 秒后有额度");
    expect(route.attributes("title")).toContain("不是这个请求的预计等待");
    expect(w.find('[data-route="b|deepseek"] [data-capacity]').exists()).toBe(false);
    expect(w.get('[data-capacity-trial]').text()).toBe("试用");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-rates]').text()).toBe("RPM 12/60 · TPS 未知/1.00k");
    expect(w.get('[data-capacity-scope="a|deepseek"] [data-capacity-rates]').text()).toBe("RPS 0/5");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-waiting]').text()).toBe("2");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-retry]').text()).toBe("预计最早约 5 秒后有额度");
    const strong = w.get('[data-row-link="deepseek"][data-row-route="a|deepseek"] [data-hold="strong"]');
    expect(strong.text()).toBe("强保留");
    expect(w.get('[data-row-link="deepseek"][data-row-route="b|deepseek"] [data-hold="weak"]').text()).toBe("弱保留");
    expect(w.find('[data-row-link="tester"] [data-hold="none"]').exists()).toBe(false);
    await w.get('[data-session="000001"]').trigger("click");
    expect(w.get("[data-session-hold]").text()).toContain("强保留");
    w.unmount();
  });

  it("keeps the queue and omits the clock placeholder when no usable retry_at exists", async () => {
    const snapshot = withCapacity([providerScope({
      concurrency: { limit: 3, in_flight: 2, strong_holds: 1, weak_holds: 0 }, waiting: 2, retry_at: null,
    })]);
    const w = mountLive(snapshot);
    const route = w.get('[data-route="a|deepseek"]'), status = route.get("[data-capacity-status]");
    expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "service", "queue"]);
    const queue = status.get('[data-status-group="queue"] [data-status-part="queue"]');
    expect(queue.text()).toBe("2");
    expect(queue.attributes("title")).toBe("服务 A · 排队 2 个请求 · 等待并发位释放");
    expect(queue.attributes("aria-label")).toBe(queue.attributes("title"));
    expect(status.attributes("title")).toContain("等待并发位释放");
    expect(status.find('[data-status-group="retry"]').exists()).toBe(false);
    expect(status.text()).not.toContain("?");
    expect(route.get("[data-capacity]").find('[data-capacity-part="cap"]').text()).toBe("3");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-waiting]').text()).toBe("2");
    expect(w.get('[data-capacity-scope="a|"] [data-capacity-retry]').text()).toBe("—");
    w.unmount();
  });

  it("keeps the capacity limit and problem status in the second row at the narrowest tiers", async () => {
    const snapshot = withCapacity();
    snapshot.recent_requests = [request(1, { provider: "b", status: "failed", error_code: "upstream_rate_limited" })];
    // Vitest does not apply SFC CSS; apply the actual styles to assert the tier rules.
    const css = document.createElement("style");
    css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
    document.head.append(css);
    try {
      const w = mountLive(snapshot); await width(1000);
      const capacity = w.get('[data-route="a|deepseek"] [data-capacity]'), status = w.get('[data-route="b|deepseek"] .live-route-status'), problem = w.get('[data-route="b|deepseek"]');
      // Fit 0 hides nothing: a problem changes only row 2's left slot, not the metrics.
      expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("0");
      expect(problem.classes()).toContain("problem"); expect(problem.find("[data-capacity]").exists()).toBe(false);
      expect(getComputedStyle(problem.get('[data-metric="hit"]').element).display).not.toBe("none");
      expect(getComputedStyle(problem.get('[data-metric="tps"]').element).display).not.toBe("none");
      // The status ellipsizes before ever leaving, so its title carries the whole text.
      expect(status.text()).toContain("限流"); expect(status.attributes("title")).toBe(status.text());
      expect(problem.attributes("title")).toContain(status.text());
      expect(getComputedStyle(w.get('[data-route="a|deepseek"] .live-model').element).paddingLeft).toBe("9px");
      expect(getComputedStyle(w.get('[data-route="a|deepseek"] .live-model').element).paddingRight).toBe("9px");
      // Both row-2 left slots sit in the main column of the shared grid.
      expect(getComputedStyle(capacity.element).gridColumn).toBe("2"); expect(getComputedStyle(capacity.element).gridRow).toBe("2");
      expect(getComputedStyle(status.element).gridColumn).toBe("2"); expect(getComputedStyle(status.element).gridRow).toBe("2");
      // Fine rules separate the service/model scopes from each other in row 2.
      // jsdom drops a var() shorthand's border, so the padding proves the divider applies.
      expect(getComputedStyle(capacity.get('[data-capacity-group="service"]').element).paddingLeft).toBe("0");
      expect(getComputedStyle(capacity.get('[data-capacity-group="model"]').element).paddingLeft).toBe("5px");
      expect(liveSource).toContain("border-left: 1px solid var(--border)");
      // Fit 1 drops tok/s for everyone; the hit rate and row-2 limit stay, and the
      // empty tok/s track collapses so its width returns to the main column.
      await width(600); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("1");
      expect(getComputedStyle(problem.get('[data-metric="hit"]').element).display).not.toBe("none");
      expect(getComputedStyle(problem.get('[data-metric="tps"]').element).display).toBe("none");
      expect(getComputedStyle(problem.get('[data-answer-metric="tps"]').element).display).toBe("none");
      expect(getComputedStyle(problem.element).gridTemplateColumns).toBe("20px minmax(0, 1fr) 0 minmax(48px, max-content)");
      expect(getComputedStyle(problem.get('[data-metric="hit"]').element).gridColumn).toBe("4"); expect(getComputedStyle(problem.get('[data-metric="hit"]').element).gridRow).toBe("1");
      expect(getComputedStyle(capacity.element).display).not.toBe("none"); expect(getComputedStyle(status.element).display).not.toBe("none");
      // The 450px minimum is fit 3: both row-2 slots keep their text and only ellipsize.
      await width(450); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("3");
      for (const element of [capacity, status]) {
        const style = getComputedStyle(element.element);
        expect(style.display).not.toBe("none"); expect(style.textOverflow).toBe("ellipsis"); expect(style.minWidth).toBe("0px");
        expect(style.flexGrow).toBe("0"); expect(style.flexShrink).toBe("1"); expect(style.flexBasis).toBe("auto");
      }
      expect(capacity.attributes("title")).toContain("RPM 12/60");
      // A below-minimum fit 5 keeps them too: the old rules hid both from fit 2 up.
      await width(360); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("5");
      expect(getComputedStyle(capacity.element).display).not.toBe("none"); expect(getComputedStyle(status.element).display).not.toBe("none");
      w.unmount();
    } finally { css.remove(); }
  });

  it("shows unknown hold state for sessions omitted by the truncated hold list", async () => {
    const snapshot = withCapacity([], []);
    const first = hold(snapshot, 0, "strong");
    const fills = Array.from({ length: 255 }, (_, i) => ({
      session_hash: (i + 100).toString(16).padStart(64, "0"), endpoint: "deepseek", provider: "a", model: "deepseek",
      strength: "weak" as const, expires_at: at(30_000),
    }));
    snapshot.capacity!.holds = [first, ...fills];
    snapshot.capacity!.holds_total = 300;
    const w = mountLive(snapshot);
    expect(w.get('[data-row-link="deepseek"][data-row-route="b|deepseek"] [data-hold="unknown"]').text()).toBe("保留未知");
    expect(w.get("[data-holds-truncated]").text()).toContain("共 300 条");
    expect(w.get("[data-holds-truncated]").text()).toContain("未知");
    w.unmount();
  });

  it("keeps the existing view untouched when a snapshot has no capacity block", () => {
    const w = mountLive(liveFixture());
    expect(w.find("[data-capacity]").exists()).toBe(false);
    expect(w.find("[data-capacity-trial]").exists()).toBe(false);
    expect(w.find("[data-hold]").exists()).toBe(false);
    w.unmount();
  });
});

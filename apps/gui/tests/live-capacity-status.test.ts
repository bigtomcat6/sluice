// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { nextTick } from "vue";
import type { Capacity, CapacityScope, Snapshot } from "../src/control/api/schema";
import { projectLive } from "../src/livepure";
import LiveRouting from "../src/pages/LiveRouting.vue";
import liveSource from "../src/pages/LiveRouting.vue?raw";
import { liveFixture, NOW, options } from "./live-fixture";

const at = (ms: number) => new Date(NOW + ms).toISOString();
// Hand-derived fixture: the service scope is below its concurrency limit, so
// the queue title must not claim saturation; the model scope owns its own pair.
const scope = (overrides: Partial<CapacityScope> = {}): CapacityScope => ({
  provider: "a", model: null,
  concurrency: { limit: 3, in_flight: 1, strong_holds: 1, weak_holds: 0 },
  rates: [{ unit: "requests", per: "minute", limit: 60, used: 12 }],
  waiting: 2, retry_at: at(5_000), ...overrides,
});
const modelScope = (overrides: Partial<CapacityScope> = {}): CapacityScope => ({
  provider: "a", model: "deepseek",
  concurrency: { limit: 2, in_flight: 1, strong_holds: 0, weak_holds: 1 },
  rates: [{ unit: "requests", per: "second", limit: 5, used: 0 }],
  waiting: 0, retry_at: null, ...overrides,
});
function withCapacity(scopes: CapacityScope[]): Snapshot {
  const snapshot = liveFixture();
  snapshot.capacity = { scopes, holds: [], holds_total: 0 } satisfies Capacity;
  return snapshot;
}
const target = (scopes: CapacityScope[]) => projectLive(withCapacity(scopes), options).allRoutes.find(route => route.key === "a|deepseek")!;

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
function applyCss() {
  const css = document.createElement("style");
  css.textContent = liveSource.match(/<style[^>]*>([\s\S]*?)<\/style>/)![1];
  document.head.append(css);
  return css;
}

describe("live request status projection", () => {
  it("keeps only concurrency limits and rate usage on the capacity view", () => {
    const route = target([scope(), modelScope()]), capacity = route.capacity!;
    expect(capacity.short).toBe("上限 3 · 模型 上限 2");
    expect(capacity.title).toContain("服务 A · 上限 3");
    expect(capacity.title).toContain("模型 deepseek · 上限 2");
    expect(capacity.groups.map(group => group.key)).toEqual(["service", "model"]);
    expect(capacity.groups.map(group => group.parts.map(part => part.kind))).toEqual([["cap"], ["model", "cap"]]);
    expect(capacity.groups.map(group => group.parts.filter(part => part.text).map(part => part.text))).toEqual([["3"], ["2"]]);
    expect(capacity.groups.map(group => group.parts.map(part => part.icon))).toEqual([["arrow-bar-to-up"], ["box", "arrow-bar-to-up"]]);
    // Fragment titles keep the existing units and scope names.
    expect(capacity.groups[0]!.parts[0]!.title).toBe("服务 A · 上限 3 个并发名额");
    expect(capacity.groups[1]!.parts[0]!.title).toBe("模型 deepseek");
    expect(capacity.groups[1]!.parts[1]!.title).toBe("服务 A · 模型 deepseek · 上限 2 个并发名额");
    expect(capacity.groups.some(group => group.key === "queue" || group.key === "retry")).toBe(false);
  });

  it("puts observed requests first and keeps reserve, queue and refill in the status view", () => {
    const route = target([scope(), modelScope()]), status = route.capacityStatus!;
    expect(status.short).toBe("空闲 · 保留 1 · 模型 保留 1 · 排队 2 · 预计最早约 5 秒后有额度");
    expect(status.title).toContain("服务 A · 模型 deepseek · 当前没有在途请求");
    expect(status.title).toContain("服务 A · 保留 1");
    expect(status.title).toContain("模型 deepseek · 保留 1");
    expect(status.title).toContain("排队 2");
    expect(status.title).toContain("不是这个请求的预计等待");
    expect(status.groups.map(group => group.key)).toEqual(["request", "service", "model", "queue", "retry"]);
    expect(status.groups.map(group => group.parts.map(part => part.kind))).toEqual([["idle"], ["reserve"], ["model", "reserve"], ["queue"], ["retry"]]);
    expect(status.groups.map(group => group.parts.filter(part => part.text).map(part => part.text))).toEqual([["空闲"], ["1"], ["1"], ["2"], ["5 秒"]]);
    expect(status.groups.map(group => group.parts.map(part => part.icon))).toEqual([
      [null], ["player-pause"], ["box", "player-pause"], ["hourglass"], ["clock"],
    ]);
    expect(status.groups[0]!.parts[0]!.title).toBe("服务 A · 模型 deepseek · 当前没有在途请求");
    expect(status.groups[1]!.parts[0]!.title).toBe("服务 A · 保留 1 个并发名额");
    expect(status.groups[2]!.parts[0]!.title).toBe("模型 deepseek");
    expect(status.groups[2]!.parts[1]!.title).toBe("服务 A · 模型 deepseek · 保留 1 个并发名额");
    expect(status.groups[3]!.parts[0]).toEqual({ kind: "queue", icon: "hourglass", text: "2", title: "服务 A · 排队 2 个请求" });
    expect(status.groups[4]!.parts[0]!.title).toContain("预计最早约 5 秒后有额度");
    // No limit and no capacity occupancy ever ride the status view.
    expect(status.groups.some(group => group.parts.some(part => part.kind === "cap" || part.kind === "rates" || part.kind === "running"))).toBe(false);
  });

  it("keeps rate-only scopes and their model box on the limit view", () => {
    const route = target([
      scope({ concurrency: null, rates: [{ unit: "requests", per: "minute", limit: 60, used: 12 }], waiting: 0, retry_at: null }),
      modelScope({ concurrency: null, rates: [{ unit: "requests", per: "second", limit: 5, used: 0 }], waiting: 0 }),
    ]);
    expect(route.capacity!.short).toBe("RPM 12/60 · 模型 RPS 0/5");
    expect(route.capacity!.groups.map(group => group.parts.map(part => part.kind))).toEqual([["rates"], ["model", "rates"]]);
    expect(route.capacity!.groups[0]!.parts[0]!.title).toBe("服务 A · RPM 12/60");
    expect(route.capacity!.groups[1]!.parts[0]!.title).toBe("模型 deepseek");
    expect(route.capacity!.groups[1]!.parts[1]!.title).toBe("服务 A · 模型 deepseek · RPS 0/5");
    expect(route.capacityStatus).toBeNull();
  });

  it("keeps the queue without a clock placeholder and names only proven saturation", () => {
    const route = target([scope({ waiting: 3, retry_at: null })]);
    expect(route.capacity!.groups.map(group => group.key)).toEqual(["service"]);
    const status = route.capacityStatus!;
    expect(status.groups.map(group => group.key)).toEqual(["request", "service", "queue"]);
    expect(status.short).toBe("空闲 · 保留 1 · 排队 3");
    expect(status.groups.find(group => group.key === "retry")).toBeUndefined();
    expect(status.groups.find(group => group.key === "queue")!.parts[0]).toEqual({
      kind: "queue", icon: "hourglass", text: "3", title: "服务 A · 排队 3 个请求",
    });
    expect(status.title).not.toContain("预计时间未知");
    expect(status.short).not.toContain("预计");

    const saturated = target([scope({ concurrency: { limit: 2, in_flight: 1, strong_holds: 1, weak_holds: 0 }, waiting: 3, retry_at: null })]).capacityStatus!;
    expect(saturated.groups.find(group => group.key === "queue")!.parts[0]!.title).toBe("服务 A · 排队 3 个请求 · 等待并发位释放");
    expect(saturated.title).toContain("等待并发位释放");
    const notSaturated = target([scope({ concurrency: { limit: 3, in_flight: 1, strong_holds: 1, weak_holds: 1 }, waiting: 3, retry_at: null })]).capacityStatus!;
    expect(notSaturated.groups.find(group => group.key === "queue")!.parts[0]!.title).toBe("服务 A · 排队 3 个请求");
    expect(notSaturated.title).not.toContain("等待并发位释放");
  });

  it("omits each view independently when its content is absent", () => {
    // Limits but no request-time values: the status view is absent, not empty.
    const limits = target([scope({ concurrency: null, rates: [{ unit: "requests", per: "minute", limit: 60, used: 12 }], waiting: 0, retry_at: null })]);
    expect(limits.capacity).not.toBeNull();
    expect(limits.capacityStatus).toBeNull();
    // Request-time values but no limits: the capacity view is absent, not empty.
    const timeOnly = target([scope({ concurrency: null, rates: [], waiting: 2, retry_at: at(5_000) })]);
    expect(timeOnly.capacity).toBeNull();
    expect(timeOnly.capacityStatus!.groups.map(group => group.key)).toEqual(["request", "queue", "retry"]);
    expect(timeOnly.capacityStatus!.short).toBe("空闲 · 排队 2 · 预计最早约 5 秒后有额度");
    expect(timeOnly.capacityStatus!.title).toContain("服务 A · 模型 deepseek · 当前没有在途请求");
    expect(timeOnly.capacityStatus!.title).toContain("服务 A · 排队 2");
    // A valid refill countdown is request-time data even with no queue.
    const refillOnly = target([scope({ concurrency: null, rates: [], waiting: 0, retry_at: at(5_000) })]);
    expect(refillOnly.capacity).toBeNull();
    expect(refillOnly.capacityStatus!.groups.map(group => group.key)).toEqual(["request", "retry"]);
    expect(refillOnly.capacityStatus!.title).toContain("服务 A · 模型 deepseek · 当前没有在途请求");
    expect(refillOnly.capacityStatus!.title).toContain("不是这个请求的预计等待");
    const none = target([]);
    expect(none.capacity).toBeNull();
    expect(none.capacityStatus).toBeNull();
  });
});

describe("live request status rendering", () => {
  it("puts one status pill beside the model pill on row 1 and only limits on row 2", async () => {
    const css = applyCss();
    try {
      const w = mountLive(withCapacity([scope(), modelScope()])); await width(1000);
      const route = w.get('[data-route="a|deepseek"]'), line = route.get(".live-model-line");
      const model = line.get(".live-model"), status = line.get("[data-capacity-status]"), capacity = route.get("[data-capacity]");
      // The model pill and one status pill are adjacent in the same row-1 cell.
      expect(line.element.children).toHaveLength(2);
      expect(line.element.firstElementChild).toBe(model.element);
      expect(model.element.nextElementSibling).toBe(status.element);
      expect(getComputedStyle(line.element).gridColumn).toBe("2");
      expect(getComputedStyle(line.element).gridRow).toBe("1");
      expect(getComputedStyle(capacity.element).gridColumn).toBe("2");
      expect(getComputedStyle(capacity.element).gridRow).toBe("2");
      // Request-time values are in the status pill; the limit never is.
      expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "service", "model", "queue", "retry"]);
      expect(status.find('[data-status-part="cap"]').exists()).toBe(false);
      expect(status.find('[data-status-part="idle"]').exists()).toBe(true);
      expect(status.find('[data-status-part="running"]').exists()).toBe(false);
      expect(status.find('[data-status-part="reserve"]').text()).toBe("1");
      expect(status.find('[data-status-group="queue"] [data-status-part="queue"]').text()).toBe("2");
      expect(status.find('[data-status-group="retry"] [data-status-part="retry"]').text()).toBe("5 秒");
      expect(status.find("svg").exists()).toBe(true);
      // Only the limit stays in the row-2 pill, with its arrows and units.
      expect(capacity.findAll("[data-capacity-group]").map(group => group.attributes("data-capacity-group"))).toEqual(["service", "model"]);
      expect(capacity.get('[data-capacity-part="cap"]').text()).toBe("3");
      expect(capacity.find('[data-capacity-part="running"]').exists()).toBe(false);
      expect(capacity.find('[data-capacity-part="reserve"]').exists()).toBe(false);
      expect(capacity.findAll("svg")).toHaveLength(3);
      // Hover and accessibility summaries keep the split readings.
      expect(status.attributes("role")).toBe("group");
      expect(status.attributes("title")).toContain("排队 2");
      expect(status.attributes("title")).toContain("不是这个请求的预计等待");
      expect(status.attributes("aria-label")).toBe(status.attributes("title"));
      expect(capacity.attributes("title")).toContain("上限 3");
      expect(capacity.attributes("aria-label")).toBe(capacity.attributes("title"));
      expect(route.attributes("title")).toContain("排队 2");
      expect(route.attributes("title")).toContain("上限 3");
      expect(route.attributes("aria-label")).toBe(route.attributes("title"));
      w.unmount();
    } finally { css.remove(); }
  });

  it("falls back to the request status beside the model and keeps no empty row-2 limit pill", async () => {
    const css = applyCss();
    try {
      const limitsOnly = mountLive(withCapacity([
        scope({ concurrency: null, rates: [{ unit: "requests", per: "minute", limit: 60, used: 12 }], waiting: 0, retry_at: null }),
      ])); await width(1000);
      const limitsRoute = limitsOnly.get('[data-route="a|deepseek"]');
      // A rate-only scope has no request-time capacity value; the model line
      // still carries the observed request status instead of an empty pill.
      expect(limitsRoute.get(".live-model-line").element.children).toHaveLength(2);
      expect(limitsRoute.get("[data-capacity-status]").findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request"]);
      expect(limitsRoute.get('[data-status-part="idle"]').text()).toBe("空闲");
      expect(limitsRoute.find("[data-capacity]").exists()).toBe(true);
      limitsOnly.unmount();

      const timeOnly = mountLive(withCapacity([scope({ concurrency: null, rates: [], waiting: 2, retry_at: null })])); await width(1000);
      const timeRoute = timeOnly.get('[data-route="a|deepseek"]'), status = timeRoute.get("[data-capacity-status]");
      expect(timeRoute.find("[data-capacity]").exists()).toBe(false);
      expect(status.findAll("[data-status-group]").map(group => group.attributes("data-status-group"))).toEqual(["request", "queue"]);
      expect(status.text()).not.toContain("?");
      expect(status.attributes("title")).toBe("服务 A · 模型 deepseek · 当前没有在途请求；服务 A · 排队 2 个请求");
      timeOnly.unmount();
    } finally { css.remove(); }
  });

  it("lets a long model name truncate while the status pill stays attached and legible", async () => {
    const css = applyCss();
    try {
      const snapshot = withCapacity([scope()]);
      const w = mount(LiveRouting, {
        attachTo: document.body,
        props: { snapshot, connected: true, models: [{ id: "deepseek", name: "DeepSeek V4 Pro Extended Long Model Alias" } as never] },
      });
      try {
        await width(1000);
        const route = w.get('[data-route="a|deepseek"]'), line = route.get(".live-model-line");
        const model = line.get(".live-model"), name = model.get(".live-model-name"), status = line.get("[data-capacity-status]");
        expect(name.text()).toBe("V4 Pro Extended Long Model Alias");
        // The truncated span itself keeps the full model name in its labels.
        expect(name.attributes("title")).toBe("V4 Pro Extended Long Model Alias");
        expect(name.attributes("aria-label")).toBe("V4 Pro Extended Long Model Alias");
        expect(getComputedStyle(name.element).minWidth).toBe("0px");
        expect(getComputedStyle(name.element).overflow).toBe("hidden");
        expect(getComputedStyle(name.element).textOverflow).toBe("ellipsis");
        expect(getComputedStyle(name.element).flexShrink).toBe("1");
        expect(getComputedStyle(status.element).flexShrink).toBe("0");
        expect(getComputedStyle(status.element).whiteSpace).toBe("nowrap");
        expect(status.element.previousElementSibling).toBe(model.element);
        expect(model.element.nextElementSibling).toBe(status.element);
        // Narrowing hides row-1 speed metrics before ever detaching or hiding the status.
        await width(450); expect(w.get("[data-live-stage]").attributes("data-fit")).toBe("3");
        expect(getComputedStyle(status.element).display).not.toBe("none");
        expect(getComputedStyle(line.element).display).toBe("inline-flex");
        expect(status.attributes("title")).toContain("预计最早约 5 秒后有额度");
        expect(status.attributes("aria-label")).toBe(status.attributes("title"));
      } finally { w.unmount(); }
    } finally { css.remove(); }
  });
});

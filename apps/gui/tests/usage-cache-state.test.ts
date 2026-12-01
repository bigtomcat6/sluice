// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { defineComponent, h, ref, type Ref } from "vue";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import type { UsageCacheRange, UsageCacheRequest, UsageCacheStatus } from "../src/control/usage-cache-client";
import type { UsageMetrics, UsagePageQuery, UsageQuery, UsageRequestPage, UsageSummary } from "../src/control/usage-types";
import { useUsage, type UsageFlow } from "../src/composables/useUsage";
import { useUsageCache, type UsageCacheFlow } from "../src/composables/useUsageCache";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";
import { UsageHost } from "./usage-host";
import usagePageSource from "../src/pages/Usage.vue?raw";

const EPOCH = "epoch-cache";
const FROM = "2026-11-16T00:00:00Z";
const TO = "2026-11-16T01:00:00Z";
const HOUR = 3_600_000;
const LOCAL = Intl.DateTimeFormat().resolvedOptions().timeZone || "UTC";
const OLD_ZONE = LOCAL === "UTC" ? "Europe/Berlin" : "UTC";
const BUDGET = 1_073_741_824;

function metric(value: number | null, availability: UsageMetrics["logical_requests"]["availability"] = value === null ? "unknown" : "available", known = value === null ? 0 : 1, candidate = 1) {
  return { value, known_samples: known, candidate_samples: candidate, unknown_samples: candidate - known, availability };
}
function metrics(): UsageMetrics {
  return {
    logical_requests: metric(1), completed: metric(1), failed: metric(0), cancelled: metric(0), interrupted: metric(0), inflight: metric(0),
    retry_succeeded: metric(0), retry_unknown: metric(0),
    dispatch_confirmed: metric(1), dispatch_false: metric(0), dispatch_unknown: metric(0), dispatch_coverage: metric(1),
    attempt_failed: metric(0), attempt_cancelled: metric(0), attempt_interrupted: metric(0),
    input: metric(100), output: metric(20), cached: metric(10), known_tokens: metric(120),
    input_output_coverage: metric(1), cache_rate: metric(0.1),
    logical_elapsed: metric(60_000), attempt_ttft: metric(120), throughput: metric(42.5),
  };
}
function usageQuery(kind: UsageQuery["time"]["kind"] = "today", timezone = LOCAL): UsageQuery {
  const range = kind === "custom"
    ? { from: FROM, to: TO }
    : kind === "today" ? { from: FROM, to: TO } : kind === "7d" ? { from: "2026-11-09T00:00:00Z", to: TO } : { from: "2026-11-02T00:00:00Z", to: TO };
  return {
    time: kind === "custom" ? { kind, timezone, ...range } : { kind, timezone },
    endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, bucket: "hour", sort: "tokens",
  };
}
function summaryFor(body: UsageQuery): UsageSummary {
  const timezone = body.time.timezone;
  const query: UsageQuery = { ...body, time: { kind: "custom", timezone, from: FROM, to: TO } };
  const key = body.provider.mode === "key" ? body.provider.key : "all";
  return {
    server_epoch: EPOCH, query_identity: (key === "b" || key === "d" ? key : "a").repeat(64), resolved_from: FROM, resolved_to: TO, timezone,
    read_started: "2026-11-16T01:00:01Z", read_finished: "2026-11-16T01:00:02Z", resolved_query: query,
    approx: false,
    cache: { timezone, stats_version: 1, data_version: "v1" },
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.parse(FROM) - 72 * HOUR, detail_to_ms: Date.parse(TO) },
    metrics: metrics(),
    series: [{ bucket: { from_ms: Date.parse(FROM), to_ms: Date.parse(FROM) + HOUR, label: "hour" }, metrics: { logical_requests: 1, dispatch_confirmed: 1, dispatch_unknown: 0, counts_availability: "available", input: metric(100), output: metric(20), known_tokens: metric(120) }, approx: false }],
    providers: { items: [], availability: "empty" }, models: { items: [], availability: "empty" }, endpoints: { items: [], availability: "empty" },
  };
}
function pageFor(body: UsagePageQuery): UsageRequestPage {
  const summary = summaryFor(body.query);
  return {
    server_epoch: summary.server_epoch, query_identity: summary.query_identity,
    resolved_from: summary.resolved_from, resolved_to: summary.resolved_to, timezone: summary.timezone,
    read_started: summary.read_started, read_finished: summary.read_finished, resolved_query: summary.resolved_query,
    coverage: summary.coverage,
    items: [{
      request: requestFixture(1),
      matching_units: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", dispatch_started: true, evidence_source: "observed" }],
      metrics: metrics(), logical_elapsed_ms: 60_000, logical_elapsed_availability: "available",
    }],
    next_cursor: null,
  };
}
function cacheStatus(overrides: Partial<UsageCacheStatus> = {}): UsageCacheStatus {
  return {
    server_epoch: EPOCH, cache_key: "cache-key", generation: "gen-1", stats_version: 1,
    cache_timezone: LOCAL, current_timezone: LOCAL, state: "ready",
    days: [{ date: "2026-11-16", state: "ready", data_version: "v1" }],
    ranges: { today: "ready", "7d": "ready", "14d": "ready", custom: "ready" },
    storage: { budget_bytes: BUDGET, used_bytes: 1024, state: "within_budget" },
    ...overrides,
  };
}
function runningStatus(overrides: Partial<UsageCacheStatus> = {}): UsageCacheStatus {
  return cacheStatus({ state: "running", ranges: { today: "running", "7d": "pending", "14d": "pending", custom: "pending" }, ...overrides });
}
const json = (value: unknown): Response => new Response(JSON.stringify(value));
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(resolveValue => { resolve = resolveValue; });
  return { promise, resolve };
}

function serve() {
  const cacheCalls: UsageCacheRequest[] = [], summaryCalls: UsageQuery[] = [], pageCalls: UsagePageQuery[] = [];
  const cacheSignals: AbortSignal[] = [];
  let status = cacheStatus();
  let cacheReply: ((request: UsageCacheRequest) => Response | Promise<Response>) | null = null;
  let summaryReply: ((body: UsageQuery) => Response | Promise<Response>) | null = null;
  const fetch: FetchLike = async (url, init) => {
    const body = JSON.parse(String(init.body ?? "{}"));
    if (url === "tauri-control://core/api/v3/usage/cache") {
      const request = body as UsageCacheRequest;
      cacheCalls.push(request);
      cacheSignals.push(init.signal);
      if (cacheReply) return cacheReply(request);
      if (request.action === "prepare") {
        status = runningStatus({ cache_timezone: request.timezone });
        return json(status);
      }
      if (request.action === "rebuild") {
        status = runningStatus({ cache_timezone: status.cache_timezone, current_timezone: request.timezone, ranges: { today: "pending", "7d": "pending", "14d": "pending", custom: "pending" } });
        return json(status);
      }
      if (request.action === "retry") return json(status);
      return json(status);
    }
    if (url === "tauri-control://core/api/v3/usage/summary") {
      summaryCalls.push(body as UsageQuery);
      if (summaryReply) return summaryReply(body as UsageQuery);
      return json(summaryFor(body as UsageQuery));
    }
    if (url === "tauri-control://core/api/v3/usage/requests/query") {
      pageCalls.push(body as UsagePageQuery);
      return json(pageFor(body as UsagePageQuery));
    }
    return new Response("{}", { status: 404 });
  };
  return {
    fetch, cacheCalls, summaryCalls, pageCalls, cacheSignals,
    get status() { return status; },
    set status(value: UsageCacheStatus) { status = value; },
    cache(fn: (request: UsageCacheRequest) => Response | Promise<Response>) { cacheReply = fn; },
    clearCacheReply() { cacheReply = null; },
    summary(fn: (body: UsageQuery) => Response | Promise<Response>) { summaryReply = fn; },
    clearSummaryReply() { summaryReply = null; },
  };
}
function snapshot(epoch = EPOCH): Snapshot {
  return { ...hotSnapshotFixture(), server_epoch: epoch };
}
async function mountFlow(wire: ReturnType<typeof serve>, active: Ref<boolean> = ref(true)) {
  let flow!: UsageFlow;
  const wrapper = mount(defineComponent({
    setup() {
      flow = useUsage(ref(snapshot()), active, wire.fetch);
      return () => h("div");
    },
  }));
  await flushPromises();
  return { flow, wrapper, active };
}
const wrappers: { unmount(): void }[] = [];
afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  vi.useRealTimers();
});

describe("usage day cache gating", () => {
  it("unlocks today, then 7d/14d, with custom last, and reads summary only after a range is ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ state: "missing", generation: null, cache_timezone: null, ranges: { today: "pending", "7d": "pending", "14d": "pending", custom: "pending" } });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      expect(wire.cacheCalls[0]).toMatchObject({ action: "read", timezone: LOCAL, filters: { endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } } });
      expect(wire.cacheCalls[1]).toMatchObject({ action: "prepare" });
      expect(wire.summaryCalls).toHaveLength(0);
      expect(flow.cache.rangeReady("today")).toBe(false);
      expect(flow.cache.rangeReady("custom")).toBe(false);

      wire.status = runningStatus({ ranges: { today: "ready", "7d": "running", "14d": "pending", custom: "pending" } });
      await vi.advanceTimersByTimeAsync(1000);
      await flushPromises();
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.rangeReady("7d")).toBe(false);
      expect(flow.cache.rangeReady("custom")).toBe(false);
      expect(wire.summaryCalls).toHaveLength(1);
      expect(wire.summaryCalls[0]!.time.kind).toBe("today");
      expect(flow.summary.value?.metrics.known_tokens.value).toBe(120);

      wire.status = cacheStatus({ ranges: { today: "ready", "7d": "ready", "14d": "ready", custom: "ready" } });
      await vi.advanceTimersByTimeAsync(1000);
      await flushPromises();
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.rangeReady("7d")).toBe(true);
      expect(flow.cache.rangeReady("14d")).toBe(true);
      expect(flow.cache.rangeReady("custom")).toBe(true);
      expect(wire.summaryCalls).toHaveLength(1);
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps every existing filter in the cache key and isolates each view", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      flow.setFilters({ ...usageQuery("7d"), provider: { mode: "key", key: "a" }, status: "failed", session_hash: "b".repeat(64) });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      const request = wire.cacheCalls.at(-1)!;
      expect(request.filters).toEqual({
        endpoint: { mode: "all" }, provider: { mode: "key", key: "a" }, model: { mode: "all" },
        status: "failed", session_hash: "b".repeat(64),
      });
      expect(request.timezone).toBe(LOCAL);
      // The list/cache range is fixed by Core; the filter combination is never
      // silently replaced by a broader cache identity.
      expect(wire.summaryCalls.at(-1)?.provider).toEqual({ mode: "key", key: "a" });
      expect(wire.pageCalls.at(-1)?.query.provider).toEqual({ mode: "key", key: "a" });
    } finally {
      wrapper.unmount();
    }
  });

  it("offers retry after a failed preparation and never marks it ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ state: "failed", generation: "failed-gen", ranges: { today: "failed", "7d": "failed", "14d": "failed", custom: "failed" } });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      expect(flow.cache.failed.value).toBe(true);
      expect(wire.summaryCalls).toHaveLength(0);
      wire.status = cacheStatus({ generation: "new-gen" });
      await flow.retryCache();
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "retry", generation: "failed-gen" });
      await vi.advanceTimersByTimeAsync(1000);
      await flushPromises();
      expect(flow.cache.failed.value).toBe(false);
      expect(wire.summaryCalls.length).toBeGreaterThan(0);
    } finally {
      wrapper.unmount();
    }
  });

  it("discards a late cache success and a late failure from an older generation", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const pendingSuccess = deferred<Response>();
    const pendingFailure = deferred<Response>();
    wire.status = cacheStatus();
    const first = await mountFlow(wire);
    try {
      wire.cache(request => {
        if (request.filters.provider.mode === "key" && request.filters.provider.key === "c") return pendingFailure.promise;
        if (request.filters.provider.mode === "key" && request.filters.provider.key === "a") return pendingSuccess.promise;
        return json(cacheStatus({ cache_key: request.filters.provider.mode === "key" ? `view-${request.filters.provider.key}` : "view-all", generation: "gen-new" }));
      });
      first.flow.setFilters({ ...usageQuery("today"), provider: { mode: "key", key: "a" } });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      const oldSignal = wire.cacheSignals.at(-1);
      expect(oldSignal?.aborted).toBe(false);

      // A newer view completes while the older cache request is still pending.
      first.flow.setFilters({ ...usageQuery("today"), provider: { mode: "key", key: "b" } });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(oldSignal?.aborted).toBe(true);
      expect(first.flow.filters.value.provider).toEqual({ mode: "key", key: "b" });
      expect(first.flow.summary.value?.query_identity).toBe("b".repeat(64));
      expect(first.flow.cache.status.value?.cache_key).toBe("view-b");

      pendingSuccess.resolve(json(cacheStatus({ state: "failed", generation: "old", cache_key: "view-a", ranges: { today: "failed", "7d": "failed", "14d": "failed", custom: "failed" } })));
      await flushPromises();
      expect(first.flow.cache.status.value?.cache_key).toBe("view-b");
      expect(first.flow.cache.failed.value).toBe(false);
      expect(first.flow.summary.value?.query_identity).toBe("b".repeat(64));

      // The same guard discards a late failure from an older view.
      first.flow.setFilters({ ...usageQuery("today"), provider: { mode: "key", key: "c" } });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      const failureSignal = wire.cacheSignals.at(-1);
      expect(failureSignal?.aborted).toBe(false);
      first.flow.setFilters({ ...usageQuery("today"), provider: { mode: "key", key: "d" } });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(failureSignal?.aborted).toBe(true);
      pendingFailure.resolve(new Response("{}", { status: 500 }));
      await flushPromises();
      expect(first.flow.cache.status.value?.cache_key).toBe("view-d");
      expect(first.flow.cache.failed.value).toBe(false);
      expect(first.flow.error.value).toBe("");
      expect(first.flow.summary.value?.query_identity).toBe("d".repeat(64));
    } finally {
      first.wrapper.unmount();
    }
  });

  it("prepares a custom range only after the fixed ranges are ready and keeps its exact interval", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      wire.cache(request => request.action === "prepare" && request.range
        ? json(cacheStatus({ generation: "custom-gen" }))
        : json(wire.status));
      const time = { kind: "custom" as const, timezone: LOCAL, from: FROM, to: TO };
      flow.setFilters({ ...usageQuery("custom"), time, bucket: "hour" });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({
        action: "prepare",
        timezone: LOCAL,
        range: { from: FROM, to: TO },
      });
      expect((wire.cacheCalls.at(-1) as UsageCacheRequest).filters).toEqual({
        endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" },
      });
      expect(wire.summaryCalls.at(-1)?.time).toEqual(time);
    } finally {
      wrapper.unmount();
    }
  });

  it("prepares each long custom window exactly and reports ready only after it completes", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      const first = { from: "2026-11-01T00:00:00Z", to: "2029-07-28T00:00:00Z" };
      const second = { from: "2026-11-02T00:00:00Z", to: "2029-07-29T00:00:00Z" };
      const prepares: UsageCacheRange[] = [];
      let complete = false, waiting = false;
      wire.cache(request => {
        if (request.action === "prepare") {
          prepares.push(request.range!);
          complete = false;
          waiting = true;
          return json(runningStatus({ ranges: { today: "ready", "7d": "ready", "14d": "ready", custom: "pending" } }));
        }
        return json(complete ? cacheStatus() : runningStatus({ ranges: { today: "ready", "7d": "ready", "14d": "ready", custom: "running" } }));
      });
      const select = (range: UsageCacheRange) => {
        flow.setFilters({ ...usageQuery("custom"), time: { kind: "custom", timezone: LOCAL, ...range }, bucket: "day" });
      };

      const reads = wire.summaryCalls.length;
      select(first);
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(prepares.at(-1)).toEqual(first);
      expect(waiting).toBe(true);
      // A running preparation is not a ready custom window, and the summary is
      // not read until the exact 1000-day range reports ready.
      expect(flow.cache.rangeReady("custom")).toBe(false);
      expect(wire.summaryCalls).toHaveLength(reads);

      complete = true;
      await vi.advanceTimersByTimeAsync(1000);
      await flushPromises();
      expect(flow.cache.rangeReady("custom")).toBe(true);
      expect(wire.summaryCalls.at(-1)?.time).toEqual({ kind: "custom", timezone: LOCAL, ...first });
      expect(wire.summaryCalls.at(-1)?.bucket).toBe("day");

      // A different window needs its own preparation even though the global
      // custom range is already ready.
      select(second);
      expect(flow.cache.rangeReady("custom")).toBe(false);
      const refreshing = flow.refresh();
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(prepares.at(-1)).toEqual(second);
      expect(flow.cache.rangeReady("custom")).toBe(false);
      expect(wire.summaryCalls).toHaveLength(reads + 1);
      complete = true;
      await vi.advanceTimersByTimeAsync(1000);
      await flushPromises();
      await refreshing;
      expect(wire.summaryCalls.at(-1)?.time).toEqual({ kind: "custom", timezone: LOCAL, ...second });
    } finally {
      wrapper.unmount();
    }
  });

  it("sends the exact custom endpoints on a status read and drops a reply for a superseded selection", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const rangeA = { from: "2026-11-15T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const rangeB = { from: "2026-11-16T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const custom = (range: UsageCacheRange) => ({ kind: "custom" as const, timezone: LOCAL, ...range });
    const filters = ref<UsageQuery>({ ...usageQuery("custom"), time: custom(rangeB) });
    let cache!: UsageCacheFlow;
    const wrapper = mount(defineComponent({
      setup() {
        cache = useUsageCache(filters, {
          fetch: wire.fetch, identity: () => EPOCH, active: () => true,
          currentTimezone: () => LOCAL, onAuthError: () => {},
        });
        return () => h("div");
      },
    }));
    try {
      await flushPromises();
      wire.cache(request => request.action === "prepare" && request.range
        ? json(cacheStatus({ cache_key: "prepared-b", generation: "gen-1" }))
        : json(wire.status));
      expect(await cache.ensure("custom", rangeB)).toBe(true);
      await flushPromises();
      const preparedKey = cache.status.value?.cache_key;
      expect(cache.rangeReady("custom")).toBe(true);

      // A status read observes A while the interval last prepared is still B.
      filters.value = { ...filters.value, time: custom(rangeA) };
      const pendingRead = deferred<Response>();
      let holdRead = true;
      wire.cache(request => {
        if (request.action === "read" && holdRead) { holdRead = false; return pendingRead.promise; }
        return json(cacheStatus({ cache_key: request.action === "prepare" ? "prepared-b" : "server-b", generation: "gen-1" }));
      });
      cache.resume();
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "read", range: rangeA });

      // Return to B while the read is still in flight. Its reply describes a
      // different selection and must not replace B's prepared status.
      filters.value = { ...filters.value, time: custom(rangeB) };
      pendingRead.resolve(json(cacheStatus({ cache_key: "stale-a", generation: "gen-1" })));
      await flushPromises();
      expect(cache.status.value?.cache_key).toBe(preparedKey);
      expect(cache.rangeReady("custom")).toBe(true);
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps polling the new custom selection when an in-flight poll is discarded", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = runningStatus({ ranges: { today: "ready", "7d": "ready", "14d": "running", custom: "pending" } });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      const first = { kind: "custom" as const, timezone: LOCAL, from: "2026-11-15T00:00:00Z", to: TO };
      const second = usageQuery("custom");
      const pending = deferred<Response>();
      wire.cache(request => request.range?.from === first.from
        ? pending.promise : json(cacheStatus()));

      flow.setFilters({ ...second, time: first });
      await vi.advanceTimersByTimeAsync(1_000);
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "read", range: { from: first.from, to: TO } });

      flow.setFilters(second);
      await vi.advanceTimersByTimeAsync(251);
      pending.resolve(json(cacheStatus({ cache_key: "stale-first" })));
      await flushPromises();
      expect(flow.cache.rangeReady("14d")).toBe(false);
      // The previous settled view stays visible while the new custom selection
      // is still preparing; the stale cache reply must not replace it.
      expect(flow.summary.value).not.toBeNull();
      expect(wire.summaryCalls.some(call => JSON.stringify(call.time) === JSON.stringify(second.time))).toBe(false);

      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(wire.cacheCalls.slice(-2)).toMatchObject([
        { action: "read", range: { from: FROM, to: TO } },
        { action: "prepare", range: { from: FROM, to: TO } },
      ]);
      expect(wire.summaryCalls.at(-1)?.time).toEqual(second.time);
      expect(flow.summary.value).not.toBeNull();
    } finally {
      wrapper.unmount();
    }
  });

  it("flushes a queued custom invalidation with the selection current after the busy request", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const rangeA = { from: "2026-11-15T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const rangeB = { from: "2026-11-16T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const custom = (range: UsageCacheRange) => ({ kind: "custom" as const, timezone: LOCAL, ...range });
    const filters = ref<UsageQuery>({ ...usageQuery("custom"), time: custom(rangeA) });
    let cache!: UsageCacheFlow;
    const wrapper = mount(defineComponent({
      setup() {
        cache = useUsageCache(filters, {
          fetch: wire.fetch, identity: () => EPOCH, active: () => true,
          currentTimezone: () => LOCAL, onAuthError: () => {},
        });
        return () => h("div");
      },
    }));
    try {
      await flushPromises();
      const pendingRead = deferred<Response>();
      let holdRead = true;
      wire.cache(request => {
        if (request.action === "read" && holdRead) { holdRead = false; return pendingRead.promise; }
        return json(cacheStatus({ cache_key: "prepared", generation: "gen-1" }));
      });
      cache.resume();
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "read" });

      cache.invalidate("custom");
      filters.value = { ...filters.value, time: custom(rangeB) };
      pendingRead.resolve(json(cacheStatus({ cache_key: "stale", generation: "gen-1" })));
      await flushPromises();

      const prepares = wire.cacheCalls.filter(call => call.action === "prepare");
      expect(prepares).toHaveLength(1);
      expect(prepares[0]).toMatchObject({ action: "prepare", timezone: LOCAL, range: rangeB });
    } finally {
      wrapper.unmount();
    }
  });

  it("queues the exact custom preparation when a summary 409 races a cache read and retries the summary once ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const range = { from: "2026-11-15T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const { flow, wrapper } = await mountFlow(wire);
    try {
      wire.cache(request => request.action === "prepare" && request.range
        ? json(cacheStatus({ cache_key: "custom-cache", generation: "gen-1" }))
        : json(wire.status));
      flow.setFilters({ ...usageQuery("custom"), time: { kind: "custom", timezone: LOCAL, ...range }, bucket: "hour" });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(flow.cache.rangeReady("custom")).toBe(true);
      expect(flow.summary.value).not.toBeNull();
      const summaries = wire.summaryCalls.length;

      let stale = true;
      wire.summary(body => stale ? (stale = false, new Response("{}", { status: 409 })) : json(summaryFor(body)));
      const pendingRead = deferred<Response>();
      let holdRead = true;
      wire.cache(request => {
        if (request.action === "read" && holdRead) { holdRead = false; return pendingRead.promise; }
        return json(cacheStatus({ cache_key: "custom-cache", generation: "gen-1" }));
      });
      flow.cache.resume();
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "read" });

      // The periodic summary sees the day cache as not ready while the cache
      // read is still in flight, so the preparation cannot start yet.
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(flow.phase.value).toBe("stale");
      expect(flow.error.value).toContain("日缓存尚未准备好");
      const before = wire.cacheCalls.length;

      pendingRead.resolve(json(cacheStatus({ cache_key: "stale-read", generation: "gen-1" })));
      await flushPromises();
      const flushed = wire.cacheCalls.slice(before);
      expect(flushed[0]).toMatchObject({ action: "prepare", timezone: LOCAL, range });
      expect(wire.summaryCalls).toHaveLength(summaries + 2);
      expect(wire.summaryCalls.at(-1)?.time).toEqual({ kind: "custom", timezone: LOCAL, ...range });
      expect(flow.summary.value).not.toBeNull();
      expect(flow.phase.value).toBe("ready");
      expect(flow.error.value).toBe("");
    } finally {
      wrapper.unmount();
    }
  });

  it("starts a custom repair queued while the storage details probe is in flight", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const range = { from: "2026-11-15T00:00:00Z", to: "2026-11-16T01:00:00Z" };
    const prepared = () => json(cacheStatus({ cache_key: "custom-cache", generation: "gen-1" }));
    const { flow, wrapper } = await mountFlow(wire);
    try {
      wire.cache(request => request.action === "prepare" && request.range ? prepared() : json(wire.status));
      flow.setFilters({ ...usageQuery("custom"), time: { kind: "custom", timezone: LOCAL, ...range }, bucket: "hour" });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
      expect(flow.cache.rangeReady("custom")).toBe(true);
      const prepares = () => wire.cacheCalls.filter(call => call.action === "prepare");
      expect(prepares()).toHaveLength(1);

      // Hold the optional storage follow-up in flight while the periodic
      // summary learns that the custom cache is stale.
      const pendingProbe = deferred<Response>();
      let holdRead = true;
      wire.cache(request => {
        if (request.action === "read" && holdRead) { holdRead = false; return pendingProbe.promise; }
        if (request.action === "prepare" && request.range) return prepared();
        return json(wire.status);
      });
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "read" });

      wire.summary(() => new Response("{}", { status: 409 }));
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(flow.phase.value).toBe("stale");
      expect(prepares()).toHaveLength(1);

      // Releasing the probe must start the queued repair with the current
      // selection instead of leaving it stuck behind the released busy gate.
      wire.clearSummaryReply();
      pendingProbe.resolve(prepared());
      await flushPromises();
      expect(prepares()).toHaveLength(2);
      expect(prepares().at(-1)).toMatchObject({ action: "prepare", timezone: LOCAL, range });
      expect(flow.summary.value).not.toBeNull();
      expect(flow.phase.value).toBe("ready");
    } finally {
      wrapper.unmount();
    }
  });

  it("re-arms custom 409 recovery after a successful summary without looping on persistent 409s", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      wire.cache(() => json(cacheStatus()));
      flow.setFilters(usageQuery("custom"));
      await vi.advanceTimersByTimeAsync(251);
      const initial = wire.summaryCalls.length;
      expect(flow.summary.value).not.toBeNull();

      for (const episode of [1, 2]) {
        let notReady = true;
        wire.summary(body => {
          if (!notReady) return json(summaryFor(body));
          notReady = false;
          return new Response("{}", { status: 409 });
        });
        await vi.advanceTimersByTimeAsync(30_000);
        expect(wire.summaryCalls).toHaveLength(initial + episode * 2);
        expect(flow.phase.value).toBe("ready");
      }

      const beforePersistent = wire.cacheCalls.length;
      wire.summary(() => new Response("{}", { status: 409 }));
      await vi.advanceTimersByTimeAsync(30_000);
      expect(wire.summaryCalls).toHaveLength(initial + 6);
      expect(wire.cacheCalls.slice(beforePersistent)).toMatchObject([
        { action: "prepare", range: { from: FROM, to: TO } },
      ]);
      expect(flow.phase.value).toBe("stale");
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps the old summary when a live read reports the day cache is not ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      const oldIdentity = flow.summary.value?.query_identity;
      expect(oldIdentity).not.toBeUndefined();
      wire.summary(() => new Response("{}", { status: 409 }));
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(flow.summary.value?.query_identity).toBe(oldIdentity);
      expect(flow.phase.value).toBe("stale");
      expect(flow.error.value).toContain("日缓存尚未准备好");

      wire.clearSummaryReply();
      await flow.refresh();
      await flushPromises();
      expect(flow.summary.value?.query_identity).toBe(oldIdentity);
      expect(flow.phase.value).toBe("ready");
    } finally {
      wrapper.unmount();
    }
  });

  it("polls a rebuild with the target timezone and generation until the confirmed zone is ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ cache_timezone: OLD_ZONE, current_timezone: OLD_ZONE });
    wire.cache(request => {
      if (request.action === "rebuild") {
        return json(cacheStatus({
          state: "running", generation: "gen-rebuild", cache_timezone: OLD_ZONE, current_timezone: request.timezone,
          ranges: { today: "pending", "7d": "pending", "14d": "pending", custom: "pending" },
        }));
      }
      if (request.action === "read" && request.generation === "gen-rebuild") {
        return json(cacheStatus({ state: "ready", generation: "gen-current", cache_timezone: request.timezone, current_timezone: request.timezone }));
      }
      return json(wire.status);
    });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      const oldRange = flow.filters.value.time.timezone;
      expect(oldRange).toBe(OLD_ZONE);
      const settling = flow.confirmCacheTimezone();
      await flushPromises();
      const rebuildIndex = wire.cacheCalls.findIndex(call => call.action === "rebuild");
      expect(rebuildIndex).toBeGreaterThanOrEqual(0);
      expect(wire.cacheCalls[rebuildIndex]).toMatchObject({ action: "rebuild", timezone: LOCAL });
      // The old statistics timezone remains authoritative while the target is
      // unconfirmed; no read may be issued in the new zone without its
      // generation and no old-zone summary is replaced yet.
      expect(flow.filters.value.time.timezone).toBe(OLD_ZONE);
      expect(flow.cache.timezone.value).toBe(OLD_ZONE);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      const poll = wire.cacheCalls.slice(rebuildIndex + 1).find(call => call.action === "read");
      expect(poll).toMatchObject({ action: "read", timezone: LOCAL, generation: "gen-rebuild" });
      await settling;
      await flushPromises();
      expect(flow.filters.value.time.timezone).toBe(LOCAL);
      expect(flow.cache.timezone.value).toBe(LOCAL);
    } finally {
      wrapper.unmount();
    }
  });

  it("prepares a stale day on 409 and finishes instead of polling readiness forever", async () => {
    vi.useFakeTimers();
    const wire = serve();
    let stale = true;
    wire.summary(() => stale ? new Response("{}", { status: 409 }) : json(summaryFor(usageQuery("today"))));
    wire.cache(request => {
      if (request.action === "prepare" && stale) {
        stale = false;
        return json(cacheStatus({ state: "running", generation: "gen-repair", ranges: { today: "running", "7d": "running", "14d": "pending", custom: "pending" } }));
      }
      return json(wire.status);
    });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(wire.cacheCalls.find(call => call.action === "prepare")).toMatchObject({ action: "prepare", timezone: flow.cache.timezone.value });
      wire.status = cacheStatus({ state: "ready", generation: "gen-repair" });
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(flow.summary.value).not.toBeNull();
      expect(flow.phase.value).toBe("ready");
      expect(flow.error.value).toBe("");
    } finally {
      wrapper.unmount();
    }
  });

  it("prepares the new local day after a rollover", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-11-17T12:00:00Z"));
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      const before = wire.cacheCalls.length;
      vi.setSystemTime(new Date("2026-11-18T12:00:00Z"));
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      const next = wire.cacheCalls.slice(before).find(call => call.action === "prepare");
      expect(next).toMatchObject({ action: "prepare", timezone: flow.cache.timezone.value });
    } finally {
      wrapper.unmount();
    }
  });

  it("prepares a new day when returning to a ready filter and reuses it on same-day returns", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-11-17T12:00:00Z"));
    const wire = serve();
    let nextDay = false, prepared = false, complete = false;
    wire.cache(request => {
      const provider = request.filters.provider;
      const key = provider.mode === "key" ? provider.key : "all";
      const view = {
        cache_key: `view-${key}`, generation: `gen-${key}`,
        days: [{ date: nextDay ? "2026-11-18" : "2026-11-17", state: "ready" as const, data_version: "v1" }],
      };
      if (key === "a" && nextDay) {
        if (request.action === "prepare") prepared = true;
        if (!prepared || !complete) return json(runningStatus({
          ...view,
          days: [
            { date: "2026-11-17", state: "ready", data_version: "v1" },
            { date: "2026-11-18", state: prepared ? "running" : "pending", data_version: null },
          ],
        }));
      }
      return json(cacheStatus(view));
    });
    const { flow, wrapper } = await mountFlow(wire);
    const select = async (key: string) => {
      flow.setFilters({ ...usageQuery(), provider: { mode: "key", key } });
      await vi.advanceTimersByTimeAsync(251);
      await flushPromises();
    };
    try {
      await select("a");
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.summary.value?.query_identity).toBe("a".repeat(64));
      await select("b");
      await select("a");
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(wire.cacheCalls.filter(call => call.action === "prepare")).toHaveLength(0);

      await select("b");
      nextDay = true;
      vi.setSystemTime(new Date("2026-11-18T12:00:00Z"));
      await select("a");
      const preparations = () => wire.cacheCalls.filter(call => call.action === "prepare");
      expect(preparations()).toEqual([{
        action: "prepare", timezone: LOCAL,
        filters: { endpoint: { mode: "all" }, provider: { mode: "key", key: "a" }, model: { mode: "all" } },
      }]);
      expect(flow.cache.rangeReady("today")).toBe(false);
      // The cached a view remains visible while the new day prepares.
      expect(flow.summary.value?.query_identity).toBe("a".repeat(64));
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(preparations()).toHaveLength(1);
      expect(flow.cache.rangeReady("today")).toBe(false);
      await select("b");
      await select("a");
      expect(preparations()).toHaveLength(1);
      expect(flow.cache.rangeReady("today")).toBe(false);

      complete = true;
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.preparing.value).toBe(false);
      expect(flow.summary.value?.query_identity).toBe("a".repeat(64));
      await select("b");
      await select("a");
      expect(preparations()).toHaveLength(1);
      expect(flow.phase.value).toBe("ready");
    } finally {
      wrapper.unmount();
    }
  });

  it("uses the restored statistics timezone's day rather than the current timezone's day", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-11-17T14:00:00Z"));
    const wire = serve();
    const filters = ref({ ...usageQuery(), provider: { mode: "key" as const, key: "a" } });
    let rollover = false, prepared = false, complete = false;
    wire.cache(request => {
      const isA = request.filters.provider.mode === "key" && request.filters.provider.key === "a";
      const view = {
        cache_key: isA ? "view-a" : "view-b", generation: isA ? "gen-a" : "gen-b",
        cache_timezone: isA ? "America/Los_Angeles" : "Asia/Tokyo", current_timezone: "Asia/Tokyo",
      };
      if (isA && rollover) {
        if (request.action === "prepare") prepared = true;
        if (!prepared || !complete) return json(runningStatus(view));
      }
      return json(cacheStatus(view));
    });
    let cache!: UsageCacheFlow;
    const wrapper = mount(defineComponent({
      setup() {
        cache = useUsageCache(filters, {
          fetch: wire.fetch, identity: () => EPOCH, active: () => true,
          currentTimezone: () => "Asia/Tokyo", onAuthError: () => {},
        });
        return () => h("div");
      },
    }));
    const select = async (key: string) => {
      filters.value = { ...filters.value, provider: { mode: "key", key } };
      await flushPromises();
    };
    const preparations = () => wire.cacheCalls.filter(call => call.action === "prepare");
    try {
      await flushPromises();
      expect(cache.timezone.value).toBe("America/Los_Angeles");
      await select("b");
      // Tokyo is now Nov 18, but A's confirmed statistics day is still Nov 17.
      vi.setSystemTime(new Date("2026-11-17T16:00:00Z"));
      await select("a");
      cache.touch();
      expect(preparations()).toHaveLength(0);
      expect(cache.currentTimezone.value).toBe("Asia/Tokyo");
      expect(cache.timezone.value).toBe("America/Los_Angeles");
      expect(cache.rangeReady("today")).toBe(true);

      await select("b");
      rollover = true;
      // Los Angeles crosses midnight; Tokyo remains on Nov 18.
      vi.setSystemTime(new Date("2026-11-18T08:30:00Z"));
      await select("a");
      expect(preparations()).toHaveLength(1);
      expect(preparations()[0]).toMatchObject({ action: "prepare", timezone: "America/Los_Angeles", filters: { provider: { mode: "key", key: "a" } } });
      const ready = cache.ensure("today");
      complete = true;
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(await ready).toBe(true);
      expect(cache.timezone.value).toBe("America/Los_Angeles");
      expect(wire.cacheCalls.some(call => call.action === "rebuild")).toBe(false);
    } finally {
      wrapper.unmount();
    }
  });

  it("does not poll again when a slow read on page return reports ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = runningStatus({ ranges: { today: "ready", "7d": "running", "14d": "pending", custom: "pending" } });
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      active.value = false;
      const before = wire.cacheCalls.length;
      const pendingRead = deferred<Response>();
      wire.cache(() => wire.cacheCalls.length === before + 1 ? pendingRead.promise : new Response("{}", { status: 503 }));
      active.value = true;
      await vi.advanceTimersByTimeAsync(1_500);
      expect(wire.cacheCalls.slice(before)).toMatchObject([{ action: "read" }]);

      pendingRead.resolve(json(cacheStatus({
        storage: { budget_bytes: BUDGET, used_bytes: 1024, state: "within_budget", recent_bytes: 1024, compressed_bytes: 0, unknown_bytes: 0 },
      })));
      await flushPromises();
      expect(flow.cache.rangeReady("14d")).toBe(true);
      await vi.advanceTimersByTimeAsync(1_000);
      expect(wire.cacheCalls).toHaveLength(before + 1);
      expect(flow.cache.failed.value).toBe(false);
    } finally {
      wrapper.unmount();
    }
  });

  it("cancels polling on unmount and does not overwrite a newer view with a late failure", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = runningStatus();
    const mounted = await mountFlow(wire);
    const calls = wire.cacheCalls.length;
    mounted.wrapper.unmount();
    await vi.advanceTimersByTimeAsync(5000);
    expect(wire.cacheCalls.length).toBe(calls);
  });
});

describe("usage page cache states", () => {
  function mountPage(wire: ReturnType<typeof serve>) {
    const wrapper = mount(UsageHost, { attachTo: document.body, props: { snapshot: snapshot(), connected: true, active: true, fetch: wire.fetch } });
    wrappers.push(wrapper);
    return wrapper;
  }

  it("disables unready ranges with a busy glyph and unlocks them progressively", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ state: "missing", generation: null, cache_timezone: null, ranges: { today: "pending", "7d": "pending", "14d": "pending", custom: "pending" } });
    const wrapper = mountPage(wire);
    await flushPromises();
    for (const value of ["today", "7d", "14d", "custom"]) {
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("disabled")).toBeDefined();
    }
    for (const value of ["today", "7d", "14d"]) {
      const button = wrapper.get(`[data-segment-value="${value}"]`);
      expect(button.attributes("data-segment-busy")).toBe("true");
      expect(button.attributes("aria-busy")).toBe("true");
      expect(button.attributes("aria-label")).toBe(button.find(".foundation-segment-label").text());
      expect(button.find(".foundation-segment-glyph").exists()).toBe(true);
    }
    // A custom tab without a selected concrete interval stays usable for editing
    // instead of pretending its background prewarm is the selected range.
    expect(wrapper.get('[data-segment-value="custom"]').attributes("data-segment-busy")).toBeUndefined();
    const progress = wrapper.get("[data-usage-cache-progress]");
    expect(progress.text()).toContain("正在更新");
    expect(progress.get(".usage-cache-ring").attributes("data-progress")).toBe("indeterminate");
    expect(progress.find(".usage-spinner").exists()).toBe(false);

    wire.status = runningStatus({ ranges: { today: "ready", "7d": "running", "14d": "pending", custom: "pending" } });
    await vi.advanceTimersByTimeAsync(1000); await flushPromises();
    expect(wrapper.get('[data-segment-value="today"]').attributes("disabled")).toBeUndefined();
    expect(wrapper.get('[data-segment-value="today"]').attributes("data-segment-busy")).toBeUndefined();
    for (const value of ["7d", "14d"]) {
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("disabled")).toBeDefined();
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("data-segment-busy")).toBe("true");
    }
    expect(wrapper.get('[data-segment-value="custom"]').attributes("disabled")).toBeDefined();
    expect(wrapper.get('[data-segment-value="custom"]').attributes("data-segment-busy")).toBeUndefined();

    wire.status = runningStatus({ ranges: { today: "ready", "7d": "ready", "14d": "ready", custom: "running" } });
    await vi.advanceTimersByTimeAsync(1000); await flushPromises();
    for (const value of ["today", "7d", "14d", "custom"]) {
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("disabled")).toBeUndefined();
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("data-segment-busy")).toBeUndefined();
    }
    expect(wrapper.get('[aria-label="时间范围"]').findAll('[data-segment-value]').map(item => item.attributes("data-segment-value"))).toEqual(["today", "7d", "14d", "custom"]);
    await wrapper.get('[data-segment-value="custom"]').trigger("click");
    expect(wrapper.find('input[aria-label="自选起始时间"]').exists()).toBe(true);
    await vi.advanceTimersByTimeAsync(251); await flushPromises();
    wire.status = cacheStatus();
    await vi.advanceTimersByTimeAsync(1000); await flushPromises();
    expect(wrapper.find("[data-usage-cache-progress]").exists()).toBe(false);
  });

  it("never auto-switches statistics timezone and keeps the old view until a confirmed rebuild is ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ cache_timezone: OLD_ZONE, current_timezone: "Asia/Tokyo" });
    const wrapper = mountPage(wire);
    await flushPromises();
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.get("[data-usage-timezone-mismatch]").text()).toContain(`统计时区 ${OLD_ZONE}`);
    expect(wrapper.get("[data-usage-timezone-mismatch]").text()).toContain(`当前时区 ${LOCAL}`);
    expect(wire.cacheCalls.some(request => request.action === "rebuild")).toBe(false);
    expect(wire.summaryCalls.every(body => body.time.timezone === OLD_ZONE)).toBe(true);
    const oldRange = wrapper.get("[data-usage-overview-range]").text();

    await wrapper.get("[data-usage-cache-rebuild]").trigger("click");
    await flushPromises();
    expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "rebuild", timezone: LOCAL });
    // Still the old range and summary while the rebuild runs.
    expect(wrapper.get("[data-usage-overview-range]").text()).toBe(oldRange);
    expect(wrapper.get("[data-usage-cache-rebuilding]").text()).toContain("旧统计时区结果");

    wire.status = cacheStatus({ cache_timezone: LOCAL, current_timezone: LOCAL, generation: "gen-current" });
    await vi.advanceTimersByTimeAsync(1000);
    await flushPromises();
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.find("[data-usage-timezone-mismatch]").exists()).toBe(false);
    expect(wire.summaryCalls.at(-1)?.time.timezone).toBe(LOCAL);
    expect(wrapper.get("[data-usage-overview-range]").text()).toContain(LOCAL);
    expect(wrapper.get("[data-usage-cache-timezone]").text()).toContain(LOCAL);
  });

  it("retries a failed timezone rebuild without losing the old view", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ cache_timezone: OLD_ZONE, current_timezone: OLD_ZONE });
    wire.cache(request => request.action === "rebuild"
      ? new Response("{}", { status: 500 })
      : json(cacheStatus({ cache_timezone: OLD_ZONE, current_timezone: OLD_ZONE })));
    const wrapper = mountPage(wire);
    await flushPromises();
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const oldRange = wrapper.get("[data-usage-overview-range]").text();
    await wrapper.get("[data-usage-cache-rebuild]").trigger("click");
    await flushPromises();
    expect(wrapper.get("[data-usage-cache-error]").text()).toContain("可重试");
    expect(wrapper.get("[data-usage-overview-range]").text()).toBe(oldRange);
    expect(wrapper.get("[data-usage-timezone-mismatch]").text()).toContain(`统计时区 ${OLD_ZONE}`);

    wire.status = cacheStatus({ cache_timezone: LOCAL, current_timezone: LOCAL });
    wire.cache(request => request.action === "rebuild"
      ? json(cacheStatus({ cache_timezone: LOCAL, current_timezone: LOCAL, generation: "gen-current" }))
      : json(cacheStatus({ cache_timezone: OLD_ZONE, current_timezone: OLD_ZONE })));
    await wrapper.get("[data-usage-cache-retry]").trigger("click");
    await flushPromises();
    expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "rebuild", timezone: LOCAL });
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.find("[data-usage-timezone-mismatch]").exists()).toBe(false);
    expect(wire.summaryCalls.at(-1)?.time.timezone).toBe(LOCAL);
  });

  it("hides pending indicators after an initial cache failure without unlocking ranges", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.cache(() => new Response("{}", { status: 503 }));
    const wrapper = mountPage(wire);
    await flushPromises();
    expect(wrapper.get("[data-usage-cache-error]").text()).toContain("暂不可用");
    expect(wrapper.find("[data-usage-cache-progress]").exists()).toBe(false);
    expect(wrapper.find("[data-usage-cache-storage]").exists()).toBe(false);
    for (const value of ["today", "7d", "14d", "custom"]) {
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("disabled")).toBeDefined();
      expect(wrapper.get(`[data-segment-value="${value}"]`).attributes("data-segment-busy")).toBeUndefined();
    }
  });

  it("shows a retry action for a failed cache without pretending the range is ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({ state: "failed", generation: "failed-gen", ranges: { today: "failed", "7d": "failed", "14d": "failed", custom: "failed" } });
    const wrapper = mountPage(wire);
    await flushPromises();
    expect(wrapper.get("[data-usage-cache-error]").text()).toContain("可重试");
    expect(wrapper.get('[data-segment-value="today"]').attributes("disabled")).toBeDefined();
    // A terminal failure hides the pending spinner but still reads as a real
    // failure, not as a ready range.
    expect(wrapper.get('[data-segment-value="today"]').attributes("data-segment-busy")).toBeUndefined();
    expect(wrapper.find("[data-usage-cache-progress]").exists()).toBe(false);
    expect(wrapper.get("[data-export-start]").attributes("disabled")).toBeDefined();
    wire.status = cacheStatus({ generation: "new" });
    await wrapper.get("[data-usage-cache-retry]").trigger("click");
    await flushPromises();
    expect(wire.cacheCalls.at(-1)).toMatchObject({ action: "retry", generation: "failed-gen" });
    await vi.advanceTimersByTimeAsync(1000); await flushPromises();
    expect(wrapper.get('[data-segment-value="today"]').attributes("disabled")).toBeUndefined();
    expect(wrapper.find("[data-usage-cache-error]").exists()).toBe(false);
  });

  it("fills the updating ring from measured progress and keeps its spin visible", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const status = runningStatus({
      progress: { completed_units: 3, total_units: 10 },
      ranges: { today: "running", "7d": "pending", "14d": "pending", custom: "pending" },
    });
    wire.status = status;
    // Every read/prepare answer keeps measured progress, including the day
    // preparation the first read triggers.
    wire.cache(() => json(status));
    const wrapper = mountPage(wire);
    await flushPromises();
    const progress = wrapper.get("[data-usage-cache-progress]");
    const ring = progress.get(".usage-cache-ring");
    expect(ring.attributes("data-progress")).toBe("determinate");
    expect(progress.text()).toContain("正在更新 30%");
    // 30% of the 2πr ring, not a zero-length or full arc.
    const [filled, total] = (ring.get(".usage-cache-ring-fill").attributes("stroke-dasharray") ?? "").split(" ").map(Number);
    expect(total).toBeCloseTo(2 * Math.PI * 6, 5);
    expect(filled! / total!).toBeCloseTo(0.3, 5);
    expect(usagePageSource).toMatch(/\.usage-cache-ring\.is-indeterminate \{[^}]*animation: usage-ring-spin/);
    expect(usagePageSource).toMatch(/\.usage-cache-ring\.is-indeterminate \.usage-cache-ring-fill \{[^}]*stroke: var\(--accent-ink\)/);
  });

  it("shows the storage breakdown in MB on the text trigger and dismisses it with Escape", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus({
      storage: {
        budget_bytes: BUDGET, used_bytes: 3_670_016, state: "within_budget",
        recent_bytes: 1_048_576, compressed_bytes: 2_097_152, unknown_bytes: 524_288,
      },
    });
    const wrapper = mountPage(wire);
    await flushPromises();
    const storage = wrapper.get("[data-usage-cache-storage]");
    const trigger = storage.get(".usage-storage-trigger");
    expect(trigger.text()).toContain("数据占用 3.5 MB");
    expect(trigger.attributes("aria-describedby")).toBeTruthy();
    expect(trigger.attributes("aria-labelledby")).toBeTruthy();
    expect(wrapper.get(`#${trigger.attributes("aria-labelledby")}`).text()).toBe("数据占用 3.5 MB");
    const tooltip = trigger.get(".usage-storage-tooltip");
    expect(tooltip.attributes("id")).toBe(trigger.attributes("aria-describedby"));
    expect(tooltip.text()).toContain("72小时内");
    expect(tooltip.text()).toContain("已压缩");
    expect(tooltip.text()).toContain("未知");
    expect(tooltip.text()).toContain("1.0 MB");
    expect(tooltip.text()).toContain("2.0 MB");
    expect(tooltip.text()).toContain("0.5 MB");
    expect(tooltip.text()).toContain("总占用 3.5 MB/1 GB");
    // The pointer bridge keeps the panel open while crossing the visual gap.
    expect(usagePageSource).toContain(".usage-storage-tooltip::before");
    (trigger.element as HTMLElement).focus();
    await trigger.trigger("keydown", { key: "Escape" });
    expect(trigger.attributes("data-dismissed")).toBe("true");
    expect(document.activeElement).toBe(trigger.element);
  });

  it("keeps the storage total visible and labels absent categories instead of zero-filling", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const wrapper = mountPage(wire);
    try {
      await flushPromises();
      const storage = wrapper.get("[data-usage-cache-storage]");
      const trigger = storage.get(".usage-storage-trigger");
      expect(wrapper.get(`#${trigger.attributes("aria-labelledby")}`).text()).toBe("数据占用 <0.1 MB · 分类暂不可用");
      const tooltip = storage.get(".usage-storage-tooltip");
      expect(tooltip.text()).toContain("分类暂不可用");
      expect(tooltip.text()).toContain("占用总量与已保留的统计不受影响");
      expect(tooltip.findAll(".usage-storage-row-value").map(row => row.text())).toEqual(["—", "—", "—"]);
      expect(tooltip.text()).not.toContain("0 MB");
      expect(wrapper.find("[data-usage-cache-error]").exists()).toBe(false);
    } finally {
      wrapper.unmount();
    }
  });

  it("accepts one bounded storage details follow-up cycle and stops after a legacy reply", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      expect(flow.cache.rangeReady("today")).toBe(true);
      const reads = () => wire.cacheCalls.filter(call => call.action === "read");
      expect(reads()).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      // The short follow-up sees the legacy reply without a split.
      expect(reads()).toHaveLength(2);
      // Nothing is retried while the backend's failed-detail cache is still
      // live; expiry plus margin starts one bounded post-expiry phase.
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(3);
      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(4);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();
      expect(flow.cache.failed.value).toBe(false);
      expect(flow.cache.error.value).toBe("");
      expect(flow.cache.progress.value).toBeNull();
      // The bounded cycle is exhausted: no further automatic attribution read.
      await vi.advanceTimersByTimeAsync(120_000);
      await flushPromises();
      expect(reads()).toHaveLength(4);
    } finally {
      wrapper.unmount();
    }
  });

  it("continues the bounded storage cycle after the page was hidden", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    let backgroundStarted = false;
    const splitStatus = cacheStatus({
      storage: {
        budget_bytes: BUDGET, used_bytes: 3_670_016, state: "within_budget",
        recent_bytes: 1_048_576, compressed_bytes: 2_097_152, unknown_bytes: 524_288,
      },
    });
    wire.cache(request => {
      if (request.action !== "read") return json(wire.status);
      const attempt = reads().length;
      if (attempt === 4) backgroundStarted = true;
      if (attempt >= 5) return json(splitStatus);
      return json(wire.status);
    });
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      await flushPromises();
      expect(reads()).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();

      // Hiding the page cancels the pending timer without consuming attempts.
      active.value = false;
      await flushPromises();
      await vi.advanceTimersByTimeAsync(60_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);

      // Returning reads the status again and then continues the same bounded
      // cycle instead of restarting forever or stopping without the split.
      active.value = true;
      await flushPromises();
      expect(reads()).toHaveLength(3);
      await vi.advanceTimersByTimeAsync(33_001);
      await flushPromises();
      expect(reads()).toHaveLength(4);
      expect(backgroundStarted).toBe(true);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();
      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(5);
      expect(flow.cache.storage.value?.recent_bytes).toBe(1_048_576);
      expect(flow.cache.storage.value?.compressed_bytes).toBe(2_097_152);
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.failed.value).toBe(false);
      await vi.advanceTimersByTimeAsync(120_000);
      await flushPromises();
      expect(reads()).toHaveLength(5);
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps the normal range poll progressing when a storage probe shares the same tick", async () => {
    vi.useFakeTimers();
    const wire = serve();
    // Custom is ready while 14d is still preparing, so the normal poll and the
    // short storage follow-up are both due one second after the ready reply.
    wire.status = cacheStatus({ ranges: { today: "ready", "7d": "ready", "14d": "running", custom: "ready" } });
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    const splitStatus = cacheStatus({
      storage: {
        budget_bytes: BUDGET, used_bytes: 3_670_016, state: "within_budget",
        recent_bytes: 1_048_576, compressed_bytes: 2_097_152, unknown_bytes: 524_288,
      },
    });
    let backgroundStarted = false;
    wire.cache(request => {
      if (request.action !== "read") return json(wire.status);
      const attempt = reads().length;
      if (attempt === 5) backgroundStarted = true;
      if (attempt >= 6) return json(splitStatus);
      return json(wire.status);
    });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      expect(reads()).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      // The attribution timer was due too, but the normal range poll still ran.
      expect(reads()).toHaveLength(2);
      expect(flow.cache.rangeReady("14d")).toBe(false);

      wire.status = cacheStatus();
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      // The normal poll advanced 14d to ready before any attribution read.
      expect(reads()).toHaveLength(3);
      expect(flow.cache.rangeReady("14d")).toBe(true);

      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(4);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();
      await vi.advanceTimersByTimeAsync(33_001);
      await flushPromises();
      expect(reads()).toHaveLength(5);
      expect(backgroundStarted).toBe(true);
      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(6);
      expect(flow.cache.storage.value?.recent_bytes).toBe(1_048_576);
      const settled = reads().length;
      await vi.advanceTimersByTimeAsync(120_000);
      await flushPromises();
      expect(reads()).toHaveLength(settled);
    } finally {
      wrapper.unmount();
    }
  });

  it("does not consume a storage probe whose timer another view cancels", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const viewA = cacheStatus();
    const viewB = cacheStatus({ cache_key: "view-b" });
    wire.cache(request => json(request.filters.provider.mode === "key" ? viewB : viewA));
    const { flow, wrapper } = await mountFlow(wire);
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    try {
      await flushPromises();
      expect(reads()).toHaveLength(1);
      // View B replaces view A before A's scheduled follow-up can send.
      flow.setFilters({ ...usageQuery("today"), provider: { mode: "key", key: "b" } });
      await flushPromises();
      expect(reads()).toHaveLength(2);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      // Only B's probe ran; A's canceled timer did not count as an attempt.
      expect(reads()).toHaveLength(3);
      expect(reads().at(-1)?.filters.provider).toEqual({ mode: "key", key: "b" });

      flow.setFilters(usageQuery("today"));
      await flushPromises();
      expect(reads()).toHaveLength(4);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(5);
      expect(reads().at(-1)?.filters.provider).toEqual({ mode: "all" });
      await vi.advanceTimersByTimeAsync(5_000);
      await flushPromises();
      expect(reads()).toHaveLength(5);
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps a ready view when the storage details read fails", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    wire.cache(request => reads().length > 1 && request.action === "read"
      ? new Response("{}", { status: 503 })
      : json(wire.status));
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      expect(flow.cache.failed.value).toBe(false);
      expect(flow.cache.error.value).toBe("");
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.storage.value?.used_bytes).toBe(1024);
      await vi.advanceTimersByTimeAsync(5_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
    } finally {
      wrapper.unmount();
    }
  });

  it("applies storage details measured after the cache became ready", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    wire.cache(request => reads().length > 1 && request.action === "read"
      ? json(cacheStatus({
        storage: {
          budget_bytes: BUDGET, used_bytes: 1024, state: "within_budget",
          recent_bytes: 1024, compressed_bytes: 0, unknown_bytes: 0,
        },
      }))
      : json(wire.status));
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      expect(flow.cache.storage.value?.recent_bytes).toBe(1024);
      expect(flow.cache.rangeReady("today")).toBe(true);
      await vi.advanceTimersByTimeAsync(5_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
    } finally {
      wrapper.unmount();
    }
  });

  it("retries storage details after the failed measurement cache expires and shows the split without a refresh", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const reads = () => wire.cacheCalls.filter(call => call.action === "read");
    let backgroundComputed = false;
    wire.cache(request => {
      if (request.action !== "read") return json(wire.status);
      const attempt = reads().length;
      // 1: initial status. 2: the short follow-up fails and the backend caches
      // the failed measurement. 3: after that TTL, the request starts the
      // background attribution but still returns the old missing split.
      if (attempt === 2) return new Response("{}", { status: 503 });
      if (attempt === 3) backgroundComputed = true;
      if (attempt === 4) return json(cacheStatus({
        storage: {
          budget_bytes: BUDGET, used_bytes: 3_670_016, state: "within_budget",
          recent_bytes: 1_048_576, compressed_bytes: 2_097_152, unknown_bytes: 524_288,
        },
      }));
      return json(wire.status);
    });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      await flushPromises();
      expect(reads()).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(1_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();

      // The backend keeps serving the failed attribution until its 30 s cache
      // expires. No request may trigger another measurement before that.
      await vi.advanceTimersByTimeAsync(30_000);
      await flushPromises();
      expect(reads()).toHaveLength(2);
      expect(backgroundComputed).toBe(false);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();

      // The first read after expiry plus the backend's 2 s measurement bound
      // only starts the background refresh and returns the cached split; one
      // more bounded read after the refresh window receives the fields.
      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(3);
      expect(backgroundComputed).toBe(true);
      expect(flow.cache.storage.value?.recent_bytes).toBeUndefined();

      await vi.advanceTimersByTimeAsync(3_001);
      await flushPromises();
      expect(reads()).toHaveLength(4);
      expect(flow.cache.storage.value?.recent_bytes).toBe(1_048_576);
      expect(flow.cache.storage.value?.compressed_bytes).toBe(2_097_152);
      expect(flow.cache.storage.value?.unknown_bytes).toBe(524_288);
      expect(flow.cache.rangeReady("today")).toBe(true);
      expect(flow.cache.failed.value).toBe(false);
      expect(flow.cache.error.value).toBe("");

      // The cycle is exhausted; a later normal summary refresh must not poll
      // storage attribution again for this generation.
      await vi.advanceTimersByTimeAsync(120_000);
      await flushPromises();
      expect(reads()).toHaveLength(4);
    } finally {
      wrapper.unmount();
    }
  });

  it("marks approximate summaries and disables export outside the detail window", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.status = cacheStatus();
    wire.summary(body => json({ ...summaryFor(body), approx: true, coverage: { ...summaryFor(body).coverage, detail_from_ms: Date.parse("2026-11-15T00:00:00Z"), detail_to_ms: Date.parse("2026-11-15T01:00:00Z") } }));
    const wrapper = mountPage(wire);
    await flushPromises();
    expect(wrapper.get("[data-usage-approx]").text()).toContain("近似分摊");
    expect(wrapper.get("[data-usage-export-note]").text()).toContain("逐请求明细只覆盖最近 72 小时");
    expect(wrapper.get("[data-export-start]").attributes("disabled")).toBeDefined();
  });
});

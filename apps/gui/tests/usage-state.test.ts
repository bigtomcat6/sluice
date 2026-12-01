// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import { computed, defineComponent, h, ref, type Ref } from "vue";
import { AuthError, HttpError, type FetchLike } from "../src/control/api/client";
import type { Snapshot, RoutingRequest } from "../src/control/api/schema";
import { readUsageCalendar } from "../src/control/usage-calendar";
import { queryUsageRequests, readUsageSummary } from "../src/control/usage-client";
import { createTauriFetch, CONTROL_URL, type ControlEvent } from "../src/transport/tauri-fetch";
import { useUsage, type UsageFlow } from "../src/composables/useUsage";
import type {
  UsageAvailability,
  UsageMetric,
  UsageMetrics,
  UsagePageQuery,
  UsageQuery,
  UsageRequestPage,
  UsageRequestRow,
  UsageSummary,
} from "../src/control/usage-types";
import { hotSnapshotFixture } from "./control/test-fixtures";

const EPOCH = "epoch-1";
const ID0 = "a".repeat(64);
const ID1 = "b".repeat(64);
const ID2 = "d".repeat(64);
const ID3 = "e".repeat(64);
const ID4 = "f".repeat(64);
const READ_STARTED = "2026-10-31T00:00:01Z";
const READ_FINISHED = "2026-10-31T00:00:02Z";

const metric = (
  value: number | null,
  availability: UsageAvailability = "available",
  known: number | null = 1,
  candidate: number | null = 1,
  unknown: number | null = 0,
): UsageMetric => ({ value, known_samples: known, candidate_samples: candidate, unknown_samples: unknown, availability });
const zeroMetric = (): UsageMetric => metric(0, "empty", 0, 0, 0);
function metrics(input = 100): UsageMetrics {
  return {
    logical_requests: metric(1), completed: metric(1), failed: zeroMetric(), cancelled: zeroMetric(), interrupted: zeroMetric(),
    inflight: zeroMetric(), retry_succeeded: zeroMetric(), retry_unknown: zeroMetric(), dispatch_confirmed: metric(1),
    dispatch_false: zeroMetric(), dispatch_unknown: zeroMetric(), dispatch_coverage: metric(1), attempt_failed: zeroMetric(),
    attempt_cancelled: zeroMetric(), attempt_interrupted: zeroMetric(), input: metric(input), output: metric(4),
    cached: metric(null, "unknown", 0, 1, 1), known_tokens: metric(input + 4), input_output_coverage: metric(1),
    cache_rate: metric(0.2), logical_elapsed: metric(60000), attempt_ttft: metric(10), throughput: metric(4),
  };
}
const query = (from = "2026-10-30T23:00:00Z", to = "2026-10-31T00:00:00Z", bucket: "hour" | "day" = "hour"): UsageQuery => ({
  time: { kind: "custom", timezone: "UTC", from, to },
  endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, bucket, sort: "tokens",
});
const request = (id: number): RoutingRequest => ({
  model: "deepseek", request_id: id.toString(16).padStart(32, "0"), session_hash: "c".repeat(64), endpoint: "deepseek",
  provider: "a", upstream_model: "deepseek", turn: "new_turn", decision: "new_session", selection_generation: "1",
  started_at: "2026-10-30T23:59:00Z", dispatch_at: "2026-10-30T23:59:00Z", finished_at: "2026-10-31T00:00:00Z",
  first_byte_at: "2026-10-30T23:59:00Z", duration_ms: 60000, ttft_ms: 10, upstream_status: 200, status: "completed",
  commit_state: "yes", error_code: null, usage: { prompt_tokens: 40, cached_tokens: 20, output_tokens: 4, state: "complete" },
});
const row = (id: number): UsageRequestRow => ({
  request: request(id),
  matching_units: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", dispatch_started: true, evidence_source: "observed" }],
  metrics: metrics(), logical_elapsed_ms: 60000, logical_elapsed_availability: "available",
});
function summary(epoch = EPOCH, identity = ID0, resolved = query(), readStarted = READ_STARTED, readFinished = READ_FINISHED, input = 100): UsageSummary {
  return {
    server_epoch: epoch, query_identity: identity, resolved_from: resolved.time.from ?? "", resolved_to: resolved.time.to ?? "",
    timezone: "UTC", read_started: readStarted, read_finished: readFinished, resolved_query: resolved,
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    metrics: metrics(input),
    series: [{
      bucket: { from_ms: 1793401200000, to_ms: 1793404800000, label: "2026-10-30T23:00:00Z" },
      metrics: { logical_requests: 1, dispatch_confirmed: 1, dispatch_unknown: 0, counts_availability: "available", input: metric(input), output: metric(4), known_tokens: metric(input + 4) },
      approx: false,
    }],
    approx: false,
    cache: { timezone: "UTC", stats_version: 1, data_version: "v1" },
    providers: { items: [], availability: "empty" },
    models: { items: [], availability: "empty" },
    endpoints: { items: [], availability: "empty" },
  };
}
function page(epoch = EPOCH, identity = ID0, resolved = query(), ids: number[] = [1], next: string | null = null): UsageRequestPage {
  return {
    server_epoch: epoch, query_identity: identity, resolved_from: resolved.time.from ?? "", resolved_to: resolved.time.to ?? "",
    timezone: "UTC", read_started: READ_STARTED, read_finished: READ_FINISHED, resolved_query: resolved,
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    items: ids.map(row), next_cursor: next,
  };
}
const json = (value: unknown): Response => new Response(JSON.stringify(value));
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(r => { resolve = r; });
  return { promise, resolve };
}
function serve() {
  const summaryCalls: UsageQuery[] = [], pageCalls: UsagePageQuery[] = [];
  const summarySignals: AbortSignal[] = [], pageSignals: AbortSignal[] = [];
  let summaryReply: (q: UsageQuery) => Response | Promise<Response> = () => json(summary());
  let pageReply: (q: UsagePageQuery) => Response | Promise<Response> = () => json(page());
  const fetch: FetchLike = async (url, init) => {
    const body = JSON.parse(init.body ?? "") as UsageQuery | UsagePageQuery;
    if (url === `${CONTROL_URL}/api/v3/usage/summary`) {
      summaryCalls.push(body as UsageQuery);
      summarySignals.push(init.signal);
      return summaryReply(body as UsageQuery);
    }
    if (url === `${CONTROL_URL}/api/v3/usage/requests/query`) {
      pageCalls.push(body as UsagePageQuery);
      pageSignals.push(init.signal);
      return pageReply(body as UsagePageQuery);
    }
    return new Response("{}", { status: 404 });
  };
  return {
    fetch, summaryCalls, pageCalls, summarySignals, pageSignals,
    summary(fn: (q: UsageQuery) => Response | Promise<Response>) { summaryReply = fn; },
    page(fn: (q: UsagePageQuery) => Response | Promise<Response>) { pageReply = fn; },
  };
}
function fixtureSnapshot(epoch = EPOCH): Snapshot {
  return { ...hotSnapshotFixture(), server_epoch: epoch };
}
async function mountFlow(wire: ReturnType<typeof serve>, snapshot: Ref<Snapshot | null> = ref(fixtureSnapshot()), active = ref(true)) {
  let flow!: UsageFlow;
  const wrapper = mount(defineComponent({
    setup() {
      flow = useUsage(snapshot, active, wire.fetch);
      return () => h("div");
    },
  }));
  await flushPromises();
  return { flow, wrapper, snapshot, active };
}
let restoreVisibility: (() => void) | undefined;
function controlVisibility(initial: boolean) {
  const descriptor = Object.getOwnPropertyDescriptor(document, "hidden");
  let value = initial;
  Object.defineProperty(document, "hidden", { configurable: true, get: () => value });
  restoreVisibility = () => {
    if (descriptor) Object.defineProperty(document, "hidden", descriptor);
    else delete (document as { hidden?: unknown }).hidden;
  };
  return {
    set(next: boolean) {
      value = next;
      document.dispatchEvent(new Event("visibilitychange"));
    },
  };
}
afterEach(() => {
  restoreVisibility?.();
  restoreVisibility = undefined;
  vi.useRealTimers();
});

describe("usage scope and generation guards", () => {
  it("usage scope guards late epoch and filter results", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, snapshot } = await mountFlow(wire);
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(1).request_id]);

    const pendingA = deferred<Response>();
    wire.summary(q => q.provider.mode === "key" && q.provider.key === "a" ? pendingA.promise : json(summary()));
    flow.setFilters({ ...query(), provider: { mode: "key", key: "a" } });
    await vi.advanceTimersByTimeAsync(251);
    expect(wire.summaryCalls.at(-1)?.provider).toEqual({ mode: "key", key: "a" });

    wire.summary(q => json(summary(EPOCH, ID1, query("2026-10-30T23:00:00Z", "2026-10-31T00:00:00Z"), READ_STARTED, READ_FINISHED)));
    wire.page(() => json(page(EPOCH, ID1, query(), [2], null)));
    flow.setFilters({ ...query(), provider: { mode: "key", key: "b" } });
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
    expect(flow.listQueryIdentity.value).toBe(ID1);
    expect(flow.summaryQueryIdentity.value).toBe(ID1);

    pendingA.resolve(json(summary()));
    await flushPromises();
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
    expect(flow.listQueryIdentity.value).toBe(ID1);

    snapshot.value = fixtureSnapshot("epoch-2");
    await flushPromises();
    expect(flow.rows.value).toEqual([]);
    expect(flow.summary.value).toBeNull();
    expect(flow.listResolvedQuery.value).toBeNull();
    wrapper.unmount();
  });

  it("usage leaving page aborts in-flight reads and ignores late results", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, active } = await mountFlow(wire);
    const pending = deferred<Response>();
    wire.summary(() => pending.promise);
    await vi.advanceTimersByTimeAsync(30000);
    expect(wire.summaryCalls).toHaveLength(2);
    const signal = wire.summarySignals.at(-1);
    expect(signal?.aborted).toBe(false);
    active.value = false;
    expect(signal?.aborted).toBe(true);
    pending.resolve(json(summary(EPOCH, ID1)));
    await flushPromises();
    expect(flow.summaryQueryIdentity.value).toBe(ID0);
    expect(flow.rows.value).toHaveLength(1);
    active.value = true;
    wrapper.unmount();
  });

  it("usage auto summary does not stack a second request while one is in flight", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    const pending = deferred<Response>();
    wire.summary(() => pending.promise);
    await vi.advanceTimersByTimeAsync(30000);
    expect(wire.summaryCalls).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(60000);
    expect(wire.summaryCalls).toHaveLength(2);
    pending.resolve(json(summary(EPOCH, ID1)));
    await flushPromises();
    expect(flow.summaryQueryIdentity.value).toBe(ID1);
    expect(flow.rows.value).toHaveLength(1);
    wrapper.unmount();
  });

  it("usage late next page cannot rebuild a newer list scope", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.page(q => json(page(EPOCH, ID0, query(), [1], "cursor-1")));
    const { flow, wrapper, snapshot } = await mountFlow(wire);
    const pending = deferred<Response>();
    wire.page(() => pending.promise);
    const next = flow.loadNext();
    await flushPromises();
    expect(wire.pageCalls.at(-1)?.cursor).toBe("cursor-1");

    wire.summary(() => json(summary("epoch-2", ID1)));
    wire.page(q => json(page("epoch-2", ID1, query(), [3], null)));
    snapshot.value = fixtureSnapshot("epoch-2");
    await flushPromises();
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(3).request_id]);
    pending.resolve(json(page(EPOCH, ID0, query(), [2], null)));
    await next;
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(3).request_id]);
    expect(flow.listQueryIdentity.value).toBe(ID1);
    wrapper.unmount();
  });
});

describe("usage visibility, refresh and stale state", () => {
  it("usage visible refresh and stale states", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, active } = await mountFlow(wire);
    const initialSummaryCalls = wire.summaryCalls.length, initialPageCalls = wire.pageCalls.length;
    expect(flow.summary.value?.metrics.input.value).toBe(100);
    expect(flow.phase.value).toBe("ready");

    let hidden = true;
    const descriptor = Object.getOwnPropertyDescriptor(document, "hidden");
    Object.defineProperty(document, "hidden", { configurable: true, get: () => hidden });
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(120000);
    expect(wire.summaryCalls.length).toBe(initialSummaryCalls);
    hidden = false;
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(30000);
    expect(wire.summaryCalls.length).toBe(initialSummaryCalls + 1);

    wire.summary(() => new Response("{}", { status: 503 }));
    await vi.advanceTimersByTimeAsync(30000);
    await flushPromises();
    expect(flow.phase.value).toBe("stale");
    expect(flow.summary.value).not.toBeNull();
    expect(flow.rows.value).toHaveLength(1);

    active.value = false;
    const callsBeforeLeave = wire.summaryCalls.length;
    await vi.advanceTimersByTimeAsync(120000);
    expect(wire.summaryCalls.length).toBe(callsBeforeLeave);

    active.value = true;
    wire.summary(() => new Response("{}", { status: 503 }));
    await flow.refresh();
    expect(flow.rows.value).toEqual([]);
    expect(flow.listResolvedQuery.value).toBeNull();
    expect(flow.nextCursor.value).toBeNull();
    expect(flow.summary.value).not.toBeNull();
    expect(flow.phase.value).toBe("stale");
    expect(wire.pageCalls.length).toBe(initialPageCalls);
    if (descriptor) Object.defineProperty(document, "hidden", descriptor); else delete (document as { hidden?: unknown }).hidden;
    wrapper.unmount();
  });

  it("usage response from another epoch disables the old view until revalidated", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, snapshot } = await mountFlow(wire);
    try {
      expect(flow.captureExportScope()?.source).toBe("list");
      wire.summary(() => json(summary("epoch-2", ID2)));
      await flow.refresh();
      // The old view is not capturable or readable while the snapshot still
      // names the previous epoch.
      expect(flow.captureExportScope()).toBeNull();
      expect(flow.error.value).toContain("Core");
      const calls = wire.summaryCalls.length;
      await vi.advanceTimersByTimeAsync(30000);
      await flushPromises();
      expect(wire.summaryCalls).toHaveLength(calls);
      flow.setFilters({ ...query(), provider: { mode: "key", key: "a" } });
      await vi.advanceTimersByTimeAsync(300);
      expect(wire.summaryCalls).toHaveLength(calls);

      // A changed snapshot starts a fresh validation.
      wire.summary(() => json(summary("epoch-2", ID2)));
      wire.page(() => json(page("epoch-2", ID2, query(), [5], null)));
      snapshot.value = fixtureSnapshot("epoch-2");
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBe(ID2);
      expect(flow.error.value).toBe("");
      expect(flow.phase.value).toBe("ready");
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(5).request_id]);
      expect(flow.captureExportScope()?.source).toBe("list");
    } finally {
      wrapper.unmount();
    }
  });

  it.each(["reconnect", "refresh"])("usage %s revalidates a mismatch without changing the snapshot epoch", async trigger => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      const original = flow.filters.value;
      const next: UsageQuery = { ...query(), provider: { mode: "key", key: "b" } };
      wire.summary(() => json(summary("other-epoch", ID1)));
      await vi.advanceTimersByTimeAsync(30000);
      expect(flow.viewCurrent.value).toBe(false);
      expect(flow.captureExportScope()).toBeNull();
      flow.setFilters(next, true);

      const firstPage = deferred<Response>();
      wire.summary(() => json(summary(EPOCH, ID2, next)));
      wire.page(() => firstPage.promise);
      let refreshed: Promise<void> | undefined;
      if (trigger === "reconnect") {
        active.value = false;
        active.value = true;
      } else refreshed = flow.refresh();
      await flushPromises();
      expect(wire.pageCalls).toHaveLength(2);
      expect(flow.summaryQueryIdentity.value).toBe(ID0);
      expect(flow.viewCurrent.value).toBe(false);
      expect(flow.captureExportScope()).toBeNull();

      firstPage.resolve(json(page(EPOCH, ID2, next, [2])));
      await refreshed;
      await flushPromises();
      expect(flow.viewCurrent.value).toBe(true);
      expect(flow.captureExportScope()?.query_identity).toBe(ID2);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);

      wire.summary(() => deferred<Response>().promise);
      flow.setFilters(original, true);
      expect(flow.viewCurrent.value).toBe(false);
      expect(flow.captureExportScope()).toBeNull();
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage rejects a late automatic summary after pagination detects an epoch mismatch", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.page(() => json(page(EPOCH, ID0, query(), [1], "c1")));
    const { flow, wrapper } = await mountFlow(wire);
    try {
      const auto = deferred<Response>();
      wire.summary(() => auto.promise);
      await vi.advanceTimersByTimeAsync(30000);
      wire.page(() => json(page("other-epoch", ID0, query(), [2])));
      await flow.loadNext();
      expect(flow.viewCurrent.value).toBe(false);
      expect(flow.captureExportScope()).toBeNull();

      auto.resolve(json(summary(EPOCH, ID1)));
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBe(ID0);
      expect(flow.error.value).toContain("Core");
    } finally {
      wrapper.unmount();
    }
  });

  it("usage 404 stops polling while 401 clears sensitive state", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    const initial = wire.summaryCalls.length;
    wire.summary(() => new Response("{}", { status: 404 }));
    await vi.advanceTimersByTimeAsync(30000);
    await flushPromises();
    expect(flow.phase.value).toBe("unsupported");
    await vi.advanceTimersByTimeAsync(120000);
    expect(wire.summaryCalls.length).toBe(initial + 1);
    wrapper.unmount();

    const authWire = serve();
    const auth = await mountFlow(authWire);
    const authInitial = authWire.summaryCalls.length;
    authWire.summary(() => new Response("{}", { status: 401 }));
    await vi.advanceTimersByTimeAsync(30000);
    await flushPromises();
    expect(auth.flow.phase.value).toBe("auth_error");
    expect(auth.flow.summary.value).toBeNull();
    expect(auth.flow.rows.value).toEqual([]);
    expect(auth.flow.listResolvedQuery.value).toBeNull();
    expect(auth.flow.listQueryIdentity.value).toBeNull();
    expect(auth.flow.nextCursor.value).toBeNull();
    await vi.advanceTimersByTimeAsync(120000);
    expect(authWire.summaryCalls.length).toBe(authInitial + 1);
    auth.wrapper.unmount();
  });

  it("usage 409 clears the cursor and never appends an old page", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.page(q => q.cursor ? json(page(EPOCH, ID0, query(), [2], null)) : json(page(EPOCH, ID0, query(), [1], "cursor-1")));
    const { flow, wrapper } = await mountFlow(wire);
    expect(flow.nextCursor.value).toBe("cursor-1");
    wire.page(() => new Response("{}", { status: 409 }));
    await flow.loadNext();
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(1).request_id]);
    expect(flow.nextCursor.value).toBeNull();
    expect(flow.phase.value).toBe("stale");
    expect(flow.error.value).toContain("刷新");
    await vi.advanceTimersByTimeAsync(30000);
    expect(wire.pageCalls.filter(c => c.cursor !== undefined)).toHaveLength(1);
    wrapper.unmount();
  });

  it("usage 409 drops the cached first page so the old cursor cannot return", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const today = query();
    const tomorrow = query("2026-10-31T00:00:00Z", "2026-10-31T01:00:00Z");
    wire.summary(q => json(summary(EPOCH, q.time.from === tomorrow.time.from ? ID1 : ID0, q.time.kind === "custom" && q.time.from === tomorrow.time.from ? tomorrow : today)));
    wire.page(q => {
      const isTomorrow = q.query.time.from === tomorrow.time.from;
      if (q.cursor !== undefined) return new Response("{}", { status: 409 });
      return json(page(EPOCH, isTomorrow ? ID1 : ID0, q.query, [isTomorrow ? 2 : 1], `cursor-${isTomorrow ? 2 : 1}`));
    });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      expect(flow.nextCursor.value).toBe("cursor-1");
      await flow.loadNext();
      expect(flow.nextCursor.value).toBeNull();

      // Switching away and back must not restore the first page whose cursor
      // Core already rejected.
      flow.setFilters({ ...tomorrow }, true);
      await flushPromises();
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
      const callsBefore = wire.pageCalls.length;
      flow.setFilters({ ...today }, true);
      await flushPromises();
      expect(wire.pageCalls.length).toBeGreaterThan(callsBefore);
      expect(wire.pageCalls.at(-1)?.cursor).toBeUndefined();
      expect(flow.nextCursor.value).toBe("cursor-1");
    } finally {
      wrapper.unmount();
    }
  });

  it("usage list caps the visible rows at 500 and stops asking for another page", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const ids = (index: number) => Array.from({ length: 50 }, (_, i) => index * 50 + i + 1);
    wire.page(q => {
      const index = q.cursor === undefined ? 0 : Number(q.cursor.slice(1));
      return json(page(EPOCH, ID0, query(), ids(index), `c${index + 1}`));
    });
    const { flow, wrapper } = await mountFlow(wire);
    for (let i = 0; i < 9; i++) await flow.loadNext();
    expect(flow.rows.value).toHaveLength(500);
    expect(flow.hasMore.value).toBe(false);
    const calls = wire.pageCalls.length;
    await flow.loadNext();
    expect(wire.pageCalls.length).toBe(calls);
    wrapper.unmount();
  });
});

describe("usage terminal latch and missing first-page resume", () => {
  async function assertTerminalLatch(status: number, expectedPhase: "auth_error" | "unsupported") {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, snapshot, active } = await mountFlow(wire);
    try {
      wire.summary(() => new Response("{}", { status }));
      await vi.advanceTimersByTimeAsync(30000);
      await flushPromises();
      expect(flow.phase.value).toBe(expectedPhase);
      if (expectedPhase === "auth_error") {
        expect(flow.summary.value).toBeNull();
        expect(flow.rows.value).toEqual([]);
      }
      const terminalSummaryCalls = wire.summaryCalls.length;
      const terminalPageCalls = wire.pageCalls.length;

      await flow.refresh();
      flow.setFilters({ ...query(), provider: { mode: "key", key: "a" } });
      await vi.advanceTimersByTimeAsync(5000);
      await flow.refresh();
      const visibility = controlVisibility(false);
      active.value = false;
      active.value = true;
      visibility.set(true);
      await vi.advanceTimersByTimeAsync(120000);
      visibility.set(false);
      await vi.advanceTimersByTimeAsync(60000);
      await flushPromises();
      expect(wire.summaryCalls.length).toBe(terminalSummaryCalls);
      expect(wire.pageCalls.length).toBe(terminalPageCalls);
      expect(flow.phase.value).toBe(expectedPhase);

      wire.summary(() => json(summary("epoch-2", ID1, query())));
      wire.page(() => json(page("epoch-2", ID1, query(), [9], null)));
      snapshot.value = fixtureSnapshot("epoch-2");
      await flushPromises();
      expect(flow.phase.value).toBe("ready");
      expect(flow.summaryQueryIdentity.value).toBe(ID1);
      expect(flow.listQueryIdentity.value).toBe(ID1);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(9).request_id]);
    } finally {
      wrapper.unmount();
    }
  }

  it.each([401, 403])("usage %i authentication failure latches until the identity changes", async status => {
    await assertTerminalLatch(status, "auth_error");
  });

  it("usage 404 unsupported latches until the identity changes", async () => {
    await assertTerminalLatch(404, "unsupported");
  });

  it("usage same-epoch reconnect resets a terminal latch only after the identity returns", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, snapshot } = await mountFlow(wire);
    try {
      wire.summary(() => new Response("{}", { status: 401 }));
      await vi.advanceTimersByTimeAsync(30000);
      await flushPromises();
      expect(flow.phase.value).toBe("auth_error");
      const terminalCalls = wire.summaryCalls.length;

      snapshot.value = null;
      await flushPromises();
      expect(wire.summaryCalls.length).toBe(terminalCalls);
      expect(flow.phase.value).toBe("auth_error");

      wire.summary(() => json(summary()));
      wire.page(() => json(page(EPOCH, ID0, query(), [4], null)));
      snapshot.value = fixtureSnapshot();
      await flushPromises();
      expect(flow.phase.value).toBe("ready");
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(4).request_id]);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage hidden initial summary resumes the first page once on visibility", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const pending = deferred<Response>();
    wire.summary(() => pending.promise);
    const { flow, wrapper } = await mountFlow(wire);
    const visibility = controlVisibility(false);
    try {
      expect(wire.summaryCalls).toHaveLength(1);
      expect(wire.pageCalls).toHaveLength(0);
      visibility.set(true);
      pending.resolve(json(summary()));
      await flushPromises();
      expect(flow.summary.value?.metrics.input.value).toBe(100);
      expect(flow.listResolvedQuery.value).toBeNull();
      expect(wire.pageCalls).toHaveLength(0);

      wire.page(() => json(page(EPOCH, ID0, query(), [3], null)));
      visibility.set(false);
      await flushPromises();
      expect(wire.pageCalls).toHaveLength(1);
      expect(wire.pageCalls[0].query).toEqual(flow.summaryResolvedQuery.value);
      expect(flow.listQueryIdentity.value).toBe(ID0);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(3).request_id]);
      expect(flow.phase.value).toBe("ready");

      visibility.set(true);
      visibility.set(false);
      await vi.advanceTimersByTimeAsync(30000);
      await flushPromises();
      expect(wire.pageCalls).toHaveLength(1);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage departure during the first page resumes one list and ignores the interrupted page", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const interrupted = deferred<Response>();
    wire.page(() => interrupted.promise);
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      expect(wire.pageCalls).toHaveLength(1);
      expect(wire.pageSignals[0]?.aborted).toBe(false);
      active.value = false;
      expect(wire.pageSignals[0]?.aborted).toBe(true);
      expect(flow.listResolvedQuery.value).toBeNull();
      expect(flow.rows.value).toEqual([]);

      const resumed = deferred<Response>();
      wire.page(() => resumed.promise);
      active.value = true;
      await flushPromises();
      expect(wire.pageCalls).toHaveLength(2);
      expect(wire.pageCalls[1].query).toEqual(flow.summaryResolvedQuery.value);
      await vi.advanceTimersByTimeAsync(30000);
      expect(wire.summaryCalls).toHaveLength(1);
      resumed.resolve(json(page(EPOCH, ID0, query(), [2], "c2")));
      await flushPromises();
      expect(flow.listQueryIdentity.value).toBe(ID0);
      expect(flow.nextCursor.value).toBe("c2");
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
      expect(flow.phase.value).toBe("ready");

      interrupted.resolve(json(page(EPOCH, ID0, query(), [1], "stale")));
      await flushPromises();
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
      expect(flow.nextCursor.value).toBe("c2");
      expect(flow.listQueryIdentity.value).toBe(ID0);

      active.value = false;
      active.value = true;
      await flushPromises();
      expect(wire.pageCalls).toHaveLength(2);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage filter changed while inactive loads the new view on return", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const next = query("2026-10-30T22:00:00Z", "2026-10-30T23:00:00Z");
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(1).request_id]);
      active.value = false;
      flow.setFilters({ ...next, provider: { mode: "key", key: "a" } }, true);
      // The previous view is preserved while the page cannot read.
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(1).request_id]);

      wire.summary(q => json(summary(EPOCH, ID1, q)));
      wire.page(q => json(page(EPOCH, ID1, q.query, [2], null)));
      active.value = true;
      await flushPromises();
      expect(wire.summaryCalls.at(-1)?.provider).toEqual({ mode: "key", key: "a" });
      expect(flow.summaryQueryIdentity.value).toBe(ID1);
      expect(flow.listQueryIdentity.value).toBe(ID1);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
      expect(flow.phase.value).toBe("ready");
    } finally {
      wrapper.unmount();
    }
  });

  it("usage retries a failed initial first page with a new summary and list", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.page(() => new Response("{}", { status: 503 }));
    const { flow, wrapper } = await mountFlow(wire);
    try {
      expect(flow.summary.value).not.toBeNull();
      expect(flow.listResolvedQuery.value).toBeNull();
      expect(wire.pageCalls).toHaveLength(1);

      wire.summary(() => json(summary(EPOCH, ID1, query())));
      wire.page(() => json(page(EPOCH, ID1, query(), [2])));
      await vi.advanceTimersByTimeAsync(30000);
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBe(ID1);
      expect(flow.listQueryIdentity.value).toBe(ID1);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage keeps the previous pair when a new filter's first page fails and retries both reads", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper } = await mountFlow(wire);
    const filter: UsageQuery = { ...query(), provider: { mode: "key", key: "a" } };
    try {
      wire.summary(() => json(summary(EPOCH, ID1, filter)));
      wire.page(() => new Response("{}", { status: 503 }));
      flow.setFilters(filter, true);
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBe(ID0);
      expect(flow.listQueryIdentity.value).toBe(ID0);
      expect(flow.viewCurrent.value).toBe(false);
      expect(flow.captureExportScope()).toMatchObject({ source: "summary", query_identity: ID1 });

      const firstPage = deferred<Response>();
      wire.summary(() => json(summary(EPOCH, ID2, filter)));
      wire.page(() => firstPage.promise);
      await vi.advanceTimersByTimeAsync(30000);
      expect(flow.summaryQueryIdentity.value).toBe(ID0);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(1).request_id]);

      firstPage.resolve(json(page(EPOCH, ID2, filter, [2])));
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBe(ID2);
      expect(flow.listQueryIdentity.value).toBe(ID2);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(2).request_id]);
      expect(flow.viewCurrent.value).toBe(true);
    } finally {
      wrapper.unmount();
    }
  });

  it("usage failed manual refresh leaves the list unestablished across reactivation", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, active } = await mountFlow(wire);
    try {
      expect(flow.listResolvedQuery.value).not.toBeNull();
      wire.summary(() => new Response("{}", { status: 503 }));
      await flow.refresh();
      expect(flow.rows.value).toEqual([]);
      expect(flow.listResolvedQuery.value).toBeNull();
      expect(flow.phase.value).toBe("stale");
      const pageCalls = wire.pageCalls.length;

      wire.page(() => json(page(EPOCH, ID0, query(), [8], null)));
      active.value = false;
      active.value = true;
      await flushPromises();
      expect(wire.pageCalls.length).toBe(pageCalls);
      expect(flow.listResolvedQuery.value).toBeNull();
      expect(flow.rows.value).toEqual([]);
    } finally {
      wrapper.unmount();
    }
  });
});

describe("usage summary advance and export scope", () => {
  it("usage summary advance preserves list cursor scope", async () => {
    vi.useFakeTimers();
    const page1 = page(EPOCH, ID0, query("2026-10-30T23:00:00Z", "2026-10-31T00:00:00Z"), [1], "c0");
    const page2 = page(EPOCH, ID0, query("2026-10-30T23:00:00Z", "2026-10-31T00:00:00Z"), [2], null);
    const newSummary = summary(EPOCH, ID1, query("2026-10-30T23:00:00Z", "2026-10-31T00:30:00Z"));
    const wire = serve();
    wire.page(q => q.cursor ? json(page2) : json(page1));
    const { flow, wrapper } = await mountFlow(wire);
    wire.summary(() => json(newSummary));
    await vi.advanceTimersByTimeAsync(30000);
    await flushPromises();
    expect(wire.pageCalls).toHaveLength(1);
    expect(flow.summaryQueryIdentity.value).toBe(newSummary.query_identity);

    wire.page(q => {
      expect(q.query).toEqual(page1.resolved_query);
      expect(q.cursor).toBe(page1.next_cursor);
      return json(page2);
    });
    await flow.loadNext();
    expect(wire.pageCalls.at(-1)?.query).toEqual(page1.resolved_query);
    expect(wire.pageCalls.at(-1)?.cursor).toBe(page1.next_cursor);
    expect(flow.listQueryIdentity.value).toBe(page1.query_identity);
    expect(flow.summaryQueryIdentity.value).toBe(newSummary.query_identity);
    expect(flow.listReadStarted.value).toBe(page1.read_started);
    expect(flow.listReadFinished.value).toBe(page1.read_finished);
    expect(flow.rows.value.map(r => r.request.request_id)).toEqual([...page1.items, ...page2.items].map(r => r.request.request_id));
    expect(flow.listReadStarted.value).toBe(page1.read_started);
    expect(flow.listReadFinished.value).toBe(page1.read_finished);
    wrapper.unmount();
  });

  it("usage export scope deep copies the list, preserves it across refresh, and falls back to summary", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const firstPage = page(EPOCH, ID0, query(), [], null);
    wire.page(() => json(firstPage));
    const first = await mountFlow(wire);
    const captured = first.flow.captureExportScope();
    expect(captured?.source).toBe("list");
    expect(captured?.query).toEqual(firstPage.resolved_query);
    expect(captured?.read_started).toBe(READ_STARTED);
    expect(captured?.read_finished).toBe(READ_FINISHED);
    expect(captured?.query_identity).toBe(ID0);
    expect(first.flow.rows.value).toEqual([]);

    const copied = JSON.parse(JSON.stringify(captured)) as NonNullable<typeof captured>;
    copied.query.provider = { mode: "key", key: "mutated" };
    expect(first.flow.listResolvedQuery.value?.provider).toEqual({ mode: "all" });

    wire.summary(() => json(summary(EPOCH, ID1, query("2026-10-30T23:00:00Z", "2026-10-31T00:30:00Z"))));
    await vi.advanceTimersByTimeAsync(30000);
    await flushPromises();
    const afterAuto = first.flow.captureExportScope();
    expect(afterAuto?.source).toBe("list");
    expect(afterAuto?.query_identity).toBe(ID0);
    expect(afterAuto?.query).toEqual(firstPage.resolved_query);

    const newSummarized = summary(EPOCH, ID1, query("2026-10-30T23:00:00Z", "2026-10-31T00:30:00Z"));
    const newFirstPage = page(EPOCH, ID1, newSummarized.resolved_query, [7], null);
    wire.summary(() => json(newSummarized));
    wire.page(() => json(newFirstPage));
    await first.flow.refresh();
    expect(captured?.query_identity).toBe(ID0);
    expect(captured?.query).toEqual(firstPage.resolved_query);
    const afterRefresh = first.flow.captureExportScope();
    expect(afterRefresh?.source).toBe("list");
    expect(afterRefresh?.query_identity).toBe(ID1);
    expect(afterRefresh?.query).toEqual(newSummarized.resolved_query);
    first.wrapper.unmount();

    const wire2 = serve();
    wire2.summary(() => json(summary()));
    wire2.page(() => new Response("{}", { status: 503 }));
    const second = await mountFlow(wire2);
    await flushPromises();
    expect(second.flow.listResolvedQuery.value).toBeNull();
    const fallback = second.flow.captureExportScope();
    expect(fallback?.source).toBe("summary");
    expect(fallback?.query).toEqual(second.flow.summaryResolvedQuery.value);
    expect(fallback?.query_identity).toBe(ID0);
    second.wrapper.unmount();
  });

  it("usage summary loading covers the first read", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const pending = deferred<Response>();
    wire.summary(() => pending.promise);
    const { flow, wrapper } = await mountFlow(wire);
    expect(flow.summaryLoading.value).toBe(true);
    expect(flow.summary.value).toBeNull();
    expect(flow.phase.value).toBe("loading");
    pending.resolve(json(summary()));
    await flushPromises();
    expect(flow.summaryLoading.value).toBe(false);
    expect(flow.summary.value).not.toBeNull();
    expect(flow.phase.value).toBe("ready");
    wrapper.unmount();
  });

  it("usage summary loading only follows the active request", async () => {
    vi.useFakeTimers();
    const wire = serve();
    const { flow, wrapper, active, snapshot } = await mountFlow(wire);
    try {
      expect(flow.summaryLoading.value).toBe(false);

      const auto = deferred<Response>();
      wire.summary(() => auto.promise);
      await vi.advanceTimersByTimeAsync(30000);
      expect(flow.summaryLoading.value).toBe(true);
      expect(flow.summary.value).not.toBeNull();

      const next = deferred<Response>();
      wire.summary(() => next.promise);
      const refreshed = flow.refresh();
      expect(flow.summaryLoading.value).toBe(true);
      expect(flow.summary.value).not.toBeNull();
      expect(flow.rows.value).toEqual([]);
      auto.resolve(json(summary(EPOCH, ID1)));
      await flushPromises();
      expect(flow.summaryLoading.value).toBe(true);
      wire.page(() => json(page(EPOCH, ID2, query(), [2], null)));
      next.resolve(json(summary(EPOCH, ID2)));
      await refreshed;
      expect(flow.summaryLoading.value).toBe(false);
      expect(flow.summaryQueryIdentity.value).toBe(ID2);

      const stale = deferred<Response>();
      wire.summary(() => stale.promise);
      await vi.advanceTimersByTimeAsync(30000);
      expect(flow.summaryLoading.value).toBe(true);
      stale.resolve(new Response("{}", { status: 503 }));
      await flushPromises();
      expect(flow.summaryLoading.value).toBe(false);
      expect(flow.phase.value).toBe("stale");
      expect(flow.summary.value).not.toBeNull();

      const leave = deferred<Response>();
      wire.summary(() => leave.promise);
      await vi.advanceTimersByTimeAsync(30000);
      expect(flow.summaryLoading.value).toBe(true);
      active.value = false;
      expect(flow.summaryLoading.value).toBe(false);
      leave.resolve(json(summary(EPOCH, ID3)));
      await flushPromises();
      expect(flow.summaryLoading.value).toBe(false);
      expect(flow.summaryQueryIdentity.value).toBe(ID2);

      const disconnect = deferred<Response>();
      wire.summary(() => disconnect.promise);
      active.value = true;
      expect(flow.summaryLoading.value).toBe(true);
      snapshot.value = null;
      expect(flow.summaryLoading.value).toBe(false);
      await flushPromises();
      expect(flow.summaryLoading.value).toBe(false);
      disconnect.resolve(json(summary(EPOCH, ID4)));
      await flushPromises();
      expect(flow.summaryQueryIdentity.value).toBeNull();
    } finally {
      wrapper.unmount();
    }
  });

  it("usage filter edits reactively invalidate a summary export even without a settled list", async () => {
    vi.useFakeTimers();
    const wire = serve();
    wire.page(() => new Response("{}", { status: 503 }));
    const { flow, wrapper } = await mountFlow(wire);
    const scope = computed(flow.captureExportScope);
    expect(scope.value?.source).toBe("summary");
    flow.setFilters({ ...query("2026-10-30T22:00:00Z", "2026-10-30T23:00:00Z"), provider: { mode: "key", key: "a" } });
    expect(scope.value).toBeNull();
    const pending = deferred<Response>();
    wire.summary(() => pending.promise);
    await vi.advanceTimersByTimeAsync(251);
    expect(scope.value).toBeNull();
    pending.resolve(json(summary(EPOCH, ID1, { ...query("2026-10-30T22:00:00Z", "2026-10-30T23:00:00Z"), provider: { mode: "key", key: "a" } })));
    await flushPromises();
    const restored = scope.value;
    expect(restored?.source).toBe("summary");
    expect(restored?.query.provider).toEqual({ mode: "key", key: "a" });
    wrapper.unmount();
  });

  it("usage view cache recalls a settled filter before its stale refresh returns", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-11-01T12:00:00Z"));
    const wire = serve();
    const seven = query("2026-10-24T00:00:00Z", "2026-10-31T00:00:00Z", "day");
    const sevenSummary = (input: number) => summary(EPOCH, ID1, seven, READ_STARTED, READ_FINISHED, input);
    const todaySummary = summary(EPOCH, ID0, query("2026-10-30T23:00:00Z", "2026-10-31T00:00:00Z"), READ_STARTED, READ_FINISHED, 100);
    let refresh: ReturnType<typeof deferred<Response>> | null = null;
    wire.summary(q => {
      if (q.time.kind === "7d") return refresh === null ? json(sevenSummary(700)) : refresh.promise;
      return json(todaySummary);
    });
    wire.page(q => {
      const isSeven = q.query.time.from === seven.time.from;
      return json(page(EPOCH, isSeven ? ID1 : ID0, q.query, [isSeven ? 7 : 1], null));
    });
    const time = (kind: "today" | "7d"): UsageQuery["time"] => ({ kind, timezone: "UTC" });
    const { flow, wrapper } = await mountFlow(wire);
    try {
      expect(flow.summary.value?.metrics.input.value).toBe(100);
      flow.setFilters({ ...query(), time: time("7d") }, true);
      await flushPromises();
      expect(flow.summary.value?.metrics.input.value).toBe(700);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(7).request_id]);

      // Age the cached views without firing the auto-refresh timer.
      vi.setSystemTime(Date.now() + 31_000);
      flow.setFilters({ ...query(), time: time("today") }, true);
      await flushPromises();
      expect(flow.summary.value?.metrics.input.value).toBe(100);

      refresh = deferred<Response>();
      flow.setFilters({ ...query(), time: time("7d") }, true);
      // The cached 7d summary and first page are applied synchronously, before
      // the background refresh can answer.
      expect(flow.summary.value?.metrics.input.value).toBe(700);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(7).request_id]);
      await flushPromises();
      expect(wire.summaryCalls.at(-1)?.time.kind).toBe("7d");
      expect(flow.summary.value?.metrics.input.value).toBe(700);

      refresh.resolve(json(sevenSummary(777)));
      await flushPromises();
      expect(flow.summary.value?.metrics.input.value).toBe(777);
      expect(flow.rows.value.map(r => r.request.request_id)).toEqual([request(7).request_id]);
    } finally {
      wrapper.unmount();
    }
  });
});

describe("usage native transport and error classification", () => {
  // Exact Go response bodies pinned by internal/control/usage_test.go
  // TestUsageConfigErrorWire. These are server-side content only; the WebView
  // never receives them directly.
  const GO_ERROR_BODIES = {
    400: '{"error":{"code":"invalid_cursor","message":""}}\n',
    409: '{"error":{"code":"usage_cursor_expired","message":""}}\n',
    503: '{"error":{"code":"usage_unavailable","message":""}}\n',
  } as const;
  // Exact native event bodies produced by apps/gui/src-tauri/src/control/usage.rs
  // validate_error_body. Rust tests pin the projection from GO_ERROR_BODIES to
  // this code-only envelope; this TS double only supplies the already-sanitized
  // native shape, so no TS assertion pretends to execute Rust.
  const NATIVE_ERROR_BODIES = {
    400: '{"error":{"code":"invalid_cursor"}}',
    409: '{"error":{"code":"usage_cursor_expired"}}',
    503: '{"error":{"code":"usage_unavailable"}}',
  } as const;
  // Rich ConfigError body from the Rust sanitizer test; Rust projects it to
  // NATIVE_RICH_ERROR_BODY before any TS code sees it.
  const GO_RICH_ERROR_BODY = '{"error":{"code":"invalid_request","message":"SECRET message /private/config","path":"request","reason":"SECRET reason token"}}';
  const NATIVE_RICH_ERROR_BODY = '{"error":{"code":"invalid_request"}}';

  function responseEvents(status: number, body?: string): ControlEvent[] {
    const events: ControlEvent[] = [{ kind: "head", status }];
    if (body !== undefined) events.push({ kind: "chunk", base64: btoa(body) });
    events.push({ kind: "end" });
    return events;
  }

  // Manual channel helper for direct client calls: the test sends the exact
  // native event sequence that usage_transfer emits.
  function nativeClient() {
    let send!: (event: ControlEvent) => void;
    let resolveId!: (id: string) => void;
    const opens: Record<string, unknown>[] = [];
    const transport = createTauriFetch({
      channel: handler => { send = handler; return {}; },
      invoke: (command, args) => {
        if (command === "control_cancel") return Promise.resolve();
        opens.push(args ?? {});
        return new Promise<string>(resolve => { resolveId = resolve; });
      },
    });
    return {
      transport, opens,
      finish(status: number, body?: string) {
        for (const event of responseEvents(status, body)) send(event);
        resolveId("1");
      },
      fail(code: string) {
        send({ kind: "error", code });
        resolveId("1");
      },
    };
  }

  // Automatic native double for useUsage: every control_open is answered with
  // the route-appropriate Head/Chunk/End sequence in a microtask.
  type NativeRoute = { kind?: string; query?: unknown };
  function nativeFlow(reply: (route: NativeRoute, index: number) => ControlEvent[]) {
    const opens: Record<string, unknown>[] = [];
    const handlers: ((event: ControlEvent) => void)[] = [];
    const transport = createTauriFetch({
      channel: handler => { handlers.push(handler); return {}; },
      invoke: (command, args) => {
        if (command === "control_cancel") return Promise.resolve();
        opens.push(args ?? {});
        const index = opens.length - 1;
        return new Promise<string>(resolve => {
          queueMicrotask(() => {
            const route = (opens[index]?.route ?? {}) as NativeRoute;
            // These cases exercise the direct summary/page error paths; an old
            // Core without the cache route falls back exactly like production.
            const events = route.kind === "usage_cache" ? responseEvents(404, NATIVE_ERROR_BODIES[400]) : reply(route, index);
            for (const event of events) handlers[index]!(event);
            resolve(String(index + 1));
          });
        });
      },
    });
    return { transport, opens };
  }

  function options(h: ReturnType<typeof nativeClient>) {
    return { baseUrl: CONTROL_URL, token: "rust-owned", fetch: h.transport.fetch, signal: new AbortController().signal };
  }

  async function rejectWith(run: (h: ReturnType<typeof nativeClient>) => Promise<unknown>, status: number, body?: string) {
    const h = nativeClient();
    const pending = run(h);
    expect(h.opens).toHaveLength(1);
    h.finish(status, body);
    return pending.then(
      () => { throw new Error("expected rejection"); },
      error => error as unknown,
    );
  }

  async function mountNativeFlow(fetch: FetchLike) {
    let flow!: UsageFlow;
    const snapshot = ref(fixtureSnapshot()), active = ref(true);
    const wrapper = mount(defineComponent({
      setup() {
        flow = useUsage(snapshot, active, fetch);
        return () => h("div");
      },
    }));
    await flushPromises();
    return { flow, wrapper, snapshot, active };
  }

  it.each([
    [400, "invalid_cursor"],
    [409, "usage_cursor_expired"],
    [503, "usage_unavailable"],
  ] as const)("maps the Go %i %s usage error to HttpError with only its status", async (status, code) => {
    expect(GO_ERROR_BODIES[status]).toContain(`"code":"${code}"`);
    expect(JSON.parse(NATIVE_ERROR_BODIES[status])).toEqual({ error: { code } });
    const error = await rejectWith(h => readUsageSummary(options(h), query()), status, NATIVE_ERROR_BODIES[status]);
    expect(error).toBeInstanceOf(HttpError);
    expect(error).not.toBeInstanceOf(AuthError);
    expect(error).toMatchObject({ name: "HttpError", status, message: `http_${status}` });
    expect((error as HttpError).detail).toBeUndefined();
  });

  it("classifies the page cursor and calendar routes by HTTP status too", async () => {
    const cursorError = await rejectWith(
      h => queryUsageRequests(options(h), { query: query(), limit: 50, cursor: "cursor-1" }),
      409, NATIVE_ERROR_BODIES[409],
    );
    expect(cursorError).toMatchObject({ name: "HttpError", status: 409 });
    expect(cursorError).not.toBeInstanceOf(AuthError);

    const calendarError = await rejectWith(
      h => readUsageCalendar(options(h), { timezone: "UTC", endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } }),
      503, NATIVE_ERROR_BODIES[503],
    );
    expect(calendarError).toMatchObject({ name: "HttpError", status: 503 });
    expect(calendarError).not.toBeInstanceOf(AuthError);
  });

  it.each([401, 403] as const)("maps native HTTP %i to AuthError rather than an ordinary HTTP error", async status => {
    const body = status === 401 ? '{"error":{"code":"unauthorized"}}' : '{"error":{"code":"forbidden"}}';
    const error = await rejectWith(h => readUsageSummary(options(h), query()), status, body);
    expect(error).toBeInstanceOf(AuthError);
    expect(error).not.toBeInstanceOf(HttpError);
    expect(error).toMatchObject({ name: "AuthError", status, message: "authentication_required" });
  });

  it("passes through only the sanitized code-only native error envelope", async () => {
    const h = nativeClient();
    const pending = h.transport.fetch(CONTROL_URL + "/api/v3/usage/summary", {
      method: "POST",
      headers: {},
      signal: new AbortController().signal,
      body: JSON.stringify(query()),
    });
    expect(h.opens[0]?.route).toMatchObject({ kind: "usage_summary" });
    h.finish(400, NATIVE_RICH_ERROR_BODY);
    const response = await pending;
    const body = await new Response(response.body!).text();
    expect(response.status).toBe(400);
    expect(JSON.parse(body)).toEqual({ error: { code: "invalid_request" } });
    expect(body).toBe(NATIVE_RICH_ERROR_BODY);
    expect(body).not.toMatch(/message|path|reason|SECRET|\/private/);
    // The Go body this native shape derives from is richer; Rust sanitizer
    // tests own that projection, while this boundary test owns what TS sees.
    expect(GO_RICH_ERROR_BODY).toContain("SECRET");
    expect(GO_RICH_ERROR_BODY).toContain('"path"');
    expect(GO_RICH_ERROR_BODY).toContain('"reason"');
    expect(GO_ERROR_BODIES[400]).toContain('"message"');
  });

  it("keeps an old native config_invalid event as an ordinary Error", async () => {
    const h = nativeClient();
    const pending = readUsageSummary(options(h), query());
    expect(h.opens).toHaveLength(1);
    h.fail("config_invalid");
    const error = await pending.then(
      () => { throw new Error("expected rejection"); },
      cause => cause as unknown,
    );
    expect(error).toBeInstanceOf(Error);
    expect(error).not.toBeInstanceOf(HttpError);
    expect(error).not.toBeInstanceOf(AuthError);
    expect((error as Error).message).toBe("config_invalid");
  });

  it.each([
    [400, "invalid_cursor", "用量筛选无效"],
    [409, "usage_cursor_expired", "用量日缓存尚未准备好，请稍后刷新。"],
    [503, "usage_unavailable", "用量读取暂不可用"],
  ] as const)("shows the usage UI message for native HTTP %i", async (status, code, message) => {
    const h = nativeFlow(() => responseEvents(status, `{"error":{"code":"${code}"}}`));
    const { flow, wrapper } = await mountNativeFlow(h.transport.fetch);
    try {
      expect(h.opens.some(open => (open.route as NativeRoute).kind === "usage_summary")).toBe(true);
      expect(flow.phase.value).toBe("error");
      expect(flow.summary.value).toBeNull();
      expect(flow.rows.value).toEqual([]);
      expect(flow.error.value).toBe(message);
    } finally {
      wrapper.unmount();
    }
  });

  it("clears the usage cursor and keeps rows when a native list read returns HTTP 409", async () => {
    let pages = 0;
    const h = nativeFlow(route => {
      if (route.kind === "usage_summary") return responseEvents(200, JSON.stringify(summary()));
      if (route.kind === "usage_query") {
        pages++;
        return pages === 1
          ? responseEvents(200, JSON.stringify(page(EPOCH, ID0, query(), [1], "cursor-1")))
          : responseEvents(409, NATIVE_ERROR_BODIES[409]);
      }
      return [{ kind: "error", code: "io" }];
    });
    const { flow, wrapper } = await mountNativeFlow(h.transport.fetch);
    try {
      expect(flow.rows.value.map(row => row.request.request_id)).toEqual([request(1).request_id]);
      expect(flow.nextCursor.value).toBe("cursor-1");
      await flow.loadNext();
      expect(flow.rows.value.map(row => row.request.request_id)).toEqual([request(1).request_id]);
      expect(flow.nextCursor.value).toBeNull();
      expect(flow.phase.value).toBe("stale");
      expect(flow.error.value).toBe("用量游标已失效，请刷新");
    } finally {
      wrapper.unmount();
    }
  });

  it.each([401, 403] as const)("latches auth_error for native HTTP %i through the usage flow", async status => {
    const body = status === 401 ? '{"error":{"code":"unauthorized"}}' : '{"error":{"code":"forbidden"}}';
    const h = nativeFlow(() => responseEvents(status, body));
    const { flow, wrapper } = await mountNativeFlow(h.transport.fetch);
    try {
      expect(flow.phase.value).toBe("auth_error");
      expect(flow.summary.value).toBeNull();
      expect(flow.rows.value).toEqual([]);
      expect(flow.error.value).toBe("控制连接认证失败，请重新连接");
    } finally {
      wrapper.unmount();
    }
  });

  it("keeps a genuine invalid native body as a generic usage failure", async () => {
    const h = nativeFlow(() => [{ kind: "error", code: "config_invalid" }]);
    const { flow, wrapper } = await mountNativeFlow(h.transport.fetch);
    try {
      expect(flow.phase.value).toBe("error");
      expect(flow.summary.value).toBeNull();
      expect(flow.rows.value).toEqual([]);
      expect(flow.error.value).toBe("用量暂不可用");
    } finally {
      wrapper.unmount();
    }
  });
});

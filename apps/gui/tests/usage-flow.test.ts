// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import type { UsageExportScope, UsageMetrics, UsagePageQuery, UsageQuery, UsageRequestRow, UsageSummary } from "../src/control/usage-types";
import type { UsageFlow } from "../src/composables/useUsage";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";

const native = vi.hoisted(() => ({
  invoke: vi.fn(),
  handlers: [] as ((event: unknown) => void)[],
}));
vi.mock("@tauri-apps/api/core", () => ({
  invoke: native.invoke,
  Channel: class { constructor(handler: (event: unknown) => void) { native.handlers.push(handler); } },
}));

import { UsageHost } from "./usage-host";
import { usageRangeText } from "../src/control/usage-display";
import HistoryRequests from "../src/pages/HistoryRequests.vue";

const EPOCH = "epoch-usage-flow";
const PAGE_LIMIT = 50;
const UI_CAP = 500;
const AVAILABLE_ROWS = 700;

interface FixtureMeta {
  query_identity: string;
  resolved_from: string;
  resolved_to: string;
  timezone: string;
  read_started: string;
  read_finished: string;
  resolved_query: UsageQuery;
}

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

function resolvedQuery(from: string, to: string, timezone = "UTC"): UsageQuery {
  return {
    time: { kind: "custom", timezone, from, to },
    endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, bucket: "hour", sort: "tokens",
  };
}

function fixtureMeta(identity: string, from: string, to: string, readStarted: string, readFinished: string,
  timezone = "UTC", queryFrom = from, queryTo = to): FixtureMeta {
  return {
    query_identity: identity,
    resolved_from: from,
    resolved_to: to,
    timezone,
    read_started: readStarted,
    read_finished: readFinished,
    resolved_query: resolvedQuery(queryFrom, queryTo, timezone),
  };
}

// The initial and refreshed reads deliberately differ in identity, resolved
// range and read times. The automatic summary is the new local day after the
// initial list range crossed local midnight; the pending export/list must keep
// only the initial list copy.
const LIST_TZ = "America/New_York";
const INITIAL_SUMMARY = fixtureMeta("1".repeat(64), "2026-11-01T03:30:00Z", "2026-11-01T04:30:00Z", "2026-11-01T04:30:01Z", "2026-11-01T04:30:02Z", LIST_TZ, "2026-10-31T23:30:00-04:00", "2026-11-01T00:30:00-04:00");
const INITIAL_LIST = fixtureMeta("1".repeat(64), "2026-11-01T03:30:00Z", "2026-11-01T04:30:00Z", "2026-11-01T04:30:03Z", "2026-11-01T04:30:04Z", LIST_TZ, "2026-10-31T23:30:00-04:00", "2026-11-01T00:30:00-04:00");
const AUTO_SUMMARY = fixtureMeta("2".repeat(64), "2026-11-01T04:00:00Z", "2026-11-01T05:00:00Z", "2026-11-01T05:00:01Z", "2026-11-01T05:00:02Z", LIST_TZ, "2026-11-01T00:00:00-04:00", "2026-11-01T01:00:00-04:00");
const MANUAL_SUMMARY = fixtureMeta("3".repeat(64), "2026-10-31T02:00:00Z", "2026-10-31T04:00:00Z", "2026-10-31T04:01:01Z", "2026-10-31T04:01:02Z");
const MANUAL_LIST = fixtureMeta("3".repeat(64), "2026-10-31T02:00:00Z", "2026-10-31T04:00:00Z", "2026-10-31T04:01:03Z", "2026-10-31T04:01:04Z");
const LIST_REFRESH_SUMMARY = fixtureMeta("4".repeat(64), "2026-10-31T01:00:00Z", "2026-10-31T04:00:00Z", "2026-10-31T04:02:01Z", "2026-10-31T04:02:02Z");
const LIST_REFRESH_LIST = fixtureMeta("4".repeat(64), "2026-10-31T01:00:00Z", "2026-10-31T04:00:00Z", "2026-10-31T04:02:03Z", "2026-10-31T04:02:04Z");

function summaryRaw(meta: FixtureMeta): UsageSummary {
  return {
    server_epoch: EPOCH,
    query_identity: meta.query_identity,
    resolved_from: meta.resolved_from,
    resolved_to: meta.resolved_to,
    timezone: meta.timezone,
    read_started: meta.read_started,
    read_finished: meta.read_finished,
    resolved_query: meta.resolved_query,
    approx: false,
    cache: { timezone: meta.timezone, stats_version: 1, data_version: "v1" },
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    metrics: metrics(),
    series: [],
    providers: { items: [], availability: "empty" },
    models: { items: [], availability: "empty" },
    endpoints: { items: [], availability: "empty" },
  };
}

function rowRaw(id: number): UsageRequestRow {
  return {
    request: requestFixture(id),
    matching_units: [
      { number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", dispatch_started: true, evidence_source: "observed" },
    ],
    metrics: metrics(),
    logical_elapsed_ms: 60_000,
    logical_elapsed_availability: "available",
  };
}

function pageRaw(meta: FixtureMeta, items: UsageRequestRow[], next: string | null) {
  return {
    server_epoch: EPOCH,
    query_identity: meta.query_identity,
    resolved_from: meta.resolved_from,
    resolved_to: meta.resolved_to,
    timezone: meta.timezone,
    read_started: meta.read_started,
    read_finished: meta.read_finished,
    resolved_query: meta.resolved_query,
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    items,
    next_cursor: next,
  };
}

function json(value: unknown): Response {
  return new Response(JSON.stringify(value));
}

function serveUsage() {
  const summaryBodies: UsageQuery[] = [];
  const pageBodies: UsagePageQuery[] = [];
  const summaryMetas = [INITIAL_SUMMARY, AUTO_SUMMARY, MANUAL_SUMMARY, LIST_REFRESH_SUMMARY];
  const firstPageMetas = [INITIAL_LIST, MANUAL_LIST, LIST_REFRESH_LIST];
  let summaryIndex = 0, firstPageIndex = 0;
  const fetch: FetchLike = async (url, init) => {
    if (url.endsWith("/api/v3/usage/summary")) {
      const heatBody = JSON.parse(String(init.body)) as { time: { kind: string }; bucket: string };
      if (heatBody.time.kind === "14d" && heatBody.bucket === "day") return new Response("", { status: 503 });
      summaryBodies.push(JSON.parse(String(init.body)) as UsageQuery);
      const meta = summaryMetas[Math.min(summaryIndex, summaryMetas.length - 1)]!;
      summaryIndex++;
      return json(summaryRaw(meta));
    }
    if (url.endsWith("/api/v3/usage/requests/query")) {
      const body = JSON.parse(String(init.body)) as UsagePageQuery;
      pageBodies.push(body);
      if (body.cursor === "" || body.cursor === undefined) {
        const meta = firstPageMetas[Math.min(firstPageIndex, firstPageMetas.length - 1)]!;
        firstPageIndex++;
        const items = Array.from({ length: PAGE_LIMIT }, (_, offset) => rowRaw(offset + 1));
        return json(pageRaw(meta, items, "1"));
      }
      const pageIndex = Number(body.cursor);
      if (!Number.isSafeInteger(pageIndex) || pageIndex < 1 || pageIndex >= AVAILABLE_ROWS / PAGE_LIMIT) return new Response("", { status: 400 });
      const start = pageIndex * PAGE_LIMIT;
      const items = Array.from({ length: Math.min(PAGE_LIMIT, AVAILABLE_ROWS - start) }, (_, offset) => rowRaw(start + offset + 1));
      const next = start + PAGE_LIMIT < AVAILABLE_ROWS ? String(pageIndex + 1) : null;
      return json(pageRaw(INITIAL_LIST, items, next));
    }
    return new Response("", { status: 404 });
  };
  return { fetch, summaryBodies, pageBodies };
}

function expectFixedExportScope(actual: Record<string, unknown>, expected: UsageExportScope): void {
  expect(actual).toEqual(expected);
  expect(actual).not.toBe(expected);
  expect(Object.keys(actual).sort()).toEqual(["query", "query_identity", "read_finished", "read_started", "server_epoch", "source"]);
  const query = actual.query as Record<string, unknown>;
  expect(query.cursor).toBeUndefined();
  expect(query.limit).toBeUndefined();
  expect(query.page_limit).toBeUndefined();
  expect(query.rows).toBeUndefined();
  expect(Object.keys(query).sort()).toEqual(Object.keys(expected.query).sort());
  const wire = JSON.stringify(actual);
  expect(wire).not.toContain("request_id");
  expect(wire).not.toContain("\"cursor\"");
  expect(wire).not.toContain("\"limit\"");
  expect(wire).not.toContain("page_limit");
  expect(wire).not.toContain("pageLimit");
  expect(wire).not.toContain("\"rows\"");
  expect(wire).not.toContain("500");
}

const wrappers: ReturnType<typeof mount>[] = [];
function mountUsage(fetch: FetchLike) {
  const wrapper = mount(UsageHost, {
    attachTo: document.body,
    props: { snapshot: { ...hotSnapshotFixture(), server_epoch: EPOCH } as Snapshot, connected: true, active: true, fetch },
  });
  wrappers.push(wrapper);
  return wrapper;
}

async function loadNext(wrapper: ReturnType<typeof mount>) {
  const button = wrapper.findAll("button").find(item => item.text() === "加载更多");
  expect(button).toBeDefined();
  await button!.trigger("click");
  await flushPromises();
}

beforeEach(() => {
  native.handlers.splice(0);
  native.invoke.mockReset();
});

afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
  vi.useRealTimers();
});

describe("usage flow", () => {
  it("usage flow >500 export is native and query-bound", async () => {
    vi.useFakeTimers();
    const fixture = serveUsage();
    const starts: { scope: Record<string, unknown> }[] = [];
    const cancels: { id: string }[] = [];
    let finishFirstStart!: (value: unknown) => void;
    native.invoke.mockImplementation(async (command: string, args?: Record<string, unknown>) => {
      if (command === "usage_export_start") {
        starts.push(args as { scope: Record<string, unknown> });
        if (starts.length === 1) return new Promise(resolve => { finishFirstStart = resolve; });
        return { kind: "started", id: "b".repeat(32) };
      }
      if (command === "usage_export_cancel") { cancels.push(args as { id: string }); return; }
      throw "io";
    });

    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    for (let page = 1; page < UI_CAP / PAGE_LIMIT; page++) await loadNext(wrapper);
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(UI_CAP);
    expect(fixture.pageBodies).toHaveLength(UI_CAP / PAGE_LIMIT);
    expect(wrapper.text()).toContain("已显示 500 条");

    // The mock still has 200 more rows. The UI cap must stop without an 11th
    // fetch and must hide the manual "load next" control, not treat the mock as
    // exhausted. Directly invoking the composable's manual load is also a no-op.
    const flow = wrapper.findComponent(HistoryRequests).props("usageFlow") as UsageFlow;
    expect(flow.nextCursor.value).toBe("10");
    expect(flow.hasMore.value).toBe(false);
    expect(wrapper.findAll("button").filter(item => item.text() === "加载更多")).toHaveLength(0);
    await flow.loadNext();
    await flushPromises();
    expect(fixture.pageBodies).toHaveLength(UI_CAP / PAGE_LIMIT);
    expect(fixture.pageBodies.some(body => body.cursor === "10")).toBe(false);

    const captured: UsageExportScope = {
      query: JSON.parse(JSON.stringify(INITIAL_LIST.resolved_query)) as UsageQuery,
      query_identity: INITIAL_LIST.query_identity,
      server_epoch: EPOCH,
      source: "list",
      read_started: INITIAL_LIST.read_started,
      read_finished: INITIAL_LIST.read_finished,
    };
    await wrapper.get("[data-export-start]").trigger("click");
    await flushPromises();
    expect(starts).toHaveLength(1);
    expectFixedExportScope(starts[0]!.scope, captured);

    const listRange = (list: typeof INITIAL_LIST) => usageRangeText(list.resolved_query.time.from!, list.resolved_query.time.to!, list.timezone, false);
    const summaryRange = (value: typeof INITIAL_SUMMARY) => usageRangeText(value.resolved_from, value.resolved_to, value.timezone, true);

    await vi.advanceTimersByTimeAsync(30_000);
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(2);
    expect(fixture.pageBodies).toHaveLength(UI_CAP / PAGE_LIMIT);
    expect(flow.summaryQueryIdentity.value).toBe(AUTO_SUMMARY.query_identity);
    expect(flow.listQueryIdentity.value).toBe(INITIAL_LIST.query_identity);
    expect(wrapper.get("[data-usage-overview-range]").text()).toContain(summaryRange(AUTO_SUMMARY));
    expect(wrapper.get("[data-usage-list-scope]").text()).toContain(listRange(INITIAL_LIST));
    expect(starts).toHaveLength(1);

    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(3);
    expect(fixture.pageBodies).toHaveLength(UI_CAP / PAGE_LIMIT + 1);
    expect(fixture.pageBodies.at(-1)!.query).toEqual(MANUAL_SUMMARY.resolved_query);
    expect(flow.summaryQueryIdentity.value).toBe(MANUAL_SUMMARY.query_identity);
    expect(flow.listQueryIdentity.value).toBe(MANUAL_LIST.query_identity);
    expect(flow.listQueryIdentity.value).toBe(flow.summaryQueryIdentity.value);
    expect(wrapper.get("[data-usage-overview-range]").text()).toContain(summaryRange(MANUAL_SUMMARY));
    expect(wrapper.get("[data-usage-list-scope]").text()).toContain(listRange(MANUAL_LIST));
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(PAGE_LIMIT);
    expect(starts).toHaveLength(1);

    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(4);
    expect(fixture.pageBodies).toHaveLength(UI_CAP / PAGE_LIMIT + 2);
    expect(fixture.pageBodies.at(-1)!.query).toEqual(LIST_REFRESH_SUMMARY.resolved_query);
    expect(flow.summaryQueryIdentity.value).toBe(LIST_REFRESH_SUMMARY.query_identity);
    expect(flow.listQueryIdentity.value).toBe(LIST_REFRESH_LIST.query_identity);
    expect(flow.listQueryIdentity.value).toBe(flow.summaryQueryIdentity.value);
    expect(flow.listReadStarted.value).toBe(LIST_REFRESH_LIST.read_started);
    expect(flow.listReadFinished.value).toBe(LIST_REFRESH_LIST.read_finished);
    expect(wrapper.get("[data-usage-overview-range]").text()).toContain(summaryRange(LIST_REFRESH_SUMMARY));
    expect(wrapper.get("[data-usage-list-scope]").text()).toContain(listRange(LIST_REFRESH_LIST));
    expect(starts).toHaveLength(1);

    // A late reserved id still belongs to the original pending export only.
    expect(wrapper.find("[data-export-cancel]").exists()).toBe(false);
    const reserved = "c".repeat(32);
    const firstHandler = native.handlers.at(-1)!;
    firstHandler({ kind: "reserved", id: reserved });
    await flushPromises();
    expect(wrapper.find("[data-export-cancel]").exists()).toBe(true);
    expect(starts).toHaveLength(1);

    await wrapper.get("[data-export-cancel]").trigger("click");
    await flushPromises();
    expect(cancels).toContainEqual({ id: reserved });
    firstHandler({ kind: "cancelled" });
    finishFirstStart({ kind: "cancelled" });
    await flushPromises();
    expect(wrapper.get("[data-export-stage]").attributes("data-export-stage")).toBe("cancelled");
    expect(wrapper.text()).toContain("导出已取消");
    expect(starts).toHaveLength(1);

    // A second export uses the advanced current list scope, while the first
    // native call still holds the original read-time snapshot.
    const advanced: UsageExportScope = {
      query: JSON.parse(JSON.stringify(LIST_REFRESH_LIST.resolved_query)) as UsageQuery,
      query_identity: LIST_REFRESH_LIST.query_identity,
      server_epoch: EPOCH,
      source: "list",
      read_started: LIST_REFRESH_LIST.read_started,
      read_finished: LIST_REFRESH_LIST.read_finished,
    };
    await wrapper.get("[data-export-start]").trigger("click");
    await flushPromises();
    expect(starts).toHaveLength(2);
    expectFixedExportScope(starts[1]!.scope, advanced);
    expectFixedExportScope(starts[0]!.scope, captured);
    native.handlers.at(-1)?.({ kind: "progress", rows: 500, bytes: 4096 });
    await flushPromises();
    native.handlers.at(-1)?.({ kind: "error", code: "export_limit" });
    await flushPromises();
    expect(wrapper.get("[data-export-stage]").attributes("data-export-stage")).toBe("error");
    expect(wrapper.get("[data-export-stage]").text()).toContain("100,000");
    expect(wrapper.get("[data-export-stage]").text()).not.toContain("已导出");
  });

  it("usage fixed list range survives a summary crossing local midnight", async () => {
    vi.useFakeTimers();
    const fixture = serveUsage();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();

    const listScope = () => wrapper.get("[data-usage-list-scope]").text();
    const overviewScope = () => wrapper.get("[data-usage-overview-range]").text();
    const fixedRange = usageRangeText(INITIAL_LIST.resolved_query.time.from!, INITIAL_LIST.resolved_query.time.to!, INITIAL_LIST.timezone, false);
    expect(overviewScope()).toContain(usageRangeText(INITIAL_SUMMARY.resolved_from, INITIAL_SUMMARY.resolved_to, INITIAL_SUMMARY.timezone, true));
    expect(listScope()).toContain(fixedRange);
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(PAGE_LIMIT);

    // The automatic summary moves to the next local day while the list keeps
    // the first read's midnight-crossing range and loaded rows.
    await vi.advanceTimersByTimeAsync(30_000);
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(2);
    expect(overviewScope()).toContain(usageRangeText(AUTO_SUMMARY.resolved_from, AUTO_SUMMARY.resolved_to, AUTO_SUMMARY.timezone, true));
    expect(listScope()).toContain(fixedRange);
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(PAGE_LIMIT);

    await loadNext(wrapper);
    const next = fixture.pageBodies.at(-1)!;
    expect(next.cursor).toBe("1");
    expect(next.query).toEqual(INITIAL_LIST.resolved_query);
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(PAGE_LIMIT * 2);
    expect(listScope()).toContain(fixedRange);
  });

  it("usage shows no range before the first read", async () => {
    const pending: FetchLike = () => new Promise<Response>(() => {});
    const wrapper = mountUsage(pending);
    expect(wrapper.find("[data-usage-list-scope]").exists()).toBe(false);
    expect(wrapper.find("[data-usage-overview-range]").exists()).toBe(false);
  });
});

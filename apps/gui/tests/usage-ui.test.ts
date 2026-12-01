// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import type { FetchLike } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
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
import UsageHeatmap from "../src/components/UsageHeatmap.vue";
import UsageOverview from "../src/components/UsageOverview.vue";
import usageOverviewSource from "../src/components/UsageOverview.vue?raw";
import HistoryRequests from "../src/pages/HistoryRequests.vue";
import RequestDecision from "../src/components/RequestDecision.vue";
import { decodeExportEvent } from "../src/transport/usage-export";
import { usageLocalInputInZone } from "../src/control/usage-display";
import type { HistoryDetail } from "../src/control/history-client";
import type { UsageMetrics, UsageQuery, UsageSummary } from "../src/control/usage-types";

const EPOCH = "epoch-usage-test";
const QID = "a".repeat(64);
const TZ = "America/New_York";
const FROM = "2026-10-31T04:00:00Z";
const TO = "2026-10-31T05:00:00Z";
const LIST_READ_STARTED = "2026-10-31T04:00:01Z";
const LIST_READ_FINISHED = "2026-10-31T04:00:02Z";
const SUMMARY_READ_STARTED = "2026-10-31T03:59:59Z";
const SUMMARY_READ_FINISHED = "2026-10-31T04:00:00Z";
const HOUR = 60 * 60 * 1000;

type MetricOverride = Partial<UsageMetrics["logical_requests"]>;

function metric(value: number | null, availability: UsageMetrics["logical_requests"]["availability"] = value === null ? "unknown" : "available", known?: number, candidate = 2, unknown?: number) {
  const knownSamples = known ?? (availability === "empty" ? 0 : candidate);
  const unknownSamples = unknown ?? candidate - knownSamples;
  return { value, known_samples: knownSamples, candidate_samples: candidate, unknown_samples: unknownSamples, availability };
}

function metrics(overrides: Partial<Record<keyof UsageMetrics, MetricOverride>> = {}): UsageMetrics {
  const base: UsageMetrics = {
    logical_requests: metric(2), completed: metric(2), failed: metric(0), cancelled: metric(0), interrupted: metric(0), inflight: metric(0),
    retry_succeeded: metric(1), retry_unknown: metric(0),
    dispatch_confirmed: metric(2), dispatch_false: metric(1), dispatch_unknown: metric(1), dispatch_coverage: metric(2 / 3, "partial", 2, 3, 1),
    attempt_failed: metric(1), attempt_cancelled: metric(0), attempt_interrupted: metric(0),
    input: metric(100, "partial", 1, 2, 1), output: metric(20), cached: metric(10), known_tokens: metric(120, "partial", 1, 2, 1),
    input_output_coverage: metric(0.5, "partial", 1, 2, 1), cache_rate: metric(0.1, "partial", 1, 2, 1),
    logical_elapsed: metric(60_000), attempt_ttft: metric(120), throughput: metric(42.5),
  };
  return { ...base, ...overrides } as UsageMetrics;
}

function resolvedQuery(): UsageQuery {
  return {
    time: { kind: "custom", timezone: TZ, from: "2026-10-31T00:00:00-04:00", to: "2026-10-31T01:00:00-04:00" },
    endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, bucket: "hour", sort: "tokens",
  };
}

function rank(selector: UsageSummary["providers"]["items"][number]["selector"], knownTokens: number, input = knownTokens) {
  return {
    selector,
    metrics: {
      logical_requests: 1, dispatch_confirmed: 1, dispatch_false: 0, dispatch_unknown: 0, counts_availability: "available" as const,
      input: metric(input), output: metric(20), cached: metric(10), known_tokens: metric(knownTokens),
    },
  };
}

const isHeatBody = (body: unknown) => (body as UsageQuery).time?.kind === "14d" && (body as UsageQuery).bucket === "day";
function summaryRaw(overrides: Record<string, unknown> = {}) {
  return {
    server_epoch: EPOCH, query_identity: QID,
    resolved_from: FROM, resolved_to: TO, timezone: TZ,
    read_started: SUMMARY_READ_STARTED, read_finished: SUMMARY_READ_FINISHED,
    resolved_query: resolvedQuery(),
    approx: false,
    cache: { timezone: TZ, stats_version: 1, data_version: "v1" },
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "live_retention_window", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    metrics: metrics({
      retry_succeeded: metric(null, "unknown", 0, 2, 2),
      throughput: metric(null, "numeric_unavailable", 2, 2, 0),
      cache_rate: metric(null, "empty", 0, 0, 0),
    }),
    series: [
      { bucket: { from_ms: Date.parse(FROM), to_ms: Date.parse(FROM) + HOUR, label: "10-31 00:00 -04:00" }, approx: false, metrics: { logical_requests: 1, dispatch_confirmed: 1, dispatch_unknown: 0, counts_availability: "available", input: metric(40), output: metric(10), known_tokens: metric(50) } },
      { bucket: { from_ms: Date.parse(FROM) + HOUR, to_ms: Date.parse(FROM) + 2 * HOUR, label: "10-31 01:00 -04:00" }, approx: false, metrics: { logical_requests: 1, dispatch_confirmed: 1, dispatch_unknown: null, counts_availability: "partial", input: metric(null, "unknown", 0, 1, 1), output: metric(null, "unknown", 0, 1, 1), known_tokens: metric(null, "unknown", 0, 1, 1) } },
    ],
    providers: {
      items: [
        rank({ mode: "key", key: "a" }, 100),
        rank({ mode: "key", key: "b" }, 200, 200),
        rank({ mode: "other", excluded: ["a", "b"] }, 0, 0),
        rank({ mode: "unknown" }, 0, 0),
      ],
      availability: "available",
    },
    models: { items: [rank({ mode: "key", key: "deepseek" }, 300, 300)], availability: "available" },
    endpoints: { items: [rank({ mode: "key", key: "deepseek" }, 300, 300)], availability: "available" },
    ...overrides,
  };
}

function usageRowRaw(): Record<string, unknown> {
  const request = { ...requestFixture(1), effective_provider: "b", attempt_count: 2, usage: { prompt_tokens: 200, cached_tokens: 30, output_tokens: 50, state: "complete" } };
  return {
    request,
    matching_units: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", dispatch_started: true, evidence_source: "observed" }],
    metrics: metrics({
      logical_requests: metric(1), completed: metric(1), input: metric(100), output: metric(20), cached: metric(10), known_tokens: metric(120),
      dispatch_confirmed: metric(1), dispatch_false: metric(0), dispatch_unknown: metric(0), logical_elapsed: metric(60_000),
    }),
    logical_elapsed_ms: 60_000,
    logical_elapsed_availability: "available",
  };
}

function pageRaw(overrides: Record<string, unknown> = {}) {
  return {
    server_epoch: EPOCH, query_identity: QID,
    resolved_from: FROM, resolved_to: TO, timezone: TZ,
    read_started: LIST_READ_STARTED, read_finished: LIST_READ_FINISHED,
    resolved_query: resolvedQuery(),
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "live_retention_window", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    items: [usageRowRaw()],
    next_cursor: null,
    ...overrides,
  };
}

function detailRaw() {
  const row = usageRowRaw();
  return {
    request: row.request,
    decision: { version: 1, state: "unavailable", source: "unknown", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] },
    attempts: [
      { number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "initial", started_at_ms: 1, finished_at_ms: 2, recovered_at_ms: null, ttft_ms: 10, upstream_status: 503, status: "failed", error_code: "upstream_unavailable", downstream_commit_state: "no", prompt_tokens: 100, cached_tokens: 10, output_tokens: 20, usage_state: "complete", dispatch_started: true },
      { number: 2, provider: "b", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "retryable_http", started_at_ms: 3, finished_at_ms: 4, recovered_at_ms: null, ttft_ms: 20, upstream_status: 200, status: "completed", error_code: null, downstream_commit_state: "yes", prompt_tokens: 200, cached_tokens: 30, output_tokens: 50, usage_state: "complete", dispatch_started: true },
    ],
    skips: [],
    attempt_usage: { known: true, prompt_tokens: 300, cached_tokens: 40, output_tokens: 70 },
    dispatch_started: true,
  };
}

function snapshotFixture(): Snapshot {
  return { ...hotSnapshotFixture(), server_epoch: EPOCH };
}

function json(value: unknown): Response {
  return new Response(JSON.stringify(value));
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>(r => { resolve = r; });
  return { promise, resolve };
}

function usageFetch(options: { failPage?: boolean; emptyPage?: boolean } = {}) {
  const summaryBodies: unknown[] = [], heatBodies: unknown[] = [], pageBodies: unknown[] = [], historyQueries: string[] = [];
  let rowDetail = detailRaw();
  let summaryMetrics: UsageMetrics | undefined;
  const fetch: FetchLike = async (url, init) => {
    if(url.endsWith("/api/v3/usage/calendar")) {
 const body=JSON.parse(String(init.body));heatBodies.push(body);const source=body.source==="legacy"?"legacy":"utc";
 return json({server_epoch:EPOCH,query_identity:QID,read_started:SUMMARY_READ_STARTED,read_finished:SUMMARY_READ_FINISHED,resolved_query:{...body,source},today:"2026-10-31",coverage_started:"2026-10-01",retention_days:400,max_filter_groups:null,source,timezone:source==="legacy"?null:body.timezone,stats_version:1,data_version:"v1",days:[{date:"2026-10-31",logical_requests:1,counts_availability:"available",known_tokens:metric(50),coverage:"partial",filter_coverage:"complete",detail_state:"retained",drill:{from_ms:Date.parse(FROM),to_ms:Date.parse(FROM)+HOUR},approx:false}]});
 }
    if (url.endsWith("/api/v3/usage/summary")) {
      const body = JSON.parse(String(init.body)) as UsageQuery;
      if (isHeatBody(body)) heatBodies.push(body); else summaryBodies.push(body);
      const resolved = resolvedQuery();
      resolved.endpoint = body.endpoint;
      resolved.provider = body.provider;
      resolved.model = body.model;
      resolved.bucket = body.bucket;
      resolved.sort = body.sort;
      if (body.status) resolved.status = body.status;
      return json(summaryRaw({ resolved_query: resolved, ...(summaryMetrics ? { metrics: summaryMetrics } : {}) }));
    }
    if (url.endsWith("/api/v3/usage/requests/query")) {
      pageBodies.push(JSON.parse(String(init.body)));
      if (options.failPage) return new Response("", { status: 503 });
      return json(options.emptyPage ? pageRaw({ items: [] }) : pageRaw());
    }
    if (url.endsWith("/api/v3/history/requests/query")) {
      historyQueries.push(url);
      return new Response("", { status: 404 });
    }
    if (/\/api\/v3\/history\/requests\/[a-f0-9]{32}$/.test(url)) return json(rowDetail);
    return new Response("", { status: 404 });
  };
  return { fetch, summaryBodies, heatBodies, pageBodies, historyQueries, setDetail(value: unknown) { rowDetail = value as typeof rowDetail; }, setMetrics(value: UsageMetrics) { summaryMetrics = value; } };
}

const wrappers: ReturnType<typeof mount>[] = [];
function mountUsage(fetch: FetchLike, active = true) {
  const wrapper = mount(UsageHost, { attachTo: document.body, props: { snapshot: snapshotFixture(), connected: true, active, fetch } });
  wrappers.push(wrapper);
  return wrapper;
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

describe("usage UI", () => {
  it("usage coerces a manual hour bucket to day for a long custom range", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date(TO));
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get('[data-segment-value="custom"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();

    // A manual hour selection is valid for the default one-hour custom range.
    await wrapper.get("[data-usage-bucket]").setValue("hour");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect((fixture.summaryBodies.at(-1) as UsageQuery).bucket).toBe("hour");

    // A 1000-day interval reaches the exact day limit, even across different offsets.
    const start = wrapper.get<HTMLInputElement>('input[aria-label="自选起始时间"]');
    start.element.value = "2024-02-04T00:00";
    await start.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const sent = fixture.summaryBodies.at(-1) as UsageQuery;
    expect(sent.time.kind).toBe("custom");
    expect(sent.bucket).toBe("day");
    expect(usageLocalInputInZone(Date.parse(sent.time.from ?? ""), sent.time.timezone)).toBe("2024-02-04T00:00");
    expect(Date.parse(sent.time.to ?? "") - Date.parse(sent.time.from ?? "")).toBe(1000 * 24 * HOUR);
    expect((wrapper.get("[data-usage-bucket]").element as HTMLSelectElement).value).toBe("day");
    expect(wrapper.get('[data-usage-bucket] option[value="hour"]').attributes("disabled")).toBeDefined();
    expect(fixture.summaryBodies.every(body => {
      const query = body as UsageQuery;
      if (query.bucket !== "hour" || query.time.kind !== "custom") return true;
      return Date.parse(query.time.to ?? "") - Date.parse(query.time.from ?? "") <= 14 * 24 * HOUR;
    })).toBe(true);
  });

  it("usage refuses a custom range over 1000 days without sending a query", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get('[data-segment-value="custom"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();

    await wrapper.get('input[aria-label="自选起始时间"]').setValue("2026-01-01T00:00");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const reads = fixture.summaryBodies.length;

    await wrapper.get('input[aria-label="自选结束时间"]').setValue("2029-06-01T00:00");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.get("[data-usage-custom-error]").text()).toContain("自选范围最多 1000 天");
    expect(fixture.summaryBodies).toHaveLength(reads);
    expect(fixture.summaryBodies.every(body => {
      const query = body as UsageQuery;
      if (query.time.kind !== "custom") return true;
      return Date.parse(query.time.to ?? "") - Date.parse(query.time.from ?? "") <= 1000 * 24 * HOUR;
    })).toBe(true);
  });

  it("usage enforces the rolling 1000-day retained boundary", async () => {
    vi.useFakeTimers();
    // The cutoff is 2024-02-23T07:00 in New York, so its local day starts at
    // midnight and the first instant after it is 07:01.
    vi.setSystemTime(new Date("2026-11-19T12:00:00Z"));
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get('[data-segment-value="custom"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();

    const start = wrapper.get<HTMLInputElement>('input[aria-label="自选起始时间"]');
    const end = wrapper.get<HTMLInputElement>('input[aria-label="自选结束时间"]');
    expect(start.attributes("min")).toBe("2024-02-23T00:00");
    expect(end.attributes("min")).toBe("2024-02-23T07:01");

    // A wholly expired range stays local to the form and is never sent.
    start.element.value = "2024-02-22T00:00";
    await start.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const reads = fixture.summaryBodies.length;
    end.element.value = "2024-02-22T12:00";
    await end.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.get("[data-usage-custom-error]").text()).toContain("最近 1000 天");
    expect(fixture.summaryBodies).toHaveLength(reads);

    // The cutoff's local day is allowed, but its exact cutoff instant is not.
    start.element.value = "2024-02-23T00:00";
    await start.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    end.element.value = "2024-02-23T07:00";
    await end.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.get("[data-usage-custom-error]").text()).toContain("最近 1000 天");
    expect(fixture.summaryBodies).toHaveLength(reads);

    end.element.value = "2024-02-23T07:01";
    await end.trigger("change");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(wrapper.find("[data-usage-custom-error]").exists()).toBe(false);
    const sent = fixture.summaryBodies.at(-1) as UsageQuery;
    expect(sent.time.from).toBe("2024-02-23T00:00:00.000-05:00");
    expect(sent.time.to).toBe("2024-02-23T07:01:00.000-05:00");
  });

  it("summary loading shows first-load and refresh indicators without hiding data", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    let gate: (() => Promise<Response>) | null = null;
    const fetch: FetchLike = async (url, init) => {
      if (url.endsWith("/api/v3/usage/summary") && gate) return gate();
      return fixture.fetch(url, init);
    };
    const first = deferred<Response>();
    gate = () => first.promise;
    const wrapper = mountUsage(fetch);
    await flushPromises();

    const loading = wrapper.get('[data-usage-loading="first"]');
    expect(loading.text()).toContain("正在加载用量…");
    expect(loading.attributes("role")).toBe("status");
    expect(loading.attributes("aria-live")).toBe("polite");
    expect(loading.get(".usage-spinner").attributes("aria-hidden")).toBe("true");
    expect(wrapper.get("section.usage-overview").attributes("aria-busy")).toBe("true");
    expect(wrapper.find("[data-usage-empty-state]").exists()).toBe(false);
    first.resolve(json(summaryRaw()));
    await flushPromises();
    expect(wrapper.find('[data-usage-loading="first"]').exists()).toBe(false);
    expect(wrapper.find("[data-usage-headlines]").exists()).toBe(true);
    expect(wrapper.get("section.usage-overview").attributes("aria-busy")).toBe("false");

    const auto = deferred<Response>();
    gate = () => auto.promise;
    await vi.advanceTimersByTimeAsync(30000);
    const refreshing = wrapper.get('[data-usage-loading="refresh"]');
    expect(refreshing.text()).toContain("正在刷新…");
    expect(refreshing.attributes("role")).toBe("status");
    expect(refreshing.attributes("aria-live")).toBe("polite");
    expect(refreshing.get(".usage-spinner").attributes("aria-hidden")).toBe("true");
    expect(wrapper.get("section.usage-overview").attributes("aria-busy")).toBe("true");
    expect(wrapper.find("[data-usage-headlines]").exists()).toBe(true);
    auto.resolve(json(summaryRaw()));
    await flushPromises();
    expect(wrapper.find('[data-usage-loading="refresh"]').exists()).toBe(false);

    const manual = deferred<Response>();
    gate = () => manual.promise;
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(wrapper.get('[data-usage-loading="refresh"]').text()).toContain("正在刷新…");
    expect(wrapper.find("[data-usage-headlines]").exists()).toBe(true);
    manual.resolve(json(summaryRaw()));
    await flushPromises();
    expect(wrapper.find('[data-usage-loading="refresh"]').exists()).toBe(false);
    expect(wrapper.find("[data-usage-empty-state]").exists()).toBe(false);
  });

  it("summary loading keeps a static reduced-motion indicator", () => {
    expect(usageOverviewSource).toContain("animation: usage-spin");
    expect(usageOverviewSource).toMatch(
      /@media \(prefers-reduced-motion: reduce\) \{[\s\S]*?\.usage-spinner \{[\s\S]*?animation: none;/,
    );
  });

  it("usage keeps the previous view while a new range is loading", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const gate = deferred<Response>();
    const summaryKinds: string[] = [];
    let hold = false;
    const fetch: FetchLike = async (url, init) => {
      const body = JSON.parse(String(init.body ?? "{}")) as UsageQuery;
      if (url.endsWith("/api/v3/usage/summary") && !isHeatBody(body)) {
        summaryKinds.push(body.time.kind);
        if (hold) return gate.promise;
      }
      return fixture.fetch(url, init);
    };
    const wrapper = mountUsage(fetch);
    await flushPromises();
    expect(wrapper.find("[data-usage-no-summary]").exists()).toBe(false);
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(1);

    hold = true;
    await wrapper.get('[data-segment-value="7d"]').trigger("click");
    await flushPromises();
    expect(summaryKinds.at(-1)).toBe("7d");
    expect(wrapper.find("[data-usage-no-summary]").exists()).toBe(false);
    expect(wrapper.get("[data-usage-loading='refresh']").text()).toContain("正在刷新");
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(1);
    expect(wrapper.findAll("[data-usage-bar]").length).toBeGreaterThan(0);

    // The preserved view belongs to the old filter: it cannot be exported and
    // rank/bucket drill actions are ignored until the new view is established.
    const flow = wrapper.findComponent(HistoryRequests).props("usageFlow") as { captureExportScope(): unknown };
    expect(flow.captureExportScope()).toBeNull();
    expect(wrapper.get("[data-export-start]").attributes("disabled")).toBeDefined();
    const requests = summaryKinds.length;
    await wrapper.get('[data-rank="providers:a"]').trigger("click");
    await wrapper.findAll("[data-usage-bar]")[0]!.trigger("click");
    await flushPromises();
    expect(summaryKinds).toHaveLength(requests);

    gate.resolve(json(summaryRaw({ resolved_query: { ...resolvedQuery(), time: { kind: "custom", timezone: TZ, from: "2026-10-25T00:00:00-04:00", to: "2026-10-31T01:00:00-04:00" } } })));
    await flushPromises();
    expect(wrapper.find("[data-usage-loading='refresh']").exists()).toBe(false);
    expect(wrapper.find("[data-usage-no-summary]").exists()).toBe(false);
  });

  it("usage enables export from the new filter's summary when its first page fails", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const nextSummary = deferred<Response>();
    const firstPage = deferred<Response>();
    const nextIdentity = "b".repeat(64);
    let pages = 0;
    const fetch: FetchLike = async (url, init) => {
      if (url.endsWith("/api/v3/usage/requests/query") && ++pages > 1) return firstPage.promise;
      if (url.endsWith("/api/v3/usage/summary")) {
        const query = JSON.parse(String(init.body)) as UsageQuery;
        if (query.time.kind === "7d") return nextSummary.promise;
      }
      return fixture.fetch(url, init);
    };
    const wrapper = mountUsage(fetch);
    await flushPromises();
    expect(wrapper.get("[data-export-start]").attributes("disabled")).toBeUndefined();

    await wrapper.get('[data-segment-value="7d"]').trigger("click");
    // Render while the old view is the only result, before the staged summary arrives.
    const button = wrapper.get("[data-export-start]");
    expect(button.attributes("disabled")).toBeDefined();
    const from = "2026-10-30T04:00:00Z";
    const resolved = resolvedQuery();
    nextSummary.resolve(json(summaryRaw({ query_identity: nextIdentity, resolved_from: from,
      resolved_query: { ...resolved, time: { ...resolved.time, from } } })));
    await flushPromises();
    expect(button.attributes("disabled")).toBeUndefined();
    firstPage.resolve(new Response("{}", { status: 503 }));
    await flushPromises();
    const flow = wrapper.findComponent(HistoryRequests).props("usageFlow");
    expect(flow?.captureExportScope()).toMatchObject({ source: "summary", query_identity: nextIdentity });
    expect(flow?.viewCurrent.value).toBe(false);
    expect(button.attributes("disabled")).toBeUndefined();
  });

  it("usage failed drill is ignored while a new range is loading", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    fixture.setMetrics(metrics({ failed: metric(3), completed: metric(9), interrupted: metric(0) }));
    const gate = deferred<Response>();
    let hold = false, summaryCalls = 0;
    const fetch: FetchLike = async (url, init) => {
      const body = JSON.parse(String(init.body ?? "{}")) as UsageQuery;
      if (url.endsWith("/api/v3/usage/summary") && !isHeatBody(body)) {
        summaryCalls++;
        if (hold) return gate.promise;
      }
      return fixture.fetch(url, init);
    };
    const wrapper = mountUsage(fetch);
    await flushPromises();
    expect(wrapper.find("[data-usage-failed]").exists()).toBe(true);

    hold = true;
    await wrapper.get('[data-segment-value="7d"]').trigger("click");
    await flushPromises();
    const calls = summaryCalls;
    await wrapper.get("[data-usage-failed]").trigger("click");
    await vi.advanceTimersByTimeAsync(300);
    await flushPromises();
    // The failed count still belongs to the preserved previous view.
    expect(summaryCalls).toBe(calls);
    expect(wrapper.get("[data-usage-loading='refresh']").text()).toContain("正在刷新");

    gate.resolve(json(summaryRaw({ resolved_query: { ...resolvedQuery(), time: { kind: "custom", timezone: TZ, from: "2026-10-25T00:00:00-04:00", to: "2026-10-31T01:00:00-04:00" } } })));
    await flushPromises();
  });

 it("clears partial calendar detail notice when the user changes scope",async()=>{
 vi.useFakeTimers();const fixture=usageFetch();const wrapper=mountUsage(fixture.fetch);await flushPromises();
 wrapper.findComponent(UsageHeatmap).vm.$emit("select",{from_ms:Date.parse(FROM),to_ms:Date.parse(TO),label:"2026-10-31"},true);await vi.advanceTimersByTimeAsync(251);await flushPromises();
 expect(wrapper.text()).toContain("列表仅含尚存明细");
 await wrapper.get('[data-segment-value="7d"]').trigger("click");await vi.advanceTimersByTimeAsync(251);await flushPromises();
 expect(wrapper.text()).not.toContain("列表仅含尚存明细");
 });

  it("calendar reads filter-only daily history and ignores the page period", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const utcHeat = () => fixture.heatBodies.filter(body => (body as { source?: string }).source === "utc");
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(utcHeat()).toHaveLength(1);
    expect(fixture.heatBodies).toHaveLength(2);
    await wrapper.get('[data-segment-value="7d"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251); await flushPromises();
    expect(utcHeat()).toHaveLength(1);
    await wrapper.get('[data-rank="providers:a"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251); await flushPromises();
    expect(utcHeat()).toHaveLength(2);
    expect((utcHeat().at(-1) as UsageQuery).provider).toEqual({ mode: "key", key: "a" });
    await wrapper.get("[data-usage-refresh]").trigger("click"); await flushPromises();
    expect(utcHeat()).toHaveLength(3);
  });
  it("usage drills in place and shows the row detail under its row", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(wrapper.get('[data-rank="providers:a"]').attributes("title")).toContain("关联请求");
    expect(wrapper.find("[data-tab]").exists()).toBe(false);

    await wrapper.get('[data-rank="providers:a"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const last = () => fixture.pageBodies.at(-1) as { query: { provider: unknown } };
    expect(last().query.provider).toEqual({ mode: "key", key: "a" });
    // Core resolves today into a custom range; the drill keeps the relative preset.
    expect((fixture.summaryBodies.at(-1) as UsageQuery).time.kind).toBe("today");
    expect(wrapper.get('[data-rank="providers:a"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.text()).toContain("AI 服务：A ×");

    const row = wrapper.get("[data-usage-row]");
    expect(row.text()).toContain("120");
    expect(row.attributes("aria-expanded")).toBe("false");
    await row.trigger("click");
    await flushPromises();
    expect(row.attributes("aria-expanded")).toBe("true");
    const detail = wrapper.get("[data-usage-detail]");
    expect(detail.text()).toContain("筛选内用量");
    expect(detail.text()).toContain("最终响应");
    expect(detail.text()).toContain("200");
    const sections = detail.findAll("h3").map(item => item.text());
    expect(sections).toEqual(["路由决策", "筛选内用量", "最终响应", "全部尝试"]);
    await row.trigger("click");
    await flushPromises();
    expect(wrapper.find("[data-usage-detail]").exists()).toBe(false);

    await wrapper.get("[data-usage-row]").trigger("click");
    await flushPromises();
    const pagesBeforeRankClear = fixture.pageBodies.length;
    await wrapper.get('[data-rank="providers:a"]').trigger("click");
    await flushPromises();
    // Returning to the already-settled filter is served from the view cache.
    expect(fixture.pageBodies).toHaveLength(pagesBeforeRankClear);
    expect(wrapper.get('[data-rank="providers:a"]').attributes("aria-pressed")).toBe("false");
    expect(wrapper.find("[data-usage-detail]").exists()).toBe(false);
  });

  it("usage bucket drill restores the previous range and bucket", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get('[data-segment-value="7d"]').trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const summaryQuery = () => fixture.summaryBodies.at(-1) as UsageQuery;
    expect(summaryQuery().time.kind).toBe("7d");
    expect(summaryQuery().bucket).toBe("day");

    await wrapper.findAll("[data-usage-bar]")[0]!.trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect(summaryQuery().time.kind).toBe("custom");
    expect(summaryQuery().bucket).toBe("hour");
    expect(wrapper.get('[data-segment-value="7d"]').attributes("aria-pressed")).toBe("true");
    const chip = wrapper.findAll(".usage-chips button").find(item => item.text().startsWith("时间："));
    expect(chip).toBeDefined();
    const reads = fixture.summaryBodies.length, pages = fixture.pageBodies.length;
    await chip!.trigger("click");
    await flushPromises();
    // The 7d view was cached, so restoring it needs no new request.
    expect(fixture.summaryBodies).toHaveLength(reads);
    expect(fixture.pageBodies).toHaveLength(pages);
    expect(wrapper.get('[data-segment-value="7d"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.findAll(".usage-chips button").some(item => item.text().startsWith("时间："))).toBe(false);
  });

  it("usage failed link filters the whole page and blanks the success rate", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    fixture.setMetrics(metrics({ failed: metric(3), completed: metric(9), interrupted: metric(0) }));
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(wrapper.get('[data-usage-headline="success"]').text()).toContain("75%");
    await wrapper.get("[data-usage-failed]").trigger("click");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect((fixture.summaryBodies.at(-1) as UsageQuery).status).toBe("failed");
    expect((fixture.pageBodies.at(-1) as { query: UsageQuery }).query.status).toBe("failed");
    expect(wrapper.get('[data-usage-headline="success"]').text()).toContain("不适用");
  });

  it("usage reads refreshed totals on return and keeps filters", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get('[data-usage-filter="provider"]').setValue("key:a");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    const reads = fixture.summaryBodies.length, pages = fixture.pageBodies.length;
    await wrapper.setProps({ active: false });
    await flushPromises();
    await wrapper.setProps({ active: true });
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(reads + 1);
    expect(fixture.pageBodies).toHaveLength(pages);
    expect((fixture.summaryBodies.at(-1) as UsageQuery).provider).toEqual({ mode: "key", key: "a" });
    expect(wrapper.findAll("[data-usage-row]")).toHaveLength(1);
  });

  it("usage has server filters only and separates the two empty states", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    expect(wrapper.find('input[aria-label="搜索请求记录"]').exists()).toBe(false);
    expect(fixture.historyQueries).toHaveLength(0);
    await wrapper.get('[data-usage-filter="provider"]').setValue("key:a");
    await vi.advanceTimersByTimeAsync(251);
    await flushPromises();
    expect((fixture.pageBodies.at(-1) as { query: { provider: unknown } }).query.provider).toEqual({ mode: "key", key: "a" });

    const none = metrics({ logical_requests: metric(0) });
    const blank = mount(UsageOverview, { props: { summary: summaryRaw({ metrics: none }) as UsageSummary, phase: "ready", filters: resolvedQuery() } });
    wrappers.push(blank);
    expect(blank.get("[data-usage-empty-state]").text()).toContain("这段时间没有请求");
    expect(blank.find("[data-usage-headlines]").exists()).toBe(false);
    const narrowed = mount(UsageOverview, { props: { summary: summaryRaw({ metrics: none }) as UsageSummary, phase: "ready", filtered: true } });
    wrappers.push(narrowed);
    expect(narrowed.get("[data-usage-empty-state]").text()).toContain("没有匹配的请求");
    expect(narrowed.find("[data-usage-empty-clear]").exists()).toBe(true);
  });

  it("usage keyboard and accessible states", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const wrapper = mountUsage(fixture.fetch, false);
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(0);
    await wrapper.setProps({ active: true });
    await flushPromises();
    expect(fixture.summaryBodies).toHaveLength(1);

    expect(wrapper.get("[data-usage-chart]").attributes("aria-label")).toContain("趋势");
    expect(wrapper.get("table[data-usage-chart-table]").text()).toContain("时间桶");
    expect(wrapper.get('[data-segment-value="tokens"]').attributes("aria-pressed")).toBe("true");
    await wrapper.get('[data-segment-value="dispatch"]').trigger("click");
    expect(wrapper.get('[data-segment-value="dispatch"]').attributes("aria-pressed")).toBe("true");
    expect(wrapper.get("table[data-usage-chart-table]").text()).toContain("派发未知");

    const bar = wrapper.findAll("[data-usage-bar]")[0]!;
    expect(bar.element.tagName).toBe("BUTTON");
    await bar.trigger("focus");
    expect(wrapper.get("[data-usage-tip]").text()).toContain("已确认派发");
    await bar.trigger("blur");
    expect(wrapper.find("[data-usage-tip]").exists()).toBe(false);

    expect(wrapper.text()).toContain("部分已知");
    expect(wrapper.text()).toContain("未知");
    expect(wrapper.text()).toContain("数值不可用");
    expect(wrapper.text()).toContain("无样本");

    const row = wrapper.get("[data-usage-row]");
    await row.trigger("keydown", { key: "Enter" });
    await flushPromises();
    expect(wrapper.find("[data-request-decision]").exists()).toBe(true);
    await row.trigger("keydown", { key: " " });
    await flushPromises();
    expect(wrapper.find("[data-request-decision]").exists()).toBe(false);
  });

  it("disables request drill-down for buckets outside the detail window", async () => {
    const summary = summaryRaw({
      coverage: {
        detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true,
        completeness: "incomplete", evidence: "no_coverage_ledger",
        detail_from_ms: Date.parse("2026-11-01T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z"),
      },
    });
    const wrapper = mount(UsageOverview, { props: { summary: summary as UsageSummary, phase: "ready" } });
    wrappers.push(wrapper);
    const bar = wrapper.findAll("[data-usage-bar]")[0]!;
    expect(bar.attributes("data-detail")).toBe("false");
    expect(bar.attributes("aria-disabled")).toBe("true");
    await bar.trigger("click");
    expect(wrapper.emitted("bucket")).toBeUndefined();
    expect(wrapper.emitted("blocked")?.[0]?.[0]).toContain("只能查看统计");
    const filter = wrapper.get("[data-bucket-filter='0']");
    expect(filter.attributes("disabled")).toBeDefined();
  });

  it("usage marks an unknown bucket instead of drawing a zero bar", () => {
    const wrapper = mount(UsageOverview, { props: { summary: summaryRaw() as UsageSummary, phase: "ready" } });
    wrappers.push(wrapper);
    const bars = wrapper.findAll("[data-usage-bar]");
    expect(bars[0]!.attributes("data-unknown")).toBeUndefined();
    expect(bars[1]!.attributes("data-unknown") ?? bars[1]!.attributes("data-partial")).toBeDefined();
    expect(wrapper.get("[data-usage-chart-state]").text()).toContain("不按 0");
  });

  it("usage headlines keep every availability distinct from zero", () => {
    const headline = (overrides: Parameters<typeof metrics>[0]) => {
      const wrapper = mount(UsageOverview, { props: { summary: summaryRaw({ metrics: metrics(overrides) }) as UsageSummary, phase: "ready" } });
      wrappers.push(wrapper);
      return wrapper;
    };
    const partial = headline({ known_tokens: metric(120, "partial", 1, 2, 1) }).get('[data-usage-headline="tokens"]');
    expect(partial.text()).toContain("已知 Token");
    expect(partial.text()).toContain("1 条用量未知");
    expect(headline({ known_tokens: metric(null, "empty", 0, 0, 0) }).get('[data-usage-headline="tokens"]').text()).toContain("无样本");
    expect(headline({ known_tokens: metric(null, "unknown", 0, 2, 2) }).get('[data-usage-headline="tokens"]').text()).toContain("未知");
    expect(headline({ known_tokens: metric(null, "numeric_unavailable", 2, 2, 0) }).get('[data-usage-headline="tokens"]').text()).toContain("数值不可用");
    const unknownSuccess = headline({ failed: metric(null, "unknown", 0, 2, 2) }).get('[data-usage-headline="success"]');
    expect(unknownSuccess.text()).toContain("未知");
    const noSamples = headline({ completed: metric(0), failed: metric(0), interrupted: metric(0) }).get('[data-usage-headline="success"]');
    expect(noSamples.text()).toContain("无样本");
  });

  it("usage ranking keeps unknown groups listed and shares only known groups", () => {
    const full = mount(UsageOverview, { props: { summary: summaryRaw() as UsageSummary, phase: "ready" } });
    wrappers.push(full);
    expect(full.get('[data-usage-rank="providers"]').findAll(".usage-rank-share").length).toBeGreaterThan(0);
    const providers = summaryRaw().providers as { items: ReturnType<typeof rank>[]; availability: string };
    providers.items[1]!.metrics.known_tokens = metric(null, "unknown", 0, 2, 2);
    const unknown = mount(UsageOverview, { props: { summary: summaryRaw({ providers }) as UsageSummary, phase: "ready" } });
    wrappers.push(unknown);
    const ranked = unknown.get('[data-usage-rank="providers"]');
    // The unknown group stays listed but contributes no share bar.
    expect(ranked.find('[data-rank="providers:b"]').exists()).toBe(true);
    expect(ranked.find('[data-rank="providers:b"] .usage-rank-share').exists()).toBe(false);
    // Known groups still get bars, divided only by the known total (100).
    const known = ranked.get('[data-rank="providers:a"]');
    expect(known.find(".usage-rank-share").exists()).toBe(true);
    expect(known.get(".usage-rank-share i").attributes("style")).toContain("100%");
    expect(ranked.find('[data-rank="providers:other"] .usage-rank-share').exists()).toBe(true);

    // A partial metric still carries a known subtotal. A partial 900 and a
    // known 100 divide 90/10, not 100/0, while a numeric-unavailable group
    // contributes nothing.
    const partialProviders = summaryRaw().providers as { items: ReturnType<typeof rank>[]; availability: string };
    partialProviders.items[0]!.metrics.known_tokens = metric(900, "partial", 1, 2, 1);
    partialProviders.items[1]!.metrics.known_tokens = metric(100);
    const partial = mount(UsageOverview, { props: { summary: summaryRaw({ providers: partialProviders }) as UsageSummary, phase: "ready" } });
    wrappers.push(partial);
    const partialRanked = partial.get('[data-usage-rank="providers"]');
    expect(partialRanked.get('[data-rank="providers:a"] .usage-rank-share i').attributes("style")).toContain("90%");
    expect(partialRanked.get('[data-rank="providers:b"] .usage-rank-share i').attributes("style")).toContain("10%");
    partialProviders.items[1]!.metrics.known_tokens = metric(null, "numeric_unavailable", 2, 2, 0);
    const unavailable = mount(UsageOverview, { props: { summary: summaryRaw({ providers: partialProviders }) as UsageSummary, phase: "ready" } });
    wrappers.push(unavailable);
    const unavailableRanked = unavailable.get('[data-usage-rank="providers"]');
    expect(unavailableRanked.find('[data-rank="providers:b"] .usage-rank-share').exists()).toBe(false);
    expect(unavailableRanked.get('[data-rank="providers:a"] .usage-rank-share i').attributes("style")).toContain("100%");

    const many = { items: Array.from({ length: 8 }, (_, index) => rank({ mode: "key", key: `p${index}` }, 8 - index)).concat(rank({ mode: "unknown" }, 0, 0)), availability: "available" };
    const long = mount(UsageOverview, { props: { summary: summaryRaw({ providers: many }) as UsageSummary, phase: "ready" } });
    wrappers.push(long);
    expect(long.get('[data-usage-rank="providers"]').findAll("[data-rank]")).toHaveLength(6);
    expect(long.find('[data-rank="providers:unknown"]').exists()).toBe(true);
  });

  it("usage false observed local failure separates evidence from dispatch claim", () => {
    const detail = detailRaw();
    detail.request = {
      ...requestFixture(1),
      status: "failed",
      error_code: "local_prepare_failed",
      usage: { prompt_tokens: 0, cached_tokens: 0, output_tokens: 0, state: "missing" },
    };
    detail.attempts = [];
    detail.dispatch_started = false;
    const wrapper = mount(RequestDecision, {
      props: {
        detail: detail as unknown as HistoryDetail,
        matchingUnits: [
          { number: 1, provider: "a", model: "deepseek", upstream_model: null, dispatch_started: false, evidence_source: "observed" },
          { number: null, provider: null, model: null, upstream_model: null, dispatch_started: null, evidence_source: "unknown" },
        ],
        matchingMetrics: metrics({
          dispatch_confirmed: metric(0, "empty", 0, 0, 0),
          dispatch_false: metric(1, "available", 1, 1, 0),
          dispatch_unknown: metric(1, "available", 1, 1, 0),
          input: metric(0, "available", 1, 1, 0),
          output: metric(0, "available", 1, 1, 0),
        }),
      },
    });
    wrappers.push(wrapper);
    expect(wrapper.text()).toContain("未派发 · 证据来源：直接观测");
    expect(wrapper.text()).toContain("派发未知 · 证据来源：未知");
    expect(wrapper.text()).not.toContain("真实调用");

    const overview = mount(UsageOverview, { props: { summary: summaryRaw() as UsageSummary, phase: "ready" } });
    wrappers.push(overview);
    const logical = overview.get('[data-usage-card="logical"]');
    expect(logical.text()).toContain("没有发到 AI 服务的请求");
    expect(overview.get('[data-rank="providers:a"]').attributes("title")).toContain("关联请求");
  });

  it("usage shows input, output and performance eligibility independently", () => {
    const summary = summaryRaw({
      metrics: metrics({
        input: metric(100, "partial", 1, 2, 1),
        output: metric(20, "available", 2, 2, 0),
        cached: metric(10, "partial", 1, 2, 1),
        known_tokens: metric(120, "partial", 1, 2, 1),
        input_output_coverage: metric(0.5, "partial", 1, 2, 1),
        attempt_ttft: metric(120, "partial", 1, 2, 1),
        throughput: metric(42.5, "available", 2, 2, 0),
      }),
    });
    const wrapper = mount(UsageOverview, { props: { summary: summary as UsageSummary, phase: "ready" } });
    wrappers.push(wrapper);
    const tokens = wrapper.get('[data-usage-card="tokens"]');
    expect(tokens.get('[data-usage-input-samples]').text()).toContain("部分已知；已知样本 1/2，未知 1");
    expect(tokens.get('[data-usage-output-samples]').text()).toContain("可用；已知样本 2/2");
    expect(tokens.text()).toContain("输入含缓存，缓存不重复加总");
    expect(tokens.get('[data-usage-value="input"]').text()).toContain("100");
    expect(tokens.get('[data-usage-value="output"]').text()).toContain("20");
    expect(tokens.get('[data-usage-value="known_tokens"]').text()).toContain("120");
    const performance = wrapper.get('[data-usage-card="performance"]');
    expect(performance.get('[data-usage-ttft-samples]').text()).toContain("部分已知；已知样本 1/2，未知 1");
    expect(performance.get('[data-usage-throughput-samples]').text()).toContain("可用；已知样本 2/2");
    expect(performance.text()).toContain("样本分别判定");
  });

  it("usage distinguishes cache denominator zero from no eligible pairs", () => {
    const zeroDenominator = mount(UsageOverview, {
      props: { summary: summaryRaw({ metrics: metrics({ cache_rate: metric(null, "empty", 2, 3, 1) }) }) as UsageSummary, phase: "ready" },
    });
    wrappers.push(zeroDenominator);
    const zeroNote = zeroDenominator.get("[data-cache-rate-note]");
    expect(zeroNote.text()).toContain("有 2 条记录同时报告了输入和缓存，但输入合计为 0");
    expect(zeroNote.text()).not.toContain("没有同时报告");
    expect(zeroDenominator.get('[data-usage-card="cache"]').text()).toContain("已知样本 2/3，未知 1");

    const noPairs = mount(UsageOverview, {
      props: { summary: summaryRaw({ metrics: metrics({ cache_rate: metric(null, "empty", 0, 2, 2) }) }) as UsageSummary, phase: "ready" },
    });
    wrappers.push(noPairs);
    expect(noPairs.get("[data-cache-rate-note]").text()).toContain("没有同时报告输入和缓存的记录");
  });

  it("usage separates logical outcomes from confirmed attempt outcomes", () => {
    const summary = summaryRaw({
      metrics: metrics({
        logical_requests: metric(1, "available", 1, 1, 0),
        completed: metric(1, "available", 1, 1, 0),
        failed: metric(0, "available", 1, 1, 0),
        attempt_failed: metric(1, "available", 1, 1, 0),
        attempt_cancelled: metric(0, "available", 1, 1, 0),
        attempt_interrupted: metric(0, "available", 1, 1, 0),
      }),
    });
    const wrapper = mount(UsageOverview, { props: { summary: summary as UsageSummary, phase: "ready" } });
    wrappers.push(wrapper);
    const logical = wrapper.get('[data-usage-card="results"]');
    expect(logical.text()).toContain("请求结果");
    expect(logical.get('[data-usage-value="logical_completed"]').text()).toBe("1");
    expect(logical.get('[data-usage-value="logical_failed"]').text()).toBe("0");
    const attempts = wrapper.get('[data-usage-card="attempt-outcomes"]');
    expect(attempts.text()).toContain("尝试结果");
    expect(attempts.get('[data-usage-value="attempt_failed"]').text()).toBe("1");
    expect(attempts.text()).toContain("尝试失败");
  });

  it("usage export scope stays fixed across summary and list refresh", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const starts: { scope: unknown }[] = [];
    const cancels: { id: string }[] = [];
    let finishStart!: (value: unknown) => void;
    native.invoke.mockImplementation(async (command: string, args?: Record<string, unknown>) => {
      if (command === "usage_export_start") {
        starts.push(args as { scope: unknown });
        return new Promise(resolve => { finishStart = resolve; });
      }
      if (command === "usage_export_cancel") { cancels.push(args as { id: string }); return; }
      throw "io";
    });
    const captured = {
      query: JSON.parse(JSON.stringify(resolvedQuery())) as UsageQuery,
      query_identity: QID,
      server_epoch: EPOCH,
      source: "list" as const,
      read_started: LIST_READ_STARTED,
      read_finished: LIST_READ_FINISHED,
    };
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get("[data-export-start]").trigger("click");
    await flushPromises();
    expect(starts).toHaveLength(1);
    expect(starts[0]!.scope).toEqual(captured);
    expect(starts[0]!.scope).not.toBe(captured);

    const id = "c".repeat(32);
    native.handlers.at(-1)?.({ kind: "reserved", id });
    await flushPromises();
    await vi.advanceTimersByTimeAsync(30_000);
    await flushPromises();
    await wrapper.get("[data-usage-refresh]").trigger("click");
    await flushPromises();
    expect(starts).toHaveLength(1);

    native.handlers.at(-1)?.({ kind: "progress", rows: 10, bytes: 1024 });
    await flushPromises();
    expect(wrapper.text()).not.toContain("已导出");
    finishStart({ kind: "started", id });
    await flushPromises();
    expect(wrapper.text()).toContain("正在导出");
    expect((starts[0]!.scope as { query_identity: string }).query_identity).toBe(captured.query_identity);
    expect((starts[0]!.scope as { query: UsageQuery }).query).toEqual(captured.query);
    native.handlers.at(-1)?.({ kind: "finished", rows: 10, bytes: 1024 });
    await flushPromises();
    expect(wrapper.get("[data-export-stage]").text()).toContain("已导出 10 行 · 1.0 KB");
    expect(cancels).toHaveLength(0);
  });

  it("usage export uses summary only without a list and still prefers an empty list", async () => {
    vi.useFakeTimers();
    const starts: { scope: { source: string } }[] = [];
    native.invoke.mockImplementation(async (command: string, args?: Record<string, unknown>) => {
      if (command === "usage_export_start") { starts.push(args as { scope: { source: string } }); return { kind: "started", id: "d".repeat(32) }; }
      if (command === "usage_export_cancel") return;
      throw "io";
    });
    const withoutList = usageFetch({ failPage: true });
    const first = mountUsage(withoutList.fetch);
    await flushPromises();
    expect(first.get("[data-usage-list-scope]").text()).toContain("请求列表尚未读取");
    await first.get("[data-export-start]").trigger("click");
    await flushPromises();
    expect(starts.at(-1)?.scope.source).toBe("summary");
    first.unmount();

    const emptyList = usageFetch({ emptyPage: true });
    const second = mountUsage(emptyList.fetch);
    await flushPromises();
    expect(second.get("[data-usage-list-scope]").text()).toContain("请求列表范围");
    await second.get("[data-export-start]").trigger("click");
    await flushPromises();
    expect(starts.at(-1)?.scope.source).toBe("list");
  });

  it("usage export accepts only the exact T8 event tags and never exposes a path", () => {
    expect(decodeExportEvent({ kind: "reserved", id: "a".repeat(32) })).toEqual({ kind: "reserved", id: "a".repeat(32) });
    expect(decodeExportEvent({ kind: "progress", rows: 1, bytes: 2 })).toEqual({ kind: "progress", rows: 1, bytes: 2 });
    expect(decodeExportEvent({ kind: "finished", rows: 1, bytes: 2 })).toEqual({ kind: "finished", rows: 1, bytes: 2 });
    expect(decodeExportEvent({ kind: "cancelled" })).toEqual({ kind: "cancelled" });
    expect(decodeExportEvent({ kind: "error", code: "export_limit" })).toEqual({ kind: "error", code: "export_limit" });
    expect(decodeExportEvent({ kind: "finished", rows: 1, bytes: 2, path: "/private/secret.csv" })).toEqual({ kind: "error", code: "io" });
    expect(decodeExportEvent({ kind: "reserved", id: "/private/secret.csv" })).toEqual({ kind: "error", code: "io" });
  });

  it("usage legacy history mode still uses its own flow", async () => {
    vi.useFakeTimers();
    const calls: string[] = [];
    const fetch: FetchLike = async url => {
      calls.push(url);
      if (url.endsWith("/api/v3/history/requests/query")) {
        return json({ server_epoch: EPOCH, as_of: FROM, items: [requestFixture(1)], next_cursor: null, coverage: { configured_retention_days: 14, terminal_cap: 50_000, live: true } });
      }
      return new Response("", { status: 404 });
    };
    const wrapper = mount(HistoryRequests, { props: { snapshot: snapshotFixture(), connected: true, fetch } });
    wrappers.push(wrapper);
    await flushPromises();
    expect(calls).toContain("tauri-control://core/api/v3/history/requests/query");
    expect(wrapper.text()).toContain("查询历史请求");
    expect(wrapper.find("[data-usage-row]").exists()).toBe(false);
  });

  it("usage export survives leaving the page and filter changes, and cancels on disconnect", async () => {
    vi.useFakeTimers();
    const fixture = usageFetch();
    const cancels: { id: string }[] = [];
    native.invoke.mockImplementation(async (command: string, args?: Record<string, unknown>) => {
      if (command === "usage_export_start") return new Promise(() => {});
      if (command === "usage_export_cancel") { cancels.push(args as { id: string }); return; }
      throw "io";
    });
    const wrapper = mountUsage(fixture.fetch);
    await flushPromises();
    await wrapper.get("[data-export-start]").trigger("click");
    await flushPromises();
    const handler = native.handlers.at(-1)!;
    const id = "e".repeat(32);
    handler({ kind: "reserved", id });
    handler({ kind: "progress", rows: 5, bytes: 1024 });
    await wrapper.setProps({ active: false });
    await flushPromises();
    expect(cancels).toHaveLength(0);
    await wrapper.setProps({ active: true });
    await wrapper.get('[data-usage-filter="provider"]').setValue("key:a");
    await flushPromises();
    expect(cancels).toHaveLength(0);
    expect(wrapper.get("[data-export-stage]").text()).toContain("正在导出");

    await wrapper.setProps({ connected: false });
    await flushPromises();
    expect(cancels).toContainEqual({ id });
    expect(wrapper.get("[data-export-stage]").text()).toContain("连接已断开");
    handler({ kind: "finished", rows: 5, bytes: 1024 });
    await flushPromises();
    expect(wrapper.text()).not.toContain("已导出");
  });
});

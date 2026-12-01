import { describe, expect, it } from "vitest";
import { AuthError, HttpError, type FetchLike } from "../src/control/api/client";
import type { RoutingRequest } from "../src/control/api/schema";
import { decodeHistoryDetail } from "../src/control/history-client";
import { createTauriFetch, CONTROL_URL, type ControlEvent } from "../src/transport/tauri-fetch";
import { decodeUsagePage, decodeUsageQuery, decodeUsageSummary } from "../src/control/usage-decode";
import { readUsageSummary, queryUsageRequests } from "../src/control/usage-client";
import type {
  UsageAvailability,
  UsageMetric,
  UsageMetrics,
  UsagePageQuery,
  UsageQuery,
  UsageRank,
  UsageRankMetrics,
  UsageRequestPage,
  UsageRequestRow,
  UsageSummary,
  UsageTrendMetrics,
} from "../src/control/usage-types";

const now = "2026-10-31T00:00:00Z";
const request = (id = 1): RoutingRequest => ({
  model: "deepseek",
  request_id: id.toString(16).padStart(32, "0"),
  session_hash: "c".repeat(64),
  endpoint: "deepseek",
  provider: "a",
  upstream_model: "deepseek",
  turn: "new_turn",
  decision: "new_session",
  selection_generation: "1",
  started_at: "2026-10-30T23:59:00Z",
  dispatch_at: "2026-10-30T23:59:00Z",
  finished_at: now,
  first_byte_at: "2026-10-30T23:59:00Z",
  duration_ms: 60000,
  ttft_ms: 10,
  upstream_status: 200,
  status: "completed",
  commit_state: "yes",
  error_code: null,
  usage: { prompt_tokens: 40, cached_tokens: 20, output_tokens: 4, state: "complete" },
});

const metric = (
  value: number | null,
  availability: UsageAvailability = "available",
  known: number | null = 1,
  candidate: number | null = 1,
  unknown: number | null = 0,
): UsageMetric => ({ value, known_samples: known, candidate_samples: candidate, unknown_samples: unknown, availability });

const zeroMetric = (): UsageMetric => metric(0, "empty", 0, 0, 0);

function metrics(): UsageMetrics {
  return {
    logical_requests: metric(1),
    completed: metric(1),
    failed: zeroMetric(),
    cancelled: zeroMetric(),
    interrupted: zeroMetric(),
    inflight: zeroMetric(),
    retry_succeeded: zeroMetric(),
    retry_unknown: zeroMetric(),
    dispatch_confirmed: metric(1),
    dispatch_false: zeroMetric(),
    dispatch_unknown: zeroMetric(),
    dispatch_coverage: metric(1),
    attempt_failed: zeroMetric(),
    attempt_cancelled: zeroMetric(),
    attempt_interrupted: zeroMetric(),
    input: metric(100),
    output: metric(4),
    cached: metric(null, "unknown", 0, 1, 1),
    known_tokens: metric(104),
    input_output_coverage: metric(1),
    cache_rate: metric(0.2),
    logical_elapsed: metric(60000),
    attempt_ttft: metric(10),
    throughput: metric(4),
  };
}

const trendMetrics = (): UsageTrendMetrics => ({
  logical_requests: 1,
  dispatch_confirmed: 1,
  dispatch_unknown: 0,
  counts_availability: "available",
  input: metric(100),
  output: metric(4),
  known_tokens: metric(104),
});

const rankMetrics = (): UsageRankMetrics => ({
  logical_requests: 1,
  dispatch_confirmed: 1,
  dispatch_false: 0,
  dispatch_unknown: 0,
  counts_availability: "available",
  input: metric(100),
  output: metric(4),
  cached: metric(20),
  known_tokens: metric(104),
});

const rank = (key = "a"): UsageRank => ({ selector: { mode: "key", key }, metrics: rankMetrics() });

export function makeUsageQuery(overrides: Partial<UsageQuery> = {}): UsageQuery {
  return {
    time: { kind: "custom", timezone: "UTC", from: "2026-10-30T23:00:00Z", to: now },
    endpoint: { mode: "all" },
    provider: { mode: "all" },
    model: { mode: "all" },
    bucket: "hour",
    sort: "tokens",
    ...overrides,
  };
}

function makeRow(id = 1): UsageRequestRow {
  return {
    request: request(id),
    matching_units: [
      {
        number: 1,
        provider: "a",
        model: "deepseek",
        upstream_model: "deepseek",
        dispatch_started: true,
        evidence_source: "observed",
      },
    ],
    metrics: metrics(),
    logical_elapsed_ms: 60000,
    logical_elapsed_availability: "available",
  };
}

export function makeUsageSummary(epoch = "epoch-1"): UsageSummary {
  return {
    server_epoch: epoch,
    query_identity: "a".repeat(64),
    resolved_from: "2026-10-30T23:00:00Z",
    resolved_to: now,
    timezone: "UTC",
    read_started: "2026-10-31T00:00:01Z",
    read_finished: "2026-10-31T00:00:02Z",
    resolved_query: makeUsageQuery(),
    approx: false,
    cache: { timezone: "UTC", stats_version: 1, data_version: "v1" },
    coverage: {
      detail_retention_hours: 72,
      terminal_cap: null,
      history_retention_days: 400,
      live: true,
      completeness: "unknown",
      evidence: "no_coverage_ledger",
      detail_from_ms: Date.parse("2026-10-30T00:00:00Z"),
      detail_to_ms: Date.parse("2026-11-02T00:00:00Z"),
    },
    metrics: metrics(),
    series: [
      {
        bucket: { from_ms: 1793401200000, to_ms: 1793404800000, label: "2026-10-30T23:00:00Z" },
        metrics: trendMetrics(),
        approx: false,
      },
    ],
    providers: { items: [rank()], availability: "available" },
    models: { items: [rank("deepseek")], availability: "available" },
    endpoints: { items: [rank("deepseek")], availability: "available" },
  };
}

export function makeUsagePage(overrides: Partial<UsageRequestPage> = {}): UsageRequestPage {
  return {
    server_epoch: "epoch-1",
    query_identity: "a".repeat(64),
    resolved_from: "2026-10-30T23:00:00Z",
    resolved_to: now,
    timezone: "UTC",
    read_started: "2026-10-31T00:00:01Z",
    read_finished: "2026-10-31T00:00:02Z",
    resolved_query: makeUsageQuery(),
    coverage: {
      detail_retention_hours: 72,
      terminal_cap: null,
      history_retention_days: 400,
      live: true,
      completeness: "unknown",
      evidence: "no_coverage_ledger",
      detail_from_ms: Date.parse("2026-10-30T00:00:00Z"),
      detail_to_ms: Date.parse("2026-11-02T00:00:00Z"),
    },
    items: [makeRow()],
    next_cursor: "cursor-1",
    ...overrides,
  };
}

const clone = <T>(value: T): T => JSON.parse(JSON.stringify(value)) as T;

describe("usage strict wire decode", () => {
  it("usage strict decode preserves unknown and rejects unsafe values", () => {
    const decoded = decodeUsageSummary(clone(makeUsageSummary()));
    expect(decoded.metrics.input.value).toBe(100);
    expect(decoded.metrics.cached.value).toBeNull();
    expect(decoded.metrics.cached.availability).toBe("unknown");
    expect(decoded.metrics.logical_requests.value).toBe(1);
    expect(decoded.series[0].bucket.from_ms).toBe(1793401200000);

    const page = decodeUsagePage(clone(makeUsagePage()));
    expect(page.items[0].matching_units[0].dispatch_started).toBe(true);
    expect(page.next_cursor).toBe("cursor-1");

    const query = decodeUsageQuery(clone(makeUsageQuery({ provider: { mode: "key", key: "unknown" } })));
    expect(query.provider).toEqual({ mode: "key", key: "unknown" });
    expect(decodeUsageQuery(clone(makeUsageQuery({ model: { mode: "other", excluded: ["b", "unknown"] } }))).model)
      .toEqual({ mode: "other", excluded: ["b", "unknown"] });
    const offset = decodeUsageQuery(clone(makeUsageQuery({
      time: { kind: "custom", timezone: "America/New_York", from: "2026-11-01T01:00:00-04:00", to: "2026-11-01T01:00:00-05:00" },
    })));
    expect(offset.time.from).toBe("2026-11-01T01:00:00-04:00");
    expect(offset.time.to).toBe("2026-11-01T01:00:00-05:00");

    const zero = clone(makeUsageSummary());
    zero.metrics.input = metric(0, "available", 0, 1, 1);
    expect(decodeUsageSummary(zero).metrics.input.value).toBe(0);
    expect(decodeUsageSummary(zero).metrics.input.known_samples).toBe(0);

    const unsafe = clone(makeUsageSummary());
    unsafe.metrics.input.value = 9007199254740992;
    expect(() => decodeUsageSummary(unsafe)).toThrow();

    const fractional = clone(makeUsageSummary());
    fractional.metrics.logical_requests.value = 1.5;
    fractional.metrics.logical_requests.known_samples = 1.5;
    fractional.metrics.logical_requests.candidate_samples = 2;
    fractional.metrics.logical_requests.unknown_samples = 0.5;
    fractional.series[0]!.approx = true;
    expect(decodeUsageSummary(fractional).metrics.logical_requests.value).toBe(1.5);
    expect(decodeUsageSummary(fractional).series[0]!.approx).toBe(true);
    const fractionalPage = clone(makeUsagePage());
    fractionalPage.items[0]!.metrics.logical_requests.value = 1.5;
    expect(() => decodeUsagePage(fractionalPage)).toThrow();

    const missing = clone(makeUsageSummary());
    delete (missing.metrics.cached as { value?: unknown }).value;
    expect(() => decodeUsageSummary(missing)).toThrow();

    const nullObject = clone(makeUsageSummary());
    (nullObject as unknown as Record<string, unknown>).endpoint = null;
    expect(() => decodeUsageSummary(nullObject)).toThrow();

    const samples = clone(makeUsageSummary());
    samples.metrics.dispatch_coverage.known_samples = 1;
    samples.metrics.dispatch_coverage.candidate_samples = 2;
    samples.metrics.dispatch_coverage.unknown_samples = 0;
    expect(() => decodeUsageSummary(samples)).toThrow();

    const availability = clone(makeUsageSummary());
    (availability.metrics.cached as { availability: string }).availability = "invented";
    expect(() => decodeUsageSummary(availability)).toThrow();

    const series = clone(makeUsageSummary());
    series.series = Array(337).fill(series.series[0]);
    expect(decodeUsageSummary(clone(series)).series).toHaveLength(337);
    series.series.push(series.series[0]!);
    expect(() => decodeUsageSummary(series)).toThrow();
    series.resolved_query.bucket = "day";
    series.series = Array(1002).fill(series.series[0]);
    expect(decodeUsageSummary(clone(series)).series).toHaveLength(1002);
    series.series = Array(1003).fill(series.series[0]);
    expect(() => decodeUsageSummary(series)).toThrow();

    const ranking = clone(makeUsageSummary());
    ranking.providers.items = Array(23).fill(rank());
    expect(() => decodeUsageSummary(ranking)).toThrow();

    const rows = clone(makeUsagePage());
    rows.items = Array(101).fill(makeRow());
    expect(() => decodeUsagePage(rows)).toThrow();

    const units = clone(makeUsagePage());
    units.items[0].request.attempt_count = 1041;
    units.items[0].matching_units = Array(4).fill(makeRow().matching_units[0]);
    expect(decodeUsagePage(units).items[0].matching_units).toHaveLength(4);

    const tooManyUnits = clone(makeUsagePage());
    tooManyUnits.items[0].matching_units = Array(5).fill(makeRow().matching_units[0]);
    expect(() => decodeUsagePage(tooManyUnits)).toThrow();

    const next = clone(makeUsagePage());
    delete (next as { next_cursor?: unknown }).next_cursor;
    expect(() => decodeUsagePage(next)).toThrow();

    const identity = clone(makeUsagePage());
    (identity as { query_identity: string }).query_identity = "not-a-hash";
    expect(() => decodeUsagePage(identity)).toThrow();

    const time = clone(makeUsagePage());
    time.read_started = "2026-10-31 00:00:01";
    expect(() => decodeUsagePage(time)).toThrow();

    const additive = clone(makeUsageSummary());
    (additive as unknown as Record<string, unknown>).private_key = "SECRET";
    expect(() => decodeUsageSummary(additive)).toThrow();

    expect(() => decodeUsageQuery({ ...makeUsageQuery(), time: { kind: "custom", timezone: "UTC", from: now } })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), time: { kind: "today", timezone: "UTC", from: now } })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), provider: { mode: "key", key: "A" } })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), model: { mode: "other", excluded: ["a", "a"] } })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), status: null })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), private_key: "SECRET" })).toThrow();
    expect(() => decodeUsageQuery({ ...makeUsageQuery(), time: { kind: "custom", timezone: "UTC", from: now, to: "2026-10-30T23:00:00+01:00" } })).toThrow();
  });

  it("usage query enforces the bucket-dependent span and 1000-day coverage", () => {
    const custom = (from: string, to: string, bucket: "hour" | "day") =>
      makeUsageQuery({ time: { kind: "custom", timezone: "UTC", from, to }, bucket });
    const hour14d = custom("2026-11-01T05:00:00Z", "2026-11-15T05:00:00Z", "hour");
    expect(decodeUsageQuery(hour14d).bucket).toBe("hour");
    expect(() => decodeUsageQuery(custom("2026-11-01T05:00:00Z", "2026-11-15T05:00:00.001Z", "hour"))).toThrow();
    expect(() => decodeUsageQuery(custom("2026-11-01T05:00:00Z", "2026-11-16T05:00:00Z", "hour"))).toThrow();
    const day1000d = custom("2026-11-01T05:00:00Z", "2029-07-28T05:00:00Z", "day");
    expect(decodeUsageQuery(day1000d).time).toMatchObject({ to: "2029-07-28T05:00:00Z" });
    expect(() => decodeUsageQuery(custom("2026-11-01T05:00:00Z", "2029-07-28T05:00:00.001Z", "day"))).toThrow();
    // A long span cannot borrow the day allowance through the hour bucket.
    expect(() => decodeUsageQuery(custom("2026-11-01T05:00:00Z", "2029-07-28T05:00:00Z", "hour"))).toThrow();
    expect(() => decodeUsageQuery(custom("2026-11-01T05:00:00Z", "2029-11-01T05:00:00Z", "day"))).toThrow();

    // Both the pre-1000-day and current retention metadata decode and preserve.
    const summary400 = clone(makeUsageSummary());
    summary400.coverage.history_retention_days = 400;
    expect(decodeUsageSummary(summary400).coverage.history_retention_days).toBe(400);
    const summary1000 = clone(makeUsageSummary());
    summary1000.coverage.history_retention_days = 1000;
    expect(decodeUsageSummary(summary1000).coverage.history_retention_days).toBe(1000);
    for (const value of [399, 401, 999, 1001]) {
      const invalid = clone(makeUsageSummary());
      (invalid.coverage as { history_retention_days: number }).history_retention_days = value;
      expect(() => decodeUsageSummary(invalid)).toThrow();
    }
  });

  it("usage client preserves auth and bounds on its fixed POST paths", async () => {
    const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
    let reply = new Response(JSON.stringify(makeUsageSummary()));
    const fetch: FetchLike = async (url, init) => {
      calls.push({ url, init });
      return reply;
    };
    const options = { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: new AbortController().signal };
    const summary = await readUsageSummary(options, makeUsageQuery());
    expect(summary.metrics.input.value).toBe(100);
    expect(calls[0].url).toBe(`${CONTROL_URL}/api/v3/usage/summary`);
    expect(calls[0].init.method).toBe("POST");
    expect(JSON.parse(calls[0].init.body ?? "")).toEqual(makeUsageQuery());
    const query: UsagePageQuery = { query: makeUsageQuery(), limit: 100, cursor: "cursor-1" };
    reply = new Response(JSON.stringify(makeUsagePage({ next_cursor: null })));
    const page = await queryUsageRequests(options, query);
    expect(page.items).toHaveLength(1);
    expect(calls[1].url).toBe(`${CONTROL_URL}/api/v3/usage/requests/query`);
    expect(JSON.parse(calls[1].init.body ?? "")).toEqual(query);

    reply = new Response("{}", { status: 401 });
    await expect(readUsageSummary(options, makeUsageQuery())).rejects.toBeInstanceOf(AuthError);
    reply = new Response("{}", { status: 404 });
    await expect(readUsageSummary(options, makeUsageQuery())).rejects.toMatchObject({ status: 404 } satisfies Partial<HttpError>);
    reply = new Response(JSON.stringify(makeUsagePage({ items: Array(101).fill(makeRow()) })));
    await expect(queryUsageRequests(options, query)).rejects.toThrow();
  });

  it("usage client allows a large successful summary but keeps the page bound", async () => {
    const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
    let reply: Response;
    const fetch: FetchLike = async (url, init) => {
      calls.push({ url, init });
      return reply;
    };
    const options = { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: new AbortController().signal };

    // A 1002-point day series is a legal summary that exceeds the shared page
    // envelope; the transport must accept it up to the 2 MiB summary cap.
    const big = clone(makeUsageSummary());
    big.resolved_query.bucket = "day";
    big.series = Array(1002).fill(big.series[0]);
    const bigBody = JSON.stringify(big);
    expect(new TextEncoder().encode(bigBody).byteLength).toBeGreaterThan(256 * 1024);
    expect(new TextEncoder().encode(bigBody).byteLength).toBeLessThan(2 * 1024 * 1024);
    reply = new Response(bigBody);
    const summary = await readUsageSummary(options, makeUsageQuery({ bucket: "day" }));
    expect(summary.series).toHaveLength(1002);
    expect(calls[0].url).toBe(`${CONTROL_URL}/api/v3/usage/summary`);

    // The 256 KiB page bound is unchanged: whitespace padding keeps the JSON
    // decodable while crossing the transport limit.
    reply = new Response(" ".repeat(300 * 1024) + JSON.stringify(makeUsagePage()));
    await expect(queryUsageRequests(options, { query: makeUsageQuery(), limit: 100 })).rejects.toThrow();
  });

  it("usage route rejects duplicate, unknown, null, non-UTF8 and oversized bodies before IPC", async () => {
    function setup() {
      const opens: Record<string, unknown>[] = [];
      let send!: (event: ControlEvent) => void;
      let resolve!: (id: string) => void;
      const transport = createTauriFetch({
        channel: handler => { send = handler; return {}; },
        invoke: (command, args) => {
          if (command === "control_cancel") return Promise.resolve();
          opens.push(args!);
          return new Promise<string>(r => { resolve = r; });
        },
      });
      return { opens, transport, send: (e: ControlEvent) => send(e), resolve: () => resolve("1") };
    }
    const call = async (h: ReturnType<typeof setup>, path: string, method: string, body?: string) => {
      const controller = new AbortController();
      return h.transport.fetch(CONTROL_URL + path, { method, headers: {}, signal: controller.signal, body });
    };

    const summary = setup();
    const summaryResponse = call(summary, "/api/v3/usage/summary", "POST", JSON.stringify(makeUsageQuery()));
    expect(summary.opens[0]?.route).toEqual({ kind: "usage_summary", query: makeUsageQuery() });
    summary.send({ kind: "head", status: 200 }); summary.send({ kind: "end" }); summary.resolve();
    await summaryResponse;

    const page = setup();
    const pageBody = { query: makeUsageQuery(), limit: 100, cursor: "cursor-1" };
    const pageResponse = call(page, "/api/v3/usage/requests/query", "POST", JSON.stringify(pageBody));
    expect(page.opens[0]?.route).toEqual({ kind: "usage_query", query: pageBody });
    page.send({ kind: "head", status: 200 }); page.send({ kind: "end" }); page.resolve();
    await pageResponse;

    const cache = setup();
    const cacheBody = {
      filters: { endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } },
      timezone: "UTC", action: "prepare",
    };
    const cacheResponse = call(cache, "/api/v3/usage/cache", "POST", JSON.stringify(cacheBody));
    expect(cache.opens[0]?.route).toEqual({ kind: "usage_cache", request: cacheBody });
    cache.send({ kind: "head", status: 200 }); cache.send({ kind: "end" }); cache.resolve();
    await cacheResponse;

    const calendar = setup();
    const calendarBody = { timezone: "Asia/Tokyo", source: "legacy", endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } };
    const calendarResponse = call(calendar, "/api/v3/usage/calendar", "POST", JSON.stringify(calendarBody));
    expect(calendar.opens[0]?.route).toEqual({ kind: "usage_calendar", query: calendarBody });
    calendar.send({ kind: "head", status: 200 }); calendar.send({ kind: "end" }); calendar.resolve();
    await calendarResponse;

    const valid = JSON.stringify(makeUsageQuery());
    const duplicate = valid.slice(0, -1) + ',"sort":"tokens"}';
    const cases: [string, string, string | undefined, RegExp][] = [
      ["/api/v3/usage/summary", "GET", valid, /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", undefined, /^invalid_request$/],
      ["/api/v3/usage/summary?x=1", "POST", valid, /^invalid_request$/],
      ["/api/v3/usage/summary/", "POST", valid, /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", duplicate, /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", JSON.stringify({ ...makeUsageQuery(), private_key: "SECRET" }), /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", JSON.stringify({ ...makeUsageQuery(), status: null }), /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", `{"time":{"kind":"custom","timezone":"\uD800","from":"${now}","to":"${now}"},"endpoint":{"mode":"all"},"provider":{"mode":"all"},"model":{"mode":"all"},"bucket":"hour","sort":"tokens"}`, /^invalid_request$/],
      ["/api/v3/usage/summary", "POST", " ".repeat(8 * 1024 + 1) + valid, /^too_large$/],
      ["/api/v3/usage/requests/query", "POST", JSON.stringify({ query: makeUsageQuery(), private_key: "SECRET" }), /^invalid_request$/],
      ["/api/v3/usage/requests/query", "POST", JSON.stringify({ query: makeUsageQuery(), limit: 0 }), /^invalid_request$/],
      ["/api/v3/usage/requests/query", "POST", JSON.stringify({ query: makeUsageQuery(), cursor: "x".repeat(2049) }), /^invalid_request$/],
      ["/api/v3/usage/cache", "GET", JSON.stringify(cacheBody), /^invalid_request$/],
      ["/api/v3/usage/cache", "POST", JSON.stringify({ ...cacheBody, action: "retry" }), /^invalid_request$/],
      ["/api/v3/usage/cache", "POST", JSON.stringify({ ...cacheBody, action: "rebuild", range: { from: now, to: now } }), /^invalid_request$/],
      ["/api/v3/usage/cache", "POST", JSON.stringify({ ...cacheBody, private_key: "SECRET" }), /^invalid_request$/],
      ["/api/v3/usage/calendar", "POST", JSON.stringify({ endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } }), /^invalid_request$/],
      ["/api/v3/usage/calendar", "POST", JSON.stringify({ ...calendarBody, source: "guess" }), /^invalid_request$/],
    ];
    for (const [path, method, body, error] of cases) {
      const h = setup();
      await expect(call(h, path, method, body)).rejects.toThrow(error);
      expect(h.opens).toEqual([]);
    }
  });
});

describe("usage history detail additive observation", () => {
  const decision = {
    version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "",
    selected_generation: "0", source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null,
    desired_provider: null, group_state: null, binding_provider: null, binding_model: null,
    cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [],
  };
  it("usage history detail requires the observation field, accepts explicit null and rejects an illegal present value", () => {
    const base = { request: request(), decision, attempts: [], skips: [], attempt_usage: null, dispatch_started: null };
    const detail = decodeHistoryDetail(base);
    expect(detail.dispatch_started).toBeNull();
    const missing = { ...base };
    delete (missing as any).dispatch_started;
    expect(() => decodeHistoryDetail(missing)).toThrow();
    const withAttempt = {
      ...base,
      attempts: [{
        number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "d".repeat(64),
        reason: "initial", started_at_ms: 1793400000000, finished_at_ms: 1793400060000, recovered_at_ms: null,
        ttft_ms: 10, upstream_status: 200, status: "completed", error_code: null,
        downstream_commit_state: "yes", prompt_tokens: 40, cached_tokens: 20, output_tokens: 4, usage_state: "complete", dispatch_started: null,
      }],
    };
    const decoded = decodeHistoryDetail(withAttempt);
    expect(decoded.attempts[0].dispatch_started).toBeNull();
    const missingAttempt = { ...withAttempt, attempts: [{ ...withAttempt.attempts[0] }] };
    delete (missingAttempt.attempts[0] as any).dispatch_started;
    expect(() => decodeHistoryDetail(missingAttempt)).toThrow();
    expect(decodeHistoryDetail({ ...withAttempt, dispatch_started: true, attempts: [{ ...withAttempt.attempts[0], dispatch_started: false }] }).attempts[0].dispatch_started).toBe(false);
    expect(() => decodeHistoryDetail({ ...withAttempt, dispatch_started: "yes" })).toThrow();
    expect(() => decodeHistoryDetail({ ...withAttempt, attempts: [{ ...withAttempt.attempts[0], dispatch_started: 1 }] })).toThrow();
  });
});

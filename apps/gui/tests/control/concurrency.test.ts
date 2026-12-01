import { describe, expect, it } from "vitest";
import type { FetchSnapshotOptions } from "../../src/control/api/client";
import { DecodeError } from "../../src/control/api/decode";
import { readUsageConcurrency, usageConcurrencyQuery } from "../../src/control/concurrency-client";
import { decodeUsageConcurrency } from "../../src/control/concurrency-decode";
import { USAGE_CONCURRENCY_PATH, type UsageConcurrencyDetail } from "../../src/control/concurrency-types";

const detail = (): UsageConcurrencyDetail => ({
  provider: "acme",
  as_of_ms: 1_800_000,
  limit_concurrency: 3,
  window: { from_ms: 0, to_ms: 1_800_000 },
  day: { from_ms: 1_000_000, to_ms: 1_800_000 },
  avg72: {
    levels: [
      { concurrency: 1, sample_ms: 900_000, total_tps: 900, line_tps: 850, enough: true },
      { concurrency: 2, sample_ms: 600_000, total_tps: 1200, line_tps: null, enough: true },
      { concurrency: 16, sample_ms: 60_000, total_tps: 0, line_tps: 0, enough: false },
    ],
    summary: { busy_ms: 1_560_000, avg_concurrency: 1.4, total_tps: 1000.5, line_tps: null },
  },
  today: {
    levels: [{ concurrency: 1, sample_ms: 60_000, total_tps: 900, line_tps: 900, enough: false }],
    summary: { busy_ms: 60_000, avg_concurrency: 1, total_tps: 900, line_tps: 900 },
    series: [
      { start_ms: 1_000_000, busy_ms: 60_000, avg_concurrency: 1, total_tps: 900, line_tps: 900 },
      { start_ms: 2_800_000, busy_ms: 0, avg_concurrency: null, total_tps: null, line_tps: null },
    ],
  },
  verdict: { kind: "saturated_flat", best: 2, best_total_tps: 1200 },
  excluded: { interrupted: 2, open: 1 },
});

const detailEnvelope = () => ({ choices: [], detail: detail() });
const discovery = () => ({ choices: [{ provider: "acme", vendor: "opencode-go" }], detail: null });

function clone<T>(value: T): T {
  return JSON.parse(JSON.stringify(value)) as T;
}

describe("usage concurrency decoder", () => {
  it("accepts discovery choices and the exact detail shape", () => {
    expect(decodeUsageConcurrency(discovery())).toEqual(discovery());
    expect(decodeUsageConcurrency(detailEnvelope())).toEqual(detailEnvelope());
  });

  it("keeps suppressed buckets and unknown endpoint values null", () => {
    const decoded = decodeUsageConcurrency(detailEnvelope());
    expect(decoded.detail?.today.series[1]).toEqual({
      start_ms: 2_800_000, busy_ms: 0, avg_concurrency: null, total_tps: null, line_tps: null,
    });
    expect(decoded.detail?.avg72.summary.line_tps).toBeNull();
  });

  it("rejects unknown fields at every contract boundary", () => {
    const cases: unknown[] = [];
    const envelopeExtra = clone(detailEnvelope()) as Record<string, any>;
    envelopeExtra.extra = 1;
    cases.push(envelopeExtra);
    const detailExtra = clone(detailEnvelope());
    (detailExtra.detail as any).extra = 1;
    cases.push(detailExtra);
    const windowExtra = clone(detailEnvelope());
    (windowExtra.detail as any).window.extra = 1;
    cases.push(windowExtra);
    const levelExtra = clone(detailEnvelope());
    (levelExtra.detail as any).avg72.levels[0].extra = 1;
    cases.push(levelExtra);
    const summaryExtra = clone(detailEnvelope());
    (summaryExtra.detail as any).today.summary.extra = 1;
    cases.push(summaryExtra);
    const bucketExtra = clone(detailEnvelope());
    (bucketExtra.detail as any).today.series[0].extra = 1;
    cases.push(bucketExtra);
    const verdictExtra = clone(detailEnvelope());
    (verdictExtra.detail as any).verdict.extra = 1;
    cases.push(verdictExtra);
    const excludedExtra = clone(detailEnvelope());
    (excludedExtra.detail as any).excluded.extra = 1;
    cases.push(excludedExtra);
    const choiceExtra = { choices: [{ provider: "acme", vendor: "", extra: 1 }], detail: null };
    cases.push(choiceExtra);
    for (const value of cases) {
      expect(() => decodeUsageConcurrency(value)).toThrow(DecodeError);
    }
  });

  it("accepts finite rates above the safe integer range and keeps integer fields exact", () => {
    const large = clone(detailEnvelope());
    (large.detail as any).avg72.levels[0].total_tps = 1e300;
    (large.detail as any).avg72.levels[0].line_tps = Number.MAX_SAFE_INTEGER + 4096;
    (large.detail as any).today.summary.total_tps = 1e300;
    (large.detail as any).verdict.best_total_tps = 1e300;
    const decoded = decodeUsageConcurrency(large);
    expect(decoded.detail?.avg72.levels[0]?.total_tps).toBe(1e300);
    expect(decoded.detail?.avg72.levels[0]?.line_tps).toBe(Number.MAX_SAFE_INTEGER + 4096);

    for (const mutate of [
      (v: any) => { v.detail.avg72.levels[0].total_tps = Number.POSITIVE_INFINITY; },
      (v: any) => { v.detail.avg72.levels[0].total_tps = -1; },
      (v: any) => { v.detail.avg72.levels[0].sample_ms = 9007199254740992; },
      (v: any) => { v.detail.today.series[0].busy_ms = 1.5; },
      (v: any) => { v.detail.excluded.open = 2 ** 53; },
    ]) {
      const value = clone(detailEnvelope());
      mutate(value);
      expect(() => decodeUsageConcurrency(value)).toThrow(DecodeError);
    }
  });

  it("rejects malformed envelopes, duplicate choices, bad levels and mixed forms", () => {
    const cases: unknown[] = [
      null,
      [],
      {},
      { choices: null, detail: null },
      { choices: [], detail: null, extra: 1 },
      { choices: [{ provider: "ACME", vendor: "" }], detail: null },
      { choices: [{ provider: "acme", vendor: "" }, { provider: "acme", vendor: "" }], detail: null },
      { choices: [], detail: detail(), extra: true },
      { choices: [{ provider: "acme", vendor: "" }], detail: detail() },
    ];
    const bad = clone(detailEnvelope());
    (bad.detail as any).avg72.levels[0].concurrency = 17;
    cases.push(bad);
    const unsorted = clone(detailEnvelope());
    (unsorted.detail as any).avg72.levels.reverse();
    cases.push(unsorted);
    const badKind = clone(detailEnvelope());
    (badKind.detail as any).verdict.kind = "unknown";
    cases.push(badKind);
    const badNull = clone(detailEnvelope());
    (badNull.detail as any).today.series[0].busy_ms = null;
    cases.push(badNull);
    for (const value of cases) {
      expect(() => decodeUsageConcurrency(value)).toThrow(DecodeError);
    }
  });
});

describe("usage concurrency client", () => {
  const options = (fetch: FetchSnapshotOptions["fetch"]): FetchSnapshotOptions => ({
    baseUrl: "tauri-control://core", token: "", fetch, signal: new AbortController().signal,
  });

  it("builds only the exact provider and canonical UTC millisecond query", () => {
    expect(usageConcurrencyQuery({ provider: "acme", day_start: "2026-11-26T00:00:00.000Z" }))
      .toBe("?provider=acme&day_start=2026-11-26T00:00:00.000Z");
    for (const selection of [
      { provider: "ACME", day_start: "2026-11-26T00:00:00.000Z" },
      { provider: "acme", day_start: "2026-11-26T00:00:00Z" },
      { provider: "acme", day_start: "2026-02-30T00:00:00.000Z" },
      { provider: "acme", day_start: "2026-11-26T24:00:00.000Z" },
    ]) {
      expect(() => usageConcurrencyQuery(selection)).toThrow(DecodeError);
    }
  });

  it("reads discovery without a query and verifies the returned detail identity", async () => {
    const calls: string[] = [];
    const response = (body: unknown) => new Response(JSON.stringify(body), { status: 200, headers: { "content-type": "application/json" } });
    const discoveryFetch = async (url: string | URL | Request) => {
      calls.push(String(url));
      return response(discovery());
    };
    await expect(readUsageConcurrency(options(discoveryFetch))).resolves.toEqual(discovery());
    expect(calls).toEqual(["tauri-control://core" + USAGE_CONCURRENCY_PATH]);

    const detailFetch = async (url: string | URL | Request) => {
      calls.push(String(url));
      return response(detailEnvelope());
    };
    const selection = { provider: "acme", day_start: "1970-01-01T00:16:40.000Z" };
    const decoded = await readUsageConcurrency(options(detailFetch), selection);
    expect(decoded.detail?.provider).toBe("acme");
    expect(decoded.detail?.day.from_ms).toBe(1_000_000);
    expect(calls[1]).toBe("tauri-control://core" + USAGE_CONCURRENCY_PATH + usageConcurrencyQuery(selection));

    const mismatch = async () => response({ ...detailEnvelope(), detail: { ...detail(), provider: "other" } });
    await expect(readUsageConcurrency(options(mismatch), selection)).rejects.toThrow(DecodeError);
  });
});

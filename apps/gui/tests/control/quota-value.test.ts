import { describe, expect, it } from "vitest";
import type { FetchSnapshotOptions } from "../../src/control/api/client";
import { AuthError, HttpError } from "../../src/control/api/client";
import { DecodeError } from "../../src/control/api/decode";
import { readQuotaValue, quotaValueQuery } from "../../src/control/quota-value-client";
import { decodeQuotaValue } from "../../src/control/quota-value-decode";
import { QUOTA_VALUE_PATH } from "../../src/control/quota-value-types";

const discovery = () => ({
  trial: true,
  choices: [
    { provider: "go-b", vendor: "opencode-go", window: "rolling" },
    { provider: "deepseek", vendor: "deepseek", window: "monthly" },
  ],
  detail: null,
});

const cycle = () => ({
  start_ms: 1000,
  end_ms: 2000,
  reset_ms: 3000,
  in_progress: true,
  unit: "percent",
  limit: 100,
  used: 30,
  used_percent: 30,
  advance_percent: 25,
  resolution: 1,
  flags: ["low_usage", "gap"],
  tokens: { input: 1000, cached: 500, output: 200, total: 1700, unpriced: null, missing: false, requests: 3, failed: 0, incomplete_usage: 0, cached_unknown: 0 },
  deepseek: { currency: "CNY", value: 1.5, low: 1.2, high: 2, unused: 8.5, complete: true, unpriced_tokens: 0 },
  provider: { currency: "USD", value: 0.5, low: null, high: null, unused: 1.5, complete: true, unpriced_tokens: null },
  estimate: { money: { value: 12.5, low: 11, high: 14 }, tokens: { value: 123456, low: 120000, high: 130000 } },
});

const detail = () => ({
  provider: "go-b",
  vendor: "opencode-go",
  window: "rolling",
  window_info: { mechanism: "rolling", period: "five_hour", duration_ms: 18_000_000 },
  from_ms: 1000,
  to_ms: 2000,
  as_of_ms: 2000,
  currency: "USD",
  price_basis: "provider",
  current: {
    cycle: cycle(),
    forecast: {
      state: "remains",
      measured: true,
      exhausts_at_ms: null,
      at_reset_used: 80,
      at_reset_used_percent: 80,
      at_reset_value: 32,
      remaining_percent: 20,
      remaining_value: 8,
      remaining_tokens: 50000,
      speed: { unit: "hour", percent: 12.5, value: 0.5, currency: "USD", tokens: 1234.5 },
    },
    chart: [
      { at_ms: 1000, used_percent: 5, value: 2, currency: "USD", tokens: 1000 },
      { at_ms: 2000, used_percent: 30, value: 12.5, currency: "USD", tokens: 6000 },
    ],
  },
  cycles: [cycle()],
  estimate: {
    combined: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 400000, low: null, high: null }, cycles: 2, current_included: true, start_ms: 1000, end_ms: 2000 },
    full: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 400000, low: null, high: null }, source: "combined" },
    reference: { type: "official", value: 12, currency: "USD", source: "opencode.ai/docs/go", source_date: "2026-11-01", tokens: 120000, cycles: 0 },
    diff_percent: -3.5,
    conclusion: "normal",
  },
  limitations: [],
  trial: null,
});

const detailEnvelope = () => ({ trial: true, choices: [], detail: detail() });

const emptyDetail = () => ({
  provider: "p",
  vendor: "",
  window: "rolling",
  window_info: { mechanism: "unknown", period: "unknown", duration_ms: 0 },
  from_ms: 0,
  to_ms: 0,
  as_of_ms: 0,
  currency: "",
  price_basis: "none",
  current: null,
  cycles: [],
  estimate: { combined: null, full: null, reference: null, diff_percent: null, conclusion: "insufficient" },
  limitations: ["no_reads"],
  trial: null,
});

function raw(): Record<string, any> {
  return JSON.parse(JSON.stringify(detailEnvelope()));
}

describe("quota value decoder", () => {
  it("accepts discovery choices and one complete money/token detail", () => {
    expect(decodeQuotaValue(discovery())).toEqual(discovery());
    expect(decodeQuotaValue(detailEnvelope())).toEqual(detailEnvelope());
  });

  it("keeps every unknown value explicit and accepts the empty detail form", () => {
    expect(decodeQuotaValue({ trial: true, choices: [], detail: emptyDetail() }).detail).toEqual(emptyDetail());
  });

  it("rejects malformed envelopes, duplicate choices and mixed forms", () => {
    const cases: unknown[] = [
      null,
      [],
      {},
      { trial: false, choices: [], detail: null },
      { trial: "true", choices: [], detail: null },
      { trial: true, choices: null, detail: null },
      { trial: true, choices: [], detail: null, extra: 1 },
      { trial: true, choices: [{ provider: "P", vendor: "", window: "rolling" }], detail: null },
      { trial: true, choices: [{ provider: "p", vendor: "", window: "rolling/x" }], detail: null },
      { trial: true, choices: [{ provider: "p", vendor: "bad\u0007", window: "rolling" }], detail: null },
      { trial: true, choices: [{ provider: "p", vendor: "", window: "rolling" }, { provider: "p", vendor: "v", window: "rolling" }], detail: null },
      { trial: true, choices: [{ provider: "p", vendor: "", window: "rolling" }], detail: detail() },
    ];
    for (const value of cases) expect(() => decodeQuotaValue(value)).toThrow(DecodeError);
  });

  it("rejects malformed detail objects and closed enum values", () => {
    const reject = (change: (value: Record<string, any>) => void) => {
      const value = raw();
      change(value);
      expect(() => decodeQuotaValue(value)).toThrow(DecodeError);
    };
    reject(value => { value.detail.secret = "PRIVATE_SENTINEL"; });
    reject(value => { delete value.detail.window_info; });
    reject(value => { value.detail.price_basis = "official"; });
    reject(value => { value.detail.window_info.mechanism = "fixed"; });
    reject(value => { value.detail.window_info.period = "minute"; });
    reject(value => { value.detail.cycles = null; });
    reject(value => { value.detail.limitations = [null]; });
    reject(value => { value.detail.current.cycle.flags = ["low_usage", "low_usage"]; });
    reject(value => { value.detail.current.cycle.flags = ["private"]; });
    reject(value => { value.detail.current.cycle.tokens.requests = -1; });
    reject(value => { value.detail.current.cycle.tokens.requests = Number.MAX_SAFE_INTEGER + 1; });
    reject(value => { value.detail.current.cycle.limit = Infinity; });
    reject(value => { value.detail.current.cycle.deepseek.currency = "USD\n"; });
    reject(value => { value.detail.current.forecast.state = "never"; });
    reject(value => { value.detail.current.forecast.speed.unit = "minute"; });
    reject(value => { value.detail.current.forecast.speed.value = Number.POSITIVE_INFINITY; });
    reject(value => { value.detail.current.chart[0].at_ms = -1; });
    reject(value => { value.detail.estimate.conclusion = "bad"; });
    reject(value => { value.detail.estimate.full.source = "estimated"; });
    reject(value => { value.detail.estimate.full.money = { value: 1, low: null }; });
    reject(value => { value.detail.estimate.reference.type = "median"; });
    reject(value => { value.detail.estimate.reference.cycles = null; });
    reject(value => { value.detail.trial = "yes"; });
    reject(value => { value.detail.current = null; value.detail.estimate.full.tokens = { value: 1.5, low: null, high: null }; });
    reject(value => { value.detail.current = null; value.detail.estimate.full.tokens = { value: 1, low: -1, high: null }; });
  });
});

function options(fetch: FetchSnapshotOptions["fetch"]): FetchSnapshotOptions {
  return { baseUrl: "http://127.0.0.1:8788", token: "SYNTHETIC_ONLY", fetch, signal: new AbortController().signal };
}

describe("quota value read", () => {
  it("reads discovery and one selection through the fixed GET path", async () => {
    const calls: { url: string; init: { method: string; headers: Record<string, string> } }[] = [];
    const fetch = async (url: string, init: { method: string; headers: Record<string, string> }) => {
      calls.push({ url, init });
      return new Response(JSON.stringify(calls.length === 1 ? discovery() : detailEnvelope()));
    };
    expect(await readQuotaValue(options(fetch))).toEqual(discovery());
    expect(await readQuotaValue(options(fetch), { provider: "go-b", window: "rolling", from: "2026-11-01T00:00:00.000Z", to: "2026-11-25T12:30:00.000Z" })).toEqual(detailEnvelope());
    expect(calls.map(call => call.url)).toEqual([
      `http://127.0.0.1:8788${QUOTA_VALUE_PATH}`,
      `http://127.0.0.1:8788${QUOTA_VALUE_PATH}?provider=go-b&window=rolling&from=2026-11-01T00:00:00.000Z&to=2026-11-25T12:30:00.000Z`,
    ]);
    expect(calls.every(call => call.init.method === "GET" && call.init.headers.authorization === "Bearer SYNTHETIC_ONLY")).toBe(true);
  });

  it("refuses a mismatched or absent detail identity", async () => {
    const other = detail(); other.provider = "other";
    await expect(readQuotaValue(options(async () => new Response(JSON.stringify({ trial: true, choices: [], detail: other }))), { provider: "go-b", window: "rolling" })).rejects.toBeInstanceOf(DecodeError);
    await expect(readQuotaValue(options(async () => new Response(JSON.stringify(discovery()))), { provider: "go-b", window: "rolling" })).rejects.toBeInstanceOf(DecodeError);
    await expect(readQuotaValue(options(async () => new Response(JSON.stringify(detailEnvelope()))))).rejects.toBeInstanceOf(DecodeError);
  });

  it("maps HTTP and decode failures without reading an error body", async () => {
    for (const [status, error] of [[401, AuthError], [403, AuthError], [404, HttpError], [422, HttpError], [503, HttpError]] as const) {
      await expect(readQuotaValue(options(async () => new Response("PRIVATE_SENTINEL", { status })))).rejects.toBeInstanceOf(error);
    }
    await expect(readQuotaValue(options(async () => new Response("not JSON PRIVATE_SENTINEL")))).rejects.toBeInstanceOf(DecodeError);
  });

  it("validates selection before any network call", () => {
    expect(() => quotaValueQuery({ provider: "go-b", window: "rolling" })).not.toThrow();
    for (const selection of [
      { provider: "GO-B", window: "rolling" },
      { provider: "go-b", window: "rolling/other" },
      { provider: "go-b", window: "rolling", from: "2026-11-01T00:00:00Z" },
      { provider: "go-b", window: "rolling", from: "2026-11-01T08:00:00+08:00" },
      { provider: "go-b", window: "rolling", from: "2026-02-30T00:00:00.000Z" },
      { provider: "go-b", window: "rolling", from: "2026-11-25T00:00:00.000Z", to: "2026-11-24T00:00:00.000Z" },
      { provider: "go-b", window: "rolling", from: "2026-01-01T00:00:00.000Z", to: "2027-01-03T00:00:00.000Z" },
    ]) expect(() => quotaValueQuery(selection)).toThrow(DecodeError);
  });
});

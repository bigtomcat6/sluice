import { describe, expect, it } from "vitest";
import type { FetchLike } from "../src/control/api/client";
import {
  decodeUsageCacheRequest, decodeUsageCacheStatus, readUsageCache, USAGE_CACHE_BUDGET_BYTES,
} from "../src/control/usage-cache-client";
import { CONTROL_URL } from "../src/transport/tauri-fetch";

const filters = { endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" } } as const;
const request = { filters, timezone: "UTC", action: "read" } as const;
function status(overrides: Record<string, unknown> = {}) {
  return {
    server_epoch: "epoch-1",
    cache_key: "cache-key-1",
    generation: "gen-1",
    stats_version: 1,
    cache_timezone: "UTC",
    current_timezone: "UTC",
    state: "running",
    days: [
      { date: "2026-11-15", state: "ready", data_version: "v1" },
      { date: "2026-11-16", state: "running", data_version: null },
    ],
    ranges: { today: "ready", "7d": "running", "14d": "pending", custom: "pending" },
    storage: { budget_bytes: USAGE_CACHE_BUDGET_BYTES, used_bytes: 1024, state: "within_budget" },
    ...overrides,
  };
}
const clone = <T>(value: T): T => JSON.parse(JSON.stringify(value)) as T;

describe("usage cache strict wire", () => {
  it("decodes read/prepare/retry requests and a running status envelope", () => {
    expect(decodeUsageCacheRequest(clone(request))).toEqual(request);
    expect(decodeUsageCacheRequest({ ...request, action: "prepare", generation: "g" })).toMatchObject({ action: "prepare", generation: "g" });
    expect(decodeUsageCacheRequest({
      ...request,
      action: "prepare",
      range: { from: "2026-11-16T00:00:00+05:45", to: "2026-11-16T01:00:00+05:45" },
    })).toMatchObject({ action: "prepare", range: { from: "2026-11-16T00:00:00+05:45" } });
    expect(decodeUsageCacheRequest({ ...request, action: "retry", generation: "failed-gen" })).toMatchObject({ action: "retry", generation: "failed-gen" });
    expect(decodeUsageCacheStatus(clone(status()))).toEqual(status());
    expect(decodeUsageCacheStatus(clone(status({ state: "timezone_mismatch", cache_timezone: "Europe/Berlin", current_timezone: "Asia/Tokyo" }))))
      .toMatchObject({ state: "timezone_mismatch", cache_timezone: "Europe/Berlin", current_timezone: "Asia/Tokyo" });
    expect(decodeUsageCacheStatus(clone(status({ state: "ready", cache_timezone: null, generation: null }))).cache_timezone).toBeNull();
  });

  it("rejects unknown fields, null optionals, invalid actions and unsafe ranges", () => {
    expect(() => decodeUsageCacheRequest({ ...request, private_key: "SECRET" })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, timezone: "Local" })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, filters: { ...filters, timezone: "UTC" } })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, action: "retry" })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, action: "rebuild", range: { from: "2026-11-16T00:00:00Z", to: "2026-11-16T01:00:00Z" } })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, generation: null })).toThrow();
    expect(() => decodeUsageCacheRequest({ ...request, action: "prepare", range: { from: "2026-11-16T00:00:00Z", to: "2026-11-16T00:00:00Z" } })).toThrow();
    // 1000 days is now a legal custom range; one millisecond over is not.
    expect(decodeUsageCacheRequest({
      ...request, action: "prepare", range: { from: "2026-11-01T00:00:00Z", to: "2029-07-28T00:00:00Z" },
    })).toMatchObject({ range: { to: "2029-07-28T00:00:00Z" } });
    expect(() => decodeUsageCacheRequest({
      ...request, action: "prepare", range: { from: "2026-11-01T00:00:00Z", to: "2029-07-28T00:00:00.001Z" },
    })).toThrow();
    expect(decodeUsageCacheRequest({
      ...request, action: "prepare", range: { from: "2026-11-01T00:00:00Z", to: "2026-11-16T00:00:00Z" },
    })).toMatchObject({ range: { to: "2026-11-16T00:00:00Z" } });
    expect(() => decodeUsageCacheRequest({ ...request, action: "prepare", range: { from: "2026-11-16T00:00:00+25:00", to: "2026-11-16T01:00:00+25:00" } })).toThrow();
  });

  it("accepts optional measured progress and storage details", () => {
    const measured = status({
      progress: { completed_units: 2, total_units: 5 },
      storage: {
        budget_bytes: USAGE_CACHE_BUDGET_BYTES,
        used_bytes: 600,
        recent_bytes: 100,
        compressed_bytes: 200,
        unknown_bytes: 300,
        state: "within_budget",
      },
    });
    expect(decodeUsageCacheStatus(clone(measured))).toEqual(measured);
    expect(decodeUsageCacheStatus(status())).not.toHaveProperty("progress");
    expect(decodeUsageCacheStatus(status()).storage).not.toHaveProperty("recent_bytes");
    // Measured progress and storage details are independent; either may be
    // absent while the other is trustworthy.
    expect(decodeUsageCacheStatus(status({ progress: { completed_units: 0, total_units: 1 } }))).toMatchObject({
      progress: { completed_units: 0, total_units: 1 },
    });
    expect(decodeUsageCacheStatus(status({
      storage: {
        budget_bytes: USAGE_CACHE_BUDGET_BYTES,
        used_bytes: 600,
        recent_bytes: 0,
        compressed_bytes: 0,
        unknown_bytes: 600,
        state: "within_budget",
      },
    }))).toMatchObject({ storage: { recent_bytes: 0, compressed_bytes: 0, unknown_bytes: 600 } });
  });

  it("rejects malformed status, ranges and storage instead of pretending ready", () => {
    expect(() => decodeUsageCacheStatus({})).toThrow();
    expect(() => decodeUsageCacheStatus(status({ stats_version: 2 }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ state: "ready", ranges: { today: "ready", "7d": "ready", "14d": "wat", custom: "ready" } }))).toThrow();
    const older = { date: "2026-11-13", state: "ready", data_version: null };
    const newer = { date: "2026-11-16", state: "ready", data_version: null };
    expect(decodeUsageCacheStatus(status({ days: [older, newer] })).days).toEqual([older, newer]);
    expect(() => decodeUsageCacheStatus(status({ days: [newer, older] }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ days: [{ date: "2026-11-16", state: "ready", data_version: null }, { date: "2026-11-16", state: "pending", data_version: null }] }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ days: [{ date: "2026-11-16", state: "done", data_version: null }] }))).toThrow();
    // 1000 history days plus the 371-day prewarm window can report 1373 local
    // days; one more is a contract violation.
    const many = Array.from({ length: 1373 }, (_, i) =>
      ({ date: new Date(Date.UTC(2023, 0, 1) + i * 86400000).toISOString().slice(0, 10), state: "ready", data_version: null }));
    expect(decodeUsageCacheStatus(clone(status({ days: many }))).days).toHaveLength(1373);
    many.push({ date: "2029-10-05", state: "ready", data_version: null });
    expect(() => decodeUsageCacheStatus(status({ days: many }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ storage: { budget_bytes: 1, used_bytes: null, state: "unavailable" } }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ storage: { budget_bytes: USAGE_CACHE_BUDGET_BYTES, used_bytes: -1, state: "within_budget" } }))).toThrow();
    for (const progress of [
      { completed_units: 0, total_units: 0 },
      { completed_units: 6, total_units: 5 },
      { completed_units: -1, total_units: 5 },
      { completed_units: 1 },
      { completed_units: 1, total_units: 5, extra: true },
      null,
    ]) {
      expect(() => decodeUsageCacheStatus(status({ progress }))).toThrow();
    }
    const measured = {
      budget_bytes: USAGE_CACHE_BUDGET_BYTES,
      used_bytes: 600,
      recent_bytes: 100,
      compressed_bytes: 200,
      unknown_bytes: 300,
      state: "within_budget",
    };
    for (const storage of [
      { ...measured, unknown_bytes: undefined },
      { ...measured, compressed_bytes: undefined, unknown_bytes: undefined },
      { ...measured, unknown_bytes: 301 },
      { ...measured, used_bytes: null },
      { ...measured, used_bytes: 601 },
      { ...measured, recent_bytes: -1 },
      { ...measured, recent_bytes: null },
      { ...measured, recent_bytes: 9007199254740992 },
    ]) {
      expect(() => decodeUsageCacheStatus(status({ storage }))).toThrow();
    }
    expect(() => decodeUsageCacheStatus(status({ cache_timezone: "Local" }))).toThrow();
    expect(() => decodeUsageCacheStatus(status({ private_key: "SECRET" }))).toThrow();
  });

  it("posts only the fixed cache path with the exact typed body", async () => {
    const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
    const fetch: FetchLike = async (url, init) => {
      calls.push({ url, init });
      return new Response(JSON.stringify(status({ state: "ready" })));
    };
    const options = { baseUrl: CONTROL_URL, token: "rust-owned", fetch, signal: new AbortController().signal };
    const result = await readUsageCache(options, { ...request, action: "prepare" });
    expect(result.state).toBe("ready");
    expect(calls).toHaveLength(1);
    expect(calls[0]!.url).toBe(`${CONTROL_URL}/api/v3/usage/cache`);
    expect(calls[0]!.init.method).toBe("POST");
    expect(JSON.parse(calls[0]!.init.body ?? "")).toEqual({ ...request, action: "prepare" });
  });
});

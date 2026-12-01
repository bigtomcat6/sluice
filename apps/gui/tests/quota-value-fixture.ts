// Mocked quota-value wire fixtures. They exercise the real decoder and the
// page/composable only; no Core or GUI process is started.
import type { QuotaValueChoice } from "../src/control/quota-value-types";

export const QUOTA_VALUE_TEST_PATH = "/api/v3/quota/value";

export function quotaWindow(...choices: [string, string, string][]): QuotaValueChoice[] {
  return choices.map(([provider, vendor, window]) => ({ provider, vendor, window }));
}

export function quotaCycle(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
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
    flags: ["low_usage"],
    tokens: { input: 1000, cached: 500, output: 200, total: 1700, unpriced: null, missing: false, requests: 3, failed: 0, incomplete_usage: 0, cached_unknown: 0 },
    deepseek: { currency: "CNY", value: 1.5, low: 1.2, high: 2, unused: 8.5, complete: true, unpriced_tokens: 0 },
    provider: { currency: "USD", value: 0.5, low: null, high: null, unused: 1.5, complete: true, unpriced_tokens: null },
    estimate: { money: { value: 12.5, low: 11, high: 14 }, tokens: { value: 123456, low: 120000, high: 130000 } },
    ...overrides,
  };
}

export function quotaCurrent(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  return {
    cycle: quotaCycle(),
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
    ...overrides,
  };
}

export function quotaDetail(overrides: Record<string, unknown> = {}): Record<string, unknown> {
  const window = typeof overrides.window === "string" ? overrides.window : "monthly";
  const period = window === "rolling" ? "five_hour" : window === "daily" ? "daily" : window === "weekly" ? "weekly" : "monthly";
  return {
    provider: "go-b",
    vendor: "opencode-go",
    window,
    window_info: {
      mechanism: window === "rolling" ? "rolling" : "anchored",
      period,
      duration_ms: period === "five_hour" ? 18_000_000 : period === "daily" ? 86_400_000 : period === "weekly" ? 604_800_000 : 2_592_000_000,
    },
    from_ms: 1000,
    to_ms: 2000,
    as_of_ms: 2_000,
    currency: "USD",
    price_basis: "provider",
    current: quotaCurrent(),
    cycles: [quotaCycle()],
    estimate: {
      combined: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 400000, low: null, high: null }, cycles: 2, current_included: true, start_ms: 1000, end_ms: 2000 },
      full: { money: { value: 40, low: 38, high: 42 }, tokens: { value: 400000, low: null, high: null }, source: "combined" },
      reference: { type: "official", value: 12, currency: "USD", source: "opencode.ai/docs/go", source_date: "2026-11-01", tokens: 120000, cycles: 0 },
      diff_percent: -3.5,
      conclusion: "normal",
    },
    limitations: [],
    trial: null,
    ...overrides,
  };
}

export function quotaEnvelope(choices: QuotaValueChoice[] = [], detail: Record<string, unknown> | null = null): Record<string, unknown> {
  return { trial: true, choices, detail };
}

// Synthetic concurrency wire fixtures for the shared GET
// /api/v3/usage/concurrency contract. They exercise the real control decoder
// and components only; no Core is started and no production data is embedded
// in the application.
import type {
  UsageConcurrencyBucket,
  UsageConcurrencyChoice,
  UsageConcurrencyDetail,
  UsageConcurrencyLevel,
  UsageConcurrencySummary,
} from "../src/control/concurrency-types";

export const CONCURRENCY_DAY_START = Date.parse("2026-11-24T13:00:00.000Z");
export const CONCURRENCY_AS_OF = CONCURRENCY_DAY_START + 17 * 60 * 60 * 1000;

const MINUTE = 60_000;

export function concurrencyChoice(provider: string, vendor: string): UsageConcurrencyChoice {
  return { provider, vendor };
}

export function concurrencyLevel(
  concurrency: number,
  overrides: Partial<UsageConcurrencyLevel> = {},
): UsageConcurrencyLevel {
  return {
    concurrency,
    sample_ms: 60 * MINUTE,
    total_tps: 100 * concurrency,
    line_tps: 100,
    enough: true,
    ...overrides,
  };
}

export function concurrencySummary(overrides: Partial<UsageConcurrencySummary> = {}): UsageConcurrencySummary {
  return {
    busy_ms: 170 * MINUTE,
    avg_concurrency: 2.35,
    total_tps: 230,
    line_tps: 114,
    ...overrides,
  };
}

export function concurrencyBucket(start_ms: number, overrides: Partial<UsageConcurrencyBucket> = {}): UsageConcurrencyBucket {
  return {
    start_ms,
    busy_ms: 10 * MINUTE,
    avg_concurrency: 2.35,
    total_tps: 230,
    line_tps: 114,
    ...overrides,
  };
}

export function concurrencySeries(): UsageConcurrencyBucket[] {
  return Array.from({ length: 48 }, (_, index) => {
    const start = CONCURRENCY_DAY_START + index * 30 * MINUTE;
    if (index < 17) {
      return concurrencyBucket(start, {
        busy_ms: 10 * MINUTE,
        avg_concurrency: 2.35 - index * 0.04,
        total_tps: 230 - index * 4,
        line_tps: 114 - index * 0.2,
      });
    }
    if (index === 17) return concurrencyBucket(start, { busy_ms: 30_000, avg_concurrency: null, total_tps: null, line_tps: null });
    return concurrencyBucket(start, { busy_ms: 0, avg_concurrency: null, total_tps: null, line_tps: null });
  });
}

export function concurrencyDetail(overrides: Partial<UsageConcurrencyDetail> = {}): UsageConcurrencyDetail {
  const avgLevels = [
    concurrencyLevel(1, { sample_ms: 236.8 * MINUTE, total_tps: 96, line_tps: 114 }),
    concurrencyLevel(2, { sample_ms: 309.4 * MINUTE, total_tps: 190, line_tps: 117 }),
    concurrencyLevel(3, { sample_ms: 308.3 * MINUTE, total_tps: 285, line_tps: 116 }),
    concurrencyLevel(4, { sample_ms: 272.5 * MINUTE, total_tps: 397, line_tps: 118 }),
    concurrencyLevel(5, { sample_ms: 115.9 * MINUTE, total_tps: 502, line_tps: 118 }),
    concurrencyLevel(6, { sample_ms: 131.6 * MINUTE, total_tps: 593, line_tps: 119 }),
    concurrencyLevel(7, { sample_ms: 4 * MINUTE, total_tps: 667, line_tps: 117, enough: false }),
    concurrencyLevel(8, { sample_ms: 61 * MINUTE, total_tps: 756, line_tps: 117 }),
    concurrencyLevel(9, { sample_ms: 52.9 * MINUTE, total_tps: 840, line_tps: 118 }),
    concurrencyLevel(10, { sample_ms: 23.2 * MINUTE, total_tps: 905, line_tps: 118 }),
  ];
  const todayLevels = [
    concurrencyLevel(1, { sample_ms: 75 * MINUTE, total_tps: 92, line_tps: 106 }),
    concurrencyLevel(2, { sample_ms: 59.8 * MINUTE, total_tps: 187, line_tps: 113 }),
    concurrencyLevel(3, { sample_ms: 30.2 * MINUTE, total_tps: 293, line_tps: 116 }),
  ];
  return {
    provider: "go-b",
    as_of_ms: CONCURRENCY_AS_OF,
    limit_concurrency: null,
    window: { from_ms: CONCURRENCY_DAY_START - 72 * 60 * MINUTE, to_ms: CONCURRENCY_AS_OF },
    day: { from_ms: CONCURRENCY_DAY_START, to_ms: CONCURRENCY_AS_OF },
    avg72: { levels: avgLevels, summary: concurrencySummary({ busy_ms: 1_555 * MINUTE, avg_concurrency: 4.2, total_tps: 420, line_tps: 118 }) },
    today: { levels: todayLevels, summary: concurrencySummary(), series: concurrencySeries() },
    verdict: { kind: "scaling_flat", best: 10, best_total_tps: 905 },
    excluded: { interrupted: 0, open: 0 },
    ...overrides,
  };
}

export function concurrencyEnvelope(
  choices: UsageConcurrencyChoice[],
  detail: UsageConcurrencyDetail | null,
): { choices: UsageConcurrencyChoice[]; detail: UsageConcurrencyDetail | null } {
  return { choices, detail };
}

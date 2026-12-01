import { readFileSync } from "node:fs";
import { describe, expect, it } from "vitest";
import { decodeUsageSummary } from "../src/control/usage-decode";

// Captured from the real Go summary handler. The GUI decoder must accept a
// complete counter whose known samples equal its candidate samples; rejecting
// it would make an ordinary populated overview unloadable.
const raw = JSON.parse(readFileSync(new URL("../../../tests/fixtures/usage/go-summary.json", import.meta.url), "utf8"));

describe("real Go usage summary contract", () => {
  it("decodes complete weighted sample counters", () => {
    const summary = decodeUsageSummary(raw);
    for (const metric of [
      summary.metrics.logical_requests,
      summary.metrics.completed,
      summary.metrics.attempt_failed,
      summary.metrics.retry_unknown,
    ]) {
      expect(metric.known_samples).not.toBeNull();
      expect(metric.candidate_samples).not.toBeNull();
      expect(metric.unknown_samples).not.toBeNull();
      expect(metric.known_samples! + metric.unknown_samples!).toBe(metric.candidate_samples);
    }
    expect(summary.metrics.logical_requests).toMatchObject({
      value: 1, known_samples: 1, candidate_samples: 1, unknown_samples: 0, availability: "available",
    });
  });
});

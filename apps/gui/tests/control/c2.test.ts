import { expect, test } from "vitest";
import { decodeSnapshot } from "../../src/control/api/decode";
import { hotSnapshotFixture, requestFixture, sessionFixture } from "./test-fixtures";

function fixture() {
  return { ...hotSnapshotFixture(), sessions: [{ ...sessionFixture(), model: "removed-model" }],
    recent_requests: [{ ...requestFixture(), model: "removed-model", decision: "cache_expired" }],
    route_stats_window_seconds: 900, route_stats: [{ endpoint: "removed-link", provider: "removed-provider", model: "removed-model", requests: 1, usage_complete_requests: 1, prompt_tokens: 10, cached_tokens: 5, speed_requests: 1, speed_output_tokens: 8, generation_ms: 800 }],
    truncated: { sessions: false, requests: false, route_stats: false } };
}
test("C2 historical model/cache expiry and additive route counters project independently", () => {
  const raw = fixture(), got = decodeSnapshot(raw);
  expect(got).toEqual({...raw,recent_requests:raw.recent_requests.map(r=>({...r,first_text_at_ms:null,answer_generation_ms:null,usage:{...r.usage,reasoning_tokens:null}}))});
  raw.route_stats[0].prompt_tokens = 999;
  expect((got as any).route_stats[0].prompt_tokens).toBe(10);
});
test("C2 counters, window, cap and unavailable state fail closed", () => {
  for (const patch of [{ route_stats_window_seconds: 899 }, { route_stats: null }, { route_stats: Array(201).fill(fixture().route_stats[0]) }, { data_state: "unavailable" }]) {
    expect(() => decodeSnapshot({ ...fixture(), ...patch })).toThrow();
  }
  for (const key of Object.keys(fixture().route_stats[0])) {
    for (const invalid of [null, {}, -1, 9007199254740992]) {
      const s = fixture(); (s.route_stats[0] as any)[key] = invalid;
      expect(() => decodeSnapshot(s)).toThrow();
    }
    const s = fixture(); delete (s.route_stats[0] as any)[key]; expect(() => decodeSnapshot(s)).toThrow();
  }
});

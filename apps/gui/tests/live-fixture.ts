import { hotSnapshotFixture, requestFixture, sessionFixture } from "./control/test-fixtures";
import type { RouteStats } from "../src/control/api/schema";
export const NOW = Date.parse("2026-10-07T08:01:00Z");
export const options = { now: NOW, width: 1000, filter: "" };
export function liveFixture() {
  const s = hotSnapshotFixture();
  s.providers.push({ ...structuredClone(s.providers[0]), id: "b", name: "B", models: [{ ...s.providers[0].models[0], upstream: "vendor/b" }] });
  s.endpoints[0].upstreams.push({ provider: "b", model: "deepseek" });
  s.endpoints.push({ ...structuredClone(s.endpoints[0]), id: "tester" });
  s.selections.push({ ...structuredClone(s.selections[0]), endpoint: "tester" });
  s.sessions = [session(1), session(2, { provider: "b" }), session(3, { endpoint: "tester" })];
  s.counts.sessions_total = 3;
  return s;
}
export function session(i: number, overrides = {}) { return { ...sessionFixture(i), session_hash: `${i.toString(16).padStart(6, "0")}${"a".repeat(58)}`, ...overrides }; }
export function request(i: number, overrides = {}) { return { ...requestFixture(i), session_hash: session(i).session_hash, ...overrides }; }
export function stats(overrides: Partial<RouteStats> = {}): RouteStats { return { endpoint: "deepseek", provider: "a", model: "deepseek", requests: 1, usage_complete_requests: 1, prompt_tokens: 100, cached_tokens: 20, speed_requests: 1, speed_output_tokens: 10, generation_ms: 1000, ...overrides }; }

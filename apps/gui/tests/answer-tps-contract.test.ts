import { describe, expect, it } from "vitest";
import { decodeRoutingRequest, decodeSnapshot } from "../src/control/api/decode";
import { decodeHistoryDetail } from "../src/control/history-client";
import { decodeUsagePage, decodeUsageSummary } from "../src/control/usage-decode";
import type { UsageAvailability, UsageMetric } from "../src/control/usage-types";
import { requestMetrics } from "../src/livepure";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";
import { makeUsagePage, makeUsageSummary } from "./usage-client.test";

const answer = { first_text_at_ms: 1791350400000, answer_generation_ms: 1000 };
const request = () => ({ ...requestFixture(), ...answer, duration_ms: 1100, ttft_ms: 100, usage: { ...requestFixture().usage, output_tokens: 1000, reasoning_tokens: 900 } });
const metric = (availability: UsageAvailability = "available"): UsageMetric => ({
  value: availability === "available" || availability === "partial" ? 100 : null,
  known_samples: availability === "unknown" || availability === "empty" ? 0 : 1,
  candidate_samples: availability === "empty" ? 0 : availability === "partial" ? 2 : 1,
  unknown_samples: availability === "partial" || availability === "unknown" ? 1 : 0,
  availability,
});
const detail = () => ({
  request: request(),
  decision: { version: 1, state: "unavailable", source: "unknown", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] },
  attempts: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "initial", started_at_ms: 1791350400000, finished_at_ms: 1791350401100, recovered_at_ms: null, ttft_ms: 100, upstream_status: 200, status: "completed", error_code: null, downstream_commit_state: "yes", prompt_tokens: 40, cached_tokens: 20, output_tokens: 1000, usage_state: "complete", dispatch_started: true, reasoning_tokens: 900, ...answer }],
  skips: [], attempt_usage: { known: true, prompt_tokens: 40, cached_tokens: 20, output_tokens: 1000 }, dispatch_started: true,
});

describe("AnswerTPS additive contract", () => {
  it("retains request and attempt facts through real decoders into independent old/new GUI rates", () => {
    const snapshot = hotSnapshotFixture(); snapshot.recent_requests = [request()];
    const decoded = decodeSnapshot(snapshot).recent_requests[0];
    expect(decoded.usage.reasoning_tokens).toBe(900);
    expect(requestMetrics([decoded])).toMatchObject({ tps: 1000, answerTps: 100 });
    const history = decodeHistoryDetail(detail());
    expect(history.request).toEqual(decoded);
    expect(history.attempts[0]).toMatchObject({ ...answer, reasoning_tokens: 900 });
    expect(history.attempt_usage).toEqual({ known: true, prompt_tokens: 40, cached_tokens: 20, output_tokens: 1000 });
    const old = detail();
    for (const k of ["reasoning_tokens", "first_text_at_ms", "answer_generation_ms"] as const) Reflect.deleteProperty(old.attempts[0], k);
    expect(decodeHistoryDetail(old).attempts[0]).toMatchObject({ reasoning_tokens: null, first_text_at_ms: null, answer_generation_ms: null });
    const legacy = decodeRoutingRequest(requestFixture());
    expect(legacy).toMatchObject({ first_text_at_ms: null, answer_generation_ms: null, usage: { reasoning_tokens: null } });
    expect(requestMetrics([legacy]).answerTps).toBeNull();
  });

  it.each([null, 0, Number.MAX_SAFE_INTEGER])("keeps nullable safe answer facts exact: %s", value => {
    const raw = request();
    const decoded = decodeRoutingRequest({ ...raw, first_text_at_ms: value, answer_generation_ms: value, usage: { ...raw.usage, reasoning_tokens: value } });
    expect(decoded).toMatchObject({ first_text_at_ms: value, answer_generation_ms: value, usage: { reasoning_tokens: value } });
    const rawDetail = detail();
    expect(decodeHistoryDetail({ ...rawDetail, attempts: [{ ...rawDetail.attempts[0], reasoning_tokens: value, first_text_at_ms: value, answer_generation_ms: value }] }).attempts[0]).toMatchObject({ reasoning_tokens: value, first_text_at_ms: value, answer_generation_ms: value });
  });

  it.each([-1, 0.5, 2 ** 53, "0", true, undefined])("rejects malformed present facts: %s", value => {
    for (const key of ["first_text_at_ms", "answer_generation_ms"]) expect(() => decodeRoutingRequest({ ...request(), [key]: value })).toThrow();
    expect(() => decodeRoutingRequest({ ...request(), usage: { ...request().usage, reasoning_tokens: value } })).toThrow();
    for (const key of ["reasoning_tokens", "first_text_at_ms", "answer_generation_ms"]) {
      const raw = detail();
      expect(() => decodeHistoryDetail({ ...raw, attempts: [{ ...raw.attempts[0], [key]: value }] })).toThrow();
    }
  });

  it("keeps absent route triples unsupported and rejects incomplete triples", () => {
    const raw = hotSnapshotFixture();
    const base = { endpoint: "deepseek", provider: "a", model: "deepseek", requests: 1, usage_complete_requests: 1, prompt_tokens: 40, cached_tokens: 20, speed_requests: 1, speed_output_tokens: 1000, generation_ms: 1000 };
    const triple = { answer_speed_requests: 1, answer_speed_output_tokens: 100, answer_generation_ms: 1000 };
    expect(decodeSnapshot({ ...raw, route_stats: [base] }).route_stats[0].answer_speed_requests).toBeUndefined();
    expect(decodeSnapshot({ ...raw, route_stats: [{ ...base, ...triple }] }).route_stats[0]).toMatchObject(triple);
    for (const key of Object.keys(triple)) {
      const incomplete: Record<string, unknown> = { ...base, ...triple }; delete incomplete[key];
      expect(() => decodeSnapshot({ ...raw, route_stats: [incomplete] })).toThrow();
      for (const invalid of [null, -1, 0.5, 2 ** 53, "0"]) expect(() => decodeSnapshot({ ...raw, route_stats: [{ ...base, ...triple, [key]: invalid }] })).toThrow();
    }
  });

  it.each(["available", "partial", "unknown", "empty", "numeric_unavailable"] as const)("accepts answer_throughput %s without altering legacy throughput", availability => {
    const summary = makeUsageSummary(), page = makeUsagePage();
    const expected = metric(availability);
    summary.metrics.answer_throughput = expected;
    page.items[0].metrics.answer_throughput = expected;
    page.items[0].request = request();
    expect(decodeUsageSummary(summary).metrics).toMatchObject({ throughput: summary.metrics.throughput, answer_throughput: expected });
    expect(decodeUsagePage(page).items[0]).toMatchObject({ request: { ...answer, usage: { reasoning_tokens: 900 } }, metrics: { answer_throughput: expected } });
  });

  it("normalizes old summary/page metrics to unknown without inventing samples; still fails closed", () => {
    const unknown = { value: null, known_samples: null, candidate_samples: null, unknown_samples: null, availability: "unknown" };
    expect(decodeUsageSummary(makeUsageSummary()).metrics.answer_throughput).toEqual(unknown);
    expect(decodeUsagePage(makeUsagePage()).items[0].metrics.answer_throughput).toEqual(unknown);
    const raw = makeUsageSummary();
    for (const invalid of [null, { ...metric(), candidate_samples: 2 }, { ...metric(), known_samples: 2 ** 53 }, { ...metric(), availability: "invented" }]) {
      expect(() => decodeUsageSummary({ ...raw, metrics: { ...raw.metrics, answer_throughput: invalid } })).toThrow();
    }
    expect(() => decodeUsageSummary({ ...raw, metrics: { ...raw.metrics, unapproved_metric: metric() } })).toThrow();
  });
});

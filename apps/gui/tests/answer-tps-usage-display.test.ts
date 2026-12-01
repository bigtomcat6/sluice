// @vitest-environment jsdom
import { afterEach, describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import UsageOverview from "../src/components/UsageOverview.vue";
import RequestDecision from "../src/components/RequestDecision.vue";
import type { UsageMetric, UsageMetrics, UsageSummary } from "../src/control/usage-types";
import type { HistoryDetail, HistoryAttempt } from "../src/control/history-client";
import { answerThroughputMetric, answerThroughputSamples, formatAnswerThroughput } from "../src/control/usage-display";
import { answerFacts, answerTpsText, attemptAnswerFacts, requestMetrics } from "../src/livepure";
import { requestFixture } from "./control/test-fixtures";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); });

const metric = (value: number | null, availability: UsageMetric["availability"] = value === null ? "unknown" : "available", known = value === null ? 0 : 1, candidate = 1): UsageMetric =>
  ({ value, known_samples: known, candidate_samples: candidate, unknown_samples: candidate - known, availability });
const missing = metric(null, "unknown", 0, 0);

function usageMetrics(answer?: UsageMetric | null): UsageMetrics {
  const base = {
    logical_requests: metric(1), completed: metric(1), failed: metric(0), cancelled: metric(0), interrupted: metric(0), inflight: metric(0),
    retry_succeeded: metric(0), retry_unknown: metric(0), dispatch_confirmed: metric(1), dispatch_false: metric(0), dispatch_unknown: metric(0), dispatch_coverage: metric(1),
    attempt_failed: metric(0), attempt_cancelled: metric(0), attempt_interrupted: metric(0),
    input: metric(100), output: metric(50), cached: metric(10), known_tokens: metric(150), input_output_coverage: metric(1), cache_rate: metric(0.1),
    logical_elapsed: metric(60_000), attempt_ttft: metric(100), throughput: metric(40),
  };
  return (answer === undefined ? base : { ...base, answer_throughput: answer }) as unknown as UsageMetrics;
}

function summary(answer?: UsageMetric | null): UsageSummary {
  return {
    server_epoch: "a".repeat(32), query_identity: "b".repeat(64), resolved_from: "2026-11-16T00:00:00Z", resolved_to: "2026-11-16T01:00:00Z",
    timezone: "UTC", read_started: "2026-11-16T01:00:00Z", read_finished: "2026-11-16T01:00:01Z",
    resolved_query: { time: { kind: "custom", timezone: "UTC", from: "2026-11-16T00:00:00Z", to: "2026-11-16T01:00:00Z" }, endpoint: { mode: "all" }, provider: { mode: "all" }, model: { mode: "all" }, bucket: "hour", sort: "tokens" },
    approx: false,
    cache: { timezone: "UTC", stats_version: 1, data_version: "v1" },
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "live_retention_window", detail_from_ms: Date.parse("2026-10-30T00:00:00Z"), detail_to_ms: Date.parse("2026-11-02T00:00:00Z") },
    metrics: usageMetrics(answer), series: [], providers: { items: [], availability: "unknown" }, models: { items: [], availability: "unknown" }, endpoints: { items: [], availability: "unknown" },
  };
}

function overview(answer?: UsageMetric | null) {
  const wrapper = mount(UsageOverview, { props: { summary: summary(answer) as UsageSummary, phase: "ready" } });
  wrappers.push(wrapper);
  return wrapper;
}

const trace = { version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] };
const withAnswer = (value: { first_text_at_ms?: number | null; answer_generation_ms?: number | null } = {}, usage: { reasoning_tokens?: number | null } = {}) => {
  const request = { ...requestFixture(), ...value, usage: { state: "complete", prompt_tokens: 10, cached_tokens: 5, output_tokens: 100, ...usage } };
  const attempt = {
    number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "initial",
    started_at_ms: 1793145599000, finished_at_ms: 1793145600000, recovered_at_ms: null, ttft_ms: 10, upstream_status: 200, status: "completed", error_code: null,
    downstream_commit_state: "yes", prompt_tokens: 10, cached_tokens: 5, output_tokens: 100, usage_state: "complete", dispatch_started: true,
  };
  const detail = { request, decision: trace, attempts: [{ ...attempt, ...value, reasoning_tokens: usage.reasoning_tokens ?? null }], skips: [], attempt_usage: { known: true, prompt_tokens: 10, cached_tokens: 5, output_tokens: 100 }, dispatch_started: true };
  return detail as unknown as HistoryDetail;
};

describe("usage answer throughput display", () => {
  it("formats unknown without a fabricated zero or average per-row value", () => {
    const answer = metric(null, "unknown", 0, 2);
    expect(formatAnswerThroughput(answer)).toBe("—");
    expect(answerThroughputSamples(answer)).toContain("已知样本 0/2");
    expect(formatAnswerThroughput(metric(0, "empty", 0, 0))).toBe("无样本");
    expect(formatAnswerThroughput(metric(null, "numeric_unavailable", 2, 2))).toBe("数值不可用");
    expect(formatAnswerThroughput(metric(50))).toBe("50.0 tok/s");
  });

  it("treats a missing answer_throughput field as unsupported", () => {
    expect(answerThroughputMetric(usageMetrics())).toBeNull();
    expect(formatAnswerThroughput(answerThroughputMetric(usageMetrics()))).toBe("—");
    expect(answerThroughputSamples(answerThroughputMetric(usageMetrics()))).toContain("未提供");
  });

  it("shows an independent answer speed and sample pair beside the old speed", () => {
    const available = overview(metric(50, "available", 1, 2));
    const performance = available.get('[data-usage-card="performance"]');
    expect(performance.get('[data-usage-value="throughput"]').text()).toBe("40.0 tok/s");
    expect(performance.text()).toContain("回答文本 TPS（试用）");
    expect(performance.get('[data-usage-value="answer_throughput"]').text()).toBe("50.0 tok/s");
    expect(performance.get('[data-usage-answer-samples]').text()).toContain("已知样本 1/2，未知 1");
    expect(performance.text()).toContain("不是纯模型 decode");
    expect(performance.text()).toContain("工具");
    const unknown = overview(metric(null, "unknown", 0, 2));
    expect(unknown.get('[data-usage-value="answer_throughput"]').text()).toBe("—");
    expect(unknown.text()).not.toContain("回答文本 TPS（试用） 0");
    const absent = overview(undefined);
    expect(absent.get('[data-usage-value="answer_throughput"]').text()).toBe("—");
    expect(absent.get('[data-usage-answer-samples]').text()).toContain("未提供");
  });

  it("keeps request parent answer speed separate from the attempt it came from", () => {
    const request = { ...requestFixture(), first_text_at_ms: 1793145599000, answer_generation_ms: 1000, usage: { state: "complete", prompt_tokens: 10, cached_tokens: 5, output_tokens: 100, reasoning_tokens: 0 } };
    expect(requestMetrics([request]).answerTps).toBe(100);
    expect(answerFacts(request)).toMatchObject({ reasoning: 0, window: 1000, eligible: true });
    const attempt = { status: "completed", finished_at_ms: 1793145600000, usage_state: "complete", output_tokens: 10, reasoning_tokens: 10, answer_generation_ms: 1000 };
    expect(attemptAnswerFacts(attempt)).toMatchObject({ eligible: false, tps: null });
    expect(attemptAnswerFacts({ ...attempt, output_tokens: 20 })).toMatchObject({ eligible: true, tps: 10 });
  });

  it("renders reasoning, first text time and the trial wording in request details", () => {
    const detail = withAnswer({ first_text_at_ms: 1793145599000, answer_generation_ms: 1000 }, { reasoning_tokens: 0 });
    const w = mount(RequestDecision, { props: { detail } }); wrappers.push(w);
    expect(w.get("[data-request-summary]").text()).toContain("回答文本 TPS（试用） 100 tok/s");
    const answer = w.get("[data-request-answer]");
    expect(answer.get("[data-request-reasoning]").text()).toBe("推理 0");
    expect(answer.get("[data-request-first-text]").text()).toContain("首正文 2026-");
    expect(answer.get("[data-request-window]").text()).toBe("交付窗口 1000 ms");
    expect(answer.text()).toContain("100 tok/s");
    expect(w.get('section[aria-label="全部尝试"] ol > li').text()).toContain("推理 0");
    expect(w.get('section[aria-label="全部尝试"] ol > li').text()).toContain("回答 100 tok/s");
  });

  it("keeps missing reasoning and tool-mixed windows unknown instead of zero", () => {
    const missingDetail = withAnswer({ first_text_at_ms: null, answer_generation_ms: null }, { reasoning_tokens: null });
    const w1 = mount(RequestDecision, { props: { detail: missingDetail } }); wrappers.push(w1);
    expect(w1.get("[data-request-summary]").text()).toContain("回答文本 TPS（试用） —");
    expect(w1.get("[data-request-answer]").get("[data-request-reasoning]").text()).toBe("推理 未知");
    expect(w1.get("[data-request-answer]").get("[data-request-window]").text()).toBe("交付窗口 未知");
    const attemptRow = w1.get('section[aria-label="全部尝试"] ol > li').text();
    expect(attemptRow).toContain("回答 —");
    expect(attemptRow).not.toContain("回答 0 tok/s");
    const zeroDetail = withAnswer({ answer_generation_ms: 1000 }, { reasoning_tokens: 0 });
    const w2 = mount(RequestDecision, { props: { detail: zeroDetail } }); wrappers.push(w2);
    expect(w2.get("[data-request-answer]").text()).toContain("推理 0");
    expect(w2.get("[data-request-answer]").text()).toContain("交付窗口 1000 ms");
    expect(answerTpsText(requestMetrics([zeroDetail.request])).valueOf()).toContain("100 tok/s");
  });
});

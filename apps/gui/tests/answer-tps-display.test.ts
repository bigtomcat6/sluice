// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { mount } from "@vue/test-utils";
import { nextTick } from "vue";
import type { RouteStats, RoutingRequest } from "../src/control/api/schema";
import { localDateTime } from "../src/control/display";
import { aggregateStats, answerFacts, answerMetricText, answerTpsText, attemptAnswerFacts, metricText, requestMetrics, requestResult } from "../src/livepure";
import LiveRouting from "../src/pages/LiveRouting.vue";
import Requests from "../src/pages/Requests.vue";
import liveSource from "../src/pages/LiveRouting.vue?raw";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { liveFixture, NOW, request, stats } from "./live-fixture";

type AnswerRoute = RouteStats & { answer_speed_requests?: number | null; answer_speed_output_tokens?: number | null; answer_generation_ms?: number | null };
type AnswerRequest = RoutingRequest & {
  answer_generation_ms?: number | null;
  first_text_at_ms?: number | null;
  usage: RoutingRequest["usage"] & { reasoning_tokens?: number | null };
};

const route = (fields: Partial<Pick<AnswerRoute, "answer_speed_requests" | "answer_speed_output_tokens" | "answer_generation_ms">> = {}, base = stats()): AnswerRoute => ({ ...base, ...fields });
const answered = (i: number, fields: Partial<Pick<AnswerRequest, "status" | "finished_at" | "duration_ms" | "ttft_ms" | "first_text_at_ms" | "answer_generation_ms">> = {}, usage: Partial<AnswerRequest["usage"]> = {}): AnswerRequest =>
  request(i, { ...fields, usage: { state: "complete", prompt_tokens: 10, cached_tokens: 5, output_tokens: 100, ...usage } }) as AnswerRequest;

const wrappers: ReturnType<typeof mount>[] = [];
beforeEach(() => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.stubGlobal("matchMedia", () => ({ matches: false, addEventListener() {}, removeEventListener() {} }));
});
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); vi.unstubAllGlobals(); vi.restoreAllMocks(); });

describe("answer text throughput display", () => {
  it("adds a weighted answer metric without changing the old summed speed", () => {
    const rows = [route({ answer_speed_requests: 1, answer_speed_output_tokens: 100, answer_generation_ms: 1000 }),
      route({ answer_speed_requests: 1, answer_speed_output_tokens: 100, answer_generation_ms: 3000 },
        stats({ prompt_tokens: 900, cached_tokens: 900, speed_output_tokens: 90, generation_ms: 9000 }))];
    const m = aggregateStats(rows);
    expect(m.tps).toBe(10);
    expect(m.answerTps).toBe(50);
    expect(metricText(m)).toBe("缓存 92% · 10 tok/s");
    expect(answerTpsText(m)).toBe("50 tok/s");
  });

  it("treats an absent additive triple as unsupported, not zero", () => {
    const m = aggregateStats([stats()]);
    expect(m.tps).toBe(10);
    expect(m.answerTps).toBeNull();
    expect(answerTpsText(m)).toBe("—");
    expect(answerMetricText(m)).toContain("回答文本 TPS（试用）");
    expect(answerMetricText(m)).toContain("交付窗口平均");
    expect(answerMetricText(m)).toContain("不是纯模型 decode");
  });

  it("keeps zero eligible requests unknown and rejects partial, malformed or overflowing additive fields", () => {
    expect(aggregateStats([route({ answer_speed_requests: 0, answer_speed_output_tokens: 0, answer_generation_ms: 0 })]).answerTps).toBeNull();
    expect(aggregateStats([route({ answer_speed_requests: 1, answer_speed_output_tokens: 10 })]).answerTps).toBeNull();
    expect(aggregateStats([route({ answer_speed_requests: -1, answer_speed_output_tokens: 10, answer_generation_ms: 1000 })]).answerTps).toBeNull();
    expect(aggregateStats([route({ answer_speed_requests: 1.5, answer_speed_output_tokens: 10, answer_generation_ms: 1000 })]).answerTps).toBeNull();
    expect(aggregateStats([route({ answer_speed_requests: 1, answer_speed_output_tokens: 10, answer_generation_ms: null as unknown as number })]).answerTps).toBeNull();
    expect(aggregateStats([
      route({ answer_speed_requests: 1, answer_speed_output_tokens: Number.MAX_SAFE_INTEGER, answer_generation_ms: 1000 }),
      route({ answer_speed_requests: 1, answer_speed_output_tokens: 10, answer_generation_ms: 1000 }),
    ]).answerTps).toBeNull();
  });

  it("requires a same-observation reasoning count and a certified window of at least 200ms", () => {
    expect(requestMetrics([answered(1, { duration_ms: 1200, ttft_ms: 1000, answer_generation_ms: 200 }, { reasoning_tokens: 0, output_tokens: 10 })]).answerTps).toBe(50);
    expect(requestMetrics([answered(2, { duration_ms: 1200, ttft_ms: 1000, answer_generation_ms: 199 }, { reasoning_tokens: 0, output_tokens: 10 })]).answerTps).toBeNull();
    expect(requestMetrics([answered(3, { answer_generation_ms: 1000 })]).answerTps).toBeNull();
    expect(requestMetrics([answered(4, { answer_generation_ms: 1000 }, { reasoning_tokens: null })]).answerTps).toBeNull();
    expect(requestMetrics([answered(5, { answer_generation_ms: 1000 }, { reasoning_tokens: 101 })]).answerTps).toBeNull();
    expect(requestMetrics([answered(6, { answer_generation_ms: 1000 }, { reasoning_tokens: 100 })]).answerTps).toBeNull();
    expect(requestMetrics([answered(7, { status: "failed", answer_generation_ms: 1000 }, { reasoning_tokens: 0 })]).answerTps).toBeNull();
    expect(requestMetrics([answered(8, { finished_at: null, answer_generation_ms: 1000 }, { reasoning_tokens: 0 })]).answerTps).toBeNull();
  });

  it("keeps eligible zero reasoning valid and sums per request instead of averaging rows", () => {
    const first = answered(1, { duration_ms: 1200, ttft_ms: 1000, answer_generation_ms: 1000 }, { reasoning_tokens: 0, output_tokens: 100 });
    const second = answered(2, { duration_ms: 3200, ttft_ms: 1000, answer_generation_ms: 3000 }, { reasoning_tokens: 900, output_tokens: 1000 });
    const m = requestMetrics([first, second]);
    // Old speed keeps its own summed formula: (100+1000)/(200+2200).
    expect(m.tps).toBeCloseTo(1100 / 2400 * 1000);
    expect(m.answerTps).toBe(50);
    expect(answerFacts(first)).toMatchObject({ reasoning: 0, window: 1000, eligible: true });
    expect(answerFacts(second)).toMatchObject({ reasoning: 900, output: 1000, tps: 1000 / 30 });
  });

  it("leaves a tool-only request's old TTFT speed visible while its answer speed is unknown", () => {
    const toolOnly = answered(1, { duration_ms: 1000, ttft_ms: 10, first_text_at_ms: null }, { reasoning_tokens: null, output_tokens: 5 });
    const m = requestMetrics([toolOnly]);
    expect(m.tps).toBeCloseTo(5 / .99);
    expect(m.answerTps).toBeNull();
    expect(answerFacts(toolOnly).firstTextAt).toBeNull();
    expect(requestResult(toolOnly)).toContain("回答文本 TPS（试用） —");
    expect(attemptAnswerFacts({ status: "completed", finished_at_ms: 2, usage_state: "complete", output_tokens: 5, reasoning_tokens: null, answer_generation_ms: null, first_text_at_ms: null })).toMatchObject({ eligible: false, tps: null });
  });

  it("renders the answer metric beside the old speed on live cards while keeping the trial note in its title", async () => {
    const s = liveFixture();
    s.route_stats = [route({ answer_speed_requests: 1, answer_speed_output_tokens: 100, answer_generation_ms: 1000 })];
    const w = mount(LiveRouting, { props: { snapshot: s, connected: true } }); wrappers.push(w);
    await nextTick();
    expect(w.get('[data-link="deepseek"]').findAll("[data-metric]").map(n => n.text())).toEqual(["10 tok/s", "20%"]);
    const linkAnswer = w.get('[data-link="deepseek"] [data-link-answer]');
    expect(linkAnswer.text()).toBe("100 tok/s");
    expect(linkAnswer.text()).not.toContain("试用");
    expect(linkAnswer.find(".live-trial").exists()).toBe(false);
    expect(linkAnswer.attributes("title")).toContain("试用");
    expect(linkAnswer.attributes("title")).toContain("近 15 分钟");
    expect(linkAnswer.attributes("title")).toContain("交付窗口");
    expect(linkAnswer.attributes("aria-label")).toBe(linkAnswer.attributes("title"));
    const badge = w.get('[data-route="a|deepseek"] [data-answer-metric="tps"]');
    expect(badge.text()).toBe("100 tok/s");
    expect(badge.text()).not.toContain("试用");
    expect(badge.find(".live-trial").exists()).toBe(false);
    expect(badge.attributes("title")).toContain("试用");
    expect(badge.attributes("title")).toContain("近 15 分钟");
    expect(badge.attributes("title")).toContain("交付窗口");
    expect(badge.attributes("title")).toContain("不是纯模型 decode");
    expect(badge.attributes("aria-label")).toBe(badge.attributes("title"));
    expect(w.get('[data-route="a|deepseek"] [data-metric="tps"]').text()).toBe("10 tok/s");
    expect(w.get('[data-route="a|deepseek"]').text()).not.toContain("回答");
    // The answer metric leaves from fit 1 on with the old tok/s column; nothing
    // is left behind holding an unlabeled measurement.
    expect(liveSource).toContain('.live-stage[data-fit="1"] .live-route [data-answer-metric="tps"]');
    expect(liveSource).toContain("data-fit=\"5\"] .live-route [data-answer-metric=\"tps\"]");
    expect(liveSource).not.toContain(".live-trial { display: none"); expect(liveSource).not.toMatch(/data-fit="\d"\] \.live-route \.live-trial/);
  });

  it("shows dashes, never zero, when the snapshot has no answer fields", async () => {
    const s = liveFixture();
    s.route_stats = [stats()];
    const w = mount(LiveRouting, { props: { snapshot: s, connected: true } }); wrappers.push(w);
    await nextTick();
    expect(w.get('[data-route="a|deepseek"] [data-answer-metric="tps"]').text()).toContain("—");
    expect(w.get('[data-link="deepseek"] [data-link-answer]').text()).toContain("—");
  });

  it("keeps the old request speed and shows unknown answer speed on the request page", async () => {
    const snapshot = hotSnapshotFixture();
    const answeredRow = answered(1, { duration_ms: 5000, ttft_ms: 1000, first_text_at_ms: 1793145599000, answer_generation_ms: 1000 }, { reasoning_tokens: 50, output_tokens: 100 });
    snapshot.recent_requests = [answeredRow, answered(2, { status: "inflight", finished_at: null }, { reasoning_tokens: null, output_tokens: null })];
    const w = mount(Requests, { props: { snapshot } }); wrappers.push(w);
    const rows = w.findAll("[data-request]");
    expect(rows[0].findAll("td")[9].text()).toBe("25 tok/s");
    expect(rows[0].findAll("td")[10].text()).toBe("50 tok/s");
    expect(rows[1].findAll("td")[10].text()).toBe("待完成");
    expect(rows[1].findAll("td")[10].text()).toBe("待完成");
    await rows[0].trigger("click");
    const detail = w.get("[data-detail]");
    expect(detail.get("[data-answer-detail]").text()).toBe(`50 / ${localDateTime(new Date(1793145599000).toISOString())} / 1000 ms`);
    expect(detail.text()).toContain("首正文");
    expect(detail.text()).toContain("推理 token");
    expect(detail.text()).toContain("50 tok/s");
    await rows[1].trigger("click");
    expect(w.get("[data-detail]").get("[data-answer-detail]").text()).toBe("未知 / 未知 / 未知");
    // No cell reads as a fabricated zero; "50 tok/s" merely ends in "0 tok/s".
    expect(rows.flatMap(r => r.findAll("td").map(td => td.text()))).not.toContain("0 tok/s");
  });
});

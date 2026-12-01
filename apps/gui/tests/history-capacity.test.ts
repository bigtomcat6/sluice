// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { decodeHistoryDetail } from "../src/control/history-client";
import { dispatchWaitText } from "../src/livepure";
import RequestDecision from "../src/components/RequestDecision.vue";
import { requestFixture } from "./control/test-fixtures";

const trace = { version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] };
const detail = (patch: Record<string, unknown> = {}) => decodeHistoryDetail({
  request: requestFixture(), decision: trace, attempts: [], skips: [], attempt_usage: null, dispatch_started: null, ...patch,
});
const request = (started: string, dispatched: string | null) => ({ ...requestFixture(), started_at: started, dispatch_at: dispatched });
const attempt = (number: number, started_at_ms: number) => ({ number, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64), reason: "initial", started_at_ms, finished_at_ms: started_at_ms + 1000, recovered_at_ms: null, ttft_ms: 10, upstream_status: 200, status: "completed", error_code: null, downstream_commit_state: "yes", prompt_tokens: 1, cached_tokens: 0, output_tokens: 1, usage_state: "complete", dispatch_started: true });

describe("history dispatch wait", () => {
  it.each([
    ["2026-11-12T00:00:00Z", "2026-11-12T00:00:03Z", true, "派发前等待 3 秒（含准备耗时，非纯限额等待）"],
    ["2026-11-12T00:00:00Z", "2026-11-12T00:00:00Z", true, "派发前等待 0 秒（含准备耗时，非纯限额等待）"],
    ["2026-11-12T00:00:00Z", null, true, "派发前等待未知"],
    ["2026-11-12T00:00:03Z", "2026-11-12T00:00:00Z", true, "派发前等待未知"],
    ["2026-11-12T00:00:00Z", "2026-11-12T00:00:03Z", false, "未派发；限额等待时长未记录"],
  ])("renders %s → %s with dispatch_started=%s", (started, dispatched, dispatchStarted, text) => {
    expect(dispatchWaitText({ started_at: started, dispatch_at: dispatched }, dispatchStarted)).toBe(text);
  });

  it("reports unknown for invalid timestamps and never uses later attempts or the end time", () => {
    expect(dispatchWaitText({ started_at: "bad", dispatch_at: "2026-11-12T00:00:03Z" }, true)).toBe("派发前等待未知");
    const decoded = detail({
      request: request("2026-11-12T00:00:00Z", "2026-11-12T00:00:04Z"),
      attempts: [attempt(1, Date.parse("2026-11-12T00:00:20Z")), attempt(2, Date.parse("2026-11-12T00:00:30Z"))],
      dispatch_started: true,
    });
    const w = mount(RequestDecision, { props: { detail: decoded } });
    expect(w.get("[data-dispatch-wait]").text()).toBe("派发前等待 4 秒（含准备耗时，非纯限额等待）");
    w.unmount();
  });

  it("still names capacity_skip as 满额跳过 and shows the unknown dispatch state", () => {
    const decoded = detail({
      request: request("2026-11-12T00:00:00Z", null),
      skips: [{ provider: "b", reason: "capacity_skip", retry_at_ms: null }],
    });
    const w = mount(RequestDecision, { props: { detail: decoded } });
    expect(w.get("[data-dispatch-wait]").text()).toBe("派发前等待未知");
    expect(w.get('section[aria-label="全部尝试"] ul > li').text()).toBe("b：满额跳过");
    w.unmount();
  });
});

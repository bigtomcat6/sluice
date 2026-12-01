// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { decodeHistoryDetail } from "../src/control/history-client";
import RequestDecision from "../src/components/RequestDecision.vue";
import { requestFixture } from "./control/test-fixtures";

const trace = { version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0", source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [] };
const observed = Date.parse("2026-11-21T12:00:00Z");
const attempt = (number: number, patch: Record<string, unknown> = {}) => ({
  number, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64),
  reason: number === 1 ? "initial" : "retryable_http", started_at_ms: observed - 1000, finished_at_ms: observed,
  recovered_at_ms: null, ttft_ms: 10, upstream_status: 200, status: "completed", error_code: null,
  downstream_commit_state: "yes", prompt_tokens: 1, cached_tokens: 0, output_tokens: 1, usage_state: "complete",
  dispatch_started: true, ...patch,
});
const diagnostic = (patch: Record<string, unknown> = {}) => ({
  attempt_no: 1, stage: "dispatch", reason: "connect", source: "upstream", observed_at_ms: observed, ...patch,
});
const rawDetail = (patch: Record<string, unknown> = {}) => ({
  request: requestFixture(), decision: trace, attempts: [], skips: [], attempt_usage: null, dispatch_started: null, ...patch,
});
const decode = (diagnostics?: unknown) => decodeHistoryDetail(diagnostics === undefined ? rawDetail() : rawDetail({ diagnostics }));

describe("history failure diagnostics", () => {
  it("keeps an old Core detail without diagnostics on the old view", () => {
    const detail = decode();
    expect(detail).not.toHaveProperty("diagnostics");
    const w = mount(RequestDecision, { props: { detail } });
    expect(w.find("[data-diagnostics]").exists()).toBe(false);
    w.unmount();
  });

  it("distinguishes request-level and attempt-level rows and keeps the upstream error text unchanged", () => {
    const detail = decode({
      state: "available",
      records: [
        diagnostic({ attempt_no: 0, stage: "prehistory", reason: "http", source: "router", downstream_http: 400, dispatch_started: false, downstream_committed: false }),
        diagnostic({ attempt_no: 1, stage: "dispatch", reason: "connect", source: "upstream" }),
      ],
    });
    const w = mount(RequestDecision, { props: { detail } });
    const requestRow = w.get('[data-diagnostic-attempt="0"]');
    expect(requestRow.get("strong").text()).toBe("请求级");
    expect(requestRow.text()).toContain("准入前");
    expect(requestRow.text()).toContain("服务返回 HTTP 错误");
    expect(requestRow.text()).toContain("下游 HTTP 400");
    expect(requestRow.text()).toContain("未派发");
    expect(w.get('[data-diagnostic-attempt="1"]').text()).toContain("第 1 次尝试");
    expect(w.text()).not.toContain("第 0 次尝试");
    w.unmount();

    // Existing upstream error rendering is separate from the diagnostics rows.
    const withError = decodeHistoryDetail(rawDetail({ attempts: [attempt(1, { status: "failed", upstream_error: { message: "original", truncated: false } })] }));
    const errorView = mount(RequestDecision, { props: { detail: withError } });
    expect(errorView.get("[data-upstream-error]").text()).toBe("上游错误（已脱敏）：original");
    errorView.unmount();
  });

  it("shows a failed attempt even when the final request completed", () => {
    const detail = decode({
      state: "available",
      records: [diagnostic({ attempt_no: 1, stage: "stream", reason: "upstream_stream", source: "upstream", upstream_http: 200, downstream_http: 200, dispatch_started: true, downstream_committed: true })],
    });
    // The first attempt failed and the second completed; the request stays completed.
    const decoded = decodeHistoryDetail(rawDetail({
      attempts: [attempt(1, { status: "failed", upstream_status: 200, downstream_commit_state: "yes" }), attempt(2)],
      diagnostics: detail.diagnostics,
    }));
    expect(decoded.request.status).toBe("completed");
    const w = mount(RequestDecision, { props: { detail: decoded } });
    expect(w.get("[data-diagnostics]").attributes("data-diagnostics-state")).toBe("available");
    expect(w.get("[data-diagnostics-after-success]").text()).toBe("最终请求已完成；失败尝试的诊断仍会保留。");
    const row = w.get('[data-diagnostic-attempt="1"]');
    expect(row.text()).toContain("第 1 次尝试");
    expect(row.text()).toContain("回答流");
    expect(row.text()).toContain("上游回答流冲突");
    expect(row.text()).toContain("上游 HTTP 200 · 下游 HTTP 200");
    expect(row.text()).toContain("已派发");
    expect(row.text()).toContain("已开始向应用传送回答");
    w.unmount();
  });

  it("does not treat an HTTP 200 stream conflict as success", () => {
    const detail = decode({
      state: "available",
      records: [diagnostic({ stage: "stream", reason: "stream", source: "upstream", upstream_http: 200, downstream_http: 200, dispatch_started: true, downstream_committed: true })],
    });
    const decoded = decodeHistoryDetail(rawDetail({
      request: { ...requestFixture(), status: "failed", error_code: "stream_failed", upstream_status: 200 },
      attempts: [attempt(1, { status: "failed", upstream_status: 200, error_code: "stream_failed" })],
      diagnostics: detail.diagnostics,
    }));
    const w = mount(RequestDecision, { props: { detail: decoded } });
    const row = w.get('[data-diagnostic-attempt="1"]');
    expect(row.text()).toContain("上游 HTTP 200 · 下游 HTTP 200");
    expect(row.text()).toContain("回答在传输完成前中断");
    expect(row.text()).not.toContain("已完成；失败尝试");
    w.unmount();
  });

  it("shows a zero-attempt rejection as request-level diagnostics", () => {
    const detail = decode({
      state: "available",
      records: [diagnostic({ attempt_no: 0, stage: "prehistory", reason: "http", source: "router", downstream_http: 400, dispatch_started: false, downstream_committed: false })],
    });
    const decoded = decodeHistoryDetail(rawDetail({
      request: { ...requestFixture(), status: "failed", error_code: "invalid_request", dispatch_at: null, upstream_status: null },
      diagnostics: detail.diagnostics,
    }));
    const w = mount(RequestDecision, { props: { detail: decoded } });
    const row = w.get('[data-diagnostic-attempt="0"]');
    expect(row.get("strong").text()).toBe("请求级");
    expect(row.text()).toContain("未派发");
    expect(row.text()).toContain("下游 HTTP 400");
    expect(w.findAll("[data-diagnostic-attempt]")).toHaveLength(1);
    w.unmount();
  });

  it("keeps the request-level title factual when attempt 0 was dispatched", () => {
    const detail = decode({
      state: "available",
      records: [
        diagnostic({ attempt_no: 0, stage: "dispatch", reason: "timeout", source: "upstream", dispatch_started: true, downstream_committed: false }),
        diagnostic({ attempt_no: 1, stage: "dispatch", reason: "connect", source: "upstream", dispatch_started: true }),
      ],
    });
    const w = mount(RequestDecision, { props: { detail } });
    const summary = w.get('[data-diagnostic-attempt="0"]');
    expect(summary.get("strong").text()).toBe("请求级");
    expect(summary.text()).not.toContain("未派发");
    expect(summary.text()).toContain("已派发");
    expect(w.get('[data-diagnostic-attempt="1"]').text()).toContain("第 1 次尝试");
    expect(w.text()).not.toContain("第 0 次尝试");
    w.unmount();
  });

  it("shows unavailable/partial only for a request with an applicable failure", () => {
    const hidden = decode({ state: "unavailable", records: [] });
    const hiddenView = mount(RequestDecision, { props: { detail: hidden } });
    expect(hiddenView.find("[data-diagnostics]").exists()).toBe(false);
    hiddenView.unmount();

    const partialHidden = decode({ state: "partial", records: [] });
    const partialHiddenView = mount(RequestDecision, { props: { detail: partialHidden } });
    expect(partialHiddenView.find("[data-diagnostics]").exists()).toBe(false);
    partialHiddenView.unmount();

    const failed = decodeHistoryDetail(rawDetail({
      request: { ...requestFixture(), status: "failed", error_code: "upstream_unavailable" },
      diagnostics: { state: "unavailable", records: [] },
    }));
    const unavailableView = mount(RequestDecision, { props: { detail: failed } });
    expect(unavailableView.get("[data-diagnostics-unavailable]").text()).toContain("失败诊断不可用");
    expect(unavailableView.get("[data-diagnostics-none]").text()).toBe("没有可读取的失败诊断记录。");
    unavailableView.unmount();

    const partial = decode({ state: "partial", records: [diagnostic()] });
    const partialView = mount(RequestDecision, { props: { detail: partial } });
    expect(partialView.get("[data-diagnostics-partial]").text()).toContain("部分失败诊断不可用");
    expect(partialView.find('[data-diagnostic-attempt="1"]').exists()).toBe(true);
    partialView.unmount();
  });

  it("rejects excessive or invalid diagnostics instead of rendering them", () => {
    const valid = { state: "available", records: [diagnostic()] };
    expect(decode(valid).diagnostics).toEqual({ state: "available", records: [diagnostic()] });
    expect(decode({ state: "available", records: [] }).diagnostics).toEqual({ state: "available", records: [] });
    // Unknown wire fields are dropped, not forwarded to the typed detail.
    const kept = decode({ state: "available", records: [{ ...diagnostic(), private: "DROP" }] });
    expect(JSON.stringify(kept)).not.toContain("DROP");
    expect(kept.diagnostics?.records[0]).not.toHaveProperty("private");

    const invalid: unknown[] = [
      null,
      { state: "unknown", records: [] },
      { state: "available" },
      { state: "available", records: null },
      { state: "available", records: Array.from({ length: 6 }, (_, i) => diagnostic({ attempt_no: i })) },
      { state: "available", records: [diagnostic({ attempt_no: 5 })] },
      { state: "available", records: [diagnostic({ attempt_no: -1 })] },
      { state: "available", records: [diagnostic({ attempt_no: 1.5 })] },
      { state: "available", records: [diagnostic(), diagnostic()] },
      { state: "available", records: [diagnostic({ stage: "handshake" })] },
      { state: "available", records: [diagnostic({ reason: "insufficient_quota" })] },
      { state: "available", records: [diagnostic({ source: "dispatch" })] },
      { state: "available", records: [diagnostic({ observed_at_ms: -1 })] },
      { state: "available", records: [diagnostic({ observed_at_ms: 1.5 })] },
      { state: "available", records: [diagnostic({ observed_at_ms: Number.MAX_SAFE_INTEGER })] },
      { state: "available", records: [diagnostic({ upstream_http: 99 })] },
      { state: "available", records: [diagnostic({ upstream_http: 600 })] },
      { state: "available", records: [diagnostic({ upstream_http: 200.5 })] },
      { state: "available", records: [diagnostic({ downstream_http: null })] },
      { state: "available", records: [diagnostic({ dispatch_started: "yes" })] },
      { state: "available", records: [diagnostic({ downstream_committed: 1 })] },
    ];
    for (const value of invalid) expect(() => decode(value)).toThrow();
    // The explicit unknown reason is a valid enum member.
    expect(decode({ state: "available", records: [diagnostic({ reason: "unknown" })] }).diagnostics?.records[0].reason).toBe("unknown");
  });
});

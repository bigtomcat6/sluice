// @vitest-environment jsdom
import { expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import { decodeHistoryDetail } from "../../src/control/history-client";
import { decodeConfig } from "../../src/control/config-client";
import RequestDecision from "../../src/components/RequestDecision.vue";
import { MANUAL_SOURCE, decisionSourceText } from "../../src/routing/decision";
import { requestFixture } from "../control/test-fixtures";
import { configFixture } from "../config-fixture";
import { peak } from "./policy-harness";

const doc = () => { const w: any = configFixture(); w.schedules = [peak]; w.groups = [{ id: "g", name: "dp高峰 - Cmd", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "b" } }]; return decodeConfig(w); };
const decision = (patch: Record<string, unknown>) => ({ version: 1, state: "complete", admitted_provider: "a", selected_provider: "a", config_revision: "a".repeat(64), selected_generation: "3", source: "manual", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null, binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [], ...patch });

it("names the four recorded sources", () => {
  const d = doc();
  expect(decisionSourceText({ source: "manual", group_id: null, rule_id: null }, d)).toBe(MANUAL_SOURCE);
  expect(decisionSourceText({ source: "target_group", group_id: "g", rule_id: "r1" }, d)).toBe("dp高峰 - Cmd › 如果 高峰");
  expect(decisionSourceText({ source: "target_group", group_id: "g", rule_id: null }, d)).toBe("dp高峰 - Cmd › 否则");
  expect(decisionSourceText({ source: "unknown", group_id: null, rule_id: null }, d)).toBe("未知");
  // Without the document, or after the group was removed, ids stand in for names.
  expect(decisionSourceText({ source: "target_group", group_id: "gone", rule_id: "r9" }, d)).toBe("gone › 如果 规则 r9");
});

it("shows the source in the request detail", () => {
  const detail = decodeHistoryDetail({ request: requestFixture(), decision: decision({ source: "target_group", group_id: "g", rule_id: "r1", desired_provider: "a", group_state: "ready" }), attempts: [], skips: [], attempt_usage: null, dispatch_started: null });
  const w = mount(RequestDecision, { props: { detail, document: doc() } });
  expect(w.get("[data-decision-source]").text()).toBe("dp高峰 - Cmd › 如果 高峰");
  expect(w.text()).not.toContain("目标组");
  w.unmount();
});

it("names each skip reason instead of calling every skip cooling", () => {
  const detail = decodeHistoryDetail({
    request: requestFixture(), decision: decision({}), attempts: [], attempt_usage: null, dispatch_started: null,
    skips: [{ provider: "a", reason: "cooling_skip", retry_at_ms: 1793145600000 }, { provider: "b", reason: "capacity_skip", retry_at_ms: null }],
  });
  const w = mount(RequestDecision, { props: { detail } });
  const rows = w.findAll('section[aria-label="全部尝试"] ul > li');
  expect(rows).toHaveLength(2);
  expect(rows[0]!.text()).toBe("a：冷却中，已跳过（未派发）");
  expect(rows[1]!.text()).toBe("b：满额跳过");
  w.unmount();
});

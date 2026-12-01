// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import type { Snapshot } from "../src/control/api/schema";
import { decodeRoutingRequest } from "../src/control/api/decode";
import { clientSessionLabel } from "../src/control/display";
import type { UsageMetrics, UsageMetric, UsageRequestRow } from "../src/control/usage-types";
import Requests from "../src/pages/Requests.vue";
import RequestDecision from "../src/components/RequestDecision.vue";
import type { HistoryDetail } from "../src/control/history-client";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => {
  wrappers.splice(0).forEach(wrapper => wrapper.unmount());
  document.body.replaceChildren();
});

function metric(): UsageMetric {
  return { value: null, known_samples: null, candidate_samples: null, unknown_samples: null, availability: "unknown" };
}
function metrics(): UsageMetrics {
  return {
    logical_requests: metric(), completed: metric(), failed: metric(), cancelled: metric(), interrupted: metric(), inflight: metric(),
    retry_succeeded: metric(), retry_unknown: metric(), dispatch_confirmed: metric(), dispatch_false: metric(), dispatch_unknown: metric(),
    dispatch_coverage: metric(), attempt_failed: metric(), attempt_cancelled: metric(), attempt_interrupted: metric(),
    input: metric(), output: metric(), cached: metric(), known_tokens: metric(), input_output_coverage: metric(),
    cache_rate: metric(), logical_elapsed: metric(), attempt_ttft: metric(), throughput: metric(),
  };
}
function usageRow(request: UsageRequestRow["request"]): UsageRequestRow {
  return { request, matching_units: [], metrics: metrics(), logical_elapsed_ms: null, logical_elapsed_availability: "unknown" };
}

describe("client session attribution", () => {
  it("decodes an optional two-field client_session and rejects bad values", () => {
    const plain = requestFixture(1);
    expect(decodeRoutingRequest(plain).client_session).toBeUndefined();
    expect(Object.hasOwn(decodeRoutingRequest(plain), "client_session")).toBe(false);

    const valid = { ...plain, client_session: { client: "opencode", id: "ses_01JABCDEF" } };
    expect(decodeRoutingRequest(valid).client_session).toEqual({ client: "opencode", id: "ses_01JABCDEF" });

    for (const client_session of [
      { client: "opencode" },
      { id: "ses_01JABCDEF" },
      { client: "opencode", id: "ses_01JABCDEF", title: "guessed" },
      { client: "claude", id: "ses_01JABCDEF" },
      { client: "opencode", id: "" },
      { client: "opencode", id: "has space" },
      { client: "opencode", id: "has,comma" },
      { client: "opencode", id: "line\nbreak" },
      { client: "opencode", id: "é" },
      { client: "opencode", id: "a".repeat(257) },
      null,
    ]) {
      expect(() => decodeRoutingRequest({ ...plain, client_session })).toThrow();
    }
    expect(decodeRoutingRequest({ ...plain, client_session: { client: "opencode", id: "a".repeat(256) } }).client_session?.id).toHaveLength(256);
  });

  it("keeps same-affinity rows distinct and never uses the HMAC as the id", () => {
    const affinity = requestFixture(1).session_hash;
    const first = { ...requestFixture(1), client_session: { client: "opencode" as const, id: "ses_alpha_0001" } };
    const second = { ...requestFixture(2), session_hash: affinity, client_session: { client: "opencode" as const, id: "ses_beta_0002" } };
    const unknown = requestFixture(3);

    const firstLabel = clientSessionLabel(first);
    const secondLabel = clientSessionLabel(second);
    expect(firstLabel).toBe("OpenCode ses_alpha_00");
    expect(secondLabel).toBe("OpenCode ses_beta_000");
    expect(firstLabel).not.toBe(secondLabel);
    expect(clientSessionLabel(unknown)).toBe("未识别会话");
    expect(firstLabel).not.toContain(affinity.slice(0, 12));
  });

  it("lists the logical session per usage row and keeps the HMAC column labelled", () => {
    const affinity = requestFixture(1).session_hash;
    const rows = [
      usageRow({ ...requestFixture(1), client_session: { client: "opencode", id: "ses_alpha_0001" } }),
      usageRow({ ...requestFixture(2), session_hash: affinity, client_session: { client: "opencode", id: "ses_beta_0002" } }),
      usageRow(requestFixture(3)),
    ];
    const usage = mount(Requests, { props: { snapshot: hotSnapshotFixture(), usageRows: rows, usageExpanded: null } });
    wrappers.push(usage);
    const labels = usage.findAll("[data-client-session]").map(cell => cell.text());
    expect(labels).toEqual(["OpenCode ses_alpha_00", "OpenCode ses_beta_000", "未识别会话"]);
    expect(labels.every(label => !label.includes(affinity.slice(0, 12)))).toBe(true);
    expect(usage.findAll("th").map(cell => cell.text())).toContain("客户端会话");

    const legacy = mount(Requests, {
      props: {
        snapshot: { ...hotSnapshotFixture(), recent_requests: [
          { ...requestFixture(1), client_session: { client: "opencode", id: "ses_legacy_0001" } },
          requestFixture(2),
        ] } as Snapshot,
      },
    });
    wrappers.push(legacy);
    expect(legacy.findAll("th").map(cell => cell.text())).toContain("会话 HMAC");
    expect(legacy.findAll("[data-client-session]").map(cell => cell.text())).toEqual(["OpenCode ses_legacy_0", "未识别会话"]);
  });

  it("shows the full id in detail and copies it, or states that it is unknown", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, "clipboard", { value: { writeText }, configurable: true });
    const id = "ses_01JABCDEFGHJKMNPQRSTVWXYZ";
    const detail: HistoryDetail = {
      request: { ...requestFixture(1), client_session: { client: "opencode", id } },
      decision: {
        version: 1, state: "unavailable", source: "unknown", admitted_provider: "", selected_provider: "",
        config_revision: "", selected_generation: "0", group_id: null, rule_id: null, evaluated_at_ms: null,
        desired_provider: null, group_state: null, binding_provider: null, binding_model: null,
        cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [],
      },
      attempts: [], skips: [], attempt_usage: null, dispatch_started: null,
    };
    const wrapper = mount(RequestDecision, { props: { detail } });
    wrappers.push(wrapper);
    expect(wrapper.get("[data-client-session-id]").text()).toBe(id);
    await wrapper.get("[data-client-session-copy]").trigger("click");
    await flushPromises();
    expect(writeText).toHaveBeenCalledWith(id);
    expect(wrapper.get("[data-client-session-copy-status]").text()).toContain("已复制");

    const unknown = mount(RequestDecision, { props: { detail: { ...detail, request: requestFixture(2) } } });
    wrappers.push(unknown);
    expect(unknown.get("[data-client-session]").text()).toContain("未识别会话");
    expect(unknown.find("[data-client-session-copy]").exists()).toBe(false);
  });
});

// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import RequestDecision from "../src/components/RequestDecision.vue";
import Requests from "../src/pages/Requests.vue";
import HistoryRequests from "../src/pages/HistoryRequests.vue";
import type { FetchLike } from "../src/control/api/client";
import type { RoutingRequest, Snapshot } from "../src/control/api/schema";
import type { SourceStep } from "../src/control/routing-decode";
import type { AllocationAttemptWire, AllocationMemberWire, AllocationObservation, AllocationPathWire, AllocationReason, AllocationState, AllocationWaitWire } from "../src/control/allocation";
import type { UsageMetric, UsageMetrics, UsageRequestRow } from "../src/control/usage-types";
import { decodeHistoryDetail } from "../src/control/history-client";
import { decodeConfig } from "../src/control/config-client";
import { hotSnapshotFixture, requestFixture } from "./control/test-fixtures";
import { configFixture } from "./config-fixture";

// T33 consumes the frozen C5/T29 history wire directly: fixtures below are the
// raw closed wire, decoded by the production strict decoder, so a friendlier
// mock shape cannot hide a contract mismatch.
const decided = (patch: Record<string, unknown> = {}) => ({
  version: 1, state: "unavailable", admitted_provider: "", selected_provider: "", config_revision: "", selected_generation: "0",
  source: "unknown", group_id: null, rule_id: null, evaluated_at_ms: null, desired_provider: null, group_state: null,
  binding_provider: null, binding_model: null, cache_ttl_seconds: null, binding_last_activity_ms: null, conditions: [], ...patch,
});
const attemptWire = (number: number, patch: Record<string, unknown> = {}) => ({
  number, provider: "a", model: "deepseek", upstream_model: "deepseek", config_revision: "b".repeat(64),
  reason: "initial", started_at_ms: 1793145599000 + number, finished_at_ms: 1793145600000 + number, recovered_at_ms: null,
  ttft_ms: 10, upstream_status: 200, status: "completed", error_code: null, downstream_commit_state: "yes",
  prompt_tokens: 1, cached_tokens: 0, output_tokens: 1, usage_state: "complete", dispatch_started: true, ...patch,
});
const detail = (request: RoutingRequest, attempts: object[], patch: Record<string, unknown> = {}) =>
  decodeHistoryDetail({ request, decision: decided(), attempts, skips: [], attempt_usage: null, dispatch_started: true, ...patch });
const member = (kind: "provider" | "group", id: string): AllocationMemberWire => ({ kind, id });
const routeStep = (index = 0): SourceStep => ({ kind: "route", index });
const sourcePath: SourceStep[] = [routeStep(), { kind: "group", id: "alloc", index: 0 }, { kind: "member", index: 0 }];
type PathFixture = { group: string; member: AllocationMemberWire };
// Typed C5 path fixture: the decoder re-validates every field against the
// frozen contract, so this builder cannot quietly widen the wire shape.
function path(nodes: PathFixture[], source: SourceStep[] = sourcePath): AllocationPathWire {
  return {
    source,
    nodes: nodes.map((node, index) => ({
      node_key: `route[0]/node:${index}`, group_id: node.group, member: node.member,
      rule_epoch: String(index + 3), binding_revision: String(index + 7),
    })),
  };
}
const wait = (attempt: number, kind: "capacity" | "upstream_429", elapsed_ms: string | null): AllocationWaitWire => ({ attempt, kind, elapsed_ms });
const observation = (patch: Partial<AllocationObservation> = {}): AllocationObservation => ({
  state: "bound" as AllocationState, scope: "allocation", reason: "initial" as AllocationReason,
  path: path([{ group: "alloc", member: member("provider", "a") }]), attempts: [], waits: [], revision: "5", generation: "9", ...patch,
});
// The closed union keeps a legacy attempt's path null and an allocation
// attempt's path present, exactly as the Core producer declares them.
const record = (number: number, scope: "allocation", actual: AllocationPathWire): AllocationAttemptWire => ({ number, scope, path: actual });
const legacyRecord = (number: number): AllocationAttemptWire => ({ number, scope: "legacy", path: null });
const request = (patch: Partial<RoutingRequest> = {}): RoutingRequest => ({ ...requestFixture(), ...patch });
const namedDoc = () => {
  const raw: Record<string, unknown> = configFixture();
  raw.groups = [
    { id: "alloc", name: "分配组", kind: "allocation", mode: "sequential", members: [{ provider: "a" }, { group: "share" }] },
    { id: "share", name: "共享组", kind: "allocation", mode: "balanced", members: [{ provider: "a" }, { provider: "b" }] },
  ];
  return decodeConfig(raw);
};
const peak = { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] };
const night = { all: [{ weekday: [1, 2, 3, 4, 5, 6, 7] }, { time: { start: "22:00", end: "23:00" } }] };
// The recorded rule id references the old schedule; the current document moved
// that same rule to the night condition. History must not read the new one.
const ruleDoc = (ruleSchedule: "peak" | "night") => {
  const raw: Record<string, unknown> = configFixture();
  raw.schedules = [
    { id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: peak },
    { id: "night", name: "夜间", timezone: "Asia/Shanghai", when: night },
  ];
  raw.groups = [
    { id: "day", name: "白天组", kind: "rules", rules: [{ id: "r1", if: ruleSchedule, then: { group: "alloc" } }], else: { provider: "b" } },
    { id: "alloc", name: "分配组", kind: "allocation", mode: "sequential", members: [{ provider: "a" }, { provider: "b" }] },
  ];
  return decodeConfig(raw);
};
// Current config after provider a was deleted and the group kept only b.
const deletedProviderDoc = () => {
  const raw: Record<string, unknown> = configFixture();
  const providers = raw.providers as { id: string }[];
  raw.providers = providers.filter(provider => provider.id !== "a");
  raw.links = [{ id: "build", models: ["small"], model: "small", route: [{ provider: "b" }], attempts: 2 }];
  raw.groups = [{ id: "alloc", name: "分配组", kind: "allocation", mode: "sequential", members: [{ provider: "b" }] }];
  return decodeConfig(raw);
};
const sameIdNameDoc = () => {
  const raw: Record<string, unknown> = configFixture();
  (raw.providers as { id: string; name?: string }[])[0]!.name = "a";
  raw.groups = [{ id: "alloc", name: "分配组", kind: "allocation", mode: "sequential", members: [{ provider: "a" }, { provider: "b" }] }];
  raw.links = [{ id: "build", models: ["small"], model: "small", route: [{ group: "alloc" }], attempts: 2 }];
  return decodeConfig(raw);
};
const currentProvider = (id: string, name: string): Snapshot["providers"][number] => {
  const base = hotSnapshotFixture().providers[0]!;
  return { ...base, id, name };
};
let wrappers: VueWrapper[] = [];
const mounted = <T extends VueWrapper>(w: T): T => { wrappers.push(w); return w; };
afterEach(() => { wrappers.forEach(w => w.unmount()); wrappers = []; vi.useRealTimers(); });

describe("allocation history repeated provider", () => {
  it("keeps two sends to one provider as independent attempt rows with their own actual paths", () => {
    const outer = path([{ group: "alloc", member: member("provider", "a") }]);
    const nested = path([
      { group: "alloc", member: member("group", "share") },
      { group: "share", member: member("provider", "a") },
    ]);
    const bound = request({ allocation: observation({
      attempts: [record(1, "allocation", outer), record(2, "allocation", nested)],
      waits: [wait(1, "upstream_429", "0"), wait(2, "capacity", "1250")],
    }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1), attemptWire(2)]), document: namedDoc() } }));
    const rows = w.findAll('section[aria-label="全部尝试"] ol > li');
    expect(rows).toHaveLength(2);
    expect(rows[0]!.text()).toContain("a / deepseek");
    expect(rows[1]!.text()).toContain("a / deepseek");
    // Two real sends to one provider stay separate: each row carries the actual
    // path Core recorded for that attempt, not one rebuilt path for the request.
    expect(w.get('[data-attempt-allocation="1"]').text()).toBe("本次路径：alloc（当前名称：分配组） › 提供商 a（来源：名单第 1 项 · alloc（当前名称：分配组） › 成员第 1 项）");
    expect(w.get('[data-attempt-allocation="2"]').text()).toBe("本次路径：alloc（当前名称：分配组） › 成员组 share（当前名称：共享组） › 提供商 a（来源：名单第 1 项 · alloc（当前名称：分配组） › 成员第 1 项）");
    // Wait buckets stay separate by attempt and kind; a known zero stays 0 ms.
    expect(rows[0]!.text()).toContain("上游 429 等待 0 ms");
    expect(rows[1]!.text()).toContain("本地容量等待 1.3 秒");
    expect(w.get("[data-wait-total-capacity]").text()).toBe("已结算等待小计（本地容量）：1.3 秒（容量等待单独记账，不并入 429 的 60 秒）");
    expect(w.get("[data-wait-total-429]").text()).toBe("已结算等待小计（上游 429）：0 ms（同一逻辑请求累计上限 60 秒）");
    // Attempt metadata is not a real-send count; each row carries its own dispatch fact.
    expect(w.get('[data-attempt-send="1"]').text()).toBe("真实发送：已发送");
    expect(w.text()).toContain("尝试编号不是真实发送次数");
    // The historical route budget is not reconstructed from today's config.
    expect(w.get("[data-budget-note]").text()).toContain("历史记录不保存当时的路由 N");
  });

  it("does not sum int64 wait durations through an unsafe number", () => {
    const bound = request({ allocation: observation({ waits: [wait(1, "upstream_429", "9007199254740992")] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]) } }));
    expect(w.get("[data-wait-total-429]").text()).toBe("已结算等待小计（上游 429）：9007199254740992 ms（同一逻辑请求累计上限 60 秒）");
  });
});

describe("allocation history unknown is not zero", () => {
  it("keeps unknown wait durations, absent buckets and unknown usage explicitly unknown", () => {
    const bound = request({ allocation: observation({
      state: "waiting_capacity",
      attempts: [record(1, "allocation", path([{ group: "alloc", member: member("provider", "a") }]))],
      waits: [wait(1, "capacity", null)],
    }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1, { prompt_tokens: null, usage_state: "missing", dispatch_started: null })]) } }));
    expect(w.get("[data-allocation-state]").text()).toContain("本地容量等待");
    expect(w.get("[data-wait-total-capacity]").text()).toBe("已结算等待小计（本地容量）：未知（至少一次等待时长未记录；容量等待单独记账，不并入 429 的 60 秒）");
    expect(w.get("[data-wait-current-unknown]").text()).toContain("当前本地容量等待区间尚未结算，耗时未知");
    expect(w.text()).toContain("输入 未知 / 缓存 0 / 输出 1");
    expect(w.get('[data-attempt-send="1"]').text()).toBe("真实发送：未知（派发未记录）");
    expect(w.find("[data-wait-total-429]").exists()).toBe(false);
  });

  it("labels closed wait subtotals and never folds the open wait interval into a zero", () => {
    const capacity = request({ allocation: observation({ state: "waiting_capacity", waits: [wait(1, "capacity", "0")] }) });
    const capacityView = mounted(mount(RequestDecision, { props: { detail: detail(capacity, [attemptWire(1)]) } }));
    // A recorded closed interval of exactly 0 stays 0, but it is only the
    // settled subtotal: the open interval is not closed and its duration is unknown.
    expect(capacityView.get("[data-wait-total-capacity]").text()).toBe("已结算等待小计（本地容量）：0 ms（容量等待单独记账，不并入 429 的 60 秒）");
    expect(capacityView.get("[data-wait-current-unknown]").text()).toContain("当前本地容量等待区间尚未结算，耗时未知");
    expect(capacityView.text()).not.toContain("本地容量等待合计");
    const upstream = request({ allocation: observation({
      state: "waiting_429",
      waits: [wait(1, "upstream_429", "0"), wait(1, "capacity", "4000")],
    }) });
    const upstreamView = mounted(mount(RequestDecision, { props: { detail: detail(upstream, [attemptWire(1)]) } }));
    expect(upstreamView.get("[data-wait-total-429]").text()).toBe("已结算等待小计（上游 429）：0 ms（同一逻辑请求累计上限 60 秒）");
    expect(upstreamView.get("[data-wait-total-capacity]").text()).toBe("已结算等待小计（本地容量）：4 秒（容量等待单独记账，不并入 429 的 60 秒）");
    expect(upstreamView.get("[data-wait-current-unknown]").text()).toContain("当前上游 429 等待区间尚未结算，耗时未知");
    expect(upstreamView.get("[data-wait-current-unknown]").text()).not.toContain("本地容量");
    // No open interval is claimed once the wait has been settled.
    const settled = request({ allocation: observation({ state: "bound", waits: [wait(1, "capacity", "0")] }) });
    expect(mounted(mount(RequestDecision, { props: { detail: detail(settled, [attemptWire(1)]) } })).find("[data-wait-current-unknown]").exists()).toBe(false);
  });

  it("treats a known empty wait list as no recorded interval instead of zero", () => {
    const bound = request({ allocation: observation({ state: "waiting_capacity", waits: [] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]) } }));
    expect(w.get("[data-wait-none]").text()).toBe("还没有已结算的等待区间（当前等待区间未关闭，不计入小计；不按 0 处理）。");
    expect(w.find("[data-wait-total-capacity]").exists()).toBe(false);
    expect(w.find("[data-wait-total-429]").exists()).toBe(false);
    expect(w.get("[data-wait-current-unknown]").text()).toContain("当前本地容量等待区间尚未结算，耗时未知");
    // A settled row with no closed interval keeps the original "nothing
    // recorded" wording; only the waiting state has an open interval.
    const settled = request({ allocation: observation({ waits: [] }) });
    const settledView = mounted(mount(RequestDecision, { props: { detail: detail(settled, [attemptWire(1)]) } }));
    expect(settledView.get("[data-wait-none]").text()).toBe("没有已记录的等待区间（可能未发生，或记录已缺失；不按 0 处理）。");
    expect(settledView.find("[data-wait-current-unknown]").exists()).toBe(false);
  });

  it("marks an attempt that has no allocation metadata as unknown instead of guessing", () => {
    const bound = request({ allocation: observation({ attempts: [legacyRecord(1)] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1), attemptWire(2)]) } }));
    expect(w.get('[data-attempt-allocation="1"]').text()).toBe("本次路径：旧路径（该次发送没有分配绑定）");
    expect(w.get('[data-attempt-allocation="2"]').text()).toBe("本次路径：该次尝试没有分配元数据（不推断）");
  });

  it("keeps an unsent attempt row as metadata and never counts it as a real send", () => {
    const bound = request({ allocation: observation() });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1, { dispatch_started: false })]) } }));
    expect(w.get('[data-attempt-send="1"]').text()).toBe("真实发送：未发送（仅有元数据，不计真实发送次数）");
    expect(w.get('section[aria-label="全部尝试"] ol > li').text()).toContain("a / deepseek");
    expect(w.text()).not.toContain("真实发送 1 次");
  });
});

describe("allocation history pending success", () => {
  it("keeps the old confirmed member while the new success waits for the Core barrier", () => {
    const bound = request({ allocation: observation({
      state: "finalize_pending", reason: "http_failover",
      path: path([{ group: "alloc", member: member("provider", "a") }]),
      attempts: [legacyRecord(1)],
    }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1, { provider: "b" })]), document: namedDoc() } }));
    expect(w.get("[data-allocation-state]").text()).toContain("成功换员待确认");
    expect(w.get("[data-confirmed-path]").text()).toBe("待确认：以下仍是上次确认的绑定，成功换员尚未由 Core 确认 · alloc（当前名称：分配组） › 提供商 a");
    expect(w.get('[data-attempt-allocation="1"]').text()).toContain("旧路径");
    expect(w.text()).not.toContain("已换员成功");
  });

  it("keeps a recorded rule source even after that rule's current condition changed", () => {
    const before: SourceStep[] = [routeStep(), { kind: "group", id: "day", index: 0 }, { kind: "rule", id: "r1", index: 0 }, { kind: "group", id: "alloc", index: 0 }, { kind: "member", index: 0 }];
    const bound = request({ allocation: observation({ attempts: [record(1, "allocation", path([{ group: "alloc", member: member("provider", "a") }], before))] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: ruleDoc("night") } }));
    const source = w.get('[data-attempt-allocation="1"]').text();
    expect(source).toContain("名单第 1 项");
    expect(source).toContain("day（当前名称：白天组）");
    expect(source).toContain("r1");
    // The rule's "if" is today's night schedule; only the recorded id is real.
    expect(source).not.toContain("如果");
    expect(source).not.toContain("夜间");
    expect(source).not.toContain("高峰");
  });
});
describe("allocation history accepted switch and legacy scope", () => {
  it("shows the accepted confirmed path separately from the earlier actual attempt path", () => {
    const before = path([{ group: "alloc", member: member("provider", "a") }]);
    const after = path([{ group: "alloc", member: member("provider", "b") }]);
    const bound = request({ allocation: observation({
      state: "bound", reason: "http_failover", path: after, attempts: [record(1, "allocation", before)],
    }) });
    const raw: Record<string, unknown> = configFixture();
    raw.groups = [{ id: "alloc", name: "分配组", kind: "allocation", mode: "sequential", members: [{ provider: "a" }, { provider: "b" }] }];
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1, { provider: "a" }), attemptWire(2, { provider: "b" })]), document: decodeConfig(raw) } }));
    // The request-level confirmed path is the post-barrier member; the first
    // attempt keeps the path it actually used. Neither is rebuilt from config.
    expect(w.get("[data-confirmed-path]").text()).toBe("alloc（当前名称：分配组） › 提供商 b");
    expect(w.get('[data-attempt-allocation="1"]').text()).toBe("本次路径：alloc（当前名称：分配组） › 提供商 a（来源：名单第 1 项 · alloc（当前名称：分配组） › 成员第 1 项）");
    expect(w.get('[data-attempt-allocation="2"]').text()).toBe("本次路径：该次尝试没有分配元数据（不推断）");
    expect(w.get("[data-allocation-state]").text()).toBe("已绑定直接成员");
  });

  it("renders a legacy-scope observation without inventing a binding or a path", () => {
    const bound = request({ allocation: observation({ state: "unassigned", scope: "legacy", path: null, attempts: [legacyRecord(1)] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: namedDoc() } }));
    expect(w.get("[data-allocation-state]").text()).toBe("尚未分配");
    expect(w.get("[data-confirmed-path]").text()).toBe("无有效分配绑定");
    expect(w.find("[data-path-node]").exists()).toBe(false);
    expect(w.get('[data-attempt-allocation="1"]').text()).toBe("本次路径：旧路径（该次发送没有分配绑定）");
    expect(w.get("[data-allocation-version]").text()).toBe("Core 记录版本 5 · 生成 9");
  });
});

describe("allocation history barriers and inference", () => {
  it("does not treat a completed HTTP 200 attempt as a confirmed member switch", () => {
    const bound = request({ allocation: observation({
      state: "finalize_pending", reason: "http_failover",
      path: path([{ group: "alloc", member: member("provider", "a") }]),
    }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1, { status: "completed", upstream_status: 200 })]) } }));
    expect(w.get("[data-confirmed-path]").text()).toContain("成功换员尚未由 Core 确认");
    expect(w.text()).not.toContain("换员成功");
  });

  it("shows an unconfirmed allocation path as absent and never prints an inferred mode", () => {
    const bound = request({ allocation: observation({ state: "waiting_capacity", path: null, attempts: [] }) });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, []), document: namedDoc() } }));
    expect(w.get("[data-confirmed-path]").text()).toBe("无有效分配绑定");
    expect(w.find('[data-path-node="0"]').exists()).toBe(false);
    expect(w.text()).not.toContain("顺序分配");
    expect(w.text()).not.toContain("均衡分配");
  });

  it("keeps the raw session hash and any saved key out of the rendered detail", () => {
    const bound = request({ allocation: observation() });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: namedDoc() } }));
    expect(w.text()).not.toContain(bound.session_hash);
    // The loaded document still carries saved credential metadata and env names.
    expect(w.text()).not.toContain("CORE_KEY");
    expect(w.text()).not.toContain("1234");
  });
});

describe("allocation history invalidated and legacy", () => {
  it("names the recorded invalidation reason without inferring it from the current config", () => {
    const bound = request({ allocation: observation({ state: "invalidated", reason: "target_removed" }) });
    // The frozen document no longer contains the historical group at all.
    const raw: Record<string, unknown> = configFixture();
    raw.groups = [];
    const doc = decodeConfig(raw);
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: doc } }));
    expect(w.get("[data-allocation-state]").text()).toBe("已失效 / 目标已删除");
    expect(w.get('[data-path-node="0"]').text()).toBe("alloc（当前配置中不存在） › 提供商 a");
  });

  it("keeps the old detail view when no allocation was recorded", () => {
    const w = mounted(mount(RequestDecision, { props: { detail: detail(request(), [attemptWire(1)]) } }));
    expect(w.find("[data-allocation]").exists()).toBe(false);
    expect(w.find('section[aria-label="分配路径"]').exists()).toBe(false);
    expect(w.get('section[aria-label="全部尝试"] ol > li').text()).toContain("a / deepseek");
    expect(w.text()).toContain("每次尝试都是向 AI 服务发出的一次调用");
  });
});

const metric = (value: number | null, availability: UsageMetric["availability"] = value === null ? "unknown" : "available"): UsageMetric =>
  ({ value, known_samples: value === null ? 0 : 2, candidate_samples: 2, unknown_samples: value === null ? 2 : 0, availability });
const metrics = (): UsageMetrics => ({
  logical_requests: metric(1), completed: metric(1), failed: metric(0), cancelled: metric(0), interrupted: metric(0), inflight: metric(0),
  retry_succeeded: metric(1), retry_unknown: metric(0), dispatch_confirmed: metric(1), dispatch_false: metric(0), dispatch_unknown: metric(0),
  dispatch_coverage: metric(1), attempt_failed: metric(0), attempt_cancelled: metric(0), attempt_interrupted: metric(0),
  input: metric(1), output: metric(1), cached: metric(0), known_tokens: metric(2), input_output_coverage: metric(1), cache_rate: metric(0),
  logical_elapsed: metric(60_000), attempt_ttft: metric(10), throughput: metric(0.1),
});
const usageRow = (row: RoutingRequest): UsageRequestRow => ({
  request: row,
  matching_units: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek", dispatch_started: true, evidence_source: "observed" }],
  metrics: metrics(), logical_elapsed_ms: 60_000, logical_elapsed_availability: "available",
});
const snapshotWith = (rows: RoutingRequest[]): Snapshot => ({ ...hotSnapshotFixture(), recent_requests: rows });

describe("allocation history provider and group identity", () => {
  it("marks a recorded provider absent from the loaded config without dropping its historical id", () => {
    const bound = request({ allocation: observation() });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: deletedProviderDoc() } }));
    expect(w.get("[data-confirmed-path]").text()).toBe("alloc（当前名称：分配组） › 提供商 a（当前配置中不存在）");
    expect(w.get("[data-path-node]").text()).toContain("提供商 a");
    // The recorded member is not rewritten to today's only member b.
    expect(w.get("[data-path-node]").text()).not.toContain("提供商 b");
    expect(w.get("[data-attempt-allocation]").text()).toBe("本次路径：该次尝试没有分配元数据（不推断）");
  });

  it("does not call a present provider missing when its display name equals its id", () => {
    const bound = request({ allocation: observation() });
    const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document: sameIdNameDoc() } }));
    expect(w.get("[data-confirmed-path]").text()).toBe("alloc（当前名称：分配组） › 提供商 a");
    expect(w.get("[data-confirmed-path]").text()).not.toContain("当前配置中不存在");
    expect(w.get("[data-confirmed-path]").text()).not.toContain("当前名称：a");
  });

  it("keeps an unloaded document as unknown instead of asserting the provider is missing", () => {
    const bound = request({ allocation: observation() });
    for (const document of [undefined, null]) {
      const w = mounted(mount(RequestDecision, { props: { detail: detail(bound, [attemptWire(1)]), document } }));
      expect(w.get("[data-confirmed-path]").text()).toBe("alloc › 提供商 a");
      expect(w.get("[data-confirmed-path]").text()).not.toContain("当前配置中不存在");
      expect(w.get("[data-confirmed-path]").text()).not.toContain("当前名称");
    }
  });

  it("marks the absent provider in the list but keeps its recorded identity", async () => {
    const bound = request({ allocation: observation() });
    const onlyB = { ...hotSnapshotFixture(), providers: [currentProvider("b", "B")], recent_requests: [bound] };
    const w = mounted(mount(Requests, { props: { snapshot: onlyB } }));
    await w.get("[data-request]").trigger("click");
    expect(w.get("[data-allocation-detail]").text()).toContain("已确认路径：alloc › 提供商 a（当前配置中不存在）");
    expect(w.get("[data-allocation-detail]").text()).not.toContain("提供商 b");
    const sameName = { ...hotSnapshotFixture(), providers: [currentProvider("a", "a"), currentProvider("b", "B")], recent_requests: [bound] };
    const named = mounted(mount(Requests, { props: { snapshot: sameName } }));
    await named.get("[data-request]").trigger("click");
    expect(named.get("[data-allocation-detail]").text()).toContain("已确认路径：alloc › 提供商 a");
    expect(named.get("[data-allocation-detail]").text()).not.toContain("当前配置中不存在");
  });
});

describe("allocation history Requests page", () => {
  it("keeps plain legacy rows free of allocation badges and the known empty state intact", () => {
    const w = mounted(mount(Requests, { props: { snapshot: snapshotWith([]) } }));
    expect(w.text()).toContain("当前快照没有请求记录。");
    const legacy = mounted(mount(Requests, { props: { snapshot: snapshotWith([request()]) } }));
    expect(legacy.find("[data-allocation-state]").exists()).toBe(false);
    expect(legacy.get("[data-request]").attributes("tabindex")).toBe("0");
    expect(legacy.get("[data-request]").attributes("aria-expanded")).toBe("false");
    expect(legacy.find("[data-detail]").exists()).toBe(false);
    expect(legacy.find("[data-allocation-detail]").exists()).toBe(false);
  });

  it("labels the allocation state on the row and in the row detail while keeping keyboard access", async () => {
    const bound = request({ allocation: observation() });
    const pending = request({ ...requestFixture(2), allocation: observation({ state: "finalize_pending", reason: "http_failover" }) });
    const w = mounted(mount(Requests, { props: { snapshot: snapshotWith([bound, pending, requestFixture(3)]) } }));
    expect(w.findAll("[data-allocation-state]")).toHaveLength(2);
    expect(w.get('[data-allocation-state="finalize_pending"]').text()).toBe("成功换员待确认");
    expect(w.findAll("[data-request]")).toHaveLength(3);
    const row = w.findAll("[data-request]")[0]!;
    await row.trigger("click");
    expect(w.get("[data-detail]").text()).toContain("分配：已绑定直接成员");
    // The snapshot page carries no config document, so stable recorded ids and
    // snapshot provider names stand in, marked as a current name.
    expect(w.get("[data-allocation-detail]").text()).toContain("已确认路径：alloc › 提供商 a（当前名称：A）");
    await row.trigger("keydown.enter");
    expect(row.attributes("aria-expanded")).toBe("false");
    await row.trigger("keydown.enter");
    expect(row.attributes("aria-expanded")).toBe("true");
    // The pending row keeps the last confirmed member instead of the new one.
    const pendingRow = w.findAll("[data-request]")[1]!;
    await pendingRow.trigger("click");
    expect(w.get("[data-allocation-detail]").text()).toContain("待确认：以下仍是上次确认的绑定");
    expect(w.get("[data-allocation-detail]").text()).toContain("成功换员尚未由 Core 确认");
  });

  it("keeps both wait kinds visible and separate on a waiting row without recomputing totals", async () => {
    const waiting = request({ allocation: observation({
      state: "waiting_429",
      waits: [wait(1, "capacity", null), wait(1, "upstream_429", "0"), wait(2, "upstream_429", "2500")],
    }) });
    const w = mounted(mount(Requests, { props: { snapshot: snapshotWith([waiting]) } }));
    expect(w.get("[data-allocation-state]").text()).toBe("上游 429 等待");
    await w.get("[data-request]").trigger("click");
    expect(w.get("[data-allocation-waits]").text()).toBe("；等待：本地容量等待 1 次；上游 429 等待 2 次（时长与合计见请求详情，两类不合并）");
    expect(w.get("[data-allocation-detail]").text()).not.toContain("秒");
  });

  it("shows the state in the usage row without adding a new query", () => {
    const invalidated = request({ allocation: observation({ state: "invalidated", reason: "target_removed" }) });
    const w = mounted(mount(Requests, { props: { snapshot: snapshotWith([]), usageRows: [usageRow(invalidated)], usageExpanded: invalidated.request_id } }));
    expect(w.get("[data-usage-row]").text()).toContain("分配：已失效（目标已删除）");
    expect(w.get("[data-usage-row]").text()).toContain("deepseek → A");
  });

  it("never lets a late detail overwrite the newly selected history row", async () => {
    const first = request({ allocation: observation() });
    const second = request({ ...requestFixture(2), allocation: observation({ state: "invalidated", reason: "target_removed" }) });
    const page = {
      server_epoch: hotSnapshotFixture().server_epoch, as_of: "2026-10-07T08:00:00Z", items: [first, second], next_cursor: null,
      coverage: { configured_retention_days: 14, terminal_cap: 50_000, live: true },
    };
    const body = (row: RoutingRequest) => ({ request: row, decision: decided(), attempts: [attemptWire(1)], skips: [], attempt_usage: null, dispatch_started: true });
    let release!: (response: Response) => void;
    const fetch: FetchLike = async url => {
      if (url.endsWith("/api/v3/history/requests/query")) return new Response(JSON.stringify(page));
      if (url.endsWith(`/api/v3/history/requests/${first.request_id}`)) return new Promise<Response>(resolve => { release = resolve; });
      return new Response(JSON.stringify(body(second)));
    };
    const w = mounted(mount(HistoryRequests, { props: { snapshot: snapshotWith([]), connected: true, fetch } }));
    await flushPromises();
    const rows = w.findAll("[data-request]");
    expect(rows).toHaveLength(2);
    await rows[0]!.trigger("click");
    await flushPromises();
    await rows[1]!.trigger("click");
    await flushPromises();
    expect(w.get("[data-request-decision]").text()).toContain("已失效 / 目标已删除");
    release(new Response(JSON.stringify(body(first))));
    await flushPromises();
    expect(w.get("[data-request-decision]").text()).toContain("已失效 / 目标已删除");
    expect(w.get("[data-request-decision]").text()).not.toContain("已绑定直接成员");
  });
});

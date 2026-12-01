// @vitest-environment jsdom
// T32: the allocation tree is a bounded read-only projection of the frozen C5
// preview/observation. It never re-ranks members, flattens internal backups,
// turns unknown loads into zero, or presents draft preview state as a binding.
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import AllocationTree from "../../src/components/routing/AllocationTree.vue";
import ActualOrder from "../../src/components/routing/ActualOrder.vue";
import type { AllocationObservation, AllocationPathWire, AllocationPreview } from "../../src/control/allocation";
import { decodeAllocationObservation, decodeAllocationPreview, decodeRoutingPreview, type RoutingPreviewResult } from "../../src/control/routing-decode";
import type { ConditionTrace } from "../../src/control/condition";
import type { SourceStep } from "../../src/control/routing-decode";
import { decodeConfig, type ConfigDocument } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";

const wrappers: { unmount(): void }[] = [];
afterEach(() => wrappers.splice(0).forEach(w => w.unmount()));
const schedule = { id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] } };

function document(): ConfigDocument {
  const wire = configFixture();
  wire.links[0]!.model = "small";
  wire.links[0]!.route = [{ provider: "a" }];
  wire.schedules = [structuredClone(schedule)];
  wire.groups = [
    { id: "root", name: "外层名单", kind: "allocation", mode: "balanced", members: [{ group: "branch" }, { group: "old" }] },
    { id: "branch", name: "分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "b" } },
    { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] },
    { id: "pool", name: "池组", kind: "allocation", mode: "balanced", members: [{ provider: "a" }, { provider: "b" }] },
  ];
  Object.assign(wire.providers[0]!, { name: "提供商 A" });
  Object.assign(wire.providers[1]!, { name: "提供商 B" });
  return decodeConfig(wire);
}
const routeStep = (index = 0): SourceStep => ({ kind: "route", index });
const trace = (matched = true): ConditionTrace => ({
  path: "schedule", kind: "all", matched,
  children: [{ path: "schedule/0", kind: "weekday", matched }],
});
function tree() {
  const rootSource = [routeStep()];
  return {
    items: [{
      key: "route[0]", kind: "allocation" as const, group_id: "root", mode: "balanced" as const,
      card: { group: "root" }, source: rootSource, conditions: [],
      children: [
        {
          key: "route[0]/member[0]", kind: "rules" as const, group_id: "branch",
          card: { group: "branch" },
          source: [routeStep(), { kind: "group" as const, id: "branch", index: 0 }, { kind: "member" as const, index: 0 }],
          conditions: [{ rule_id: "r1", schedule_id: "peak", state: "matched" as const, trace: trace() }],
          children: [{
            key: "route[0]/member[0]/rule[0]", kind: "provider" as const, card: { provider: "a" },
            source: [routeStep(), { kind: "group" as const, id: "branch", index: 0 }, { kind: "member" as const, index: 0 }, { kind: "rule" as const, id: "r1", index: 0 }],
            conditions: [], children: [],
          }],
        },
        {
          // The inner failover keeps both declared members nested; a preview
          // must not flatten them into the outer balanced pool.
          key: "route[0]/member[1]", kind: "failover" as const, group_id: "old",
          card: { group: "old" },
          source: [routeStep(), { kind: "group" as const, id: "old", index: 1 }, { kind: "member" as const, index: 0 }],
          conditions: [],
          children: [
            { key: "route[0]/member[1]/entry[0]", kind: "provider" as const, card: { provider: "a" }, source: [routeStep(), { kind: "group" as const, id: "old", index: 1 }, { kind: "member" as const, index: 0 }], conditions: [], children: [] },
            { key: "route[0]/member[1]/backup[1]", kind: "provider" as const, card: { provider: "b" }, source: [routeStep(), { kind: "group" as const, id: "old", index: 1 }, { kind: "member" as const, index: 1 }], conditions: [], children: [] },
          ],
        },
      ],
    }],
    evaluated_at: "2026-11-12T10:00:00Z",
    has_allocation: true,
    errors: [],
  };
}
// Producer-shaped top items: a provider leaf keeps its route occurrence key,
// while a group card appends the group step exactly as routepolicy's
// executionKey does. These fixtures keep top-level keys/cards matched the way
// the native Core wire emits them instead of inventing a shorthand.
function topProvider(index: number, provider: string) {
  return {
    key: `route[${index}]`, kind: "provider" as const, card: { provider },
    source: [routeStep(index)], conditions: [], children: [],
  };
}
function topGroup(index: number, id: string, members: string[]) {
  const source = [routeStep(index), { kind: "group" as const, id, index: 0 }];
  const key = `route[${index}]/group:${id}`;
  return {
    key, kind: "allocation" as const, group_id: id, mode: "balanced" as const, card: { group: id }, source, conditions: [],
    children: members.map((provider, member) => ({
      key: `${key}/member[${member}]`, kind: "provider" as const, card: { provider },
      source: [...source, { kind: "member" as const, index: member }], conditions: [], children: [],
    })),
  };
}
const routeTree = (items: unknown[]) => ({ items, evaluated_at: "2026-11-12T10:00:00Z", has_allocation: true, errors: [] });
function rawPreview(patch: Record<string, unknown> = {}): Record<string, unknown> {
  return { state: "complete", as_of: "2026-11-12T10:00:00Z", tree: tree(), loads: [], decisions: [], pin: null, ...patch };
}
const preview = (patch: Record<string, unknown> = {}): AllocationPreview => decodeAllocationPreview(rawPreview(patch));
const allocationPath = (member: "provider" | "group" = "provider", extra = false): AllocationPathWire => ({
  source: [routeStep()],
  nodes: [
    { node_key: "route[0]/member[1]", group_id: "root", member: { kind: member, id: member === "provider" ? "a" : "old" }, rule_epoch: "3", binding_revision: "7" },
    ...(extra ? [{ node_key: "route[0]/member[1]/entry[0]", group_id: "old", member: { kind: "provider" as const, id: "a" }, rule_epoch: "3", binding_revision: "9" }] : []),
  ],
});
function observation(patch: Record<string, unknown> = {}): AllocationObservation {
  return decodeAllocationObservation({
    state: "bound", scope: "allocation", reason: "initial", path: allocationPath(), attempts: [], waits: [], revision: "5", generation: "9", ...patch,
  });
}
interface TreeProps { preview?: AllocationPreview; observation?: AllocationObservation; doc?: ConfigDocument }
function mountTree(props: TreeProps) {
  const w = mount(AllocationTree, { props: { doc: document(), ...props } });
  wrappers.push(w);
  return w;
}

describe("allocation tree preview", () => {
  it("renders nested boundaries, modes, direct members and declared inner backups", () => {
    const w = mountTree({ preview: preview() });
    const root = w.get('[data-at-node="route[0]"]');
    expect(root.attributes("data-kind")).toBe("allocation");
    expect(root.attributes("data-mode")).toBe("balanced");
    expect(root.get(".at-kind").text()).toContain("分配组 · 均衡分配");
    // Nested, not one flat provider list: the inner failover keeps its own
    // boundary and its declared members hang under it.
    const inner = w.get('[data-at-node="route[0]/member[1]"]');
    expect(inner.attributes("data-kind")).toBe("failover");
    expect(inner.get(".at-kind").text()).toContain("故障转移组");
    expect(w.findAll("li[data-at-node]").map(n => n.attributes("data-at-node"))).toEqual([
      "route[0]", "route[0]/member[0]", "route[0]/member[0]/rule[0]", "route[0]/member[1]",
      "route[0]/member[1]/entry[0]", "route[0]/member[1]/backup[1]",
    ]);
    expect(w.get('[data-at-node="route[0]/member[0]"]').attributes("data-depth")).toBe("1");
    expect(w.get('[data-at-node="route[0]/member[1]/backup[1]"]').attributes("data-depth")).toBe("2");
    expect(w.get('[data-at-node="route[0]/member[1]/backup[1]"]').attributes("data-parent")).toBe("route[0]/member[1]");
    expect(w.text()).toContain("分支");
    expect(w.text()).toContain("旧组");
    expect(w.get('[data-at-node="route[0]/member[1]/backup[1]"]').text()).toContain("后备路径");
  });

  it("shows conditions, source, entry and load reference without recomputing the ranking", () => {
    const w = mountTree({
      preview: preview({
        decisions: [
          { node_key: "route", member_key: "route[0]", comparison: "ordered" },
          { node_key: "route[0]", member_key: "route[0]/member[1]", comparison: "count" },
          { node_key: "route[0]/member[1]", member_key: "route[0]/member[1]/entry[0]", comparison: "ordered" },
        ],
        loads: [
          { node_key: "route[0]/member[1]/backup[1]", known: true, provider: { concurrency: "2", effective: "1" }, model: { concurrency: null, effective: "0" } },
          { node_key: "route[0]/member[0]/rule[0]", known: true, provider: { concurrency: null, effective: "0" }, model: { concurrency: null, effective: "0" } },
        ],
      }),
    });
    const rules = w.get('[data-at-node="route[0]/member[0]"]');
    expect(rules.get("[data-condition]").get("summary").text()).toContain("条件判断");
    expect(rules.get("[data-condition]").text()).toContain("如果 高峰 · 命中");
    expect(rules.get("[data-condition]").attributes("data-condition-state")).toBe("matched");
    expect(rules.get(".at-src").text()).toContain("名单第 1 项");
    expect(rules.get(".at-src").text()).toContain("分支");
    // The reference entry is the Core decision, not a local re-rank.
    expect(rules.find("[data-entry]").exists()).toBe(false);
    expect(w.get('[data-at-node="route[0]/member[1]"]').find("[data-entry]").text()).toContain("参考当前入口");
    expect(w.get('[data-at-node="route[0]/member[1]/entry[0]"]').find("[data-entry]").text()).toContain("参考当前入口");
    expect(w.get('[data-at-node="route[0]/member[1]/backup[1]"] [data-backup]').text()).toContain("后备路径");
    // A non-chosen balanced member is not a declared backup path.
    expect(w.find('[data-at-node="route[0]/member[0]"] [data-backup]').exists()).toBe(false);
    expect(w.find('[data-at-node="route[0]/member[1]/entry[0]"] [data-backup]').exists()).toBe(false);
    // Loads stay at their own node: known zero is 0, a null denominator is not 0.
    const backup = w.get('[data-at-node="route[0]/member[1]/backup[1]"]');
    expect(backup.get("[data-load]").attributes("data-load-known")).toBe("true");
    expect(backup.get("[data-load]").text()).toContain("提供商：占用 1 / 上限 2");
    expect(backup.get("[data-load]").text()).toContain("模型：占用 0 / 未设并发上限");
    expect(w.get('[data-at-node="route[0]/member[0]/rule[0]"] [data-load]').text()).toContain("占用 0");
    // Count fallback applies only to this node; the root ordered decision and
    // the inner ordered failover never inherit it.
    expect(w.get('[data-at-node="route[0]"] [data-count-note]').text()).toContain("存在未设并发上限的入口，本节点本次按占用数量比较");
    expect(w.get('[data-at-node="route[0]"]').attributes("data-node-comparison")).toBe("count");
    expect(w.find('[data-at-node="route[0]/member[0]"] [data-count-note]').exists()).toBe(false);
    expect(w.find('[data-at-node="route[0]/member[1]"] [data-count-note]').exists()).toBe(false);
    expect(w.get('[data-at-node="route[0]/member[1]"]').attributes("data-node-comparison")).toBe("ordered");
  });

  it("shows sequential continuation as declared fallback, while balanced members are not backups", () => {
    const sequential = decodeAllocationPreview(rawPreview({
      tree: {
        items: [{ ...(tree().items[0] as object), kind: "allocation", mode: "sequential" }],
        evaluated_at: "2026-11-12T10:00:00Z", has_allocation: true, errors: [],
      },
      decisions: [
        { node_key: "route[0]", member_key: "route[0]/member[0]", comparison: "ordered" },
        { node_key: "route[0]/member[0]", member_key: "route[0]/member[0]/rule[0]", comparison: "bound" },
      ],
    }));
    const w = mountTree({ preview: sequential });
    const root = w.get('[data-at-node="route[0]"]');
    expect(root.attributes("data-mode")).toBe("sequential");
    expect(root.get(".at-kind").text()).toContain("顺序分配");
    expect(w.get('[data-at-node="route[0]/member[0]"]').find("[data-entry]").text()).toBe("参考当前入口");
    expect(w.get('[data-at-node="route[0]/member[1]"] [data-backup]').text()).toBe("后备路径");
    // The balanced fixture's direct members stay non-backups.
    const balanced = mountTree({ preview: preview() });
    expect(balanced.find('[data-at-node="route[0]/member[0]"] [data-backup]').exists()).toBe(false);
    expect(balanced.find('[data-at-node="route[0]/member[1]"] [data-backup]').exists()).toBe(false);
  });

  it("keeps unknown observations unknown and never fills a denominator or zero", () => {
    const w = mountTree({
      preview: preview({
        loads: [
          { node_key: "route[0]", known: false, provider: { concurrency: null, effective: null }, model: { concurrency: null, effective: null } },
          { node_key: "route[0]/member[1]/entry[0]", known: true, provider: { concurrency: "3", effective: "0" }, model: { concurrency: null, effective: null } },
        ],
      }),
    });
    expect(w.get('[data-at-node="route[0]"] [data-load]').attributes("data-load-known")).toBe("false");
    expect(w.get('[data-at-node="route[0]"] [data-load]').text()).toBe("负载未知（观察不可用），不当作 0");
    expect(w.get('[data-at-node="route[0]/member[1]/entry[0]"] [data-load]').text()).toContain("占用 0");
    expect(w.get('[data-at-node="route[0]/member[1]/entry[0]"] [data-load]').text()).toContain("模型：占用 未知 / 未设并发上限");
  });

  it("keeps the observation time and calls itself a reference, not a booking", () => {
    const w = mountTree({ preview: preview() });
    expect(w.get("[data-allocation-asof]").text()).toContain("观察时点");
    expect(w.get("[data-allocation-asof]").text()).toContain("2026");
    expect(w.get("[data-allocation-note]").text()).toContain("只读预览参考");
    expect(w.get("[data-allocation-note]").text()).toContain("不保证下一个请求仍选同一项");
    expect(w.text()).not.toContain("已绑定");
  });

  it("does not fabricate a tree for truncated or unavailable previews", () => {
    const truncated = mountTree({ preview: preview({ state: "truncated", tree: null }) });
    expect(truncated.get("[data-allocation-truncated]").text()).toContain("已截断");
    expect(truncated.findAll("li[data-at-node]")).toHaveLength(0);
    expect(truncated.get("[data-allocation-asof]").text()).toContain("观察时点");
    expect(truncated.get("[data-allocation-note]").text()).toContain("不保证");
    const unavailable = mountTree({ preview: preview({ state: "unavailable", tree: null, decisions: [] }) });
    expect(unavailable.get("[data-allocation-unavailable]").text()).toContain("没有参考胜者");
    expect(unavailable.get("[data-allocation-unavailable]").text()).toContain("不可用");
    expect(unavailable.findAll("li[data-at-node]")).toHaveLength(0);
    expect(unavailable.text()).not.toContain("参考当前入口");
  });

  it("shows the explicit preview pin without turning it into a binding", () => {
    const w = mountTree({ preview: preview({ pin: { provider: "a", pinned_at: "2026-11-12T09:00:00Z", expires_at: null } }) });
    expect(w.get("[data-allocation-pin]").text()).toBe("置顶参考：提供商 A（预览，不是绑定）");
    expect(w.findAll("li[data-at-node]")).toHaveLength(6);
    expect(w.text()).not.toContain("已绑定");
  });

  it("shows a Core route-level decision on the exact top occurrence, not by first item or provider", () => {
    const w = mountTree({
      preview: preview({
        tree: routeTree([topProvider(0, "a"), topProvider(1, "b")]),
        decisions: [{ node_key: "route", member_key: "route[1]", comparison: "ordered" }],
      }),
    });
    const chosen = w.get('[data-at-node="route[1]"]');
    expect(chosen.attributes("data-route-entry")).toBe("");
    expect(chosen.find("[data-entry]").text()).toContain("参考当前入口");
    expect(chosen.get(".at-src").text()).toContain("名单第 2 项");
    const first = w.get('[data-at-node="route[0]"]');
    expect(first.attributes("data-route-entry")).toBeUndefined();
    expect(first.find("[data-entry]").exists()).toBe(false);
    const line = w.get("[data-route-decision]");
    expect(line.attributes("data-route-comparison")).toBe("ordered");
    expect(line.text()).toContain("路线层");
    expect(line.text()).toContain("提供商 B");
    // The Core decision is visible, but a preview cannot claim a binding.
    expect(w.text()).not.toContain("已绑定");
  });

  it("associates a route decision with a top group occurrence and keeps its own nested entry", () => {
    const w = mountTree({
      preview: preview({
        tree: routeTree([topProvider(0, "a"), topGroup(1, "pool", ["a", "b"]), topProvider(2, "b")]),
        decisions: [
          { node_key: "route", member_key: "route[1]/group:pool", comparison: "ordered" },
          { node_key: "route[1]/group:pool", member_key: "route[1]/group:pool/member[1]", comparison: "ratio" },
        ],
      }),
    });
    const group = w.get('[data-at-node="route[1]/group:pool"]');
    expect(group.attributes("data-kind")).toBe("allocation");
    expect(group.attributes("data-route-entry")).toBe("");
    expect(group.find("[data-entry]").text()).toContain("参考当前入口");
    expect(group.get(".at-src").text()).toContain("名单第 2 项");
    expect(group.get(".at-src").text()).toContain("池组");
    // The group keeps its own Core comparison; the route decision does not
    // replace it or leak to the top row.
    expect(group.attributes("data-node-comparison")).toBe("ratio");
    expect(w.find('[data-at-node="route[1]/group:pool"] [data-count-note]').exists()).toBe(false);
    // The group's own Core decision still marks its nested member, unchanged.
    expect(w.get('[data-at-node="route[1]/group:pool/member[1]"]').find("[data-entry]").text()).toContain("参考当前入口");
    expect(w.get('[data-at-node="route[1]/group:pool/member[0]"]').find("[data-entry]").exists()).toBe(false);
    expect(w.get("[data-route-decision]").text()).toContain("池组");
    // A repeated provider card at another route occurrence is not promoted.
    expect(w.get('[data-at-node="route[0]"]').attributes("data-route-entry")).toBeUndefined();
    expect(w.get('[data-at-node="route[2]"]').attributes("data-route-entry")).toBeUndefined();
  });

  it("does not invent a route-level entry when Core published no route decision", () => {
    const w = mountTree({ preview: preview() });
    expect(w.find("[data-route-decision]").exists()).toBe(false);
    for (const row of w.findAll("li[data-at-node]")) {
      expect(row.attributes("data-route-entry")).toBeUndefined();
      expect(row.find("[data-entry]").exists()).toBe(false);
    }
  });

  it("marks the exact repeated-provider occurrence chosen by the route decision", () => {
    const w = mountTree({
      preview: preview({
        tree: routeTree([topProvider(0, "a"), topGroup(1, "pool", ["a", "b"]), topProvider(2, "b")]),
        decisions: [{ node_key: "route", member_key: "route[2]", comparison: "ordered" }],
      }),
    });
    const chosen = w.get('[data-at-node="route[2]"]');
    expect(chosen.attributes("data-route-entry")).toBe("");
    expect(chosen.find("[data-entry]").text()).toContain("参考当前入口");
    expect(chosen.get(".at-src").text()).toContain("名单第 3 项");
    // Provider b also occurs inside the group; neither that group nor its
    // nested member, nor the earlier provider a, inherits the route mark.
    expect(w.get('[data-at-node="route[0]"]').attributes("data-route-entry")).toBeUndefined();
    expect(w.get('[data-at-node="route[1]/group:pool"]').attributes("data-route-entry")).toBeUndefined();
    expect(w.get('[data-at-node="route[1]/group:pool/member[1]"]').find("[data-entry]").exists()).toBe(false);
    expect(w.get("[data-route-decision]").text()).toContain("提供商 B");
  });

  it("exposes the ordered tree to keyboard and screen readers with native disclosure", () => {
    const w = mountTree({ preview: preview() });
    expect(w.get("ol[data-at-rows]").attributes("aria-label")).toBe("分配边界、直接成员与后备");
    expect(w.get('[data-at-node="route[0]/member[0]"] [data-condition] summary').text()).toContain("条件判断");
  });

  it("tones an unknown entry muted, a known entry neutral and leaves a backup warning", () => {
    const unknown = mountTree({ preview: preview() });
    const unknownTag = unknown.get('[data-at-node="route[0]"] [data-entry-unknown]');
    expect(unknownTag.text()).toBe("参考当前入口未知");
    expect(unknownTag.attributes("data-tone")).toBe("muted");
    const known = mountTree({ preview: preview({
      decisions: [
        { node_key: "route", member_key: "route[0]", comparison: "ordered" },
        { node_key: "route[0]", member_key: "route[0]/member[1]", comparison: "count" },
        { node_key: "route[0]/member[1]", member_key: "route[0]/member[1]/entry[0]", comparison: "ordered" },
      ],
    }) });
    expect(known.get('[data-at-node="route[0]"] [data-entry]').attributes("data-tone")).toBe("neutral");
    expect(known.get('[data-at-node="route[0]/member[1]"] [data-entry]').attributes("data-tone")).toBe("neutral");
    expect(known.get('[data-at-node="route[0]"] > .at-head').find("[data-entry-unknown]").exists()).toBe(false);
    expect(known.get('[data-at-node="route[0]/member[1]/backup[1]"] [data-backup]').attributes("data-tone")).toBe("warning");
  });
});

describe("allocation confirmed observation", () => {
  it("shows a bound member, provider, both wait classes and true zero versus unknown elapsed", () => {
    const w = mountTree({ observation: observation({
      path: allocationPath("group", true),
      waits: [
        { attempt: 1, kind: "capacity", elapsed_ms: "0" },
        { attempt: 2, kind: "capacity", elapsed_ms: null },
        { attempt: 2, kind: "upstream_429", elapsed_ms: "1250" },
      ],
      attempts: [
        { number: 1, scope: "legacy", path: null },
        { number: 2, scope: "allocation", path: allocationPath("group", true) },
      ],
    }) });
    const box = w.get("[data-allocation-observation]");
    expect(box.attributes("data-observation-state")).toBe("bound");
    expect(box.attributes("data-observation-revision")).toBe("5");
    expect(box.attributes("data-observation-generation")).toBe("9");
    expect(box.text()).toContain("已绑定");
    expect(box.text()).toContain("提供商成员 提供商 A");
    expect(box.text()).toContain("组成员 旧组");
    expect(box.text()).toContain("第 1 次尝试 · 旧路径");
    expect(box.text()).toContain("第 2 次尝试 · 分配路径");
    expect(w.get('[data-wait="capacity"]').text()).toContain("0 毫秒");
    expect(w.get('[data-wait="capacity"] [data-wait-zero]').text()).toBe("0 毫秒");
    expect(w.get('[data-wait-elapsed="unknown"]').text()).toContain("时长未知");
    expect(w.get('[data-wait="upstream_429"]').text()).toContain("上游 429 等待");
    expect(w.text()).not.toContain("已换成功");
  });

  it("keeps finalize_pending on the old confirmed path while waiting for Core", () => {
    const w = mountTree({ observation: observation({ state: "finalize_pending" }) });
    expect(w.get("[data-allocation-observation]").text()).toContain("终态确认中");
    expect(w.get("[data-allocation-observation]").text()).toContain("当前已确认路径（终态尚未确认）");
    expect(w.get("[data-allocation-observation]").attributes("data-observation-confirmed")).toBe("false");
    expect(w.text()).toContain("提供商 A");
    expect(w.text()).not.toContain("已换成功");
    expect(w.text()).not.toContain("新成员已生效");
  });

  it("shows an invalidation reason without pretending success", () => {
    const w = mountTree({ observation: observation({ state: "invalidated", reason: "member_removed" }) });
    const text = w.get("[data-allocation-observation]").text();
    expect(text).toContain("已失效");
    expect(text).toContain("所选成员已移除");
    expect(w.get("[data-allocation-observation]").attributes("data-observation-confirmed")).toBe("false");
    expect(text).not.toContain("已绑定");
    expect(text).not.toContain("成功");
  });

  it("shows a capacity wait with an already confirmed path instead of calling it unassigned", () => {
    const w = mountTree({ observation: observation({
      state: "waiting_capacity", path: allocationPath("group", true),
      waits: [{ attempt: 1, kind: "capacity", elapsed_ms: null }],
    }) });
    const box = w.get("[data-allocation-observation]");
    const text = box.text();
    expect(text).toContain("本地容量等待");
    expect(text).toContain("当前已有确认路径");
    expect(text).toContain("仍在等待本地容量");
    expect(text).not.toContain("没有确认的节点路径");
    expect(w.find("[data-observation-unassigned]").exists()).toBe(false);
    expect(w.get("[data-observation-path]").attributes("data-observation-has-path")).toBe("true");
    expect(box.attributes("data-observation-confirmed")).toBe("false");
    expect(w.get("[data-observation-path-nodes]").text()).toContain("提供商成员 提供商 A");
    expect(text).not.toContain("已绑定");
    expect(text).not.toContain("成功");
  });

  it("shows a 429 wait with an already confirmed path and keeps the two wait classes apart", () => {
    const w = mountTree({ observation: observation({
      state: "waiting_429", path: allocationPath(), attempts: [
        { number: 1, scope: "allocation", path: allocationPath() },
        { number: 2, scope: "allocation", path: allocationPath() },
      ],
      waits: [{ attempt: 1, kind: "upstream_429", elapsed_ms: "800" }],
    }) });
    const box = w.get("[data-allocation-observation]");
    const text = box.text();
    expect(text).toContain("上游 429 等待");
    expect(text).toContain("当前已有确认路径");
    expect(text).toContain("仍在等待上游 429");
    expect(text).not.toContain("没有确认的节点路径");
    expect(w.find("[data-observation-unassigned]").exists()).toBe(false);
    expect(box.attributes("data-observation-confirmed")).toBe("false");
    expect(w.get('[data-wait="upstream_429"]').text()).toContain("上游 429 等待");
    expect(w.find("[data-observation-path] [data-wait='capacity']").exists()).toBe(false);
    expect(text).not.toContain("已绑定");
  });

  it("keeps both cold waits with no confirmed path explicitly unassigned", () => {
    const capacity = mountTree({ observation: observation({ state: "waiting_capacity", path: null, waits: [{ attempt: 1, kind: "capacity", elapsed_ms: "12" }] }) });
    const capacityText = capacity.get("[data-allocation-observation]").text();
    expect(capacityText).toContain("本地容量等待");
    expect(capacityText).toContain("尚未分配");
    expect(capacityText).toContain("没有确认的节点路径");
    expect(capacityText).not.toContain("当前已有确认路径");
    expect(capacityText).toContain("12 毫秒");
    expect(capacity.get("[data-observation-path]").attributes("data-observation-has-path")).toBe("false");
    expect(capacity.find("[data-observation-unassigned]").text()).toContain("没有确认的节点路径");
    const upstream = mountTree({ observation: observation({ state: "waiting_429", path: null }) });
    const upstreamText = upstream.get("[data-allocation-observation]").text();
    expect(upstreamText).toContain("上游 429 等待");
    expect(upstreamText).toContain("尚未分配");
    expect(upstreamText).toContain("没有确认的节点路径");
    expect(upstreamText).not.toContain("当前已有确认路径");
    expect(upstream.get("[data-observation-path]").attributes("data-observation-has-path")).toBe("false");
    expect(upstreamText).not.toContain("已绑定");
  });

  it("never infers a member or provider that the observation does not carry", () => {
    const w = mountTree({ observation: observation({ path: null, state: "unassigned" }) });
    expect(w.text()).not.toContain("提供商 A");
    expect(w.text()).not.toContain("旧组");
    expect(w.get("[data-observation-path]").attributes("data-observation-has-path")).toBe("false");
    expect(w.find("[data-observation-path-nodes]").exists()).toBe(false);
    expect(w.find("[data-observation-unassigned]").text()).toContain("没有确认的节点路径");
  });
});

describe("ActualOrder integration", () => {
  function order(answer: () => Promise<RoutingPreviewResult>, pin: string | null = null) {
    const w = mount(ActualOrder, {
      props: {
        flow: { preview: async () => await answer() },
        doc: document(), routeId: "build",
        link: { id: "build", models: ["small"], model: "small", route: [{ provider: "a" }], attempts: 2 },
        pin, debounce: 0, clock: () => new Date(2026, 10, 12, 10, 0),
      },
    });
    wrappers.push(w);
    return w;
  }
  const settle = async () => { await new Promise(r => setTimeout(r, 0)); await flushPromises(); };
  const legacy = (): RoutingPreviewResult => ({ route: {
    order: [{ provider: "a", source: [{ kind: "route" as const, index: 0 }] }, { provider: "b", source: [{ kind: "route" as const, index: 1 }] }],
    cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [],
  } });
  const allocated = (allocation: Record<string, unknown>, pin?: string) => decodeRoutingPreview({
    route: { order: [], cut: 2, incompatible: [], reasons: [], next_change: null, next_order: [], pin_expires_at: null, cooling_now: [], allocation },
  }, "route", pin);

  it("shows the decoded tree instead of an empty or flattened order", async () => {
    const w = order(async () => allocated(rawPreview()));
    await settle();
    expect(w.find("[data-allocation-tree]").exists()).toBe(true);
    expect(w.find("ol.ao-list").exists()).toBe(false);
    expect(w.findAll("[data-order-item]")).toHaveLength(0);
    expect(w.get("[data-allocation-note]").text()).toContain("不保证下一个请求");
    expect(w.text()).not.toContain("已绑定");
  });

  it("has no now/next toggle that would imply a different allocation order", async () => {
    // The flat now/next split only exists for a planar legacy order; an
    // allocation preview has one observation instant and no second list.
    const w = order(async () => decodeRoutingPreview({
      route: {
        order: [], cut: 2, incompatible: [], reasons: [], next_change: { state: "known", at: "2026-11-12T12:00:00Z" },
        next_order: [], pin_expires_at: null, cooling_now: [], allocation: rawPreview(),
      },
    }, "route"));
    await settle();
    expect(w.find("[data-view='now']").exists()).toBe(false);
    expect(w.find("[data-order-error]").exists()).toBe(false);
    expect(w.get("[data-order-foot]").text()).toContain("下次变化");
  });

  it("does not claim a reference winner for a truncated or unavailable preview", async () => {
    const truncated = order(async () => allocated(rawPreview({ state: "truncated", tree: null })));
    await settle();
    expect(truncated.get("[data-allocation-truncated]").text()).toContain("已截断");
    expect(truncated.get("[data-order-foot]").text()).toContain("已截断");
    expect(truncated.get("[data-order-foot]").text()).not.toContain("当前入口按实时观察给出");
    const unavailable = order(async () => allocated(rawPreview({ state: "unavailable", tree: null, decisions: [] })));
    await settle();
    expect(unavailable.get("[data-allocation-unavailable]").text()).toContain("没有参考胜者");
    expect(unavailable.get("[data-order-foot]").text()).toContain("不可用");
  });

  it("passes the requested pin through the preview pin identity", async () => {
    const w = order(async () => allocated(rawPreview({ pin: { provider: "b", pinned_at: "2026-11-12T09:00:00Z", expires_at: null } }), "b"), "b");
    await settle();
    expect(w.get("[data-allocation-pin]").text()).toContain("提供商 B");
    expect(w.text()).not.toContain("已绑定");
  });

  it("keeps the exact legacy flat order and pin when no allocation is present", async () => {
    const w = order(async () => legacy());
    await settle();
    expect(w.findAll("[data-order-item]").map(n => n.attributes("data-order-item"))).toEqual(["a", "b"]);
    expect(w.find("[data-allocation-tree]").exists()).toBe(false);
    expect(w.get("[data-order-foot]").text()).toContain("顺序固定");
  });
});

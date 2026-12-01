// @vitest-environment jsdom
// T28 consumer adaptation: the existing 组 tab, route target area and policy
// draft clone must read allocation groups through their direct members. This
// is not the T30 save gate or the T31 allocation editor.
import { afterEach, describe, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { decodeConfig, type PolicyGroup } from "../../src/control/config-client";
import { projectPolicy } from "../../src/composables/usePolicyDraft";
import { v5Capabilities } from "../capability-fixture";
import { configFixture } from "../config-fixture";
import { q, routeHarness } from "../routing/harness";
import { policyHarness } from "../routing/policy-harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const peak = { id: "peak", name: "高峰", timezone: "Asia/Shanghai", when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { time: { start: "09:00", end: "12:00" } }] } };
const groups = (): PolicyGroup[] => [
  { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }] },
  { id: "branch", name: "分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "b" } }], else: { provider: "a" } },
  { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] },
  { id: "nest", name: "嵌套", kind: "allocation", mode: "balanced", members: [{ group: "seq" }, { provider: "a" }] },
  { id: "alt", name: "备用分配", kind: "allocation", mode: "balanced", members: [{ provider: "b" }] },
];
function addAllocation(w: any) {
  if (!w.providers[1].models.some((m: any) => m.model === "big")) w.providers[1].models.push({ model: "big" });
  w.schedules = [structuredClone(peak)];
  w.groups = groups();
  w.links[0].route = [{ group: "nest" }];
}
function allocationWire() {
  const raw: any = configFixture();
  raw.providers[1].models.push({ model: "big" });
  raw.schedules = [structuredClone(peak)];
  raw.groups = groups();
  raw.links[0].route = [{ group: "nest" }];
  return raw;
}
const v5 = () => new Response(JSON.stringify(v5Capabilities));
const texts = (selector: string) => [...document.querySelectorAll(selector)].map(e => e.textContent ?? "");
async function groupsTab() {
  const x = policyHarness("groups", addAllocation, {}, { capabilities: v5 });
  mounted.push(x); await flushPromises(); return x;
}
async function targetArea() {
  const x = routeHarness({ change: addAllocation, capabilities: v5 });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  return x;
}

// The 组 tab now opens one detail dialog instead of a right-hand inspector;
// the same direct-member and rules-else assertions read that dialog.
describe("GroupsTab allocation consumer", () => {
  it("labels allocation groups and lists ordered direct members", async () => {
    await groupsTab();
    const choice = q('[data-group-select="seq"]')!;
    expect(choice.textContent).toContain("顺序分配");
    expect(choice.textContent).not.toContain("规则组");
    expect(choice.querySelector(".provider-simple-logo .policy-library-icon")).not.toBeNull();
    choice.click(); await flushPromises();
    expect(q("[data-group-dialog] .detail-dialog-subtitle")!.textContent).toContain("分配组 · 顺序分配");
    expect(texts('[data-group-dialog] [aria-label="组的内容"] .tg-saved-rules li b')).toEqual(["旧组", "b"]);
    q(".detail-dialog-close")!.click(); await flushPromises();
    q('[data-group-select="nest"]')!.click(); await flushPromises();
    expect(texts('[data-group-dialog] [aria-label="组的内容"] .tg-saved-rules li b')).toEqual(["顺序", "a"]);
  });

  it("keeps failover member and rules else semantics unchanged", async () => {
    await groupsTab();
    q('[data-group-select="old"]')!.click(); await flushPromises();
    expect(texts('[data-group-dialog] [aria-label="组的内容"] .tg-saved-rules li b')).toEqual(["a"]);
    q(".detail-dialog-close")!.click(); await flushPromises();
    q('[data-group-select="branch"]')!.click(); await flushPromises();
    expect(texts('[data-group-dialog] [aria-label="组的内容"] .tg-saved-rules li b')).toEqual(["如果 高峰"]);
    expect(q('[data-group-dialog] [aria-label="组的内容"] .tg-default-row')!.textContent).toContain("→ a");
  });

  it("clones an allocation draft without changing the saved mode or member order", async () => {
    const x = await groupsTab();
    const source = x.config.currentDocument.value!.groups.find(g => g.id === "seq")!;
    expect(x.flow.openGroup("seq")).toBe(true);
    const draft = x.flow.session.value!.groups[0]!;
    expect(draft).not.toBe(source);
    if (draft.kind !== "allocation" || source.kind !== "allocation") throw new Error("fixture is not allocation");
    expect(draft).toMatchObject({ mode: "sequential", members: [{ group: "old" }, { provider: "b" }] });
    draft.mode = "balanced"; draft.members.reverse();
    expect(source).toMatchObject({ mode: "sequential", members: [{ group: "old" }, { provider: "b" }] });
    x.flow.updateGroup(draft);
    expect(x.flow.projected.value!.groups.find(g => g.id === "seq")).toMatchObject({ mode: "balanced", members: [{ provider: "b" }, { group: "old" }] });
    expect(source).toMatchObject({ mode: "sequential", members: [{ group: "old" }, { provider: "b" }] });
    x.flow.close(); await flushPromises();
  });
});

describe("TargetArea allocation consumer", () => {
  it("labels and summarizes allocation groups by their direct members", async () => {
    await targetArea();
    const row = q('[data-list-row="nest"]')!;
    expect(row.querySelector(".ta-kind")!.textContent).toBe("分配组");
    expect(row.querySelector(".ta-txt > .muted")!.textContent).toBe("顺序 → a");
    expect(q('[data-pool="alt"] .ta-pnote')!.textContent).toBe("分配组");
  });
});

describe("policy draft projection", () => {
  it("preserves mode, member order and nested groups without flattening", () => {
    const base = decodeConfig(allocationWire());
    const source = base.groups.find(g => g.id === "seq")!;
    if (source.kind !== "allocation") throw new Error("fixture is not allocation");
    const draft: PolicyGroup = structuredClone(source);
    const projected = projectPolicy(base, { groups: [draft], schedules: [] });
    const got = projected.groups.find(g => g.id === "seq")!;
    expect(got).toEqual(source);
    expect(got).not.toBe(source);
    expect(projected.groups.find(g => g.id === "alt")).toEqual(base.groups.find(g => g.id === "alt"));
    expect(projected.groups.find(g => g.id === "nest")).toMatchObject({ kind: "allocation", members: [{ group: "seq" }, { provider: "a" }] });
    expect(projected.links).toEqual(base.links);
    if (got.kind !== "allocation") throw new Error("projected group is not allocation");
    got.mode = "balanced"; got.members.reverse();
    expect(source).toMatchObject({ mode: "sequential", members: [{ group: "old" }, { provider: "b" }] });
  });
});

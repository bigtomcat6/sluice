// @vitest-environment jsdom
// Instance allocation groups are the allocation scheduler on the min/max
// instance plane: `kind:"allocation"` with a required direct provider/model
// member list and optional spec_mode. Legacy allocation groups stay unchanged
// and keep group/provider-only members. The additive routing-extension flag is
// the only permission to author or save the new variant.
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import GroupEditor from "../../src/components/routing/GroupEditor.vue";
import { buildConfigPut, configIssues, decodeConfig, declaredLimits, usesInstances, type ConfigDocument, type PolicyGroup } from "../../src/control/config-client";
import { NO_ROUTING_EXTENSIONS, setRoutingExtensions } from "../../src/control/routing-extensions";
import { decodeAllocationPreview } from "../../src/control/routing-decode";
import { associatedConversion } from "../../src/composables/usePolicyDraft";
import { review } from "../../src/routepure";
import { configFixture } from "../config-fixture";
import { v5Capabilities } from "../capability-fixture";
import { routeHarness } from "./harness";
import { peak, policyHarness } from "./policy-harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => {
  mounted.splice(0).forEach(x => x.wrapper.unmount());
  localStorage.clear();
  document.body.replaceChildren();
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
});
const q = <T extends Element = HTMLElement>(selector: string) => document.querySelector<T>(selector);
const v5 = () => new Response(JSON.stringify(v5Capabilities));

function wire(mode: "min" | "max" = "min"): any {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.schedules = [structuredClone(peak)];
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true } };
  raw.groups = [
    { id: "instances", name: "实例分配", kind: "allocation", mode: "balanced", spec_mode: mode, members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] },
    { id: "outer", name: "外层故障转移", kind: "failover", spec_mode: "max", members: [{ group: "instances" }] },
    { id: "rules", name: "外层规则", kind: "rules", spec_mode: "min", rules: [{ id: "r1", if: "peak", then: { group: "instances" } }], else: { provider: "c", model: "small" } },
    { id: "plain", name: "旧故障转移", kind: "failover", members: [{ provider: "a" }] },
    { id: "legacy", name: "旧分配", kind: "allocation", mode: "sequential", members: [{ group: "plain" }, { provider: "a" }] },
  ];
  raw.links[0].spec_mode = "min";
  raw.links[0].route = [{ group: "instances" }];
  return raw;
}
function doc(mode: "min" | "max" = "min"): ConfigDocument { return decodeConfig(wire(mode)); }
function editor(group: PolicyGroup, config: ConfigDocument): ReturnType<typeof mount> {
  const wrapper = mount(GroupEditor, { props: { group: structuredClone(group), document: config, disabled: false }, attachTo: document.body });
  mounted.push({ wrapper });
  return wrapper;
}
const last = (w: any) => w.emitted("update:group")!.at(-1)![0] as PolicyGroup;
function verifyInstanceAllocation(state: any, enabled = true) {
  const current = state.value;
  setRoutingExtensions(
    { ...NO_ROUTING_EXTENSIONS, allocation_modes: [], instance_allocation_groups: enabled },
    `${current.generation}/${current.snapshot.server_epoch}/${current.snapshot.settings.config_path}`,
  );
}

it("decodes and round-trips an instance allocation group without touching legacy allocation", () => {
  const value = doc("max");
  expect(value.router_version).toBe(7);
  expect(usesInstances(value)).toBe(true);
  expect(value.groups[0]).toMatchObject({
    id: "instances", kind: "allocation", mode: "balanced", spec_mode: "max",
    members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }],
  });
  expect(value.groups[4]).toMatchObject({ id: "legacy", kind: "allocation", mode: "sequential", members: [{ group: "plain" }, { provider: "a" }] });
  expect(value.groups[4]).not.toHaveProperty("spec_mode");
  expect(configIssues(value)).toEqual([]);
  expect(declaredLimits(value, value.links[0]!)).toMatchObject({ context: 50000, output: 5000, mode: "min" });

  const put = buildConfigPut(value, value);
  expect(put.router_version).toBe(7);
  expect(put.groups[0]).toEqual({
    id: "instances", name: "实例分配", kind: "allocation", mode: "balanced", spec_mode: "max",
    members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }],
  });
  expect(put.groups[4]).toEqual({ id: "legacy", name: "旧分配", kind: "allocation", mode: "sequential", members: [{ group: "plain" }, { provider: "a" }] });
});

it("decodes an instance allocation preview leaf with its model", () => {
  const preview = decodeAllocationPreview({
    state: "complete", as_of: "2026-11-14T00:00:00Z", loads: [], decisions: [], pin: null,
    tree: {
      items: [{
        key: "group", kind: "allocation", group_id: "instances", mode: "balanced", card: { group: "instances" },
        source: [{ kind: "route", index: 0 }], conditions: [],
        children: [{
          key: "leaf", kind: "provider", card: { provider: "a", model: "big" },
          source: [{ kind: "group", id: "instances", index: 0 }, { kind: "member", index: 0 }], conditions: [], children: [],
        }],
      }],
      evaluated_at: "2026-11-14T00:00:00Z", has_allocation: true, errors: [],
    },
  });
  expect(preview.tree?.items[0]?.children[0]?.card).toEqual({ provider: "a", model: "big" });
});

it("rejects malformed instance allocation members and the v6 plane", () => {
  const groupRef = wire();
  groupRef.groups[0].members = [{ group: "outer" }];
  expect(() => decodeConfig(groupRef)).toThrow("配置数据无效");
  const missingModel = wire();
  missingModel.groups[0].members = [{ provider: "a" }, { provider: "b", model: "small" }];
  expect(() => decodeConfig(missingModel)).toThrow("配置数据无效");
  const legacySpelling = wire();
  legacySpelling.groups[0].spec_mode = "legacy";
  expect(() => decodeConfig(legacySpelling)).toThrow("配置数据无效");
  const v6 = wire();
  v6.router_version = 6;
  expect(() => decodeConfig(v6)).toThrow("配置数据无效");
});

it("keeps the plane rules: legacy only reaches legacy allocations, instance reaches either allocation mode", () => {
  const value = doc("max");
  expect(configIssues(value)).toEqual([]);

  const instanceToMin = doc("min");
  instanceToMin.links[0]!.spec_mode = "max";
  expect(configIssues(instanceToMin)).toEqual([]);

  const legacyRoute = decodeConfig(configFixture());
  legacyRoute.groups = structuredClone(value.groups);
  legacyRoute.links[0]!.route = [{ group: "instances" }];
  expect(configIssues(legacyRoute).join()).toContain("不能引用实例组");

  const instanceRoute = structuredClone(value);
  instanceRoute.links[0]!.route = [{ group: "legacy" }];
  expect(configIssues(instanceRoute).join()).toContain("不能引用未转换的分配组");

  const nestedGroup = structuredClone(value);
  nestedGroup.groups[0] = { ...nestedGroup.groups[0]!, kind: "allocation", mode: "sequential", spec_mode: "min", members: [{ group: "outer" }] } as PolicyGroup;
  expect(configIssues(nestedGroup).join()).toContain("只能包含直接的提供商/模型实例");

  const mixed = structuredClone(value);
  mixed.links[0]!.route = [{ group: "legacy" }, { group: "instances" }];
  expect(configIssues(mixed).join()).toContain("同时包含分配组和实例模式");
});

it("lets the route review use an instance allocation group but not a legacy allocation", () => {
  const base = doc("max");
  expect(review(base, "build", { spec_mode: "min", route: [{ group: "instances" }] }, null).block).toBe("");
  expect(review(base, "build", { spec_mode: "max", route: [{ group: "instances" }] }, null).block).toBe("");
  expect(review(base, "build", { spec_mode: "min", route: [{ group: "legacy" }] }, null).block).toContain("未转换");
  const legacyBase = decodeConfig(configFixture());
  legacyBase.groups = structuredClone(base.groups);
  legacyBase.links[0]!.model = "small";
  legacyBase.links[0]!.route = [{ provider: "a" }];
  expect(review(legacyBase, "build", { route: [{ group: "instances" }] }, null).block).toContain("实例组");
});

it("edits min/max on an existing instance allocation but leaves a legacy allocation intact", async () => {
  const value = doc("min");
  const instance = value.groups[0]!;
  const w = editor(instance, value);
  const mode = w.get("[data-group-mode]");
  expect(mode.get('[data-segment-value="min"]').attributes("aria-pressed")).toBe("true");
  await mode.get('[data-segment-value="max"]').trigger("click");
  expect(last(w)).toMatchObject({ kind: "allocation", mode: "balanced", spec_mode: "max", members: instance.kind === "allocation" ? instance.members : [] });
  await w.setProps({ group: last(w) });
  await w.get("[data-open-member-picker]").trigger("click");
  const adds = w.findAll("[data-member-add]").map(button => button.attributes("data-member-add"));
  expect(adds).toContain("provider:a/small");
  expect(adds).not.toContain("group:outer");
  expect(adds).not.toContain("group:rules");

  // The allocation variant is chosen at creation. There is no legacy -> instance
  // editor conversion, so its cards and group references always stay intact.
  const legacy = value.groups[4]!;
  const l = editor(legacy, value);
  expect(l.find("[data-group-mode]").exists()).toBe(false);
  await l.get("[data-group-name]").setValue("旧分配改名");
  const renamed = last(l);
  expect(renamed).toMatchObject({ name: "旧分配改名", kind: "allocation", mode: "sequential" });
  expect(renamed).not.toHaveProperty("spec_mode");
  expect(renamed.kind === "allocation" ? renamed.members : []).toEqual(legacy.kind === "allocation" ? legacy.members : []);
});

it("does not drag allocation-only routes into a failover group conversion", () => {
  const raw: any = configFixture();
  raw.groups = [
    { id: "target", name: "目标", kind: "failover", members: [{ provider: "a" }] },
    { id: "alloc", name: "旧分配", kind: "allocation", mode: "sequential", members: [{ group: "target" }, { provider: "b" }] },
    { id: "parent", name: "父组", kind: "failover", members: [{ group: "target" }, { group: "alloc" }] },
  ];
  raw.links[0].model = "small";
  raw.links[0].route = [{ group: "parent" }];
  raw.links.push({ id: "alloc-only", models: ["small"], model: "small", route: [{ group: "alloc" }], attempts: 2 });
  const value = decodeConfig(raw);
  const converted = value.groups.map(group => group.id === "target" ? { ...group, spec_mode: "min" as const } : group);
  const related = associatedConversion(value, converted);
  expect(related.groups.map(group => group.id)).toContain("parent");
  expect(related.groups.map(group => group.id)).not.toContain("alloc");
  expect(related.links.map(link => link.id)).toEqual(["build"]);
});

it("preserves a stored extension allocation mode and marks sequential fallback", async () => {
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
  const value = doc("min");
  const group: PolicyGroup = { id: "instances", name: "实例分配", kind: "allocation", mode: "quota_first", spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "b", model: "small" }] };
  const w = editor(group, value);
  const mode = w.get("[data-allocation-mode]");
  expect(mode.get('[data-segment-value="quota_first"]').attributes("aria-pressed")).toBe("true");
  expect(mode.get('[data-segment-value="quota_first"]').text()).toContain("当前按顺序执行");
  expect(w.get("[data-group-mode-note]").text()).toContain("当前 Core 暂按顺序执行");
  const draft = structuredClone(value);
  draft.groups = draft.groups.map(item => item.id === group.id ? structuredClone(group) : item);
  expect(buildConfigPut(value, draft).groups.find(item => item.id === group.id)).toMatchObject({ mode: "quota_first", spec_mode: "min" });
});

it("offers an instance allocation group to an instance route and never a legacy one", async () => {
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [], instance_allocation_groups: true });
  const x = routeHarness({
    change: w => {
      w.router_version = 7;
      w.groups = structuredClone(wire().groups);
      w.schedules = [structuredClone(peak)];
      w.links[0].spec_mode = "min";
      w.links[0].route = [{ provider: "a", model: "big" }];
    },
    capabilities: v5,
  });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  expect(q('[data-pool="instances"]')).not.toBeNull();
  expect(q('[data-pool="legacy"]')).toBeNull();
  q('[data-pool="instances"] [data-add]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.route).toEqual([{ provider: "a", model: "big" }, { group: "instances" }]);
  expect(q("[data-instance-note]")!.textContent).toContain("分配组内入口按组自身的调度");
  expect(x.flow.changes.value!.block).toBe("");
});

it("detects an allocation group reached only through a rule default", async () => {
  const groups = structuredClone(wire().groups);
  groups.push({ id: "branch", name: "分支", kind: "rules", spec_mode: "min", rules: [{ id: "r1", if: "peak", then: { provider: "c", model: "small" } }], else: { group: "instances" } });
  const x = routeHarness({
    change: w => {
      w.router_version = 7;
      w.groups = groups;
      w.schedules = [structuredClone(peak)];
      w.links[0].spec_mode = "min";
      w.links[0].route = [{ group: "branch" }];
    },
    capabilities: v5,
  });
  mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  expect(q("[data-instance-note]")!.textContent).toContain("分配组内入口按组自身的调度");
});

it("creates the instance variant only when the additive capability is reported", async () => {
  const probe: any = configFixture();
  probe.router_version = 7;
  probe.groups = structuredClone(wire().groups);
  probe.schedules = [structuredClone(peak)];
  probe.links[0].spec_mode = "min";
  probe.links[0].route = [{ group: "instances" }];
  decodeConfig(probe);
  setRoutingExtensions({ ...NO_ROUTING_EXTENSIONS, allocation_modes: [] });
  const unavailable = policyHarness("groups", value => {
    value.router_version = 7;
    value.groups = structuredClone(wire().groups);
    value.schedules = [structuredClone(peak)];
    value.links[0].spec_mode = "min";
    value.links[0].route = [{ group: "instances" }];
  }, {}, { capabilities: v5 });
  mounted.push(unavailable); await flushPromises();
  expect(q('[data-new-group="allocation"][data-new-allocation-spec="min"]')).toBeNull();
  expect(unavailable.flow.newGroup("allocation", "sequential", "min")).toBe(false);

  unavailable.wrapper.unmount();
  mounted.pop();
  const available = policyHarness("groups", value => {
    value.router_version = 7;
    value.groups = structuredClone(wire().groups);
    value.schedules = [structuredClone(peak)];
    value.links[0].spec_mode = "min";
    value.links[0].route = [{ group: "instances" }];
  }, {}, { capabilities: v5 });
  mounted.push(available); await flushPromises();
  verifyInstanceAllocation(available.state); await flushPromises();
  expect(available.flow.instanceAllocationSupported.value).toBe(true);
  expect(available.flow.allocationSupported.value).toBe(true);
  expect(available.flow.capabilitiesReady.value).toBe(true);
  expect(available.config.currentDocument.value).not.toBeNull();
  expect(q<HTMLButtonElement>("[data-new-group-menu]")!.disabled).toBe(false);
  q<HTMLButtonElement>("[data-new-group-menu]")!.click();
  await flushPromises();
  expect(q("[role=menu]")).not.toBeNull();
  expect([...document.querySelectorAll("[role=menu] button")].map(b => b.textContent)).toContain("实例分配组 · min");
  const item = q<HTMLButtonElement>('[data-new-group="allocation"][data-new-allocation-spec="min"]');
  expect(item).not.toBeNull();
  expect(item!.disabled).toBe(false);
  item!.click();
  await flushPromises();
  const created = available.flow.session.value?.groups[0];
  expect(created).toMatchObject({ name: "新的实例分配组", kind: "allocation", mode: "sequential", spec_mode: "min", members: [] });
});

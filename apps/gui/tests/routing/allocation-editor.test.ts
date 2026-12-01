// @vitest-environment jsdom
// T31: allocation groups are edited through the existing group entry. The mode
// is chosen explicitly on creation, direct members keep their order and nested
// boundary, and the ordinary draft/whole-PUT flow remains the only writer.
import { afterEach, expect, it } from "vitest";
import { nextTick } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import GroupEditor from "../../src/components/routing/GroupEditor.vue";
import { policyDraftIssues } from "../../src/composables/usePolicyDraft";
import { decodeConfig, MAX_MEMBERS, type Card, type ConfigDocument, type PolicyGroup } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";
import { v3Capabilities, v4Capabilities, v5Capabilities } from "../capability-fixture";
import { peak, policyHarness } from "./policy-harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const q = <T extends Element = HTMLElement>(selector: string) => document.querySelector<T>(selector);
const v4 = () => new Response(JSON.stringify(v4Capabilities));
const v5 = () => new Response(JSON.stringify(v5Capabilities));

const old: PolicyGroup = { id: "old", name: "旧故障转移", kind: "failover", members: [{ provider: "a" }] };
const pick: PolicyGroup = { id: "pick", name: "规则分支", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "b" } }], else: { provider: "c" } };
const seq: PolicyGroup = { id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ group: "old" }, { provider: "b" }] };
const bal: PolicyGroup = { id: "bal", name: "均衡", kind: "allocation", mode: "balanced", members: [{ group: "pick" }, { provider: "c" }] };

function configDocument(groups: PolicyGroup[] = [old, pick, seq, bal]): ConfigDocument {
  const wire = configFixture();
  wire.schedules = [structuredClone(peak)];
  wire.links[0].model = "small";
  wire.links[0].route = [];
  wire.groups = structuredClone(groups);
  return decodeConfig(wire);
}
function editor(group: PolicyGroup, doc = configDocument()) {
  const wrapper = mount(GroupEditor, { props: { group: structuredClone(group), document: doc, disabled: false }, attachTo: document.body });
  mounted.push({ wrapper });
  return wrapper;
}
function lastGroup(wrapper: ReturnType<typeof editor>): PolicyGroup {
  const events = wrapper.emitted<[PolicyGroup]>("update:group");
  if (!events?.length) throw new Error("the editor did not emit update:group");
  return events.at(-1)![0];
}
function lastAllocation(wrapper: ReturnType<typeof editor>): Extract<PolicyGroup, { kind: "allocation" }> {
  const group = lastGroup(wrapper);
  if (group.kind !== "allocation") throw new Error("allocation editor emitted another kind");
  return group;
}
interface Options { capabilities?: () => Response | Promise<Response>; model?: string; limits?: boolean }
function harness(groups: PolicyGroup[], route: Card[], options: Options = {}) {
  const wrapper = policyHarness("groups", wire => {
    if (options.limits) wire.providers[0].limits = { concurrency: 2 };
    wire.links[0].model = options.model ?? "small";
    wire.links[0].route = structuredClone(route);
    wire.groups = structuredClone(groups);
  }, {}, { capabilities: options.capabilities ?? v5 });
  mounted.push(wrapper);
  return wrapper;
}
function record(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== "object" || Array.isArray(value)) throw new Error("expected an object");
  return Object.fromEntries(Object.entries(value));
}
function list(value: unknown): unknown[] {
  if (!Array.isArray(value)) throw new Error("expected an array");
  return value;
}

it("switches allocation mode without losing direct member order or nesting", async () => {
  const wrapper = editor(seq);
  const mode = wrapper.get("[data-allocation-mode]");
  expect(mode.get('[data-segment-value="sequential"]').attributes("aria-pressed")).toBe("true");
  expect(mode.findAll("[data-segment-value]").map(option => option.text())).toEqual(["顺序分配", "均衡分配"]);
  expect(wrapper.findAll("[data-member]").map(row => row.attributes("data-member"))).toEqual(["group:old", "provider:b"]);
  expect(wrapper.get('[data-member="group:old"]').text()).toContain("组");

  await mode.get('[data-segment-value="balanced"]').trigger("click");
  const updated = lastGroup(wrapper);
  expect(updated).toEqual({ ...seq, mode: "balanced", members: [{ group: "old" }, { provider: "b" }] });
  if (updated.kind !== "allocation") throw new Error("allocation editor emitted another kind");
  expect(updated.members).toEqual([{ group: "old" }, { provider: "b" }]);
});

it("allows two-way nesting, ordered member edits and returns focus after a keyboard move", async () => {
  const wrapper = editor(seq);
  await wrapper.get("[data-open-member-picker]").trigger("click");
  expect(wrapper.findAll("[data-member-add]").map(button => button.attributes("data-member-add"))).toEqual(["provider:a", "provider:c", "group:pick", "group:bal"]);

  await wrapper.get('[data-member="group:old"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  await nextTick();
  expect(lastAllocation(wrapper).members).toEqual([{ provider: "b" }, { group: "old" }]);
  expect(document.activeElement?.getAttribute("data-member")).toBe("group:old");

  await wrapper.setProps({ group: lastGroup(wrapper) });
  await wrapper.get('[data-member-add="group:pick"]').trigger("click");
  expect(lastAllocation(wrapper).members).toEqual([{ provider: "b" }, { group: "old" }, { group: "pick" }]);

  const rules = editor(pick);
  await rules.get("[data-rule-then]").setValue("group:seq");
  const edited = lastGroup(rules);
  if (edited.kind !== "rules") throw new Error("rules editor emitted another kind");
  expect(edited.rules[0]!.then).toEqual({ group: "seq" });
});

const menuItem = (label: string) => {
  const item = [...document.querySelectorAll<HTMLButtonElement>("[role=menu] button")].find(button => button.textContent?.includes(label));
  if (!item) throw new Error(`the creation menu has no ${label} entry`);
  return item;
};

it.each(["sequential", "balanced"] as const)("creates an explicit %s allocation group and no mode is assumed", async mode => {
  const x = harness([old], []);
  await flushPromises();
  q("[data-new-group-menu]")!.click();
  await flushPromises();
  // Each menu entry names its own mode; neither is preselected or implied.
  expect(menuItem("分配组 · 顺序分配").disabled).toBe(false);
  expect(menuItem("分配组 · 均衡分配").disabled).toBe(false);

  menuItem(`分配组 · ${mode === "sequential" ? "顺序分配" : "均衡分配"}`).click();
  await flushPromises();
  const created = x.flow.session.value?.groups[0];
  expect(created).toMatchObject({ name: "新的分配组", kind: "allocation", mode, members: [] });
  expect(q('[data-group-editor][data-kind="allocation"]')).not.toBeNull();
  expect(q("[data-allocation-mode]")!.querySelector('[data-segment-value="' + mode + '"]')!.getAttribute("aria-pressed")).toBe("true");
  expect(x.puts).toHaveLength(0);
});

it("keeps the allocation draft local until one whole PUT and preserves protocol and limits", async () => {
  const x = harness([old, pick, seq, bal], [{ group: "seq" }], { limits: true });
  await flushPromises();
  q('[data-group-select="seq"]')!.click();
  await flushPromises();
  q('[data-edit-group="seq"]')!.click();
  await flushPromises();
  const before = structuredClone(x.config.currentDocument.value!.groups.find(group => group.id === "seq")!);

  q<HTMLInputElement>("[data-group-name]")!.value = "顺序草稿";
  q<HTMLInputElement>("[data-group-name]")!.dispatchEvent(new Event("input"));
  await flushPromises();
  q("[data-allocation-mode]")!.querySelector<HTMLElement>('[data-segment-value="balanced"]')!.click();
  await flushPromises();
  q('[data-member="group:old"]')!.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowDown", altKey: true, bubbles: true, cancelable: true }));
  await flushPromises();

  expect(x.flow.session.value?.groups[0]).toMatchObject({
    name: "顺序草稿", kind: "allocation", mode: "balanced", members: [{ provider: "b" }, { group: "old" }],
  });
  expect(x.config.currentDocument.value!.groups.find(group => group.id === "seq")).toEqual(before);
  expect(x.puts).toHaveLength(0);

  q('[data-policy-apply]')!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  const put = record(x.puts[0]);
  expect(put.base_revision).toBe("a".repeat(64));
  const providers = list(put.providers).map(record);
  expect(providers[0]).toMatchObject({ id: "a", protocol: "openai-chat", limits: { concurrency: 2 } });
  const groups = list(put.groups).map(record);
  expect(groups[2]).toMatchObject({
    id: "seq", name: "顺序草稿", kind: "allocation", mode: "balanced", members: [{ provider: "b" }, { group: "old" }],
  });
  expect(groups[0]).toMatchObject({ id: "old", kind: "failover" });
  expect(groups[1]).toMatchObject({ id: "pick", kind: "rules" });
});

it("keeps exact4 failover and rules editing while closing allocation creation and edit", async () => {
  const x = harness([old, pick], [{ group: "old" }], { capabilities: v4 });
  await flushPromises();
  expect(q("[data-allocation-capability]")!.textContent).toContain("不支持分配组");
  q("[data-new-group-menu]")!.click();
  await flushPromises();
  expect(menuItem("分配组 · 顺序分配").disabled).toBe(true);
  expect(menuItem("分配组 · 均衡分配").disabled).toBe(true);
  expect(q<HTMLButtonElement>('[data-new-group="failover"]')!.disabled).toBe(false);
  expect(q<HTMLButtonElement>('[data-new-group="rules"]')!.disabled).toBe(false);

  q('[data-group-select="old"]')!.click();
  await flushPromises();
  expect(q<HTMLButtonElement>('[data-edit-group="old"]')!.disabled).toBe(false);
  q('[data-edit-group="old"]')!.click();
  await flushPromises();
  q<HTMLInputElement>("[data-group-name]")!.value = "旧组仍可改";
  q<HTMLInputElement>("[data-group-name]")!.dispatchEvent(new Event("input"));
  await flushPromises();
  q('[data-policy-apply]')!.click();
  await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(record(list(record(x.puts[0]).groups)[0])).toMatchObject({ id: "old", kind: "failover", name: "旧组仍可改" });
});

it("disables every group write when an exact4 Core sees an allocation document", async () => {
  const x = harness([old, seq], [{ group: "seq" }], { capabilities: v4 });
  await flushPromises();
  expect(q("[data-allocation-capability]")!.textContent).toContain("不能保存包含分配组");
  expect(q("[data-new-group-menu]")!.hasAttribute("disabled")).toBe(true);

  q('[data-group-select="old"]')!.click();
  await flushPromises();
  expect(q('[data-edit-group="old"]')!.hasAttribute("disabled")).toBe(true);
  q('[data-group-select="seq"]')!.click();
  await flushPromises();
  expect(q('[data-edit-group="seq"]')!.hasAttribute("disabled")).toBe(true);
  expect(x.flow.openGroup("old")).toBe(false);
  expect(x.flow.newGroup("failover")).toBe(false);
  expect(x.puts).toHaveLength(0);
});

it("closes group editing and explains an unknown capability set", async () => {
  const wire = configFixture();
  wire.schedules = [structuredClone(peak)];
  wire.groups = structuredClone([old]);
  const wrapper = policyHarness("groups", value => { value.schedules = wire.schedules; value.groups = wire.groups; }, {}, {
    capabilities: () => new Response(JSON.stringify(v3Capabilities)),
  });
  mounted.push(wrapper);
  await flushPromises();
  expect(wrapper.flow.capabilitiesReady.value).toBe(false);
  expect(q("[data-policy-capability]")!.textContent).toContain("v4");
  expect(q("[data-new-group-menu]")!.hasAttribute("disabled")).toBe(true);
  q('[data-group-select="old"]')!.click();
  await flushPromises();
  expect(q('[data-edit-group="old"]')!.hasAttribute("disabled")).toBe(true);
  expect(wrapper.puts).toHaveLength(0);
});

it("shows allocation mode and direct members in the read-only inspector", async () => {
  const x = harness([old, pick, seq, bal], [{ group: "seq" }]);
  await flushPromises();
  q('[data-group-select="seq"]')!.click();
  await flushPromises();
  expect(q(".service-object-title")!.textContent).toContain("分配组 · 顺序分配");
  const rows = [...document.querySelectorAll('[aria-label="组的内容"] .tg-saved-rules li')];
  expect(rows).toHaveLength(2);
  expect(rows[0]!.textContent).toContain("旧故障转移 · 组");
  expect(rows[1]!.textContent).toContain("b");
});

it("blocks allocation cycles through the existing draft issues", async () => {
  const cyclic: PolicyGroup = { id: "pick", name: "引用顺序", kind: "rules", rules: [{ id: "r1", if: "peak", then: { group: "seq" } }], else: { provider: "c" } };
  const cycle = harness([old, cyclic, seq], [{ group: "seq" }]);
  await flushPromises();
  q('[data-group-select="seq"]')!.click();
  await flushPromises();
  q('[data-edit-group="seq"]')!.click();
  await flushPromises();
  q("[data-open-member-picker]")!.click();
  await flushPromises();
  await q('[data-member-add="group:pick"]')!.click();
  await flushPromises();
  const issueList = q("[data-policy-issues]")!;
  expect(issueList.getAttribute("tabindex")).toBe("0");
  expect(issueList.getAttribute("aria-label")).toBe("草稿问题");
  expect(issueList.querySelector("[data-policy-issue]")!.textContent).toContain("组不能循环引用，嵌套最多 4 层");
  // Only the issue list scrolls; the editor and the apply controls stay outside it.
  expect(issueList.querySelector("[data-policy-apply]")).toBeNull();
  expect(q("[data-policy-apply]")!.hasAttribute("disabled")).toBe(true);
  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(cycle.puts).toHaveLength(0);
});

it("blocks an allocation member whose provider cannot serve the route model", async () => {
  const onlyB: PolicyGroup = { id: "only-b", name: "仅 b", kind: "allocation", mode: "sequential", members: [{ provider: "b" }] };
  const model = harness([old, onlyB], [{ group: "old" }], { model: "big" });
  await flushPromises();
  q('[data-group-select="old"]')!.click();
  await flushPromises();
  q('[data-edit-group="old"]')!.click();
  await flushPromises();
  q("[data-open-member-picker]")!.click();
  await flushPromises();
  await q('[data-member-add="group:only-b"]')!.click();
  await flushPromises();
  expect(q("[data-policy-issue]")!.textContent).toContain("路由 build 的名单里有不支持当前模型的提供商：b");
  expect(q("[data-policy-apply]")!.hasAttribute("disabled")).toBe(true);
  q("[data-policy-apply]")!.click();
  await flushPromises();
  expect(model.puts).toHaveLength(0);
});

it("allows four nested levels and rejects the fifth; sixteen members remain the cap", async () => {
  const base = configDocument([old]);
  const chain = (depth: number): PolicyGroup[] => {
    const groups: PolicyGroup[] = [];
    for (let level = depth; level >= 1; level--) {
      groups.push({
        id: `l${level}`, name: `第 ${level} 层`, kind: "allocation", mode: "sequential",
        members: [level === depth ? { provider: "a" } : { group: `l${level + 1}` }],
      });
    }
    return groups;
  };
  const four = chain(4);
  expect(policyDraftIssues(base, { ...base, groups: [...base.groups, ...four] }, [four[0]!])).not.toContain("组不能循环引用，嵌套最多 4 层");
  const five = chain(5);
  expect(policyDraftIssues(base, { ...base, groups: [...base.groups, ...five] }, [five[0]!])).toContain("组不能循环引用，嵌套最多 4 层");

  const wire = configFixture();
  const providers = Array.from({ length: MAX_MEMBERS + 1 }, (_, index) => ({
    ...structuredClone(configFixture().providers[1]!), id: `p${index}`,
  }));
  wire.providers = providers;
  wire.links[0].model = "small";
  wire.links[0].route = [{ provider: "p0" }];
  wire.groups = [{
    id: "wide", name: "满员", kind: "allocation", mode: "sequential",
    members: providers.slice(0, MAX_MEMBERS).map(provider => ({ provider: provider.id })),
  }];
  const wide = decodeConfig(wire);
  const wrapper = editor(wide.groups[0]!, wide);
  expect(wrapper.get(".ge-h").text()).toContain(`${MAX_MEMBERS} / ${MAX_MEMBERS}`);
  const opener = wrapper.get<HTMLButtonElement>("[data-open-member-picker]");
  expect(opener.element.disabled).toBe(true);
  expect(wrapper.find('[data-member-add="provider:p16"]').exists()).toBe(false);
});

it("counts an allocation group as referenced before deletion", async () => {
  const user: PolicyGroup = { id: "user", name: "引用顺序", kind: "rules", rules: [{ id: "r1", if: "peak", then: { group: "seq" } }], else: { provider: "c" } };
  const x = harness([old, seq, user], [{ group: "seq" }]);
  await flushPromises();
  q('[data-group-select="seq"]')!.click();
  await flushPromises();
  q('[data-delete-group="seq"]')!.click();
  await flushPromises();
  expect(q("[data-delete-blocked]")!.textContent).toContain("顺序 还在使用中，不能删除");
  q('[data-delete-blocked] [data-jump-route="build"]')!.click();
  expect(x.navigated).toEqual(["build"]);
  expect(x.puts).toHaveLength(0);
});

// @vitest-environment jsdom
// Section 4 of the groups/schedules redesign: the group editor keeps the same
// draft/emit contract, but exposes a searchable member picker, grouped
// instances, SegmentedControl modes, drag/keyboard ordering and an accessible
// explanation tooltip instead of inline notes and arrow buttons.
import { afterEach, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import GroupEditor from "../../src/components/routing/GroupEditor.vue";
import { decodeConfig, MAX_MEMBERS, type ConfigDocument, type PolicyGroup } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";

const mounted: { unmount(): void }[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); localStorage.clear(); document.body.replaceChildren(); });
const sub = <T extends { unmount(): void }>(w: T) => { mounted.push(w as unknown as { unmount(): void }); return w; };
const last = (w: any) => w.emitted("update:group")!.at(-1)![0] as PolicyGroup;

function instanceDoc(): ConfigDocument {
  const raw: any = configFixture();
  raw.router_version = 7;
  raw.providers[0].models[0] = { model: "big", upstream: "big-upstream", spec: { context_limit: 100000, output_limit: 10000, tools: true } };
  raw.providers.push({ protocol: "openai-chat", id: "eco", preset: null, base_url: "https://example.invalid/v1", cache_ttl_seconds: 0, auth: { type: "env", env: "CORE_KEY", has_key: false, key_hint: "" }, models: [{ model: "big", spec: { context_limit: 60000, output_limit: 6000, tools: false } }] });
  raw.groups = [
    { id: "plane", name: "已转换", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }] },
    { id: "legacy", name: "旧组", kind: "failover", members: [{ provider: "c" }] },
    { id: "seq", name: "分配", kind: "allocation", mode: "sequential", members: [{ provider: "b" }] },
  ];
  return decodeConfig(raw);
}
function editor(group: PolicyGroup, doc: ConfigDocument = instanceDoc()) {
  return sub(mount(GroupEditor, { props: { group: structuredClone(group), document: doc, disabled: false }, attachTo: document.body }));
}

it("keeps the brief notes in one accessible tooltip next to the name", () => {
  const w = editor({ id: "rule", name: "规则", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }], else: { provider: "c" } });
  const trigger = w.get("[data-group-info]");
  const id = trigger.attributes("aria-describedby");
  expect(id).toBeTruthy();
  const tip = document.getElementById(id!);
  expect(tip).not.toBeNull();
  expect(tip!.getAttribute("role")).toBe("tooltip");
  expect(tip!.textContent).toContain("规则组：");
  expect(tip!.textContent).toContain("ID：");
  expect(tip!.textContent).toContain("rule");
  expect(tip!.textContent).toContain("容量筛选为试用估算");
  expect(w.get("[data-group-mode-note]").text()).toContain("legacy");
  expect(w.find("[data-group-trial]").exists()).toBe(true);
  expect(w.find("[data-group-mode-note]").element!.closest('[role="tooltip"]')).toBe(tip);
});

it("uses one SegmentedControl per finite mode and leaves legacy only as an exit", async () => {
  const group: PolicyGroup = { id: "mix", name: "混合", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }, { provider: "eco", model: "big" }] };
  const w = editor(group);
  const mode = w.get("[data-group-mode]");
  expect(mode.get('[data-segment-value="min"]').attributes("aria-pressed")).toBe("true");
  expect(mode.find('[data-segment-value="legacy"]').exists()).toBe(false);
  await mode.get('[data-segment-value="max"]').trigger("click");
  expect((last(w) as { spec_mode?: string }).spec_mode).toBe("max");

  const legacyGroup: PolicyGroup = { id: "old", name: "旧组", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] };
  const legacy = editor(legacyGroup);
  const legacyMode = legacy.get("[data-group-mode]");
  expect(legacyMode.get('[data-segment-value="legacy"]').attributes("aria-pressed")).toBe("true");
  await legacyMode.get('[data-segment-value="min"]').trigger("click");
  expect(last(legacy)).toMatchObject({ spec_mode: "min", members: legacyGroup.members });

  const allocation: PolicyGroup = { id: "seq", name: "分配", kind: "allocation", mode: "sequential", members: [{ provider: "a" }, { provider: "b" }] };
  const allocationEditor = editor(allocation);
  expect(allocationEditor.find("[data-group-mode]").exists()).toBe(false);
  await allocationEditor.get('[data-allocation-mode] [data-segment-value="balanced"]').trigger("click");
  expect(last(allocationEditor)).toMatchObject({ kind: "allocation", mode: "balanced", members: allocation.members });
});

it("opens a searchable member picker with the same eligible legacy candidates", async () => {
  const group: PolicyGroup = { id: "old", name: "旧", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] };
  const w = editor(group);
  expect(w.find("[data-member-search]").exists()).toBe(false);
  const opener = w.get("[data-open-member-picker]");
  expect(opener.attributes("aria-expanded")).toBe("false");
  await opener.trigger("click");
  expect(w.get("[data-open-member-picker]").attributes("aria-expanded")).toBe("true");
  expect(w.get("[data-member-search]").attributes("placeholder")).toBe("搜索实例、提供商或组");
  expect(w.findAll("[data-member-add]").map(button => button.attributes("data-member-add"))).toEqual(["provider:c", "provider:eco", "group:legacy", "group:seq"]);
  expect(w.get("[data-member-groups]").findAll("[data-member-add]").map(button => button.attributes("data-member-add"))).toEqual(["group:legacy", "group:seq"]);
  expect(w.find('[data-member-group="endpoint:https://example.invalid/v1"] [data-member-add="provider:c"]').exists()).toBe(true);
  await w.get('[data-member-add="provider:c"]').trigger("click");
  expect((last(w) as any).members).toEqual([{ provider: "a" }, { provider: "b" }, { provider: "c" }]);
});

it("keeps instance eligibility and groups instances by providerDisplayGroups", async () => {
  const group: PolicyGroup = { id: "mix", name: "混合", kind: "failover", spec_mode: "min", members: [{ provider: "a", model: "big" }] };
  const w = editor(group);
  await w.get("[data-open-member-picker]").trigger("click");
  const adds = w.findAll("[data-member-add]").map(button => button.attributes("data-member-add"));
  expect(adds).toContain("provider:a/small");
  expect(adds).toContain("provider:b/small");
  expect(adds).toContain("provider:c/small");
  expect(adds).toContain("provider:eco/big");
  expect(adds).not.toContain("provider:a/big");
  expect(adds).not.toContain("group:legacy");
  expect(adds).not.toContain("group:seq");
  expect(w.get('[data-member-group="preset:openrouter"] [data-member-add="provider:a/small"]').attributes("data-member-add")).toBe("provider:a/small");
  expect(w.get('[data-member-group="endpoint:https://example.invalid/v1"] [data-member-add="provider:eco/big"]').attributes("data-member-add")).toBe("provider:eco/big");
  expect(w.get("[data-member-groups]").findAll("[data-member-add]").map(button => button.attributes("data-member-add"))).toEqual(["group:plane"]);
  await w.get("[data-member-search]").setValue("eco");
  expect(w.findAll("[data-member-add]").map(button => button.attributes("data-member-add"))).toEqual(["provider:eco/big"]);
});

it("disables the picker at MAX_MEMBERS with the limit in its title", () => {
  const raw: any = configFixture();
  const providers = Array.from({ length: MAX_MEMBERS + 1 }, (_, index) => ({ ...structuredClone(configFixture().providers[1]), id: `p${index}` }));
  raw.providers = providers;
  raw.links[0].model = "small";
  raw.links[0].route = [{ provider: "p0" }];
  raw.groups = [{ id: "wide", name: "满员", kind: "allocation", mode: "sequential", members: providers.slice(0, MAX_MEMBERS).map(provider => ({ provider: provider.id })) }];
  const wide = decodeConfig(raw);
  const w = editor(wide.groups[0]!, wide);
  expect(w.get(".ge-h").text()).toContain(`${MAX_MEMBERS} / ${MAX_MEMBERS}`);
  const opener = w.get<HTMLButtonElement>("[data-open-member-picker]");
  expect(opener.element.disabled).toBe(true);
  expect(opener.attributes("title")).toContain(String(MAX_MEMBERS));
  expect(w.find("[data-member-search]").exists()).toBe(false);
  expect(w.find("[data-member-add]").exists()).toBe(false);
});

function firePointer(target: EventTarget, type: string, y: number) {
  const event = new MouseEvent(type, { bubbles: true, cancelable: true, button: 0, clientX: 40, clientY: y });
  Object.defineProperties(event, { pointerId: { value: 1 }, pointerType: { value: "mouse" }, isPrimary: { value: true } });
  target.dispatchEvent(event);
  return event;
}

it("reorders members and rules by keyboard and keeps 否则 out of the draggable rules", async () => {
  const members: PolicyGroup = { id: "old", name: "旧", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] };
  const w = editor(members);
  expect(w.find("[data-member-up], [data-member-down]").exists()).toBe(false);
  await w.get('[data-member="provider:a"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  expect(last(w)).toMatchObject({ spec_mode: "min", members: [{ provider: "b" }, { provider: "a" }] });
  await w.setProps({ group: last(w) });

  const rows = w.findAll("[data-member]").map(row => row.element);
  rows.forEach((row, index) => Object.defineProperty(row, "getBoundingClientRect", { configurable: true, value: () => new DOMRect(0, index * 50, 240, 50) }));
  firePointer(rows[1]!, "pointerdown", 60);
  firePointer(document, "pointermove", 10);
  firePointer(document, "pointerup", 10);
  await w.vm.$nextTick();
  expect((last(w) as any).members).toEqual([{ provider: "a" }, { provider: "b" }]);
  expect(w.get("[aria-live]").text()).toBe("已移到第 1 位");
  const emitted = w.emitted("update:group")!.length;
  firePointer(w.get('[data-member="provider:b"] [data-member-remove]').element, "pointerdown", 60);
  firePointer(document, "pointermove", 120);
  firePointer(document, "pointerup", 120);
  expect(w.emitted("update:group")).toHaveLength(emitted);

  const rules: PolicyGroup = { id: "rule", name: "规则", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }, { id: "r2", if: "peak", then: { provider: "b" } }], else: { provider: "c" } };
  const ruleEditor = editor(rules);
  expect(ruleEditor.find("[data-rule-up], [data-rule-down]").exists()).toBe(false);
  await ruleEditor.get('[data-rule="r1"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  expect((last(ruleEditor) as any).rules.map((rule: any) => rule.id)).toEqual(["r2", "r1"]);
  expect((last(ruleEditor) as any).spec_mode).toBe("min");
  await ruleEditor.get("[data-else]").trigger("keydown", { key: "ArrowUp", altKey: true });
  expect(ruleEditor.emitted("update:group")).toHaveLength(1);
  expect(ruleEditor.get("[data-rule-list]").find("[data-else]").exists()).toBe(false);
  expect([...document.querySelectorAll("[data-rule], [data-else]")].map(row => row.getAttribute("data-rule") ?? "else")).toEqual(["r1", "r2", "else"]);
});

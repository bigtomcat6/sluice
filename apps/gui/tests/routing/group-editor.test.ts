// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { mount } from "@vue/test-utils";
import GroupEditor from "../../src/components/routing/GroupEditor.vue";
import { ELSE_MISSING, policyDraftIssues, projectPolicy } from "../../src/composables/usePolicyDraft";
import { decodeConfig, type PolicyGroup } from "../../src/control/config-client";
import { configFixture } from "../config-fixture";
import { peak } from "./policy-harness";

const wrappers: { unmount(): void }[] = [];
afterEach(() => wrappers.splice(0).forEach(w => w.unmount()));
function doc() { const w: any = configFixture(); w.schedules = [peak, { ...peak, id: "night", name: "夜间" }]; return decodeConfig(w); }
const rules = (): PolicyGroup => ({ id: "g", name: "规则", kind: "rules", rules: [{ id: "r1", if: "peak", then: { provider: "a" } }, { id: "r2", if: "night", then: { provider: "b" } }], else: { provider: "c" } });
function editor(group: PolicyGroup) { const w = mount(GroupEditor, { props: { group, document: doc(), disabled: false }, attachTo: document.body }); wrappers.push(w); return w; }
const last = (w: any) => w.emitted("update:group")!.at(-1)![0] as any;

it("reorders rule rows with Alt+Arrow only", async () => {
  const w = editor(rules());
  expect(w.findAll("[data-rule]").map(r => r.attributes("data-rule"))).toEqual(["r1", "r2"]);
  expect(w.find("[data-rule-up], [data-rule-down]").exists()).toBe(false);
  await w.find('[data-rule="r1"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  expect(last(w).rules.map((r: any) => r.id)).toEqual(["r2", "r1"]);
  await w.setProps({ group: last(w) });
  await w.find('[data-rule="r1"]').trigger("keydown", { key: "ArrowUp", altKey: true });
  expect(last(w).rules.map((r: any) => r.id)).toEqual(["r1", "r2"]);
  expect(w.find('[data-rule="r2"] [data-rule-then] option[value="group:g"]').exists()).toBe(false);
});

it("keeps 否则 fixed after the rules, without move or remove, and requires a card", async () => {
  const w = editor({ ...rules(), else: { provider: "" } } as PolicyGroup);
  const rows = [...document.querySelectorAll("[data-rule], [data-else]")].map(e => e.getAttribute("data-rule") ?? "else");
  expect(rows).toEqual(["r1", "r2", "else"]);
  expect(w.find("[data-else] [data-rule-remove]").exists()).toBe(false);
  expect(w.get("[data-else]").attributes("tabindex")).toBeUndefined();
  expect(w.find("[data-else-missing]").text()).toBe(ELSE_MISSING);
  await w.find("[data-else-card]").setValue("provider:b");
  expect(last(w).else).toEqual({ provider: "b" });
  await w.find("[data-add-rule]").trigger("click");
  expect(last(w).rules.at(-1)).toEqual({ id: "r3", if: "peak", then: { provider: "a" } });
  const d = doc(), g = { ...rules(), else: { provider: "" } } as PolicyGroup;
  expect(policyDraftIssues(d, projectPolicy(d, { groups: [g], schedules: [] }), [g])).toEqual([ELSE_MISSING]);
});

it("edits failover members like a route list without attempts", async () => {
  const w = editor({ id: "g", name: "转", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] });
  expect(w.find("[data-attempts]").exists()).toBe(false);
  await w.find('[data-member="provider:a"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  expect(last(w).members).toEqual([{ provider: "b" }, { provider: "a" }]);
  await w.get("[data-open-member-picker]").trigger("click");
  expect(w.findAll("[data-member-add]").map(b => b.attributes("data-member-add"))).toEqual(["provider:c"]);
  await w.find('[data-member-add="provider:c"]').trigger("click");
  expect(last(w).members).toEqual([{ provider: "a" }, { provider: "b" }, { provider: "c" }]);
  await w.find('[data-member="provider:a"] [data-member-remove]').trigger("click");
  expect(last(w).members).toEqual([{ provider: "b" }]);
});

// @vitest-environment jsdom
// R4 regression on the merged main: a shared legacy group cannot change planes
// alone. Reordering it prepares one explicit associated-conversion draft with
// every connected group/route, unresolved member choices and a required
// confirmation; cancel writes nothing and unrelated objects stay untouched.
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { policyHarness } from "./policy-harness";
import { buildConfigPut, configIssues } from "../../src/control/config-client";
import { projectPolicy } from "../../src/composables/usePolicyDraft";

const mounted: ReturnType<typeof policyHarness>[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); });
async function open(nested: boolean) {
  const x = policyHarness("groups", wire => {
    wire.groups = [{ id: "child", name: "子组", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] }];
    if (nested) wire.groups.push({ id: "parent", name: "父组", kind: "rules", rules: [{ id: "r1", if: "peak", then: { group: "child" } }], else: { provider: "c" } });
    wire.groups.push({ id: "unrelated", name: "不相关", kind: "failover", members: [{ provider: "c" }] });
    wire.links[0].model = "small";
    wire.links[0].route = [{ group: nested ? "parent" : "child" }, { provider: "a" }];
  });
  mounted.push(x); await flushPromises();
  expect(x.flow.openGroup("child")).toBe(true); await flushPromises();
  await x.wrapper.get('[data-group-editor="child"] [data-member="provider:a"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  return x;
}

for (const nested of [false, true]) it(`explicit shared legacy conversion saves once and reloads (${nested ? "nested" : "direct"})`, async () => {
  const x = await open(nested);
  expect(x.wrapper.get("[data-conversion-scopes]").text()).toContain("build");
  if (nested) expect(x.wrapper.get("[data-conversion-scopes]").text()).toContain("父组");
  expect(x.flow.projected.value!.groups.find(g => g.id === "unrelated")!.kind).toBe("failover");
  expect((x.flow.projected.value!.groups.find(g => g.id === "unrelated") as { spec_mode?: string }).spec_mode).toBeUndefined();
  expect(await x.flow.apply()).toBe(false);
  while (x.wrapper.find("[data-member-model]").exists()) await x.wrapper.get("[data-member-model]").setValue("small");
  if (nested) await x.wrapper.get("[data-else-model]").setValue("small");
  await x.wrapper.get("[data-conversion-model]").setValue("small");
  expect(configIssues(x.flow.projected.value!)).toEqual([]);
  expect(x.flow.session.value?.conversionConfirmed).toBe(false);
  expect(await x.flow.apply()).toBe(false); // explicit confirmation still required
  await x.wrapper.get("[data-confirm-conversion]").setValue(true);
  const before = x.config.currentDocument.value!;
  expect(buildConfigPut(before, x.flow.projected.value!).router_version).toBe(7);
  expect(x.puts).toHaveLength(0);
  expect(await x.flow.apply()).toBe(true); await flushPromises();
  expect(x.puts).toHaveLength(1);
  expect(x.puts[0].router_version).toBe(7);
  expect(x.config.currentDocument.value!.links[0]).toMatchObject({ spec_mode: "min", route: [{ group: nested ? "parent" : "child" }, { provider: "a", model: "small" }] });
  expect(x.config.currentDocument.value!.groups[0]).toMatchObject({ spec_mode: "min", members: [{ provider: "b", model: "small" }, { provider: "a", model: "small" }] });
  expect((before.groups[0] as { spec_mode?: string }).spec_mode).toBeUndefined();
  // Unrelated legacy objects are still untouched after the write and reload.
  expect((x.config.currentDocument.value!.groups.at(-1) as { spec_mode?: string }).spec_mode).toBeUndefined();
});

it("cancelling the associated conversion leaves all saved data unchanged and sends nothing", async () => {
  const x = await open(true), before = JSON.stringify(x.config.currentDocument.value);
  x.flow.confirmConversion(true);
  x.flow.close(); await flushPromises();
  expect(x.flow.session.value).toBeNull();
  expect(JSON.stringify(x.config.currentDocument.value)).toBe(before);
  expect(x.puts).toHaveLength(0);
});

it("projects only related route spec_mode/cards, preserving unrelated fields on a refreshed revision", async () => {
  const x = await open(true);
  const latest = structuredClone(x.config.currentDocument.value!);
  latest.links[0]!.attempts = 4;
  latest.links[0]!.model = "big";
  expect(projectPolicy(latest, x.flow.session.value!).links[0]).toMatchObject({ attempts: 4, model: "big", spec_mode: "min" });
  expect(x.puts).toHaveLength(0);
});

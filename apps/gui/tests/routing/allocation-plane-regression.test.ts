// @vitest-environment jsdom
// A legacy route or group that statically reaches an allocation group must
// keep that execution plane on an ordinary reorder. Allocation `mode` is not a
// spec_mode, and the instance plane may not nest inside it. A new route may
// still choose legacy explicitly, which must keep allocation candidates
// visible instead of falling back to the new-route min default.
import { afterEach, expect, it } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import TargetArea from "../../src/components/routing/TargetArea.vue";
import { v5Capabilities } from "../capability-fixture";
import { policyHarness } from "./policy-harness";
import { routeHarness } from "./harness";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => {
  mounted.splice(0).forEach(x => x.wrapper.unmount());
  localStorage.clear();
  document.body.replaceChildren();
});

function allocationWire(wire: any) {
  wire.groups = [{ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }];
}
const v5 = () => new Response(JSON.stringify(v5Capabilities));
function mountTarget(x: ReturnType<typeof routeHarness>, routeId: string) {
  const w = mount(TargetArea, { props: { flow: x.flow, document: x.flow.document.value!, routeId, debounce: 0 }, attachTo: document.body });
  mounted.push({ wrapper: w });
  return w;
}

it("creates an explicit legacy route for an allocation group and reloads its mode", async () => {
  const x = routeHarness({ change: allocationWire, capabilities: v5 });
  mounted.push(x); await flushPromises();
  expect(x.flow.open("", "new")).toBe(true); await flushPromises();
  x.flow.edit.value!.intent.name = "alloc-route";
  x.flow.edit.value!.intent.model = "big";
  await flushPromises();
  const w = mountTarget(x, "");
  expect((w.get("[data-route-mode]").element as HTMLSelectElement).value).toBe("min");
  await w.get("[data-route-mode]").setValue("legacy");
  expect(x.flow.edit.value!.intent.spec_mode).toBeNull();
  // The explicit legacy draft keeps allocation groups in the candidate pool.
  expect(w.find('[data-pool="seq"]')).not.toBeNull();
  await w.get('[data-pool="seq"] [data-add]').trigger("click");
  expect(x.flow.edit.value!.intent.route).toEqual([{ group: "seq" }]);
  expect(x.flow.changes.value!.block).toBe("");
  await x.flow.apply(); await flushPromises();
  const put = JSON.parse(x.calls.find(c => c.method === "PUT")!.body!);
  expect(put.router_version).toBe(6);
  const created = put.links.find((l: any) => l.id === "alloc-route");
  expect(created).toMatchObject({ id: "alloc-route", route: [{ group: "seq" }] });
  expect(created).not.toHaveProperty("spec_mode");
  expect(put.groups).toEqual([{ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }]);
  // Re-read the same wire: neither the new route nor the allocation group
  // changed execution plane.
  const saved = x.flow.document.value!;
  expect(saved.links.find(l => l.id === "alloc-route")).not.toHaveProperty("spec_mode");
  expect(saved.groups[0]).toMatchObject({ kind: "allocation", mode: "sequential" });
  expect(saved.groups[0]).not.toHaveProperty("spec_mode");
});

it("reorders an existing allocation route without converting it to min", async () => {
  const x = routeHarness({ change: w => { allocationWire(w); w.links[0].route = [{ group: "seq" }, { provider: "a" }]; }, capabilities: v5 });
  mounted.push(x); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(true); await flushPromises();
  const w = mountTarget(x, "build");
  expect([...document.querySelectorAll("[data-list-row]")].map(e => e.getAttribute("data-list-row"))).toEqual(["seq", "a"]);
  await w.get('[data-list-row="seq"] [data-down]').trigger("click");
  expect(x.flow.edit.value!.intent.spec_mode).toBeUndefined();
  expect(x.flow.edit.value!.intent.route).toEqual([{ provider: "a" }, { group: "seq" }]);
  expect(x.flow.changes.value!.block).toBe("");
  await x.flow.apply(); await flushPromises();
  const put = JSON.parse(x.calls.find(c => c.method === "PUT")!.body!);
  expect(put.links.find((l: any) => l.id === "build")).not.toHaveProperty("spec_mode");
  expect(put.groups).toEqual([{ id: "seq", name: "顺序", kind: "allocation", mode: "sequential", members: [{ provider: "a" }] }]);
  const saved = x.flow.document.value!.links.find(l => l.id === "build")!;
  expect(saved).not.toHaveProperty("spec_mode");
  expect(saved.route).toEqual([{ provider: "a" }, { group: "seq" }]);
  expect(x.flow.document.value!.groups[0]).toMatchObject({ kind: "allocation", mode: "sequential" });
});

it("reorders a legacy outer group with an allocation child without converting it", async () => {
  const x = policyHarness("groups", w => {
    allocationWire(w);
    w.groups.push({ id: "outer", name: "外层", kind: "failover", members: [{ group: "seq" }, { provider: "b" }] });
    w.links[0].model = "small";
    w.links[0].route = [{ group: "outer" }];
  }, {}, { capabilities: v5 });
  mounted.push(x); await flushPromises();
  expect(x.flow.openGroup("outer")).toBe(true); await flushPromises();
  await x.wrapper.get('[data-group-editor="outer"] [data-member="group:seq"]').trigger("keydown", { key: "ArrowDown", altKey: true });
  const draft = x.flow.session.value!.groups.find(g => g.id === "outer")!;
  expect(draft).not.toHaveProperty("spec_mode");
  expect((draft as any).members).toEqual([{ provider: "b" }, { group: "seq" }]);
  expect(x.flow.issues.value).toEqual([]);
  expect(await x.flow.apply()).toBe(true); await flushPromises();
  const put = x.puts[0];
  expect(put.links[0]).not.toHaveProperty("spec_mode");
  expect(put.groups.find((g: any) => g.id === "outer")).not.toHaveProperty("spec_mode");
  expect(put.groups.find((g: any) => g.id === "seq")).toMatchObject({ kind: "allocation", mode: "sequential" });
  const saved = x.config.currentDocument.value!;
  expect(saved.groups.find(g => g.id === "outer")).not.toHaveProperty("spec_mode");
  expect(saved.groups.find(g => g.id === "seq")).toMatchObject({ kind: "allocation", mode: "sequential" });
});

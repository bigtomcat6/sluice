// @vitest-environment jsdom
// F1 capability gate: route and policy writes open only after the current
// connection has proved the exact v4 capability contract.
import { afterEach, expect, it } from "vitest";
import { flushPromises } from "@vue/test-utils";
import { q, routeHarness } from "./harness";
import { policyHarness } from "./policy-harness";
import { v1Capabilities, v2Capabilities, v2Statuses, v3Capabilities, v4Capabilities } from "../capability-fixture";

const mounted: { wrapper: { unmount(): void } }[] = [];
afterEach(() => { mounted.splice(0).forEach(x => x.wrapper.unmount()); localStorage.clear(); document.body.replaceChildren(); });
function deferred<T>() { let resolve!: (value: T) => void; const promise = new Promise<T>(r => resolve = r); return { promise, resolve }; }
function v4() { return new Response(JSON.stringify(v4Capabilities)); }
function epoch(generation: number) {
  return { generation, server_epoch: `${generation}`.repeat(8) + "-0000-4000-8000-" + `${generation}`.repeat(12) };
}
function shift(x: { state: { value: any } }, generation = 2) {
  const next = structuredClone(x.state.value.snapshot), identity = epoch(generation);
  next.server_epoch = identity.server_epoch;
  next.sequence = String(Number(next.sequence) + 1);
  x.state.value = { ...x.state.value, ...identity, snapshot: next };
}
const capabilityCalls = (calls: { url: string }[]) => calls.filter(c => c.url.endsWith("/failover/capabilities")).length;
const putCalls = (calls: { method: string }[]) => calls.filter(c => c.method === "PUT").length;

it.each([
  ["v1", () => new Response(JSON.stringify(v1Capabilities))],
  ["v2", () => new Response(JSON.stringify(v2Capabilities))],
  ["v3", () => new Response(JSON.stringify(v3Capabilities))],
  ["unknown version", () => new Response(JSON.stringify({ ...v4Capabilities, version: 5 }))],
  ["missing limits", () => new Response(JSON.stringify({ version: 4, max_attempts: 4, default_attempts: 2, retryable_statuses: v2Statuses }))],
  ["wrong limits", () => new Response(JSON.stringify({ ...v4Capabilities, limits: { ...v4Capabilities.limits, max_concurrency: 2048 } }))],
  ["wrong status set", () => new Response(JSON.stringify({ ...v4Capabilities, retryable_statuses: v2Statuses.slice(0, -1) }))],
  ["http failure", () => new Response("", { status: 503 })],
])("fail closed when capabilities are %s", async (_name, capabilities) => {
  const x = routeHarness({ capabilities }); mounted.push(x); await flushPromises();
  expect(capabilityCalls(x.calls)).toBe(1);
  expect(x.flow.open("build", "switch")).toBe(false);
  expect(x.flow.message.value).not.toBe("");
  await x.flow.apply();
  await flushPromises();
  expect(putCalls(x.calls)).toBe(0);
});

it("opens and submits an unchanged-safe route only after exact v4 is verified", async () => {
  const x = routeHarness(); mounted.push(x); await flushPromises();
  expect(capabilityCalls(x.calls)).toBe(1);
  expect(x.flow.open("build", "switch")).toBe(true);
  x.flow.edit.value!.intent.attempts = 3;
  await x.flow.apply(); await flushPromises();
  expect(putCalls(x.calls)).toBe(1);
});

it("keeps a pending capability probe closed without silently writing", async () => {
  const pending = deferred<Response>();
  const x = routeHarness({ capabilities: () => pending.promise }); mounted.push(x); await flushPromises();
  expect(capabilityCalls(x.calls)).toBe(1);
  expect(x.flow.open("build", "switch")).toBe(false);
  expect(x.flow.message.value).toContain("验证");
  await x.flow.apply(); await flushPromises();
  expect(putCalls(x.calls)).toBe(0);
  pending.resolve(v4()); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(true);
});

it("ignores a late capability answer from a replaced connection identity", async () => {
  const first = deferred<Response>(), second = deferred<Response>();
  let reads = 0;
  const x = routeHarness({ capabilities: () => ++reads === 1 ? first.promise : second.promise }); mounted.push(x); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(false);
  shift(x); await flushPromises();
  expect(capabilityCalls(x.calls)).toBe(2);
  first.resolve(v4()); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(false);
  second.resolve(new Response(JSON.stringify(v2Capabilities))); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(false);
  expect(x.flow.message.value).toContain("v4");
});

it("rechecks the submit entry after identity change even when the UI was open", async () => {
  const pending = deferred<Response>();
  let reads = 0;
  const x = routeHarness({ capabilities: () => ++reads === 1 ? v4() : pending.promise }); mounted.push(x); await flushPromises();
  expect(x.flow.open("build", "switch")).toBe(true);
  x.flow.edit.value!.intent.attempts = 4;
  shift(x); await flushPromises();
  await x.flow.apply(); await flushPromises();
  expect(putCalls(x.calls)).toBe(0);
  expect(x.flow.message.value).toContain("验证");
  pending.resolve(new Response(JSON.stringify(v2Capabilities))); await flushPromises();
  await x.flow.apply(); await flushPromises();
  expect(putCalls(x.calls)).toBe(0);
  expect(x.flow.message.value).toContain("v4");
});

it("blocks attempt changes in the target area while capability proof is not current", async () => {
  const pending = deferred<Response>();
  let reads = 0;
  const x = routeHarness({ capabilities: () => ++reads === 1 ? v4() : pending.promise }); mounted.push(x); await flushPromises();
  q('[data-row="build"] .region [data-card="target"]')!.click(); await flushPromises();
  expect(x.flow.edit.value).not.toBeNull();
  shift(x); await flushPromises();
  q('[data-attempts="4"]')!.click(); await flushPromises();
  expect(x.flow.edit.value!.intent.attempts).toBeUndefined();
});

it("gates group and schedule starts, deletes and applies on the same exact v4 proof", async () => {
  const groups = policyHarness("groups", w => {
    w.groups = [{ id: "pair", name: "两个", kind: "failover", members: [{ provider: "a" }, { provider: "b" }] }];
    w.links[0].model = "small";
    w.links[0].route = [{ group: "pair" }];
  }, {}, { capabilities: () => new Response(JSON.stringify(v2Capabilities)) });
  mounted.push(groups); await flushPromises();
  expect(groups.flow.capabilitiesReady.value).toBe(false);
  expect(groups.flow.capabilityReason.value).toContain("v4");
  expect(groups.config.currentDocument.value).not.toBeNull();
  expect(groups.flow.newGroup("failover")).toBe(false);
  expect(groups.flow.openGroup("pair")).toBe(false);
  expect(await groups.flow.remove("group", "pair")).toBe(false);
  expect(groups.flow.message.value).toContain("v4");
  expect(groups.puts).toHaveLength(0);

  const schedules = policyHarness("schedules", undefined, {}, { capabilities: () => new Response(JSON.stringify(v2Capabilities)) });
  mounted.push(schedules); await flushPromises();
  expect(schedules.flow.newSchedule()).toBe(false);
  expect(schedules.flow.openSchedule("peak")).toBe(false);
  expect(await schedules.flow.remove("schedule", "peak")).toBe(false);
  expect(schedules.flow.message.value).toContain("v4");
  expect(schedules.puts).toHaveLength(0);
});

it("rechecks group and schedule writes after an identity change", async () => {
  const pending = deferred<Response>();
  let reads = 0;
  const x = policyHarness("groups", w => {
    w.groups = [{ id: "pair", name: "两个", kind: "failover", members: [{ provider: "a" }] }];
    w.links[0].route = [{ group: "pair" }];
  }, {}, { capabilities: () => ++reads === 1 ? v4() : pending.promise });
  mounted.push(x); await flushPromises();
  expect(x.flow.openGroup("pair")).toBe(true);
  const session = x.flow.session.value!;
  x.flow.updateGroup({ ...session.groups[0]!, name: "改名" });
  expect(x.flow.changed.value).toBe(true);
  shift(x); await flushPromises();
  expect(await x.flow.apply()).toBe(false);
  await flushPromises();
  expect(x.puts).toHaveLength(0);
  expect(x.flow.message.value).toContain("验证");
  pending.resolve(new Response(JSON.stringify(v2Capabilities))); await flushPromises();
  expect(await x.flow.apply()).toBe(false);
  await flushPromises();
  expect(x.puts).toHaveLength(0);
  expect(x.flow.message.value).toContain("v4");
});

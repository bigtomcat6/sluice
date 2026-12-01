// @vitest-environment jsdom
// useRouteDraft against the version 5 contract: PUT without selections, then
// pin with the revision the PUT returned; legacy local stashes are dropped.
import { afterEach, expect, it } from "vitest";
import { defineComponent, h, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { useConfiguration } from "../src/composables/useConfiguration";
import { LEGACY_STASH_TEXT, useRouteDraft } from "../src/composables/useRouteDraft";
import { useOperationNotice } from "../src/composables/useOperationNotice";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { storageKey } from "../src/routepure";
import { PIN_FAILED } from "../src/routing/apply";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { v4Capabilities } from "./capability-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); localStorage.clear(); });
const NEW_REV = "b".repeat(64);
function pinReceipt(provider: string | null) {
  return JSON.stringify({ endpoint: "build", previous: "a", current: provider ?? "a", changed: true, generation: 3, selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: provider ? { provider, pinned_at: "2026-11-05T01:00:00Z", expires_at: null } : null });
}
function setup(options: { pinStatus?: number } = {}) {
  let wire: any = configFixture();
  wire.providers[1].models.push({ model: "big" });
  const snap = fixture(); snap.config_revision = wire.revision; snap.settings.config_path = "/fake/v5";
  snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big" };
  snap.selections[0] = { ...snap.selections[0], endpoint: "build", current: "a" };
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  const calls: { url: string; method: string; body?: string }[] = [];
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, method: init.method, body: init.body });
    if (url.endsWith("/failover/capabilities")) return new Response(JSON.stringify(v4Capabilities));
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    if (url.endsWith("/selection")) {
      if (options.pinStatus) return new Response('{"error":{"code":"config_revision_conflict"}}', { status: options.pinStatus });
      return new Response(pinReceipt(init.method === "DELETE" ? null : JSON.parse(init.body!).provider));
    }
    const put = JSON.parse(init.body!);
    wire = { ...wire, revision: NEW_REV, links: put.links };
    return new Response(JSON.stringify({ revision: NEW_REV, warnings: [], selections: { build: { provider: "a", generation: 2, changed: false } } }));
  };
  let flow!: ReturnType<typeof useRouteDraft>, notice!: ReturnType<typeof useOperationNotice>;
  const w = mount(defineComponent({ setup() {
    notice = useOperationNotice(); const config = useConfiguration(state, fetch, notice); flow = useRouteDraft(state, config, fetch, notice);
    return () => h("div");
  } })); wrappers.push(w);
  const publish = (revision: string, pin: string | null) => {
    const next = structuredClone(state.value.snapshot!); next.sequence = String(Number(next.sequence) + 1); next.config_revision = revision;
    next.selections[0].routing = { plan: [{ provider: "a", source: [{ kind: "route", index: 0 }] }], attempts: 2, pin: pin ? { provider: pin, pinned_at: "2026-11-05T01:00:00Z", expires_at: null } : null, primary: { provider: pin ?? "a", by: pin ? "pin" : "plan" }, unavailable: [], next_change: null, schedule_errors: [] };
    state.value = { ...state.value, snapshot: next };
  };
  return { calls, publish, get flow() { return flow; }, get notice() { return notice; } };
}

it("discards a legacy stashed draft once and never PUTs it", async () => {
  localStorage.setItem(storageKey("/fake/v5"), JSON.stringify({ stash: { "build:switch": { at: 1, intent: { model: "small", provider: "b", targetGroup: null } } }, recent: {}, deleted: [] }));
  const x = setup(); await flushPromises();
  expect(x.flow.notice.value).toBe(LEGACY_STASH_TEXT);
  expect(x.flow.local.value.stash).toEqual({});
  expect(JSON.parse(localStorage.getItem(storageKey("/fake/v5"))!).stash).toEqual({});
  wrappers.splice(0).forEach(w => w.unmount());
  const again = setup(); await flushPromises();
  expect(again.flow.notice.value).toBe("");
  expect(again.calls.filter(c => c.method === "PUT")).toHaveLength(0);
});

it("a pin-only change publishes no configuration and pins with the current revision", async () => {
  const x = setup(); await flushPromises();
  x.flow.open("build", "switch"); x.flow.edit.value!.intent.pin = "b";
  expect(x.flow.changes.value?.items).toEqual(["置顶 b"]);
  await x.flow.apply(); await flushPromises();
  expect(x.calls.filter(c => c.method !== "GET").map(c => [c.method, c.url.replace(/^.*\/api\/v3\//, "")])).toEqual([["POST", "endpoints/build/selection"]]);
  expect(JSON.parse(x.calls.find(c => c.method === "POST")!.body!)).toEqual({ provider: "b", config_revision: "a".repeat(64) });
  x.publish("a".repeat(64), "b"); await flushPromises();
  expect(x.notice.current.value?.text).toBe("build 已置顶 b，新的一轮对话从现在起走它。");
  expect(x.flow.edit.value).toBeNull();
});

it("PUTs the list first, then pins with the revision the PUT returned", async () => {
  const x = setup(); await flushPromises();
  x.flow.open("build", "switch"); Object.assign(x.flow.edit.value!.intent, { route: [{ provider: "b" }, { provider: "a" }], attempts: 3, pin: "a" });
  await x.flow.apply(); await flushPromises();
  const writes = x.calls.filter(c => c.method !== "GET");
  expect(writes.map(c => c.method)).toEqual(["PUT", "POST"]);
  expect(JSON.parse(writes[0].body!).links[0]).toMatchObject({ route: [{ provider: "b" }, { provider: "a" }], attempts: 3 });
  expect(JSON.parse(writes[0].body!)).not.toHaveProperty("selections");
  expect(JSON.parse(writes[1].body!).config_revision).toBe(NEW_REV);
  x.publish(NEW_REV, null); await flushPromises();
  expect(x.flow.busy.value).toBe(true);
  x.publish(NEW_REV, "a"); await flushPromises();
  expect(x.notice.current.value?.text).toBe("build 的修改已生效。已置顶 a，新的一轮对话从现在起走它。");
});

it("says the configuration applied but the pin did not when the pin is refused", async () => {
  const x = setup({ pinStatus: 409 }); await flushPromises();
  x.flow.open("build", "switch"); Object.assign(x.flow.edit.value!.intent, { attempts: 1, pin: "b" });
  await x.flow.apply(); await flushPromises();
  x.publish(NEW_REV, null); await flushPromises();
  expect(x.notice.current.value?.text).toContain(`${PIN_FAILED}：配置在置顶前又被别处改过`);
  expect(x.notice.current.value?.text).toContain("build 的修改已生效。");
});

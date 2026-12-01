// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { defineComponent, h, shallowRef } from "vue";
import { flushPromises, mount } from "@vue/test-utils";
import { useConfiguration } from "../src/composables/useConfiguration";
import { useRouteDraft } from "../src/composables/useRouteDraft";
import { useOperationNotice } from "../src/composables/useOperationNotice";
import { emptyState, type ConnectionState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import Routes from "../src/pages/Routes.vue";
import { decodeConfig } from "../src/control/config-client";
import { review } from "../src/routepure";
import { readFileSync } from "node:fs";
import { configFixture } from "./config-fixture";
import { fixture } from "./fake-control";
import { v4Capabilities } from "./capability-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
function deferred<T>() { let resolve!: (value: T) => void; const promise = new Promise<T>(r => resolve = r); return { promise, resolve }; }
function setup(warnings: string[] = []) {
  let wire = configFixture();
  const snap = fixture(); snap.config_revision = wire.revision; snap.settings.config_path = "/fake/A";
  snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big" };
  snap.selections[0] = { ...snap.selections[0], endpoint: "build", current: "a" };
  const state = shallowRef<ConnectionState>({ ...emptyState(), phase: "connected", generation: 1, snapshot: snap });
  let putStatus = 200, putHold: ReturnType<typeof deferred<void>> | undefined, holdReads = false;
  const reads: ReturnType<typeof deferred<Response>>[] = [], writes: any[] = [];
  const fetch: FetchLike = async (_url, init) => {
    if (_url.endsWith("/failover/capabilities")) return new Response(JSON.stringify(v4Capabilities));
    if (init.method === "GET") {
      if (holdReads) { const read = deferred<Response>(); reads.push(read); return read.promise; }
      return new Response(JSON.stringify(wire));
    }
    const put = JSON.parse(init.body!); writes.push(put); await putHold?.promise;
    if (putStatus !== 200) return new Response("", { status: putStatus });
    wire = { ...wire, router_version: put.router_version, revision: "b".repeat(64), links: put.links };
    return new Response(JSON.stringify({ revision: wire.revision, warnings, selections: {} }));
  };
  let config!: ReturnType<typeof useConfiguration>, flow!: ReturnType<typeof useRouteDraft>, notice!: ReturnType<typeof useOperationNotice>;
  const w = mount(defineComponent({ setup() {
    notice = useOperationNotice(); config = useConfiguration(state, fetch, notice); flow = useRouteDraft(state, config, fetch, notice);
    return () => h(Routes, { document: flow.document.value, flow, disabled: !config.currentDocument.value, blockedReason: "", canStart: false });
  } }), { attachTo: document.body }); wrappers.push(w);
  function update(change: (s: NonNullable<ConnectionState["snapshot"]>) => void, generation = state.value.generation) {
    const next = structuredClone(state.value.snapshot!); next.sequence = String(Number(next.sequence) + 1); change(next);
    state.value = { ...state.value, generation, snapshot: next };
  }
  return { w, state, writes, reads, get config() { return config; }, get flow() { return flow; }, get notice() { return notice; },
    get wire() { return wire; }, replace(next: typeof wire) { wire = next; }, update,
    holdPut() { putHold = deferred<void>(); return () => putHold!.resolve(); }, conflict() { putStatus = 409; holdReads = true; },
    answer(index: number, doc = wire, status = 200) { reads[index].resolve(new Response(JSON.stringify(doc), { status })); } };
}
afterEach(() => { wrappers.splice(0).forEach(w => { if (w.exists()) w.unmount(); }); document.body.replaceChildren(); document.querySelectorAll("style[data-c7-review]").forEach(s => s.remove()); localStorage.clear(); vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers(); });

for (const caller of ["route", "model"] as const) {
  it.each([
    [null, "build 的生效列表为空，当前选择已清空"],
    ["\u001b[31m供\u001b[0m应\n商\u200b", "build 的当前提供商已不在生效列表里，已切到 供应商"],
  ])(`C7 ${caller} warning uses the matched snapshot's sanitized provider %s`, async (provider, expected) => {
    const x = setup(["selection_changed:build"]); await flushPromises();
    if (caller === "route") {
      x.flow.open("build", "route"); x.flow.edit.value!.intent.removeModels = ["small"]; await x.flow.apply();
      x.update(s => { s.config_revision = x.wire.revision; s.selections[0].current = provider; }); await flushPromises();
    } else {
      x.config.open("model", "big"); const draft = structuredClone(x.config.document.value!); draft.models[0].name = "Updated";
      const saving = x.config.save(draft, {});
      await flushPromises();
      // A receipt plus GET is not success until this snapshot publishes the revision.
      expect(x.notice.current.value?.error === false).toBe(false);
      x.update(s => { s.config_revision = x.wire.revision; s.selections[0].current = provider; });
      await saving; await flushPromises();
    }
    expect(x.notice.current.value?.text).toBe(caller === "route" ? `build 的修改已生效。${expected}。` : `配置已保存；${expected}`);
    expect(x.writes).toHaveLength(1);
  });
}

it("F1 a pending A draft closes on replacement config B with identical IDs, and never projects, stashes or applies into B", async () => {
  const x = setup(); await flushPromises(); x.flow.open("build", "switch"); x.flow.edit.value!.intent.model = "small";
  const release = x.holdPut(); void x.flow.apply(); await flushPromises(); expect(x.flow.busy.value).toBe(true);
  x.update(s => { s.settings.config_path = "/fake/B"; s.server_epoch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"; }, 2); await flushPromises();
  expect(x.flow.edit.value).toBeNull(); expect(x.flow.projected.value).toBeNull(); expect(x.flow.busy.value).toBe(false);
  release(); await flushPromises(); x.flow.exit(); await x.flow.apply();
  expect(x.writes).toHaveLength(1); expect(localStorage.getItem("model-router:c7:/fake/B")).toBeNull();
  expect(x.flow.open("build", "switch")).toBe(true); expect(x.flow.edit.value!.intent).toEqual({});
});

it("F2 review blocks an invalid current-model removal even before a draft's queued rebase", () => {
  const base = decodeConfig(configFixture()); base.links[0].model = "small";
  expect(review(base, "build", { removeModels: ["small"] }, "b").block).toContain("当前模型");
});

it.each(["timeout", "identity"])("F3 an orphaned delete editor closes when its unconfirmed wait ends by %s without false success", async reason => {
  vi.useFakeTimers(); const x = setup(); await flushPromises(); x.flow.open("build", "route"); void x.flow.apply(true); await flushPromises();
  expect(x.flow.document.value!.links).toEqual([]); expect(x.flow.busy.value).toBe(true);
  if (reason === "timeout") await vi.advanceTimersByTimeAsync(5000);
  else x.update(s => { s.server_epoch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"; }, 2);
  await flushPromises(); expect(x.flow.busy.value).toBe(false); expect(x.flow.edit.value).toBeNull();
  expect(x.w.find("[data-route-overlay]").exists()).toBe(false); expect(x.notice.current.value?.error).toBe(true);
  x.update(s => { s.config_revision = "b".repeat(64); s.endpoints = []; s.selections = []; }); await flushPromises();
  expect(x.flow.edit.value).toBeNull(); expect(x.notice.current.value?.text).not.toContain("已删除");
});

it("F5 conflict refresh keeps Apply/stash busy through the effective SSE GET and ignores its late superseded predecessor", async () => {
  const x = setup(); await flushPromises(); x.flow.open("build", "switch"); x.flow.edit.value!.intent.model = "small"; x.conflict();
  void x.flow.apply(); await flushPromises(); expect(x.reads).toHaveLength(1);
  void x.flow.apply(); await flushPromises(); x.flow.exit(); expect(x.writes).toHaveLength(1); expect(x.flow.edit.value).not.toBeNull(); expect(x.flow.busy.value).toBe(true);
  const latest = structuredClone(x.wire); latest.revision = "c".repeat(64); latest.models[0].name = "Elsewhere";
  x.update(s => { s.config_revision = latest.revision; }); await flushPromises(); expect(x.reads).toHaveLength(2);
  x.answer(0); await flushPromises(); expect(x.flow.busy.value).toBe(true); expect(x.flow.message.value).not.toContain("重新加载失败");
  x.answer(1, latest); await flushPromises(); expect(x.flow.busy.value).toBe(false); expect(x.flow.message.value).toContain("请再看一眼再点生效");
  expect(x.flow.document.value!.models[0].name).toBe("Elsewhere"); expect(x.flow.projected.value!.route!.model).toBe("small"); expect(x.writes).toHaveLength(1);
});

it("F5 a conflict GET completing after config replacement cannot overwrite a newer editor's message", async () => {
  const x = setup(); await flushPromises(); x.flow.open("build", "switch"); x.flow.edit.value!.intent.model = "small"; x.conflict(); void x.flow.apply(); await flushPromises();
  x.update(s => { s.settings.config_path = "/fake/B"; }, 2); await flushPromises();
  expect(x.flow.edit.value).toBeNull(); x.answer(1); await flushPromises();
  expect(x.flow.open("build", "route")).toBe(true); x.flow.message.value = "new edit feedback";
  x.answer(0); await flushPromises(); expect(x.flow.message.value).toBe("new edit feedback"); expect(x.flow.busy.value).toBe(false);
});

it.each(["Escape", "暂存", "丢弃"])("F7 new-row %s restores the still-mounted header opener after the row unmounts", async action => {
  const x = setup(); await flushPromises(); const opener = x.w.get<HTMLButtonElement>("[data-new-route]"); opener.element.focus(); await opener.trigger("click"); await flushPromises();
  const input = x.w.get<HTMLInputElement>("[data-route-name]"); expect(document.activeElement).toBe(input.element); await input.setValue("fresh");
  if (action === "Escape") await input.trigger("keydown", { key: "Escape" });
  else { const close = x.w.findAll<HTMLButtonElement>(".bar button").find(b => b.text() === action)!; close.element.focus(); await close.trigger("click"); }
  await flushPromises(); expect(x.w.find(".new-row").exists()).toBe(false); expect(document.activeElement).toBe(opener.element); expect(x.writes).toHaveLength(0);
});

it("F7 empty-state creation restores its own opener, not the header button", async () => {
  const x = setup(); await flushPromises(); const d = structuredClone(x.wire); d.links = []; x.replace(d); await x.config.reload(); await flushPromises();
  const opener = x.w.get<HTMLButtonElement>(".empty-state button"); opener.element.focus(); await opener.trigger("click"); await flushPromises();
  await x.w.get("[data-route-name]").trigger("keydown", { key: "Escape" }); await flushPromises();
  expect(x.w.find(".new-row").exists()).toBe(false); expect(document.activeElement).toBe(opener.element);
});

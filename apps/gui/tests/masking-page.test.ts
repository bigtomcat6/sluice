import type { Snapshot } from "../src/control/api/schema";
// @vitest-environment jsdom
import { expect, it } from "vitest";
import { defineComponent, h, shallowRef } from "vue";
import { mount, flushPromises } from "@vue/test-utils";
import { useMasking } from "../src/composables/useMasking";
import Masking from "../src/pages/Masking.vue";
import { emptyState } from "../src/control/state/store";
import type { FetchLike } from "../src/control/api/client";
import { fixture } from "./fake-control";
import { record, summary } from "./control/privacy-fixtures";
import { reply, barrier } from "./privacy-harness";
import App from "../src/App.vue";
import { fakeControl } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";
import type { TrayModel } from "../src/transport/tray";
export function harness(fetch: FetchLike) {
  const state = shallowRef({ ...emptyState(), phase: "connected" as const, generation: 1, snapshot: fixture() });
  let p!: ReturnType<typeof useMasking>;
  const w = mount(defineComponent({ setup() { p = useMasking(state, fetch); return () => h(Masking, { controller: p, snapshot: { providers: [{ id: "actual-provider", name: "actual-provider" }, { id: "draft-provider", name: "draft-provider" }], endpoints: [{ id: "actual-link", models: ["public-model"] }] } as unknown as Snapshot }); } }));
  const click = async (label: string) => { const b = w.findAll("button").find(b => b.text() === label); if (!b) throw Error("missing safe control"); await b.trigger("click"); await flushPromises(); };
  return { w, state, get p() { return p; }, click };
}
it("masking page filters and partial coverage", async () => {
  const urls: string[] = [];
  const x = harness(async url => { urls.push(url); return reply(url.includes("/summary") ? { ...summary(), dropped: 3, by_kind: { TOKEN: 2 } } : { records: [{ ...record(), provider: "actual-provider", link: "actual-link", model: "public-model" }], next_cursor: "cursor-1", coverage: "partial", truncated: true }); });
  try {
    await flushPromises(); expect(x.w.get("[data-masking-coverage]").text()).toBe("部分覆盖 · 丢失 3 条 · 已截断"); expect(x.w.text()).toContain("10月"); expect(x.w.text()).toContain("汇总包含全部目标");
    for (const days of [1, 7, 30]) { await x.w.get(`[data-segment-value="${days}"]`).trigger("click"); await flushPromises(); expect(urls.some(u => u.includes(`days=${days}`))).toBe(true); }
    for (const [key, value] of Object.entries({ provider: "actual-provider", link: "actual-link", model: "public-model", kind: "TOKEN", by: "rule", action: "warn" })) { await x.w.get(`[name="${key}"]`).setValue(value); await flushPromises(); }
    await x.click("刷新"); await x.click("下一页");
    expect(urls.some(u => ["cursor=cursor-1", "provider=actual-provider", "link=actual-link", "model=public-model", "kind=TOKEN", "by=rule", "action=warn"].every(v => u.includes(v)))).toBe(true);
    expect(x.p.records.value.length).toBe(1);
    expect(x.w.text().includes("actual-provider") && x.w.text().includes("public-model")).toBe(true);
  } finally { x.w.unmount(); }
});
it("masking unknown is not zero", async () => {
  const x = harness(async () => { throw Error("synthetic"); });
  try { await flushPromises(); expect(x.w.get("[data-masking-coverage]").text()).toContain("覆盖情况不可用"); const cards = x.w.findAll('[data-masking-count-card]'); expect(cards).toHaveLength(4); expect(cards.every(n => n.text().startsWith("未知"))).toBe(true); } finally { x.w.unmount(); }
});
it("masking clear and stale response", async () => {
  const delayed = barrier<Response>(); let cleared = false;
  const x = harness(async url => url.endsWith("/r1") ? delayed.promise : url.endsWith("/clear") ? (cleared = true, reply(summary())) : reply(url.includes("/summary") ? summary() : { records: cleared ? [] : [record()], next_cursor: "", coverage: "partial", truncated: false }));
  try {
    await flushPromises(); const opening = x.p.open("r1"); await flushPromises(); await x.p.clear(); delayed.resolve(reply(record())); await opening; await flushPromises();
    expect(cleared && x.p.detail.value === null && x.p.records.value.length === 0).toBe(true);
    await x.p.refresh(); x.state.value = { ...x.state.value, generation: 2 }; await flushPromises(); expect(x.p.detail.value === null).toBe(true);
  } finally { x.w.unmount(); }
});
it("cursor paging keeps the committed filters until refresh and accepts all filters again", async () => {
  let pages = 0; const queries: URLSearchParams[] = [];
  const x = harness(async url => {
    if (url.includes("/summary")) return reply(summary());
    queries.push(new URL(url).searchParams); pages++;
    return reply({ records: [{ ...record(), id: `r${pages}` }], next_cursor: pages === 1 ? "c1" : "", coverage: "complete", truncated: false });
  });
  try {
    await flushPromises(); x.p.query.provider = "draft-provider"; await x.click("下一页");
    expect(x.p.records.value.map(r => r.id).join(",") === "r1,r2" && !queries[1].has("provider") && queries[1].get("cursor") === "c1").toBe(true);
    await x.w.get('[name="by"]').setValue("rule"); await x.w.get('[name="by"]').setValue(""); await flushPromises();
    expect(pages === 4 && !queries[3].has("by") && queries[3].get("provider") === "draft-provider").toBe(true);
  } finally { x.w.unmount(); }
});
it("App preserves one connection and blocks lifecycle operations during a scoped read, then clears hidden details and cleans up on navigation", async () => {
  const snap = fixture(); snap.core = { pid: 123, started_at: 123, version: "dev", commit: "none", test: true, state: "running" };
  const control = fakeControl(snap), core = fakeCore(coreState({ kind: "running" })), original = control.transport.fetch, pending = barrier<Response>();
  let signal: AbortSignal | undefined, trayState: TrayModel | undefined;
  control.transport.fetch = async (url, i) => {
    if (url.endsWith('/payload')) { signal = i.signal; return pending.promise; }
    if (url.endsWith('/records/r1')) return reply(record());
    if (url.includes('/masking/summary')) return reply(summary());
    if (url.includes('/masking/records?')) return reply({ records: [record()], next_cursor: '', coverage: 'partial', truncated: false });
    return original(url, i);
  };
  const visibility = Object.getOwnPropertyDescriptor(document, "visibilityState");
  const w = mount(App, { props: { transport: control.transport, coreIpc: core.ipc, trayIpc: { update: async model => { trayState = model; }, listen: async () => () => {} }, coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => '' }, settingsInvoke: async cmd => cmd === 'settings_get' ? { router_path: '/fake/router', config_path: null, state_dir: null, auto_start_core: false } : null } });
  try {
    await flushPromises(); await w.get('[data-page="脱敏"]').trigger('click'); await flushPromises();
    await w.findAll('button').find(b => b.text() === '查看详情')!.trigger('click'); await flushPromises();
    await w.findAll('button').find(b => b.text() === '展开正文与片段')!.trigger('click'); await flushPromises();
    expect(trayState).toMatchObject({ can_start: false, can_stop: false, can_restart: false });
    Object.defineProperty(document, "visibilityState", { configurable: true, value: "hidden" });
    document.dispatchEvent(new Event("visibilitychange")); await flushPromises();
    expect(w.find('[aria-label="脱敏记录详情"]').exists()).toBe(false);
    expect(signal?.aborted).toBe(true);
    await w.get('[data-page="路由"]').trigger('click'); await flushPromises(); pending.resolve(reply({ body: 'synthetic-late', snips: [] })); await flushPromises();
    expect(signal?.aborted === true && !w.text().includes('synthetic-late') && control.calls.filter(c => c.url.endsWith('/events')).length === 1).toBe(true);
    expect(core.calls.every(c => !['core_manage', 'core_stop', 'core_start'].includes(c.command))).toBe(true);
  } finally { w.unmount(); if (visibility) Object.defineProperty(document, "visibilityState", visibility); else Reflect.deleteProperty(document, "visibilityState"); }
});

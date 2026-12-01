// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore } from "./fake-core";
import { configFixture } from "./config-fixture";
import RoutePeak from "../src/components/RoutePeak.vue";
const wrappers: ReturnType<typeof mount>[] = [];
function setup(warnings: string[] = [], initialDoc: any = configFixture()) {
  let doc: any = structuredClone(initialDoc), status = 200, resolve!: () => void, hold: Promise<void> | undefined;
  doc.models[0].thinking = "high"; doc.links[0].thinking = { big: "follow", small: "max" };
  const snap = fixture(); snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big", upstreams: [{ provider: "a", model: "big" }], context_limit: 50000, output_limit: 5000 };
  snap.selections[0].endpoint = "build"; snap.selections[0].current = "a";
  snap.providers[0].models = [{ id: "big", upstream: "big-upstream", context_limit: 200000, output_limit: 20000 }, { id: "small", upstream: "small", context_limit: 50000, output_limit: 5000 }];
  snap.providers[1].models = [{ id: "small", upstream: "small", context_limit: 50000, output_limit: 5000 }];
  snap.settings.config_path = "/fake/c7-config";
  const fake = fakeControl(snap), original = fake.transport.fetch, writes: any[] = [];
  fake.transport.fetch = async (url, init) => {
    if (!url.endsWith("/config")) return original(url, init);
    if (init.method === "GET") return new Response(JSON.stringify(doc));
    const put = JSON.parse(init.body!); writes.push(put); await hold;
    if (status !== 200) return new Response(status === 400 ? JSON.stringify({ error: { code: "config_invalid", message: "PRIVATE", path: "links[0].thinking.small", reason: "PRIVATE" } }) : "PRIVATE", { status });
    doc = { ...doc, router_version: put.router_version, revision: "b".repeat(64), models: put.models.map((m: any) => ({ ...m, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false })), links: put.links };
    return new Response(JSON.stringify({ revision: doc.revision, warnings, selections: Object.fromEntries(Object.entries(put.selections ?? {}).map(([id, provider]) => [id, { provider, generation: 2, changed: true }])) }));
  };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: fakeCore().ipc,
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => '{"provider":{"sluice":{"models":{"build":{}}}}}' },
    settingsInvoke: async command => command === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/c7-config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/c7-config", state_dir: "/fake/state", control_addr: null, token: "ok", config_error: null }, trayIpc: { update: async () => {}, listen: async () => () => {} } } }); wrappers.push(w);
  const click = async (text: string) => { const buttons = w.findAll("button").filter(b => (b.attributes("data-page") || b.text()) === text); expect(buttons.length, `button ${text}`).toBeGreaterThan(0); await buttons[buttons.length - 1].trigger("click"); await flushPromises(); };
  // The model and target pills open the route dialog (spec §8.2); the route pill keeps its panel.
  const card = async (kind: string) => { await w.get(kind === "route" ? `[data-route="build"][data-card="route"]` : `[data-row="build"] .region [data-card="${kind}"]`).trigger("click"); await flushPromises(); };
  const pick = async (id: string) => { await w.get(`[data-model-row="${id}"]`).trigger("click"); await flushPromises(); };
  const expand = async (kind: string) => { await w.get(`[data-expand="${kind}"][data-route="build"]`).trigger("click"); await flushPromises(); };
  const emit = (model = "small", provider = "b", extra: any = {}) => { const next = structuredClone(snap); next.sequence = "2"; next.config_revision = "b".repeat(64); next.endpoints[0].model = model; next.endpoints[0].default = provider; next.endpoints[0].upstreams = [{ provider, model }]; Object.assign(next.selections[0], { current: provider, default: provider, generation: "2", finishing_sessions: {} }); for (const l of doc.links) if (!next.endpoints.some(e => e.id === l.id)) { next.endpoints.push({ ...next.endpoints[0], id: l.id, models: l.models, model: l.model }); next.selections.push({ ...next.selections[0], endpoint: l.id }); } fake.emit({ ...next, ...extra }); };
  return { w, writes, fake, snap, click, card, pick, expand, emit, setStatus(n: number) { status = n; }, get doc() { return doc; }, hold() { hold = new Promise(r => resolve = r); return resolve; }, release() { resolve(); }, replace(next: any) { doc = next; } };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); localStorage.clear(); vi.restoreAllMocks(); vi.useRealTimers(); });
async function saveWarning(x: ReturnType<typeof setup>, caller: "route" | "model") {
  if (caller === "route") {
    await x.card("route"); await x.w.get('[aria-label="把 small 移出列表"]').trigger("click"); await x.click("生效");
  } else {
    await x.click("模型"); await x.w.get('[data-model-row="big"]').trigger("click"); await x.w.get('[data-edit-model="big"]').trigger("click"); await x.w.get('[name="name"]').setValue("Updated name");
    await x.w.get('form[data-editor-kind]').trigger("submit"); await flushPromises();
  }
}
for (const caller of ["route", "model"] as const) {
  it.each([
    ["something_new", "something_new"],
    ["future:红\u200b\u202e\u2066尾", "future:红尾"],
    ["selection_changed:Bad Name", "selection_changed:Bad Name"],
    ["selection_changed:", "selection_changed:"],
    ["selection_changed:1bad", "selection_changed:1bad"],
    ["selection_changed:abcdefghijklmnopqrstuvwxyzabcdefg", "selection_changed:abcdefghijklmnopqrstuvwxyzabcdefg"],
    ["declaration_limits_changed:Bad Name", "declaration_limits_changed:Bad Name"],
    ["declaration_limits_changed:", "declaration_limits_changed:"],
    ["declaration_limits_changed:1bad", "declaration_limits_changed:1bad"],
    ["declaration_limits_changed:abcdefghijklmnopqrstuvwxyzabcdefg", "declaration_limits_changed:abcdefghijklmnopqrstuvwxyzabcdefg"],
    ["declaration_limits_changed:bu\u200bild", "declaration_limits_changed:build"],
  ])(`C7 ${caller} save preserves sanitized raw warning %s`, async (code, expected) => {
    const x = setup([code]); await flushPromises(); await saveWarning(x, caller);
    expect(x.writes).toHaveLength(1);
    // Neither form reports success from the receipt and GET alone.
    expect(x.w.find('[data-operation-result]').exists()).toBe(false);
    if (caller === "model") expect(x.w.find('[role="dialog"]').exists()).toBe(true);
    x.emit("big", "a"); await flushPromises();
    expect(x.w.get('[data-operation-result]').text()).toBe(caller === "route" ? `build 的修改已生效。${expected}。` : `配置已保存；${expected}`);
  });
  it(`C7 ${caller} save keeps all known warning sentences, selection states and caller punctuation`, async () => {
    const x = setup(["selection_not_persisted", "selection_changed:build", "selection_changed:empty", "declaration_limits_changed:build"]);
    await flushPromises(); await saveWarning(x, caller);
    expect(x.w.find('[data-operation-result]').exists()).toBe(false);
    if (caller === "model") expect(x.w.find('[role="dialog"]').exists()).toBe(true);
    x.emit("big", "a"); await flushPromises();
    const sentences = ["有路由的选择没能写进数据库，Core 会在下次修改或重启时重试", "build 的当前提供商已不在生效列表里，已切到 a", "empty 的生效列表为空，当前选择已清空", "build 宣告的上限变了，需要重新复制接入片段并重启一次 OpenCode"];
    expect(x.w.get('[data-operation-result]').text()).toBe(caller === "route" ? `build 的修改已生效。${sentences.join("。")}。` : `配置已保存；${sentences.join("；")}`);
    expect(x.writes).toHaveLength(1);
  });
}
it("409 rebases intents on latest GET, keeps edit open and never retries, then 400 uses only human field paths", async () => {
  const x = setup(); await flushPromises(); await x.card("model"); await x.pick("small"); x.setStatus(409);
  const latest = structuredClone(x.doc); latest.revision = "c".repeat(64); latest.models[0].name = "Updated elsewhere"; x.replace(latest);
  await x.click("生效"); expect(x.writes).toHaveLength(1); expect(x.w.text()).toContain("请再看一眼再点生效"); expect(x.w.find('[data-route-dialog]').exists()).toBe(true);
  x.fake.emit({ ...x.snap, sequence: "2", config_revision: latest.revision }); await flushPromises(); x.setStatus(400); await x.click("生效");
  expect(x.writes[1].base_revision).toBe(latest.revision); expect(x.writes[1].models[0].name).toBe("Updated elsewhere"); expect(x.w.text()).toContain("build 的思考程度（small）"); expect(x.w.text()).not.toContain("PRIVATE");
});
// New routes: model and list are chosen in the dialog, then 创建 publishes once (spec §8.2).
async function chooseNew(x: ReturnType<typeof setup>) {
  await x.w.get('.new-row .region [data-card="model"]').trigger("click"); await flushPromises(); await x.pick("small");
  await x.w.get('[data-strip="target"]').trigger("click"); await flushPromises();
  await x.w.get('[data-pool="b/small"] [data-add]').trigger("click"); await flushPromises();
  await x.w.get("[data-dialog-done]").trigger("click"); await flushPromises();
}
it("new route technical name, inline validation, stash dot and one complete creation without thinking/selections", async () => {
  const x = setup(); await flushPromises(); await x.click("新建路由"); const name = x.w.get('[data-route-name]');
  expect(name.attributes()).toMatchObject({ autocapitalize: "off", autocorrect: "off", spellcheck: "false" });
  await name.setValue("Control"); expect(x.w.text()).toContain("只能用小写字母"); await name.setValue("api");
  await x.click("暂存"); expect(x.w.get('[data-new-route]').classes()).toContain("has-stash"); await x.click("新建路由");
  await chooseNew(x); await x.click("创建");
  expect(x.writes).toHaveLength(1); expect(x.writes[0].links.at(-1)).toEqual({ id: "api", models: ["small"], model: "small", spec_mode: "min", route: [{ provider: "b", model: "small" }], attempts: 2 }); expect(x.writes[0]).not.toHaveProperty("selections"); expect(x.writes[0].router_version).toBe(7);
  x.emit(); await flushPromises(); expect(x.w.text()).toContain("还差三步"); expect(x.w.text()).toContain("sluice/api"); await x.click("知道了"); expect(x.w.text()).not.toContain("还差三步");
});
it("a saved route named new is not the new-row sentinel and creation cannot change it", async () => {
  const x = setup(); await flushPromises(); const d = structuredClone(x.doc); d.links.push({ id: "new", models: ["big"], model: "big", route: [{ provider: "a" }], attempts: 2 }); d.revision = "c".repeat(64); x.replace(d); x.fake.emit({ ...x.snap, config_revision: d.revision, sequence: "2" }); await flushPromises();
  await x.click("新建路由"); await x.w.get('[data-route-name]').setValue("fresh");
  await chooseNew(x); await x.click("创建");
  expect(x.writes[0].links.find((l: any) => l.id === "new")).toEqual({ id: "new", models: ["big"], model: "big", route: [{ provider: "a" }], attempts: 2 });
});
it("route setting removal has undo, cannot remove current, no selections, and immediate inline deletion preserves thinking", async () => {
  const x = setup(); await flushPromises(); await x.card("route");
  expect(x.w.find('[aria-label="把 大模型 移出列表"]').exists()).toBe(false);
  const remove = x.w.get('[aria-label="把 small 移出列表"]'); await remove.trigger("click"); expect(remove.text()).toBe("撤销"); await remove.trigger("click"); expect(remove.text()).toBe("×"); await remove.trigger("click"); await x.click("生效");
  expect(x.writes[0]).not.toHaveProperty("selections"); expect(x.writes[0].links[0].thinking).toEqual({ big: "follow" });
});
it("inline deletion does not submit before confirmation, sends once and cleans route-scoped stash/history after snapshot", async () => {
  const x = setup(); await flushPromises(); await x.card("model"); await x.pick("small"); await x.w.get('[data-dialog-backdrop]').trigger("click"); await x.card("route"); await x.click("删除路由…");
  expect(x.w.text()).toContain("新建同名路由即可恢复"); expect(x.writes).toHaveLength(0); await x.click("删除 build");
  expect(x.writes).toHaveLength(1); expect(x.writes[0].links).toEqual([]); expect(x.writes[0].models[0].thinking).toBe("high");
  x.fake.emit({ ...x.snap, sequence: "2", config_revision: "b".repeat(64), endpoints: [], selections: [] }); await flushPromises();
  expect(x.w.text()).toContain("已删除 build"); expect(JSON.stringify({ ...localStorage })).not.toContain("build:switch");
  await x.click("新建路由"); await x.w.get('[data-route-name]').setValue("build"); expect(x.w.text()).toContain("这个名字删除过");
});
it.each(["epoch", "revision", "connection"])("late successful PUT cannot claim success for a different %s", async mismatch => {
  const x = setup(); await flushPromises(); await x.card("model"); await x.pick("small"); x.hold(); await x.click("生效");
  const changed = { ...x.snap, sequence: "2", ...(mismatch === "epoch" ? { server_epoch: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb" } : mismatch === "revision" ? { config_revision: "c".repeat(64) } : {}) };
  if (mismatch === "connection") x.fake.failStream(); else x.fake.emit(changed); await flushPromises(); x.release(); await flushPromises(); expect(x.w.text()).not.toContain("已改走"); expect(x.writes).toHaveLength(1);
});
it.each(["model", "provider"])("whole-save from the %s page preserves all thinking and never sends read-only or opaque values", async kind => {
  const x = setup(); await flushPromises(); await x.click(kind === "model" ? "模型" : "提供商");
  if (kind === "provider") await x.w.get('[data-provider-select="a"]').trigger('click');
  else await x.w.get('[data-model-row="big"]').trigger('click');
  await x.w.get(`[data-edit-${kind}="${kind === "model" ? "big" : "a"}"]`).trigger("click"); await x.w.get('[name="name"]').setValue("Updated name");
  await x.w.get('form[data-editor-kind]').trigger('submit'); await flushPromises();
  expect(x.writes).toHaveLength(1); expect(x.writes[0].models[0].thinking).toBe('high'); expect(x.writes[0].links[0].thinking).toEqual({ big: 'follow', small: 'max' });
  expect(JSON.stringify(x.writes[0])).not.toMatch(/thinking_levels|thinking_known|body|key_hint|has_key|openrouter_quantizations/);
});
it("pricing renders exact verified yuan entries and no numeric fallback for unverified V4.1 upstreams", async () => {
  const w = mount(RoutePeak, { props: { upstream: 'deepseek-flash', now: Date.parse('2026-10-19T02:00:00Z') } }); wrappers.push(w);
  expect(w.text()).toContain('元 / 百万 tokens'); expect(w.get('tr.on').text()).toBe('高峰280.04'); expect(w.text()).toContain('未计入法定节假日');
  await w.setProps({ upstream: 'deepseek-v4.1-flash' }); expect(w.find('table').exists()).toBe(false); expect(w.text()).toContain('高峰价是低峰的 2 倍');
});
it("name validation stays inline after both choices are complete", async () => {
  const x = setup(); await flushPromises(); await x.click('新建路由'); await x.w.get('[data-route-name]').setValue('Bad');
  await chooseNew(x);
  expect(x.w.get('#route-name-error').text()).toContain('只能用小写字母'); expect(x.writes).toHaveLength(0);
});
it("a stalled PUT times out, aborts ownership and a late receipt cannot close a resumed draft", async () => {
  vi.useFakeTimers(); const x = setup(); await flushPromises(); await x.card('model'); await x.pick('small'); x.hold(); await x.click('生效');
  await vi.advanceTimersByTimeAsync(5000); expect(x.w.text()).toContain('不会自动重试'); expect(x.writes).toHaveLength(1);
  await x.w.get('[data-dialog-backdrop]').trigger('click'); await flushPromises(); expect(x.w.find('[data-route-dialog]').exists()).toBe(false);
  x.release(); await flushPromises(); expect(x.w.text()).not.toContain('已改走'); expect(x.writes).toHaveLength(1);
});
it("a configuration above the PUT size bound reports failure inline instead of throwing from the event handler", async () => {
  const x = setup(); await flushPromises(); const next = structuredClone(x.doc);
  for (let i = 0; i < 1100; i++) next.models.push({ ...next.models[0], id: `extra-${i}`, name: 'n'.repeat(250) });
  next.revision = 'c'.repeat(64); x.replace(next); x.fake.emit({ ...x.snap, sequence: '2', config_revision: next.revision }); await flushPromises();
  await x.card('model'); await x.pick('small'); await x.click('生效');
  expect(x.writes).toHaveLength(0); expect(x.w.get('[data-route-dialog] .rd-sum').text()).toContain('保存失败'); expect(x.w.find('[data-route-dialog]').exists()).toBe(true);
});
it("a timed-out old-epoch receipt cannot unlock a newer pending PUT", async () => {
  vi.useFakeTimers(); const x = setup(); await flushPromises(); await x.card('model'); await x.pick('small'); const releaseOld = x.hold(); await x.click('生效');
  x.fake.emit({ ...x.snap, sequence: '2', server_epoch: 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb' }); await flushPromises();
  await vi.advanceTimersByTimeAsync(5000);
  const fresh = structuredClone(x.snap); fresh.sequence = '3'; fresh.server_epoch = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb'; x.fake.emit(fresh); await flushPromises();
  x.hold(); await x.click('生效'); expect(x.writes).toHaveLength(2);
  releaseOld(); await flushPromises();
  expect(x.w.findAll('button').find(b => b.text() === '生效')!.attributes('disabled')).toBeDefined();
});
it("resuming a partly expired persisted stash explains the discarded references and keeps valid intents", async () => {
  localStorage.setItem('model-router:c7:/fake/c7-config', JSON.stringify({ stash: { 'build:switch': { at: 1, intent: { model: 'missing', local: { big: 'low' } } } } }));
  const x = setup(); await flushPromises(); expect(x.w.text()).toContain('已丢掉引用它们的修改');
  await x.w.get('[data-resume="build:switch"]').trigger('click'); await flushPromises();
  const sum = x.w.get('[data-route-dialog] .rd-sum').text(); expect(sum).toContain('已丢掉引用它们的修改'); expect(sum).toContain('跟随 OpenCode → 低'); expect(x.writes).toHaveLength(0);
});
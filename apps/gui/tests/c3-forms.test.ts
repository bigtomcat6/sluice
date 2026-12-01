// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";
import { configFixture } from "./config-fixture";
import { takePress } from "../src/motion";

const wrappers: ReturnType<typeof mount>[] = [];
function setup(options: { offline?: boolean; conflict?: boolean; migration?: boolean; onlyBig?: boolean; failSave?: boolean; unused?: boolean; smallCurrent?: boolean; failReload?: boolean; switchProvider?: boolean; warnings?: string[]; controlledReads?: boolean; publishOnSave?: boolean } = {}) {
  let document = configFixture(), reads = 0;
  const pendingReads: { signal?: AbortSignal; finish: (status?: number) => void }[] = [];
  let readHold: Promise<void> | undefined, releaseRead = () => {};
  if (options.switchProvider) document.providers[0].models = [{ model: "big", upstream: "big-upstream" }];
  if (options.onlyBig) document.links[0].models = ["big"];
  if (options.unused) document.models.push({ ...document.models[1], id: "unused", context_limit: 100, output_limit: 10 });
  if (options.smallCurrent) document.links[0].model = "small";
  const snap = fixture(); snap.endpoints[0] = { ...snap.endpoints[0], id: "build", models: ["big", "small"], model: "big", upstreams: [{ provider: "a", model: "big" }], context_limit: 50000, output_limit: 5000 };
  snap.providers[0].models = [{ id: "big", upstream: "big-upstream", context_limit: 200000, output_limit: 20000 }, { id: "small", upstream: "small", context_limit: 50000, output_limit: 5000 }];
  snap.providers[1].models = [{ id: "small", upstream: "small", context_limit: 50000, output_limit: 5000 }];
  if (options.switchProvider) { snap.providers[0].models = snap.providers[0].models.slice(0, 1); snap.providers.push({ ...snap.providers[1], id: "c" }); }
  snap.selections[0].endpoint = "build"; snap.selections[0].finishing_sessions = {};
  if (options.onlyBig) { snap.endpoints[0].context_limit = 200000; snap.endpoints[0].output_limit = 20000; }
  if (options.smallCurrent) { snap.endpoints[0].model = "small"; snap.endpoints[0].upstreams = [{ provider: "a", model: "small" }, { provider: "b", model: "small" }]; snap.selections[0].current = "b"; }
  const fake = fakeControl(snap), original = fake.transport.fetch;
  const emit = fake.emit;
  let lastSequence = Number(snap.sequence);
  fake.emit = snapshot => { lastSequence = Math.max(lastSequence, Number(snapshot.sequence)); emit(snapshot); };
  const writes: { method: string; url: string; body: any }[] = [];
  let release!: () => void;
  const delayed = new Promise<void>(resolve => release = resolve);
  fake.transport.fetch = async (url, init) => {
    if (options.offline) throw Error("connect_failed");
    if (url.endsWith("/config")) {
      if (init.method === "GET") {
        reads++; const body = JSON.stringify(document);
        if (options.controlledReads && reads > 1) return new Promise<Response>(resolve => pendingReads.push({ signal: init.signal, finish: (status = 200) => resolve(new Response(status === 200 ? body : "PRIVATE_RELOAD_ERROR", { status })) }));
        await readHold; return options.failReload && reads > 1 ? new Response("PRIVATE_RELOAD_ERROR", { status: 500 }) : new Response(body);
      }
      writes.push({ method: init.method, url, body: JSON.parse(init.body!) }); await delayed;
      if (options.conflict || options.failSave) return new Response('PRIVATE_KEY_ECHO', { status: options.conflict ? 409 : 400 });
      // A real Core publishes the matching snapshot after accepting the PUT;
      // the editor only closes once that snapshot-backed document is current.
      document = { ...document, revision: "b".repeat(64) };
      if (options.publishOnSave !== false) {
        snap.config_revision = document.revision;
        snap.sequence = String(++lastSequence);
        fake.emit({ ...snap });
      }
      return new Response(JSON.stringify({ revision: document.revision, warnings: options.warnings ?? [], selections: {} }));
    }
    if (url.endsWith("/model")) {
      writes.push({ method: init.method, url, body: JSON.parse(init.body!) }); await delayed;
      return new Response(JSON.stringify({ endpoint: "build", previous_model: "big", model: "small", changed: true, provider: "a", generation: 2, revision: "b".repeat(64) }));
    }
    return original(url, init);
  };
  const core = fakeCore(coreState({ kind: "none" }));
  let settings = { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false };
  const tools = { migrationStatus: vi.fn(async () => !!options.migration), migrate: vi.fn(async () => {}), integrate: vi.fn(async () => '{"provider":{"sluice":{"models":{"build":{}}}}}') };
  const w = mount(App, { attachTo: documentBody(), props: { transport: fake.transport, coreIpc: core.ipc, coreToolsIpc: tools,
    settingsInvoke: async (command, args) => { if (command === "settings_set") settings = args!.settings as typeof settings; return command === "settings_get" ? { ...settings } : { router_source: "custom", effective_router_path: settings.router_path, router_available: !!settings.router_path, config_path: settings.config_path, state_dir: settings.state_dir, control_addr: null, token: "ok", config_error: null }; },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } }); wrappers.push(w);
  const button = (text: string) => (w.find('[role="dialog"]').exists() ? w.get('[role="dialog"]') : w).findAll("button").find(b => (b.attributes("data-page") || b.text()) === text.replaceAll("链接", "路由"))!;
  const services = async () => { await w.get("[data-services-entry]").trigger("click"); await flushPromises(); expect(w.find("[data-service-core]").exists()).toBe(true); };
  const click = async (text: string) => {
    const currentNav = w.find("nav [aria-current=page]");
    const previousPage = currentNav.exists() ? currentNav.attributes("data-page") : undefined;
    const connectionAction = text === "重新连接" || text === "断开";
    if (!w.find('[role="dialog"]').exists() && ["重新连接", "断开", "启动", "迁移配置"].includes(text)) await services();
    if (text === "复制模型") { const nav = w.get('nav').findAll('button').find(b => (b.attributes('data-page') || b.text()) === '路由')!; await nav.trigger('click'); await flushPromises(); await w.get('[data-card="route"][data-route="build"]').trigger("click"); await flushPromises(); await button("复制").trigger("click"); await flushPromises(); await w.get('[aria-label="收起详细配置"]').trigger("click"); await button("关闭").trigger("click"); await flushPromises(); return; }
    await button(text).trigger("click"); await flushPromises();
    if (connectionAction && previousPage) { await w.get(`[data-page="${previousPage}"]`).trigger("click"); await flushPromises(); }
  };
  const editModel = async () => { await click("模型"); await w.get('[data-model-row="big"]').trigger("click"); await w.get('[data-edit-model="big"]').trigger("click"); await flushPromises(); };
  const field = async (name: string, value: string | boolean) => { await w.get(`[name="${name}"]`).setValue(value); };
  const submit = async () => { await w.get('[role="dialog"] form').trigger("submit"); await flushPromises(); };
  const tile = async (key: string) => { await w.get(`[data-provider-tile="${key}"]`).trigger("click"); await flushPromises(); };
  const auth = async (kind: string) => { await w.get(`[data-auth="${kind}"]`).trigger("click"); await flushPromises(); };
  const cancelEditor = async () => { await click("取消"); if (!w.find('[role="dialog"]').exists()) return; await w.get('[data-discard-confirm]').trigger("click"); await flushPromises(); };
  return { w, fake, snap, core, tools, button, click, services, field, submit, tile, auth, cancelEditor, editModel, writes, release, pendingReads, offline() { options.offline = true; }, get reads() { return reads; }, holdRead() { readHold = new Promise(resolve => releaseRead = resolve); return () => { readHold = undefined; releaseRead(); }; }, setDocument(next: typeof document) { document = next; }, replaceDocument() { document = { ...document, revision: "c".repeat(64) }; } };
}
function documentBody() { return document.body; }
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); localStorage.clear(); vi.useRealTimers(); });

it("has the existing views plus masking and one SSE, config reads on connection/revision only; forms survive snapshots", async () => {
  const x = setup(); await flushPromises();
  expect(x.w.get("nav").findAll("[data-page]").map(b => b.attributes("data-page"))).toEqual(["路由", "实时路由", "提供商", "模型", "运行状态", "脱敏", "应用连接", "OpenCode 配置", "设置"]);
  expect(x.reads).toBe(1); await x.click("模型"); await x.click("新建模型"); await x.field("id", "draft");
  x.fake.emit({ ...x.snap, sequence: "2" }); await flushPromises(); expect(x.reads).toBe(1);
  expect(x.w.get<HTMLInputElement>('[name="id"]').element.value).toBe("draft");
  x.replaceDocument(); x.fake.emit({ ...x.snap, sequence: "3", config_revision: "c".repeat(64) }); await flushPromises(); expect(x.reads).toBe(2);
  expect(x.w.get<HTMLInputElement>('[name="id"]').element.value).toBe("draft");
  await x.click("取消"); for (const page of ["实时路由", "提供商", "模型", "运行状态", "设置", "链接"]) await x.click(page);
  expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
});
it("link cards copy the single-provider model, without per-link addresses", async () => {
  const x = setup(); await flushPromises();
  expect(x.w.text()).not.toContain("http://127.0.0.1:8787/build/v1");
  await x.w.get('[data-card="route"][data-route="build"]').trigger("click"); await flushPromises();
  expect(x.w.text()).toContain("sluice/build"); expect(x.w.text()).toContain("上下文 49K，由 small 决定");
  const copy = vi.fn(async () => {}); Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: copy } });
  expect(x.w.findAll("button").some(b => b.text() === "复制地址")).toBe(false);
  await x.click("复制"); expect(copy.mock.calls).toEqual([["sluice/build"]]);
});
it("cannot confirm providers from document A under snapshot B while its config refresh is held", async () => {
  const x = setup({ switchProvider: true }); await flushPromises();
  const next = configFixture(); next.revision = "b".repeat(64); next.providers[0].models = [{ model: "big", upstream: "big-upstream" }]; next.providers[2].models = [{ model: "big" }, { model: "small" }]; next.links[0].route = [{ provider: "a" }, { provider: "c" }];
  x.setDocument(next); const releaseRead = x.holdRead();
  x.fake.emit({ ...x.snap, sequence: "2", config_revision: next.revision }); await flushPromises();
  await x.w.get('[data-card="model"][data-route="build"]').trigger("click");
  expect(x.w.find('[data-route-dialog]').exists()).toBe(false); expect(x.writes).toHaveLength(0);
  releaseRead(); await flushPromises(); await x.w.get('[data-card="model"][data-route="build"]').trigger("click"); await flushPromises();
  expect(x.w.find('[data-route-dialog]').exists()).toBe(true);
  expect([...document.querySelectorAll("[data-list-row]")].map(r => r.getAttribute("data-list-row"))).toEqual(["a", "c"]);
});
it("requires a document from the current connection generation even when revision and epoch are reused", async () => {
  const x = setup(); await flushPromises(); const releaseRead = x.holdRead();
  await x.click("重新连接"); x.fake.emit({ ...x.snap, sequence: "2" }); await flushPromises(); await x.click("新建路由");
  expect(x.w.find('[data-route-dialog]').exists()).toBe(false); expect(x.w.find('.new-row').exists()).toBe(false); expect(x.writes).toHaveLength(0);
  releaseRead(); await flushPromises(); await x.w.get('[data-card="model"][data-route="build"]').trigger("click"); await flushPromises(); expect(x.w.find('[data-route-dialog]').exists()).toBe(true);
});
it("provider form defaults TTL and prefills only selected saved models; key is local password and once-only PUT", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.click("新建提供商"); await x.tile("openrouter");
  await x.field("id", "new-provider");
  expect(x.w.get<HTMLInputElement>('[name="cache_ttl_seconds"]').element.value).toBe("300");
  // A preset's own models start checked, including the existing global model.
  expect(x.w.get<HTMLInputElement>('[name="model-big"]').element.checked).toBe(true);
  expect(x.w.get<HTMLInputElement>('[name="model-unsaved"]').element.checked).toBe(true);
  expect(x.w.get<HTMLInputElement>('[name="upstream-big"]').element.value).toBe("recommended/big");
  await x.field("password", "PRIVATE_NEW_KEY"); expect(x.w.get('[name="password"]').attributes("type")).toBe("password");
  await x.submit(); await x.submit(); expect(x.writes).toHaveLength(1); expect(x.writes[0].body.providers[3].auth).toEqual({ type: "api", key: "PRIVATE_NEW_KEY" });
  expect(x.writes[0].body.providers[3].models.map((model: any) => model.model)).toEqual(["big", "unsaved"]);
  expect(x.w.text()).not.toContain("PRIVATE_NEW_KEY"); x.release(); await flushPromises(); expect(x.w.find('[name="password"]').exists()).toBe(false);
});
it("existing provider empty password keeps saved env/ref/key and hidden precision, id immutable", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  expect(x.w.get('[name="id"]').attributes("disabled")).toBeDefined(); expect(x.w.get<HTMLInputElement>('[name="password"]').element.value).toBe("");
  await x.field("name", "renamed"); await x.submit(); expect(x.writes[0].body.providers.map((p: any) => p.auth)).toEqual([{ type: "keep" }, { type: "keep" }, { type: "keep" }]);
  expect(x.writes[0].body.providers[0]).not.toHaveProperty("openrouter_quantizations"); x.release();
});
it("OpenCode ref and custom address forms validate without reading auth sources", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.click("新建提供商"); await x.tile("protocol:openai-chat");
  await x.field("id", "custom"); await x.field("base_url", "http://evil.invalid");
  await x.auth("opencode"); await x.field("ref", "{bad}"); await x.submit(); expect(x.writes).toHaveLength(0);
  await x.field("base_url", "http://localhost:1234/v1"); await x.field("ref", "saved-reference"); await x.submit();
  expect(x.writes[0].body.providers.at(-1).auth).toEqual({ type: "opencode", ref: "saved-reference" }); x.release();
});
it("a protocol change stays a draft until one v6 save with the chosen protocol", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="b"]').trigger("click"); await x.w.get('[data-edit-provider="b"]').trigger("click");
  expect(x.w.get<HTMLSelectElement>('[name="protocol"]').element.value).toBe("openai-chat");
  await x.field("protocol", "gemini");
  expect(x.writes).toHaveLength(0);
  expect(x.w.get<HTMLInputElement>('[name="base_url"]').element.value).toBe("http://127.0.0.1:1234/v1");
  expect(x.w.text()).toContain("models/{wire}:generateContent");
  await x.field("base_url", "https://generativelanguage.googleapis.com/v1beta");
  await x.submit();
  expect(x.writes).toHaveLength(1);
  expect(x.writes[0].body.router_version).toBe(6);
  expect(x.writes[0].body.providers.find((p: any) => p.id === "b")).toMatchObject({ protocol: "gemini", base_url: "https://generativelanguage.googleapis.com/v1beta", auth: { type: "keep" } });
  x.release();
});
it("a preset provider cannot silently switch to a non-Chat protocol or rewrite its saved upstream", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  expect(x.w.get<HTMLInputElement>('[name="upstream-big"]').element.value).toBe("big-upstream");
  expect(x.w.find('[name="protocol"]').exists()).toBe(false);
  expect(x.w.text()).toContain("预设提供方固定为 OpenAI Chat；协议不可改");
  expect(x.w.find('[name="base_url"]').exists()).toBe(false);
  expect(x.w.text()).toContain("https://openrouter.ai/api/v1");
  expect(x.writes).toHaveLength(0);
});
it("new providers start as OpenAI Chat and include protocol in the v6 PUT", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.click("新建提供商"); await x.tile("protocol:openai-chat");
  await x.field("id", "new-chat"); await x.field("base_url", "https://example.invalid/v1"); await x.auth("opencode"); await x.field("ref", "saved-reference");
  expect(x.w.get<HTMLSelectElement>('[name="protocol"]').element.value).toBe("openai-chat");
  await x.submit();
  expect(x.writes).toHaveLength(1);
  expect(x.writes[0].body.router_version).toBe(6);
  expect(x.writes[0].body.providers.at(-1)).toMatchObject({ protocol: "openai-chat", id: "new-chat" });
  x.release();
});
it("the OpenAI Responses tile starts a draft with the official endpoint", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.click("新建提供商"); await x.tile("protocol:openai-responses");
  expect(x.w.get<HTMLSelectElement>('[name="protocol"]').element.value).toBe("openai-responses");
  expect(x.w.get<HTMLInputElement>('[name="base_url"]').attributes("placeholder")).toBe("https://api.openai.com/v1");
  await x.field("base_url", "https://api.openai.com/v1");
  await x.field("id", "openai-api"); await x.auth("opencode"); await x.field("ref", "saved-reference");
  await x.submit();
  expect(x.writes).toHaveLength(1);
  expect(x.writes[0].body.providers.at(-1)).toMatchObject({ protocol: "openai-responses", preset: null, id: "openai-api", base_url: "https://api.openai.com/v1" });
  x.release();
});
it("the provider detail add-models action opens the same edit page", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商");
  await x.w.get('[data-provider-select="a"]').trigger("click");
  await x.w.get('[data-add-models]').trigger("click"); await flushPromises();
  expect(x.w.find('[data-provider-save]').exists()).toBe(true);
  expect(x.w.get('[data-provider-save]').text()).toBe("保存");
  expect(x.w.get('[name="id"]').attributes("disabled")).toBeDefined();
});
it("a transient provider key survives the impact and review stages", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商");
  await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  await x.field("password", "PRIVATE_REVIEW_KEY");
  await x.field("model-big", false);
  await x.submit();
  expect(x.w.get('[role="dialog"]').text()).toContain("build：big");
  await x.click("从链接去掉无人提供的模型");
  expect(x.w.get('[role="dialog"]').text()).toContain("确认保存整份配置");
  await x.click("确认保存");
  expect(x.writes).toHaveLength(1);
  expect(x.writes[0].body.providers.find((provider: any) => provider.id === "a").auth).toEqual({ type: "api", key: "PRIVATE_REVIEW_KEY" });
  expect(x.w.text()).not.toContain("PRIVATE_REVIEW_KEY");
  x.release();
});
it("provider removal lists affected links and atomically removes uncovered models only after explicit choice", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-delete-provider="a"]').trigger("click"); await x.click("删除");
  expect(x.w.get('[role="dialog"]').text()).toContain("build：big"); expect(x.writes).toHaveLength(0);
  await x.click("从链接去掉无人提供的模型"); expect(x.w.get('[role="dialog"]').text()).toContain("确认保存整份配置"); await x.click("确认保存");
  expect(x.writes).toHaveLength(1); expect(x.writes[0].body.links[0]).toMatchObject({ models: ["small"], model: "small" }); x.release();
});
it("unchecking last provider model cannot empty a link; cancellation never submits", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  await x.field("model-big", false); await x.submit(); expect(x.w.text()).toContain("build：big"); await x.click("取消"); expect(x.writes).toHaveLength(0);
});
it("model references block deletion and limit shrink confirmation explains old-session recovery", async () => {
  const x = setup(); await flushPromises(); await x.click("模型"); await x.w.get('[data-model-row="big"]').trigger("click");
  expect(x.w.get('[data-delete-model="big"]').attributes("disabled")).toBeDefined(); expect(x.w.text()).toContain("build");
  await x.w.get('[data-model-row="small"]').trigger("click"); await x.w.get('[data-edit-model="small"]').trigger("click"); await x.field("context_limit", "10000"); await x.submit();
  expect(x.w.get('[role="dialog"]').text()).toContain("旧会话"); expect(x.w.get('[role="dialog"]').text()).toContain("大模型"); expect(x.w.get('[role="dialog"]').text()).toContain("新路由");
  expect(x.writes).toHaveLength(0); await x.click("确认保存"); expect(x.writes[0].body.models[1].context_limit).toBe(10000); x.release();
});
it("409 reload discards form, never retries/merges and never displays response body", async () => {
  const x = setup({ conflict: true }); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click"); await x.field("password", "PRIVATE_DRAFT"); await x.submit();
  x.replaceDocument(); x.release(); await flushPromises(); expect(x.writes).toHaveLength(1); expect(x.reads).toBe(2);
  expect(x.w.find('[role="dialog"]').exists()).toBe(false); expect(x.w.text()).toContain("配置已在别处修改，已重新加载"); expect(x.w.text()).not.toMatch(/PRIVATE/);
});
it("409 discards the password but does not claim reload succeeded when the reload fails", async () => {
  const x = setup({ conflict: true, failReload: true }); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click"); await x.field("password", "PRIVATE_DRAFT"); await x.submit(); x.release(); await flushPromises();
  expect(x.writes).toHaveLength(1); expect(x.w.find('[role="dialog"]').exists()).toBe(false); expect(x.w.text()).toContain("配置已在别处修改"); expect(x.w.text()).toContain("重新加载失败"); expect(x.w.text()).not.toContain("已重新加载"); expect(x.w.text()).not.toContain("PRIVATE"); expect(x.button("新建提供商").attributes("disabled")).toBeDefined();
});
it("offline disables editing and never GETs config/autostarts; explicit migration confirms backups and can then start", async () => {
  const x = setup({ offline: true, migration: true }); await flushPromises();
  expect(x.reads).toBe(0); expect(x.tools.migrate).not.toHaveBeenCalled(); expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
  expect(x.button("新建链接").attributes("disabled")).toBeDefined(); expect(x.w.text()).toContain("启动 Core 后才能编辑");
  await x.click("迁移配置"); expect(x.w.get('[role="dialog"]').text()).toContain("config.toml.schema3.bak"); expect(x.w.get('[role="dialog"]').text()).toContain("accounts.json.v1.bak");
  await x.click("确认迁移"); await x.click("启动"); expect(x.tools.migrate).toHaveBeenCalledTimes(1); expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
});
it("checks each saved offline target despite a retained snapshot and ignores late legacy B after schema4 C", async () => {
  const x = setup(); await flushPromises(); x.tools.migrationStatus.mockClear();
  await x.click("设置"); x.offline();
  let lateB!: (needed: boolean) => void;
  x.tools.migrationStatus.mockImplementationOnce(() => new Promise(resolve => lateB = resolve));
  await x.field("config_path", "/fake/legacy-b"); await x.click("保存并重连");
  expect(x.tools.migrationStatus).toHaveBeenCalledTimes(1);
  x.tools.migrationStatus.mockResolvedValue(false);
  await x.field("config_path", "/fake/schema4-c"); await x.click("保存并重连");
  expect(x.tools.migrationStatus).toHaveBeenCalledTimes(2);
  await x.services();
  expect(x.w.text()).not.toContain("迁移配置"); expect(x.button("启动").attributes("disabled")).toBeUndefined();
  lateB(true); await flushPromises();
  await x.w.get("[data-services-entry]").trigger("click");await flushPromises();expect(x.w.text()).not.toContain("迁移配置"); expect(x.button("启动").attributes("disabled")).toBeUndefined();
  expect(x.tools.migrate).not.toHaveBeenCalled();
});
it("clears a cached legacy migration offer when settings select a new target", async () => {
  const x = setup({ offline: true, migration: true }); await flushPromises(); await x.services(); expect(x.w.text()).toContain("迁移配置");
  await x.click("设置"); let checked!: (needed: boolean) => void;
  const checking = new Promise<boolean>(resolve => checked = resolve); x.tools.migrationStatus.mockImplementation(() => checking);
  await x.field("config_path", "/fake/schema4-c"); await x.click("保存并重连");
  await x.services(); expect(x.w.text()).not.toContain("迁移配置"); checked(false); await flushPromises();
  expect(x.button("启动").attributes("disabled")).toBeUndefined();
});
it("integrate displays/copies only printed fragment, no configuration write", async () => {
  const x = setup(); await flushPromises(); await x.click("接入 OpenCode"); expect(x.tools.integrate).toHaveBeenCalledTimes(1);
  expect(x.w.get('pre').text()).toContain("sluice"); expect(x.writes).toHaveLength(0);
});
it("the opened document stays immutable across revision changes and save submits its original revision", async () => {
  const x = setup(); await flushPromises(); await x.click("模型"); await x.w.get('[data-model-row="big"]').trigger("click"); await x.w.get('[data-edit-model="big"]').trigger("click"); await x.field("name", "local draft");
  x.replaceDocument(); x.fake.emit({ ...x.snap, sequence: "2", config_revision: "c".repeat(64) }); await flushPromises(); await x.submit();
  expect(x.writes[0].body.base_revision).toBe("a".repeat(64)); expect(x.writes[0].body.models[0].name).toBe("local draft"); x.release();
});
it("new model submits a whole document without erasing hidden fields", async () => {
  const x = setup(); await flushPromises(); await x.click("模型"); await x.click("新建模型"); await x.field("id", "third"); await x.field("context_limit", "100000"); await x.field("output_limit", "1000"); await x.submit();
  expect(x.writes[0].body.models.at(-1)).toEqual({ id: "third", context_limit: 100000, output_limit: 1000 }); expect(x.writes[0].body.providers[2].auth).toEqual({ type: "keep" }); x.release();
});
it("keeps saved model actions disabled when its GET revision arrives before the matching SSE snapshot", async () => {
  const snap = fixture(); snap.providers = []; snap.endpoints = []; snap.selections = [];
  // Same public projection as configurationForControl: saved models, no providers/links.
  let wire = { router_version: 6, revision: snap.config_revision, models: [] as { id: string; context_limit: number; output_limit: number }[], providers: [], links: [], schedules: [], groups: [], presets: [], max_concurrent_requests: 32 };
  const fake = fakeControl(snap), fetch = fake.transport.fetch, core = fakeCore();
  let puts = 0;
  fake.transport.fetch = async (url, init) => {
    if (!url.endsWith("/config")) return fetch(url, init);
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    const body = JSON.parse(init.body!); puts++;
    if (body.base_revision !== wire.revision) return new Response("{}", { status: 409 });
    wire = { ...wire, revision: (puts + 10).toString(16).repeat(64), models: body.models.map((m: any) => ({ ...m, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false })) };
    return new Response(JSON.stringify({ revision: wire.revision, warnings: [], selections: {} }));
  };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: core.ipc,
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => "" },
    settingsInvoke: async command => command === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, token: "ok", config_error: null },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } }); wrappers.push(w);
  const click = async (label: string) => { await w.findAll("button").find(b => (b.attributes("data-page") || b.text()) === label)!.trigger("click"); await flushPromises(); };
  await flushPromises(); await click("模型"); await click("新建模型");
  await w.get('[name="id"]').setValue("fake-big"); await w.get('[name="context_limit"]').setValue("200000"); await w.get('[name="output_limit"]').setValue("4096");
  await w.get('[role="dialog"] form').trigger("submit"); await flushPromises();
  // GET B alone does not close the form: the connection still holds snapshot A.
  expect(w.find('[role="dialog"]').exists()).toBe(true);
  expect(w.get<HTMLInputElement>('[name="id"]').element.value).toBe("fake-big");
  expect(w.findAll("button").find(b => b.text() === "新建模型")!.attributes("disabled")).toBeDefined();
  fake.emit({ ...snap, sequence: "2", config_revision: wire.revision }); await flushPromises();
  expect(w.find('[role="dialog"]').exists()).toBe(false);
  await w.get('[data-model-row="fake-big"]').trigger("click");
  expect(w.find('[data-edit-model="fake-big"]').exists()).toBe(true);
  expect(w.get('[data-edit-model="fake-big"]').attributes("disabled")).toBeUndefined();
  await click("新建模型"); expect(w.get<HTMLInputElement>('[name="id"]').element.value).toBe("");
  await w.get('[name="id"]').setValue("fake-small"); await w.get('[name="context_limit"]').setValue("50000"); await w.get('[name="output_limit"]').setValue("1024");
  await w.get('[role="dialog"] form').trigger("submit"); await flushPromises();
  const second = structuredClone(snap); second.sequence = "3"; second.config_revision = wire.revision;
  fake.emit(second); await flushPromises();
  expect(w.find('[role="dialog"]').exists()).toBe(false); await w.get('[data-model-row="fake-small"]').trigger("click"); expect(w.find('[data-edit-model="fake-small"]').exists()).toBe(true); expect(puts).toBe(2);
});
it("an unused model can be explicitly deleted without touching references or credentials", async () => {
  const x = setup({ unused: true }); await flushPromises(); await x.click("模型"); await x.w.get('[data-model-row="unused"]').trigger("click"); await x.w.get('[data-delete-model="unused"]').trigger("click"); await x.click("删除");
  expect(x.writes[0].body.models.map((m: any) => m.id)).toEqual(["big", "small"]); expect(x.writes[0].body.links).toEqual([{ id: "build", models: ["big", "small"], model: "big", route: [{ provider: "a" }], attempts: 2 }]); x.release();
});
it("all-empty provider consequences are explained and blocked, never automatically delete a link", async () => {
  const x = setup({ onlyBig: true }); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-delete-provider="a"]').trigger("click"); await x.click("删除");
  expect(x.w.get('[role="dialog"]').text()).toContain("模型列表会变空"); expect(x.button("从链接去掉无人提供的模型").attributes("disabled")).toBeDefined(); await x.click("取消"); expect(x.writes).toHaveLength(0);
});
it("provider model changes list all affected links even if another provider still covers them", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="b"]').trigger("click"); await x.w.get('[data-edit-provider="b"]').trigger("click"); await x.field("model-small", false);
  expect(x.w.get('[role="dialog"]').text()).toContain("影响路由：build"); await x.submit(); expect(x.writes).toHaveLength(1); x.release();
});
it.each(["b", "c"])("editing saved %s credentials keeps env/ref hidden values and clears passwords after cancel", async id => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get(`[data-provider-select="${id}"]`).trigger("click"); await x.w.get(`[data-edit-provider="${id}"]`).trigger("click"); await x.field("name", "renamed"); await x.submit();
  expect(x.writes[0].body.providers.find((p: any) => p.id === id).auth).toEqual({ type: "keep" }); x.release(); await flushPromises();
  await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click"); await x.field("password", "DISCARD_PRIVATE"); await x.cancelEditor(); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  expect(x.w.get<HTMLInputElement>('[name="password"]').element.value).toBe(""); expect(x.w.text()).not.toContain("DISCARD_PRIVATE");
});
it("Enter in a password field is not an accidental save; Tab reaches inputs, and unsafe server errors stay private", async () => {
  const x = setup({ failSave: true }); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="a"]').trigger("click"); await x.w.get('[data-edit-provider="a"]').trigger("click");
  await x.w.get('[role="dialog"]').trigger("keydown", { key: "Tab" }); expect(document.activeElement?.tagName).toBe("INPUT");
  await x.field("password", "PRIVATE_DRAFT"); await x.w.get('[name="password"]').trigger("keydown", { key: "Enter" }); expect(x.writes).toHaveLength(0);
  const warn = vi.spyOn(console, "warn"), error = vi.spyOn(console, "error");
  await x.submit(); x.release(); await flushPromises(); expect(x.w.text()).toContain("保存失败"); expect(x.w.text()).not.toMatch(/PRIVATE/); expect(x.writes).toHaveLength(1);
  expect(JSON.stringify([warn.mock.calls, error.mock.calls, { ...localStorage }])).not.toContain("PRIVATE"); warn.mockRestore(); error.mockRestore();
});
it("native select Enter is usable without turning it into an implicit form submission", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.w.get('[data-provider-select="b"]').trigger("click"); await x.w.get('[data-edit-provider="b"]').trigger("click");
  const event = new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }); x.w.get('[name="protocol"]').element.dispatchEvent(event);
  expect(event.defaultPrevented).toBe(false); expect(x.writes).toHaveLength(0);
});
it("migration cancel does not migrate; failures and fragment copy use safe messages only", async () => {
  const x = setup({ offline: true, migration: true }); await flushPromises(); await x.click("迁移配置"); await x.click("取消"); expect(x.tools.migrate).not.toHaveBeenCalled();
  x.tools.migrate.mockRejectedValueOnce(Error("PRIVATE_PATH_KEY")); await x.click("迁移配置"); await x.click("确认迁移"); expect(x.w.text()).toContain("迁移失败"); expect(x.w.text()).not.toContain("PRIVATE");
  await x.click("取消");
  const y = setup(); await flushPromises(); const copy = vi.fn(async () => {}); Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: copy } });
  await y.click("接入 OpenCode"); const printed = y.w.get("pre").text(); await y.click("复制片段"); expect(copy).toHaveBeenCalledWith(printed); expect(y.writes).toHaveLength(0);
});
it("native quit excludes config/model/tools modals, preserves Core confirmation focus and performs no accidental PUT", async () => {
  const x = setup(); await flushPromises(); await x.click("新建路由"); await x.field("id", "draft");
  x.core.emit(coreState({ revision: 1, kind: "running", quit_requested: true })); await flushPromises();
  expect(x.w.findAll('[role="dialog"]')).toHaveLength(1); expect(x.w.get('[role="dialog"]').text()).toContain("退出会停止"); expect(document.activeElement).toBe(x.w.get('[role="dialog"]').element); expect(x.writes).toHaveLength(0);
});

it("native quit wipes the provider key when it replaces the editor in the same dialog", async () => {
  const x = setup(); await flushPromises(); await x.click("提供商"); await x.click("新建提供商"); await x.tile("protocol:openai-chat");
  const dialog = x.w.get('[role="dialog"]').element;
  const password = x.w.get<HTMLInputElement>('input[name="password"]');
  const input = password.element;
  await password.trigger("pointerdown");
  await password.setValue("fake-provider-key");
  expect(input.value).toBe("fake-provider-key");

  x.core.emit(coreState({ revision: 1, kind: "running", quit_requested: true })); await flushPromises();
  const pressed = takePress();
  expect(x.w.get('[role="dialog"]').element).toBe(dialog);
  expect(dialog.getAttribute("aria-label")).toBe("确认 Core 操作");
  expect(input.isConnected).toBe(false);
  expect(input.value).toBe("");
  expect(pressed).toBeNull();
  expect(x.writes).toHaveLength(0);
});

it.each(["provider", "model"] as const)("C5 rendered %s create/edit technical fields opt out of rewriting, not human names", async kind => {
  const x = setup(); await flushPromises();
  const page = kind === "provider" ? "提供商" : "模型";
  await x.click(page);
  for (const existing of [false, true]) {
    if (existing && kind === "provider") await x.w.get('[data-provider-select="b"]').trigger("click");
    if (existing && kind === "model") await x.w.get('[data-model-row="big"]').trigger("click");
    if (existing) await x.w.get(`[data-edit-${kind}="${kind === "provider" ? "b" : "big"}"]`).trigger("click");
    else if (kind === "provider") { await x.click(`新建${page}`); await x.tile("protocol:openai-chat"); }
    else await x.click(`新建${page}`);
    const check = (name: string) => expect(x.w.get(`[name="${name}"]`).attributes()).toMatchObject({ autocapitalize: "off", autocorrect: "off", spellcheck: "false" });
    await flushPromises();
    check("id");
    if (kind === "provider") {
      check("base_url");
      await x.auth("opencode"); check("ref");
      for (const id of ["big", "small"]) { await x.field(`model-${id}`, true); check(`upstream-${id}`); }
    }
    for (const attr of ["autocapitalize", "autocorrect", "spellcheck"]) expect(x.w.get('[name="name"]').attributes(attr)).toBeUndefined();
    await x.cancelEditor();
  }
});

it.each([
  ["declaration_limits_changed:build", "build 宣告的上限变了，需要重新复制接入片段并重启一次 OpenCode"],
  ["selection_not_persisted", "有路由的选择没能写进数据库，Core 会在下次修改或重启时重试"],
  ["future:<img src=x onerror=alert(1)>\u200b", "future:<img src=x onerror=alert(1)>"],
])("C5 translates warning %s safely as a transient result", async (code, text) => {
  vi.useFakeTimers(); const x = setup({ warnings: [code] }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  expect(x.w.text()).toContain(text); expect(x.w.find("img").exists()).toBe(false); expect(x.w.text()).not.toContain("\u200b");
  await vi.advanceTimersByTimeAsync(7999); expect(x.w.text()).toContain(text);
  await vi.advanceTimersByTimeAsync(1); expect(x.w.text()).not.toContain(text);
});

it("C5 selection warning waits for receipt revision, freezes the actual result and does not refresh its 8s clock on SSE", async () => {
  vi.useFakeTimers(); const x = setup({ warnings: ["selection_changed:build"], publishOnSave: false }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  expect(x.w.text()).not.toContain("已切到 a"); expect(x.w.text()).not.toContain("selection_changed:");
  const next = structuredClone(x.snap); next.sequence = "2"; next.config_revision = "b".repeat(64); next.endpoints[0].model = "small";
  next.endpoints[0].upstreams = [{ provider: "b", model: "small" }]; next.endpoints[0].default = "b"; next.selections[0].current = "b"; next.selections[0].default = "b"; next.selections[0].generation = "2";
  await vi.advanceTimersByTimeAsync(1000); x.fake.emit(next); await flushPromises();
  expect(x.w.text()).toContain("build 的当前提供商已不在生效列表里，已切到 b");
  const future = structuredClone(next); future.sequence = "3"; future.config_revision = "c".repeat(64); future.endpoints[0].upstreams.push({ provider: "a", model: "small" }); future.selections[0].current = "a";
  x.fake.emit(future); await flushPromises(); expect(x.w.text()).toContain("已切到 b");
  // The 8 s result clock starts when the matching snapshot confirms the save.
  await vi.advanceTimersByTimeAsync(7999); expect(x.w.text()).toContain("已切到 b");
  await vi.advanceTimersByTimeAsync(1); expect(x.w.text()).not.toContain("已切到 b");
});

it("C5 selection warning can use the matching SSE already received before the PUT receipt, never the old GET document", async () => {
  const x = setup({ warnings: ["selection_changed:build"], publishOnSave: false }); await flushPromises();
  await x.editModel(); await x.submit();
  const next = structuredClone(x.snap); next.sequence = "2"; next.config_revision = "b".repeat(64); next.endpoints[0].model = "small";
  next.endpoints[0].upstreams = [{ provider: "b", model: "small" }]; next.endpoints[0].default = "b";
  Object.assign(next.selections[0], { current: "b", default: "b", generation: "2" });
  x.fake.emit(next); await flushPromises(); expect(x.w.text()).toContain("正在保存");
  x.release(); await flushPromises(); expect(x.w.get('[data-operation-result]').text()).toContain("已切到 b"); expect(x.w.text()).not.toContain("已切到 a");
  expect(x.writes).toHaveLength(1);
});

it.each(["revision", "epoch", "generation"] as const)("C5 does not attribute a selection warning to a different %s", async mismatch => {
  if (mismatch === "generation") vi.useFakeTimers();
  const x = setup({ warnings: ["selection_changed:build"] }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  if (mismatch === "generation") { x.fake.failStream(); await vi.advanceTimersByTimeAsync(1250); await flushPromises(); }
  const next = structuredClone(x.snap); next.sequence = String(Number(next.sequence) + 1); next.config_revision = (mismatch === "revision" ? "c" : "b").repeat(64);
  if (mismatch === "epoch") next.server_epoch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  next.selections[0].current = "b";
  x.fake.emit(next); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("已切到 a"); expect(x.w.text()).not.toContain("已切到 b");
  expect(x.writes).toHaveLength(1);
});

it("C5 reconnect navigation clears the warning result and a later generation cannot revive it", async () => {
  const x = setup({ warnings: ["selection_changed:build"] }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("已切到 a");
  // Reconnect now requires Services navigation, which deliberately clears success notices.
  await x.click("重新连接");
  expect(x.w.find('[data-operation-result]').exists()).toBe(false);
  const next = structuredClone(x.snap); next.sequence = "2"; next.config_revision = "b".repeat(64);
  x.fake.emit(next); await flushPromises();
  expect(x.w.find('[data-operation-result]').exists()).toBe(false);
  expect(x.w.text()).not.toContain("已切到 a");
  expect(x.writes).toHaveLength(1);
});

it("C5 late warning snapshot cannot revive a result after navigating away and back", async () => {
  const x = setup({ warnings: ["selection_changed:build"] }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  await x.click("模型"); await x.click("链接");
  x.fake.emit({ ...x.snap, sequence: "2", config_revision: "b".repeat(64) }); await flushPromises();
  expect(x.w.find('[data-operation-result]').exists()).toBe(false); expect(x.w.text()).not.toContain("已切到 a");
});

it("C5 mixed App operations have one result, clear on start/page, repeat same success resets timer, SSE never resurrects", async () => {
  vi.useFakeTimers(); const x = setup(); await flushPromises();
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async () => {} } });
  await x.click("复制模型"); expect(x.w.text()).toContain("已复制");
  await vi.advanceTimersByTimeAsync(7000); x.fake.emit({ ...x.snap, sequence: "2" }); await flushPromises(); await x.click("复制模型");
  await vi.advanceTimersByTimeAsync(1000); expect(x.w.text()).toContain("已复制");
  x.fake.emit({ ...x.snap, sequence: "3" }); await flushPromises();
  await x.editModel(); expect(x.w.text()).not.toContain("已复制");
  await x.submit(); x.release(); await flushPromises();
  expect(x.w.text()).toContain("配置已保存"); await vi.advanceTimersByTimeAsync(1000); expect(x.w.text()).toContain("配置已保存");
  const next = structuredClone(x.snap); next.sequence = "4"; x.fake.emit(next); await flushPromises();
  await x.click("复制模型"); expect(x.w.text()).not.toContain("配置已保存"); expect(x.w.findAll('[data-operation-result]')).toHaveLength(1);
  await x.click("模型"); expect(x.w.text()).not.toContain("已复制"); await x.click("链接");
  x.fake.emit({ ...next, sequence: "5" }); await flushPromises(); expect(x.w.text()).not.toMatch(/配置已保存|已复制/);
});

it("C5 409 errors survive old timeout, page changes and 8s, dismiss or next operation clears them", async () => {
  vi.useFakeTimers(); const x = setup({ conflict: true }); await flushPromises();
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async () => {} } });
  await x.click("复制模型"); await vi.advanceTimersByTimeAsync(7000);
  x.fake.emit({ ...x.snap, sequence: "2" }); await flushPromises();
  await x.editModel(); expect(x.w.text()).not.toContain("已复制"); await x.submit(); x.release(); await flushPromises();
  await x.click("模型"); await vi.advanceTimersByTimeAsync(9000); expect(x.w.text()).toContain("配置已在别处修改，已重新加载");
  await x.w.get('[aria-label="关闭操作结果"]').trigger("click"); expect(x.w.text()).not.toContain("配置已在别处修改");
  x.fake.emit({ ...x.snap, sequence: "3" }); await flushPromises();
  await x.click("链接"); await x.editModel(); await x.submit(); await flushPromises();
  expect(x.w.text()).toContain("配置已在别处修改"); await x.click("复制模型"); expect(x.w.text()).not.toContain("配置已在别处修改");
});

it("C5 a failed reload after a successful PUT keeps the editor and a persistent error", async () => {
  vi.useFakeTimers(); const x = setup({ failReload: true }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  expect(x.w.find('[role="dialog"]').exists()).toBe(true);
  expect(x.w.get('[role="dialog"]').text()).toContain("读取配置失败");
  expect(x.w.find('[data-operation-result]').exists()).toBe(false);
  await vi.advanceTimersByTimeAsync(5000); await flushPromises();
  expect(x.w.find('[role="dialog"]').exists()).toBe(true);
  expect(x.w.get('[role="dialog"]').text()).toContain("尚未收到匹配的快照");
  await x.w.get('[role="dialog"]').findAll("button").find(b => b.text() === "取消")!.trigger("click"); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("尚未收到匹配的快照");
  expect(x.w.get('[data-operation-result]').attributes("role")).toBe("alert");
  await vi.advanceTimersByTimeAsync(8000);
  expect(x.w.get('[data-operation-result]').text()).toContain("尚未收到匹配的快照");
  expect(x.w.text()).not.toContain("PRIVATE"); expect(x.writes).toHaveLength(1);
});

it("C5 409 is immediately an error while its reload is held; navigation keeps the error and permits the final clarification", async () => {
  vi.useFakeTimers(); const x = setup({ conflict: true }); await flushPromises();
  await x.editModel(); await x.submit();
  const releaseRead = x.holdRead(); x.release(); await flushPromises();
  expect(x.w.find('[role="dialog"]').exists()).toBe(false);
  expect(x.w.get('[data-operation-result]').text()).toContain("配置已在别处修改");
  expect(x.w.get('[data-operation-result]').attributes("role")).toBe("alert");
  await x.click("模型"); releaseRead(); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("已重新加载");
  await vi.advanceTimersByTimeAsync(8000); expect(x.w.get('[data-operation-result]').text()).toContain("已重新加载");
});

async function supersededSave(conflict = false) {
  const x = setup({ controlledReads: true, conflict }); await flushPromises();
  await x.editModel(); await x.submit(); x.release(); await flushPromises();
  if (conflict) {
    expect(x.w.get('[data-operation-result]').text()).toContain("配置已在别处修改");
    expect(x.w.find('[role="dialog"]').exists()).toBe(false);
  } else {
    // Receipt and GET B are not success while the matching snapshot is pending.
    expect(x.w.find('[data-operation-result]').exists()).toBe(false);
    expect(x.w.find('[role="dialog"]').exists()).toBe(true);
  }
  x.setDocument({ ...configFixture(), revision: "b".repeat(64) });
  x.fake.emit({ ...x.snap, sequence: String(Number(x.snap.sequence) + 1), config_revision: "b".repeat(64) }); await flushPromises();
  expect(x.pendingReads).toHaveLength(2); expect(x.pendingReads[0].signal?.aborted).toBe(true);
  if (conflict) expect(x.button("新建模型").attributes("disabled")).toBeDefined();
  else expect(x.w.find('[role="dialog"]').exists()).toBe(true);
  return x;
}

it.each([true, false])("C5 effective SSE replacement failure keeps the draft and shows one timeout error (old first=%s)", async oldFirst => {
  vi.useFakeTimers(); const x = await supersededSave();
  if (oldFirst) { x.pendingReads[0].finish(500); await flushPromises(); }
  x.pendingReads[1].finish(500); await flushPromises();
  if (!oldFirst) { x.pendingReads[0].finish(500); await flushPromises(); }
  expect(x.w.find('[role="dialog"]').exists()).toBe(true);
  await vi.advanceTimersByTimeAsync(5000); await flushPromises();
  expect(x.w.find('[role="dialog"]').text()).toContain("尚未收到匹配的快照");
  await x.w.get('[role="dialog"]').findAll("button").find(b => b.text() === "取消")!.trigger("click"); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("尚未收到匹配的快照");
  expect(x.w.get('[data-operation-result]').attributes("role")).toBe("alert");
  expect(x.w.text()).not.toContain("PRIVATE");
  expect(x.writes).toHaveLength(1); expect(x.reads).toBe(3);
  await x.w.get('[aria-label="关闭操作结果"]').trigger("click"); expect(x.w.find('[data-operation-result]').exists()).toBe(false);
});

it.each([true, false])("C5 successful effective SSE replacement never turns the aborted predecessor into a failure (old first=%s)", async oldFirst => {
  const x = await supersededSave();
  if (oldFirst) { x.pendingReads[0].finish(500); await flushPromises(); }
  x.pendingReads[1].finish(); await flushPromises();
  if (!oldFirst) { x.pendingReads[0].finish(500); await flushPromises(); }
  expect(x.w.get('[data-operation-result]').text()).toBe("配置已保存");
  expect(x.w.find('[role="alert"]').exists()).toBe(false); expect(x.w.find('[role="dialog"]').exists()).toBe(false);
  expect(x.button("新建模型").attributes("disabled")).toBeUndefined();
});

it.each(["navigation", "expiry", "new operation"])("C5 pending effective refresh keeps only current-operation error eligibility after %s", async boundary => {
  vi.useFakeTimers(); const x = await supersededSave(true);
  if (boundary === "navigation") await x.click("模型");
  else if (boundary === "expiry") await vi.advanceTimersByTimeAsync(4000);
  else {
    await x.click("设置"); await x.click("保存并重连"); expect(x.w.get('[data-operation-result]').text()).toBe("设置已保存");
  }
  x.pendingReads.at(-1)!.finish(500); x.pendingReads[0].finish(500); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain(boundary === "new operation" ? "设置已保存" : "重新加载失败");
  await vi.advanceTimersByTimeAsync(8000);
  expect(x.w.find('[data-operation-result]').exists()).toBe(boundary !== "new operation");
});

it("C5 changed connection generation aborts old refresh ownership, which cannot override a newer operation", async () => {
  const x = await supersededSave(true); x.pendingReads[0].finish(500); await flushPromises(); await x.click("重新连接");
  const reconnected = structuredClone(x.snap);
  reconnected.server_epoch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb";
  reconnected.sequence = String(Number(x.snap.sequence) + 1);
  x.fake.emit(reconnected); await flushPromises();
  expect(x.pendingReads[1].signal?.aborted).toBe(true); expect(x.pendingReads.length).toBeGreaterThanOrEqual(2);
  await x.click("设置"); await x.click("保存并重连");
  const latest = x.pendingReads.at(-1)!;
  for (const read of x.pendingReads) if (read !== latest) read.finish(500);
  latest.finish(); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toBe("设置已保存"); expect(x.w.text()).not.toContain("PRIVATE");
});

it.each([200, 500])("C5 conflict refresh clarification belongs to the effective SSE replacement (status %s), not its aborted predecessor", async status => {
  const x = await supersededSave(true); x.pendingReads[0].finish(500); await flushPromises();
  expect(x.w.get('[data-operation-result]').text()).toContain("正在重新加载");
  expect(x.w.text()).not.toContain("重新加载失败");
  x.pendingReads[1].finish(status); await flushPromises();
  expect(x.w.get('[data-operation-result]').attributes("role")).toBe("alert");
  expect(x.w.get('[data-operation-result]').text()).toContain(status === 200 ? "已重新加载" : "重新加载失败");
  expect(x.writes).toHaveLength(1); expect(x.reads).toBe(3);
});

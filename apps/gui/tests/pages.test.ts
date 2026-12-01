// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import Requests from "../src/pages/Requests.vue";
import type { SettingsInvoke } from "../src/transport/settings";
import { fakeControl, fixture } from "./fake-control";
import { requestFixture, sessionFixture } from "./control/test-fixtures";
import { fakeCore } from "./fake-core";
import { localClock } from "../src/control/display";

const wrappers: ReturnType<typeof mount>[] = [];
function setup(s = fixture(), settingsOverride?: SettingsInvoke, fake = fakeControl(s)) {
  let trayListener: (event: unknown) => void = () => {};
  const settingsCalls: { command: string; args?: Record<string, unknown> }[] = [];
  const settingsInvoke = async (command: string, args?: Record<string, unknown>) => {
    settingsCalls.push({ command, args });
    if (settingsOverride) return settingsOverride(command, args);
    if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null };
    if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: "127.0.0.1:18788", config_error: null, token: "missing" };
  };
  const wrapper = mount(App, { attachTo: document.body, props: { transport: fake.transport, settingsInvoke, coreIpc: fakeCore().ipc, trayIpc: { update: async () => {}, listen: async handler => { trayListener = handler; return () => {}; } } } }); wrappers.push(wrapper);
  const page = async (text: string) => { await wrapper.get("nav").findAll("button").find(b => (b.attributes("data-page") || b.text()) === text.replaceAll("链接", "路由"))!.trigger("click"); await flushPromises(); };
  const select = async () => { trayListener({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises(); };
  return { fake, wrapper, page, select, settingsCalls, settingsInvoke };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); });
describe("six Chinese views", () => {
  it("renders empty provider/link libraries and keeps one connected stream", async () => {
    const s = fixture(); s.providers = []; s.endpoints = []; s.selections = [];
    const x = setup(s); await flushPromises();
    expect(x.wrapper.text()).toContain("还没有路由");
    await x.page("提供商"); expect(x.wrapper.text()).toContain("还没有提供商");
    expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
  });
  it("renders an unassigned link without a selection button or a fabricated current/default", async () => {
    const s = fixture(); s.providers = []; s.endpoints[0].upstreams = []; s.endpoints[0].default = "";
    Object.assign(s.selections[0], { current: null, default: null, generation: "", selected_at: "", finishing_sessions: {}, reset_from: null });
    const x = setup(s); await flushPromises();
    expect(x.wrapper.text()).toContain("名单为空");
    expect(x.wrapper.get('[data-card="route"]').attributes('aria-label')).toContain("deepseek");
    expect(x.wrapper.find("[data-choice]").exists()).toBe(false);
    expect(x.wrapper.text()).not.toContain("● 当前"); expect(x.wrapper.get('[data-card="route"]').text()).not.toContain("默认");
    expect(x.wrapper.text()).not.toContain("null");
  });
  it("renders link current/default/finishing/reset warning; usage lives in run status and unknown is not zero", async () => {
    const x = setup(); await flushPromises();
    expect(x.wrapper.get('[data-row="deepseek"]').attributes('data-provider-id')).toBe('a');
    expect(x.wrapper.get('[data-card="model"]').element.parentElement?.title).toContain("上下文 8K · 输出 4K");
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    expect(x.wrapper.text()).toContain("版本未校验"); expect(x.wrapper.text()).toContain(`快照 ${localClock(fixture().generated_at)}`);
    expect(x.wrapper.text()).not.toContain("GUI 启动"); expect(x.wrapper.findAll("button").some(b => b.text() === "启动")).toBe(false);
    await x.page("运行状态"); expect(x.wrapper.get("h1").text()).toBe("用量");
  });
  it.each(["click", "keyboard"])("%s account action requires confirmation and one POST, current follows snapshot", async mode => {
    const x = setup(); await flushPromises(); await x.select();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
    expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
    const confirm = x.wrapper.get('[data-confirm]');
    await confirm.trigger(mode === "click" ? "click" : "keydown", mode === "click" ? {} : { key: "Enter" });
    await confirm.trigger("click"); expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(1);
    x.fake.receipt(); await flushPromises(); expect(x.wrapper.get('[data-row="deepseek"]').attributes('data-provider-id')).toBe('a');
    const s = fixture(); s.sequence = "2"; s.selections[0].generation = "2"; s.selections[0].current = "b"; s.selections[0].finishing_sessions = { a: 1 };
    x.fake.emit(s); await flushPromises(); expect(x.wrapper.get('[data-row="deepseek"]').attributes('data-provider-id')).toBe('b');
  });
  it("Escape cancels without sending; navigation retains one SSE stream", async () => {
    const x = setup(); await flushPromises(); await x.select();
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" }); expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    for (const page of ["实时路由", "提供商", "模型", "运行状态", "设置", "链接"]) await x.page(page);
    expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1); expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
  });
  it("tray confirmation traps reverse Tab and restores the previous focus on Escape", async () => {
    const x = setup(); await flushPromises();
    expect(x.wrapper.get("aside").attributes("inert")).toBeUndefined();
    const b = x.wrapper.get<HTMLButtonElement>('[data-card="target"]'); b.element.focus(); await x.select();
    const dialog = x.wrapper.get('[role="dialog"]'); expect(document.activeElement).toBe(dialog.element);
    expect(x.wrapper.get("aside").attributes("inert")).toBeDefined();
    await dialog.trigger("keydown", { key: "Tab", shiftKey: true });
    expect(document.activeElement?.textContent).toBe("取消");
    let restoredWhileInert: boolean | null = null;
    b.element.addEventListener("focus", () => { restoredWhileInert = x.wrapper.get(".workspace").attributes("inert") !== undefined; });
    await dialog.trigger("keydown", { key: "Escape" }); expect(document.activeElement).toBe(b.element);
    expect(restoredWhileInert).toBe(false);
    expect(x.wrapper.get("aside").attributes("inert")).toBeUndefined();
  });
  it("does not pretend a submitted mutation can be cancelled (same as TUI Escape)", async () => {
    const x = setup(); await flushPromises(); await x.select();
    await x.wrapper.get('[data-confirm]').trigger("click");
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" });
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("正在提交置顶");
    expect(x.wrapper.get('[role="dialog"]').findAll("button").every(b => b.attributes("disabled") !== undefined)).toBe(true);
    x.fake.receipt(); await flushPromises();
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" });
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("等待快照确认置顶");
    expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(1);
  });
  it("C5 selection receipt stays modal until snapshot; its terminal result shares the copy channel and never returns on navigation", async () => {
    vi.useFakeTimers(); const x = setup(); await flushPromises();
    await x.select(); await x.wrapper.get('[data-confirm]').trigger("click");
    expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false); x.fake.receipt(); await flushPromises();
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("等待快照确认置顶");
    expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
    const next = fixture(); next.sequence = "2"; next.selections[0].generation = "2"; next.selections[0].current = "b"; next.selections[0].finishing_sessions = { a: 1 };
    x.fake.emit(next); await flushPromises(); expect(x.wrapper.get('[data-operation-result]').text()).toBe("置顶完成 deepseek：b");
    Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: async () => {} } });
    await x.wrapper.get('[data-card="route"]').trigger('click'); await flushPromises(); await x.wrapper.findAll('button').find(b => b.text() === '复制')!.trigger('click'); await flushPromises(); await x.wrapper.get('[aria-label="收起详细配置"]').trigger('click'); await flushPromises(); await x.wrapper.findAll('button').find(b => b.text() === '关闭')!.trigger('click'); await flushPromises();
    expect(x.wrapper.findAll('[data-operation-result]')).toHaveLength(1); expect(x.wrapper.text()).not.toContain("置顶完成");
    await x.page("模型"); await x.page("链接"); x.fake.emit({ ...next, sequence: "3" }); await flushPromises();
    expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
    expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(1);
  });
  it("C5 failed selection persists through page change/timeout, then a new confirmation clears it without retry", async () => {
    vi.useFakeTimers(); const x = setup(); await flushPromises();
    await x.select(); await x.wrapper.get('[data-confirm]').trigger("click"); x.fake.failReceipt(); await flushPromises();
    expect(x.wrapper.get('[data-operation-result]').attributes("role")).toBe("alert");
    await x.page("模型"); await vi.advanceTimersByTimeAsync(8000); expect(x.wrapper.get('[data-operation-result]').text()).toContain("置顶失败");
    x.fake.emit({ ...fixture(), sequence: "2" }); await flushPromises(); await x.page("链接");
    await x.select(); expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" }); expect(x.wrapper.text()).not.toContain("置顶失败");
    expect(x.fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(1);
  });
  it("projects loaded active sessions through the C4 link filter and reports truncation", async () => {
    const s = fixture(); s.sessions = [sessionFixture(1), { ...sessionFixture(2), provider: "b" }].map(x => ({ ...x, last_activity_at: new Date().toISOString() })); s.counts.sessions_total = 5; s.truncated.sessions = true;
    const x = setup(s); await flushPromises(); await x.page("实时路由");
    expect(x.wrapper.get('[data-stat="sessions"] b').text()).toBe("2"); expect(x.wrapper.get('[data-stat="sessions"]').text()).toBe("2已观测会话");
    const counts = x.wrapper.get('[data-link="deepseek"] [data-link-stat="inflight"]');
    expect([counts.get(".live-link-count-main").text(), counts.get(".live-link-count-active").text(), x.wrapper.get('[data-link="deepseek"] [data-link-requests] .live-link-count-requests').text(), x.wrapper.get('[data-link="deepseek"] [data-link-requests] .live-link-count-total').text()]).toEqual(["0", "2", "0", "2"]);
    expect(counts.attributes("title")).toContain("在途 0 会话"); expect(counts.attributes("title")).toContain("近 30 分钟活跃 2 会话"); expect(counts.attributes("title")).toContain("缓存未过期 2 个请求");
    expect(x.wrapper.text()).toContain("只显示最近 100 个会话");
    // One route needs no filter; the session table and drawer still cover every loaded session.
    expect(x.wrapper.find('[aria-label="按路由筛选"]').exists()).toBe(false);
    expect(x.wrapper.findAll("tbody tr")).toHaveLength(2); expect(x.wrapper.get("tbody").text()).toContain("B");
    expect(x.wrapper.findAll('[data-session]')).toHaveLength(2);
  });
  it("expands at most one request and shows error and unknown token values", async () => {
    const s = fixture(); s.recent_requests = [requestFixture(1), { ...requestFixture(2), error_code: "upstream_timeout", status: "failed", usage: { cached_tokens: null, prompt_tokens: null, output_tokens: null, state: null } }]; s.counts.requests_retained_total = 2;
    const wrapper = mount(Requests, { props: { snapshot: s } }); wrappers.push(wrapper);
    expect(wrapper.text()).toContain("等待服务回答超时"); expect(wrapper.text()).not.toContain("upstream_timeout"); expect(wrapper.text()).toContain("未提供 / 未提供 / 未提供");
    const rows = wrapper.findAll('[data-request]'); await rows[0].trigger("click"); expect(wrapper.findAll('[data-detail]')).toHaveLength(1);
    await rows[1].trigger("click"); expect(wrapper.findAll('[data-detail]')).toHaveLength(1); expect(wrapper.get('[data-detail] small code').text()).toContain(s.recent_requests[1].request_id); expect(wrapper.get('[data-detail] small code').text()).toContain("error_code=upstream_timeout");
    await rows[1].trigger("click"); expect(wrapper.findAll('[data-detail]')).toHaveLength(0);
  });
  it("configuration sanitizes strings and uses only escaped text (no HTML interpretation)", async () => {
    // The shared decoder already rejects C0/ANSI; format characters and HTML reach the view.
    const s = fixture(); s.providers[0].name = '<img src=x onerror=alert(1)>\u200b';
    const x = setup(s); await flushPromises(); await x.page("提供商");
    expect(x.wrapper.text()).toContain("<img src=x onerror=alert(1)>"); expect(x.wrapper.find("img").exists()).toBe(false);
    expect(x.wrapper.text()).not.toContain("\u001b"); expect(x.wrapper.text()).not.toContain("\u200b");
    await x.wrapper.get('[data-provider-select="a"]').trigger('click');
    expect(x.wrapper.text()).toContain("环境变量 FAKE_KEY");
    expect(x.wrapper.text()).not.toContain("修改配置后需重启 Core 生效");
    await x.wrapper.get('[aria-label="关闭提供商详情"]').trigger('click');
    await x.page("链接"); expect(x.wrapper.get('[data-card="model"]').element.parentElement?.title).toContain("上下文 8K");
  });
  it("legacy settings default auto start off, saves exactly four fields and displays inspection read-only", async () => {
    let effective: Record<string, unknown> = { router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: false };
    const x = setup(fixture(), async (command, args) => {
      if (command === "settings_get") return effective;
      if (command === "settings_set") effective = args!.settings as Record<string, unknown>;
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: "127.0.0.1:18788", config_error: null, token: "missing" };
    });
    await flushPromises(); await x.page("设置");
    expect(x.wrapper.get("form").findAll("input")).toHaveLength(3);
    expect(x.wrapper.find('input[name="autostart"]').exists()).toBe(true);
    expect(x.wrapper.get<HTMLInputElement>('input[name="auto_start_core"]').element.checked).toBe(false);
    await x.wrapper.get('input[name="router_path"]').setValue("/test/router"); await x.wrapper.get('input[name="config_path"]').setValue("/test/config.toml");
    await x.wrapper.get("form").trigger("submit"); await flushPromises();
    await x.wrapper.get('input[name="auto_start_core"]').setValue(true); await flushPromises();
    await x.wrapper.get("form").trigger("submit"); await flushPromises();
    expect(x.settingsCalls.filter(c => c.command === "settings_set").at(-1)?.args).toEqual({ settings: { router_source: "custom", router_path: "/test/router", config_path: "/test/config.toml", state_dir: null, auto_start_core: true } });
    expect(x.wrapper.text()).not.toContain("127.0.0.1:18788"); expect(x.wrapper.text()).not.toContain("Core 日志末尾");
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    const paths = x.wrapper.get("[data-core-paths]").text();
    expect(paths).toContain("127.0.0.1:18788"); expect(paths).toContain("令牌状态缺失");
  });
  it("settings save carries the immutable edit revision instead of a background reread", async () => {
    let authorityRevision = "9";
    const x = setup(fixture(), async command => {
      if (command === "settings_get") return { settings: { router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: false }, authority_revision: authorityRevision };
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
    });
    await flushPromises();
    await x.page("设置");
    // A background read observes a newer authority while the renderer still
    // holds the edit snapshot it loaded at revision 9.
    authorityRevision = "10";
    await x.settingsInvoke("settings_get");
    await x.wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(x.settingsCalls.filter(c => c.command === "settings_set").at(-1)?.args).toEqual({
      settings: { router_source: "custom", router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: false },
      expected_revision: "9",
    });
  });
  it("settings save replaces the whole edit basis", async () => {
    let effective: Record<string, unknown> = { router_source: "custom", router_path: "/before/router", config_path: "/before/config.toml", state_dir: null, auto_start_core: false };
    let revision: string | null = "9";
    const x = setup(fixture(), async (command, args) => {
      if (command === "settings_get") return { settings: effective, authority_revision: revision };
      if (command === "settings_set") {
        // The manager canonicalizes the submitted edit and advances authority.
        effective = { ...(args!.settings as Record<string, unknown>), router_path: "/canonical/router" };
        revision = "10";
      }
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/canonical/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: "127.0.0.1:18788", config_error: null, token: "missing" };
    });
    await flushPromises();
    await x.page("设置");
    await x.wrapper.get('input[name="router_path"]').setValue("/edited/router");
    await x.wrapper.get("form").trigger("submit");
    await flushPromises();
    // The refreshed fields and the refreshed revision form one new basis.
    expect(x.wrapper.get<HTMLInputElement>('input[name="router_path"]').element.value).toBe("/canonical/router");
    await x.wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(x.settingsCalls.filter(c => c.command === "settings_set").at(-1)?.args).toEqual({
      settings: { router_source: "custom", router_path: "/canonical/router", config_path: "/before/config.toml", state_dir: null, auto_start_core: false },
      expected_revision: "10",
    });
  });
  it("a rejected settings save keeps the whole old edit basis", async () => {
    const effective = { router_source: "custom", router_path: "/before/router", config_path: null, state_dir: null, auto_start_core: false };
    let reject = true;
    const x = setup(fixture(), async command => {
      if (command === "settings_get") return { settings: effective, authority_revision: "9" };
      if (command === "settings_set" && reject) throw "revision_conflict";
      if (command === "settings_set") return undefined;
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/edited/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
    });
    await flushPromises();
    await x.page("设置");
    await x.wrapper.get('input[name="router_path"]').setValue("/edited/router");
    await x.wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(x.wrapper.get<HTMLInputElement>('input[name="router_path"]').element.value).toBe("/edited/router");
    reject = false;
    await x.wrapper.get("form").trigger("submit");
    await flushPromises();
    expect(x.settingsCalls.filter(c => c.command === "settings_set").at(-1)?.args).toEqual({
      settings: { router_source: "custom", router_path: "/edited/router", config_path: null, state_dir: null, auto_start_core: false },
      expected_revision: "9",
    });
  });
  it("C5 Settings success uses only the shared notice, replaces the old result and expires at 7999/8000ms", async () => {
    vi.useFakeTimers(); const x = setup(); await flushPromises(); await x.page("设置");
    const save = async () => { await x.wrapper.get("form").trigger("submit"); await flushPromises(); };
    await save();
    expect(x.wrapper.find('[data-operation-result]').text()).toBe("设置已保存");
    expect(x.wrapper.text().split("设置已保存")).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(7999); expect(x.wrapper.find('[data-operation-result]').text()).toBe("设置已保存");
    await save(); await vi.advanceTimersByTimeAsync(1); expect(x.wrapper.find('[data-operation-result]').text()).toBe("设置已保存");
    await vi.advanceTimersByTimeAsync(7998); expect(x.wrapper.find('[data-operation-result]').text()).toBe("设置已保存");
    await vi.advanceTimersByTimeAsync(1); expect(x.wrapper.text()).not.toContain("设置已保存");
    await save(); await x.page("模型"); await x.page("设置"); expect(x.wrapper.text()).not.toContain("设置已保存");
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    const paths = x.wrapper.get("[data-core-paths]").text();
    expect(paths).toContain("令牌状态缺失"); expect(paths).toContain("127.0.0.1:18788");
  });
  it.each(["settings_set", "settings_inspect"])("C5 Settings %s failure persists globally across navigation/time until dismiss or next operation", async failedCommand => {
    vi.useFakeTimers(); let failing = true, saves = 0, finish!: () => void, held: Promise<void> | undefined;
    const x = setup(fixture(), async command => {
      if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null };
      if (command === "settings_set") { saves++; await held; }
      if (saves && failing && command === failedCommand) throw "PRIVATE_KEY /private/diagnostic";
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
    });
    await flushPromises(); await x.page("设置");
    const save = async () => { await x.wrapper.get("form").trigger("submit"); await flushPromises(); };
    await save(); expect(x.wrapper.find('[data-operation-result]').text()).toContain("设置操作失败：io");
    expect(x.wrapper.find('[data-operation-result]').attributes("role")).toBe("alert");
    expect(x.wrapper.text().split("设置操作失败：io")).toHaveLength(2); expect(x.wrapper.text()).not.toContain("PRIVATE");
    await x.page("模型"); await vi.advanceTimersByTimeAsync(9000);
    expect(x.wrapper.get('[data-operation-result]').text()).toContain("设置操作失败：io");
    await x.wrapper.get('[aria-label="关闭操作结果"]').trigger("click"); expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
    await x.page("设置"); await save(); expect(x.wrapper.find('[data-operation-result]').attributes("role")).toBe("alert");
    failing = false; held = new Promise(resolve => finish = resolve); await save();
    expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false); expect(x.wrapper.get<HTMLFieldSetElement>("fieldset").element.disabled).toBe(true);
    finish(); await flushPromises(); expect(x.wrapper.get('[data-operation-result]').text()).toBe("设置已保存");
    await vi.advanceTimersByTimeAsync(8000); expect(x.wrapper.text()).not.toMatch(/设置已保存|设置操作失败/);
    expect(x.settingsCalls.filter(c => c.command === "settings_set")).toHaveLength(3);
  });
  it("blocks navigation during delayed settings_set, reconnects and keeps the old snapshot inoperable until the new target arrives", async () => {
    const fake = fakeControl(), fetch = fake.transport.fetch;
    let releaseSave!: () => void, releaseSnapshot!: (response: Response) => void;
    const saved = new Promise<void>(resolve => { releaseSave = resolve; });
    const nextSnapshot = new Promise<Response>(resolve => { releaseSnapshot = resolve; });
    let switched = false;
    fake.transport.fetch = (url, init) => switched && url.endsWith("/snapshot") ? nextSnapshot : fetch(url, init);
    const x = setup(fixture(), async command => {
      if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null };
      if (command === "settings_set") { await saved; switched = true; }
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config.toml", state_dir: "/fake/state", control_addr: "127.0.0.1:18788", config_error: null, token: "ok" };
    }, fake);
    await flushPromises(); await x.page("设置");
    await x.wrapper.get('input[name="config_path"]').setValue("/fake/core-b.toml");
    await x.wrapper.get("form").trigger("submit");
    await x.page("链接");
    expect(x.wrapper.get("h1").text()).toBe("设置");
    expect(x.wrapper.get("nav").findAll("button").every(b => b.element.disabled)).toBe(true);
    expect(x.wrapper.get("[data-services-entry]").attributes("disabled")).toBeDefined();
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    expect(x.wrapper.get("h1").text()).toBe("设置");
    expect(x.settingsCalls.filter(c => c.command === "settings_set")).toHaveLength(1);
    releaseSave(); await flushPromises();
    expect(fake.cancelled).toBe(1);
    expect(x.wrapper.get("nav").findAll("button").every(b => !b.element.disabled)).toBe(true);
    await x.page("链接");
    expect(x.wrapper.findAll('button').find(b => b.text() === '新建路由')!.attributes('disabled')).toBeDefined(); await x.select();
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    expect(fake.calls.filter(c => c.init.method === "POST" && !c.url.endsWith("/api/v3/history/requests/query") && !c.url.includes("/api/v3/usage/"))).toHaveLength(0);
    const coreB = fixture(); coreB.server_epoch = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"; coreB.selections[0].current = "b";
    coreB.selections[0].finishing_sessions = { a: 1 };
    releaseSnapshot(new Response(JSON.stringify(coreB))); await flushPromises();
    expect(x.wrapper.get('[data-row="deepseek"]').attributes('data-provider-id')).toBe('b');
    expect(x.wrapper.get('[data-card="target"]').attributes('disabled')).toBeUndefined();
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(2);
  });
  it.each([
    ["settings_invalid", "settings_invalid"],
    ["PRIVATE_DIAGNOSTIC /private/old-target", "io"],
  ])("allows a full manual repair after settings_get rejects with %s", async (error, code) => {
    const x = setup(fixture(), async command => {
      if (command === "settings_get") throw error;
      if (command === "settings_inspect") return { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/repair/config.toml", state_dir: "/repair/state", control_addr: "127.0.0.1:18789", config_error: null, token: "ok" };
    });
    await flushPromises(); await x.page("设置");
    expect(x.wrapper.text()).toContain(`读取设置失败：${code}`);
    expect(x.wrapper.text()).not.toContain("PRIVATE_DIAGNOSTIC");
    expect(x.wrapper.get<HTMLFieldSetElement>("fieldset").element.disabled).toBe(false);
    await x.wrapper.get('select[name="router_source"]').setValue('custom');
    await x.wrapper.get('input[name="router_path"]').setValue("/repair/router");
    await x.wrapper.get('input[name="config_path"]').setValue("/repair/config.toml");
    await x.wrapper.get('input[name="state_dir"]').setValue("/repair/state");
    await x.wrapper.get("form").trigger("submit"); await flushPromises();
    expect(x.settingsCalls.filter(c => c.command === "settings_set")).toEqual([
      { command: "settings_set", args: { settings: { router_source: "custom", router_path: "/repair/router", config_path: "/repair/config.toml", state_dir: "/repair/state", auto_start_core: false } } },
    ]);
    expect(x.wrapper.text()).toContain("设置已保存");
    await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
    const paths = x.wrapper.get("[data-core-paths]").text();
    expect(paths).toContain("127.0.0.1:18789"); expect(paths).toContain("令牌状态正常");
    expect(x.fake.cancelled).toBe(1);
    expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(2);
  });
  it("asks before leaving Settings with unsaved advanced changes and keeps the draft until discarded", async () => {
    const x = setup(); await flushPromises(); await x.page("设置");
    await x.wrapper.get('input[name="config_path"]').setValue("/draft/config.toml");
    await x.page("模型");
    expect(x.wrapper.get('[role="dialog"]').text()).toContain("放弃未保存的修改");
    expect(x.wrapper.find(".settings-page").exists()).toBe(true);
    await x.wrapper.get("[data-page-discard-cancel]").trigger("click"); await flushPromises();
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    expect(x.wrapper.get<HTMLInputElement>('input[name="config_path"]').element.value).toBe("/draft/config.toml");
    await x.page("模型");
    await x.wrapper.get('[role="dialog"]').trigger("keydown", { key: "Escape" }); await flushPromises();
    expect(x.wrapper.find(".settings-page").exists()).toBe(true); expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    await x.page("模型");
    await x.wrapper.get("[data-page-discard-confirm]").trigger("click"); await flushPromises();
    expect(x.wrapper.find(".settings-page").exists()).toBe(false);
    await x.page("设置");
    expect(x.wrapper.get<HTMLInputElement>('input[name="config_path"]').element.value).not.toBe("/draft/config.toml");
  });
  it("leaves Settings without asking when nothing is unsaved", async () => {
    const x = setup(); await flushPromises(); await x.page("设置");
    await x.page("模型");
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false); expect(x.wrapper.find(".settings-page").exists()).toBe(false);
  });
  it.each([true, false])("reconciles a pending lightweight save across Settings remounts (saved: %s)", async success => {
    let persisted = false, finish!: () => void;
    const pending = new Promise<void>(resolve => { finish = resolve; });
    const x = setup(fixture(), async (command, args) => {
      if (command === "settings_get_lightweight_mode") return persisted;
      if (command === "settings_set_lightweight_mode") {
        await pending;
        if (!success) throw "PRIVATE settings_conflict";
        persisted = args?.enabled === true;
        return persisted;
      }
      if (command === "settings_get") return { router_path: "/fake/router", config_path: null, state_dir: null };
      if (command === "settings_inspect") return { router_available: true, config_error: null };
      if (command === "autostart_status") return false;
    });
    const toggle = () => x.wrapper.get<HTMLInputElement>('input[name="lightweight_mode"]');
    await flushPromises(); await x.page("设置");
    await toggle().setValue(true);
    await x.page("模型");
    expect(x.wrapper.find(".settings-page").exists()).toBe(false);
    await x.page("设置");
    expect(toggle().element.disabled).toBe(true);
    const draft = x.wrapper.get<HTMLInputElement>('input[name="config_path"]');
    await draft.setValue("/draft/config.toml");
    finish(); await flushPromises();
    expect(toggle().element.disabled).toBe(false);
    expect(toggle().element.checked).toBe(success);
    expect(x.wrapper.find("[data-lightweight-error]").exists()).toBe(!success);
    expect(draft.element.value).toBe("/draft/config.toml");
    expect(x.fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
  });
  it("reactive Rust error distinguishes credentials/config from unavailable Core without raw diagnostics", async () => {
    const x = setup(); await flushPromises();
    // Simulate connection loss using the real controller's stream path, not a fabricated UI state.
    x.fake.transport.lastError.value = "token_missing";
    x.fake.failStream(); await flushPromises(); expect(x.wrapper.text()).toContain("配置或凭据有问题");
    x.fake.transport.lastError.value = "connect_failed"; await flushPromises(); expect(x.wrapper.text()).toContain("Core 未启动或控制接口不可达");
  });
});

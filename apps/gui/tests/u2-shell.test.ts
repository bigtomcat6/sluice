// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { coreState, fakeCore } from "./fake-core";
import type { CoreState } from "../src/transport/core";
import { localClock } from "../src/control/display";

const mounted: ReturnType<typeof mount>[] = [];
afterEach(() => { mounted.splice(0).forEach(w => w.unmount()); document.body.replaceChildren(); vi.useRealTimers(); });
async function setup(options: { offline?: boolean; migration?: boolean; router?: boolean; initial?: CoreState; diagnostic?: string; coreError?: boolean; telemetry?: boolean; admission?: boolean; records?: boolean; hang?: boolean } = {}) {
  const snapshot = fixture();
  if (options.diagnostic === "test") snapshot.core = { pid: 123, started_at: 123456, version: "dev", commit: "none", state: "running", test: true };
  if (options.diagnostic === "telemetry" || options.telemetry) snapshot.status.telemetry_degraded = true;
  if (options.diagnostic === "admission" || options.admission) snapshot.status.ready = false;
  if (options.diagnostic === "records" || options.records) { snapshot.data_state = "unavailable"; snapshot.counts = { sessions_total: null, requests_retained_total: null }; snapshot.usage_today_utc = null; snapshot.route_stats = []; snapshot.recent_requests = []; snapshot.sessions = []; }
  const control = fakeControl(snapshot), core = fakeCore(options.initial ?? coreState());
  if (options.offline) control.transport.fetch = async () => { control.transport.lastError.value = "connect_failed"; throw Error("offline_fixture"); };
  else if (options.hang) control.transport.fetch = () => new Promise(() => {});
  if (options.coreError) { const invoke = core.ipc.invoke; core.ipc.invoke = async (command, args) => { if (command === "core_status") throw Error("status_fixture"); return invoke(command, args); }; }
  const tools = { migrationStatus: vi.fn(async () => !!options.migration), migrate: vi.fn(async () => {}), integrate: vi.fn(async () => "synthetic") };
  const w = mount(App, { attachTo: document.body, props: { transport: control.transport, coreIpc: core.ipc, coreToolsIpc: tools,
    settingsInvoke: async command => command === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false }
      : command === "autostart_status" ? false : { router_source: "custom", effective_router_path: "/fake/router", router_available: options.router !== false, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } }); mounted.push(w); await flushPromises();
  const services = async () => { await w.get('[data-services-entry]').trigger("click"); await flushPromises(); };
  const button = (name: string) => w.findAll("button").find(b => b.text() === name)!;
  return { w, core, control, tools, services, button, snapshot };
}

it("removes the header and groups the existing destinations and masking with settings below the status entry", async () => {
  const { w } = await setup();
  expect(w.find('.workspace-header').exists()).toBe(false);
  expect(w.get('nav').findAll('[data-page]').map(b => b.attributes('data-page'))).toEqual(['路由', '实时路由', '提供商', '模型', '运行状态', '脱敏', '应用连接', 'OpenCode 配置', '设置']);
  expect(w.findAll('.nav-group-label').map(n => n.text())).toEqual(['日常', '资源', '记录', '接入']);
  expect(w.get('nav').findAll('svg')).toHaveLength(11);
  expect(w.get('[data-services-entry]').element.compareDocumentPosition(w.get('[data-page="设置"]').element) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect(w.find('.workspace-brand').exists()).toBe(false);
  expect(w.find('[data-connection-summary]').exists()).toBe(false);
});

it.each([
  ['phase', '已连接'], ['version', 'Core dev'], ['validation', '版本未校验'], ['snapshot', `快照 ${localClock(fixture().generated_at)}`],
  ['test', '测试 Core'], ['telemetry', '遥测降级'], ['admission', '不接受新请求'], ['records', '本地记录不可用：unavailable'],
])("keeps header diagnostic %s inside the Services Core section", async (diagnostic, text) => {
  const x = await setup({ diagnostic }); await x.services();
  expect(x.w.get('[data-service-core]').text()).toContain(text);
  expect(x.w.get('[data-service-core]').find('[data-connection-summary]').exists()).toBe(true);
});

it("keeps connection failures, Core state errors and unavailable-path guidance in Core", async () => {
  const x = await setup({ offline: true, router: false, coreError: true }); await x.services();
  const core = x.w.get('[data-service-core]');
  expect(core.text()).toContain('Core 未启动或控制接口不可达');
  expect(core.text()).toContain('Core 状态错误');
  const y = await setup({ offline: true, router: false }); await y.services();
  expect(y.w.get('[data-service-core]').text()).toContain('Core 不可用，请在设置页的高级分区检查 Core 来源或自定义路径');
  expect(y.button('启动').attributes('disabled')).toBeDefined();
});

it("reconnects and disconnects through the relocated controls using the single controller", async () => {
  const x = await setup(); await x.services();
  await x.button('重新连接').trigger('click'); await flushPromises();
  expect(x.control.calls.filter(c => c.url.endsWith('/events'))).toHaveLength(2);
  expect(x.control.cancelled).toBe(1);
  await x.button('断开').trigger('click'); await flushPromises();
  expect(x.control.cancelled).toBe(2);
  expect(x.w.get('[data-service-core]').text()).toContain('已断开');
});

it("starts only through the relocated enabled start control", async () => {
  const x = await setup({ offline: true }); await x.services();
  expect(x.w.get('[data-service-core]').findAll('button').some(b => b.text() === '启动')).toBe(true);
  await x.button('启动').trigger('click'); await flushPromises();
  expect(x.core.calls.filter(c => c.command === 'core_start')).toHaveLength(1);
});

it("retains explicit backup confirmation for migration from the Core section", async () => {
  const x = await setup({ offline: true, migration: true }); await x.services();
  await x.button('迁移配置').trigger('click'); await flushPromises();
  expect(x.w.get('[role="dialog"]').text()).toContain('config.toml.schema3.bak');
  expect(x.w.get('[role="dialog"]').text()).toContain('accounts.json.v1.bak');
  expect(x.tools.migrate).not.toHaveBeenCalled();
  await x.button('确认迁移').trigger('click'); await flushPromises();
  expect(x.tools.migrate).toHaveBeenCalledTimes(1);
  expect(x.core.calls.some(c => c.command === 'core_start')).toBe(false);
});

it("keeps Stop confirmation and modal inert behavior after relocation", async () => {
  const x = await setup({ initial: coreState({ kind: 'running' }) }); await x.services();
  await x.button('停止').trigger('click'); await flushPromises();
  expect(x.w.get('aside').attributes('inert')).toBeDefined();
  expect(x.w.get('.workspace').attributes('inert')).toBeDefined();
  expect(x.w.get('[role="dialog"]').text()).toContain('进行中的请求最多等 30 秒');
  expect(x.core.calls.some(c => c.command === 'core_stop')).toBe(false);
  await x.button('确认停止').trigger('click'); await flushPromises();
  expect(x.core.calls.filter(c => c.command === 'core_stop')).toEqual([{ command: 'core_stop', args: { force: false } }]);
});

it("retains restart identity and inflight confirmation from the Core section", async () => {
  const x = await setup(); x.snapshot.sequence = '2'; x.snapshot.core = { pid: 123, started_at: 123456, version: 'dev', commit: 'none', state: 'running', test: false }; x.snapshot.status.inflight_requests = 3; x.control.emit(x.snapshot); await flushPromises(); await x.services();
  await x.button('重启当前版本…').trigger('click'); await flushPromises();
  expect(x.w.get('[role="dialog"]').text()).toContain('进行中的 3 个请求最多再等 30 秒');
  expect(x.core.calls.some(c => c.command === 'core_manage')).toBe(false);
  await x.button('确认重启').trigger('click'); await flushPromises();
  expect(x.core.calls.filter(c => c.command === 'core_manage')).toEqual([{ command: 'core_manage', args: { expected: { pid: 123, started_at: 123456 }, restart: true, confirmedInflight: 3 } }]);
});

it("does not grant force authority from an elapsed legacy stopping timer", async () => {
  vi.useFakeTimers(); const x = await setup({ initial: coreState({ kind: 'stopping', stop_elapsed_ms: 34750 }) }); await x.services();
  expect(x.button('强制结束')).toBeUndefined();
  await vi.advanceTimersByTimeAsync(250);
  expect(x.button('强制结束')).toBeUndefined();
  expect(x.core.calls.some(c => c.command === 'core_stop')).toBe(false);
});

it("keeps View logs in Core and locates the logs card on the services page", async () => {
  const x = await setup({ offline: true }); await x.services();
  expect(x.w.get('[data-service-core]').findAll('button').some(b => b.text() === '查看日志')).toBe(true);
  await x.button('查看日志').trigger('click'); await flushPromises();
  expect(x.w.find('.settings-page').exists()).toBe(false);
  expect(document.activeElement).toBe(x.w.get('[data-service-logs]').element);
  expect(x.w.get('[data-log-source="startup"]').text()).toContain('line-two');
  expect(x.core.calls.find(c => c.command === 'core_log_tail')?.args).toEqual({ n: 200 });
});

it("puts the status banner above page content and moves focus to the Core heading", async () => {
  const x = await setup({ diagnostic: 'telemetry' });
  expect(x.w.get('main').element.firstElementChild?.classList.contains('status-banner')).toBe(true);
  await x.w.get('.status-banner button').trigger('click'); await flushPromises();
  const heading = x.w.get('[data-core-heading]');
  expect(document.activeElement).toBe(heading.element);
  expect(x.w.get('[data-services-entry]').attributes('aria-current')).toBe('page');
  expect(x.control.calls.filter(c => c.url.endsWith('/events'))).toHaveLength(1);
});

it("describes telemetry-only degradation as usable instead of not ready", async () => {
  const x = await setup({ telemetry: true });
  const banner = x.w.get('.status-banner');
  expect(banner.text()).toContain('服务可用，但本次运行发生过记录失败，请查看服务状态了解详情。');
  expect(banner.text()).not.toContain('服务暂时未就绪');
  expect(x.snapshot.status.telemetry_degraded).toBe(true);
});

it.each([
  [{ telemetry: true, admission: true }, '服务当前不接受新请求'],
  [{ telemetry: true, records: true }, '本地记录不可用'],
  [{ telemetry: true, admission: true, records: true }, '服务当前不接受新请求'],
] as const)("lets an actual readiness or data failure outrank telemetry-only wording %j", async (flags, required) => {
  const x = await setup(flags);
  const text = x.w.get('.status-banner').text();
  expect(text).toContain(required);
  expect(text).not.toContain('服务可用，但本次运行发生过记录失败');
});

it("keeps disconnected guidance ahead of telemetry and the banner action", async () => {
  const x = await setup({ offline: true, telemetry: true });
  const banner = x.w.get('.status-banner');
  expect(banner.text()).toContain('Core 未启动或控制接口不可达');
  expect(banner.text()).not.toContain('服务可用，但本次运行发生过记录失败');
  await banner.get('button').trigger('click'); await flushPromises();
  expect(document.activeElement).toBe(x.w.get('[data-core-heading]').element);
});

it("shows waiting guidance before the first snapshot and no banner once fully ready", async () => {
  const waiting = await setup({ hang: true });
  expect(waiting.w.get('.status-banner').text()).toContain('正在等待本机服务，可查看服务状态检查或启动。');
  const ready = await setup();
  expect(ready.w.find('.status-banner').exists()).toBe(false);
});

it("keeps route-edit inert and navigation guards on the relocated banner", async () => {
  const x = await setup({ diagnostic: 'telemetry' });
  await x.w.get('[data-card="model"]').trigger('click'); await flushPromises();
  expect(x.w.get('aside').attributes('inert')).toBeDefined();
  expect(x.w.get('.status-banner').attributes('inert')).toBeDefined();
  expect(x.w.get('.status-banner button').attributes('disabled')).toBeDefined();
  await x.w.get('.status-banner button').trigger('click'); await flushPromises();
  expect(x.w.find('[data-service-core]').exists()).toBe(false);
  expect(x.w.find('[data-route-dialog]').exists()).toBe(true);
});

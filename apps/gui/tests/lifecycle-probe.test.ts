// @vitest-environment jsdom
import {afterEach, expect, it, vi} from 'vitest';
import {readFileSync} from 'node:fs';
import {mount, flushPromises} from '@vue/test-utils';
import App from '../src/App.vue';
import {fakeCore, coreState} from './fake-core';
import {fakeManager} from './fake-manager';
import {fakeControl, fixture as controlFixture} from './fake-control';

type TrialWindow = Window & {__lifecycleProbe?: boolean; __TAURI_INTERNALS__?: {invoke(command: string, input: {action: {kind: string}}): Promise<void>}};
const trial = window as unknown as TrialWindow;
const wrappers: ReturnType<typeof mount>[] = [];
const script = () => new Function(`return (${readFileSync('src/dev/lifecycle-probe.js', 'utf8')})`)() as (mode: string) => Promise<void>;
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); delete trial.__lifecycleProbe; delete trial.__TAURI_INTERNALS__; document.body.replaceChildren(); vi.useRealTimers(); });

function fixture(refusals = 0) {
  const actions: string[] = [];
  trial.__TAURI_INTERNALS__ = {invoke: async (command, {action}) => { expect(command).toBe('lifecycle_probe'); actions.push(action.kind); }};
  document.body.innerHTML = '<button data-services-entry>Core</button>';
  const clicks = {prepare: 0, schedule: 0, quit: 0};
  document.querySelector('button')!.addEventListener('click', () => {
    document.body.insertAdjacentHTML('beforeend', '<article data-core-service><p data-runtime-build>fixture A</p><button data-prepare-core>准备 App 内置 Core</button><button data-schedule-core disabled>空闲时更新</button><button data-gui-quit>退出 GUI</button></article>');
    document.querySelector('[data-prepare-core]')!.addEventListener('click', () => { clicks.prepare++; (document.querySelector('[data-schedule-core]') as HTMLButtonElement).disabled = false; });
    document.querySelector('[data-schedule-core]')!.addEventListener('click', () => { clicks.schedule++; if (refusals-- > 0) { document.querySelector('[data-core-service]')!.insertAdjacentHTML('beforeend', '<p>revision_conflict</p>'); return; } document.body.insertAdjacentHTML('beforeend', '<p data-core-job>等待自然空闲</p>'); });
    document.querySelector('[data-gui-quit]')!.addEventListener('click', () => { clicks.quit++; });
  });
  return {actions, clicks};
}

it('observes through the fixed native command without any mutation', async () => {
  const f = fixture(); await script()('observe');
  expect(f.actions).toEqual(['mounted', 'observed']);
  expect(f.clicks).toEqual({prepare: 0, schedule: 0, quit: 0});
});
it('ordinary quit clicks the existing GUI control exactly once after observation', async () => {
  const f = fixture(); await script()('quit');
  expect(f.actions).toEqual(['mounted', 'observed']);
  expect(f.clicks).toEqual({prepare: 0, schedule: 0, quit: 1});
});
it('observes the reservation and completed switch before ordinary quit', async () => {
  const f = fixture(); const running = script()('schedule_idle');
  await flushPromises();
  expect(f.clicks).toEqual({prepare: 1, schedule: 1, quit: 0});
  expect(f.actions).toEqual(['mounted', 'observed']);
  document.querySelector('[data-core-job]')!.textContent = '更新状态：completed';
  await running;
  expect(f.actions).toEqual(['mounted', 'observed', 'observed']);
  expect(f.clicks).toEqual({prepare: 1, schedule: 1, quit: 1});
});
// A page shaped like the real service card: stop/start/restart are the only way between states.
function controlsFixture() {
  const actions: string[] = []; let running = true, dialog = false, refuse = '';
  const render = () => {
    const card = document.querySelector('[data-core-service]')!;
    card.innerHTML = '<p data-runtime-build>A</p><button data-gui-quit>退出 GUI</button>'
      + (running ? '<button data-core-stop>停止</button><button data-core-restart>重启当前版本…</button>' : '<button data-core-start>启动</button>')
      + (dialog ? '<button data-core-confirm>确认</button>' : '') + `<p>${refuse}</p>`;
    card.querySelector('[data-core-stop]')?.addEventListener('click', () => { pending = 'stop'; dialog = true; render(); });
    card.querySelector('[data-core-restart]')?.addEventListener('click', () => { pending = 'restart'; dialog = true; render(); });
    card.querySelector('[data-core-start]')?.addEventListener('click', () => { running = true; clicks.push('start'); fresh = true; render(); });
    card.querySelector('[data-gui-quit]')!.addEventListener('click', () => { clicks.push('quit'); });
    card.querySelector('[data-core-confirm]')?.addEventListener('click', () => {
      clicks.push(pending); dialog = false;
      if (hooks.reject) { refuse = `${'a'.repeat(32)}：rejected`; hooks.reject = false; render(); return; }
      if (pending === 'stop') running = false; else fresh = true;
      render();
    });
  };
  let pending = '', fresh = false;
  const clicks: string[] = [], hooks = {reject: false, closeDialog: false, slowProof: 0};
  document.body.innerHTML = '<button data-services-entry>Core</button><article data-core-service></article>';
  document.querySelector('[data-services-entry]')!.addEventListener('click', render);
  trial.__TAURI_INTERNALS__ = {invoke: async (_command, {action}) => {
    const kind = action.kind;
    if (kind.startsWith('menu_')) {
      actions.push(kind);
      if (kind === 'menu_start') { running = true; clicks.push('menu_start'); fresh = true; render(); return; }
      pending = kind === 'menu_stop' ? 'stop' : 'restart'; dialog = !hooks.closeDialog; hooks.closeDialog = false; render(); return;
    }
    if (kind === 'stopped' && running) throw new Error('still_running');
    if (hooks.slowProof && kind !== 'mounted') await new Promise(resolve => setTimeout(resolve, hooks.slowProof));
    if (kind === 'changed') { if (!fresh) throw new Error('same_core'); fresh = false; }
    actions.push(kind);
  }};
  return {actions, clicks, hooks};
}
const settled = async (run: Promise<void>) => { await vi.runAllTimersAsync(); await run; };

it('core_controls walks card and menu controls through every native receipt, then quits', async () => {
  vi.useFakeTimers(); const f = controlsFixture();
  await settled(script()('core_controls'));
  expect(f.actions).toEqual(['mounted', 'stopped', 'changed', 'changed', 'menu_restart', 'changed', 'menu_stop', 'stopped', 'menu_start', 'changed']);
  expect(f.clicks).toEqual(['stop', 'start', 'restart', 'restart', 'stop', 'menu_start', 'quit']);
});
it('core_controls repeats a mutation only after the manager rejected it', async () => {
  vi.useFakeTimers(); const f = controlsFixture(); f.hooks.reject = true;
  await settled(script()('core_controls'));
  expect(f.clicks.slice(0, 2)).toEqual(['stop', 'stop']);
  expect(f.actions).not.toContain('failed');
});
it('core_controls waits out a proof the manager holds during its transaction', async () => {
  vi.useFakeTimers(); const f = controlsFixture(); f.hooks.slowProof = 6000;
  await settled(script()('core_controls'));
  expect(f.actions).not.toContain('failed');
  expect(f.clicks.at(-1)).toBe('quit');
});
it('core_controls reopens a dialog the page closed before confirmation', async () => {
  vi.useFakeTimers(); const f = controlsFixture(); f.hooks.closeDialog = true;
  await settled(script()('core_controls'));
  expect(f.actions.filter(a => a === 'menu_restart')).toHaveLength(2);
  expect(f.clicks.filter(c => c === 'restart')).toHaveLength(2);
  expect(f.actions).not.toContain('failed');
});
it('schedule repeats only after a rejected reservation', async () => {
  const f = fixture(1); const running = script()('schedule_idle');
  await vi.waitFor(() => expect(document.querySelector('[data-core-job]')).toBeTruthy(), {timeout: 3000});
  expect(f.clicks.schedule).toBe(2);
  await flushPromises();
  document.querySelector('[data-core-job]')!.textContent = '更新状态：completed';
  await running;
  expect(f.clicks.quit).toBe(1);
});
it('rejects an unknown mode before DOM or native actions', async () => {
  const f = fixture(); await expect(script()('exec')).rejects.toThrow('fixture_mode');
  expect(f.actions).toEqual([]); expect(document.querySelector('[data-core-service]')).toBeNull();
});
it('an unavailable control reports failure without retrying a mutation', async () => {
  vi.useFakeTimers(); const f = fixture(); (document.querySelector('button') as HTMLButtonElement).disabled = true;
  await script()('quit');
  expect(f.actions).toEqual(['failed']); expect(f.clicks).toEqual({prepare: 0, schedule: 0, quit: 0});
});
it('a hung native observation times out without continuing or replaying', async () => {
  vi.useFakeTimers(); const f = fixture();
  trial.__TAURI_INTERNALS__ = {invoke: async (_command, {action}) => {
    f.actions.push(action.kind); if (action.kind === 'mounted') await new Promise(() => {});
  }};
  const running = script()('quit');
  await vi.advanceTimersByTimeAsync(5100);
  expect(f.actions).toEqual(['mounted', 'failed']);
  expect(f.clicks).toEqual({prepare: 0, schedule: 0, quit: 0});
  await running;
});
it('a stopped managed Core keeps the menu Start available while its control read waits for verification', async () => {
  const manager = fakeManager(), core = fakeCore(coreState({kind: 'none'})), models: {can_start: boolean; connection: string}[] = [];
  manager.raw.status.core={state:'absent',identity:null,build:null};manager.raw.core.kind='none';manager.raw.core.elapsed_ms=0;manager.raw.native_seam.compatibility=null;
  core.ipc.manager = manager.ipc;
  const control = fakeControl(controlFixture());
  control.transport.fetch = async () => new Response(JSON.stringify({...controlFixture(), api_version: 999}));
  const wrapper = mount(App, {attachTo: document.body, props: {
    coreIpc: core.ipc, transport: control.transport,
    settingsInvoke: async command => command === 'settings_get' ? {router_path: '/fake/router', config_path: null, state_dir: null} : {router_source: 'custom', router_available: true, effective_router_path: '/fake/router', config_path: '/fake/config.toml', state_dir: '/fake/state'},
    trayIpc: {update: async model => { models.push(model as never); }, listen: async () => () => {}},
    coreToolsIpc: {migrationStatus: async () => false, migrate: async () => {}, integrate: async () => ''},
  }});
  wrappers.push(wrapper); await flushPromises();
  expect(models.at(-1)).toMatchObject({connection: '等待 Core 验证', can_start: true});
});
it('the real App controls keep a pending update when the probe invokes ordinary quit', async () => {
  const manager = fakeManager(), core = fakeCore(coreState({kind: 'running'})), snapshot = controlFixture();
  snapshot.core_build = {version: '0.1.0', commit: 'a'.repeat(40)};
  snapshot.core = {pid: 123, started_at: 1700000000000, version: '0.1.0', commit: 'a'.repeat(40), state: 'running', test: false};
  manager.raw.status.job = {operation_id: 'a'.repeat(32), kind: 'idle_restart', state: 'waiting_idle', result_code: null};
  core.ipc.manager = manager.ipc;
  const control = fakeControl(snapshot);
  const wrapper = mount(App, {attachTo: document.body, props: {
    coreIpc: core.ipc, transport: control.transport,
    settingsInvoke: async command => command === 'settings_get' ? {router_path: '/fake/router', config_path: null, state_dir: null} : {router_source: 'custom', router_available: true, effective_router_path: '/fake/router', config_path: '/fake/config', state_dir: '/fake/state', control_addr: null, config_error: null, token: 'ok', app_source: '/Applications/Test.app'},
    trayIpc: {update: async () => {}, listen: async () => () => {}},
    coreToolsIpc: {migrationStatus: async () => false, migrate: async () => {}, integrate: async () => ''},
  }});
  wrappers.push(wrapper); await flushPromises();
  const actions: string[] = [];
  trial.__TAURI_INTERNALS__ = {invoke: async (_command, {action}) => {actions.push(action.kind);}};
  await script()('quit'); await flushPromises();
  expect(actions).toEqual(['mounted', 'observed']);
  expect(wrapper.get('[data-core-job]').text()).toContain('等待自然空闲');
  expect(core.calls.filter(c => c.command === 'gui_quit')).toHaveLength(1);
  expect(core.calls.filter(c => c.command === 'core_stop' || c.command === 'core_quit_confirm')).toHaveLength(0);
  expect(manager.calls.filter(c => c.command === 'manager_action')).toHaveLength(0);
});

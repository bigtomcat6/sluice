// @vitest-environment jsdom
import { expect, it, vi } from 'vitest';
import { readFileSync } from 'node:fs';
import { mount, flushPromises } from '@vue/test-utils';
import App from '../src/App.vue';
import { fakeControl, fixture } from './fake-control';
import { fakeCore } from './fake-core';

it.each(['g1', 'g2'])('%s injected external-mode probe recognizes the real pipeline, without a selection write', async name => {
  vi.useFakeTimers();
  const snap = fixture(); snap.endpoints[0].id = 'lab'; snap.endpoints[0].default = 'go-a';
  snap.endpoints[0].upstreams = snap.endpoints[0].upstreams.map((u, i) => ({ ...u, provider: i ? 'go-b' : 'go-a' }));
  snap.providers.forEach((p, i) => { p.id = i ? 'go-b' : 'go-a'; });
  Object.assign(snap.selections[0], { endpoint: 'lab', current: 'go-a', default: 'go-a', finishing_sessions: {}, reset_from: null });
  const fake = fakeControl(snap), actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = {
    transformCallback: () => 1,
    invoke: async (_command: string, args: any) => { if (!args.action) return 1; actions.push(args.action); return { icon: true, stop_enabled: false, start_enabled: false }; },
  };
  (window as any).__TAURI_EVENT_PLUGIN_INTERNALS__ = { unregisterListener() {} };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: fakeCore().ipc,
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => '' },
    settingsInvoke: async command => command === 'settings_get' ? { router_path: '/fake/router', config_path: '/fake/config', state_dir: '/fake/state', auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: '/fake/config', state_dir: '/fake/state', control_addr: null, token: 'ok', config_error: null },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } });
  try {
    await flushPromises();
    const run = new Function(`return (${readFileSync(`src/dev/${name}-probe.js`, 'utf8')})`)()('external');
    await flushPromises(); await vi.advanceTimersByTimeAsync(15050); await run;
    expect(actions).toContainEqual({ kind: 'report', step: 'external', ok: true });
    expect(actions).toContainEqual({ kind: 'report', step: 'complete', ok: true });
    expect(fake.calls.some(c => c.init.method !== 'GET')).toBe(false);
  } finally {
    w.unmount(); document.body.replaceChildren(); delete (window as any)[`__${name}Probe`];
    delete (window as any).__TAURI_INTERNALS__; delete (window as any).__TAURI_EVENT_PLUGIN_INTERNALS__; localStorage.clear(); vi.useRealTimers();
  }
});

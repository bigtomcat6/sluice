// @vitest-environment jsdom
import { expect, it, vi } from "vitest";
import { mount, flushPromises } from "@vue/test-utils";
import { readFileSync } from "node:fs";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";

it("actual workflow probe opens the second model form after GET wins the first-save SSE race", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const snap = fixture(); snap.providers = []; snap.endpoints = []; snap.selections = [];
  let wire = { router_version: 6, revision: snap.config_revision, models: [] as { id: string; context_limit: number; output_limit: number }[], providers: [], links: [], schedules: [], groups: [], presets: [], max_concurrent_requests: 32 };
  const fake = fakeControl(snap), fetch = fake.transport.fetch, core = fakeCore(), invoke = core.ipc.invoke;
  let active = false, puts = 0, sequence = 1;
  const putWaiters: (() => void)[] = [], nextPut = () => new Promise<void>(resolve => putWaiters.push(resolve));
  fake.transport.fetch = async (url, init) => {
    if (!active) throw Error("connect_failed");
    if (!url.endsWith("/config")) return fetch(url, init);
    if (init.method === "GET") return new Response(JSON.stringify(wire));
    const body = JSON.parse(init.body!); puts++; putWaiters.shift()?.();
    if (body.base_revision !== wire.revision) return new Response("{}", { status: 409 });
    wire = { ...wire, revision: (puts + 10).toString(16).repeat(64), models: body.models.map((m: any) => ({ ...m, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false })) };
    return new Response(JSON.stringify({ revision: wire.revision, warnings: [], selections: {} }));
  };
  core.ipc.invoke = async (command, args) => { if (command === "core_start") active = true; return invoke(command, args); };
  const reports: { kind: string; step?: string; ok?: boolean }[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (command: string, { action }: any) => {
    expect(command).toBe("c3_probe"); reports.push(action);
    // Bound this regression at ModelsSaved, before any provider/key or data-plane stage.
    if (action.step === "models_saved") throw Error("bounded_test_end");
  } };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: core.ipc,
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => "" },
    settingsInvoke: async command => command === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, token: "ok", config_error: null },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } });
  const source = readFileSync("src/dev/c3-probe.js", "utf8");
  const firstPut = nextPut(), secondPut = nextPut();
  const running = new Function(`return (${source})`)()("workflow");
  const publish = async () => { fake.emit({ ...snap, sequence: String(++sequence), config_revision: wire.revision }); await flushPromises(); };
  try {
    await flushPromises();
    await firstPut; await flushPromises();
    // GET B alone must not close the editor; the matching snapshot does.
    expect(w.find('[role="dialog"]').exists()).toBe(true);
    expect(w.get<HTMLInputElement>('[name="id"]').element.value).toBe("fake-big");
    await w.get('[data-model-row="fake-big"]').trigger("click");
    expect(w.get('[data-edit-model="fake-big"]').attributes("disabled")).toBeDefined();
    expect(puts).toBe(1);
    await publish(); await flushPromises();
    await w.get('[data-model-row="fake-big"]').trigger("click");
    expect(w.get("[data-model-facts]").text().replace(/[,\s]/g, "")).toContain("上下文200K200000最大输出4K4096");
    // The second form likewise waits for its matching snapshot before closing.
    await secondPut; await flushPromises();
    expect(puts).toBe(2);
    expect(w.find('[role="dialog"]').exists()).toBe(true);
    expect(w.get<HTMLInputElement>('[name="id"]').element.value).toBe("fake-small");
    expect(reports.map(a => a.step)).toContain("small_form_opened");
    await publish(); await flushPromises();
    expect(w.find('[role="dialog"]').exists()).toBe(false);
    await w.get('[data-model-row="fake-small"]').trigger("click");
    expect(w.find('[data-edit-model="fake-small"]').exists()).toBe(true);
    await running;
    expect(reports.map(a => a.step)).toEqual(["ready", "core_started", "big_form_opened", "big_editor_closed", "big_card_visible", "big_card_ready", "small_form_waiting", "small_form_opened", "models_saved", "failed"]);
    expect(reports.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
    expect(wire.models.map(({ id, context_limit, output_limit }) => ({ id, context_limit, output_limit }))).toEqual([{ id: "fake-big", context_limit: 200000, output_limit: 4096 }, { id: "fake-small", context_limit: 50000, output_limit: 1024 }]);
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
  } finally {
    w.unmount(); await vi.advanceTimersByTimeAsync(15000); await running;
    document.body.replaceChildren(); delete (window as any).__c3Probe; delete (window as any).__TAURI_INTERNALS__; vi.useRealTimers();
  }
});

it("migration probe uses the real backup confirmation before schema4 owned start/stop", async () => {
  const fake = fakeControl(), core = fakeCore(), fetch = fake.transport.fetch, invoke = core.ipc.invoke;
  let legacy = true, migrated = 0, active = false;
  fake.transport.fetch = async (url, init) => { if (!active) throw Error("config_invalid"); return fetch(url, init); };
  core.ipc.invoke = async (command, args) => {
    if (command === "core_start") { expect(legacy).toBe(false); expect(migrated).toBe(1); active = true; }
    const result = await invoke(command, args);
    if (command === "core_stop") setTimeout(() => core.emit(coreState({ revision: 10, kind: "exited", code: 0 })), 0);
    return result;
  };
  const reports: { kind: string; step?: string; ok?: boolean }[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (command: string, { action }: any) => { expect(command).toBe("c3_probe"); reports.push(action); } };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: core.ipc,
    coreToolsIpc: { migrationStatus: async () => legacy, migrate: async () => {
      const dialog = w.get('[role="dialog"]').text(); expect(dialog).toContain("config.toml.schema3.bak"); expect(dialog).toContain("accounts.json.v1.bak");
      expect(core.calls.filter(c => c.command === "core_start")).toHaveLength(0); migrated++; legacy = false;
    }, integrate: async () => "" },
    settingsInvoke: async command => command === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, token: "missing", config_error: "config_invalid" },
    trayIpc: { update: async () => {}, listen: async () => () => {} },
  } });
  try {
    const source = readFileSync("src/dev/c3-probe.js", "utf8");
    await new Function(`return (${source})`)()("migration");
    expect(reports.map(a => a.step ?? a.kind)).toEqual(["ready", "core_started", "stop_confirm", "stopped", "probe_complete", "quit"]);
    expect(migrated).toBe(1);
    expect(core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
    expect(core.calls.filter(c => c.command === "core_stop")).toEqual([{ command: "core_stop", args: { force: false } }]);
  } finally { w.unmount(); document.body.replaceChildren(); delete (window as any).__c3Probe; delete (window as any).__TAURI_INTERNALS__; }
});

// 旧的单目标切换/确认栏界面已按路由策略规格（§8）删除；这个实机探针要在 Task 18 连同 scripts/c4_trial 和 Rust 侧一起改写成第 5 版，届时去掉 skip。
it.skip("C3 workflow creates and expands the route through atomic pipeline saves, excluding ineligible targets", async () => {
  vi.useFakeTimers();
  const snap = fixture(), endpoint = structuredClone(snap.endpoints[0]), provider = structuredClone(snap.providers[0]), selection = structuredClone(snap.selections[0]);
  snap.providers = []; snap.endpoints = []; snap.selections = [];
  let wire: any = { revision: snap.config_revision, models: [], providers: [], links: [], presets: [] }, active = false, sequence = 1;
  const fake = fakeControl(snap), fetch = fake.transport.fetch, core = fakeCore(), invoke = core.ipc.invoke, writes: any[] = [], reports: any[] = [];
  fake.transport.fetch = async (url, init) => {
    if (!active) throw Error('connect_failed');
    if (!url.endsWith('/config')) return fetch(url, init);
    if (init.method === 'GET') return new Response(JSON.stringify(wire));
    const body = JSON.parse(init.body!); writes.push(body);
    wire = { revision: writes.length.toString(16).padStart(64, '0'), models: body.models.map((m: any) => ({ ...m, thinking_levels: ['follow', 'off', 'low', 'high', 'max'], thinking_known: false })), providers: body.providers.map((p: any) => ({ ...p, auth: { type: 'api', has_key: true, key_hint: '' } })), links: body.links, presets: [] };
    snap.config_revision = wire.revision; snap.sequence = String(++sequence);
    snap.providers = wire.providers.map((p: any) => ({ ...provider, id: p.id, name: p.id, base_url: p.base_url, models: p.models.map((m: any) => ({ ...wire.models.find((x: any) => x.id === m.model), id: m.model, upstream: m.upstream ?? m.model })) }));
    const eligible = (l: any) => wire.providers.filter((p: any) => p.models.some((m: any) => m.model === l.model)).map((p: any) => p.id);
    snap.endpoints = wire.links.map((l: any) => ({ ...endpoint, ...l, default: eligible(l)[0], context_limit: Math.min(...wire.models.filter((m: any) => l.models.includes(m.id)).map((m: any) => m.context_limit)), output_limit: Math.min(...wire.models.filter((m: any) => l.models.includes(m.id)).map((m: any) => m.output_limit)), upstreams: eligible(l).map((id: string) => ({ provider: id, model: l.model })) }));
    snap.selections = wire.links.map((l: any) => ({ ...selection, endpoint: l.id, current: body.selections?.[l.id] ?? eligible(l)[0], default: eligible(l)[0], generation: String(sequence), finishing_sessions: {}, reset_from: null }));
    fake.emit(structuredClone(snap));
    return new Response(JSON.stringify({ revision: wire.revision, warnings: [], selections: Object.fromEntries(Object.entries(body.selections ?? {}).map(([id, provider]) => [id, { provider, generation: sequence, changed: true }])) }));
  };
  core.ipc.invoke = async (command, args) => { if (command === 'core_start') active = true; return invoke(command, args); };
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_command: string, { action }: any) => { reports.push(action); if (action.step === 'gray_provider') throw Error('bounded_test_end'); } };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: core.ipc,
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => '' },
    settingsInvoke: async command => command === 'settings_get' ? { router_path: '/fake/router', config_path: '/fake/config', state_dir: '/fake/state', auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: '/fake/config', state_dir: '/fake/state', control_addr: null, token: 'ok', config_error: null }, trayIpc: { update: async () => {}, listen: async () => () => {} },
  } });
  const run = new Function(`return (${readFileSync('src/dev/c3-probe.js', 'utf8')})`)()('workflow');
  try {
    await flushPromises(); await vi.advanceTimersByTimeAsync(15050); await run;
    expect(reports).toContainEqual({ kind: 'report', step: 'gray_provider', ok: true });
    expect(wire.links).toEqual([{ id: 'build', models: ['fake-big', 'fake-small'], model: 'fake-big' }]);
    expect(writes.filter(p => p.selections)).toHaveLength(2);
  } finally { w.unmount(); document.body.replaceChildren(); delete (window as any).__c3Probe; delete (window as any).__TAURI_INTERNALS__; localStorage.clear(); vi.useRealTimers(); }
});

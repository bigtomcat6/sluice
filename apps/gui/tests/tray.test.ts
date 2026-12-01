// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { flushPromises, mount } from "@vue/test-utils";
import App from "../src/App.vue";
import { fakeControl, fixture } from "./fake-control";
import { coreState, fakeCore } from "./fake-core";
import { decodeSettings } from "../src/transport/settings";
import { trayAction } from "../src/transport/tray";
import { createTauriFetch, CONTROL_URL, type ControlEvent } from "../src/transport/tauri-fetch";
import { v2Capabilities, v4Capabilities } from "./capability-fixture";
import { configFixture } from "./config-fixture";

const wrappers: ReturnType<typeof mount>[] = [];
function setup(options: { auto?: boolean; error?: string; owned?: boolean; settingsError?: boolean; snapshot?: ReturnType<typeof fixture>; save?: Promise<void>; router?: string; settingsReady?: Promise<void>; capabilities?: () => Response | Promise<Response> } = {}) {
  const control = fakeControl(options.snapshot), core = fakeCore(coreState({ kind: options.owned ? "running" : "none" }));
  const transportFetch = control.transport.fetch;
  if (options.capabilities) control.transport.fetch = (url, init) => {
    if (!url.endsWith("/failover/capabilities")) return transportFetch(url, init);
    control.calls.push({ url, init });
    return Promise.resolve(options.capabilities!());
  };
  if (options.error) control.transport.fetch = async (url, init) => { control.calls.push({ url, init }); control.transport.lastError.value = options.error!; throw Error(options.error); };
  const models: any[] = [];
  let receive: ((event: unknown) => void) | undefined;
  const trayIpc = { update: async (model: unknown) => { models.push(model); }, listen: async (handler: (event: unknown) => void) => { receive = handler; return () => { receive = undefined; }; } };
  const settingsInvoke = async (command: string) => {
    await options.settingsReady;
    if (options.settingsError) throw "settings_invalid";
    if (command === "settings_get") return { router_path: options.router ?? "/fake/router", config_path: null, state_dir: null, ...(options.auto === undefined ? {} : { auto_start_core: options.auto }) };
    if (command === "settings_set") await options.save;
    return { router_source: "custom", effective_router_path: options.router ?? "/fake/router", router_available: !!(options.router ?? "/fake/router"), config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
  };
  const wrapper = mount(App, { props: { transport: control.transport, coreIpc: core.ipc, settingsInvoke, trayIpc } }); wrappers.push(wrapper);
  const emit = (event: unknown) => receive?.(event);
  const button = (text: string) => wrapper.findAll("button").find(b => b.text() === text)!;
  return { wrapper, control, core, models, emit, button };
}
afterEach(() => { wrappers.splice(0).forEach(w => w.unmount()); vi.useRealTimers(); });

it.each(["pending", "v2", "HTTP 503"])("tray capability %s disables choices and rejects a cached select event", async state => {
  let resolve!: (value: Response) => void;
  const pending = new Promise<Response>(r => resolve = r);
  const x = setup({ capabilities: () => state === "pending" ? pending : state === "v2" ? new Response(JSON.stringify(v2Capabilities)) : new Response("", { status: 503 }) });
  await flushPromises();
  expect(x.models.at(-1).endpoints[0].accounts.every((a: { enabled: boolean }) => !a.enabled)).toBe(true);
  x.emit({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises();
  expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
  expect(x.control.calls.filter(c => c.url.endsWith("/selection"))).toHaveLength(0);
  if (state === "pending") {
    resolve(new Response(JSON.stringify(v4Capabilities))); await flushPromises();
    expect(x.models.at(-1).endpoints[0].accounts.find((a: { id: string }) => a.id === "b").enabled).toBe(true);
  }
});

it("empty and null-current snapshots publish safe empty tray choices and reject cached selection events", async () => {
  for (const link of [false, true]) {
    const s = fixture(); s.providers = [];
    if (link) {
      s.endpoints[0].upstreams = []; s.endpoints[0].default = "";
      Object.assign(s.selections[0], { current: null, default: null, generation: "", selected_at: "", finishing_sessions: {}, reset_from: null });
    } else { s.endpoints = []; s.selections = []; }
    const x = setup({ snapshot: s }); await flushPromises();
    expect(x.models.at(-1)).toMatchObject({ title: "—", connection: "已连接", endpoints: link ? [{ id: "deepseek", model: "deepseek", accounts: [] }] : [] });
    x.emit({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises();
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    expect(x.control.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
  }
});

// C7 rows use atomic PUT, covered in c7-routes; the tray retains standalone POST.
it("tray selection opens confirmation; only confirmation sends one POST", async () => {
  const x = setup(); await flushPromises();
  x.emit({ kind: "select", endpoint: "deepseek", account: "b" });
  await flushPromises();
  expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
  expect(x.control.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
  x.emit({ kind: "select", endpoint: "deepseek", account: "a" });
  const confirm = x.wrapper.get("[data-confirm]"); await confirm.trigger("click"); await confirm.trigger("click");
  expect(x.control.calls.filter(c => c.init.method === "POST")).toHaveLength(1);
});
it("projects only snapshot current, updates on snapshots/stale/phase and rechecks cached events", async () => {
  vi.useFakeTimers(); const x = setup(); await flushPromises();
  expect(x.models.at(-1)).toMatchObject({ title: "a", connection: "已连接", endpoints: [{ id: "deepseek", model: "deepseek", accounts: [{ id: "a", current: true, enabled: false }, { id: "b", current: false, enabled: true }] }] });
  const s = fixture(); s.sequence = "2"; s.selections[0].current = "b"; s.selections[0].generation = "2"; s.selections[0].finishing_sessions = { a: 1 };
  x.control.emit(s); await flushPromises(); expect(x.models.at(-1).title).toBe("b");
  await vi.advanceTimersByTimeAsync(5001);
  expect(x.models.at(-1)).toMatchObject({ connection: "数据陈旧", endpoints: [{ accounts: [{ enabled: false }, { enabled: false }] }] });
  x.emit({ kind: "select", endpoint: "deepseek", account: "a" }); await flushPromises();
  expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
  await x.wrapper.get("[data-services-entry]").trigger("click"); await flushPromises();
  await x.button("断开").trigger("click"); expect(x.models.at(-1).title).toBe("—");
  x.emit({ kind: "select", endpoint: "deepseek", account: "a" });
  x.emit({ kind: "select", endpoint: "../bad", account: "b" });
  x.emit({ kind: "select", endpoint: "deepseek", account: "a", token: "bad" });
  expect(x.control.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
});
it("tray stop uses the same confirmation and rechecks busy/modal; external Core cannot stop", async () => {
  const x = setup({ owned: true }); await flushPromises();
  x.emit({ kind: "stop" }); await flushPromises();
  expect(x.wrapper.get('[role="dialog"]').text()).toContain("进行中的请求最多等 30 秒");
  expect(x.core.calls.filter(c => c.command === "core_stop")).toHaveLength(0);
  await x.button("确认停止").trigger("click"); x.emit({ kind: "stop" }); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_stop")).toHaveLength(1);
  const y = setup(); await flushPromises(); y.emit({ kind: "stop" }); await flushPromises();
  expect(y.wrapper.find('[role="dialog"]').exists()).toBe(false);
});
it("no snapshot still publishes open/quit-capable model, and tray start uses existing controller", async () => {
  const x = setup({ error: "connect_failed" }); await flushPromises();
  expect(x.models.at(-1)).toMatchObject({ title: "—", endpoints: [], can_start: true, can_stop: false });
  x.emit({ kind: "start" }); x.emit({ kind: "start" }); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
  expect(x.control.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(0);
});
it.each([
  [true, "connect_failed", false, false, 1], [undefined, "connect_failed", false, false, 0],
  [false, "connect_failed", false, false, 0], [true, undefined, false, false, 0],
  [true, "config_invalid", false, false, 0], [true, "token_missing", false, false, 0],
  [true, "connect_failed", true, false, 0], [true, "connect_failed", false, true, 0],
] as const)("auto start first outcome auto=%s error=%s owned=%s settingsError=%s -> %s", async (auto, error, owned, settingsError, count) => {
  vi.useFakeTimers(); const x = setup({ auto, error, owned, settingsError }); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(count);
  await vi.advanceTimersByTimeAsync(15000); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(count);
});
it("first success consumes auto start; later disconnect never starts", async () => {
  vi.useFakeTimers(); const x = setup({ auto: true }); await flushPromises();
  x.control.transport.lastError.value = "connect_failed"; x.control.failStream(); await flushPromises();
  await vi.advanceTimersByTimeAsync(15000);
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
});
it("publishes on every accepted snapshot and Core state even when projection is identical", async () => {
  const x = setup(); await flushPromises(); const count = x.models.length;
  const next = fixture(); next.sequence = "2"; x.control.emit(next); await flushPromises();
  expect(x.models.length).toBeGreaterThan(count);
  const afterSnapshot = x.models.length;
  x.core.emit(coreState({ revision: 1 })); await flushPromises();
  expect(x.models.length).toBeGreaterThan(afterSnapshot);
});
it("truncates the first endpoint current account to 20 characters, not provider order", async () => {
  const s = fixture(), id = "abcdefghijklmnopqrstuvw";
  s.providers[0].id = id; s.endpoints[0].upstreams[0].provider = id; s.selections[0].current = id;
  s.endpoints[0].default = id; s.selections[0].default = id;
  s.providers.reverse();
  const x = setup({ snapshot: s }); await flushPromises();
  expect(x.models.at(-1).title).toBe("abcdefghijklmnopqrst");
});
it("auto start is consumed even after the owned child exits and connection failures repeat", async () => {
  vi.useFakeTimers(); const x = setup({ auto: true, error: "connect_failed" }); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
  expect(x.control.calls.filter(c => c.url.endsWith("/snapshot"))).toHaveLength(2);
  x.core.emit(coreState({ revision: 2, kind: "exited", code: 1 })); await flushPromises();
  await vi.advanceTimersByTimeAsync(30000);
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
});
it("failed config first result cannot become an auto start after a later connect_failed", async () => {
  vi.useFakeTimers(); const x = setup({ auto: true, error: "config_invalid" }); await flushPromises();
  x.control.transport.fetch = async () => { x.control.transport.lastError.value = "connect_failed"; throw Error("connect_failed"); };
  await vi.advanceTimersByTimeAsync(15000);
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
});
it("incompatible and authentication phases disable mutations and never auto start", async () => {
  for (const status of ["incompatible", "authentication_required"]) {
    const control = fakeControl(), core = fakeCore(), models: any[] = [];
    control.transport.fetch = async () => status === "incompatible" ? new Response(JSON.stringify({ ...fixture(), api_version: 999 })) : new Response("", { status: 401 });
    let receive: ((e: unknown) => void) | undefined;
    const wrapper = mount(App, { props: { transport: control.transport, coreIpc: core.ipc, settingsInvoke: async () => ({ router_path: "/fake/router", config_path: null, state_dir: null, auto_start_core: true }),
      trayIpc: { update: async model => { models.push(model); }, listen: async handler => { receive = handler; return () => {}; } } } }); wrappers.push(wrapper);
    await flushPromises();
    expect(models.at(-1)).toMatchObject({ title: "—", can_start: false, can_stop: false, endpoints: [] });
    receive?.({ kind: "start" }); receive?.({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises();
    expect(core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
    expect(wrapper.find('[role="dialog"]').exists()).toBe(false);
  }
});
it("settings legacy/new decode defaults false and rejects unknown/token/wrong type", () => {
  const old = { router_path: "", config_path: null, state_dir: null };
  expect(decodeSettings(old).auto_start_core).toBe(false);
  expect(decodeSettings({ ...old, auto_start_core: true }).auto_start_core).toBe(true);
  for (const extra of [{ token: "no" }, { unknown: false }, { auto_start_core: "true" }]) expect(() => decodeSettings({ ...old, ...extra })).toThrow();
});
it("bounded projection retains the current account even beyond the first 32 rows", async () => {
  const s = fixture(); s.providers = Array.from({ length: 33 }, (_, i) => ({ ...s.providers[0], id: `account-${i}` }));
  s.endpoints[0].upstreams = s.providers.map(p => ({ provider: p.id, model: "deepseek" })); s.endpoints[0].default = "account-0";
  s.selections[0] = { ...s.selections[0], current: "account-32", default: "account-0", finishing_sessions: {} };
  const x = setup({ snapshot: s }); await flushPromises();
  expect(x.models.at(-1).title).toBe("account-32");
  expect(x.models.at(-1).endpoints[0].accounts).toHaveLength(32);
  expect(x.models.at(-1).endpoints[0].accounts).toContainEqual({ id: "account-32", current: true, enabled: false, pinned: false });
});
it("new settings render enabled; saving and a pending dialog reject stale native actions", async () => {
  let release!: () => void;
  const x = setup({ auto: true, owned: true, save: new Promise<void>(resolve => { release = resolve; }) }); await flushPromises();
  await x.button("设置").trigger("click"); await flushPromises();
  expect(x.wrapper.get<HTMLInputElement>('input[name="auto_start_core"]').element.checked).toBe(true);
  await x.wrapper.get("form").trigger("submit");
  x.emit({ kind: "select", endpoint: "deepseek", account: "b" }); x.emit({ kind: "stop" }); x.emit({ kind: "start" }); await flushPromises();
  expect(x.models.at(-1)).toMatchObject({ can_start: false, can_stop: false });
  expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
  expect(x.core.calls.filter(c => ["core_start", "core_stop"].includes(c.command))).toHaveLength(0);
  release(); await flushPromises();
  const next = fixture(); next.sequence = "2"; x.control.emit(next); await flushPromises();
  x.emit({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises();
  expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
  x.emit({ kind: "stop" }); await flushPromises();
  expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
});
it("auto start waits for settings and requires a usable router setting", async () => {
  const missing = setup({ auto: true, error: "connect_failed", router: "" }); await flushPromises();
  expect(missing.core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
  let release!: () => void;
  const x = setup({ auto: true, error: "connect_failed", settingsReady: new Promise<void>(resolve => { release = resolve; }) }); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(0);
  release(); await flushPromises();
  expect(x.core.calls.filter(c => c.command === "core_start")).toHaveLength(1);
});

it("lists the plan order first, then the other providers serving the model (spec §8.7)", async () => {
  const snapshot = fixture();
  snapshot.selections[0].routing = { plan: [{ provider: "b", source: [{ kind: "route", index: 0 }] }], attempts: 2, pin: null, primary: { provider: "b", by: "plan" }, unavailable: [], next_change: null, schedule_errors: [] };
  const x = setup({ snapshot }); await flushPromises();
  expect(x.models.at(-1)!.endpoints[0]!.accounts.map((a: { id: string }) => a.id)).toEqual(["b", "a"]);
  expect(x.models.at(-1)!.endpoints[0]).not.toHaveProperty("group");
});

function pinnedSnapshot(pin: string | null = "b", current = "a") {
  const snapshot = fixture();
  snapshot.selections[0].routing = {
    plan: [{ provider: "a", source: [{ kind: "route", index: 0 }] }, { provider: "b", source: [{ kind: "route", index: 0 }] }],
    attempts: 2,
    pin: pin === null ? null : { provider: pin, pinned_at: "2026-11-05T01:00:00Z", expires_at: null },
    primary: { provider: pin ?? current, by: pin === null ? "plan" : "pin" },
    unavailable: [], next_change: null, schedule_errors: [],
  };
  return snapshot;
}

it.each([
  [{ kind: "unpin", endpoint: "deepseek" }, { kind: "unpin", endpoint: "deepseek" }],
  [{ kind: "unpin", endpoint: "main._-1" }, { kind: "unpin", endpoint: "main._-1" }],
] as const)("decodes only the exact unpin action %j", (value, expected) => {
  expect(trayAction(value)).toEqual(expected);
});
it.each([
  { kind: "unpin" },
  { kind: "unpin", endpoint: "deepseek", account: "b" },
  { kind: "unpin", endpoint: "deepseek", extra: true },
  { kind: "unpin", endpoint: "../bad" },
  { kind: "unpin", endpoint: "Deepseek" },
  { kind: "unpin", endpoint: "a".repeat(65) },
  { kind: "unpin", endpoint: 1 },
  null,
  [],
])("rejects a non-exact unpin action %j", value => {
  expect(trayAction(value)).toBeNull();
});

it("projects pinned for every account from the route's live routing.pin", async () => {
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  const accounts = x.models.at(-1)!.endpoints[0]!.accounts;
  expect(accounts).toEqual([
    { id: "a", current: true, enabled: false, pinned: false },
    { id: "b", current: false, enabled: true, pinned: true },
  ]);
  const plain = setup({ snapshot: fixture() }); await flushPromises();
  expect(plain.models.at(-1)!.endpoints[0]!.accounts.every((a: { pinned?: boolean }) => a.pinned === false)).toBe(true);
});

it("keeps both pinned and current accounts within 32 while preserving plan-first order", async () => {
  const ids = Array.from({ length: 34 }, (_, i) => `account-${i}`);
  const cases: { plan: string[]; expected: string[] }[] = [
    { plan: [ids[33]], expected: [ids[33], ...ids.slice(0, 30), ids[32]] },
    { plan: ids, expected: [...ids.slice(0, 30), ids[32], ids[33]] },
  ];
  for (const { plan, expected } of cases) {
    const snapshot = fixture();
    snapshot.providers = ids.map(id => ({ ...snapshot.providers[0], id, name: id }));
    snapshot.endpoints[0].upstreams = ids.map(provider => ({ provider, model: "deepseek" }));
    snapshot.endpoints[0].default = ids[0];
    snapshot.selections[0] = { ...snapshot.selections[0], current: ids[32], default: ids[0], generation: "1", finishing_sessions: {} };
    snapshot.selections[0].routing = {
      plan: plan.map(provider => ({ provider, source: [{ kind: "route" as const, index: 0 }] })), attempts: 2,
      pin: { provider: ids[33], pinned_at: "2026-11-05T01:00:00Z", expires_at: null },
      primary: { provider: ids[33], by: "pin" }, unavailable: [], next_change: null, schedule_errors: [],
    };
    const x = setup({ snapshot }); await flushPromises();
    const accounts = x.models.at(-1)!.endpoints[0]!.accounts;
    expect(accounts).toHaveLength(32);
    expect(accounts.map((a: { id: string }) => a.id)).toEqual(expected);
    expect(accounts.find((a: { id: string }) => a.id === ids[32])).toMatchObject({ current: true, pinned: false });
    expect(accounts.find((a: { id: string }) => a.id === ids[33])).toMatchObject({ current: false, pinned: true });
    expect(accounts.every((a: { id: string; pinned: boolean }) => a.pinned === (a.id === ids[33]))).toBe(true);
  }
});

it("does not issue unpin when there is no pin, it is stale, capability is blocked, or the menu cache is old", async () => {
  vi.useFakeTimers();
  for (const mode of ["no-pin", "v2", "stale", "cached"] as const) {
    const x = setup({ snapshot: mode === "no-pin" ? fixture() : pinnedSnapshot(), capabilities: mode === "v2" ? () => new Response(JSON.stringify(v2Capabilities)) : undefined });
    await flushPromises();
    if (mode === "stale") await vi.advanceTimersByTimeAsync(5001);
    if (mode === "cached") {
      const next = fixture(); next.sequence = "2";
      x.control.emit(next); await flushPromises();
    }
    x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
    expect(x.wrapper.find('[role="dialog"]').exists()).toBe(false);
    expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(0);
    x.wrapper.unmount();
  }
});

it("rejects an unpin action while a selection confirmation is busy", async () => {
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  x.emit({ kind: "select", endpoint: "deepseek", account: "b" }); await flushPromises();
  expect(x.wrapper.get('[role="dialog"]').text()).toContain("a → b");
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(0);
});

it("removes the pin with one DELETE without confirmation and refreshes through the real tauri transport", async () => {
  const opens: Record<string, unknown>[] = [], handlers: ((event: ControlEvent) => void)[] = [], cancels: unknown[] = [];
  let current = pinnedSnapshot(), snapshotReads = 0;
  const transport = createTauriFetch({
    channel: handler => { handlers.push(handler); return {}; },
    invoke: (command, args) => {
      if (command === "control_cancel") { cancels.push(args); return Promise.resolve(); }
      const route = (args as { route: Record<string, unknown> }).route, index = opens.length;
      opens.push(route);
      const send = handlers[handlers.length - 1]!;
      queueMicrotask(() => {
        const head = (status = 200) => send({ kind: "head", status });
        const body = (value: unknown) => send({ kind: "chunk", base64: btoa(String.fromCharCode(...new TextEncoder().encode(JSON.stringify(value)))) });
        if (route.kind === "snapshot") { snapshotReads++; head(); body(current); send({ kind: "end" }); }
        else if (route.kind === "events") head();
        else if (route.kind === "failover_capabilities") { head(); body(v4Capabilities); send({ kind: "end" }); }
        else if (route.kind === "config_get") { head(); body(configFixture()); send({ kind: "end" }); }
        else if (route.kind === "process_status") { head(); body({ core: { running: true, rss_bytes: null }, privacy: { running: false, rss_bytes: null } }); send({ kind: "end" }); }
        else if (route.kind === "unpin") {
          head(); body({ endpoint: "deepseek", previous: "a", current: "a", changed: false, generation: "1", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null }); send({ kind: "end" });
          current = { ...current, sequence: "2", selections: [{ ...current.selections[0], routing: { ...current.selections[0].routing!, pin: null, primary: { provider: "a", by: "plan" } } }] };
        } else { head(404); send({ kind: "end" }); }
      });
      return Promise.resolve(String(index + 1));
    },
  });
  const models: unknown[] = []; let receive: ((event: unknown) => void) | undefined;
  const core = fakeCore(coreState({ kind: "none" }));
  const settingsInvoke = async (command: string) => command === "settings_get"
    ? { router_path: "/fake/router", config_path: null, state_dir: null }
    : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, config_error: null, token: "ok" };
  const wrapper = mount(App, { attachTo: document.body, props: { transport, coreIpc: core.ipc, settingsInvoke, trayIpc: { update: async model => { models.push(model); }, listen: async handler => { receive = handler; return () => {}; } } } }); wrappers.push(wrapper);
  for (let i = 0; i < 6; i++) await flushPromises();
  expect((models.at(-1) as any).endpoints[0].accounts.find((a: { id: string }) => a.id === "b").pinned).toBe(true);

  receive!({ kind: "unpin", endpoint: "deepseek" });
  for (let i = 0; i < 6; i++) await flushPromises();
  const unpin = opens.filter(route => route.kind === "unpin");
  expect(unpin).toStrictEqual([{ kind: "unpin", endpoint: "deepseek" }]);
  expect(wrapper.find('[role="dialog"]').exists()).toBe(false);
  expect(wrapper.get('[data-operation-result]').text()).toContain("恢复名单顺序完成 deepseek");
  expect(snapshotReads).toBeGreaterThanOrEqual(2);
  expect((models.at(-1) as any).endpoints[0].accounts.find((a: { id: string }) => a.id === "b").pinned).toBe(false);
});

it("shows an error without a retry when unpin fails", async () => {
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  const deletes = x.control.calls.filter(c => c.init.method === "DELETE");
  expect(deletes).toHaveLength(1);
  expect(deletes[0]!.init.body).toBeUndefined();
  x.control.respond(new Response("", { status: 422 })); await flushPromises();
  expect(x.wrapper.get('[data-operation-result]').attributes("role")).toBe("alert");
  expect(x.wrapper.get('[data-operation-result]').text()).toContain("恢复名单顺序失败");
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
});

it("does not send a second unpin while one is in flight", async () => {
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
  x.control.respond(new Response(JSON.stringify({ endpoint: "deepseek", previous: "a", current: "a", changed: false, generation: "1", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null })));
  await flushPromises();
});

it.each(["epoch", "revision"] as const)("drops a late unpin response after %s changes", async change => {
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  const next = pinnedSnapshot(); next.sequence = "2";
  if (change === "epoch") next.server_epoch = "11111111-1111-4111-8111-111111111111";
  else next.config_revision = "b".repeat(64);
  x.control.emit(next); await flushPromises();
  x.control.respond(new Response(JSON.stringify({ endpoint: "deepseek", previous: "a", current: "a", changed: false, generation: "1", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null })));
  await flushPromises();
  expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
});

it("drops a late unpin response after the connection identity changes", async () => {
  vi.useFakeTimers();
  const x = setup({ snapshot: pinnedSnapshot() }); await flushPromises();
  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
  const snapshots = x.control.calls.filter(c => c.url.endsWith("/snapshot")).length;
  x.control.failStream();
  await vi.advanceTimersByTimeAsync(1001);
  await flushPromises();
  x.control.respond(new Response(JSON.stringify({ endpoint: "deepseek", previous: "a", current: "a", changed: false, generation: "1", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null })));
  await flushPromises();
  expect(x.wrapper.find('[data-operation-result]').exists()).toBe(false);
  expect(x.control.calls.filter(c => c.url.endsWith("/snapshot")).length).toBeGreaterThanOrEqual(snapshots);
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
});

it("keeps window route entry and apply blocked while a menu unpin is in flight, then refreshes", async () => {
  const snapshot = pinnedSnapshot();
  const x = setup({ snapshot }); await flushPromises();
  const writes = () => x.control.calls.filter(c => c.init.method === "PUT" || c.init.method === "POST" && c.url.endsWith("/selection"));
  expect(x.wrapper.find('[data-row="deepseek"] [data-card="target"]').exists()).toBe(true);

  x.emit({ kind: "unpin", endpoint: "deepseek" }); await flushPromises();
  expect(x.control.calls.filter(c => c.init.method === "DELETE")).toHaveLength(1);
  expect(writes()).toHaveLength(0);

  await x.wrapper.get('[data-row="deepseek"] [data-card="target"]').trigger("click");
  await flushPromises();
  // A user who got past the entry gate would change the pin and press 生效.
  if (x.wrapper.find("[data-route-dialog]").exists()) {
    await x.wrapper.get("[data-temp-switch]").trigger("click");
    await x.wrapper.get('[data-pin-choice="a"]').trigger("click");
    await flushPromises();
    const apply = x.wrapper.find("[data-dialog-apply]");
    if (apply.exists()) await apply.trigger("click");
    await flushPromises();
  }
  expect(writes()).toHaveLength(0);
  expect(x.wrapper.find("[data-route-dialog]").exists()).toBe(false);

  // The original DELETE is still valid; its success must refresh the snapshot.
  const readsBefore = x.control.calls.filter(c => c.url.endsWith("/snapshot")).length;
  snapshot.sequence = "2";
  snapshot.selections[0].generation = "2";
  snapshot.selections[0].routing = { ...snapshot.selections[0].routing!, pin: null, primary: { provider: "a", by: "plan" } };
  x.control.respond(new Response(JSON.stringify({ endpoint: "deepseek", previous: "a", current: "a", changed: false, generation: "1", selected_at: "2026-11-05T01:00:00Z", finishing_sessions: {}, pin: null })));
  for (let i = 0; i < 4; i++) await flushPromises();

  expect(x.wrapper.get("[data-operation-result]").text()).toContain("恢复名单顺序完成 deepseek");
  expect(x.control.calls.filter(c => c.url.endsWith("/snapshot")).length).toBeGreaterThan(readsBefore);
  expect((x.models.at(-1) as any).endpoints[0].accounts.find((a: { id: string }) => a.id === "b").pinned).toBe(false);
  expect(x.wrapper.find('[data-row="deepseek"] [data-badge="pin"]').exists()).toBe(false);

  // The gate lifts once the unpin finishes; normal route editing stays available.
  await x.wrapper.get('[data-row="deepseek"] [data-card="target"]').trigger("click");
  await flushPromises();
  expect(x.wrapper.find("[data-route-dialog]").exists()).toBe(true);
  expect(writes()).toHaveLength(0);
});

// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { existsSync, readFileSync } from "node:fs";
import { mount, flushPromises } from "@vue/test-utils";
import { nextTick } from "vue";
import LiveRouting from "../src/pages/LiveRouting.vue";
import App from "../src/App.vue";
import { liveFixture, NOW, request, session } from "./live-fixture";
import { fakeControl } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";

const source = () => { expect(existsSync("src/dev/c4-probe.js")).toBe(true); return readFileSync("src/dev/c4-probe.js", "utf8"); };
afterEach(() => { document.body.replaceChildren(); delete (window as any).__c4Probe; vi.useRealTimers(); vi.unstubAllGlobals(); });

// Enter the exact injected packet observer without replaying unrelated navigation/TTL stages.
// Only the unavailable Web Animations platform is doubled; Vue nodes/keys/updates are real.
it.each(["continuous", "pending_replaced", "natural_completion", "fallback", "ambiguous", "request_replaced", "node_detached", "animation_missing", "animation_identity", "stale_sequence", "sequence_regressed", "timeline_stalled", "timeline_reset", "timeline_reset_recovery", "timeline_dip_recovery", "short_elapsed", "short_timeline"])("packet observer: %s", async scenario => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.spyOn(performance, "now").mockImplementation(() => Date.now() - NOW);
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  vi.stubGlobal("ResizeObserver", class {
    constructor(private cb: ResizeObserverCallback) {}
    observe() { this.cb([{ contentRect: { width: 1000 } } as ResizeObserverEntry], {} as ResizeObserver); }
    disconnect() {}
  });
  const s = liveFixture();
  s.providers.forEach(p => { p.id = p.id === "a" ? "fake-a" : "fake-b"; p.models.forEach(m => m.id = "fake-small"); });
  s.endpoints.forEach(e => {
    e.id = e.id === "deepseek" ? "build" : e.id; e.model = "fake-small"; e.models = ["fake-small"];
    e.upstreams = [{ provider: "fake-a", model: "fake-small" }, { provider: "fake-b", model: "fake-small" }];
  });
  s.selections.forEach(e => { e.endpoint = e.endpoint === "deepseek" ? "build" : e.endpoint; e.current = "fake-a"; });
  s.sessions.forEach(x => { x.endpoint = x.endpoint === "deepseek" ? "build" : x.endpoint; x.provider = x.provider === "a" ? "fake-a" : "fake-b"; x.model = "fake-small"; });
  s.sessions[0].inflight_requests = 1;
  const packetRequest = (overrides = {}) => request(1, { endpoint: "build", provider: "fake-a", model: "fake-small", ...overrides });
  s.recent_requests = scenario === "fallback" ? [] : [packetRequest({ status: "inflight", finished_at: null })];
  if (scenario === "ambiguous") {
    s.sessions[0].inflight_requests = 2;
    s.recent_requests.push({ ...packetRequest({ status: "inflight", finished_at: null }), request_id: "b".repeat(32) });
  }
  const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s } });
  const recovery = ["timeline_reset_recovery", "timeline_dip_recovery"].includes(scenario);
  const animations = new WeakMap<Element, { currentTime: number }>();
  let missing = false, replaced = false;
  const originalAnimations = Object.getOwnPropertyDescriptor(Element.prototype, "getAnimations");
  Object.defineProperty(Element.prototype, "getAnimations", { configurable: true, value: function(this: Element) {
    if (missing) return [];
    let a = animations.get(this);
    if (!a || replaced) { a = { currentTime: recovery ? 500 : 0 }; animations.set(this, a); }
    return [a as Animation];
  } });
  const actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => {
    actions.push(action);
    if (action.step === "packets_continuous") throw new Error("bounded_stage");
  } };
  try {
    await flushPromises();
    // Dots enter flying; the observer waits on the held phase, whose CSS animation it samples.
    await vi.advanceTimersByTimeAsync(1000);
    if (scenario === "pending_replaced") {
      w.get("tbody button").element.addEventListener("click", () => {
        s.recent_requests[0].request_id = "b".repeat(32); s.recent_requests[0].started_at = new Date().toISOString();
        void w.setProps({ snapshot: structuredClone(s) });
      }, { once: true });
    }
    const running = new Function(`return (${source().replace('await report("ready");', 'await packets(); return;')})`)()("workflow");
    await flushPromises();
    // The replaced request's dot flies home while the new one flies out; continue with the new one.
    if (scenario === "pending_replaced") await vi.advanceTimersByTimeAsync(1000);
    const packet = w.get("[data-dot]").element;
    const entry = recovery ? w.get("[data-live-drawer] ol > li").element : null;
    const animation = animations.get(packet);
    await vi.advanceTimersByTimeAsync(scenario === "short_elapsed" ? 899 : 1000);
    for (const a of [animations.get(packet)]) if (a) a.currentTime = scenario === "timeline_reset_recovery" ? 0 : scenario === "timeline_dip_recovery" ? 1200 : scenario === "timeline_stalled" ? 0 : scenario === "timeline_reset" ? -50 : scenario === "short_timeline" ? 849 : 1000;
    if (scenario === "natural_completion") {
      s.sessions[0].inflight_requests = 0;
      s.recent_requests[0] = packetRequest();
    }
    if (scenario === "node_detached") packet.replaceWith(packet.cloneNode(true));
    if (scenario === "request_replaced") { s.recent_requests[0].request_id = "b".repeat(32); s.recent_requests[0].started_at = new Date().toISOString(); }
    missing = scenario === "animation_missing"; replaced = scenario === "animation_identity";
    await w.setProps({ snapshot: { ...structuredClone(s), sequence: scenario === "stale_sequence" ? s.sequence : scenario === "sequence_regressed" ? "0" : "2" } });
    await flushPromises();
    if (recovery) {
      expect(animation?.currentTime).toBe(scenario === "timeline_reset_recovery" ? 0 : 1200);
      if (scenario === "timeline_dip_recovery") {
        await vi.advanceTimersByTimeAsync(400);
        animation!.currentTime = 1100; // Regresses from the last sample, but remains above the initial 500ms.
        await w.setProps({ snapshot: { ...structuredClone(s), sequence: "3" } }); await flushPromises();
      }
      await vi.advanceTimersByTimeAsync(scenario === "timeline_reset_recovery" ? 1400 : 1000);
      animation!.currentTime = 1400; // Initial-baseline advance is now 900ms: still must never qualify.
      expect(w.get("[data-live-drawer] ol > li").element).toBe(entry);
      expect(entry?.textContent).toContain("正在回答…");
      await w.setProps({ snapshot: { ...structuredClone(s), sequence: scenario === "timeline_reset_recovery" ? "3" : "4" } });
      await flushPromises();
      expect(w.get("[data-dot]").element).toBe(packet);
      expect(animations.get(packet)).toBe(animation);
    }
    if (scenario === "short_elapsed") {
      s.sessions[0].inflight_requests = 0; s.recent_requests[0] = packetRequest();
      await w.setProps({ snapshot: { ...structuredClone(s), sequence: "2" } }); await flushPromises();
    }
    const positive = ["continuous", "pending_replaced"].includes(scenario);
    if (!positive || !actions.some(a => a.step === "packets_continuous")) await vi.advanceTimersByTimeAsync(120000);
    await running;
    const values = Object.fromEntries(actions.filter(a => a.kind === "measure").map(a => [a.metric, a.value]));
    if (positive) {
      expect(actions.some(a => a.step === "packets_continuous")).toBe(true);
      expect(values.packet_elapsed_ms).toBeGreaterThanOrEqual(900);
      expect(values.packet_timeline_ms).toBeGreaterThanOrEqual(850);
      expect(values.packet_snapshots).toBe(2);
    } else {
      expect(actions.some(a => a.step === "packets_continuous")).toBe(false);
      expect(actions).toContainEqual({ kind: "report", step: "packet_observer_failed", ok: false });
      expect(values.packet_seen_requests).toBe(["fallback", "ambiguous"].includes(scenario) ? 0 : scenario === "request_replaced" ? 2 : 1);
      expect(values.packet_natural_completions).toBe(["natural_completion", "short_elapsed"].includes(scenario) ? 1 : 0);
      if (scenario === "node_detached") expect(values.packet_node_detached_inflight).toBe(1);
      if (scenario === "animation_missing") expect(values.packet_animation_missing).toBe(1);
      if (scenario === "animation_identity") expect(values.packet_animation_identity).toBe(1);
      if (["stale_sequence", "sequence_regressed"].includes(scenario)) expect(values.packet_fresh_seq).toBe(0);
      if (["timeline_stalled", "timeline_reset"].includes(scenario)) expect(values.packet_timeline_advance_ms).toBe(0);
      if (recovery) expect(values.packet_timeline_advance_ms).toBe(900);
      if (scenario === "request_replaced") expect(values.packet_request_unobserved).toBe(1);
      if (scenario === "short_elapsed") expect(values.packet_max_lifetime_ms).toBe(899);
      if (scenario === "natural_completion") expect(values.packet_node_detached_inflight).toBe(0);
      expect(actions.filter(a => a.kind === "measure").every(a => Number.isFinite(a.value) && a.value >= 0 && a.value <= 1e12 && Object.keys(a).sort().join() === "kind,metric,sequence,value")).toBe(true);
    }
    expect(actions.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
    expect(w.find("[data-live-drawer]").exists()).toBe(false);
  } finally {
    if (originalAnimations) Object.defineProperty(Element.prototype, "getAnimations", originalAnimations);
    else Reflect.deleteProperty(Element.prototype, "getAnimations");
    vi.restoreAllMocks(); w.unmount();
  }
});

it("rejects unknown modes without touching DOM or native window/workload actions", async () => {
  const invoke = vi.fn(async () => {});
  (window as any).__TAURI_INTERNALS__ = { invoke };
  await new Function(`return (${source()})`)()("anything");
  expect(invoke.mock.calls).toEqual([["c4_probe", { action: { kind: "report", step: "failed", ok: false } }]]);
});

it("uses the mounted live root's exact sequence and rejects a non-decimal sequence", async () => {
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  const s = liveFixture(); s.sequence = "12345678901234567890";
  const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s } });
  expect(w.attributes("data-live-sequence")).toBe(s.sequence);
  const actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => { actions.push(action); } };
  // Stress mode is read-only and refuses a malformed correlation value before sampling.
  w.element.setAttribute("data-live-sequence", "1e3");
  await new Function(`return (${source()})`)()("stress");
  expect(actions.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
  expect(actions.some(a => a.kind === "measure")).toBe(false);
  w.unmount();
});

// 旧的单目标切换/确认栏界面已按路由策略规格（§8）删除；这个实机探针要在 Task 18 连同 scripts/c4_trial 和 Rust 侧一起改写成第 5 版，届时去掉 skip。
it.skip.each(["selection_confirmed", "migration", "readiness"])("runs the mounted App through once-only confirmation and actual probe stage %s", async stage => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.spyOn(performance, "now").mockImplementation(() => Date.now() - NOW);
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  vi.stubGlobal("ResizeObserver", class {
    constructor(private cb: ResizeObserverCallback) {}
    observe() { this.cb([{ contentRect: { width: 920 } } as ResizeObserverEntry], {} as ResizeObserver); }
    disconnect() {}
  });
  const s = liveFixture();
  s.providers.forEach(p => { p.id = p.id === "a" ? "fake-a" : "fake-b"; p.models.forEach(m => m.id = "fake-small"); });
  const base = s.endpoints[0];
  base.id = "build"; base.models = ["fake-small"]; base.model = "fake-small"; base.default = "fake-a";
  base.upstreams = [{ provider: "fake-a", model: "fake-small" }, { provider: "fake-b", model: "fake-small" }];
  s.endpoints = [base, { ...structuredClone(base), id: "implementer" }, { ...structuredClone(base), id: "tester" }];
  s.selections = s.endpoints.map(e => ({ ...structuredClone(s.selections[0]), endpoint: e.id, current: e.id === "tester" ? "fake-b" : "fake-a", default: "fake-a", finishing_sessions: {} }));
  s.sessions = Array.from({ length: 8 }, (_, i) => session(i + 1, { endpoint: i < 4 ? "build" : i < 6 ? "implementer" : "tester", provider: i < 6 ? "fake-a" : "fake-b", model: "fake-small" }));
  s.counts.sessions_total = 8;
  s.status.ready = stage !== "readiness";
  const doc = { revision: s.config_revision, models: [{ id: "fake-small", context_limit: 50000, output_limit: 2048, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }],
    providers: s.providers.map(p => ({ id: p.id, preset: null, base_url: p.base_url, cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "" }, models: [{ model: "fake-small" }] })),
    links: s.endpoints.map(e => ({ id: e.id, models: ["fake-small"], model: "fake-small", providers: ["fake-a", "fake-b"] })), presets: [] };
  const fake = fakeControl(s), original = fake.transport.fetch;
  fake.transport.fetch = async (url, init) => {
    if (url.endsWith("/config")) {
      if (init.method === 'PUT') { fake.calls.push({ url, init }); const put = JSON.parse(init.body!); expect(put.selections).toEqual({ build: 'fake-b' }); doc.revision = 'b'.repeat(64); return new Response(JSON.stringify({ revision: doc.revision, warnings: [], selections: { build: { provider: 'fake-b', generation: 2, changed: true } } })); }
      return new Response(JSON.stringify(doc));
    }
    if (init.method === "POST") {
      fake.calls.push({ url, init });
      return new Response(JSON.stringify({ endpoint: "build", current: "fake-b", generation: 2 }));
    }
    return original(url, init);
  };
  const w = mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: fakeCore(coreState({ kind: "none" })).ipc,
    settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, token: "ok", config_error: null },
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => "" }, trayIpc: { update: async () => {}, listen: async () => () => {} } } });
  const actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => {
    actions.push(action);
    if (action.step === (stage === "readiness" ? "selection_confirmed" : stage)) throw new Error("bounded_stage");
  } };
  try {
    await flushPromises();
    const running = new Function(`return (${source()})`)()("workflow");
    await flushPromises();
    if (stage === "readiness") {
      expect(actions.map(a => a.step)).not.toContain("eight_sessions");
      expect(w.findAll('table[aria-label="活跃会话列表"] tbody tr')).toHaveLength(8);
      s.status.ready = true;
      fake.emit({ ...s, sequence: "2" }); await flushPromises();
    }
    expect(actions.map(a => a.step ?? a.kind)).toContain("eight_sessions");
    expect(w.get('.bar').text()).toContain("等待快照");
    expect(fake.calls.filter(c => c.init.method === "PUT")).toHaveLength(1);
    const next = structuredClone(s); next.sequence = stage === "readiness" ? "3" : "2"; next.selections[0].current = "fake-b";
    next.selections[0].generation = "2"; next.config_revision = doc.revision; fake.emit(next); await flushPromises();
    if (stage === "migration") {
      next.sequence = "3"; next.sessions[0].provider = "fake-b"; next.sessions[0].inflight_requests = 1;
      next.recent_requests = [request(1, { endpoint: "build", provider: "fake-b", model: "fake-small", session_hash: next.sessions[0].session_hash, started_at: new Date().toISOString(), finished_at: null, status: "inflight" })];
      fake.emit(next); await flushPromises();
      expect(w.get('[data-dot]').attributes("data-dot")).toBe("out");
      await vi.advanceTimersByTimeAsync(920); await flushPromises();
    }
    await running;
    expect(actions.some(a => a.step === (stage === "readiness" ? "selection_confirmed" : stage))).toBe(true);
    expect(actions.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
    expect(fake.calls.filter(c => c.init.method === "POST")).toHaveLength(0);
    expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
    expect(fake.calls.filter(c => c.init.method === "PUT")).toHaveLength(1);
  } finally { vi.restoreAllMocks(); w.unmount(); }
});

it("samples the mounted 100-session/20-route stress view as numbers only (not a performance assertion)", async () => {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  vi.stubGlobal("ResizeObserver", class { observe() {} disconnect() {} });
  const s = liveFixture(), base = s.endpoints[0];
  s.endpoints = Array.from({ length: 20 }, (_, i) => ({ ...structuredClone(base), id: `link-${i}`, model: `model-${i}`, models: [`model-${i}`], upstreams: [{ provider: "a", model: `model-${i}` }] }));
  s.selections = s.endpoints.map(e => ({ ...structuredClone(s.selections[0]), endpoint: e.id }));
  s.sessions = Array.from({ length: 100 }, (_, i) => session(i + 1, { endpoint: `link-${i % 20}`, provider: "a", model: `model-${i % 20}` }));
  s.counts.sessions_total = 100;
  const w = mount(LiveRouting, { attachTo: document.body, props: { snapshot: s } });
  const actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => { actions.push(action); } };
  try {
    const running = new Function(`return (${source()})`)()("stress"); await flushPromises();
    await vi.advanceTimersByTimeAsync(1000);
    await w.setProps({ snapshot: { ...s, sequence: "2" } }); await nextTick();
    await vi.advanceTimersByTimeAsync(1100); await running;
    expect(actions.at(-1)).toEqual({ kind: "report", step: "stress_complete", ok: true });
    const measurements = actions.filter(a => a.kind === "measure");
    expect(measurements.find(a => a.metric === "table_count").value).toBe(100);
    expect(measurements.find(a => a.metric === "route_count").value).toBe(20);
    expect(measurements.every(a => a.sequence === "2" && Number.isFinite(a.value) && Object.keys(a).sort().join() === "kind,metric,sequence,value")).toBe(true);
    expect(actions.every(a => a.kind === "measure" || a.kind === "report")).toBe(true);
  } finally { w.unmount(); }
});

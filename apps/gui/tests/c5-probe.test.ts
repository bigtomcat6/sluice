// @vitest-environment jsdom
import { afterEach, expect, it, vi } from "vitest";
import { readFileSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { mount, flushPromises } from "@vue/test-utils";
import App from "../src/App.vue";
import { liveFixture, NOW, session } from "./live-fixture";
import { fakeControl } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";
import { decodeSnapshot } from "../src/control/api/decode";

const source = () => readFileSync("src/dev/c5-probe.js", "utf8");
// Execute the physical fixture factory without initializing a run or reading runtime state.
const trialLinks: { id: string; model: string; models: string[]; providers: string[] }[] = JSON.parse(execFileSync("python3", ["-B", "-c", "import json, trial; print(json.dumps(trial.document()['links']))"], { cwd: "scripts/c4_trial", encoding: "utf8" }));
const nativeGuard = () => new Function(`return (${readFileSync("src/dev/c5-native-guard.js", "utf8")})`)();
// c4_probe.rs inject() formats both source files into this single eval expression.
const inject = () => new Function(`return (${source()})("c5", ${readFileSync("src/dev/c5-native-guard.js", "utf8")})`)();
afterEach(() => { (window as any).__c5NativeGuard?.cleanup(); delete (window as any).__c5NativeFailed; vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers(); document.body.replaceChildren(); delete (window as any).__c5Probe; });

it("waits for scoped navigation until the startup deadline, then fails closed", async () => {
  vi.useFakeTimers();
  // An unrelated button must not become a fallback destination when nav is absent.
  const unrelated = document.createElement("button"); unrelated.textContent = "实时路由";
  const clicked = vi.fn(); unrelated.addEventListener("click", clicked); document.body.append(unrelated);
  const actions: any[] = [];
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => { actions.push(action); return true; } };
  const running = inject();
  await vi.advanceTimersByTimeAsync(14999);
  expect(actions).toEqual([]);
  expect(clicked).not.toHaveBeenCalled();
  await vi.advanceTimersByTimeAsync(1); await running;
  expect(actions).toEqual([{ kind: "report", step: "failed", ok: false }]);
  expect(vi.getTimerCount()).toBe(0);
});

// Workflow assertions use fake time, including native deadlines and a 90-second
// ceiling. Allow bounded real execution time for the mounted App on slower hosts.
const probeWallTimeoutMs = 45_000;

// The native event boundary alone is doubled: this is script/form validation, NOT WK evidence.
// 旧的单目标切换/确认栏界面已按路由策略规格（§8）删除；这个实机探针要在 Task 18 连同 scripts/c4_trial 和 Rust 侧一起改写成第 5 版，届时去掉 skip。
it.skip.each(["native", "delayed_mount", "delayed_native", "dom_only", "native_rejected", "uppercase", "held_document", "missing_ack", "focus_drift", "document_loss", "pre_dispatch_replaced", "cancelled"])("executes actual injected C5 script against mounted App: %s", runProbeScenario, probeWallTimeoutMs);

// Same unmodified injection and real App; only rendered-output faults and the IPC/platform boundaries are doubled.
// 旧的单目标切换/确认栏界面已按路由策略规格（§8）删除；这个实机探针要在 Task 18 连同 scripts/c4_trial 和 Rust 侧一起改写成第 5 版，届时去掉 skip。
it.skip.each(["c6_valid", "c6_copy_rejected", "c6_delayed_fragment", "c6_old_label", "c6_old_address", "c6_missing_label", "c6_invalid_json", "c6_multi_provider", "c6_missing_model", "c6_extra_model", "c6_model_order", "c6_model_id", "c6_wrong_name", "c6_inline_token", "c6_relative_token", "c6_wrong_token_file", "c6_extra_token", "c6_old_base_url"])("C6 preflight validates rendered models/integration before native field operations: %s", runProbeScenario, probeWallTimeoutMs);

// 旧的单目标切换/确认栏界面已按路由策略规格（§8）删除；这个实机探针要在 Task 18 连同 scripts/c4_trial 和 Rust 侧一起改写成第 5 版，届时去掉 skip。
it.skip.each(["c7_valid", "c7_missing_model", "c7_bad_rebase", "c7_bad_badge", "c7_delete_missing"])("C7 actual mounted workflow gates completion after C5 auto-clear: %s", runProbeScenario, probeWallTimeoutMs);

async function runProbeScenario(scenario: string) {
  vi.useFakeTimers(); vi.setSystemTime(NOW);
  vi.spyOn(performance, "now").mockImplementation(() => Date.now() - NOW);
  vi.stubGlobal("matchMedia", () => Object.assign(new EventTarget(), { matches: false }));
  vi.stubGlobal("ResizeObserver", class {
    constructor(private cb: ResizeObserverCallback) {}
    observe() { this.cb([{ contentRect: { width: 1000 } } as ResizeObserverEntry], {} as ResizeObserver); }
    disconnect() {}
  });
  const s = liveFixture(), base = s.endpoints[0];
  s.providers.forEach(p => { p.id = p.id === "a" ? "fake-a" : "fake-b"; p.name = p.id; p.models.forEach(m => m.id = "fake-small"); });
  s.providers[0].models.push({ ...s.providers[0].models[0], id: "fake-big", upstream: "big-upstream", context_limit: 200000, output_limit: 4096 });
  base.id = "build"; base.model = "fake-small"; base.models = ["fake-big", "fake-small"]; base.default = "fake-a";
  base.upstreams = [{ provider: "fake-a", model: "fake-small" }, { provider: "fake-b", model: "fake-small" }];
  s.endpoints = trialLinks.map(l => ({ ...structuredClone(base), id: l.id, model: l.model, models: l.models, default: l.providers[0], upstreams: l.providers.map(provider => ({ provider, model: l.model })) }));
  s.selections = s.endpoints.map(e => ({ ...structuredClone(s.selections[0]), endpoint: e.id, current: e.id === "tester" ? "fake-b" : "fake-a", default: e.default, finishing_sessions: {}, reset_from: null }));
  s.sessions = Array.from({ length: 8 }, (_, i) => session(i + 1, { endpoint: i < 4 ? "build" : i < 6 ? "implementer" : "tester", provider: i < 6 ? "fake-a" : "fake-b", model: "fake-small" }));
  s.counts.sessions_total = 8;
  expect(s.endpoints.map(e => [e.id, e.model, e.default])).toEqual([["build", "fake-small", "fake-a"], ["implementer", "fake-small", "fake-a"], ["tester", "fake-small", "fake-b"]]);
  expect(s.selections.map(e => [e.endpoint, e.current])).toEqual([["build", "fake-a"], ["implementer", "fake-a"], ["tester", "fake-b"]]);
  let doc: any = { revision: s.config_revision, models: [{ id: "fake-big", context_limit: 200000, output_limit: 4096 }, { id: "fake-small", context_limit: 50000, output_limit: 2048 }],
    providers: s.providers.map(p => ({ id: p.id, name: p.id, preset: null, base_url: p.base_url, cache_ttl_seconds: 300, auth: { type: "api", has_key: true, key_hint: "" }, models: p.models.map(m => ({ model: m.id, upstream: m.upstream })) })),
    links: s.endpoints.map(e => ({ id: e.id, models: e.models, model: e.model, providers: e.upstreams.map(u => u.provider) })), presets: [] };
  doc.models.forEach((m: any) => Object.assign(m, { thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }));
  const fake = fakeControl(s), original = fake.transport.fetch, writes: any[] = [];
  let seq = 1, revision = 0, shortcutWrites = 0, release!: () => void;
  const hold = new Promise<void>(r => release = r);
  // Stands in for the trial workload: every session keeps sending, and follows its link's selection on the next turn.
  const emit = () => { s.sequence = String(++seq); s.generated_at = new Date().toISOString(); s.sessions.forEach(x => { x.last_activity_at = s.generated_at; x.provider = s.selections.find(v => v.endpoint === x.endpoint)?.current ?? x.provider; }); decodeSnapshot(structuredClone(s)); fake.emit(structuredClone(s)); };
  fake.transport.fetch = async (url, init) => {
    if (url.endsWith("/config")) {
      if (init.method === "GET") { if (scenario === "held_document") await hold; return new Response(JSON.stringify(doc)); }
      const body = JSON.parse(init.body!); writes.push(body);
      const warnings: string[] = [];
      doc = { ...body, revision: (++revision).toString(16).padStart(64, "0"), presets: [] }; delete doc.base_revision;
      delete doc.selections;
      doc.models.forEach((m: any) => Object.assign(m, { thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }));
      doc.providers.forEach((p: any) => p.auth = { type: "api", has_key: true, key_hint: "" });
      s.config_revision = doc.revision;
      if (scenario === "c7_bad_rebase" && body.selections?.build === "fake-b" && doc.models.find((m: any) => m.id === "fake-small").context_limit === 51000) doc.models.find((m: any) => m.id === "fake-small").context_limit = 50000;
      s.providers = doc.providers.map((p: any) => ({ id: p.id, name: p.name ?? p.id, preset: p.preset, base_url: p.base_url, cache_ttl_seconds: p.cache_ttl_seconds, api: "openai-compatible", credential_source: "managed_local", credential_state: p.id === "c5-provider" ? "not_checked" : "locally_available", models: p.models.map((m: any) => { const model = doc.models.find((v: any) => v.id === m.model); return { id: m.model, upstream: m.upstream || m.model, context_limit: model.context_limit, output_limit: model.output_limit }; }) }));
      const eligible = (l: any) => doc.providers.filter((p: any) => p.models.some((m: any) => m.model === l.model)).map((p: any) => p.id);
      s.endpoints = doc.links.map((l: any) => ({ ...base, id: l.id, models: l.models, model: l.model, default: eligible(l)[0] ?? null, upstreams: eligible(l).map((provider: string) => ({ provider, model: l.model })) }));
      s.selections = doc.links.map((l: any) => {
        const old = s.selections.find(v => v.endpoint === l.id), current = old?.current;
        const next = body.selections?.[l.id] ?? (current && eligible(l).includes(current) ? current : eligible(l)[0] ?? null);
        if (old && current !== next && !body.selections?.[l.id]) warnings.push(`selection_changed:${l.id}`);
        return { ...structuredClone(s.selections[0]), endpoint: l.id, current: next, default: eligible(l)[0] ?? null, generation: String(Number(old?.generation ?? 0) + 1), finishing_sessions: {}, reset_from: null };
      });
      emit(); return new Response(JSON.stringify({ revision: doc.revision, warnings, selections: Object.fromEntries(Object.entries(body.selections ?? {}).map(([id, provider]) => [id, { provider, generation: Number(s.selections.find(v => v.endpoint === id)!.generation), changed: true }])) }));
    }
    if (url.endsWith("/selection")) {
      shortcutWrites++;
      const old = s.selections.find(v => v.endpoint === "build")!;
      old.current = JSON.parse(init.body!).provider; old.generation = String(Number(old.generation) + 1);
      emit(); return new Response(JSON.stringify({ endpoint: "build", current: old.current, generation: Number(old.generation) }));
    }
    return original(url, init);
  };
  const fragment: any = { $schema: "https://opencode.ai/config.json", provider: { "sluice": {
    npm: "@ai-sdk/openai-compatible", name: "Sluice", options: { headers:{"X-ModelRouter-Client":"opencode"},baseURL: "http://127.0.0.1:18917/v1", apiKey: "{file:/fake/c4-trial/core/state/data-token}" },
    models: { build: { name: "build", limit: { context: 50000, output: 2048 } }, implementer: { name: "implementer", limit: { context: 50000, output: 2048 } }, tester: { name: "tester", limit: { context: 50000, output: 2048 } } }
  } } };
  const provider = fragment.provider["sluice"];
  if (scenario === "c6_multi_provider") fragment.provider["sluice-build"] = structuredClone(provider);
  if (scenario === "c6_missing_model") delete provider.models.tester;
  if (scenario === "c6_extra_model") provider.models.router = structuredClone(provider.models.build);
  if (scenario === "c6_model_order") provider.models = { tester: provider.models.tester, build: provider.models.build, implementer: provider.models.implementer };
  if (scenario === "c6_model_id") provider.models.tester.id = "router";
  if (scenario === "c6_wrong_name") provider.models.tester.name = "router";
  if (scenario === "c6_inline_token") provider.options.apiKey = "C6_SYNTHETIC_NOT_A_SECRET";
  if (scenario === "c6_relative_token") provider.options.apiKey = "{file:relative/data-token}";
  if (scenario === "c6_wrong_token_file") provider.options.apiKey = "{file:/fake/control-token}";
  if (scenario === "c6_extra_token") provider.options.token = "C6_SYNTHETIC_NOT_A_SECRET";
  if (scenario === "c6_old_base_url") provider.options.baseURL = "http://127.0.0.1:18917/build/v1";
  const printed = scenario === "c6_invalid_json" ? "not JSON" : JSON.stringify(fragment);
  let integrationCalls = 0;
  const copy = vi.fn(async (_value: string) => { if (scenario === "c6_copy_rejected") throw new Error("clipboard_unavailable"); });
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText: copy } });
  const mountApp = () => mount(App, { attachTo: document.body, props: { transport: fake.transport, coreIpc: fakeCore(coreState({ kind: "none" })).ipc,
    settingsInvoke: async cmd => cmd === "settings_get" ? { router_path: "/fake/router", config_path: "/fake/config", state_dir: "/fake/state", auto_start_core: false } : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/fake/config", state_dir: "/fake/state", control_addr: null, token: "ok", config_error: null },
    coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => {
      integrationCalls++; if (scenario === "c6_delayed_fragment") await new Promise(resolve => setTimeout(resolve, 500)); return printed;
    } }, trayIpc: { update: async () => {}, listen: async () => () => {} } } });
  let w!: ReturnType<typeof mountApp>;
  if (scenario !== "delayed_mount") w = mountApp();
  const actions: any[] = [], typed: string[] = [];
  const uiChecks: any[] = [];
  const observeControls = (event: Event) => {
    const node = event.target as HTMLElement;
    const control = node.closest('[data-resume], [data-delete-route], [data-delete-confirm]');
    if (control) uiChecks.push({ control: control.hasAttribute('data-resume') ? 'resume' : control.hasAttribute('data-delete-confirm') ? 'confirm' : 'delete', writes: writes.length, current: s.selections.find(v => v.endpoint === 'build')?.current });
  };
  document.addEventListener('click', observeControls, true);
  let native = false;
  const add = HTMLInputElement.prototype.addEventListener;
  const remove = HTMLInputElement.prototype.removeEventListener;
  const listeners = new Map<EventListener, EventListener>();
  vi.spyOn(HTMLInputElement.prototype, "addEventListener").mockImplementation(function(this: HTMLInputElement, type: any, listener: any, options: any) {
    if (type !== "input" || typeof listener !== "function") return add.call(this, type, listener, options);
    // jsdom cannot generate trusted native input. Only this platform double supplies the trust bit.
    const wrapped: EventListener = e => listener.call(this, new Proxy(e, { get: (t, p) => p === "isTrusted" ? native : Reflect.get(t, p, t) }));
    listeners.set(listener, wrapped); return add.call(this, type, wrapped, options);
  });
  vi.spyOn(HTMLInputElement.prototype, "removeEventListener").mockImplementation(function(this: HTMLInputElement, type: any, listener: any, options: any) {
    return remove.call(this, type, listeners.get(listener) ?? listener, options);
  });
  const values: Record<string, string> = { link_id: "c5-link", model_id: "c5-model", provider_id: "c5-provider", base_url: "http://127.0.0.1:18921/v1", upstream: "c5-upstream", reference: "c5-ref" };
  (window as any).__TAURI_INTERNALS__ = { invoke: async (_: string, { action }: any) => {
    actions.push(action);
    if (action.kind === "native_input") {
      typed.push(action.field);
      if (scenario === "native_rejected") throw new Error("native_not_key_window");
      const guard = nativeGuard();
      if (scenario === "pre_dispatch_replaced") {
        const node = document.activeElement!; const next = node.cloneNode() as HTMLInputElement; node.replaceWith(next); next.focus();
      }
      if (!guard("begin", action.field, "test") || !guard("check", action.field, "test")) throw new Error("native_destination");
      const node = document.activeElement as HTMLInputElement;
      for (let index = 0; index < values[action.field].length; index++) {
        if (!guard("arm", action.field, "test", index)) throw new Error("native_destination");
        if (scenario === "delayed_native" && index === 0) await new Promise(resolve => setTimeout(resolve, 500));
        if (scenario === "document_loss") window.dispatchEvent(new Event("pagehide"));
        if (scenario === "focus_drift") (document.querySelector('input[name="name"]') as HTMLInputElement).focus();
        if (scenario === "cancelled") { guard("cancel", action.field, "test"); throw new Error("native_cancelled"); }
        if (scenario === "missing_ack") { await new Promise(resolve => setTimeout(resolve, 5000)); throw new Error("native_dispatch_timeout"); }
        if (!guard("check", action.field, "test")) throw new Error("native_destination");
        const value = scenario === "uppercase" ? "C" : values[action.field].slice(0, index + 1);
        const before = new InputEvent("beforeinput", { bubbles: true, cancelable: true, inputType: "insertText", data: value.at(-1) });
        if (node.dispatchEvent(before)) {
          Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(node, value);
          native = scenario !== "dom_only";
          node.dispatchEvent(new InputEvent("input", { bubbles: true, inputType: "insertText" })); native = false;
        }
        if (!guard("ack", action.field, "test", index)) throw new Error("native_missing_ack");
      }
      if (!guard("settled", action.field, "test") || !guard("end", action.field, "test")) throw new Error("native_destination");
    }
    return true;
  } };
  // Corrupt the tester card only after Vue actually renders it; expectations never come from the probe.
  let renderedFault = false;
  const renderFault = new MutationObserver(() => {
    if (actions.some(a => a.step === "c5_auto_clear")) {
      const candidate = document.querySelector('[data-candidate="fake-big"]');
      const badge = document.querySelector('[data-row="build"] .thb');
      const remove = document.querySelector('[data-delete-route]');
      const node = scenario === "c7_missing_model" ? candidate : scenario === "c7_bad_badge" && badge?.textContent?.trim() === "max" ? badge : scenario === "c7_delete_missing" ? remove : null;
      if (node) { renderedFault = true; node.remove(); }
    }
    if (!actions.some(a => a.step === "c5_ready") || renderedFault || !["c6_old_label", "c6_old_address", "c6_missing_label"].includes(scenario)) return;
    const card = document.querySelector('[data-row="tester"]');
    const line = card?.querySelector('[data-card="route"]')?.parentElement;
    if (!card || !line) return;
    renderedFault = true;
    if (scenario === "c6_old_label") line.title = "OpenCode 里的模型：local-router-tester/router";
    if (scenario === "c6_missing_label") line.title = "OpenCode 里的模型：local-router/build";
    if (scenario === "c6_old_address") { const address = document.createElement("p"); address.textContent = "地址：http://127.0.0.1:18917/tester/v1"; card.append(address); }
  });
  renderFault.observe(document.body, { subtree: true, childList: true });
  let interval: ReturnType<typeof setInterval> | undefined;
  try {
    await flushPromises();
    if (scenario === "held_document") expect(w.find('[data-route="build"][data-card="route"]').exists()).toBe(false);
    let settled = false;
    const running = inject();
    void running.then(() => { settled = true; }, () => { settled = true; });
    await flushPromises();
    if (scenario === "delayed_mount") {
      await vi.advanceTimersByTimeAsync(100);
      expect(actions).toEqual([]); // No failure or native dispatch before Vue mounts.
      w = mountApp(); await flushPromises();
    }
    if (scenario === "held_document") {
      expect(actions.some(a => a.kind === "native_input")).toBe(false);
      expect(writes).toHaveLength(0); release(); await flushPromises();
    }
    interval = setInterval(emit, 1000);
    // Stop at the actual probe outcome. Advancing the rest of the 90-second
    // budget after completion only re-renders snapshots and can time out this
    // test without exercising any additional probe behavior.
    for (let elapsed = 0; elapsed < 90000 && !settled; elapsed += 1000) {
      await vi.advanceTimersByTimeAsync(1000);
    }
    expect(settled, "probe must settle within its 90-second virtual budget").toBe(true);
    await running;
    const c6Failure = scenario.startsWith("c6_") && !["c6_valid", "c6_copy_rejected", "c6_delayed_fragment"].includes(scenario);
    if (c6Failure) {
      if (["c6_old_label", "c6_old_address", "c6_missing_label"].includes(scenario)) expect(renderedFault).toBe(true);
      expect(actions.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
      expect(actions.some(a => a.kind === "native_input" || ["c5_complete", "probe_complete"].includes(a.step))).toBe(false);
      expect(writes).toHaveLength(0);
      expect(typed).toHaveLength(0);
      expect(integrationCalls).toBe(renderedFault ? 0 : 1);
      expect(copy.mock.calls.every(([value]) => value.startsWith("sluice/"))).toBe(true); // Never copy rejected JSON.
    } else if (scenario.startsWith("c7_") && scenario !== "c7_valid") {
      expect(actions).toContainEqual({ kind: "report", step: "c5_auto_clear", ok: true });
      expect(actions.at(-1)).toEqual({ kind: "report", step: "failed", ok: false });
      expect(actions.some(a => ["c5_complete", "probe_complete"].includes(a.step))).toBe(false);
      expect(new Set(typed)).toEqual(new Set(Object.keys(values)));
      if (scenario !== "c7_bad_rebase") expect(renderedFault).toBe(true);
    } else if (!["native", "delayed_mount", "delayed_native", "held_document", "c6_valid", "c6_copy_rejected", "c6_delayed_fragment", "c7_valid"].includes(scenario)) {
      expect(actions).toContainEqual({ kind: "report", step: "c5_native_input_unavailable", ok: false });
      expect(actions).toContainEqual({ kind: "report", step: "c5_native_dispatch_failed", ok: false });
      expect(writes).toHaveLength(0);
      expect(actions.some(a => a.step === "c5_lowercase_native")).toBe(false);
      expect(actions.some(a => ["c5_complete", "probe_complete"].includes(a.step))).toBe(false);
      expect(typed).toHaveLength(1);
      expect((window as any).__c5NativeFailed).toBe(true);
      expect(nativeGuard()("prepare", "model_id")).toBe(false);
      if (["missing_ack", "focus_drift", "document_loss", "cancelled", "dom_only", "uppercase"].includes(scenario)) {
        expect(nativeGuard()("teardown_required", "model_id", "test")).toBe(true);
        expect((window as any).__c5NativeGuard).toBeDefined();
      }
    } else {
      expect((window as any).__c5NativeGuard).toBeUndefined();
      expect(writes[3], "C5 model support removal must produce a committed configuration").toBeDefined();
      expect(actions.at(-1), JSON.stringify({ actions, writes: writes.length, heading: w.find('main h1').text(), dialog: w.find('[role="dialog"] h2').exists() ? w.get('[role="dialog"] h2').text() : null })).toEqual({ kind: "report", step: "probe_complete", ok: true });
      for (const step of ["c5_warning_chinese", "c5_navigation_clear", "c5_replacement", "c5_auto_clear", "c5_credentials_absent", "c5_edit_attributes", "c5_lowercase_native"]) expect(actions).toContainEqual({ kind: "report", step, ok: true });
      expect(new Set(typed)).toEqual(new Set(Object.keys(values)));
      expect(writes).toHaveLength(19); // C5 six writes, then C7 UI-only switches/rebase/thinking/delete.
      expect(shortcutWrites).toBe(0);
      expect(uiChecks).toEqual([
        { control: 'resume', writes: 13, current: 'fake-a' },
        { control: 'resume', writes: 14, current: 'fake-a' },
        { control: 'delete', writes: 18, current: 'fake-a' },
        { control: 'confirm', writes: 18, current: 'fake-a' },
      ]);
      expect(typed).toEqual(['model_id', 'provider_id', 'base_url', 'upstream', 'reference', 'provider_id', 'base_url', 'upstream', 'base_url', 'upstream', 'upstream', 'reference', 'link_id']);
      expect(writes[3].providers.find((p: any) => p.id === "fake-a").models.map((m: any) => m.model)).toEqual(["fake-big"]);
      expect(writes[3].selections).toBeUndefined(); // Core's implicit removal alignment, never a setup selection write.
      expect(writes[5].selections).toEqual({ build: "fake-a" });
      const build = (i: number) => writes[i].links.find((l: any) => l.id === "build");
      expect(writes.slice(6, 13).map((b, i) => [build(i + 6).model, b.selections])).toEqual([
        ["fake-big", { build: "fake-a" }], ["fake-small", { build: "fake-a" }],
        ["fake-small", { build: "fake-b" }], ["fake-small", { build: "fake-a" }],
        ["fake-big", { build: "fake-a" }], ["fake-small", { build: "fake-b" }], ["fake-small", { build: "fake-a" }],
      ]);
      // The model editor saves while the B draft is stashed, not applied. Rebase uses that newer revision.
      expect(writes[13].selections).toBeUndefined();
      expect(writes[13].models.find((m: any) => m.id === "fake-small")).toMatchObject({ context_limit: 51000, output_limit: 2048 });
      expect(writes[14].base_revision).toBe("e".padStart(64, "0"));
      expect(writes[14].models.find((m: any) => m.id === "fake-small").context_limit).toBe(51000);
      expect(writes[14].selections).toEqual({ build: "fake-b" });
      expect(writes[15].selections).toEqual({ build: "fake-a" });
      expect(writes[16].models.find((m: any) => m.id === "fake-small").thinking).toBe("high");
      expect(build(16).thinking).toBeUndefined();
      expect(build(17).thinking).toEqual({ "fake-small": "max" });
      expect(writes[18].links.map((l: any) => l.id)).toEqual(["build", "implementer", "tester"]);
      expect(writes[18].selections).toBeUndefined();
      expect(writes[18].models.find((m: any) => m.id === "fake-small").thinking).toBe("high");
      expect(build(18)).toMatchObject({ model: "fake-small", models: ["fake-big", "fake-small"], thinking: { "fake-small": "max" } });
      expect(writes[18].links.slice(1).every((l: any) => !l.thinking)).toBe(true);
      expect(s.selections.map(e => [e.endpoint, e.current])).toEqual([["build", "fake-a"], ["implementer", "fake-b"], ["tester", "fake-b"]]);
      expect(s.sessions).toHaveLength(8);
      expect(writes.some(b => b.providers.some((p: any) => p.auth.type === "opencode"))).toBe(false);
      expect(fake.calls.filter(c => c.url.endsWith("/events"))).toHaveLength(1);
      expect(integrationCalls).toBe(1);
      expect(copy.mock.calls.map(([value]) => value)).toEqual(["sluice/build", "sluice/implementer", "sluice/tester", printed]);
      expect(w.find('[role="dialog"]').exists()).toBe(false);
      const successes = actions.filter(a => a.kind === "report" && a.ok).map(a => a.step);
      expect(successes).toEqual(["c5_ready", "c5_create_attributes", "c5_lowercase_native", "c5_link_created", "c5_edit_attributes", "c5_credentials_absent", "c5_warning_chinese", "c5_navigation_clear", "c5_replacement", "c5_auto_clear", "c5_complete", "probe_complete"]);
    }
    expect(actions.every(a => a.kind === "report" ? Object.keys(a).sort().join() === "kind,ok,step" : a.kind === "native_input" && Object.keys(a).sort().join() === "field,kind")).toBe(true);
  } finally { document.removeEventListener('click', observeControls, true); renderFault.disconnect(); clearInterval(interval); w?.unmount(); delete (navigator as any).clipboard; }
}

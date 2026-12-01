// Developer-only browser review. Not imported by the production entry point.
// All transports are isolated fixtures; this page cannot read or write user configuration.
import { createApp } from "vue";
import App from "../src/App.vue";
import { fakeControl } from "./fake-control";
import { fakeCore, coreState } from "./fake-core";
import { liveFixture, request, stats } from "./live-fixture";
import { previewRoutes, previewRoutingResponse } from "./workspace-preview-data";

const params = new URLSearchParams(location.search);
const long = params.has("long");
const shared = params.has("shared");
const failure = params.has("failure");
// ?active plays a scripted request timeline on the live page (see below).
const active = params.has("active");
const snapshot = liveFixture();
if (params.has("core-warning")) snapshot.status.telemetry_degraded = true;
snapshot.providers[0].name = "DeepSeek 官方";
snapshot.providers[0].base_url = "https://api.deepseek.com/v1";
snapshot.providers[0].credential_state = "locally_available";
// v5 routing summary (spec §7.4): the rules group picks a, or b when a is unusable.
snapshot.selections[0].routing = {
  plan: [{ provider: "a", source: [{ kind: "route", index: 0 }, { kind: "group", id: "auto", index: 0 }, { kind: "rule", id: "peak", index: 0 }] }, { provider: "b", source: [{ kind: "route", index: 1 }] }],
  attempts: 2, pin: null, primary: { provider: failure ? "b" : "a", by: "plan" },
  unavailable: failure ? [{ provider: "a", reason: "credential_missing" }] : [],
  next_change: { state: "none_until", checked_until: "2027-10-26T00:00:00+08:00" }, schedule_errors: [],
};
snapshot.providers[1].name = "OpenDesign 备用";
snapshot.providers[1].base_url = "https://amr-link.open-design.ai/v1";
snapshot.providers[1].credential_state = "not_checked";
if (failure) snapshot.selections[0].current = "b";
snapshot.recent_requests = [request(1), request(2, { status: "failed", error_code: "upstream_timeout" })];
snapshot.generated_at = new Date().toISOString();
snapshot.counts.requests_retained_total = snapshot.recent_requests.length;
// ?active also fills the window stats so every live card shows its own cache hit and speed.
if (active) snapshot.route_stats = [stats({ requests: 6, usage_complete_requests: 6, prompt_tokens: 48000, cached_tokens: 39400, speed_requests: 5, speed_output_tokens: 4200, generation_ms: 61000 }),
 stats({ provider: "b", requests: 2, usage_complete_requests: 2, prompt_tokens: 16000, cached_tokens: 9100, speed_requests: 2, speed_output_tokens: 1300, generation_ms: 26000 }),
 stats({ endpoint: "tester", requests: 3, usage_complete_requests: 3, prompt_tokens: 21000, cached_tokens: 18300, speed_requests: 3, speed_output_tokens: 2100, generation_ms: 30000 })];
// ?active plays requests on a loop: one out-wait-back per route, a failure, a failover, a card
// coming and going, and all four quota looks. ?idle=<seconds> ages the fixture by that much.
const windowOf = (id: string, used_percent: number | null, limited: boolean | null = null) => ({ id, unit: "percent" as const, used: null, limit: null, remaining: null, used_percent, limited, resets_at: new Date(Date.now() + 3600000).toISOString() });
const quotaFixtures: Record<string, { status: string; windows: ReturnType<typeof windowOf>[]; balances: { id: string; unit: string; remaining: number | null; exact_decimal?: string }[]; plan?: { id: string; resets_at: string | null } }> = {
 "qa-normal": { status: "ready", windows: [windowOf("rolling", 62), windowOf("weekly", 40)], balances: [] },
 "qa-low": { status: "partial", windows: [windowOf("rolling", 40)], balances: [{ id: "monthly", unit: "credits", remaining: 3 }], plan: { id: "go", resets_at: null } },
 "qa-out": { status: "stale", windows: [windowOf("weekly", 100, true)], balances: [] },
 "qa-wallet": { status: "ready", windows: [], balances: [{ id: "wallet", unit: "USD", remaining: null, exact_decimal: "12.3" }] },
};
if (active) {
 for (const [i, id] of Object.keys(quotaFixtures).entries()) {
  snapshot.providers.push({ ...structuredClone(snapshot.providers[1]), id, name: ["OpenCode Go", "Command Code", "OpenDesign 主账号", "OpenDesign 钱包"][i]!, base_url: i < 2 ? ["https://opencode.ai/zen/go/v1", "https://api.commandcode.ai/provider/v1"][i]! : "https://amr-link.open-design.ai/v1", preset: null, credential_state: "not_checked", models: [{ ...snapshot.providers[1].models[0], upstream: "glm-5" }] });
  snapshot.endpoints[0].upstreams.push({ provider: id, model: "deepseek" });
 }
 snapshot.recent_requests = [];
}
const control = fakeControl(snapshot);
const read = control.transport.fetch;
const routes = previewRoutes(params, () => snapshot.server_epoch);
control.transport.fetch = async (url, options) => {
 const auth = /\/providers\/(qa-(?:out|wallet))\/quota-auth$/.exec(url);
 if (auth) return new Response(JSON.stringify({ provider: auth[1], config_revision: snapshot.config_revision, status: "bound", binding_revision: "1".repeat(32), account_label: "隔离预览", workspace_label: "隔离预览", attempt: null, error_code: "", warnings: [] }));
 const quota = /\/providers\/([^/]+)\/quota(?:\?.*)?$/.exec(url);
 if (quota && quotaFixtures[quota[1]!]) {
  const fixture = quotaFixtures[quota[1]!]!, bound = quota[1] === "qa-out" || quota[1] === "qa-wallet";
  return new Response(JSON.stringify({ provider: quota[1], vendor: bound ? "opendesign" : quota[1] === "qa-low" ? "commandcode" : "opencode-go", ...(bound ? { binding_revision: "1".repeat(32) } : {}), config_revision: snapshot.config_revision, checked_at: new Date().toISOString(), updated_at: new Date().toISOString(), plan: null, ...fixture }));
 }
 const routed = await routes(url, options);
 if (routed) return routed;
  if (url.endsWith("/routing/preview") && options.method === "POST") {
  const scope = globalThis as { __previewCalls?: number; __previewStatus?: number };
  scope.__previewCalls = (scope.__previewCalls ?? 0) + 1;
  scope.__previewStatus = failure ? 503 : 200;
  if (failure) return new Response(JSON.stringify({ error: { code: "config_mutation_unavailable", message: "隔离预览：路由预览不可用" } }), { status: 503, headers: { "Content-Type": "application/json" } });
  const subject = JSON.parse(options.body ?? "{}").subject ?? {};
  const next = { state: "known", at: "2026-10-26T12:00:00+08:00" };
  return new Response(JSON.stringify(previewRoutingResponse(subject, next)));
 }
 if (options.method !== "GET") return new Response("{}", { status: 503 });
 const response = await read(url, options);
 if (!url.endsWith("/config")) return response;
 const doc = await (response as Response).json();
 doc.links[0].route = [{ group: "auto" }, { provider: "b" }];
 if (shared) {
  doc.links.push({ id: "review", models: ["deepseek"], model: "deepseek", route: [{ group: "auto" }], attempts: 2 });
 }
 doc.schedules = [{ id: "peak", name: long ? "工作日高峰 · 上午与下午两段时间的完整中文说明" : "工作日高峰", timezone: "Asia/Shanghai",
  when: { all: [{ weekday: [1, 2, 3, 4, 5] }, { any: [{ time: { start: "09:00", end: "12:00" } }, { time: { start: "14:00", end: "18:00" } }] }] } }];
 doc.groups = [
  { id: "auto", name: long ? "自动选择 · 面向工作日高峰与夜间备用目标的超长中文组名称" : "自动选择", kind: "rules", rules: [{ id: "peak", if: "peak", then: { provider: "a" } }], else: { provider: "b" } },
  { id: "backup", name: long ? "夜间备用 · 次要组的长中文名称" : "夜间备用", kind: "failover", members: [{ provider: "b" }] },
 ];
 if (!long) return new Response(JSON.stringify(doc));
 doc.models[0].name = "DeepSeek 长名称模型 · 面向代码生成与复杂推理的增强版本";
 doc.providers[0].name = "主服务 · 生产环境专用的高可用模型接入服务";
 doc.providers[0].models[0].upstream = "vendor/catalog/very-long-upstream-model-identifier-2026-10-23";
 for (let i = 1; i <= 4; i++) {
  const id = `long-candidate-${i}`;
  doc.models.push({ ...doc.models[0], id, name: `长名称候选模型 ${i} · 完整信息与自动换行验证` });
  doc.links[0].models.push(id);
  doc.providers[0].models.push({ model: id, upstream: `vendor/long-model-${i}` });
 }
 return new Response(JSON.stringify(doc));
};
const core = fakeCore(coreState({ kind: "running" }));
const invoke = core.ipc.invoke;
core.ipc.invoke = async (command, args) => {
 if (command === "opencode_preview") return { id: 1,path:"/fixture/global/opencode.json", lines: ["+ provider.sluice（隔离预览，不写入磁盘）"] };
 if (["opencode_write", "core_manage", "core_start", "core_stop"].includes(command)) throw new Error("read_only_preview");
 return invoke(command, args);
};
createApp(App, {
 transport: control.transport,
 coreIpc: core.ipc,
 settingsInvoke: async (command: string) => {
  if (["settings_set", "autostart_set"].includes(command)) throw new Error("read_only_preview");
  return command === "settings_get"
  ? { router_path: "/isolated/router", config_path: null, state_dir: null, auto_start_core: false }
  : command === "autostart_status" ? false
  : { router_source: "custom", effective_router_path: "/fake/router", router_available: true, config_path: "/isolated/config.toml", state_dir: "/isolated/state", control_addr: "127.0.0.1:8788", token: "ok", config_error: null };
 },
 coreToolsIpc: { migrationStatus: async () => false, migrate: async () => {}, integrate: async () => "隔离预览：不读取真实令牌" },
 trayIpc: { update: async () => {}, listen: async () => () => {} },
}).mount("#app");
// ?usage, ?settings and ?masking open that page directly after mounting.
const openPage = params.has("usage") ? "运行状态" : params.has("settings") ? "设置" : params.has("masking") ? "脱敏" : null;
if (openPage) setTimeout(() => document.querySelector<HTMLElement>(`[data-page="${openPage}"]`)?.click(), 200);
const label = document.createElement("div");
label.textContent = "正式 Vue 界面 · 隔离演示数据 · 不写入本机配置";
label.style.cssText = "position:fixed;bottom:8px;right:12px;z-index:100;pointer-events:none;padding:4px 9px;border:1px solid var(--border);border-radius:5px;background:var(--panel);color:var(--muted-text);font:11px system-ui";
document.body.append(label);
// One scripted timeline per ?active run: [start second, request index, provider, end second, outcome].
const timeline: { id: string; endpoint: string; provider: string; from: number; failover?: { at: number; to: string }; end: number; status: "completed" | "failed" }[] = [
 { id: "1", endpoint: "deepseek", provider: "a", from: 1, end: 6, status: "completed" },
 { id: "2", endpoint: "tester", provider: "a", from: 3, end: 9, status: "completed" },
 { id: "3", endpoint: "deepseek", provider: "b", from: 8, end: 11, status: "failed" },
 { id: "4", endpoint: "tester", provider: "a", from: 13, failover: { at: 15, to: "b" }, end: 19, status: "completed" },
 { id: "5", endpoint: "deepseek", provider: "qa-normal", from: 21, end: 23, status: "completed" },
 { id: "6", endpoint: "deepseek", provider: "qa-low", from: 22, end: 24, status: "completed" },
 { id: "7", endpoint: "deepseek", provider: "qa-out", from: 23, end: 25, status: "completed" },
 { id: "8", endpoint: "deepseek", provider: "qa-wallet", from: 24, end: 26, status: "completed" },
];
const cycle = 40, opened = Date.now(), idle = Number(params.get("idle") ?? 0) * 1000, stamp = (ms: number) => new Date(ms).toISOString();
function playTimeline() {
 const elapsed = (Date.now() - opened) / 1000, run = Math.floor(elapsed / cycle), at = elapsed - run * cycle, base = opened + run * cycle * 1000;
 snapshot.recent_requests = timeline.filter(t => t.from <= at).map(t => {
  const provider = t.failover && at >= t.failover.at ? t.failover.to : t.provider, done = at >= t.end;
  return request(Number(t.id), { request_id: `${run.toString(16).padStart(16, "0")}${t.id.padStart(16, "0")}`, endpoint: t.endpoint, session_hash: snapshot.sessions[0].session_hash, provider, model: "deepseek", started_at: stamp(base + t.from * 1000), finished_at: done ? stamp(base + t.end * 1000) : null, duration_ms: done ? (t.end - t.from) * 1000 : null, status: done ? t.status : "inflight", error_code: done && t.status === "failed" ? "upstream_timeout" : null });
 });
 const inflight = snapshot.recent_requests.filter(r => r.status === "inflight");
 snapshot.sessions.forEach((s, i) => { s.inflight_requests = i === 0 ? inflight.length : 0; s.last_activity_at = snapshot.recent_requests.at(-1)?.started_at ?? stamp(Date.now() - idle - 400000); });
 snapshot.status.inflight_requests = inflight.length;
}
setInterval(() => {
 snapshot.sequence = String(BigInt(snapshot.sequence) + 1n);
 snapshot.generated_at = new Date().toISOString();
 if (active) playTimeline();
 control.emit(snapshot);
}, 500);

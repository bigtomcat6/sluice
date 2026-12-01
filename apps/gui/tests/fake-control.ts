import { shallowRef } from "vue";
import type { FetchLike, HttpResponse } from "../src/control/api/client";
import type { Snapshot } from "../src/control/api/schema";
import { hotSnapshotFixture } from "./control/test-fixtures";
import { v4Capabilities } from "./capability-fixture";

export function fixture(): Snapshot {
  const s = hotSnapshotFixture();
  s.providers.push({ ...s.providers[0], id: "b", name: "B" });
  s.endpoints[0].upstreams.push({ provider: "b", model: "deepseek" });
  s.selections[0].finishing_sessions = { b: 2 }; s.selections[0].reset_from = "old";
  return s;
}
export function fakeControl(initial = fixture()) {
  let stream!: ReadableStreamDefaultController<Uint8Array>;
  let receipt!: (response: HttpResponse) => void;
  const calls: { url: string; init: Parameters<FetchLike>[1] }[] = [];
  let cancelled = 0;
  const fetch: FetchLike = async (url, init) => {
    calls.push({ url, init });
    if (url.endsWith("/api/v3/failover/capabilities") && init.method === "GET") return new Response(JSON.stringify(v4Capabilities));
    if (url.endsWith("/api/v3/clients/activity") && init.method === "GET") return new Response(JSON.stringify({server_epoch:initial.server_epoch,started_at:initial.generated_at,clients:[]}));
    if (url.endsWith("/api/v3/status/processes") && init.method === "GET") return new Response(JSON.stringify({core:{running:true,rss_bytes:256*1024*1024},privacy:{running:false,rss_bytes:null}}));
    if (url.endsWith("/snapshot")) return new Response(JSON.stringify(initial));
    if (url.endsWith("/api/v3/opencode/scopes") && init.method === "GET") return new Response(JSON.stringify({ scopes: [] }));
    if (url.endsWith("/api/v3/history/requests/query") && init.method === "POST") return new Response(JSON.stringify({server_epoch:initial.server_epoch,as_of:initial.generated_at,items:initial.recent_requests,next_cursor:null,coverage:{configured_retention_days:14,terminal_cap:50000,live:true}}));
    // The App fixtures represent an older Core without the usage routes. The
    // Usage page must show unsupported rather than inventing today's table.
    if (/\/api\/v3\/usage\/(summary|requests\/query)$/.test(url) && init.method === "POST") return new Response("", { status: 404 });
    const historyId = /\/api\/v3\/history\/requests\/([a-f0-9]{32})$/.exec(url)?.[1];
    if (historyId && init.method === "GET") {const request=initial.recent_requests.find(r=>r.request_id===historyId);return request?new Response(JSON.stringify({request,decision:{version:1,state:"unavailable",source:"unknown",admitted_provider:"",selected_provider:"",config_revision:"",selected_generation:"0",group_id:null,rule_id:null,evaluated_at_ms:null,desired_provider:null,group_state:null,binding_provider:null,binding_model:null,cache_ttl_seconds:null,binding_last_activity_ms:null,conditions:[]},attempts:[],skips:[],attempt_usage:null,dispatch_started:null})):new Response("",{status:404});}

    if (url.endsWith("/config") && init.method === "GET") return new Response(JSON.stringify({
      router_version: 6,
      revision: initial.config_revision,
      models: [...new Map([...initial.endpoints.flatMap(e => e.models.map(id => [id, { id, context_limit: e.context_limit, output_limit: e.output_limit, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }] as const)), ...initial.providers.flatMap(p => p.models.map(m => [m.id, { id: m.id, context_limit: m.context_limit, output_limit: m.output_limit, thinking_levels: ["follow", "off", "low", "high", "max"], thinking_known: false }] as const))]).values()],
      providers: initial.providers.map(p => ({ protocol: "openai-chat", id: p.id, name: p.name, preset: null, base_url: p.base_url, cache_ttl_seconds: p.cache_ttl_seconds, auth: { type: "env", env: "FAKE_KEY", has_key: false, key_hint: "" }, models: p.models.map(m => ({ model: m.id, upstream: m.upstream })) })),
      links: initial.endpoints.map(e => ({ id: e.id, models: e.models, model: e.model, route: e.upstreams.map(u => ({ provider: u.provider })), attempts: 2 })), schedules: [], groups: [], presets: [], max_concurrent_requests: 32,
    }));
    if (url.endsWith("/events")) return { status: 200, ok: true, body: new ReadableStream({
      start(c) { stream = c; }, cancel() { cancelled++; },
    }) };
    return new Promise(resolve => { receipt = resolve; });
  };
  return {
    transport: { fetch, lastError: shallowRef<string | null>(null) }, calls,
    emit(s: Snapshot) { stream.enqueue(new TextEncoder().encode(`event: snapshot\ndata: ${JSON.stringify(s)}\n\n`)); },
    receipt() { receipt(new Response('{"endpoint":"deepseek","current":"b","generation":2}')); },
    respond(response: HttpResponse) { receipt(response); },
    failReceipt() { receipt(new Response("{}", { status: 422 })); },
    failStream() { stream.error(new Error("fake unavailable")); },
    get cancelled() { return cancelled; },
  };
}

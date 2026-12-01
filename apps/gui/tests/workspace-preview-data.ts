// Synthetic usage and privacy responses for the browser preview. Nothing here
// reaches a real Core; ?empty and ?partial select the alternate data states.
import type { UsageMetric, UsageQuery, UsageSelector } from "../src/control/usage-types";
import { usageInstantInZone } from "../src/control/usage-display";
import { document as privacyDocument, counts, record, summary as maskingSummary } from "./control/privacy-fixtures";

const IDENTITY = "a".repeat(64);
const HOUR = 3_600_000;

function metric(value: number | null, availability: UsageMetric["availability"] = value === null ? "unknown" : "available", known = 400, candidate = known): UsageMetric {
  return { value, known_samples: known, candidate_samples: candidate, unknown_samples: candidate - known, availability };
}

function totals(scale: number, partial: boolean) {
  const n = (value: number) => Math.round(value * scale);
  const tokens = partial ? metric(n(19_700_000), "partial", n(422), n(428)) : metric(n(19_700_000), "available", n(428));
  return {
    logical_requests: metric(n(428)), completed: metric(n(411)), failed: metric(n(11)), cancelled: metric(n(5)), interrupted: metric(0), inflight: metric(n(1)),
    retry_succeeded: metric(n(6)), retry_unknown: metric(0),
    dispatch_confirmed: metric(n(424)), dispatch_false: metric(n(3)), dispatch_unknown: metric(n(1)), dispatch_coverage: metric(0.998, "partial", n(427), n(428)),
    attempt_failed: metric(n(17)), attempt_cancelled: metric(n(5)), attempt_interrupted: metric(0),
    input: metric(n(18_300_000), partial ? "partial" : "available", n(422), n(428)), output: metric(n(1_400_000), partial ? "partial" : "available", n(422), n(428)), cached: metric(n(14_900_000)), known_tokens: tokens,
    input_output_coverage: metric(partial ? 0.986 : 1, partial ? "partial" : "available"), cache_rate: metric(0.81, partial ? "partial" : "available"),
    logical_elapsed: metric(12_400), attempt_ttft: metric(1_200), throughput: metric(62),
  };
}

function rank(selector: UsageSelector, tokens: number, requests: number) {
  return {
    selector,
    metrics: {
      logical_requests: requests, dispatch_confirmed: requests, dispatch_false: 0, dispatch_unknown: 0, counts_availability: "available" as const,
      input: metric(Math.round(tokens * 0.93)), output: metric(Math.round(tokens * 0.07)), cached: metric(Math.round(tokens * 0.75)), known_tokens: metric(tokens),
    },
  };
}

function resolve(query: UsageQuery, now: number): UsageQuery & { time: { kind: "custom"; from: string; to: string; timezone: string } } {
  const zone = query.time.timezone;
  if (query.time.kind === "custom") return { ...query, time: { kind: "custom", timezone: zone, from: query.time.from!, to: query.time.to! } };
  const start = new Date(now);
  start.setHours(0, 0, 0, 0);
  if (query.time.kind === "7d") start.setDate(start.getDate() - 6);
  if (query.time.kind === "14d") start.setDate(start.getDate() - 13);
  return { ...query, time: { kind: "custom", timezone: zone, from: usageInstantInZone(start.getTime(), zone), to: usageInstantInZone(now, zone) } };
}

function series(query: ReturnType<typeof resolve>, scale: number, partial: boolean) {
  const from = Date.parse(query.time.from), to = Date.parse(query.time.to);
  const out = [];
  let cursor = from;
  for (let index = 0; cursor < to && index < 337; index++) {
    const next = new Date(cursor);
    if (query.bucket === "hour") { next.setMinutes(0, 0, 0); next.setHours(next.getHours() + 1); }
    else { next.setHours(0, 0, 0, 0); next.setDate(next.getDate() + 1); }
    const end = Math.min(next.getTime(), to);
    const wave = 0.25 + Math.abs(Math.sin(index * 0.9)) * 0.75;
    const requests = Math.round(40 * wave * scale);
    const input = Math.round(1_700_000 * wave * scale), output = Math.round(130_000 * wave * scale);
    const unknown = partial && index % 5 === 3;
    out.push({
      bucket: { from_ms: cursor, to_ms: end, label: usageInstantInZone(cursor, query.time.timezone) },
      metrics: unknown
        ? { logical_requests: null, dispatch_confirmed: null, dispatch_unknown: null, counts_availability: "unknown", input: metric(null), output: metric(null), known_tokens: metric(null) }
        : { logical_requests: requests, dispatch_confirmed: requests, dispatch_unknown: index % 4 === 1 ? 1 : 0, counts_availability: "available", input: metric(input), output: metric(output), known_tokens: metric(input + output) },
      approx: false,
    });
    cursor = end;
  }
  return out;
}

const pageMeta = (query: ReturnType<typeof resolve>, epoch: string) => {
  const { approx: _approx, cache: _cache, ...common } = meta(query, epoch);
  return common;
};
const meta = (query: ReturnType<typeof resolve>, epoch: string) => {
  const now = new Date().toISOString();
  return {
    server_epoch: epoch, query_identity: IDENTITY, resolved_from: new Date(query.time.from).toISOString(), resolved_to: new Date(query.time.to).toISOString(), timezone: query.time.timezone,
    read_started: now, read_finished: now, resolved_query: query,
    approx: false,
    cache: { timezone: query.time.timezone, stats_version: 1, data_version: "workspace-preview" },
    coverage: { detail_retention_hours: 72, terminal_cap: null, history_retention_days: 400, live: true, completeness: "unknown", evidence: "no_coverage_ledger", detail_from_ms: Date.now() - 72 * 3600000, detail_to_ms: Date.now() },
  };
};

function requestRow(index: number, now: number, failed: boolean) {
  const prompt = failed ? null : 60_000 + index * 3_000, output = failed ? null : 4_000 + index * 200, cached = failed ? null : Math.round((prompt ?? 0) * 0.8);
  const started = new Date(now - index * 180_000).toISOString(), finished = new Date(now - index * 180_000 + 12_000).toISOString();
  const usageState = failed ? "missing" : "complete";
  const known = prompt === null || output === null ? null : prompt + output;
  const row = {
    logical_requests: metric(1, "available", 1), completed: metric(failed ? 0 : 1, "available", 1), failed: metric(failed ? 1 : 0, "available", 1), cancelled: metric(0, "available", 1), interrupted: metric(0, "available", 1), inflight: metric(0, "available", 1),
    retry_succeeded: metric(0, "available", 1), retry_unknown: metric(0, "available", 1), dispatch_confirmed: metric(1, "available", 1), dispatch_false: metric(0, "available", 1), dispatch_unknown: metric(0, "available", 1), dispatch_coverage: metric(1, "available", 1),
    attempt_failed: metric(failed ? 1 : 0, "available", 1), attempt_cancelled: metric(0, "available", 1), attempt_interrupted: metric(0, "available", 1),
    input: prompt === null ? metric(null, "unknown", 0, 1) : metric(prompt, "available", 1), output: output === null ? metric(null, "unknown", 0, 1) : metric(output, "available", 1), cached: cached === null ? metric(null, "unknown", 0, 1) : metric(cached, "available", 1), known_tokens: known === null ? metric(null, "unknown", 0, 1) : metric(known, "available", 1),
    input_output_coverage: metric(failed ? 0 : 1, "available", 1), cache_rate: metric(failed ? null : 0.8, failed ? "unknown" : "available", 1), logical_elapsed: metric(12_000, "available", 1), attempt_ttft: metric(1_100, "available", 1), throughput: metric(failed ? null : 60, failed ? "unknown" : "available", 1),
  };
  return {
    request: {
      model: "deepseek", request_id: (index + 1).toString(16).padStart(32, "0"), session_hash: "b".repeat(64), endpoint: "build", provider: "a", effective_provider: "a", upstream_model: "deepseek-v4", turn: "new_turn", decision: "new_session", selection_generation: "1",
      started_at: started, dispatch_at: started, finished_at: finished, first_byte_at: started, duration_ms: 12_000, ttft_ms: 1_100, upstream_status: failed ? 504 : 200, status: failed ? "failed" : "completed", commit_state: failed ? "no" : "yes", error_code: failed ? "upstream_timeout" : null,
      usage: { prompt_tokens: prompt, cached_tokens: cached, output_tokens: output, state: usageState },
    },
    matching_units: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek-v4", dispatch_started: true, evidence_source: "observed" }],
    metrics: row, logical_elapsed_ms: 12_000, logical_elapsed_availability: "available",
  };
}

export function previewRoutingResponse(subject: Record<string, unknown>, next: unknown): Record<string, unknown> {
  const order = [{ provider: "a", source: [{ kind: "route", index: 0 }] }, { provider: "b", source: [{ kind: "route", index: 1 }] }];
  if (subject.schedule) return { schedule: { active: true, trace: { path: "when", kind: "all", matched: true }, next_change: next } };
  if (subject.group) {
    // A group preview starts at the group itself; rule and member steps follow.
    const group = String(subject.group);
    const groupOrder = group === "backup"
      ? [{ provider: "b", source: [{ kind: "group", id: "backup", index: 0 }, { kind: "member", index: 0 }] }]
      : [{ provider: "a", source: [{ kind: "group", id: "auto", index: 0 }, { kind: "rule", id: "peak", index: 0 }] }];
    return { group: { order: groupOrder, next_change: next } };
  }
  return { route: { order, cut: 2, incompatible: [], reasons: [], next_change: next, next_order: [...order].reverse(), pin_expires_at: null, cooling_now: [] } };
}

export function previewRoutes(params: URLSearchParams, epoch: () => string) {
  const empty = params.has("empty"), partial = params.has("partial");
  const json = (value: unknown) => new Response(JSON.stringify(value));
  let privacy = privacyDocument();
  privacy = { ...privacy, settings: { ...privacy.settings, enabled: true, words: ["项目代号"] as never[], personal: true } };
  const rows = Array.from({ length: 12 }, (_, index) => requestRow(index, Date.now(), index === 1 || index === 7));
  return async (url: string, init: { method: string; body?: string | null }): Promise<Response | null> => {
    if(url.endsWith("/api/v3/usage/calendar")) {
 const query=JSON.parse(init.body??"{}");const now=Date.now();const midnight=Date.parse(new Date(now).toISOString().slice(0,10)+"T00:00:00Z");const weekday=(new Date(midnight).getUTCDay()+6)%7;const start=midnight-(364+weekday)*86400000;
 const filtered=query.provider.mode!=="all"||query.endpoint.mode!=="all"||query.model.mode!=="all"||query.status||query.error_code||query.session_hash;
 const days=Array.from({length:365+weekday},(_,index)=>{const from=start+index*86400000;const date=new Date(from).toISOString().slice(0,10);const missing=params.has("missing")&&index<300;const pruned=!!filtered&&params.has("pruned")&&index<250;
 const requests=empty||missing||index%13===0?0:(index*7)%43+1;const tokens=requests*1357;const avail=empty||requests===0?"empty":partial&&index%5===0?"partial":"available";
 const m=(v:number)=>metric(v,avail,avail==="empty"?0:requests,avail==="partial"?requests+1:requests);
 return {date,logical_requests:requests,counts_availability:"available",known_tokens:m(tokens+requests*240),coverage:missing?"missing":from===midnight?"partial":"complete",filter_coverage:pruned?"pruned":"complete",detail_state:requests===0?"none":index<350?"summary_only":"retained",drill:requests>0&&index>=350?{from_ms:from,to_ms:Math.min(from+86400000,now)}:null,approx:false};});
 const source=query.source==="legacy"?"legacy":"utc";
 return json({server_epoch:epoch(),query_identity:IDENTITY,read_started:new Date(now).toISOString(),read_finished:new Date(now).toISOString(),resolved_query:{...query,source},today:new Date(now).toISOString().slice(0,10),coverage_started:new Date(start-86400000).toISOString().slice(0,10),retention_days:400,max_filter_groups:null,source,timezone:source==="legacy"?null:query.timezone,stats_version:1,data_version:"workspace-preview",days});
 }
    if (url.endsWith("/api/v3/usage/summary") || url.endsWith("/api/v3/usage/requests/query")) {
      const body = JSON.parse(init.body ?? "{}");
      const raw: UsageQuery = body.query ?? body;
      const query = resolve(raw, Date.now());
      const filtered = !!query.status || query.provider.mode !== "all" || query.model.mode !== "all" || query.endpoint.mode !== "all";
      const scale = empty ? 0 : query.status === "failed" ? 0.03 : filtered ? 0.6 : query.bucket === "hour" ? 0.5 : 1.8;
      if (url.endsWith("/requests/query")) {
        const items = empty ? [] : query.status === "failed" ? rows.filter(row => row.request.status === "failed") : rows;
        return json({ ...pageMeta(query, epoch()), items, next_cursor: null });
      }
      const available = empty ? "empty" : "available";
      return json({
        ...meta(query, epoch()), metrics: totals(scale, partial), series: series(query, scale, partial),
        providers: { items: empty ? [] : [rank({ mode: "key", key: "a" }, 12_400_000, 281), rank({ mode: "key", key: "b" }, 7_300_000, 147), rank({ mode: "unknown" }, 12_000, 3)], availability: available },
        models: { items: empty ? [] : [rank({ mode: "key", key: "deepseek" }, 14_100_000, 301), rank({ mode: "key", key: "kimi-k2" }, 5_600_000, 127)], availability: available },
        endpoints: { items: empty ? [] : [rank({ mode: "key", key: "build" }, 16_200_000, 340), rank({ mode: "key", key: "review" }, 3_500_000, 88)], availability: available },
      });
    }
    const detailId = /\/api\/v3\/history\/requests\/([a-f0-9]{32})$/.exec(url)?.[1];
    if (detailId) {
      const row = rows.find(item => item.request.request_id === detailId);
      if (!row) return new Response("", { status: 404 });
      return json({
        request: row.request,
        decision: { version: 1, state: "complete", source: "manual", admitted_provider: "a", selected_provider: "a", config_revision: "c".repeat(64), selected_generation: "1", group_id: null, rule_id: null, evaluated_at_ms: Date.now(), desired_provider: null, group_state: null, binding_provider: "a", binding_model: "deepseek", cache_ttl_seconds: 300, binding_last_activity_ms: Date.now() - 60_000, conditions: [] },
        attempts: [{ number: 1, provider: "a", model: "deepseek", upstream_model: "deepseek-v4", config_revision: "c".repeat(64), reason: "initial", started_at_ms: Date.now() - 12_000, finished_at_ms: Date.now(), recovered_at_ms: null, ttft_ms: 1_100, upstream_status: row.request.upstream_status, status: row.request.status, error_code: row.request.error_code, downstream_commit_state: "yes", prompt_tokens: row.request.usage.prompt_tokens, cached_tokens: row.request.usage.cached_tokens, output_tokens: row.request.usage.output_tokens, usage_state: row.request.usage.state, dispatch_started: true }],
        skips: [], attempt_usage: { known: row.request.usage.state === "complete", prompt_tokens: row.request.usage.prompt_tokens ?? 0, cached_tokens: row.request.usage.cached_tokens ?? 0, output_tokens: row.request.usage.output_tokens ?? 0 }, dispatch_started: true,
      });
    }
    if (url.endsWith("/api/v3/privacy") && init.method === "GET") return json(privacy);
    if (url.includes("/api/v3/privacy/masking/summary")) return json(empty ? maskingSummary() : { ...maskingSummary(), from: new Date(Date.now() - 7 * 24 * HOUR).toISOString(), to: new Date().toISOString(), recorded_requests: 8, counts: { ...counts(), masked: 21, warned: 3, blocked: 1, restored: 18 }, by_kind: { TOKEN: 14, EMAIL: 7 }, by_source: { rule: 15, word: 6 } });
    if (/\/masking\/records\/[^/?]+$/.test(url)) return json({ ...record(), time: new Date(Date.now() - HOUR).toISOString(), provider: "a", model: "deepseek", link: "build", dispatch_attempted: true, masking_us: 412, model_wait_us: 0, counts: { ...counts(), masked: 3, restored: 3 }, values: [{ id: "h1", kind: "TOKEN", by: "rule", action: "mask", placeholder: "sk-●●●●a1b2", length: 51, count: 2 }, { id: "h2", kind: "EMAIL", by: "word", action: "warn", placeholder: "●●●@example.com", length: 18, count: 1 }] });
    if (url.includes("/api/v3/privacy/masking/records")) return json({ records: empty ? [] : [{ ...record(), time: new Date(Date.now() - HOUR).toISOString(), provider: "a", model: "deepseek", link: "build", counts: { ...counts(), masked: 3, restored: 3 } }], next_cursor: "", truncated: false, coverage: "partial" });
    return null;
  };
}

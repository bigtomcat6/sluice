import type { CapacityHold, CapacityRate, CapacityScope, ProviderConfig, RoutingRequest, RoutingSession, RouteStats, Snapshot } from "./control/api/schema";
import { compactCount, compactNumber, compactSeconds } from "./control/compact-number";
import { credentialObservation, credentialText, localDateTime, requestStatusText, sanitize } from "./control/display";
import type { DotFinal, DotInput } from "./livemotion";

export interface LiveOptions { now: number; width: number; filter: string; connected?: boolean }
export interface Metrics { hit: number | null; tps: number | null; answerTps: number | null; prompt: number; cached: number }
const noData = (): Metrics => ({ hit: null, tps: null, answerTps: null, prompt: 0, cached: 0 });
export const pairKey = (provider: string, model: string) => `${provider}|${model}`;
export const sessionKey = (s: RoutingSession) => `${s.endpoint}|${s.session_hash}`;
const cmp = (a: string, b: string) => a < b ? -1 : a > b ? 1 : 0;
const sum = <T>(rows: T[], value: (r: T) => number) => rows.reduce((n, r) => n + value(r), 0);
// Trial answer-text throughput: delivery-window average, not pure model decode.
export const ANSWER_TPS_NOTE = "交付窗口平均，含尾帧/转发耗时，不是纯模型 decode；工具混合或用量不完整时未知";
const safeAnswerInt = (value: unknown) => typeof value === "number" && Number.isSafeInteger(value) && value >= 0 ? value : null;
// Contract fields are optional until the shared DTO lands; a missing or malformed
// value is unknown, never zero. The control decoder remains the boundary check.
const answerField = (row: object, key: string): number | null => {
  const raw = (row as Record<string, unknown>)[key];
  return raw === undefined || raw === null ? null : safeAnswerInt(raw);
};
export interface AnswerFacts { firstTextAt: number | null; reasoning: number | null; output: number | null; window: number | null; eligible: boolean; tps: number | null }
function answerFactsOf(finished: boolean, status: string, usageState: string | null, output: number | null, reasoning: number | null, window: number | null, firstTextAt: number | null): AnswerFacts {
  const count = safeAnswerInt(output), eligible = finished && status === "completed" && usageState === "complete" && count !== null && reasoning !== null && reasoning <= count && count - reasoning > 0 && window !== null && window >= 200;
  return { firstTextAt, reasoning, output: count, window, eligible, tps: eligible && count !== null && reasoning !== null && window !== null ? (count - reasoning) / window * 1000 : null };
}
export function answerFacts(r: RoutingRequest): AnswerFacts {
  // The parent keeps reasoning under usage; the window and first-text stamps
  // stay on the request itself (both are optional contract additions).
  return answerFactsOf(r.finished_at !== null, r.status, r.usage.state, r.usage.output_tokens, answerField(r.usage, "reasoning_tokens"), answerField(r, "answer_generation_ms"), answerField(r, "first_text_at_ms"));
}
export interface AnswerAttemptView { status: string; finished_at_ms: number | null; usage_state: string | null; output_tokens: number | null; reasoning_tokens?: number | null; answer_generation_ms?: number | null; first_text_at_ms?: number | null }
export function attemptAnswerFacts(a: AnswerAttemptView): AnswerFacts {
  return answerFactsOf(a.finished_at_ms !== null, a.status, a.usage_state, a.output_tokens, answerField(a, "reasoning_tokens"), answerField(a, "answer_generation_ms"), answerField(a, "first_text_at_ms"));
}
export const answerFactsText = (facts: AnswerFacts, compact = false) => facts.tps === null ? "—" : `${compact ? compactNumber(facts.tps) : Math.round(facts.tps)} tok/s`;
// Detail wording: missing observations name themselves instead of becoming 0.
export const answerReasoningText = (facts: AnswerFacts, compact = false) => facts.reasoning === null ? "未知" : compact ? compactCount(facts.reasoning) : `${facts.reasoning}`;
// The delivery window is always reported in raw milliseconds, so the compact
// form keeps that suffix instead of the usage-page ms/second switch.
export const answerWindowText = (facts: AnswerFacts, compact = false) => facts.window === null ? "未知" : `${compact ? compactNumber(facts.window) : facts.window} ms`;
export function answerFirstTextText(facts: AnswerFacts): string {
  if (facts.firstTextAt === null) return "未知";
  const date = new Date(facts.firstTextAt);
  return Number.isFinite(date.getTime()) ? localDateTime(date.toISOString()) : "未知";
}
// Route additive rows are sums of already-qualified samples; any absent or
// malformed triple makes the whole scope unsupported rather than a zero.
function additiveAnswer(rows: RouteStats[]): number | null {
  let requests = 0, output = 0, ms = 0;
  for (const row of rows) {
    const r = answerField(row, "answer_speed_requests"), o = answerField(row, "answer_speed_output_tokens"), w = answerField(row, "answer_generation_ms");
    // Visible row without the triple means an old producer; a partial or malformed
    // triple means the scope is not comparable. Either way the trial metric is unknown.
    if (r === null || o === null || w === null) return null;
    requests += r; output += o; ms += w;
    if (!Number.isSafeInteger(requests) || !Number.isSafeInteger(output) || !Number.isSafeInteger(ms)) return null;
  }
  return requests > 0 && output > 0 && ms >= 200 ? output / ms * 1000 : null;
}
export function aggregateStats(rows: RouteStats[]): Metrics {
  const prompt = sum(rows, r => r.prompt_tokens), cached = sum(rows, r => r.cached_tokens);
  const ms = sum(rows, r => r.generation_ms), out = sum(rows, r => r.speed_output_tokens);
  return { hit: prompt > 0 && rows.some(r => r.usage_complete_requests > 0) ? cached / prompt : null,
    tps: ms > 0 && rows.some(r => r.speed_requests > 0) ? out / ms * 1000 : null, answerTps: rows.length ? additiveAnswer(rows) : null, prompt, cached };
}
export function requestMetrics(rows: RoutingRequest[]): Metrics {
  const complete = rows.filter(r => r.finished_at !== null && r.usage.state === "complete" && r.usage.prompt_tokens !== null && r.usage.cached_tokens !== null && r.usage.output_tokens !== null);
  const speed = complete.filter(r => r.status === "completed" && r.ttft_ms !== null && r.duration_ms !== null && r.usage.output_tokens! > 0 && r.duration_ms - r.ttft_ms >= 200);
  const answered = rows.flatMap(r => { const facts = answerFacts(r); return facts.eligible ? [facts] : []; });
  const synthetic = { endpoint: "", provider: "", model: "", requests: rows.length, usage_complete_requests: complete.length,
    prompt_tokens: sum(complete, r => r.usage.prompt_tokens!), cached_tokens: sum(complete, r => r.usage.cached_tokens!),
    speed_requests: speed.length, speed_output_tokens: sum(speed, r => r.usage.output_tokens!), generation_ms: sum(speed, r => r.duration_ms! - r.ttft_ms!),
    answer_speed_requests: answered.length, answer_speed_output_tokens: sum(answered, a => a.output! - a.reasoning!),
    answer_generation_ms: sum(answered, a => a.window!) } as RouteStats;
  return aggregateStats([synthetic]);
}
export const answerTpsText = (m: Metrics, compact = false) => m.answerTps === null ? "—" : `${compact ? compactNumber(m.answerTps) : Math.round(m.answerTps)} tok/s`;
export const answerMetricText = (m: Metrics) => `回答文本 TPS（试用） ${answerTpsText(m)} · ${ANSWER_TPS_NOTE}`;
export const percent = (v: number | null) => v === null ? "—" : `${Math.round(v * 100)}%`;
// A missing side of a count pair stays explicit; known counts keep the page's compact form.
export const liveCountText = (value: number | null): string => value === null ? "?" : compactNumber(value);
export const metricText = (m: Metrics, compact = false) => `缓存 ${percent(m.hit)} · ${m.tps === null ? "—" : compact ? compactNumber(m.tps) : Math.round(m.tps)} tok/s`;
export const speedText = (tps: number | null, compact = false) => tps === null ? "—" : `${compact ? compactNumber(tps) : Math.round(tps)} tok/s`;
const cacheAge = (s: RoutingSession, now: number) => Math.max(0, now - Date.parse(s.last_activity_at));
// The one cache-expiry rule: a positive TTL is inclusive at its boundary, zero
// means there is no cache to reuse. A missing TTL is unknown, not expired.
export const cacheWarm = (s: RoutingSession, ttl: number | null, now: number) => ttl !== null && ttl > 0 && cacheAge(s, now) <= ttl * 1000;
export function sessionState(s: RoutingSession, ttl: number | null, now: number, compact = false) {
  const age = cacheAge(s, now), warm = cacheWarm(s, ttl, now);
  return { active: s.inflight_requests > 0 || age <= 1800000,
    state: s.inflight_requests > 0 ? "busy" : ttl === null ? "unknown" : warm ? "warm" : "cold",
    cache: ttl === null ? "缓存保留时间未知" : warm ? `${compact ? compactNumber(Math.ceil((ttl * 1000 - age) / 1000)) : Math.ceil((ttl * 1000 - age) / 1000)} 秒` : "缓存已过期，下一个请求会走路由当前的目标" };
}
export const stateText = (state: string) => ({ busy: "正在请求", warm: "缓存热", cold: "缓存已过期", unknown: "缓存未知" })[state] ?? state;
const rateLabels: Record<CapacityRate["unit"], Record<CapacityRate["per"], string>> = {
  requests: { second: "RPS", minute: "RPM" },
  tokens: { second: "TPS", minute: "TPM" },
};
export function capacityRateText(rate: CapacityRate, compact = false): string {
  const label = rateLabels[rate.unit][rate.per], limit = compact ? compactNumber(rate.limit) : rate.limit;
  if (rate.used !== null) return `${label} ${compact ? compactNumber(rate.used) : rate.used}/${limit}`;
  if (rate.estimated_used !== undefined) return `${label} 约 ${compact ? compactNumber(rate.estimated_used) : rate.estimated_used}/${limit}`;
  return `${label} 未知/${limit}`;
}
function capacityRetry(scope: CapacityScope, now: number, compact = false): { text: string; title: string; clock: string } | null {
  if (scope.retry_at !== null) {
    const at = Date.parse(scope.retry_at);
    if (Number.isFinite(at)) {
      const seconds = Math.max(0, Math.ceil((at - now) / 1000)), shown = compact ? compactNumber(seconds) : String(seconds);
      const text = `预计最早约 ${shown} 秒后有额度`;
      return { text, title: `${text}（按该限额范围的自然回补估计，不是这个请求的预计等待）`, clock: `${shown} 秒` };
    }
  }
  // A queue alone is not a natural-refill estimate; without Core's valid
  // retry_at there is no time to show.
  return null;
}
export interface CapacityCounts { reserve: string; limit: string }
export interface CapacityScopeView { key: string; model: string | null; label: string; modelLabel: string; concurrency: string | null; counts: CapacityCounts | null; holds: string | null; rates: string | null; waiting: number; waitingText: string; saturated: boolean; retry: string | null; retryTitle: string | null; retryClock: string | null; limitTitle: string | null; statusTitle: string | null }
function capacityScopeView(scope: CapacityScope, providerName: string, now: number, compact = false): CapacityScopeView {
  const c = scope.concurrency, count = (value: number) => compact ? compactNumber(value) : `${value}`;
  // Capacity occupancy (in_flight) is never a request count and is not shown
  // on the target card; only limits and holds remain here.
  const counts = c === null ? null : { reserve: count(c.strong_holds + c.weak_holds), limit: count(c.limit) };
  const concurrency = counts === null ? null : `保留 ${counts.reserve} / 上限 ${counts.limit}`;
  const holds = c === null ? null : `强 ${count(c.strong_holds)} · 弱 ${count(c.weak_holds)}`;
  const rates = scope.rates.length ? scope.rates.map(rate => capacityRateText(rate, compact)).join(" · ") : null;
  const retry = capacityRetry(scope, now, compact);
  // Core omits retry_at for several reasons. Only a full count pair proves the
  // queue is waiting on concurrency; other unknown causes stay unstated.
  const saturated = c !== null && c.limit > 0 && c.in_flight + c.strong_holds >= c.limit;
  const label = scope.model === null ? `服务 ${providerName}` : `服务 ${providerName} · 模型 ${sanitize(scope.model)}`, modelLabel = `模型 ${sanitize(scope.model ?? "")}`;
  // The card splits the old combined pill: configured limits stay in row 2,
  // while request-time values move beside the model name in row 1. Each
  // view's title stays with its own fragments; queue and refill titles are
  // appended once by the caller.
  const limitBody = [counts === null ? null : `上限 ${counts.limit}`, rates].filter(Boolean).join(" · ");
  const statusBody = [counts === null ? null : `保留 ${counts.reserve}`,
    holds === null ? null : holds].filter(Boolean).join(" · ");
  return { key: `${scope.provider}|${scope.model ?? ""}`, model: scope.model, label, modelLabel, concurrency, counts, holds, rates, waiting: scope.waiting, waitingText: count(scope.waiting), saturated, retry: retry?.text ?? null, retryTitle: retry?.title ?? null, retryClock: retry?.clock ?? null,
    limitTitle: limitBody ? `${label} · ${limitBody}` : null, statusTitle: statusBody ? `${label} · ${statusBody}` : null };
}
export type CapacityPartIcon = "player-play" | "player-pause" | "arrow-bar-to-up" | "box" | "hourglass" | "clock";
export interface CapacityPart { kind: string; icon: CapacityPartIcon | null; text: string; title: string }
export interface CapacityGroup { key: "service" | "model" | "queue" | "retry" | "request"; parts: CapacityPart[] }
export interface LiveRouteCapacity { short: string; title: string; groups: CapacityGroup[] }
export type LiveRouteStatus = LiveRouteCapacity;
function capacityLimitParts(scope: CapacityScopeView, model: boolean): CapacityPart[] {
  const parts: CapacityPart[] = [];
  if (scope.counts) parts.push({ kind: "cap", icon: "arrow-bar-to-up", text: scope.counts.limit, title: `${scope.label} · 上限 ${scope.counts.limit} 个并发名额` });
  else if (scope.rates) parts.push({ kind: "rates", icon: null, text: scope.rates, title: `${scope.label} · ${scope.rates}` });
  // The box marker stands before the model scope's own numbers; it stays
  // icon-only so the card keeps the compact layout, with the label in its title.
  if (parts.length && model) parts.unshift({ kind: "model", icon: "box", text: "", title: scope.modelLabel });
  return parts;
}
function capacityStatusParts(scope: CapacityScopeView, model: boolean): CapacityPart[] {
  const parts: CapacityPart[] = [];
  if (scope.counts) {
    parts.push({ kind: "reserve", icon: "player-pause", text: scope.counts.reserve, title: `${scope.label} · 保留 ${scope.counts.reserve} 个并发名额` });
  }
  if (parts.length && model) parts.unshift({ kind: "model", icon: "box", text: "", title: scope.modelLabel });
  return parts;
}
function routeCapacity(provider: CapacityScopeView | undefined, model: CapacityScopeView | undefined): LiveRouteCapacity | null {
  const scopes = [provider, model].filter((scope): scope is CapacityScopeView => scope !== undefined);
  const short: string[] = [];
  for (const scope of scopes) {
    const value = scope.counts ? `上限 ${scope.counts.limit}` : scope.rates;
    if (value) short.push(scope === model ? `模型 ${value}` : value);
  }
  if (!short.length) return null;
  const groups: CapacityGroup[] = [];
  const service = provider ? capacityLimitParts(provider, false) : [], modelParts = model ? capacityLimitParts(model, true) : [];
  if (service.length) groups.push({ key: "service", parts: service });
  if (modelParts.length) groups.push({ key: "model", parts: modelParts });
  return { short: short.join(" · "), title: scopes.map(scope => scope.limitTitle).filter((title): title is string => title !== null).join("；"), groups };
}
function routeStatus(provider: CapacityScopeView | undefined, model: CapacityScopeView | undefined, request: LiveRouteStatus): LiveRouteStatus | null {
  const scopes = [provider, model].filter((scope): scope is CapacityScopeView => scope !== undefined);
  const waiting = scopes.filter(scope => scope.waiting > 0);
  const retrying = scopes.find(scope => scope.retry !== null);
  // A configured scope still contributes its limits, holds, queue and refill;
  // the observed request count always leads the pill. Without any capacity
  // hint the caller keeps the plain request status.
  if (!scopes.some(scope => scope.counts) && !waiting.length && !retrying) return null;
  const short = [request.short];
  for (const scope of scopes) {
    if (!scope.counts) continue;
    const value = `保留 ${scope.counts.reserve}`;
    short.push(scope === model ? `模型 ${value}` : value);
  }
  if (waiting.length) short.push(`排队 ${waiting[0]!.waitingText}`);
  if (retrying) short.push(retrying.retry!);
  const groups: CapacityGroup[] = [{ key: "request", parts: request.groups[0]!.parts }];
  const service = provider ? capacityStatusParts(provider, false) : [], modelParts = model ? capacityStatusParts(model, true) : [];
  if (service.length) groups.push({ key: "service", parts: service });
  if (modelParts.length) groups.push({ key: "model", parts: modelParts });
  if (waiting.length) {
    // One queue entry per waiting scope: a scope's saturation reason stays with
    // its own count, so a model that is concurrency-full never labels the
    // provider's rate-limited waiters, and the model queue keeps its detail.
    const details = waiting.map(scope => `${scope.label} · 排队 ${scope.waitingText} 个请求${scope.saturated ? " · 等待并发位释放" : ""}`);
    groups.push({ key: "queue", parts: [{ kind: "queue", icon: "hourglass", text: waiting[0]!.waitingText, title: details.join("；") }] });
  }
  if (retrying) groups.push({ key: "retry", parts: [{ kind: "retry", icon: "clock", text: retrying.retryClock!, title: retrying.retryTitle ?? retrying.retry! }] });
  // The request title leads; each scope's hold title keeps its old labels and
  // units; queue and refill titles are appended once, in their original order.
  const titles = [request.title, ...scopes.map(scope => scope.statusTitle).filter((value): value is string => value !== null)];
  if (waiting.length) titles.push(groups.find(group => group.key === "queue")!.parts[0]!.title);
  if (retrying) titles.push(groups.find(group => group.key === "retry")!.parts[0]!.title);
  return { short: short.join(" · "), title: titles.join("；"), groups };
}
// Every target card carries a request-time status. A configured concurrency
// scope adds its holds, queue and refill hints to the observed in-flight
// requests the snapshot attributes to the target; capacity occupancy itself is
// not a request count and never stands in for it. A zero request count is idle
// only when the observed windows cover Core's authoritative in-flight total;
// otherwise zero is still unknown.
function routeRequestStatus(label: string, inflight: number | null, complete: boolean): LiveRouteStatus {
  if (inflight === null) {
    const title = `${label} · 当前请求状态未知：本地请求记录不可用`;
    return { short: "请求状态未知", title, groups: [{ key: "request", parts: [{ kind: "unknown", icon: null, text: "未知", title }] }] };
  }
  if (inflight > 0) {
    const title = complete ? `${label} · 当前 ${compactNumber(inflight)} 个在途请求` : `${label} · 已观测 ${compactNumber(inflight)} 个在途请求；快照窗口不完整，实际可能更多`;
    return { short: `在途 ${compactNumber(inflight)}`, title, groups: [{ key: "request", parts: [{ kind: "inflight", icon: "player-play", text: compactNumber(inflight), title }] }] };
  }
  if (complete) {
    const title = `${label} · 当前没有在途请求`;
    return { short: "空闲", title, groups: [{ key: "request", parts: [{ kind: "idle", icon: null, text: "空闲", title }] }] };
  }
  const title = `${label} · 当前请求状态未知：快照窗口不完整，无法确认没有在途请求`;
  return { short: "请求状态未知", title, groups: [{ key: "request", parts: [{ kind: "unknown", icon: null, text: "未知", title }] }] };
}
export type LiveHoldState = "strong" | "weak" | "unknown" | "none";
export interface LiveHold { state: LiveHoldState; text: string; title: string; expires_at: string | null }
function liveHold(row: CapacityHold | undefined, truncated: boolean, now: number): LiveHold | null {
  if (row) {
    if (Date.parse(row.expires_at) > now) {
      const strong = row.strength === "strong";
      return { state: row.strength, text: strong ? "强保留" : "弱保留", title: `${strong ? "强保留" : "弱保留"} · 到期 ${localDateTime(row.expires_at)}`, expires_at: row.expires_at };
    }
    return { state: "none", text: "无保留", title: "这个会话的保留已到期", expires_at: row.expires_at };
  }
  return truncated
    ? { state: "unknown", text: "保留未知", title: "保留列表已截断，无法确认这个会话没有保留", expires_at: null }
    : { state: "none", text: "无保留", title: "没有这个会话的保留记录", expires_at: null };
}
export function decisionText(decision: string, link: string): string {
  const text: Record<string, string> = { new_session: `新会话，走 ${sanitize(link)} 当前的目标`, same_provider: "新消息，目标没变", follow_selection: "新消息，跟随当前选择",
    turn_continuation: "这一轮还没结束，留在上一个目标", cache_expired: "这一轮还没结束，但缓存已过期，改走当前目标", forced_switch: "上一个目标已不可用，改走当前目标", follow_after_failure: "上一个目标刚才出错，改走当前目标" };
  return Object.hasOwn(text, decision) ? text[decision]! : "路由决策未知";
}
export const turnText = (r: RoutingRequest) => r.turn === "new_turn" ? "新消息" : "续请求（工具调用之后）";
const seconds = (ms: number | null) => ms === null ? "—" : `${(ms / 1000).toFixed(1)} 秒`;
export function requestResult(r: RoutingRequest, compact = false): string {
  if (r.status === "inflight") return "正在回答…（用量尚未知，不显示实时 tok/s）";
  const m = requestMetrics([r]), count = (value: number) => compact ? compactNumber(value) : `${value}`;
  const usage = m.hit === null ? "缓存用量未知" : `缓存${m.cached === 0 ? "未命中" : "命中"} ${count(m.cached)} / ${count(m.prompt)} token（${percent(m.hit)}）`;
  const duration = r.duration_ms === null ? "—" : compact ? compactSeconds(r.duration_ms) : seconds(r.duration_ms);
  const firstToken = r.ttft_ms === null ? "—" : compact ? compactSeconds(r.ttft_ms) : seconds(r.ttft_ms);
  return `${r.status === "completed" && !r.error_code ? "答完" : requestStatusText(r.status, r.error_code)} · 耗时 ${duration} · 首 token ${firstToken} · ${speedText(m.tps, compact)} · ${usage} · 回答文本 TPS（试用） ${answerFactsText(answerFacts(r), compact)}`;
}
// The request-level dispatch_at is the first actual send, so this interval
// includes admission and preparation. capacity_wait_ms stays in core.log; no
// database column records the capacity-only share.
export function dispatchWaitText(request: Pick<RoutingRequest, "started_at" | "dispatch_at">, dispatchStarted: boolean | null, compact = false): string {
  if (dispatchStarted === false) return "未派发；限额等待时长未记录";
  if (request.dispatch_at === null) return "派发前等待未知";
  const started = Date.parse(request.started_at), dispatched = Date.parse(request.dispatch_at);
  if (!Number.isFinite(started) || !Number.isFinite(dispatched) || dispatched < started) return "派发前等待未知";
  const seconds = Math.round((dispatched - started) / 1000);
  return `派发前等待 ${compact ? compactNumber(seconds) : seconds} 秒（含准备耗时，非纯限额等待）`;
}

const colors = Array.from({ length: 8 }, (_, i) => `var(--series-${i})`);
export interface LiveSession extends RoutingSession {
  key: string; route: string; shortId: string; color: string; state: string; cache: string; old: boolean; inflight: number; metrics: Metrics; requests: RoutingRequest[]; hold: LiveHold | null;
}
// complete: both retained windows are whole; observed: at least one window is truncated; unknown: no usable local records.
export type SessionCountScope = "complete" | "observed" | "unknown";
// Session and request counts never share the dot animation's display cap. null means the snapshot cannot tell.
// warmRequests counts sessions whose cache is still live but which have no
// in-flight request; that one cache entry corresponds to one upcoming request.
// A session already counted in inflightRequests is not added again.
export interface LiveCounts { inflightSessions: number | null; inflightRequests: number | null; activeSessions: number | null; warmRequests: number | null }
interface CountTally { inflightSessions: number; inflightRequests: number; activeSessions: number; warmRequests: number; warmUnknown: boolean; unrecorded: number }
export interface LiveLink { id: string; y: number; color: string; faded: boolean; leaving?: boolean; current: string | null; currentText: string; count: number; counts: LiveCounts; old: number; metrics: Metrics }
export interface LiveRoute { key: string; provider: string; model: string; name: string; wireModel: string; y: number; retired: boolean; current: boolean; faded: boolean; leaving?: boolean; status: string; credential: string; metrics: Metrics; from: string; capacity: LiveRouteCapacity | null; capacityStatus: LiveRouteStatus | null; requestStatus: LiveRouteStatus | null }
export interface Edge { key: string; link: string; route: string; provider: string; color: string; count: number; kind: string; state: "lit" | "idle"; leaving?: boolean; offset1: number; offset2: number; metrics: Metrics; unknown: number; x1: number; x2: number; y1: number; y2: number; mx: number; path: string; label: { x: number; y: number }; tooltip: string }
export interface LiveView { filter: string; allLinks: LiveLink[]; allRoutes: LiveRoute[]; links: LiveLink[]; routes: LiveRoute[]; sessions: LiveSession[]; requests: RoutingRequest[]; edges: Edge[]; fit: FitTier; height: number; routeX: number; routeWidth: number; metrics: Metrics; reroutes: number | null; errors: number | null; warnings: string[]; latest: RoutingRequest | null; sessionScope: SessionCountScope; countScope: SessionCountScope; counts: LiveCounts; unrecordedSessions: number | null; capacityScopes: CapacityScopeView[]; holdsTruncated: boolean }
// Cards are CARD_HEIGHT tall on a ROW_HEIGHT pitch; edge ports stay inside the card body.
export const ACTIVE_MS = 300000, IDLE_MS = 10000;
export const ROW_HEIGHT = 78, CARD_HEIGHT = 68, LINK_WIDTH = 210;
export type FitTier = 0 | 1 | 2 | 3 | 4 | 5;
// Thresholds depend only on the card's own width, never on measured text, so a tier cannot oscillate.
export const routeWidthFor = (canvas: number) => Math.max(48, Math.min(520, canvas - LINK_WIDTH - 110));
// A route card spends 2px of border, 24px of padding, its 20px logo column and
// an 8px gap before the rows; the model pill then adds 39px of chrome (16px
// logo, 5px gap, two 9px paddings) around its alias. 320 is the narrowest card
// that still holds a ~103px alias beside the hit and tok/s columns, 244 the
// narrowest after tok/s hides, and 164 the narrowest that holds one after both
// columns are hidden. Deployed aliases stay whole there; only a fallback ID may
// ellipsize.
export const fitTier = (routeWidth: number): FitTier => routeWidth >= 320 ? 0 : routeWidth >= 244 ? 1 : routeWidth >= 164 ? 2 : routeWidth >= 116 ? 3 : routeWidth >= 84 ? 4 : 5;
export const edgePath = (x1: number, y1: number, x2: number, y2: number) => { const mx = (x1 + x2) / 2; return `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`; };
export interface EdgeSamples { points: { x: number; y: number }[]; lengths: number[]; total: number }
export function edgeSamples(x1: number, y1: number, x2: number, y2: number): EdgeSamples {
  const mx = (x1 + x2) / 2;
  const points = Array.from({ length: 49 }, (_, i) => {
    const t = i / 48, u = 1 - t;
    return { x: u ** 3 * x1 + 3 * u * t * mx + t ** 3 * x2, y: u ** 3 * y1 + 3 * u * u * t * y1 + 3 * u * t * t * y2 + t ** 3 * y2 };
  });
  const lengths = points.slice(1).map((p, i) => Math.hypot(p.x - points[i]!.x, p.y - points[i]!.y));
  return { points, lengths, total: sum(lengths, n => n) };
}
export function pointAlong(samples: EdgeSamples, distance: number) {
  let remaining = Math.max(0, distance);
  for (let i = 0; i < samples.lengths.length; i++) {
    const length = samples.lengths[i]!;
    if (remaining <= length) { const a = samples.points[i]!, b = samples.points[i + 1]!, t = length ? remaining / length : 0; return { x: a.x + (b.x - a.x) * t, y: a.y + (b.y - a.y) * t }; }
    remaining -= length;
  }
  return samples.points.at(-1)!;
}
function countPosition(x1: number, x2: number, y1: number, y2: number) {
  const samples = edgeSamples(x1, y1, x2, y2);
  return pointAlong(samples, samples.total / 3);
}
const sortedRequests = (rows: RoutingRequest[]) => [...rows].sort((a, b) => Date.parse(b.started_at) - Date.parse(a.started_at) || cmp(b.request_id, a.request_id));
const currentPair = (s: Snapshot, id: string) => {
  const provider = s.selections.find(x => x.endpoint === id)?.current, endpoint = s.endpoints.find(x => x.id === id);
  return provider && endpoint ? pairKey(provider, endpoint.model) : null;
};
function credential(p: ProviderConfig | undefined) {
  // Optional snapshot observation only; never inspect credentials or infer availability from config.
  const value = p?.credential_state;
  return value === "unavailable" ? credentialObservation(value) : "";
}
// Each wire's latest sign of life. A session's `last_activity_at` advances when a reply completes.
function lastActivity(s: Snapshot, requests: RoutingRequest[], clock: number) {
  const seen = new Map<string, number>();
  const at = (value: string | null) => { const t = value === null ? NaN : Date.parse(value); return Number.isNaN(t) ? 0 : Math.min(t, clock); };
  const note = (endpoint: string, provider: string, model: string, time: number) => { const key = `${endpoint}|${pairKey(provider, model)}`; seen.set(key, Math.max(seen.get(key) ?? 0, time)); };
  for (const r of requests) note(r.endpoint, r.provider, r.model, r.status === "inflight" ? clock : Math.max(at(r.started_at), at(r.finished_at)));
  for (const x of s.sessions) note(x.endpoint, x.provider, x.model, x.inflight_requests > 0 ? clock : at(x.last_activity_at));
  return seen;
}
export function projectLive(s: Snapshot, o: LiveOptions): LiveView {
  const sessionScope: SessionCountScope = s.data_state !== "ready" ? "unknown" : s.truncated.sessions ? "observed" : "complete";
  const countScope: SessionCountScope = s.data_state !== "ready" ? "unknown" : s.truncated.sessions || s.truncated.requests ? "observed" : "complete";
  const countLabel = (n: number) => sessionScope === "unknown" ? "未知" : sessionScope === "observed" ? `已观测 ${compactNumber(n)}` : compactNumber(n);
  const visible = (id: string) => !o.filter || o.filter === id;
  // Disconnected, the last snapshot is frozen in time; counts and cards share that clock.
  const clock = o.connected === false ? Date.parse(s.generated_at) : o.now;
  const index = (id: string) => { const n = s.endpoints.findIndex(e => e.id === id); return n < 0 ? s.endpoints.length : n; };
  const requests = sortedRequests(s.recent_requests.map(r=>({...r,provider:r.status==='inflight'?(r.active_provider??r.provider):(r.effective_provider??r.active_provider??r.provider)}))), scopedRequests = requests.filter(r => visible(r.endpoint));
  const inflight = requests.filter(r => r.status === "inflight");
  // A session's in-flight total is its snapshot count or the known request IDs, whichever is larger, never their sum.
  const records = new Map(s.sessions.map(x => [sessionKey(x), x])), knownInflight = new Map<string, number>(), seenInflight = new Set<string>();
  const providerTtl = new Map(s.providers.map(p => [p.id, p.cache_ttl_seconds]));
  // A target's in-flight count uses the same observed window as the link
  // counts, but attributes only requests that name their active target. A null
  // active_provider means the request has not been sent anywhere yet, so it
  // stays out of every target card while the link counts still include it. A
  // session's unreported remainder is not attributed to its bound target either:
  // the binding only says where this turn would go, not where its running
  // requests already are, so that remainder may be on any target. Keeping the
  // endpoint lets a link filter show the same scope on both sides. Zero is only
  // provable when no remainder is missing and the target-attributed plus
  // undispatched known requests add up to Core's authoritative total.
  const routeInflight = new Map<string, number>();
  const routeInflightKey = (endpoint: string, pair: string) => `${endpoint}\u0000${pair}`;
  const addRouteInflight = (endpoint: string, pair: string, count: number) => {
    if (count <= 0) return;
    const key = routeInflightKey(endpoint, pair);
    routeInflight.set(key, (routeInflight.get(key) ?? 0) + count);
  };
  let undispatchedInflight = 0;
  for (const r of inflight) {
    if (seenInflight.has(r.request_id)) continue;
    seenInflight.add(r.request_id);
    const key = `${r.endpoint}|${r.session_hash}`;
    knownInflight.set(key, (knownInflight.get(key) ?? 0) + 1);
    if (r.active_provider) addRouteInflight(r.endpoint, pairKey(r.active_provider, r.model), 1);
    else undispatchedInflight++;
  }
  const inflightFor = (key: string) => Math.max(records.get(key)?.inflight_requests ?? 0, knownInflight.get(key) ?? 0);
  const targetInflightTotal = sum([...routeInflight.values()], n => n);
  // Remainder requests are observed by their session but have no target claim;
  // unlike an undispatched request, they may already be sending on some target.
  const unobservedInflight = sum([...records], ([key, record]) => Math.max(0, record.inflight_requests - (knownInflight.get(key) ?? 0)));
  const targetInflight = (pair: string) => sum([...routeInflight], ([key, count]) => {
    const split = key.indexOf("\u0000");
    return split >= 0 && key.slice(split + 1) === pair && visible(key.slice(0, split)) ? count : 0;
  });
  // Counts observe the session snapshot and any session still named by a known in-flight request.
  const observed = new Map<string, string>();
  for (const [key, record] of records) observed.set(key, record.endpoint);
  for (const r of inflight) observed.set(`${r.endpoint}|${r.session_hash}`, r.endpoint);
  const tallies = new Map<string, CountTally>();
  const tally = (endpoint: string) => { let t = tallies.get(endpoint); if (!t) { t = { inflightSessions: 0, inflightRequests: 0, activeSessions: 0, warmRequests: 0, warmUnknown: false, unrecorded: 0 }; tallies.set(endpoint, t); } return t; };
  for (const [key, endpoint] of observed) {
    const record = records.get(key), n = inflightFor(key), t = tally(endpoint);
    t.inflightRequests += n;
    if (n > 0) { t.inflightSessions++; if (!record) t.unrecorded++; }
    if (n > 0 || record !== undefined && sessionState(record, null, clock).active) t.activeSessions++;
    // Only idle warm caches add the upcoming cache-reusing request. A warm
    // session already in flight is represented by its counted in-flight
    // requests, so it is not added a second time.
    if (record && n === 0) {
      const ttl = providerTtl.get(record.provider) ?? null;
      if (ttl === null) t.warmUnknown = true;
      else if (cacheWarm(record, ttl, o.now)) t.warmRequests++;
    }
  }
  const countsOf = (t: CountTally | undefined): LiveCounts => countScope === "unknown" ? { inflightSessions: null, inflightRequests: null, activeSessions: null, warmRequests: null } : { inflightSessions: t?.inflightSessions ?? 0, inflightRequests: t?.inflightRequests ?? 0, activeSessions: t?.activeSessions ?? 0, warmRequests: t?.warmUnknown ? null : (t?.warmRequests ?? 0) };
  const total: CountTally = { inflightSessions: 0, inflightRequests: 0, activeSessions: 0, warmRequests: 0, warmUnknown: false, unrecorded: 0 };
  const configured = new Set(s.endpoints.map(e => e.id));
  for (const [endpoint, t] of tallies) if (configured.has(endpoint) && visible(endpoint)) {
    total.inflightSessions += t.inflightSessions; total.inflightRequests += t.inflightRequests; total.activeSessions += t.activeSessions; total.warmRequests += t.warmRequests; total.warmUnknown ||= t.warmUnknown; total.unrecorded += t.unrecorded;
  }
  const counts = countsOf(total), unrecordedSessions = countScope === "unknown" ? null : total.unrecorded;
  const unknownInflight = (x: RoutingSession) => Math.max(0, x.inflight_requests - (knownInflight.get(sessionKey(x)) ?? 0));
  const windowStats = (test: (r: RouteStats) => boolean) => s.data_state === "ready" ? aggregateStats(s.route_stats.filter(r => visible(r.endpoint) && test(r))) : noData();
  const capacityScopes = s.capacity?.scopes.map(scope => {
    const name = sanitize(s.providers.find(p => p.id === scope.provider)?.name || scope.provider);
    return capacityScopeView(scope, name, clock, true);
  }) ?? [];
  const capacityByKey = new Map(capacityScopes.map(scope => [scope.key, scope]));
  const holdsTruncated = s.capacity !== undefined && s.capacity.holds_total > s.capacity.holds.length;
  const holdsBySession = new Map((s.capacity?.holds ?? []).map(row => [`${row.endpoint}|${row.session_hash}`, row]));
  const active = s.sessions.filter(x => inflightFor(sessionKey(x)) > 0 || sessionState(x, null, clock).active).sort((a, b) => index(a.endpoint) - index(b.endpoint) || cmp(a.endpoint, b.endpoint) || cmp(a.session_hash, b.session_hash));
  const allSessions: LiveSession[] = active.map(x => {
    const p = s.providers.find(p => p.id === x.provider), mine = requests.filter(r => r.endpoint === x.endpoint && r.session_hash === x.session_hash);
    const state = sessionState(x, p?.cache_ttl_seconds ?? null, o.now, true), route = pairKey(x.provider, x.model), inflight = inflightFor(sessionKey(x));
    const hold = s.capacity === undefined ? null : liveHold(holdsBySession.get(`${x.endpoint}|${x.session_hash}`), holdsTruncated, clock);
    return { ...x, ...state, state: inflight > 0 ? "busy" : state.state, key: sessionKey(x), route, shortId: x.session_hash.slice(0, 6), color: colors[index(x.endpoint) % 8]!, old: route !== currentPair(s, x.endpoint), inflight, metrics: requestMetrics(mine), requests: mine, hold };
  });
  const sessions = allSessions.filter(x => visible(x.endpoint));
  const pairs = new Map<string, { provider: string; model: string; retired: boolean }>();
  for (const e of s.endpoints) for (const u of e.upstreams) pairs.set(pairKey(u.provider, u.model), pairs.get(pairKey(u.provider, u.model)) ?? { ...u, retired: false });
  const ready = s.data_state === "ready";
  // Zero in-flight is only an idle claim when the observed target distribution
  // still accounts for Core's authoritative total.
  const exactInflight = ready && unobservedInflight === 0 && targetInflightTotal + undispatchedInflight === s.status.inflight_requests;
  const activity = lastActivity(s, requests, clock), recentlyActive = (at: number) => clock - at <= ACTIVE_MS;
  const retired = [...allSessions, ...inflight, ...requests.filter(r => recentlyActive(activity.get(`${r.endpoint}|${pairKey(r.provider, r.model)}`) ?? 0))].filter(x => !pairs.has(pairKey(x.provider, x.model))).sort((a, b) => cmp(pairKey(a.provider, a.model), pairKey(b.provider, b.model)));
  for (const x of retired) pairs.set(pairKey(x.provider, x.model), { provider: x.provider, model: x.model, retired: true });
  const allRoutes: LiveRoute[] = [...pairs].map(([key, pair]) => {
    const p = s.providers.find(p => p.id === pair.provider), mine = sessions.filter(x => x.route === key), cred = credential(p);
    const recent = scopedRequests.find(r => pairKey(r.provider, r.model) === key);
    const failureAt = recent ? Date.parse(recent.finished_at ?? recent.started_at) : 0;
    const latestFailed = recent?.status === "failed" && o.now - failureAt <= 120000;
    const failure = recent?.upstream_status === 429 || recent?.error_code === "upstream_rate_limited" ? "限流"
      : recent?.upstream_status === 401 || recent?.upstream_status === 403 || recent?.error_code?.includes("auth") || recent?.error_code === "credential_unavailable" ? "认证失败" : "上游不可用";
    const current = s.endpoints.some(e => visible(e.id) && currentPair(s, e.id) === key);
    // Activity shows only as packets; the status word names the target's role or a problem.
    const status = p?.credential_state === "unavailable" ? credentialText(p.credential_state) : pair.retired ? mine.length ? "已移除，等会话迁走" : "已移除" : latestFailed ? `出错：${failure} · ${compactNumber(Math.max(0, Math.floor((o.now - failureAt) / 1000)))} 秒前` : sessionScope === "unknown" ? "会话数未知" : current ? "当前目标" : mine.length ? "上一个目标" : "候选";
    const incoming = s.endpoints.map(e => ({ id: e.id, count: mine.filter(x => x.endpoint === e.id).length })).filter(x => x.count).map(x => `${sanitize(x.id)} ${compactNumber(x.count)}`).join(" · ");
    const request = routeRequestStatus(`服务 ${sanitize(p?.name || pair.provider)} · 模型 ${sanitize(pair.model)}`, ready ? targetInflight(key) : null, exactInflight);
    const capacityStatus = routeStatus(capacityByKey.get(`${pair.provider}|`), capacityByKey.get(`${pair.provider}|${pair.model}`), request);
    const requestStatus = capacityStatus ? null : request;
    return { ...pair, key, y: 0, faded: false, current, name: sanitize(p?.name || pair.provider),
      wireModel: sanitize(p?.models.find(m => m.id === pair.model)?.upstream || requests.find(r => r.provider === pair.provider && r.model === pair.model)?.upstream_model || pair.model),
      status, credential: cred,
      metrics: windowStats(r => pairKey(r.provider, r.model) === key),
      capacity: routeCapacity(capacityByKey.get(`${pair.provider}|`), capacityByKey.get(`${pair.provider}|${pair.model}`)),
      capacityStatus, requestStatus,
      from: sessionScope === "unknown" ? `来自 （会话数未知） · 路由 ${sanitize(pair.provider)}/${sanitize(pair.model)}` : sessionScope === "observed" ? `来自当前快照：${incoming || "（无）"} · 路由 ${sanitize(pair.provider)}/${sanitize(pair.model)}` : `来自 ${incoming || "（无）"} · 路由 ${sanitize(pair.provider)}/${sanitize(pair.model)}` };
  });
  const allLinks: LiveLink[] = s.endpoints.map((e, i) => {
    const mine = allSessions.filter(x => x.endpoint === e.id), current = currentPair(s, e.id), r = allRoutes.find(r => r.key === current);
    const counts = countsOf(tallies.get(e.id));
    return { id: e.id, y: 0, faded: false, color: colors[i % 8]!, current, currentText: r ? `${r.name} · ${r.wireModel}` : "未选择目标", count: counts.activeSessions ?? mine.length, counts, old: mine.filter(x => x.old).length,
      metrics: s.data_state === "ready" ? aggregateStats(s.route_stats.filter(r => r.endpoint === e.id)) : noData(),
    };
  });
  const routeWidth = routeWidthFor(o.width), routeX = o.width - routeWidth;
  type Pending = { l: LiveLink; r: LiveRoute; at: number; mine: LiveSession[]; onRequests: RoutingRequest[]; isCurrent: boolean };
  const wires: Pending[] = [];
  for (const l of allLinks) for (const r of allRoutes) {
    if (!visible(l.id)) continue;
    const mine = sessions.filter(x => x.endpoint === l.id && x.route === r.key), isCurrent = l.current === r.key;
    const onRequests = inflight.filter(x => x.endpoint === l.id && pairKey(x.provider, x.model) === r.key);
    const at = activity.get(`${l.id}|${r.key}`) ?? 0;
    // Without local records nothing can be judged, so the configured wires all stay.
    if (ready ? !recentlyActive(at) : !mine.length && !isCurrent && !onRequests.length) continue;
    wires.push({ l, r, at, mine, onRequests, isCurrent });
  }
  const latest = (rows: number[]) => rows.reduce((n, at) => Math.max(n, at), 0);
  const showCard = (hasWire: boolean, at: number) => ready ? hasWire && recentlyActive(at) : hasWire;
  const faded = (at: number) => ready && clock - at > IDLE_MS;
  const links = allLinks.filter(l => visible(l.id)).flatMap(l => {
    const mine = wires.filter(w => w.l === l), at = latest(mine.map(w => w.at));
    return ready ? showCard(mine.length > 0, at) ? [{ ...l, faded: faded(at) }] : [] : [{ ...l, faded: false }];
  }).map((l, i) => ({ ...l, y: i * ROW_HEIGHT }));
  const routes = allRoutes.flatMap(r => {
    const mine = wires.filter(w => w.r === r), at = latest(mine.map(w => w.at));
    if (!showCard(mine.length > 0, at) && (ready || o.filter)) return [];
    // Words on a failing or unreadable card must stay legible.
    return [{ ...r, faded: faded(at) && !r.credential && !r.status.startsWith("出错") }];
  }).map((r, i) => ({ ...r, y: i * ROW_HEIGHT }));
  const edges: Edge[] = [];
  for (const { l: full, r: fullRoute, at, mine, onRequests, isCurrent } of wires) {
    const l = links.find(x => x.id === full.id), r = routes.find(x => x.key === fullRoute.key);
    if (!l || !r) continue;
    // Ports are ranks in the fixed card lists, not in the session-dependent edge set.
    const port = (rank: number) => 14 + 20 * rank / (rank + 2);
    const offset1 = port(allRoutes.indexOf(fullRoute)), offset2 = port(allLinks.indexOf(full));
    const y1 = l.y + offset1, y2 = r.y + offset2;
    const x1 = LINK_WIDTH, x2 = routeX, mx = (x1 + x2) / 2, key = `${l.id}|${r.key}`;
    const metrics = windowStats(x => x.endpoint === l.id && pairKey(x.provider, x.model) === r.key);
    // Subtract known requests across ALL routes of each session before filling its binding route.
    const unknown = Math.min(100, sum(mine, unknownInflight));
    edges.push({ key, link: l.id, route: r.key, provider: r.provider, color: l.color, count: mine.length, kind: isCurrent ? "current" : "old", state: faded(at) ? "idle" : "lit", offset1, offset2, metrics, unknown, x1, x2, y1, y2, mx,
      path: edgePath(x1, y1, x2, y2),
      label: countPosition(x1, x2, y1, y2),
      tooltip: `${sanitize(l.id)} → ${r.name}（${sanitize(r.provider)}/${sanitize(r.model)}）：${countLabel(mine.length)} 个会话 · 上游模型 ${r.wireModel} · ${metricText(metrics, true)} · 回答文本 TPS（试用） ${answerTpsText(metrics, true)}` });
  }
  const warnings: string[] = [];
  if (s.truncated.sessions) warnings.push("只显示最近 100 个会话（已截断）");
  if (s.truncated.route_stats) warnings.push("窗口统计已截断：仅统计已显示的路由，合计不完整");
  if (s.data_state !== "ready") warnings.push("本地记录不可用，窗口统计 / 请求统计未知");
  const reroute = new Set(["follow_selection", "cache_expired", "forced_switch", "follow_after_failure"]);
  return { filter: o.filter, allLinks, allRoutes, links, routes, sessions, requests, edges, fit: fitTier(routeWidth), height: Math.max(links.length, routes.length, 1) * ROW_HEIGHT,
    routeX, routeWidth, metrics: windowStats(() => true), reroutes: s.data_state === "ready" ? scopedRequests.filter(r => reroute.has(r.decision)).length : null,
    errors: s.data_state === "ready" ? scopedRequests.filter(r => r.status === "failed").length : null, warnings, latest: scopedRequests[0] ?? null, sessionScope, countScope, counts, unrecordedSessions, capacityScopes, holdsTruncated };
}
const listText = (names: string[]) => names.length < 2 ? names.join("") : `${names.slice(0, -1).join("、")} 和 ${names.at(-1)}`;
// One sentence that replaces the legend: who uses which target, and who still waits on an earlier one.
export function liveSentence(v: LiveView, compact = false): string {
  const links = v.allLinks.filter(l => !v.filter || l.id === v.filter);
  if (!links.length) return "还没有路由。";
  const name = (key: string | null) => v.allRoutes.find(r => r.key === key)?.name ?? "";
  const groups = new Map<string, string[]>();
  for (const l of links) { const target = name(l.current); groups.set(target, [...groups.get(target) ?? [], sanitize(l.id)]); }
  const using = [...groups].map(([target, ids]) => !target ? `${listText(ids)} 还没选目标` : ids.length > 1 ? `${listText(ids)} 都在用 ${target}` : `${ids[0]} 在用 ${target}`).join("，");
  const waiting = v.sessionScope === "unknown" ? [] : links.flatMap(l => {
    const old = v.sessions.filter(x => x.endpoint === l.id && x.old), targets = [...new Set(old.map(x => name(x.route)))];
    return old.length ? [`${v.sessionScope === "observed" ? "当前快照中 " : ""}${sanitize(l.id)} 有 ${compact ? compactNumber(old.length) : old.length} 个会话还留在${targets.length === 1 ? ` ${targets[0]}` : "上一个目标"}，等这一轮结束再切过去`] : [];
  });
  return `${[using, ...waiting].join("；")}。`;
}
const finalOf = (r: RoutingRequest): DotFinal | null => r.status === "inflight" ? null : r.status === "failed" || r.error_code ? "fail" : r.status === "completed" ? "ok" : "plain";
export function dotInput(s: Snapshot, v: LiveView): DotInput {
  return {
    requests: v.requests.map(r => ({ id: r.request_id, link: r.endpoint, route: pairKey(r.provider, r.model), final: finalOf(r), startedAt: Date.parse(r.started_at), session: `${r.endpoint}|${r.session_hash}` })),
    edges: v.edges.map(e => ({ key: e.key, link: e.link, route: e.route, color: e.color, unknown: e.unknown })),
    bindings: new Map(s.sessions.map(x => [sessionKey(x), pairKey(x.provider, x.model)])),
  };
}

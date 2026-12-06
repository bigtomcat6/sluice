import { captureCompatibility, authHeaders, discardBody, HttpError, readSnapshotJSON, type FetchSnapshotOptions } from "./api/client";
import { decodeCondition } from "./api/decode";
import { isAllocationMode, type AllocationMode } from "./allocation";
import type { Condition } from "./condition";
import { PROTOCOLS } from "./protocol-ids";
import { instant } from "./routing-decode";

export type Thinking = "follow" | "off" | "low" | "medium" | "high" | "max" | "on";
export type LimitUnit = "requests" | "tokens";
export type LimitWindow = "second" | "minute";
export interface RouterRate { unit: LimitUnit; per: LimitWindow; limit: number }
// Provider and model capacity declarations use the same optional shape as
// router.json version 5 and newer. An absent wire member preserves the saved value.
export interface RouterLimits { concurrency?: number; rates?: RouterRate[] }
export interface FirstTokenTimeout { enabled: boolean; seconds: number; large_request_tokens: number }
export type LinkFirstTokenTimeout = { mode: "inherit" } | { mode: "custom"; seconds: number } | { mode: "off" }
export interface ImageFallback { mode: "error" | "note" | "describe"; describer?: { provider: string; model: string } }
export interface Billing { kind: "auto" | "metered" | "subscription"; price_multiplier?: number }
export interface Pricing { cny_per_usd: number }
export interface Price { input: number; output: number; cache_read?: number; cache_write?: number }
// One provider endpoint plus one local model key owns this capacity
// declaration. Numeric limits and capability flags stay independent; a missing
// spec is the read-only legacy projection of the global model, never a guess.
export type SpecMode = "min" | "max";
// Capability overrides use one tri-state shape. An absent member is inherited
// or unknown, and an absent whole object preserves the saved value; a provided
// object replaces every capability at once.
export interface CapabilityValues { tools?: boolean | null; images?: boolean | null; reasoning?: boolean | null }
// `images` and `reasoning` are nullable tri-state members: null/absent means
// inherit. An omitted `tools` field in an existing spec keeps its legacy
// explicit-false answer. An omitted `images` field follows the refreshed
// upstream model list, never a fixed false.
// `input_limit` is an optional provider-declared maximum input; it is a
// different quantity from `context_limit`, so absence stays absence (never
// inferred from the context) and it may equal but never exceed the context.
export interface RouterInstanceSpec { context_limit: number; output_limit: number; input_limit?: number; tools?: boolean; images?: boolean | null; reasoning?: boolean | null }
export interface ConfigProviderModel { model: string; upstream?: string; limits?: RouterLimits; spec?: RouterInstanceSpec; declared_capabilities?: CapabilityValues; responses_only?: boolean; thinking_levels?: Thinking[] }
export const MAX_LIMIT_RATES = 4, MAX_LIMIT_CONCURRENCY = 1024, MAX_REQUEST_RATE = 1_000_000, MAX_TOKEN_RATE = 1_000_000_000;
export const MAX_INSTANCE_LIMIT = Number.MAX_SAFE_INTEGER;
// AMD's local daily pts cap is only a display preference for the quota window.
// The wire treats an explicit 0 as the clear spelling; a saved value stays
// 1..1,000,000.
export const MAX_AMD_DAILY_PTS = 1_000_000;
export const DEFAULT_MAX_CONCURRENT_REQUESTS = 32, MAX_CONCURRENT_REQUESTS = 128;
export { PROTOCOLS };
export type Protocol = (typeof PROTOCOLS)[number];
export type ProtocolFamily = "conversation" | "decision";
export const PROTOCOL_META: Record<Protocol, { label: string; base: string; path: string; family: ProtocolFamily; streaming: boolean }> = {
  "openai-chat": { label: "OpenAI Chat", base: "https://api.openai.com/v1", path: "/chat/completions", family: "conversation", streaming: true },
  "openai-responses": { label: "OpenAI Responses", base: "https://api.openai.com/v1", path: "/responses", family: "conversation", streaming: true },
  "anthropic-messages": { label: "Anthropic Messages", base: "https://api.anthropic.com", path: "/v1/messages", family: "conversation", streaming: true },
  gemini: { label: "Gemini", base: "https://generativelanguage.googleapis.com/v1beta", path: "/models/{wire}:generateContent", family: "conversation", streaming: true },
  ollama: { label: "Ollama", base: "http://127.0.0.1:11434", path: "/api/chat", family: "conversation", streaming: true },
  "system-one": { label: "System One", base: "https://api.typesafe.ai/v1", path: "/systemone", family: "decision", streaming: false },
  "openai-decisions": { label: "OpenAI Decisions", base: "https://api.openai.com/v1", path: "/decisions", family: "decision", streaming: false },
  "gemini-decisions": { label: "Gemini Decisions", base: "https://generativelanguage.googleapis.com/v1beta", path: "/decisions", family: "decision", streaming: false },
  "openrouter-decisions": { label: "OpenRouter Decisions", base: "https://openrouter.ai/api", path: "/alpha/decisions", family: "decision", streaming: false },
};
export const isProtocol = (v: unknown): v is Protocol => typeof v === "string" && PROTOCOLS.includes(v as Protocol);
// Core's optional additive declaration lists extra wires on the same custom
// account. They are always conversation protocols; the primary may not repeat.
export const CONVERSATION_PROTOCOLS = ["openai-chat", "openai-responses", "anthropic-messages", "gemini", "ollama"] as const;
export type ConversationProtocol = (typeof CONVERSATION_PROTOCOLS)[number];
export const isConversationProtocol = (v: unknown): v is ConversationProtocol => typeof v === "string" && (CONVERSATION_PROTOCOLS as readonly string[]).includes(v);
// clear_price is PUT-only UI intent: it explicitly restores catalog pricing.
// GET never emits it; omitting price without this flag preserves the saved one.
export interface ConfigModel { id: string; name?: string; context_limit: number; output_limit: number; thinking?: Exclude<Thinking, "follow">; thinking_levels?: Thinking[]; thinking_known?: boolean; capabilities?: CapabilityValues; price?: Price; clear_price?: true }
export interface SavedAuth { type: "api" | "opencode" | "env"; ref?: string; env?: string; has_key: boolean; key_hint: string }
export type Credential = { type: "api"; key: string } | { type: "opencode"; ref: string } | { type: "env"; env: string };
export type ThinkingStyle = "deepseek" | "chat_template_kwargs";
export interface ConfigProvider { protocol: Protocol; id: string; name?: string; preset: string | null; base_url?: string; cache_ttl_seconds: number; auth: SavedAuth; models: ConfigProviderModel[]; additional_protocols?: ConversationProtocol[]; limits?: RouterLimits; openrouter_quantizations?: string[]; thinking_style?: ThinkingStyle; amd_daily_pts_limit?: number; first_token_timeout_exempt?: boolean; upstream_stream?: "follow" | "whole"; system_one_upstream_format?: "cloudflare-workers-ai"; billing?: Billing }
// One entry of a route list, a failover member or a rule branch: one concrete
// instance {provider, model} or one group reference. The legacy provider-only
// form is only valid in an un-converted legacy route or group.
export type Card = { provider: string; model?: string; weight?: number } | { group: string };
export interface Schedule { id: string; name: string; timezone: string; when: Condition }
export interface PolicyRule { id: string; if: string; then: Card }
// spec_mode absent is the un-converted legacy group; min/max select instance
// aggregation over real leaves. An allocation group keeps its scheduler `mode`
// independently: with spec_mode it is an instance allocation group whose
// members are only direct {provider,model} instances; without it the legacy
// allocation group keeps provider-only/group cards.
export type PolicyGroup =
  | { id: string; name: string; kind: "failover"; spec_mode?: SpecMode; members: Card[] }
  | { id: string; name: string; kind: "rules"; spec_mode?: SpecMode; rules: PolicyRule[]; else: Card }
  | { id: string; name: string; kind: "allocation"; mode: AllocationMode; spec_mode?: SpecMode; members: Card[] };
export interface ConversionReport {
  from_version: number; converted_at: string;
  dropped_members: Record<string, string[]>; unused_failover: Record<string, string[]>;
  merged_schedules: Record<string, { group: string; rule: string }[]>;
  routes: Record<string, { route: Card[]; attempts: number }>;
}
export interface ConfigLink { id: string; models: string[]; model: string; spec_mode?: SpecMode; route: Card[]; attempts: number; thinking?: Record<string, Thinking>; body_keys?: string[]; first_token_timeout?: LinkFirstTokenTimeout }
export interface ConfigPreset { id: string; name: string; base_url: string; verified: boolean; models: (ConfigModel & { upstream: string })[] }
// conversionText is the report exactly as decoded, used only as a local "already read" key.
// Optional on the wire: GET returns the effective switch (absent means off on an
// older Core), and PUT omits it to keep the saved value or sends false to close.
export interface ConfigDocument { router_version: 6 | 7; revision: string; models: ConfigModel[]; providers: ConfigProvider[]; links: ConfigLink[]; schedules: Schedule[]; groups: PolicyGroup[]; presets: ConfigPreset[]; max_concurrent_requests: number; upstream_account_exclusive?: boolean; first_token_timeout?: FirstTokenTimeout; failover_patience_seconds?: number; image_fallback?: ImageFallback; pricing?: Pricing; conversion?: ConversionReport; conversionText?: string }
export interface ConfigPut { router_version: 6 | 7; base_revision: string; models: ConfigModel[]; providers: (Omit<ConfigProvider, "auth"> & { auth: Credential | { type: "keep" } })[]; links: Omit<ConfigLink, "body_keys">[]; schedules: Schedule[]; groups: PolicyGroup[]; max_concurrent_requests: number; upstream_account_exclusive?: boolean; first_token_timeout?: FirstTokenTimeout; failover_patience_seconds?: number; image_fallback?: ImageFallback; pricing?: Pricing }
export interface ConfigReceipt { revision: string; warnings: string[]; selections: Record<string, { provider: string | null; generation: string | null; changed: boolean }> }
export const MAX_ROUTE = 16, MAX_MEMBERS = 16, MAX_RULES = 32, MAX_GROUPS = 64, MAX_SCHEDULES = 64, MAX_DEPTH = 4, DEFAULT_ATTEMPTS = 2;
export const validID = (id: string) => /^[a-z0-9][a-z0-9._-]{0,63}$/.test(id);
export const validLinkID = (id: string) => /^[a-z][a-z0-9_-]{0,31}$/.test(id);
export const validTimezone = (zone: string) => !!zone && zone !== "Local" && zone.length <= 128 && /^[A-Za-z0-9_+\-]+(?:\/[A-Za-z0-9_+\-]+)*$/.test(zone);
const bytes = (text: string) => new TextEncoder().encode(text).length;
const textOK = (s: unknown, max = 256): s is string => typeof s === "string" && bytes(s) > 0 && bytes(s) <= max && !/[\u0000-\u001f\u007f-\u009f\ud800-\udfff]/u.test(s);
// Core stores and re-emits group/schedule display names verbatim, including "".
const displayNameOK = (s: unknown): s is string => s === "" || textOK(s);
const integer = (n: unknown, min = 1, max = Number.MAX_SAFE_INTEGER): n is number => typeof n === "number" && Number.isSafeInteger(n) && n >= min && n <= max;
const fail = (): never => { throw new Error("配置数据无效"); };
// A route send budget is a numeric 1-4 or the explicit -1 unlimited sentinel.
// Zero is never a policy value.
const attemptBudget = (v: unknown): number => v === -1 ? -1 : num(v, 1, 4);
function obj(v: unknown, required: string[], optional: string[] = []): Record<string, unknown> {
  if (!v || typeof v !== "object" || Array.isArray(v)) return fail();
  const r = v as Record<string, unknown>;
  if (required.some(k => !Object.hasOwn(r, k)) || Object.keys(r).some(k => !required.includes(k) && !optional.includes(k))) return fail();
  return r;
}
function str(v: unknown, max = 4096): string { return textOK(v, max) ? v : fail(); }
const displayName = (v: unknown): string => displayNameOK(v) ? v : fail();
function arr<T>(v: unknown, decode: (v: unknown) => T, max = 4096): T[] { if (!Array.isArray(v) || v.length > max) return fail(); return v.map(decode); }
function num(v: unknown, min = 1, max = Number.MAX_SAFE_INTEGER): number { return integer(v, min, max) ? v : fail(); }
// One strict capacity object. GET rejects an object that normalizes to no
// limits; a draft may keep the empty spelling so a save can explicitly clear
// the saved scope with {}.
const numberIn = (v: unknown, min: number, max: number): number => typeof v === "number" && Number.isFinite(v) && v >= min && v <= max ? v : fail();
function firstTokenTimeoutValue(v: unknown): FirstTokenTimeout {
  const r = obj(v, ["enabled", "seconds", "large_request_tokens"]);
  if (typeof r.enabled !== "boolean") return fail();
  return { enabled: r.enabled, seconds: num(r.seconds, 5, 600), large_request_tokens: num(r.large_request_tokens, 1000, 10000000) };
}
function linkTimeoutValue(v: unknown): LinkFirstTokenTimeout {
  const r = obj(v, ["mode"], ["seconds"]);
  if (r.mode === "inherit") return { mode: "inherit" };
  if (r.mode === "off") return { mode: "off" };
  if (r.mode !== "custom") return fail();
  return { mode: "custom", seconds: num(r.seconds, 5, 600) };
}
function imageFallbackValue(v: unknown): ImageFallback {
  const r = obj(v, ["mode"], ["describer"]);
  if (r.mode !== "error" && r.mode !== "note" && r.mode !== "describe") return fail();
  if (r.describer === undefined) return { mode: r.mode };
  const d = obj(r.describer, ["provider", "model"]);
  return { mode: r.mode, describer: { provider: id(d.provider), model: id(d.model) } };
}
function billingValue(v: unknown): Billing {
  const r = obj(v, ["kind"], ["price_multiplier"]);
  if (r.kind !== "auto" && r.kind !== "metered" && r.kind !== "subscription") return fail();
  return { kind: r.kind, ...(r.price_multiplier === undefined ? {} : { price_multiplier: numberIn(r.price_multiplier, 0.01, 10) }) };
}
function priceValue(v: unknown): Price {
  const r = obj(v, ["input", "output"], ["cache_read", "cache_write"]);
  return { input: numberIn(r.input, 0, 10000), output: numberIn(r.output, 0, 10000), ...(r.cache_read === undefined ? {} : { cache_read: numberIn(r.cache_read, 0, 10000) }), ...(r.cache_write === undefined ? {} : { cache_write: numberIn(r.cache_write, 0, 10000) }) };
}
function pricingValue(v: unknown): Pricing { const r = obj(v, ["cny_per_usd"]); return { cny_per_usd: numberIn(r.cny_per_usd, 0.1, 100) }; }
function limitsValue(v: unknown, allowEmpty: boolean): RouterLimits {
  const r = obj(v, [], ["concurrency", "rates"]);
  const concurrency = r.concurrency === undefined ? undefined : num(r.concurrency, 1, MAX_LIMIT_CONCURRENCY);
  let rates: RouterRate[] | undefined;
  if (r.rates !== undefined) {
    rates = arr(r.rates, value => {
      const rate = obj(value, ["unit", "per", "limit"]);
      const unit = rate.unit;
      if (unit !== "requests" && unit !== "tokens") return fail();
      const per = rate.per;
      if (per !== "second" && per !== "minute") return fail();
      return { unit, per, limit: num(rate.limit, 1, unit === "requests" ? MAX_REQUEST_RATE : MAX_TOKEN_RATE) };
    }, MAX_LIMIT_RATES);
    if (new Set(rates.map(rate => `${rate.unit}\0${rate.per}`)).size !== rates.length) return fail();
    if (!rates.length) rates = undefined;
  }
  if (concurrency === undefined && rates === undefined && !allowEmpty) return fail();
  return { ...(concurrency === undefined ? {} : { concurrency }), ...(rates === undefined ? {} : { rates }) };
}
function putLimits(limits: RouterLimits | undefined): RouterLimits { return limits === undefined ? {} : limitsValue(limits, true); }
const isSpecMode = (v: unknown): v is SpecMode => v === "min" || v === "max";
const CAPABILITY_KEYS = ["tools", "images", "reasoning"] as const;
// One strict capability object: only the three known flags, each boolean or
// null (inherited/unknown). An absent member is inherited; an absent object is
// the older Core and stays omitted on save.
function capabilityValue(v: unknown): CapabilityValues {
  const r = obj(v, [], [...CAPABILITY_KEYS]);
  if (CAPABILITY_KEYS.some(k => r[k] !== undefined && r[k] !== null && typeof r[k] !== "boolean")) return fail();
  return { ...(r.tools === undefined ? {} : { tools: r.tools as boolean | null }), ...(r.images === undefined ? {} : { images: r.images as boolean | null }), ...(r.reasoning === undefined ? {} : { reasoning: r.reasoning as boolean | null }) };
}
// One strict instance spec. Missing context/output, unknown fields, non-boolean
// tools, a non-boolean/non-null images/reasoning and an output larger than the
// context are invalid; numbers stay in the Go/JS shared safe integer range. An
// absent input limit stays absent; a present one may equal but never exceed the
// context, because it is a separate provider-declared quantity.
function specValue(v: unknown): RouterInstanceSpec {
  const r = obj(v, ["context_limit", "output_limit"], ["input_limit", "tools", "images", "reasoning"]);
  const context = num(r.context_limit, 1, MAX_INSTANCE_LIMIT), output = num(r.output_limit, 1, MAX_INSTANCE_LIMIT);
  const input = r.input_limit === undefined ? undefined : num(r.input_limit, 1, MAX_INSTANCE_LIMIT);
  if (output > context || input !== undefined && input > context || r.tools !== undefined && typeof r.tools !== "boolean" || r.images !== undefined && r.images !== null && typeof r.images !== "boolean" || r.reasoning !== undefined && r.reasoning !== null && typeof r.reasoning !== "boolean") return fail();
  return { context_limit: context, output_limit: output, ...(input === undefined ? {} : { input_limit: input }), ...(r.tools === undefined ? {} : { tools: r.tools }), ...(r.images === undefined ? {} : { images: r.images as boolean | null }), ...(r.reasoning === undefined ? {} : { reasoning: r.reasoning as boolean | null }) };
}
// Absence means legacy; the string "legacy" is never an accepted wire value.
function specModeValue(v: unknown): SpecMode | undefined { return v === undefined ? undefined : isSpecMode(v) ? v : fail(); }
function id(v: unknown): string { return typeof v === "string" && validID(v) ? v : fail(); }
// Go encodes a nil map as null; both mean "nothing recorded".
function map<T>(v: unknown, decode: (v: unknown) => T): Record<string, T> {
  if (v === null) return {};
  if (!v || typeof v !== "object" || Array.isArray(v) || Object.keys(v).length > 4096) return fail();
  return Object.fromEntries(Object.entries(v).map(([key, value]) => [str(key, 64), decode(value)]));
}
export const isThinking = (v: unknown): v is Thinking => typeof v === "string" && ["follow", "off", "low", "medium", "high", "max", "on"].includes(v);
const isThinkingStyle = (v: unknown): v is ThinkingStyle => typeof v === "string" && ["deepseek", "chat_template_kwargs"].includes(v);
export const cardKey = (c: Card) => "provider" in c ? `provider:${c.provider}${c.model === undefined ? "" : `\0${c.model}`}` : `group:${c.group}`;
// cardKey spelling without the NUL separator, safe for a DOM attribute. The
// provider/model pair stays distinct even when one provider serves two models.
export const cardRowKey = (c: Card) => "provider" in c ? `provider:${c.provider}${c.model === undefined ? "" : `/${c.model}`}` : `group:${c.group}`;
// Compact display key used by destination rows and the preview strip: the
// legacy provider id stays unchanged, an instance adds "/model".
export const listRowKey = (c: Card) => "provider" in c ? c.model === undefined ? c.provider : `${c.provider}/${c.model}` : c.group;
// Allocation nodes keep their explicit mode and ordered direct members; every
// graph walk reads those members without flattening the group itself.
export const groupCards = (g: PolicyGroup): Card[] => g.kind === "rules" ? [...g.rules.map(r => r.then), g.else] : g.members;
// The instance plane is a property of failover/rules groups, instance
// allocation groups and route lists. An allocation group's `mode` remains its
// scheduler mode; a separate spec_mode opts it into the instance plane.
export const specModeOf = (g: PolicyGroup): SpecMode | undefined => "spec_mode" in g ? g.spec_mode : undefined;
export function decodeCard(v: unknown): Card {
  const r = v && typeof v === "object" && !Array.isArray(v) && Object.hasOwn(v, "group") ? obj(v, ["group"]) : obj(v, ["provider"], ["model", "weight"]);
  if (Object.hasOwn(r, "group")) return { group: id(r.group) };
  return { provider: id(r.provider), ...(r.model === undefined ? {} : { model: id(r.model) }), ...(r.weight === undefined ? {} : { weight: num(r.weight, 1, 100) }) };
}
function cards(v: unknown, min: number, max: number): Card[] {
  const list = arr(v, decodeCard, max);
  if (list.length < min || new Set(list.map(cardKey)).size !== list.length) return fail();
  return list;
}
export function decodeSchedule(v: unknown): Schedule {
  const r = obj(v, ["id", "name", "timezone", "when"]);
  const timezone = str(r.timezone, 128);
  if (!validTimezone(timezone)) return fail();
  let when: Condition;
  try { when = decodeCondition(r.when); } catch { return fail(); }
  return { id: id(r.id), name: displayName(r.name), timezone, when };
}
export function decodeGroup(v: unknown): PolicyGroup {
  const kind = v && typeof v === "object" ? (v as Record<string, unknown>).kind : undefined;
  if (kind === "failover") {
    const r = obj(v, ["id", "name", "kind", "members"], ["spec_mode"]), spec_mode = specModeValue(r.spec_mode);
    return { id: id(r.id), name: displayName(r.name), kind, ...(spec_mode === undefined ? {} : { spec_mode }), members: cards(r.members, 1, MAX_MEMBERS) };
  }
  if (kind === "allocation") {
    // The scheduler mode is explicit. spec_mode is the separate instance-
    // allocation opt-in; its members are only direct provider/model cards.
    const r = obj(v, ["id", "name", "kind", "mode", "members"], ["spec_mode"]);
    if (!isAllocationMode(r.mode)) return fail();
    const spec_mode = specModeValue(r.spec_mode), members = cards(r.members, 1, MAX_MEMBERS);
    if (spec_mode !== undefined && members.some(c => !("provider" in c) || c.model === undefined)) return fail();
    return { id: id(r.id), name: displayName(r.name), kind, mode: r.mode, ...(spec_mode === undefined ? {} : { spec_mode }), members };
  }
  if (kind !== "rules") return fail();
  const r = obj(v, ["id", "name", "kind", "else"], ["rules", "spec_mode"]), spec_mode = specModeValue(r.spec_mode);
  const rules = r.rules === undefined ? [] : arr(r.rules, x => { const rule = obj(x, ["id", "if", "then"]); return { id: id(rule.id), if: id(rule.if), then: decodeCard(rule.then) }; }, MAX_RULES);
  const otherwise = decodeCard(r.else);
  if (new Set(rules.map(x => x.id)).size !== rules.length || new Set([...rules.map(x => cardKey(x.then)), cardKey(otherwise)]).size !== rules.length + 1) return fail();
  return { id: id(r.id), name: displayName(r.name), kind, ...(spec_mode === undefined ? {} : { spec_mode }), rules, else: otherwise };
}
function decodeConversion(v: unknown): ConversionReport {
  const r = obj(v, ["from_version", "converted_at", "dropped_members", "unused_failover", "merged_schedules", "routes"]);
  const ids = (x: unknown) => arr(x, id, 64);
  return {
    from_version: num(r.from_version, 1, 4), converted_at: instant(r.converted_at),
    dropped_members: map(r.dropped_members, ids), unused_failover: map(r.unused_failover, ids),
    merged_schedules: map(r.merged_schedules, x => arr(x, o => { const origin = obj(o, ["group", "rule"]); return { group: id(origin.group), rule: id(origin.rule) }; }, 128)),
    routes: map(r.routes, x => { const route = obj(x, ["route", "attempts"]); return { route: route.route === null ? [] : cards(route.route, 0, MAX_ROUTE), attempts: num(route.attempts, 1, 4) }; }),
  };
}
function modelFields(r: Record<string, unknown>): ConfigModel {
  return { id: str(r.id, 64), ...(r.name === undefined ? {} : { name: str(r.name, 256) }), context_limit: num(r.context_limit), output_limit: num(r.output_limit), ...(r.thinking === undefined ? {} : isThinking(r.thinking) && r.thinking !== "follow" ? { thinking: r.thinking } : fail()), ...(r.capabilities === undefined ? {} : { capabilities: capabilityValue(r.capabilities) }), ...(r.price === undefined ? {} : { price: priceValue(r.price) }) };
}
function thinkingLevels(v: unknown): Thinking[] {
  const levels = arr(v, v => isThinking(v) ? v : fail());
  if (levels[0] !== "follow" || new Set(levels).size !== levels.length) return fail();
  return levels;
}
function model(v: unknown): ConfigModel {
  const r = obj(v, ["id", "context_limit", "output_limit", "thinking_levels", "thinking_known"], ["name", "thinking", "capabilities", "price"]);
  const levels = thinkingLevels(r.thinking_levels);
  if (typeof r.thinking_known !== "boolean") return fail();
  return { ...modelFields(r), thinking_levels: levels, thinking_known: r.thinking_known };
}
function auth(v: unknown): SavedAuth {
  const r = obj(v, ["type", "has_key", "key_hint"], ["ref", "env"]);
  if (typeof r.type !== "string" || !["api", "opencode", "env"].includes(r.type) || typeof r.has_key !== "boolean" || typeof r.key_hint !== "string" || [...r.key_hint].length > 4 || /[\u0000-\u001f\u007f-\u009f]/.test(r.key_hint)) return fail();
  if ((r.type !== "opencode" && r.ref !== undefined) || (r.type !== "env" && r.env !== undefined)) return fail();
  if (r.type === "opencode" && (!textOK(r.ref) || /[{}]/.test(r.ref))) return fail();
  if (r.type === "env" && (typeof r.env !== "string" || !/^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(r.env))) return fail();
  return { type: r.type as SavedAuth["type"], has_key: r.has_key, key_hint: r.key_hint, ...(r.ref === undefined ? {} : { ref: str(r.ref) }), ...(r.env === undefined ? {} : { env: str(r.env) }) };
}
const LEGACY_LINK_KEYS = ["failover", "target_group", "providers"];
// Exact Core wire rule for the optional additive declaration: at most four
// distinct conversation wires besides a conversation primary, never a preset
// provider. An empty array is valid on the wire and round-trips as the clear
// spelling; GET normally omits it.
function validAdditionalProtocols(list: readonly unknown[], protocol: Protocol, preset: string | null): boolean {
  return list.length <= 4 && preset === null && isConversationProtocol(protocol) &&
    list.every(isConversationProtocol) && new Set([protocol, ...list]).size === list.length + 1;
}
function additionalProtocolsValue(v: unknown, protocol: Protocol, preset: string | null): ConversationProtocol[] {
  const list = arr(v, item => isConversationProtocol(item) ? item : fail(), 4);
  if (!validAdditionalProtocols(list, protocol, preset)) return fail();
  return list;
}
// A pre-v5 document (target groups, per-route failover, legacy provider lists)
// means this Core is older than the GUI; never reinterpret it.
function legacyShape(r: Record<string, unknown>): boolean {
  return !Object.hasOwn(r, "router_version") || Object.hasOwn(r, "target_groups") || !Object.hasOwn(r, "schedules") || !Object.hasOwn(r, "groups") ||
    Array.isArray(r.links) && r.links.some(l => !!l && typeof l === "object" && LEGACY_LINK_KEYS.some(k => Object.hasOwn(l, k)));
}
export function decodeConfig(raw: unknown): ConfigDocument {
  if (raw && typeof raw === "object" && !Array.isArray(raw) && legacyShape(raw as Record<string, unknown>)) throw new ConfigUpgradeRequiredError();
  const r = obj(raw, ["router_version", "revision", "models", "providers", "links", "schedules", "groups", "presets", "max_concurrent_requests"], ["conversion", "upstream_account_exclusive", "first_token_timeout", "failover_patience_seconds", "image_fallback", "pricing"]);
  if (r.router_version !== 6 && r.router_version !== 7 || typeof r.revision !== "string" || !/^[a-f0-9]{64}$/.test(r.revision) || bytes(JSON.stringify(raw)) > 512 * 1024) return fail();
  // The exclusive-account switch defaults off; an absent field is an older Core
  // and stays omitted on save so this GUI cannot invent the new setting.
  if (r.upstream_account_exclusive !== undefined && typeof r.upstream_account_exclusive !== "boolean") return fail();
  const doc: ConfigDocument = {
    router_version: r.router_version, revision: r.revision, max_concurrent_requests: num(r.max_concurrent_requests, 1, MAX_CONCURRENT_REQUESTS),
    ...(r.upstream_account_exclusive === undefined ? {} : { upstream_account_exclusive: r.upstream_account_exclusive as boolean }),
    ...(r.first_token_timeout === undefined ? {} : { first_token_timeout: firstTokenTimeoutValue(r.first_token_timeout) }),
    ...(r.failover_patience_seconds === undefined ? {} : { failover_patience_seconds: num(r.failover_patience_seconds, 0, 240) }),
    ...(r.image_fallback === undefined ? {} : { image_fallback: imageFallbackValue(r.image_fallback) }),
    ...(r.pricing === undefined ? {} : { pricing: pricingValue(r.pricing) }), models: arr(r.models, model),
    providers: arr(r.providers, v => {
      if (!v || typeof v !== "object" || Array.isArray(v)) return fail();
      if (!Object.hasOwn(v, "protocol")) throw new ConfigUpgradeRequiredError();
      const p = obj(v, ["protocol", "id", "preset", "cache_ttl_seconds", "auth", "models"], ["name", "base_url", "additional_protocols", "limits", "openrouter_quantizations", "thinking_style", "amd_daily_pts_limit", "first_token_timeout_exempt", "upstream_stream", "system_one_upstream_format", "billing"]);
      if (!isProtocol(p.protocol) || p.thinking_style !== undefined && !isThinkingStyle(p.thinking_style)) return fail();
      const preset = p.preset === null ? null : str(p.preset, 64);
      return { protocol: p.protocol, id: str(p.id, 64), ...(p.name === undefined ? {} : { name: str(p.name, 256) }), preset,
        ...(p.base_url === undefined ? {} : { base_url: str(p.base_url) }), cache_ttl_seconds: num(p.cache_ttl_seconds, 0, 86400), auth: auth(p.auth),
        ...(p.additional_protocols === undefined ? {} : { additional_protocols: additionalProtocolsValue(p.additional_protocols, p.protocol, preset) }),
        // Only a real local cap is a saved value; explicit 0 exists solely as
        // the draft/PUT clear spelling and must never come back from GET.
        ...(p.amd_daily_pts_limit === undefined ? {} : { amd_daily_pts_limit: num(p.amd_daily_pts_limit, 1, MAX_AMD_DAILY_PTS) }),
        ...(p.limits === undefined ? {} : { limits: limitsValue(p.limits, false) }),
        models: arr(p.models, v => {
          const m = obj(v, ["model"], ["upstream", "limits", "spec", "declared_capabilities", "responses_only", "thinking_levels"]);
          if (m.responses_only !== undefined && typeof m.responses_only !== "boolean") return fail();
          return { model: str(m.model, 64), ...(m.upstream === undefined ? {} : { upstream: str(m.upstream) }), ...(m.limits === undefined ? {} : { limits: limitsValue(m.limits, false) }), ...(m.spec === undefined ? {} : { spec: specValue(m.spec) }), ...(m.declared_capabilities === undefined ? {} : { declared_capabilities: capabilityValue(m.declared_capabilities) }), ...(m.responses_only === true ? { responses_only: true } : {}), ...(m.thinking_levels === undefined ? {} : { thinking_levels: thinkingLevels(m.thinking_levels) }) };
        }),
        ...(p.openrouter_quantizations === undefined ? {} : { openrouter_quantizations: arr(p.openrouter_quantizations, v => str(v, 64)) }),
        ...(p.thinking_style === undefined ? {} : { thinking_style: p.thinking_style as ThinkingStyle }),
        ...(p.first_token_timeout_exempt === undefined ? {} : typeof p.first_token_timeout_exempt === "boolean" ? { first_token_timeout_exempt: p.first_token_timeout_exempt } : fail()),
        ...(p.upstream_stream === undefined ? {} : p.upstream_stream === "follow" || p.upstream_stream === "whole" ? { upstream_stream: p.upstream_stream } : fail()),
        ...(p.system_one_upstream_format === undefined ? {} : p.protocol === "system-one" && p.system_one_upstream_format === "cloudflare-workers-ai" ? { system_one_upstream_format: p.system_one_upstream_format } : fail()),
        ...(p.billing === undefined ? {} : { billing: billingValue(p.billing) }) };
    }),
    links: arr(r.links, v => {
      const l = obj(v, ["id", "models", "model"], ["spec_mode", "route", "attempts", "body", "thinking", "first_token_timeout"]);
      if (l.body !== undefined && (!l.body || typeof l.body !== "object" || Array.isArray(l.body))) return fail();
      const spec_mode = specModeValue(l.spec_mode);
      // Body has no editor: leave its exact JSON numbers/keys owned by Core.
      let thinking: Record<string, Thinking> | undefined;
      if (l.thinking !== undefined) {
        if (!l.thinking || typeof l.thinking !== "object" || Array.isArray(l.thinking)) return fail();
        thinking = Object.fromEntries(Object.entries(l.thinking).map(([id, level]) => validID(id) && isThinking(level) ? [id, level] : fail()));
      }
      // Core omits an empty route list.
      return { id: str(l.id, 32), models: arr(l.models, v => str(v, 64)), model: str(l.model, 64), ...(spec_mode === undefined ? {} : { spec_mode }),
        route: l.route === undefined ? [] : cards(l.route, 0, MAX_ROUTE), attempts: l.attempts === undefined ? DEFAULT_ATTEMPTS : attemptBudget(l.attempts),
        ...(thinking === undefined ? {} : { thinking }), ...(l.body === undefined ? {} : { body_keys: Object.keys(l.body as object) }), ...(l.first_token_timeout === undefined ? {} : { first_token_timeout: linkTimeoutValue(l.first_token_timeout) }) };
    }),
    schedules: arr(r.schedules, decodeSchedule, MAX_SCHEDULES),
    groups: arr(r.groups, decodeGroup, MAX_GROUPS),
    presets: arr(r.presets, v => {
      const p = obj(v, ["id", "name", "base_url", "verified", "models"]); if (typeof p.verified !== "boolean") return fail();
      return { id: str(p.id, 64), name: str(p.name, 256), base_url: str(p.base_url), verified: p.verified, models: arr(p.models, v => {
        const m = obj(v, ["id", "upstream", "context_limit", "output_limit"]); return { ...modelFields(m), upstream: str(m.upstream) };
      }) };
    }),
  };
  if (r.conversion !== undefined) { doc.conversion = decodeConversion(r.conversion); doc.conversionText = JSON.stringify(r.conversion); }
  // A v6 document is the legacy-only plane. Accepting instance fields there
  // would let an unrelated edit silently upgrade it; the writer gate rejects
  // that shape too.
  if (doc.router_version === 6 && usesInstances(doc)) return fail();
  if (configIssues(doc, true).length) return fail();
  return doc;
}
export function validBaseURL(value: string): boolean {
  // Inspect raw spelling before URL's IPv4/path/whitespace normalization.
  if (!value || value.length > 2048 || /[^\x21-\x7e]|[?#%\\]/.test(value)) return false;
  const parts = /^(https|http):\/\/([^/]+)(\/.*)?$/.exec(value);
  if (!parts) return false;
  const authority = parts[2], path = (parts[3] ?? "").replace(/\/$/, ""), port = /:([0-9]+)$/.exec(authority)?.[1];
  if (port && (!integer(Number(port), 1, 65535) || String(Number(port)) !== port)) return false;
  if (path && path.slice(1).split("/").some(p => !/^[A-Za-z0-9._~-]+$/.test(p) || p === "." || p === "..")) return false;
  if (parts[1] === "http" && !/^(127\.0\.0\.1|localhost)(:[0-9]+)?$/i.test(authority)) return false;
  try { const u = new URL(value); return !u.username && !u.password && !authority.endsWith(":") && (u.protocol === "https:" || u.protocol === "http:"); } catch { return false; }
}
// Official HTTPS origins accept the trailing-slash and explicit :443 spellings
// plus any letter case for scheme and host. Both the quota list reader and the
// local AMD cap classify an endpoint by URL, never by its user-assigned id.
const OFFICIAL_HTTPS = /^https:\/\/([a-z0-9.-]+)(?::(\d+))?(\/[^?#]*)?$/i;
export function officialParts(raw: string): { host: string; path: string } | null {
  const match = OFFICIAL_HTTPS.exec(raw);
  if (!match || match[2] !== undefined && match[2] !== "443") return null;
  return { host: match[1].toLowerCase(), path: (match[3] ?? "").replace(/\/$/, "") };
}
const officialAmdPath = (path: string) => path === "/radeon/api/v1" || path === "/radeon/v1";
export function officialAmdRadeonBase(raw: string): string | null {
  const parts = officialParts(raw);
  return parts && parts.host === "developer.amd.com.cn" && officialAmdPath(parts.path) ? "https://developer.amd.com.cn/radeon/api/v1" : null;
}
// The manual daily pts cap is active only on an official AMD Radeon Cloud
// base. A saved value on any other endpoint stays dormant: a draft may retain
// a hidden edit (including an invalid one), but it neither blocks a save nor
// reaches the PUT, so Core keeps the last saved cap.
export function amdDailyPtsActive(doc: Pick<ConfigDocument, "presets">, provider: Pick<ConfigProvider, "preset" | "base_url">): boolean {
  const base = provider.preset === null ? provider.base_url ?? "" : doc.presets.find(p => p.id === provider.preset)?.base_url ?? "";
  return officialAmdRadeonBase(base) !== null;
}
// Whether any static branch of a list reaches a legacy allocation group. Only
// that plane cannot sit inside an instance list, so a legacy list or group that
// already contains one must keep its current execution plane during an
// ordinary reorder; only an explicit mode change may prepare conversion.
// Instance allocation groups (spec_mode min/max) belong to the instance plane.
export function reachesLegacyAllocation(doc: Pick<ConfigDocument, "groups">, list: Card[]): boolean {
  const seen = new Set<string>();
  const visit = (card: Card): boolean => {
    if ("provider" in card) return false;
    const group = doc.groups.find(g => g.id === card.group);
    if (!group || seen.has(group.id)) return false;
    seen.add(group.id);
    if (group.kind === "allocation") return specModeOf(group) === undefined;
    return groupCards(group).some(visit);
  };
  return list.some(visit);
}
// Every provider a card can reach on any branch (rules count each "if" and
// "else"). Missing groups and cycles stop silently; configIssues reports them.
export function reachableProviders(doc: Pick<ConfigDocument, "groups">, list: Card[]): string[] {
  const out: string[] = [];
  const visit = (card: Card, path: string[]) => {
    if ("provider" in card) { if (!out.includes(card.provider)) out.push(card.provider); return; }
    const group = doc.groups.find(g => g.id === card.group);
    if (!group || path.includes(group.id) || path.length >= MAX_DEPTH) return;
    const next = [...path, group.id];
    for (const child of groupCards(group)) visit(child, next);
  };
  for (const card of list) visit(card, []);
  return out;
}
export interface InstanceRef { provider: string; model?: string }
// Every real leaf a list can reach on any branch, in declaration order and
// deduped by local instance identity. Parent groups never contribute a summary.
export function reachableInstances(doc: Pick<ConfigDocument, "groups">, list: Card[]): InstanceRef[] {
  const out: InstanceRef[] = [], seen = new Set<string>();
  const add = (provider: string, model?: string) => { const key = `provider:${provider}${model === undefined ? "" : `\0${model}`}`; if (!seen.has(key)) { seen.add(key); out.push({ provider, ...(model === undefined ? {} : { model }) }); } };
  const visit = (card: Card, path: string[]) => {
    if ("provider" in card) { add(card.provider, card.model); return; }
    const group = doc.groups.find(g => g.id === card.group);
    if (!group || path.includes(group.id) || path.length >= MAX_DEPTH) return;
    const next = [...path, group.id];
    for (const child of groupCards(group)) visit(child, next);
  };
  for (const card of list) visit(card, []);
  return out;
}

export function instanceThinkingModels(doc: ConfigDocument, list: Card[]): string[] {
  return [...new Set(reachableInstances(doc, list).flatMap(leaf => leaf.model === undefined ? [] : [leaf.model]))];
}

export function routeThinkingLevels(doc: ConfigDocument, list: Card[], model: string): Thinking[] {
  const publicLevels = (id: string) => doc.models.find(m => m.id === id)?.thinking_levels ?? ["follow" as const];
  const leaves = reachableInstances(doc, list).flatMap(({ provider, model: instance }) => {
    const id = instance ?? model;
    const target = doc.providers.find(p => p.id === provider)?.models.find(m => m.model === id);
    return id === model && target ? target.thinking_levels ?? publicLevels(id) : [];
  });
  return leaves.length ? [...new Set(leaves)] : publicLevels(model);
}
// Effective capacity of one instance. A missing spec is the fixed legacy
// projection of the global model (tools on, images off), never inferred.
export function instanceSpec(doc: Pick<ConfigDocument, "models" | "providers">, provider: string, model: string): RouterInstanceSpec | undefined {
  const wire = doc.providers.find(p => p.id === provider)?.models.find(m => m.model === model);
  const global = doc.models.find(m => m.id === model);
  if (!wire || !global) return undefined;
  return wire.spec
    ? { context_limit: wire.spec.context_limit, output_limit: wire.spec.output_limit, ...(wire.spec.input_limit === undefined ? {} : { input_limit: wire.spec.input_limit }), tools: wire.spec.tools ?? false, ...(wire.spec.images === undefined ? {} : { images: wire.spec.images }) }
    : { context_limit: global.context_limit, output_limit: global.output_limit, tools: true, images: false };
}
// Effective capability of one instance. A global false closes every instance;
// an explicit instance answer wins next (tools missing in an existing older
// spec means false, images/reasoning null/absent inherit); then a global true,
// the refreshed upstream declaration for images, the imported directory
// snapshot, and finally the fixed defaults. Images default to unsupported. Text
// is always on and has no switch. This reads the raw spec instead of the legacy
// `instanceSpec` projection so an absent spec never looks explicit.
export const CAPABILITY_DEFAULTS = Object.freeze({ tools: true, images: false, reasoning: false });
export type EffectiveCapabilities = { tools: boolean; images: boolean; reasoning: boolean };
export function resolveCapabilities(global: CapabilityValues | undefined, spec: RouterInstanceSpec | undefined, declared: CapabilityValues | undefined, upstreamImages?: boolean | null): EffectiveCapabilities {
  const pick = (key: keyof CapabilityValues, fallback: boolean): boolean => {
    if (global?.[key] === false) return false;
    if (spec) {
      if (key === "reasoning") { if (typeof spec.reasoning === "boolean") return spec.reasoning; }
      else if (key === "images") { if (typeof spec.images === "boolean") return spec.images; }
      else if (spec.tools !== undefined) return spec.tools;
      else return false;
    }
    if (global?.[key] === true) return true;
    if (key === "images" && typeof upstreamImages === "boolean") return upstreamImages;
    const snapshot = declared?.[key];
    return typeof snapshot === "boolean" ? snapshot : fallback;
  };
  return { tools: pick("tools", CAPABILITY_DEFAULTS.tools), images: pick("images", CAPABILITY_DEFAULTS.images), reasoning: pick("reasoning", CAPABILITY_DEFAULTS.reasoning) };
}
export function effectiveCapabilities(doc: Pick<ConfigDocument, "models" | "providers">, provider: string, model: string, upstreamImages?: boolean | null): EffectiveCapabilities {
  const global = doc.models.find(m => m.id === model)?.capabilities;
  const wire = doc.providers.find(p => p.id === provider)?.models.find(m => m.model === model);
  return resolveCapabilities(global, wire?.spec, wire?.declared_capabilities, upstreamImages);
}
// True when any independent spec, spec_mode or instance card is present. A v7
// document is always instance-capable. An absent spec_mode is legacy.
export function usesInstances(doc: Pick<ConfigDocument, "router_version" | "providers" | "links" | "groups">): boolean {
  if (doc.router_version === 7) return true;
  return doc.providers.some(p => p.models.some(m => m.spec !== undefined)) ||
    doc.links.some(l => l.spec_mode !== undefined || l.route.some(c => "provider" in c && c.model !== undefined)) ||
    doc.groups.some(g => g.spec_mode !== undefined || groupCards(g).some(c => "provider" in c && c.model !== undefined));
}
// Names (ids) of groups/routes that reference a group, schedule or provider.
export function policyReferences(doc: ConfigDocument, target: Card | { schedule: string }) {
  const hits = (list: Card[]) => "schedule" in target ? false : list.some(c => cardKey(c) === cardKey(target));
  const groups = doc.groups.filter(g => "schedule" in target ? g.kind === "rules" && g.rules.some(r => r.if === target.schedule) : hits(groupCards(g))).map(g => g.id);
  const reached = (g: string) => doc.links.filter(l => reachableGroups(doc, l.route).includes(g)).map(l => l.id);
  const links = new Set<string>([...doc.links.filter(l => hits(l.route)).map(l => l.id), ...groups.flatMap(reached)]);
  return { groups, links: [...links] };
}
export function reachableGroups(doc: Pick<ConfigDocument, "groups">, list: Card[]): string[] {
  const out: string[] = [];
  const visit = (card: Card, depth: number) => {
    if ("provider" in card || out.includes(card.group) || depth > MAX_DEPTH) return;
    out.push(card.group);
    const group = doc.groups.find(g => g.id === card.group);
    if (group) for (const child of groupCards(group)) visit(child, depth + 1);
  };
  for (const card of list) visit(card, 1);
  return out;
}
function policyIssues(doc: ConfigDocument): string[] {
  const issues: string[] = [], unique = (xs: string[]) => new Set(xs).size === xs.length;
  const providers = new Set(doc.providers.map(p => p.id)), groups = new Map(doc.groups.map(g => [g.id, g])), schedules = new Set(doc.schedules.map(s => s.id));
  if (doc.schedules.length > MAX_SCHEDULES || !unique(doc.schedules.map(s => s.id)) || doc.schedules.some(s => !validID(s.id) || !displayNameOK(s.name) || !validTimezone(s.timezone))) issues.push("时段 id 不能重复，名称和时区必须有效（最多 64 个）");
  if (doc.groups.length > MAX_GROUPS || !unique(doc.groups.map(g => g.id)) || doc.groups.some(g => !validID(g.id) || !displayNameOK(g.name))) issues.push("组 id 不能重复，名称必须有效（最多 64 个）");
  const serves = (provider: string, model: string) => !!doc.providers.find(p => p.id === provider)?.models.some(m => m.model === model);
  const missing = (c: Card) => "provider" in c ? !providers.has(c.provider) : !groups.has(c.group);
  const label = (c: Card) => "provider" in c ? `${c.provider}${c.model === undefined ? "" : `/${c.model}`}` : `组 ${c.group}`;
  const dup = (list: Card[]) => !unique(list.map(cardKey));
  // A spec_mode selects the instance plane for any group kind. Without it an
  // allocation group stays the legacy scheduler plane: provider-only/group
  // cards, never direct instance cards and never inside an instance list.
  const modeOf = (g: PolicyGroup): SpecMode | undefined => g.spec_mode;
  // A mode is a property of the whole list. Legacy cards cannot enter an
  // instance list, an instance card cannot enter a legacy list, and parent and
  // child groups must share the same plane on every branch. An instance
  // allocation group adds one stricter rule: its members are direct instances.
  const protocolOf = (provider: string) => doc.providers.find(p => p.id === provider)?.protocol;
  const scopeIssues = (name: string, list: Card[], mode: SpecMode | undefined, allocation: boolean): string[] => {
    const out: string[] = [];
    const unresolved = list.filter(c => "provider" in c && mode !== undefined && !!c.provider && c.model === undefined);
    if (unresolved.length) out.push(`${name} 已转换为实例语义，还有成员没有选择具体模型：${unresolved.map(label).join("、")}`);
    const legacyInstances = list.filter(c => "provider" in c && mode === undefined && c.model !== undefined);
    if (legacyInstances.length) out.push(`${name} 还是 legacy${allocation ? "/分配" : ""}，不能直接包含实例成员：${legacyInstances.map(label).join("、")}`);
    if (allocation && mode !== undefined) {
      const groupRefs = list.filter(c => "group" in c);
      if (groupRefs.length) out.push(`${name} 是实例分配组，只能包含直接的提供商/模型实例，不能引用组：${groupRefs.map(label).join("、")}`);
    }
    const unknown = list.filter(c => "provider" in c && c.model !== undefined && !serves(c.provider, c.model));
    if (unknown.length) out.push(`${name} 引用了不存在的提供商/模型实例：${unknown.map(label).join("、")}`);
    const childPlane = (c: Card): string => {
      if (!("group" in c) || !groups.has(c.group)) return "";
      const child = groups.get(c.group)!;
      const childInstance = child.spec_mode !== undefined;
      if (mode === undefined && childInstance) return `${name} 是 legacy${allocation ? "/分配" : ""}，不能引用实例组 ${child.name}`;
      if (mode !== undefined && !childInstance) return `${name} 已转换为实例语义，不能引用未转换的${child.kind === "allocation" ? "分配组" : " legacy 组"} ${child.name}`;
      return "";
    };
    const wrongChildren = list.map(childPlane).filter(Boolean);
    if (wrongChildren.length) out.push(...wrongChildren);
    // Strict instance routing admits text conversation + tools only, so a
    // System One provider on any static branch is a known-unsupported mix. The
    // images flag is a declaration, not proof that media metering is supported.
    if (mode !== undefined) {
      const inherited = reachableProviders(doc, list).filter(p => protocolOf(p) === "system-one");
      if (inherited.length) out.push(`${name} 是实例路由，但静态可达图包含 System One 提供商（${inherited.join("、")}）；严格实例路由只支持文本对话和工具，不能保存或预览`);
    }
    if (list.some(missing)) out.push(`${name} 引用了不存在的提供商或组`);
    return out;
  };
  // Every branch is inspected, including rules that are not active now. Only a
  // legacy allocation group is a separate scheduler plane; an instance
  // allocation group is part of the min/max instance plane.
  const mixedPlane = (list: Card[]): boolean => {
    let allocation = false, instance = false;
    const seen = new Set<string>();
    const visit = (card: Card) => {
      if ("provider" in card) { instance = instance || card.model !== undefined; return; }
      if (seen.has(card.group)) return;
      seen.add(card.group);
      const g = groups.get(card.group); if (!g) return;
      allocation = allocation || g.kind === "allocation" && g.spec_mode === undefined;
      instance = instance || g.spec_mode !== undefined;
      for (const child of groupCards(g)) visit(child);
    };
    for (const card of list) visit(card);
    return allocation && instance;
  };
  for (const g of doc.groups) {
    const list = groupCards(g);
    if ((g.kind === "failover" || g.kind === "allocation") && (g.members.length < 1 || g.members.length > MAX_MEMBERS)) issues.push(`组 ${g.name} 需要 1–16 个成员`);
    if (g.kind === "rules" && (g.rules.length > MAX_RULES || !unique(g.rules.map(r => r.id)) || g.rules.some(r => !schedules.has(r.if)))) issues.push(`组 ${g.name} 的“如果”最多 32 个，并且要引用已有的时段`);
    if (dup(list)) issues.push(`组 ${g.name} 里不能有两张相同的卡片`);
    if (g.kind === "allocation" && !isAllocationMode(g.mode)) issues.push(`组 ${g.name} 的分配模式无效`);
    const weights = list.filter((c): c is Extract<Card, { provider: string }> => "provider" in c && c.weight !== undefined);
    if (weights.length && !(g.kind === "allocation" && g.mode === "weighted")) issues.push(`组 ${g.name} 只有按权重分配组的成员可以设置权重`);
    if (weights.some(c => !integer(c.weight, 1, 100))) issues.push(`组 ${g.name} 的成员权重必须是 1–100 的整数`);
    issues.push(...scopeIssues(`组 ${g.name}`, list, modeOf(g), g.kind === "allocation"));
    if (mixedPlane([{ group: g.id }])) issues.push(`组 ${g.name} 的静态可达图同时包含分配组和实例模式，二者不能互嵌`);
  }
  // Depth: route list is level 0, a group it references is level 1.
  const depth = (gid: string, path: string[]): number => {
    if (path.includes(gid)) return Infinity;
    const g = groups.get(gid); if (!g) return 1;
    const kids = groupCards(g).filter((c): c is { group: string } => "group" in c);
    return 1 + Math.max(0, ...kids.map(c => depth(c.group, [...path, gid])));
  };
  if (doc.groups.some(g => depth(g.id, []) > MAX_DEPTH)) issues.push("组不能循环引用，嵌套最多 4 层");
  for (const l of doc.links) {
    if (l.route.length > MAX_ROUTE || dup(l.route)) issues.push(`路由 ${l.id} 的名单最多 16 项，且不能重复`);
    if (l.route.some(c => "provider" in c && c.weight !== undefined)) issues.push(`路由 ${l.id} 的名单不能设置权重，权重只用于按权重分配组`);
    if (!validLinkTimeout(l.first_token_timeout)) issues.push(`路由 ${l.id} 的首字超时覆盖无效（自定义 5–600 秒）`);
    if (!integer(l.attempts, 1, 4) && l.attempts !== -1) issues.push(`路由 ${l.id} 的最多尝试次数必须是 1–4 或 -1（无限制）`);
    issues.push(...scopeIssues(`路由 ${l.id} 的名单`, l.route, l.spec_mode, false));
    if (mixedPlane(l.route)) issues.push(`路由 ${l.id} 的静态可达图同时包含分配组和实例模式，二者不能互嵌`);
    // Only the legacy plane publishes one shared model. Instance members keep
    // their own model identity and are not required to serve l.model.
    if (l.spec_mode === undefined) {
      const bad = reachableProviders(doc, l.route).filter(p => providers.has(p) && !doc.providers.find(x => x.id === p)!.models.some(m => m.model === l.model));
      if (bad.length) issues.push(`路由 ${l.id} 的名单里有不支持当前模型的提供商：${bad.join("、")}`);
    }
  }
  return issues;
}
function validFirstTokenTimeout(value: FirstTokenTimeout | undefined): boolean {
  return value === undefined || typeof value.enabled === "boolean" && integer(value.seconds, 5, 600) && integer(value.large_request_tokens, 1000, 10000000);
}
function validLinkTimeout(value: LinkFirstTokenTimeout | undefined): boolean {
  if (value === undefined || value.mode === "inherit" || value.mode === "off") return true;
  return value.mode === "custom" && integer(value.seconds, 5, 600);
}
function validImageFallback(value: ImageFallback | undefined): boolean {
  if (value === undefined) return true;
  if (value.mode !== "error" && value.mode !== "note" && value.mode !== "describe") return false;
  if (value.describer === undefined) return true;
  return value.mode === "describe" && validID(value.describer.provider) && validID(value.describer.model);
}
function validBilling(value: Billing | undefined): boolean {
  if (value === undefined) return true;
  return (value.kind === "auto" || value.kind === "metered" || value.kind === "subscription") && (value.price_multiplier === undefined || typeof value.price_multiplier === "number" && Number.isFinite(value.price_multiplier) && value.price_multiplier >= 0.01 && value.price_multiplier <= 10);
}
function validPrice(value: Price | undefined): boolean {
  if (value === undefined) return true;
  const inRange = (n: unknown) => typeof n === "number" && Number.isFinite(n) && n >= 0 && n <= 10000;
  return inRange(value.input) && inRange(value.output) && (value.cache_read === undefined || inRange(value.cache_read)) && (value.cache_write === undefined || inRange(value.cache_write));
}
function validDraftLimits(limits: RouterLimits | undefined): boolean {
  if (limits === undefined) return true;
  try { limitsValue(limits, true); return true } catch { return false }
}
function validDraftSpec(spec: RouterInstanceSpec | undefined): boolean {
  if (spec === undefined) return true;
  try { specValue(spec); return true } catch { return false }
}
function validDraftCapabilities(caps: CapabilityValues | undefined): boolean {
  if (caps === undefined) return true;
  try { capabilityValue(caps); return true } catch { return false }
}
// A model belongs to the decision plane only when at least one provider serves
// it and every provider serving it is System One. A model shared with Chat
// keeps its Chat output budget.
export function systemOneOnlyModel(doc: Pick<ConfigDocument, "providers">, id: string): boolean {
  const referencing = doc.providers.filter(provider => provider.models.some(mapping => mapping.model === id));
  return referencing.length > 0 && referencing.every(provider => provider.protocol === "system-one");
}
// Apply only to the provider being saved in a private document. Imports narrow
// the scope further to the selected mappings; shared global models keep their limit.
export function normalizeSystemOneProviderOutputs(doc: ConfigDocument, provider: ConfigProvider, selected?: ReadonlySet<string>): void {
  if (provider.protocol !== "system-one") return;
  for (const mapping of provider.models) {
    if (selected && !selected.has(mapping.model)) continue;
    if (mapping.spec) mapping.spec.output_limit = mapping.spec.context_limit;
    const model = doc.models.find(item => item.id === mapping.model);
    if (model && systemOneOnlyModel(doc, model.id)) model.output_limit = model.context_limit;
  }
}
export function configIssues(doc: ConfigDocument, loading = false): string[] {
  const issues: string[] = [], unique = (xs: string[]) => new Set(xs).size === xs.length;
  if (doc.max_concurrent_requests !== undefined && !integer(doc.max_concurrent_requests, 1, MAX_CONCURRENT_REQUESTS)) issues.push("同时处理的请求上限必须是 1–128 的整数");
  if (doc.upstream_account_exclusive !== undefined && typeof doc.upstream_account_exclusive !== "boolean") issues.push("同一上游只允许一个账号必须是布尔值");
  if (!validFirstTokenTimeout(doc.first_token_timeout)) issues.push("首字超时必须是开关、5–600 秒整数和 1000–10000000 token 阈值");
  if (doc.failover_patience_seconds !== undefined && !integer(doc.failover_patience_seconds, 0, 240)) issues.push("候选都失败时等待重试必须是 0–240 的整数秒");
  if (!validImageFallback(doc.image_fallback)) issues.push("图片兜底选项或转述模型无效（转述只允许 describe）");
  if (doc.pricing !== undefined && (typeof doc.pricing.cny_per_usd !== "number" || !Number.isFinite(doc.pricing.cny_per_usd) || doc.pricing.cny_per_usd < 0.1 || doc.pricing.cny_per_usd > 100)) issues.push("人民币汇率必须是 0.1–100 的数字");
  for (const [key, items] of [["模型", doc.models], ["提供商", doc.providers], ["路由", doc.links]] as const) {
    if (!unique(items.map(x => x.id))) issues.push(`${key} id 不能重复`);
    if (items.some(x => !(key === "路由" ? validLinkID(x.id) : validID(x.id)))) issues.push(`${key} id 格式无效`);
  }
  if (doc.models.some(m => !integer(m.context_limit) || !integer(m.output_limit) || m.output_limit > m.context_limit || m.name !== undefined && !textOK(m.name) || !validDraftCapabilities(m.capabilities) || !validPrice(m.price))) issues.push("模型名称或上下文 / 输出上限或能力覆盖无效（正整数，输出不能超过上下文）；价格 0–10000");
  if (doc.groups.some(g => g.spec_mode !== undefined && !isSpecMode(g.spec_mode)) || doc.links.some(l => l.spec_mode !== undefined && !isSpecMode(l.spec_mode))) issues.push("实例聚合模式只能是 min 或 max（legacy 组和旧分配组省略字段，只有显式实例化时才写 spec_mode）");
  for (const p of doc.providers) {
    if (!isProtocol(p.protocol)) issues.push("提供商协议无效");
    if (p.protocol !== "openai-chat" && p.preset !== null) issues.push("预设仅用于 OpenAI Chat，其他协议请使用自定义地址");
    if (p.additional_protocols !== undefined && !validAdditionalProtocols(p.additional_protocols, p.protocol, p.preset)) issues.push("附加协议必须是最多 4 个不重复、不含主协议的会话协议，且仅适用于自定义会话提供商");
    if (p.protocol !== "openai-chat" && (p.thinking_style !== undefined || p.openrouter_quantizations !== undefined)) issues.push("非 OpenAI Chat 不能保留 Chat 专属 thinking_style 或 OpenRouter quantizations");
    if (p.name !== undefined && !textOK(p.name) || !integer(p.cache_ttl_seconds, 0, 86400)) issues.push("提供商名称或缓存保留时间无效（0–86400 整数）");
    if (p.first_token_timeout_exempt !== undefined && typeof p.first_token_timeout_exempt !== "boolean") issues.push("首字超时排除必须是布尔值");
    if (p.upstream_stream !== undefined && p.upstream_stream !== "follow" && p.upstream_stream !== "whole") issues.push("向上游的请求方式只能是跟随客户端或整段请求");
    if (!validBilling(p.billing)) issues.push("计费方式或价格倍率无效（倍率 0.01–10）");
    // A Bailian workspace quick-fill is a template until the user substitutes
    // their workspace ID. Reject it before any config PUT, regardless of casing.
    if (p.preset === null && /<workspaceid>/i.test(p.base_url ?? "")) issues.push("提供商地址还包含未替换的 <WorkspaceId> 占位符；请替换为实际工作空间 ID 后再保存");
    if (p.preset === null ? !validBaseURL(p.base_url ?? "") : p.base_url !== undefined || !doc.presets.some(t => t.id === p.preset)) issues.push("提供商地址或预设无效（仅 HTTPS 或本机 HTTP）");
    // A draft may carry 0 only as the explicit clear request; any other
    // non-empty value must be the accepted integer range, never coerced.
    // Hidden drafts on a non-AMD base are dormant and must not block a save.
    if (amdDailyPtsActive(doc, p) && p.amd_daily_pts_limit !== undefined && p.amd_daily_pts_limit !== 0 && !integer(p.amd_daily_pts_limit, 1, MAX_AMD_DAILY_PTS)) issues.push("AMD 每日 pts 上限必须是 1–1000000 的整数（留空使用 AMD 返回的额度）");
    if (!unique(p.models.map(m => m.model)) || p.models.some(m => !doc.models.some(x => x.id === m.model) || m.upstream !== undefined && !textOK(m.upstream, 4096))) issues.push("提供商模型或上游名无效");
    if (!validDraftLimits(p.limits) || p.models.some(m => !validDraftLimits(m.limits))) issues.push("提供商限额无效（并发 1–1024，速率最多 4 条且单位与窗口不能重复）");
    const badSpecs = p.models.filter(m => !validDraftSpec(m.spec)).map(m => `${p.id}/${m.model}`);
    if (badSpecs.length) issues.push(`实例规格无效（上下文/输入/输出为正整数，输入和输出不能超过上下文，且不超过 9007199254740991）：${badSpecs.join("、")}`);
    const badCapabilities = p.models.filter(m => !validDraftCapabilities(m.declared_capabilities)).map(m => `${p.id}/${m.model}`);
    if (badCapabilities.length) issues.push(`目录能力快照无效（工具、图片、推理只能是布尔值或未知）：${badCapabilities.join("、")}`);
  }
  for (const l of doc.links) {
    if (!l.models.length || !unique(l.models) || !l.models.includes(l.model) || l.models.some(id => !doc.models.some(m => m.id === id))) issues.push("路由必须包含不重复的已保存模型，且当前模型在列表中");
    if (l.thinking) {
      const keys = l.spec_mode === undefined ? l.models : instanceThinkingModels(doc, l.route);
      if (Object.entries(l.thinking).some(([id, level]) => !isThinking(level) ||
          (loading && l.spec_mode !== undefined ? !doc.models.some(m => m.id === id) : !keys.includes(id)) ||
          !loading && !routeThinkingLevels(doc, l.route, id).includes(level))) issues.push("路由目标不支持该思考程度");
    }
  }
  if (doc.models.some(m => m.thinking !== undefined && (!isThinking(m.thinking) || m.thinking as string === "follow" || !loading && !m.thinking_levels?.includes(m.thinking)))) issues.push("模型目标不支持该思考程度");
  return [...issues, ...policyIssues(doc)];
}
export function buildConfigPut(base: ConfigDocument, draft: ConfigDocument, credentials: Record<string, Credential> = {}): ConfigPut {
  if (configIssues(draft).length || !/^[a-f0-9]{64}$/.test(base.revision)) return fail();
  const maxConcurrentRequests = draft.max_concurrent_requests === undefined ? DEFAULT_MAX_CONCURRENT_REQUESTS : num(draft.max_concurrent_requests, 1, MAX_CONCURRENT_REQUESTS);
  const upstreamAccountExclusive = draft.upstream_account_exclusive;
  const providers = draft.providers.map(p => {
    const credential = Object.hasOwn(credentials, p.id) ? credentials[p.id] : undefined;
    if (!credential && !base.providers.some(x => x.id === p.id)) return fail();
    if (credential) {
      obj(credential, ["type", credential.type === "api" ? "key" : credential.type === "opencode" ? "ref" : "env"]);
      if (credential.type === "api" ? !textOK(credential.key, 8192) : credential.type === "opencode" ? !textOK(credential.ref) || /[{}]/.test(credential.ref) : !/^[A-Za-z_][A-Za-z0-9_]{0,127}$/.test(credential.env)) return fail();
    }
    return { protocol: p.protocol, id: p.id, ...(p.name === undefined ? {} : { name: p.name }), preset: p.preset, ...(p.base_url === undefined ? {} : { base_url: p.base_url }), ...(p.additional_protocols === undefined ? {} : { additional_protocols: [...p.additional_protocols] }), cache_ttl_seconds: p.cache_ttl_seconds,
      // A v4 client always names limits explicitly: an object keeps the edited
      // declaration and {} clears the saved scope.
      limits: putLimits(p.limits),
      models: p.models.map(m => ({ model: m.model, ...(m.upstream === undefined ? {} : { upstream: m.upstream }), limits: putLimits(m.limits), ...(m.spec === undefined ? {} : { spec: specValue(m.spec) }), ...(m.declared_capabilities === undefined ? {} : { declared_capabilities: capabilityValue(m.declared_capabilities) }) })),
      ...(p.thinking_style === undefined ? {} : { thinking_style: p.thinking_style }),
      // Absent preserves Core's saved value; an explicit 0 clears it. An
      // edit on any other endpoint is dormant and never submitted, so the
      // last saved cap survives a save made after switching away from AMD.
      ...(p.amd_daily_pts_limit === undefined || !amdDailyPtsActive(draft, p) ? {} : { amd_daily_pts_limit: p.amd_daily_pts_limit }),
      ...(p.first_token_timeout_exempt === undefined ? {} : { first_token_timeout_exempt: p.first_token_timeout_exempt }),
      ...(p.upstream_stream === undefined ? {} : { upstream_stream: p.upstream_stream }),
      ...(p.protocol !== "system-one" || p.system_one_upstream_format === undefined ? {} : { system_one_upstream_format: p.system_one_upstream_format }),
      ...(p.billing === undefined ? {} : { billing: p.billing }),
      auth: credential ? { ...credential } : { type: "keep" as const } };
  });
  // Omitted body on retained links is preserved from Core's locked old document.
  // An omitted spec_mode keeps the saved mode; only an explicit min/max may
  // convert, so an unrelated edit never rewrites a legacy declaration.
  const links = draft.links.map(l => ({ id: l.id, models: [...l.models], model: l.model, ...(l.spec_mode === undefined ? {} : { spec_mode: l.spec_mode }), route: l.route.map(c => ({ ...c })), attempts: l.attempts,
    ...(l.thinking && Object.keys(l.thinking).length ? { thinking: { ...l.thinking } } : {}),
    ...(l.first_token_timeout === undefined || l.first_token_timeout.mode === "inherit" ? {} : { first_token_timeout: { ...l.first_token_timeout } }) }));
  // v7 is required whenever any independent spec, spec_mode or instance card is
  // present; a v6 draft keeps the legacy-only gate. Presence is preserved, so
  // an unrelated edit of a v7 document cannot downgrade it.
  const router_version = usesInstances(draft) ? 7 : 6;
  const put: ConfigPut = JSON.parse(JSON.stringify({ router_version, base_revision: base.revision, max_concurrent_requests: maxConcurrentRequests,
    // Absent stays absent: an older Core keeps its saved value, while an
    // explicit false is the switch that turns the feature off.
    ...(upstreamAccountExclusive === undefined ? {} : { upstream_account_exclusive: upstreamAccountExclusive }),
    ...(draft.first_token_timeout === undefined ? {} : { first_token_timeout: { ...draft.first_token_timeout } }),
    ...(draft.failover_patience_seconds === undefined ? {} : { failover_patience_seconds: draft.failover_patience_seconds }),
    // Vue reactive proxies cannot be cloned with structuredClone; the rest of
    // this builder already uses JSON round-trip to produce a plain wire object,
    // so reuse that path for image_fallback to avoid DataCloneError on save.
    ...(draft.image_fallback === undefined ? {} : { image_fallback: JSON.parse(JSON.stringify(draft.image_fallback)) }),
    ...(draft.pricing === undefined ? {} : { pricing: { ...draft.pricing } }),
    // Price omission preserves Core's saved custom price. Only the explicit
    // clear intent restores catalog pricing, so an unrelated edit cannot erase
    // a price the user did not touch.
    models: draft.models.map(m => {
      const fields = modelFields(m as unknown as Record<string, unknown>);
      return m.clear_price ? { ...fields, clear_price: true as const } : fields;
    }), providers, links,
    schedules: draft.schedules, groups: draft.groups }));
  if (bytes(JSON.stringify(put)) > 256 * 1024) return fail();
  return put;
}
// Legacy routes keep the published min of the global link models. Instance
// routes aggregate the real reachable leaves by their own mode; max is an
// optional range and never promises that one member supports a combination.
// Leaf identity is the first (provider, wire model) representative: local
// aliases and the same wire on another provider aggregate separately.
export function declaredLimits(doc: ConfigDocument, link: ConfigLink) {
  if (link.spec_mode !== undefined) {
    const seen = new Set<string>();
    const leaves = reachableInstances(doc, link.route).filter((i): i is InstanceRef & { model: string } => {
      if (i.model === undefined) return false;
      const model = doc.providers.find(p => p.id === i.provider)?.models.find(m => m.model === i.model);
      if (!model) return false;
      const key = `${i.provider}\0${model.upstream || model.model}`;
      if (seen.has(key)) return false;
      seen.add(key);
      return true;
    });
    const specs = leaves.map(i => ({ instance: i, spec: instanceSpec(doc, i.provider, i.model) })).filter((x): x is { instance: InstanceRef & { model: string }; spec: RouterInstanceSpec } => !!x.spec);
    const pick = link.spec_mode === "max" ? Math.max : Math.min;
    const context = specs.length ? pick(...specs.map(x => x.spec.context_limit)) : 0, output = specs.length ? pick(...specs.map(x => x.spec.output_limit)) : 0;
    const label = (x: { instance: InstanceRef & { model: string } }) => `${x.instance.provider}/${x.instance.model}`;
    return {
      context, output, mode: link.spec_mode,
      contextModels: specs.filter(x => x.spec.context_limit === context).map(label),
      outputModels: specs.filter(x => x.spec.output_limit === output).map(label),
    };
  }
  const models = link.models.map(id => doc.models.find(m => m.id === id)).filter((m): m is ConfigModel => !!m);
  const context = models.length ? Math.min(...models.map(m => m.context_limit)) : 0, output = models.length ? Math.min(...models.map(m => m.output_limit)) : 0;
  return { context, output, mode: undefined, contextModels: models.filter(m => m.context_limit === context).map(m => m.id), outputModels: models.filter(m => m.output_limit === output).map(m => m.id) };
}
export function modelReferences(doc: ConfigDocument, id: string) { return { providers: doc.providers.filter(p => p.models.some(m => m.model === id)).map(p => p.id), links: doc.links.filter(l => l.models.includes(id)).map(l => l.id) }; }
export interface ProviderImpact { link: string; models: string[] }
export function providerImpact(base: ConfigDocument, next: ConfigDocument): ProviderImpact[] {
  return base.links.flatMap(l => {
    const models = l.models.filter(id => base.providers.some(p => p.models.some(m => m.model === id)) && !next.providers.some(p => p.models.some(m => m.model === id)));
    return models.length ? [{ link: l.id, models }] : [];
  });
}
export function removeUncoveredModels(next: ConfigDocument, impact: ProviderImpact[]): ConfigDocument {
  const doc: ConfigDocument = JSON.parse(JSON.stringify(next));
  for (const l of doc.links) {
    const removed = impact.find(i => i.link === l.id)?.models ?? [];
    l.models = l.models.filter(id => !removed.includes(id));
    if (!l.models.length) throw new Error("模型列表会变空，请取消并先添加其他提供商");
    if (!l.models.includes(l.model)) l.model = l.models[0];
    // A deleted provider leaves the route lists in the same save; groups must be edited explicitly.
    l.route = l.route.filter(c => !("provider" in c) || doc.providers.some(p => p.id === c.provider));
    const keys = l.spec_mode === undefined ? l.models : instanceThinkingModels(doc, l.route);
    if (l.thinking) l.thinking = Object.fromEntries(Object.entries(l.thinking).filter(([id]) => keys.includes(id)));
  }
  return doc;
}
export class ConfigValidationError extends HttpError {
  constructor(readonly field: string) { super(400); }
}
export class ConfigConflictError extends HttpError {
  readonly code = "config_revision_conflict";
  constructor() { super(409); this.name = "ConfigConflictError"; }
}
export class ConfigUpgradeRequiredError extends HttpError {
  readonly code = "config_upgrade_required";
  constructor() { super(409); this.name = "ConfigUpgradeRequiredError"; }
}
async function errorBody(response: Parameters<typeof discardBody>[0], options: FetchSnapshotOptions): Promise<Record<string, unknown> | null> {
  if (!response.body) return null;
  const reader = response.body.getReader(), decoder = new TextDecoder("utf-8", { fatal: true });
  let text = "", size = 0;
  const cancel = () => { void reader.cancel().catch(() => {}); }, timer = setTimeout(cancel, 250);
  options.signal.addEventListener("abort", cancel);
  try {
    for (;;) { const { value, done } = await reader.read(); if (done) break; size += value.byteLength; if (size > 16384) return null; text += decoder.decode(value, { stream: true }); }
    const raw = JSON.parse(text + decoder.decode())?.error;
    return raw && typeof raw === "object" && !Array.isArray(raw) ? raw : null;
  } catch { return null; }
  finally { clearTimeout(timer); options.signal.removeEventListener("abort", cancel); await reader.cancel().catch(() => {}); reader.releaseLock(); }
}
const FIELD_NAMES: Record<string, string> = { protocol: "协议", thinking: "思考程度", models: "模型列表", model: "当前模型", route: "名单", attempts: "最多尝试次数", id: "名字", name: "名称", context_limit: "上下文上限", output_limit: "输出上限", auth: "凭据", base_url: "地址", cache_ttl_seconds: "缓存保留时间", limits: "限额", concurrency: "并发上限", rates: "速率规则", unit: "单位", per: "窗口", limit: "限额值", members: "成员", rules: "规则", if: "时段", then: "卡片", else: "否则", timezone: "时区", when: "条件", kind: "类型" };
const SECTION_NAMES: Record<string, string> = { models: "", providers: "", links: "", groups: "组 ", schedules: "时段 " };
// Error prose is untrusted: keep only a recognized submitted field path, e.g.
// links[2].route[1], groups[0].rules[3].if or models[1].thinking.big.
function humanField(path: unknown, put: ConfigPut): string | null {
  if (typeof path !== "string" || path.length > 256) return null;
  // A model ID may follow ".thinking"; split it off before reading field names.
  const split = /^(.*\.thinking)\.([a-z0-9][a-z0-9._-]{0,63})$/.exec(path);
  const match = /^(models|providers|links|groups|schedules)\[([0-9]{1,4})\]((?:\.[a-z_]+|\[[0-9]{1,4}\])*)$/.exec(split ? split[1] : path);
  if (!match) return null;
  const item = (put as unknown as Record<string, { id: string }[] | undefined>)[match[1]]?.[Number(match[2])];
  if (!item) return null;
  const fields = [...match[3].matchAll(/\.([a-z_]+)/g)].map(m => m[1]);
  if (fields.some(f => !Object.hasOwn(FIELD_NAMES, f))) return null;
  const model = split?.[2]; if (model && !put.models.some(m => m.id === model)) return null;
  const last = fields.at(-1);
  return `${SECTION_NAMES[match[1]]}${item.id}${last ? ` 的${FIELD_NAMES[last]}` : ""}${model ? `（${model}）` : ""}`;
}
export interface RequestOptions { put?: ConfigPut; preserveGeneration?: boolean; maxBytes?: number }
// One authenticated control request with the shared 400/409 recovery contracts.
export async function controlRequest(options: FetchSnapshotOptions, method: string, path: string, body?: string, extra: RequestOptions = {}) {
  const admission = captureCompatibility(options);
  const response = await options.fetch(`${options.baseUrl}/api/v3/${path}`, { method, headers: { ...authHeaders(options.token, "application/json"), ...(body === undefined ? {} : { "content-type": "application/json" }) }, signal: options.signal, ...(body === undefined ? {} : { body }) });
  if (!response.ok) {
    if ((response.status === 400 || response.status === 422) && extra.put) {
      const error = await errorBody(response, options);
      const field = error?.code === "config_invalid" ? humanField(error.path, extra.put) : null;
      if (field) throw new ConfigValidationError(field);
    } else if (response.status === 409) {
      // 409 carries two different recovery contracts. Read only the fixed
      // error code; never retain or reflect any server prose.
      const code = (await errorBody(response, options))?.code;
      if (code === "config_revision_conflict") throw new ConfigConflictError();
      if (code === "config_upgrade_required") throw new ConfigUpgradeRequiredError();
    } else await discardBody(response);
    throw new HttpError(response.status);
  }
  const raw = await readSnapshotJSON(response, options.signal, extra.preserveGeneration ?? method === "PUT", extra.maxBytes);
  admission();
  return raw;
}
export async function getConfig(options: FetchSnapshotOptions) { return decodeConfig(await controlRequest(options, "GET", "config")); }
export async function putConfig(options: FetchSnapshotOptions, put: ConfigPut): Promise<ConfigReceipt> {
  const r = obj(await controlRequest(options, "PUT", "config", JSON.stringify(put), { put }), ["revision", "warnings", "selections"]);
  if (typeof r.revision !== "string" || !/^[a-f0-9]{64}$/.test(r.revision)) return fail();
  const warnings = arr(r.warnings, v => str(v, 1024));
  // v5 reports each route's published primary; there is no requested selection.
  const raw = map(r.selections, value => value);
  return { revision: r.revision, warnings, selections: Object.fromEntries(Object.entries(raw).map(([id, value]) => {
    if (!validLinkID(id)) return fail();
    const s = obj(value, ["provider", "generation", "changed"]);
    if (typeof s.changed !== "boolean" || s.provider !== null && (typeof s.provider !== "string" || !validID(s.provider))) return fail();
    if (s.generation !== null && (typeof s.generation !== "string" || !/^[1-9][0-9]{0,18}$/.test(s.generation) || BigInt(s.generation) > 9223372036854775807n)) return fail();
    return [id, { provider: s.provider as string | null, generation: s.generation as string | null, changed: s.changed }];
  })) };
}
export async function postModel(options: FetchSnapshotOptions, endpoint: string, target: string): Promise<void> {
  if (!validLinkID(endpoint) || !validID(target)) return fail();
  const raw = await controlRequest(options, "POST", `endpoints/${endpoint}/model`, JSON.stringify({ model: target }));
  const r = obj(raw, ["endpoint", "previous_model", "model", "changed", "provider", "generation", "revision"]);
  if (r.endpoint !== endpoint || r.model !== target || typeof r.changed !== "boolean" || typeof r.previous_model !== "string" || r.provider !== null && (typeof r.provider !== "string" || !validID(r.provider)) || r.revision !== null && (typeof r.revision !== "string" || !/^[a-f0-9]{64}$/.test(r.revision))) return fail();
}

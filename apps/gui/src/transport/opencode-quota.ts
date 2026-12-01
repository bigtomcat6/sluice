import type { ConfigProjection } from "./opencode-config";
import { decodeConfigProjection, isOpenCodeConfigPath } from "./opencode-config";

export type QuotaVerdict = "frozen" | "available" | "unknown";
export type QuotaRecovery = "none" | "confirmed" | "unconfirmed" | "unavailable";
export type QuotaSwitchOutcome =
  | "switched"
  | "not_frozen"
  | "not_armed"
  | "already_processing"
  | "blocked"
  | "changed"
  | "unavailable";

export interface QuotaAgent {
  agent_id: string;
  current_model: string | null;
  armed: boolean;
  router_model: string | null;
  fallback_model: string | null;
  switched_to: string | null;
  switched_at: number | null;
  last_subscription: string | null;
  verdict: QuotaVerdict;
  recovery: QuotaRecovery;
  latched: boolean;
  needs_check: boolean;
}

export interface QuotaTarget {
  path: string;
  chosen: boolean;
  missing: boolean;
  generation: string;
}

export interface QuotaState {
  target: QuotaTarget;
  agents: QuotaAgent[];
}

export interface QuotaSwitchResult {
  outcome: QuotaSwitchOutcome;
  record_saved: boolean;
  projection: ConfigProjection | null;
  state: QuotaState;
}

const MAX_ARRAY = 256;

function record(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? value as Record<string, unknown>
    : null;
}

function exactKeys(value: Record<string, unknown>, keys: readonly string[]): boolean {
  const actual = Object.keys(value);
  return actual.length === keys.length && keys.every(key => Object.hasOwn(value, key));
}

function text(value: unknown, max = 512): value is string {
  return typeof value === "string"
    && value.length > 0
    && new TextEncoder().encode(value).byteLength <= max
    && ![...value].some(char => char.charCodeAt(0) < 0x20 || char.charCodeAt(0) === 0x7f);
}

function modelRef(value: unknown): value is string {
  return text(value)
    && /^([A-Za-z0-9._:@+-]{1,256})\/([^\u0000-\u001f\u007f]+)$/.test(value);
}

function optionalModel(value: unknown): value is string | null {
  return value === null || modelRef(value);
}

function safeSlug(value: unknown): value is string {
  return typeof value === "string"
    && new TextEncoder().encode(value).byteLength <= 256
    && /^[a-z0-9][a-z0-9._-]{0,63}(\/[a-z0-9][a-z0-9._-]{0,63})*$/.test(value);
}

function timestamp(value: unknown): value is number | null {
  return value === null
    || typeof value === "number" && Number.isSafeInteger(value) && value > 0;
}

function decodeTarget(value: unknown): QuotaTarget | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["path", "chosen", "missing", "generation"])) return null;
  if (!isOpenCodeConfigPath(item.path) || typeof item.chosen !== "boolean"
    || typeof item.missing !== "boolean" || typeof item.generation !== "string") return null;
  if (!/^(0|[1-9][0-9]{0,19})$/.test(item.generation)) return null;
  return {
    path: item.path,
    chosen: item.chosen,
    missing: item.missing,
    generation: item.generation,
  };
}

export function decodeQuotaAgent(value: unknown): QuotaAgent | null {
  const item = record(value);
  if (!item || !exactKeys(item, [
    "agent_id", "current_model", "armed", "router_model", "fallback_model",
    "switched_to", "switched_at", "last_subscription", "verdict", "recovery",
    "latched", "needs_check",
  ])) return null;
  if (!safeSlug(item.agent_id) || typeof item.armed !== "boolean"
    || typeof item.latched !== "boolean" || typeof item.needs_check !== "boolean") return null;
  if (!optionalModel(item.current_model) || !optionalModel(item.router_model)
    || !optionalModel(item.fallback_model) || !optionalModel(item.switched_to)
    || !optionalModel(item.last_subscription)) return null;
  if (!timestamp(item.switched_at)) return null;
  if (!["frozen", "available", "unknown"].includes(String(item.verdict))) return null;
  if (!["none", "confirmed", "unconfirmed", "unavailable"].includes(String(item.recovery))) return null;
  if (item.armed && item.router_model === null) return null;
  if (item.switched_to !== null && item.switched_at === null) return null;
  if (item.switched_to !== null && item.switched_to !== item.fallback_model) return null;
  return {
    agent_id: item.agent_id,
    current_model: item.current_model,
    armed: item.armed,
    router_model: item.router_model,
    fallback_model: item.fallback_model,
    switched_to: item.switched_to,
    switched_at: item.switched_at,
    last_subscription: item.last_subscription,
    verdict: item.verdict as QuotaVerdict,
    recovery: item.recovery as QuotaRecovery,
    latched: item.latched,
    needs_check: item.needs_check,
  };
}

export function decodeQuotaState(value: unknown): QuotaState | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["target", "agents"])) return null;
  const target = decodeTarget(item.target);
  if (!target || !Array.isArray(item.agents) || item.agents.length > MAX_ARRAY) return null;
  const agents = Array.from(item.agents, decodeQuotaAgent);
  if (agents.some(agent => agent === null)) return null;
  const ids = new Set((agents as QuotaAgent[]).map(agent => agent.agent_id));
  if (ids.size !== agents.length) return null;
  return { target, agents: agents as QuotaAgent[] };
}

export function decodeQuotaSwitchResult(value: unknown): QuotaSwitchResult | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["outcome", "record_saved", "projection", "state"])) return null;
  if (![
    "switched", "not_frozen", "not_armed", "already_processing",
    "blocked", "changed", "unavailable",
  ].includes(String(item.outcome))) return null;
  if (typeof item.record_saved !== "boolean") return null;
  const state = decodeQuotaState(item.state);
  if (!state) return null;
  const projection = item.projection === null ? null : decodeConfigProjection(item.projection);
  if (item.projection !== null && projection === null) return null;
  return {
    outcome: item.outcome as QuotaSwitchOutcome,
    record_saved: item.record_saved,
    projection,
    state,
  };
}

export function decodeRememberAgents(value: unknown): { agent_id: string; model: string }[] | null {
  if (!Array.isArray(value) || value.length > MAX_ARRAY) return null;
  const out: { agent_id: string; model: string }[] = [];
  const seen = new Set<string>();
  for (const item of value) {
    const entry = record(item);
    if (!entry || !exactKeys(entry, ["agent_id", "model"])) return null;
    if (!safeSlug(entry.agent_id) || !modelRef(entry.model) || seen.has(entry.agent_id)) return null;
    seen.add(entry.agent_id);
    out.push({ agent_id: entry.agent_id, model: entry.model });
  }
  return out;
}

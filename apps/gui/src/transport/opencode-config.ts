export interface OpenCodeTarget {
  path: string;
  is_default: boolean;
  chosen: boolean;
  missing: boolean;
  generation: string;
}

export type ModelField = { kind: "root" } | { kind: "small_model" } | { kind: "agent"; agent_id: string };
export type ModelEdit = { field: ModelField; value: string | null };
export type AutoEdit = { field: ModelField; router: string; fallback: string };
export type RouteProtocol = "chat" | "responses";
export type RouteProtocolEdit = { route: string; protocol: RouteProtocol };
export type RouteProtocolProjection = { route: string; protocol: RouteProtocol | null };
export type AgentScope = "primary" | "subagent" | "all";
export type ModelProjection = {
  field: ModelField;
  value: string | null;
  editable: boolean;
  inherited: boolean;
  scope: AgentScope | null;
  input_limit: number | null;
  reason: string | null;
};
export interface ConfigProjection {
  target: OpenCodeTarget;
  baseline_id: string;
  exists: boolean;
  fields: ModelProjection[];
  opencode_models: string[];
  router_models: string[];
  router_declared: string[];
  router_disabled: string[];
  route_protocols: RouteProtocolProjection[];
  router_ready: boolean;
  warnings: string[];
  undo_id: string | null;
}
export type EditIntent =
  | { kind: "edit"; edits: ModelEdit[]; sync_router: boolean; auto?: AutoEdit[]; protocols?: RouteProtocolEdit[] }
  | { kind: "undo"; undo_id: string };
export interface ConfigPreviewRequest {
  generation: string;
  baseline_id: string;
  draft_revision: string;
  intent: EditIntent;
}
export interface ConfigPreview {
  target: OpenCodeTarget;
  baseline_id: string;
  draft_revision: string;
  plan_id: string;
  lines: string[];
  warnings: string[];
}
export interface ConfigWriteRequest {
  generation: string;
  plan_id: string;
}
export interface ConfigWriteResult {
  projection: ConfigProjection;
  status: "saved";
}

const MAX_PATH_BYTES = 4096;
const MAX_U64 = 18446744073709551615n;
const MAX_ARRAY = 2048;
const MAX_TEXT = 512;

function validGeneration(value: string): boolean {
  if (value.length === 0 || value.length > 20 || value[0] === "0") return false;
  for (const char of value) if (char < "0" || char > "9") return false;
  return BigInt(value) <= MAX_U64;
}

function exactKeys(value: Record<string, unknown>, keys: readonly string[]): boolean {
  const actual = Object.keys(value);
  return actual.length === keys.length && keys.every(key => Object.hasOwn(value, key));
}

function record(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? value as Record<string, unknown>
    : null;
}

function safeText(value: unknown, max = MAX_TEXT): value is string {
  return typeof value === "string"
    && value.length > 0
    && new TextEncoder().encode(value).byteLength <= max
    && ![...value].some(char => char.charCodeAt(0) < 0x20 || char.charCodeAt(0) === 0x7f);
}

function safeToken(value: unknown): value is string {
  return typeof value === "string"
    && value.length > 0
    && value.length <= 256
    && /^[A-Za-z0-9._:@+\/-]+$/.test(value);
}

function safeSlug(value: unknown): value is string {
  return typeof value === "string"
    && new TextEncoder().encode(value).byteLength <= 256
    && /^[a-z0-9][a-z0-9._-]{0,63}(\/[a-z0-9][a-z0-9._-]{0,63})*$/.test(value);
}

function safeModelRef(value: unknown): value is string {
  if (typeof value !== "string") return false;
  const slash = value.indexOf("/");
  if (slash < 1) return false;
  const provider = value.slice(0, slash);
  if (!/^[A-Za-z0-9._:@+\-]{1,256}$/.test(provider)) return false;
  if (new TextEncoder().encode(value).byteLength > 512) return false;
  const rest = value.slice(slash + 1);
  const hash = rest.lastIndexOf("#");
  const model = hash < 0 ? rest : rest.slice(0, hash);
  const variant = hash < 0 ? null : rest.slice(hash + 1);
  return safeToken(model) && (variant === null || safeToken(variant));
}

function safeRouterModelRef(value: unknown): value is string {
  return safeModelRef(value)
    && (value.startsWith("sluice/")
      || value.startsWith("model-router/")
      || value.startsWith("local-router/"));
}

function safeOpenCodeModelRef(value: unknown): value is string {
  return safeModelRef(value)
    && !value.startsWith("sluice/")
    && !value.startsWith("model-router/")
    && !value.startsWith("local-router/");
}

function safeArray(value: unknown, validate: (item: unknown) => boolean): unknown[] | null {
  if (!Array.isArray(value) || value.length > MAX_ARRAY) return null;
  const items = Array.from(value);
  return items.every(item => validate(item)) ? items : null;
}

function decodeStrictTarget(value: unknown): OpenCodeTarget | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["path", "is_default", "chosen", "missing", "generation"])) return null;
  return decodeOpenCodeTarget(item);
}

function decodeModelField(value: unknown): ModelField | null {
  const item = record(value);
  if (!item) return null;
  if (item.kind === "root") {
    return exactKeys(item, ["kind"]) ? { kind: "root" } : null;
  }
  if (item.kind === "small_model") {
    return exactKeys(item, ["kind"]) ? { kind: "small_model" } : null;
  }
  if (item.kind === "agent") {
    if (!exactKeys(item, ["kind", "agent_id"]) || !safeSlug(item.agent_id)) return null;
    return { kind: "agent", agent_id: item.agent_id };
  }
  return null;
}

function safeScope(value: unknown): value is AgentScope {
  return value === "primary" || value === "subagent" || value === "all";
}

function safeRoute(value: unknown): value is string {
  return typeof value === "string" && /^[a-z0-9][a-z0-9._-]{0,63}$/.test(value);
}

function safeRouteProtocol(value: unknown): value is RouteProtocol {
  return value === "chat" || value === "responses";
}

function decodeRouteProtocolProjection(value: unknown): RouteProtocolProjection | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["route", "protocol"]) || !safeRoute(item.route)) return null;
  if (item.protocol !== null && !safeRouteProtocol(item.protocol)) return null;
  return { route: item.route, protocol: item.protocol };
}

export function decodeRouteProtocols(value: unknown): RouteProtocolProjection[] | null {
  if (!Array.isArray(value) || value.length > MAX_ARRAY) return null;
  const rows = Array.from(value, decodeRouteProtocolProjection);
  const protocols = rows.filter(row => row !== null);
  if (rows.length !== protocols.length || new Set(protocols.map(row => row.route)).size !== protocols.length) return null;
  return protocols;
}

function decodeModelProjection(value: unknown): ModelProjection | null {
  const item = record(value);
  if (!item || !exactKeys(item, [
    "field", "value", "editable", "inherited", "scope", "input_limit", "reason",
  ])) return null;
  const field = decodeModelField(item.field);
  if (!field || typeof item.editable !== "boolean" || typeof item.inherited !== "boolean") return null;
  if (item.value !== null && !safeModelRef(item.value)) return null;
  if (item.reason !== null && !safeText(item.reason)) return null;
  if (item.scope !== null && !safeScope(item.scope)) return null;
  if (field.kind !== "agent" && item.scope !== null) return null;
  if (item.input_limit !== null
    && (typeof item.input_limit !== "number" || !Number.isSafeInteger(item.input_limit) || item.input_limit <= 0)) return null;
  return {
    field,
    value: item.value,
    editable: item.editable,
    inherited: item.inherited,
    scope: item.scope,
    input_limit: item.input_limit,
    reason: item.reason,
  };
}

function numericId(value: unknown): value is string {
  return typeof value === "string" && validGeneration(value);
}

function decodeStringList(value: unknown, validate: (item: unknown) => boolean): string[] | null {
  const items = safeArray(value, validate);
  return items ? items as string[] : null;
}

function fieldKey(field: ModelField): string {
  return field.kind === "agent" ? `agent:${field.agent_id}` : field.kind;
}

function decodeProjectionFields(value: unknown): ModelProjection[] | null {
  if (!Array.isArray(value) || value.length === 0 || value.length > MAX_ARRAY) return null;
  const fields = Array.from(value, decodeModelProjection);
  if (fields.some(field => field === null)) return null;
  const keys = new Set<string>();
  let root = false;
  for (const field of fields as ModelProjection[]) {
    const key = fieldKey(field.field);
    if (keys.has(key)) return null;
    keys.add(key);
    if (field.field.kind === "root") root = true;
  }
  return root ? fields as ModelProjection[] : null;
}

export function isOpenCodeConfigPath(value: unknown): value is string {
  if (typeof value !== "string" || !value.startsWith("/") || value.includes("\0")) return false;
  if (new TextEncoder().encode(value).byteLength > MAX_PATH_BYTES) return false;
  if (value.split("/").includes("..")) return false;
  const name = value.slice(value.lastIndexOf("/") + 1);
  const dot = name.lastIndexOf(".");
  if (dot <= 0) return false;
  const extension = name.slice(dot + 1).toLowerCase();
  return extension === "json" || extension === "jsonc";
}

export function decodeOpenCodeTarget(value: unknown): OpenCodeTarget | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  const item = value as Record<string, unknown>;
  const path = item.path;
  const isDefault = item.is_default;
  const chosen = item.chosen;
  const missing = item.missing;
  const generation = item.generation;
  if (!isOpenCodeConfigPath(path) || typeof isDefault !== "boolean"
    || typeof chosen !== "boolean" || typeof missing !== "boolean"
    || typeof generation !== "string") return null;
  if (!validGeneration(generation)) return null;
  return {
    path,
    is_default: isDefault,
    chosen,
    missing,
    generation,
  };
}

export function decodeConfigProjection(value: unknown): ConfigProjection | null {
  const item = record(value);
  if (!item || !exactKeys(item, [
    "target", "baseline_id", "exists", "fields", "opencode_models",
    "router_models", "router_declared", "router_disabled", "route_protocols",
    "router_ready", "warnings", "undo_id",
  ])) return null;
  const target = decodeStrictTarget(item.target);
  const fields = decodeProjectionFields(item.fields);
  const opencode = decodeStringList(item.opencode_models, safeOpenCodeModelRef);
  const router = decodeStringList(item.router_models, safeRouterModelRef);
  const declared = decodeStringList(item.router_declared, safeRouterModelRef);
  const disabled = decodeStringList(item.router_disabled, safeToken);
  const routeProtocols = decodeRouteProtocols(item.route_protocols);
  const warnings = decodeStringList(item.warnings, safeText);
  if (!target || !fields || !opencode || !router || !declared || !disabled
    || !routeProtocols || !warnings) return null;
  if (!numericId(item.baseline_id) || typeof item.exists !== "boolean"
    || typeof item.router_ready !== "boolean") return null;
  if (item.undo_id !== null && !numericId(item.undo_id)) return null;
  return {
    target,
    baseline_id: item.baseline_id,
    exists: item.exists,
    fields,
    opencode_models: opencode,
    router_models: router,
    router_declared: declared,
    router_disabled: disabled,
    route_protocols: routeProtocols,
    router_ready: item.router_ready,
    warnings,
    undo_id: item.undo_id as string | null,
  };
}

export function decodeConfigPreview(value: unknown): ConfigPreview | null {
  const item = record(value);
  if (!item || !exactKeys(item, [
    "target", "baseline_id", "draft_revision", "plan_id", "lines", "warnings",
  ])) return null;
  const target = decodeStrictTarget(item.target);
  const lines = decodeStringList(item.lines, safeText);
  const warnings = decodeStringList(item.warnings, safeText);
  if (!target || !lines || !warnings || !safeText(item.draft_revision, 256)
    || !numericId(item.baseline_id) || !numericId(item.plan_id)) return null;
  return {
    target,
    baseline_id: item.baseline_id,
    draft_revision: item.draft_revision,
    plan_id: item.plan_id,
    lines,
    warnings,
  };
}

export function decodeConfigWriteResult(value: unknown): ConfigWriteResult | null {
  const item = record(value);
  if (!item || !exactKeys(item, ["projection", "status"]) || item.status !== "saved") return null;
  const projection = decodeConfigProjection(item.projection);
  return projection ? { projection, status: "saved" } : null;
}

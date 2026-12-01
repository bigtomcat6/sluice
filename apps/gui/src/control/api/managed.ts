// Strict WebView-side contract for the additive managed OpenCode namespace.
//
// The native boundary already rejects duplicate JSON names and keeps the scope
// capability in a private file. This module keeps the same closed shape on the
// WebView side so an unsafe native reply can never enter component state or be
// rendered. Revisions stay decimal strings and are compared with BigInt; the
// API target config_revision is the Core 64-hex document digest, not a decimal
// managed generation.

export type ManagedMethod = "chatgpt-token-sharing" | "chatgpt-browser" | "chatgpt-headless" | "unknown";
export type ManagedCatalogStatus = "unknown" | "available" | "needs_auth" | "unavailable";
export type ManagedScopeStatus = "active" | "expired" | "revoked";

export interface ManagedModel {
  id: string;
  label?: string;
  capabilities: string[];
}

export interface ManagedCatalog {
  connection_ref: string;
  label: string;
  method: ManagedMethod;
  status: ManagedCatalogStatus;
  models: ManagedModel[];
}

export type ManagedTarget =
  | {
      kind: "api";
      endpoint: string;
      provider: string;
      model: string;
      config_revision: string;
    }
  | {
      kind: "subscription";
      connection_ref: string;
      model: string;
    };

export interface ManagedPendingSelection {
  selection_revision: string;
  target: ManagedTarget;
  set_at: string;
}

export interface ManagedCurrentBinding {
  binding_id: string;
  session_hash: string;
  human_root_hash: string;
  selection_revision: string;
  target: ManagedTarget;
  claimed_at: string;
  expires_at: string;
}

export interface ManagedCapabilities {
  allocation_supported: false;
  automatic_retry: false;
}

export interface ManagedScopeProjection {
  scope_id: string;
  instance_id: string;
  location: string;
  epoch: string;
  selection_revision: string;
  catalog_revision?: string;
  catalog: ManagedCatalog[];
  pending: ManagedPendingSelection | null;
  current: ManagedCurrentBinding | null;
  status: ManagedScopeStatus;
  capabilities: ManagedCapabilities;
}

export interface ManagedScopeList {
  scopes: ManagedScopeProjection[];
}

export interface ManagedSelectionRequest {
  selection_revision: string;
  target: ManagedTarget;
}

export interface ManagedRevokeResult {
  revoked: boolean;
}

export interface ManagedPairReceipt {
  scope: ManagedScopeProjection;
  expires_at: string;
}

export interface ManagedCatalogList {
  catalog: ManagedCatalog[];
}

export interface ManagedUnsupportedStatus {
  code: string;
  message: string;
}

export interface ManagedNativeStatus {
  target: {
    path: string;
    is_default: boolean;
    generation: string;
  };
  configured: boolean;
  paired: boolean;
  bridge_ready: boolean;
  accounts_available: boolean;
  identify_supported: boolean;
  resource_ready: boolean;
  instance_label: string | null;
  location: string | null;
  expires_at: string | null;
  unsupported?: ManagedUnsupportedStatus | null;
  model: string;
}

export interface ManagedNativePreview {
  id: number;
  path: string;
  generation: string;
  lines: string[];
}

export interface ManagedNativeWrite {
  path: string;
  generation: string;
  undo_id: string;
  status: "saved";
}

export interface ManagedError {
  code: string;
  message: string;
}

export class ManagedDecodeError extends Error {
  constructor(message = "managed_decode") {
    super(message);
    this.name = "ManagedDecodeError";
  }
}

const DECIMAL = /^(0|[1-9][0-9]{0,18})$/;
const HASH = /^[0-9a-f]{64}$/;
const SCOPE_ID = /^[0-9a-f]{32}$/;
const ENDPOINT = /^[a-z][a-z0-9_-]{0,31}$/;
const PROVIDER = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const MODEL = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const OPAQUE = /^[A-Za-z0-9._~-]+$/;
const BINDING = /^[A-Za-z0-9_-]+$/;
const CODE = /^[a-z0-9_]{1,64}$/;
const METHODS = new Set<ManagedMethod>(["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless", "unknown"]);
const CATALOG_STATUS = new Set<ManagedCatalogStatus>(["unknown", "available", "needs_auth", "unavailable"]);
const SCOPE_STATUS = new Set<ManagedScopeStatus>(["active", "expired", "revoked"]);

function fail(): never {
  throw new ManagedDecodeError();
}

function object(raw: unknown): Record<string, unknown> {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) fail();
  return raw as Record<string, unknown>;
}

function allow(value: Record<string, unknown>, allowed: readonly string[]): void {
  for (const key of Object.keys(value)) {
    if (!allowed.includes(key)) fail();
  }
}

function need(value: Record<string, unknown>, required: readonly string[]): void {
  for (const key of required) {
    if (!Object.hasOwn(value, key)) fail();
  }
}

function text(value: unknown, max: number, empty = false): string {
  if (typeof value !== "string" || value.length > max || (!empty && value.length === 0)) fail();
  if (!value.isWellFormed() || /[\u0000-\u001f\u007f-\u009f]/.test(value)) fail();
  return value;
}

function bool(value: unknown): boolean {
  if (typeof value !== "boolean") fail();
  return value;
}

function decimal(value: unknown): string {
  const result = text(value, 19);
  if (!DECIMAL.test(result)) fail();
  return result;
}

function timestamp(value: unknown): string {
  const result = text(value, 40);
  if (Number.isNaN(Date.parse(result))) fail();
  return result;
}

function hash(value: unknown): string {
  const result = text(value, 64);
  if (!HASH.test(result)) fail();
  return result;
}

function array(value: unknown, max: number): unknown[] {
  if (!Array.isArray(value) || value.length > max) fail();
  return value;
}

function optionalText(value: unknown, max: number): string | null {
  return value === null ? null : text(value, max);
}

function decodeModel(raw: unknown): ManagedModel {
  const value = object(raw);
  allow(value, ["id", "label", "capabilities"]);
  need(value, ["id", "capabilities"]);
  const id = text(value.id, 64);
  if (!MODEL.test(id)) fail();
  const capabilities = array(value.capabilities, 8).map((entry) => text(entry, 32));
  if (new Set(capabilities).size !== capabilities.length) fail();
  const label = Object.hasOwn(value, "label") ? text(value.label, 128, true) : undefined;
  return { id, capabilities, ...(label === undefined ? {} : { label }) };
}

export function decodeManagedCatalog(raw: unknown): ManagedCatalog {
  const value = object(raw);
  allow(value, ["connection_ref", "label", "method", "status", "models"]);
  need(value, ["connection_ref", "label", "method", "status", "models"]);
  const connection_ref = text(value.connection_ref, 256, true);
  if (connection_ref !== "" && !OPAQUE.test(connection_ref)) fail();
  const method = text(value.method, 32);
  if (!METHODS.has(method as ManagedMethod)) fail();
  const status = text(value.status, 32);
  if (!CATALOG_STATUS.has(status as ManagedCatalogStatus)) fail();
  return {
    connection_ref,
    label: text(value.label, 128, true),
    method: method as ManagedMethod,
    status: status as ManagedCatalogStatus,
    models: array(value.models, 64).map(decodeModel),
  };
}

export function decodeManagedTarget(raw: unknown): ManagedTarget {
  const value = object(raw);
  const kind = text(value.kind, 16);
  if (kind === "api") {
    allow(value, ["kind", "endpoint", "provider", "model", "config_revision"]);
    need(value, ["kind", "endpoint", "provider", "model", "config_revision"]);
    const endpoint = text(value.endpoint, 32);
    const provider = text(value.provider, 64);
    const model = text(value.model, 64);
    const config_revision = hash(value.config_revision);
    if (!ENDPOINT.test(endpoint) || !PROVIDER.test(provider) || !MODEL.test(model)) fail();
    return { kind, endpoint, provider, model, config_revision };
  }
  if (kind === "subscription") {
    allow(value, ["kind", "connection_ref", "model"]);
    need(value, ["kind", "connection_ref", "model"]);
    const connection_ref = text(value.connection_ref, 256);
    const model = text(value.model, 64);
    if (!OPAQUE.test(connection_ref) || !MODEL.test(model)) fail();
    return { kind, connection_ref, model };
  }
  return fail();
}

function decodePending(raw: unknown): ManagedPendingSelection {
  const value = object(raw);
  allow(value, ["selection_revision", "target", "set_at"]);
  need(value, ["selection_revision", "target", "set_at"]);
  return {
    selection_revision: decimal(value.selection_revision),
    target: decodeManagedTarget(value.target),
    set_at: timestamp(value.set_at),
  };
}

function decodeCurrent(raw: unknown): ManagedCurrentBinding {
  const value = object(raw);
  allow(value, ["binding_id", "session_hash", "human_root_hash", "selection_revision", "target", "claimed_at", "expires_at"]);
  need(value, ["binding_id", "session_hash", "human_root_hash", "selection_revision", "target", "claimed_at", "expires_at"]);
  const binding_id = text(value.binding_id, 64);
  if (!BINDING.test(binding_id)) fail();
  return {
    binding_id,
    session_hash: hash(value.session_hash),
    human_root_hash: hash(value.human_root_hash),
    selection_revision: decimal(value.selection_revision),
    target: decodeManagedTarget(value.target),
    claimed_at: timestamp(value.claimed_at),
    expires_at: timestamp(value.expires_at),
  };
}

function decodeCapabilities(raw: unknown): ManagedCapabilities {
  const value = object(raw);
  allow(value, ["allocation_supported", "automatic_retry"]);
  need(value, ["allocation_supported", "automatic_retry"]);
  if (value.allocation_supported !== false || value.automatic_retry !== false) fail();
  return { allocation_supported: false, automatic_retry: false };
}

export function decodeManagedScope(raw: unknown): ManagedScopeProjection {
  const value = object(raw);
  allow(value, ["scope_id", "instance_id", "location", "epoch", "selection_revision", "catalog_revision", "catalog", "pending", "current", "status", "capabilities"]);
  need(value, ["scope_id", "instance_id", "location", "epoch", "selection_revision", "catalog", "pending", "current", "status", "capabilities"]);
  const scope_id = text(value.scope_id, 32);
  if (!SCOPE_ID.test(scope_id)) fail();
  const status = text(value.status, 16);
  if (!SCOPE_STATUS.has(status as ManagedScopeStatus)) fail();
  const catalog_revision = Object.hasOwn(value, "catalog_revision") ? decimal(value.catalog_revision) : undefined;
  return {
    scope_id,
    instance_id: text(value.instance_id, 256),
    location: text(value.location, 4096),
    epoch: decimal(value.epoch),
    selection_revision: decimal(value.selection_revision),
    ...(catalog_revision === undefined ? {} : { catalog_revision }),
    catalog: array(value.catalog, 64).map(decodeManagedCatalog),
    pending: value.pending === null ? null : decodePending(value.pending),
    current: value.current === null ? null : decodeCurrent(value.current),
    status: status as ManagedScopeStatus,
    capabilities: decodeCapabilities(value.capabilities),
  };
}

export function decodeManagedScopeList(raw: unknown): ManagedScopeList {
  const value = object(raw);
  allow(value, ["scopes"]);
  need(value, ["scopes"]);
  const scopes = array(value.scopes, 32).map(decodeManagedScope);
  if (new Set(scopes.map((scope) => scope.scope_id)).size !== scopes.length) fail();
  return { scopes };
}

export function decodeManagedPairReceipt(raw: unknown): ManagedPairReceipt {
  const value = object(raw);
  allow(value, ["scope", "expires_at"]);
  need(value, ["scope", "expires_at"]);
  return { scope: decodeManagedScope(value.scope), expires_at: timestamp(value.expires_at) };
}

export function decodeManagedCatalogList(raw: unknown): ManagedCatalogList {
  const value = object(raw);
  allow(value, ["catalog"]);
  need(value, ["catalog"]);
  const catalog = array(value.catalog, 64).map(decodeManagedCatalog);
  if (new Set(catalog.map((entry) => entry.connection_ref).filter(Boolean)).size !== catalog.filter((entry) => entry.connection_ref).length) fail();
  return { catalog };
}

export function decodeManagedRevoke(raw: unknown): ManagedRevokeResult {
  const value = object(raw);
  allow(value, ["revoked"]);
  need(value, ["revoked"]);
  return { revoked: bool(value.revoked) };
}

export function decodeManagedError(raw: unknown): ManagedError {
  const value = object(raw);
  allow(value, ["error"]);
  need(value, ["error"]);
  const error = object(value.error);
  allow(error, ["code", "message"]);
  need(error, ["code", "message"]);
  const code = text(error.code, 64);
  if (!CODE.test(code)) fail();
  return { code, message: text(error.message, 240, true) };
}

export function decodeManagedNativeStatus(raw: unknown): ManagedNativeStatus {
  const value = object(raw);
  allow(value, ["target", "configured", "paired", "bridge_ready", "accounts_available", "identify_supported", "resource_ready", "instance_label", "location", "expires_at", "unsupported", "model"]);
  need(value, ["target", "configured", "paired", "bridge_ready", "accounts_available", "identify_supported", "resource_ready", "instance_label", "location", "expires_at", "model"]);
  const target = object(value.target);
  allow(target, ["path", "is_default", "generation"]);
  need(target, ["path", "is_default", "generation"]);
  return {
    target: {
      path: text(target.path, 4096),
      is_default: bool(target.is_default),
      generation: text(target.generation, 128),
    },
    configured: bool(value.configured),
    paired: bool(value.paired),
    bridge_ready: bool(value.bridge_ready),
    accounts_available: bool(value.accounts_available),
    identify_supported: bool(value.identify_supported),
    resource_ready: bool(value.resource_ready),
    instance_label: optionalText(value.instance_label, 256),
    location: optionalText(value.location, 4096),
    expires_at: value.expires_at === null ? null : timestamp(value.expires_at),
    unsupported: value.unsupported === undefined || value.unsupported === null ? null : decodeUnsupported(value.unsupported),
    model: text(value.model, 128),
  };
}

function decodeUnsupported(raw: unknown): ManagedUnsupportedStatus {
  const value = object(raw);
  allow(value, ["code", "message"]);
  need(value, ["code", "message"]);
  const code = text(value.code, 64);
  if (!CODE.test(code)) fail();
  return { code, message: text(value.message, 240) };
}

export function decodeManagedNativePreview(raw: unknown): ManagedNativePreview {
  const value = object(raw);
  allow(value, ["id", "path", "generation", "lines"]);
  need(value, ["id", "path", "generation", "lines"]);
  if (typeof value.id !== "number" || !Number.isSafeInteger(value.id) || value.id < 0) fail();
  const lines = array(value.lines, 64).map((line) => text(line, 1024, true));
  return {
    id: value.id,
    path: text(value.path, 4096),
    generation: text(value.generation, 128),
    lines,
  };
}

export function decodeManagedNativeWrite(raw: unknown): ManagedNativeWrite {
  const value = object(raw);
  allow(value, ["path", "generation", "undo_id", "status"]);
  need(value, ["path", "generation", "undo_id", "status"]);
  if (value.status !== "saved") fail();
  const undo_id = text(value.undo_id, 128);
  if (!OPAQUE.test(undo_id)) fail();
  return {
    path: text(value.path, 4096),
    generation: text(value.generation, 128),
    undo_id,
    status: "saved",
  };
}

export function decodeManagedSelectionRequest(raw: unknown): ManagedSelectionRequest {
  const value = object(raw);
  allow(value, ["selection_revision", "target"]);
  need(value, ["selection_revision", "target"]);
  return { selection_revision: decimal(value.selection_revision), target: decodeManagedTarget(value.target) };
}

export function isManagedHash(value: string): boolean {
  return HASH.test(value);
}

export function isManagedScopeID(value: string): boolean {
  return SCOPE_ID.test(value);
}

export function isManagedDecimal(value: string): boolean {
  return DECIMAL.test(value);
}

export function isSelectableCatalog(entry: ManagedCatalog): boolean {
  return entry.status === "available" && entry.method !== "unknown" && entry.connection_ref !== "" && entry.models.length > 0;
}

export function catalogDisabledReason(entry: ManagedCatalog): string {
  if (entry.method === "unknown") return "method 未识别（不猜测）";
  if (entry.status === "needs_auth") return "需要重新认证";
  if (entry.status === "unavailable") return "不可用";
  if (entry.status === "unknown") return "状态未知";
  if (entry.connection_ref === "") return "缺少 connection_ref";
  if (entry.models.length === 0) return "没有可用模型";
  return "";
}

export function managedMessage(code: string): string {
  switch (code) {
    case "managed_allocation_unsupported":
      return "Core 不支持把 allocation 路径作为 managed 目标；首版无 allocation 与自动重试，未更改选择，也不会自动换 provider。";
    case "history_incompatible":
      return "当前 OpenCode 历史与 managed 切换不兼容；不会自动删除消息、摘要或新建 session，需要人工处理。";
    case "selection_conflict":
      return "选择版本已变化；已保留原状态，请刷新后重试。";
    case "scope_conflict":
      return "配对版本或实例已变化；已保留原状态，请刷新后重试。";
    case "selection_invalid":
      return "选择内容无效；未写入下一轮。";
    case "catalog_invalid":
    case "catalog_conflict":
      return "账号目录无效或版本已变化；请重新读取账号目录，不会猜测账号。";
    case "scope_not_found":
      return "配对 scope 不存在或已被移除。";
    case "scope_revoked":
      return "配对已撤销；不会继续选择或执行。";
    case "scope_expired":
      return "配对已过期；请重新配对，不会乐观继续。";
    case "capability_invalid":
      return "配对凭据无效；请重新配对。";
    case "target_unsupported":
      return "该目标不受支持；未更改下一轮选择。";
    case "target_unavailable":
      return "该目标当前不可用；未更改下一轮选择。";
    case "credential_unavailable":
      return "目标凭据不可用；未更改下一轮选择。";
    case "claim_conflict":
      return "本轮绑定已变化；不会重试或自动换 provider。";
    case "binding_not_found":
    case "binding_capacity":
    case "binding_terminal":
    case "binding_expired":
    case "binding_scope_mismatch":
    case "permit_conflict":
    case "permit_consumed":
    case "permit_expired":
      return "绑定或许可已失效或达到容量；需要重新 claim，不会乐观重放。";
    case "native_unavailable":
      return "原生 managed 接口未接或不可用；相关操作已禁用，不会回退旧 strict 或伪造成功。";
    case "unsupported":
      return "此平台不支持该原生能力；相关操作已禁用。";
    case "opencode_conflict":
      return "OpenCode 配置或文件已变化；未写入或未撤销。请重新预览，不自动重试。";
    case "opencode_unsupported":
      return "当前 OpenCode 配置不支持 managed 写入。";
    case "opencode_recovery_required":
      return "写入结果不确定；请按原生恢复流程核对，不自动重试。";
    case "config_invalid":
      return "当前 OpenCode 配置无效；未写入。";
    case "settings_invalid":
      return "原生私有状态无效；请检查权限或重新配对。";
    case "connect_failed":
    case "timeout":
      return "原生桥不可达或超时；未确认操作生效。";
    case "too_large":
      return "返回内容过大，已拒绝。";
    case "io":
      return "本地文件读取或写入失败；未确认成功。";
    case "protocol":
    case "managed_decode":
      return "返回包含未允许字段或格式无效；已拒绝，未显示或应用。";
    case "invalid_request":
      return "请求无效。";
    case "authentication_required":
      return "控制面要求重新认证；已停止本次操作。";
    case "unavailable":
      return "managed 控制面暂不可用；未确认操作生效。";
    default:
      return `操作失败（${code}）；未确认生效。`;
  }
}

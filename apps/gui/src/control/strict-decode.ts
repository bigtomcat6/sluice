import { hasDuplicateJSONKeys } from "./api/client"

export type StrictCatalogEntry = {
  id: string
  label: string
  kind: "api" | "subscription"
  capabilities: string[]
  status: "available" | "unsupported" | "disabled"
  reason?: string
}

export type StrictSelection = {
  endpoint: string
  provider: string
  model: string
  config_revision: string
  revision: number
  set_at: string
}

export type StrictBinding = {
  id: string
  session_hash: string
  human_root_hash: string
  endpoint: string
  provider: string
  model: string
  config_revision: string
  claimed_at: string
  expires_at: string
  state: "active" | "failed" | "expired" | "released"
  failure_code?: string
}

export type StrictScope = {
  id: string
  instance_id: string
  location: string
  created_at: string
  expires_at: string
  revision: number
  selection_revision: number
  catalog: StrictCatalogEntry[]
  selection: StrictSelection | null
  bindings: StrictBinding[]
}

const SLUG = /^[a-z0-9][a-z0-9._-]{0,63}$/
const HASH = /^[0-9a-f]{64}$/
const SCOPE = /^[0-9a-f]{32}$/
const CONTROL = /[\u0000-\u001f\u007f-\u009f]/u
const encoder = new TextEncoder()
const exact = (value: unknown): Record<string, unknown> => {
  if (typeof value !== "object" || value === null || Array.isArray(value)) throw new Error("invalid_type")
  return value as Record<string, unknown>
}
const own = (value: Record<string, unknown>, key: string): unknown => {
  if (!Object.hasOwn(value, key)) throw new Error("missing_field")
  return value[key]
}
const safeText = (value: unknown, max = 256): string => {
  if (typeof value !== "string" || !value.isWellFormed() || CONTROL.test(value) || encoder.encode(value).byteLength > max) throw new Error("invalid_type")
  return value
}
const slug = (value: unknown): string => { const text = safeText(value); if (!SLUG.test(text)) throw new Error("invalid_type"); return text }
const stamp = (value: unknown): string => {
  const text = safeText(value, 35)
  if (!/^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?Z$/.test(text)) throw new Error("invalid_timestamp")
  return text
}
const integer = (value: unknown, zero = true): number => {
  if (typeof value !== "number" || !Number.isSafeInteger(value) || value < (zero ? 0 : 1)) throw new Error("invalid_number")
  return value
}
const array = <T>(value: unknown, cap: number, decode: (entry: unknown) => T): T[] => {
  if (!Array.isArray(value) || value.length > cap) throw new Error("invalid_number")
  return value.map(decode)
}
const object = (value: unknown, required: readonly string[], optional: readonly string[] = []): Record<string, unknown> => {
  const record = exact(value)
  if (required.some((key) => !Object.hasOwn(record, key)) || Object.keys(record).some((key) => !required.includes(key) && !optional.includes(key))) throw new Error("invalid_type")
  return record
}

function catalogEntry(value: unknown): StrictCatalogEntry {
  const record = object(value, ["id", "label", "kind", "capabilities", "status"], ["reason"])
  const kind = safeText(record.kind, 16)
  if (kind !== "api" && kind !== "subscription") throw new Error("invalid_enum")
  const status = safeText(record.status, 16)
  if (status !== "available" && status !== "unsupported" && status !== "disabled") throw new Error("invalid_enum")
  const capabilities = array(record.capabilities, 8, (entry) => safeText(entry, 32))
  const reason = record.reason === undefined ? undefined : safeText(record.reason, 240)
  if (status === "unsupported" && reason === undefined) throw new Error("missing_field")
  if (kind === "subscription" && status !== "unsupported") throw new Error("invalid_enum")
  return { id: safeText(record.id, 64), label: safeText(record.label, 128), kind, capabilities, status, ...(reason === undefined ? {} : { reason }) }
}

function selection(value: unknown): StrictSelection {
  const record = object(value, ["endpoint", "provider", "model", "config_revision", "revision", "set_at"])
  const revision = integer(record.revision)
  return { endpoint: slug(record.endpoint), provider: slug(record.provider), model: slug(record.model), config_revision: safeText(record.config_revision, 64), revision, set_at: stamp(record.set_at) }
}

function binding(value: unknown): StrictBinding {
  const record = object(value, ["id", "session_hash", "human_root_hash", "endpoint", "provider", "model", "config_revision", "claimed_at", "expires_at", "state"], ["failure_code"])
  const state = safeText(record.state, 16)
  if (!["active", "failed", "expired", "released"].includes(state)) throw new Error("invalid_enum")
  return {
    id: safeText(record.id, 64),
    session_hash: safeText(record.session_hash, 64),
    human_root_hash: safeText(record.human_root_hash, 64),
    endpoint: slug(record.endpoint),
    provider: slug(record.provider),
    model: slug(record.model),
    config_revision: safeText(record.config_revision, 64),
    claimed_at: stamp(record.claimed_at),
    expires_at: stamp(record.expires_at),
    state: state as StrictBinding["state"],
    ...(record.failure_code === undefined ? {} : { failure_code: safeText(record.failure_code, 64) }),
  }
}

function scope(value: unknown): StrictScope {
  const record = object(value, ["id", "instance_id", "location", "created_at", "expires_at", "revision", "selection_revision", "catalog", "selection", "bindings"])
  const id = safeText(record.id, 32)
  if (!SCOPE.test(id)) throw new Error("invalid_type")
  const selectionRevision = integer(record.selection_revision)
  return {
    id,
    instance_id: safeText(record.instance_id),
    location: safeText(record.location, 4096),
    created_at: stamp(record.created_at),
    expires_at: stamp(record.expires_at),
    revision: integer(record.revision),
    selection_revision: selectionRevision,
    catalog: array(record.catalog, 64, catalogEntry),
    selection: record.selection === null ? null : selection(record.selection),
    bindings: array(record.bindings, 256, binding),
  }
}

// decodeStrictScopes is the exact WebView boundary. Unknown additive fields,
// capability/token/credential names and wrong shapes are rejected rather than
// retained or displayed.
export function decodeStrictScopes(raw: unknown): StrictScope[] {
  const record = object(raw, ["scopes"])
  return array(record.scopes, 32, scope)
}

// decodeStrictScopesJSON rejects duplicate names before JSON.parse so a
// repeated capability-looking field cannot disappear into the last value.
export function decodeStrictScopesJSON(raw: string): StrictScope[] {
  if (hasDuplicateJSONKeys(raw)) throw new Error("invalid_json")
  const value: unknown = JSON.parse(raw)
  return decodeStrictScopes(value)
}

export const strictHash = HASH

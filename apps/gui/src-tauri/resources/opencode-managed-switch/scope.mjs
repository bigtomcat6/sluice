/**
 * Scope identity and the safe connection catalog.
 *
 * The scope key binds one OpenCode instance, one canonical project location and
 * one pairing epoch. Connection references are opaque, deterministic within a
 * scope and derived from the native connection ID; a label is never used to
 * re-bind a reference. A lost mapping therefore invalidates the reference
 * instead of guessing another account with the same label.
 */

import { createHash } from "node:crypto"
import { METHODS, isMethod, methodModels } from "./profiles.mjs"

const SCOPE_ID = /^[0-9a-f]{32}$/
const DECIMAL = /^(0|[1-9][0-9]{0,18})$/
const OPAQUE = /^[A-Za-z0-9._~-]{1,256}$/
const PRINTABLE_LIMIT = 4096

export class ScopeError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "ScopeError"
    this.code = code
  }
}

export function normalizeScope(value) {
  if (!isRecord(value)) fail("scope_invalid", "scope must be an object")
  assertOnlyKeys(value, ["scope_id", "instance_id", "location", "epoch"], "scope")
  const scopeID = required(value.scope_id, "scope.scope_id", 32)
  if (!SCOPE_ID.test(scopeID)) fail("scope_invalid", "scope.scope_id must be 32 lowercase hex characters")
  const instanceID = printable(value.instance_id, "scope.instance_id", 256)
  const location = canonicalLocation(value.location)
  const epoch = required(value.epoch, "scope.epoch", 19)
  if (!DECIMAL.test(epoch)) fail("scope_invalid", "scope.epoch must be a canonical decimal string")
  return Object.freeze({ scopeID, instanceID, location, epoch })
}

/** Accept either the wire (snake_case) or normalized scope object. */
export function normalizeScopeLike(value) {
  if (isRecord(value) && typeof value.scopeID === "string") {
    return normalizeScope({
      scope_id: value.scopeID,
      instance_id: value.instanceID,
      location: value.location,
      epoch: value.epoch,
    })
  }
  return normalizeScope(value)
}

export function canonicalLocation(value) {
  const raw = printable(value, "scope.location", PRINTABLE_LIMIT)
  if (!raw.startsWith("/")) fail("scope_invalid", "scope.location must be absolute")
  if (raw.split("/").some((part) => part === "." || part === ".."))
    fail("scope_invalid", "scope.location must not contain . or ..")
  const parts = raw.split("/").filter(Boolean)
  return parts.length === 0 ? "/" : `/${parts.join("/")}`
}

export function sameScope(a, b) {
  return (
    a.scopeID === b.scopeID &&
    a.instanceID === b.instanceID &&
    a.location === b.location &&
    a.epoch === b.epoch
  )
}

export function encodeScope(scope) {
  return Buffer.from(
    JSON.stringify({
      scope_id: scope.scopeID,
      instance_id: scope.instanceID,
      location: scope.location,
      epoch: scope.epoch,
    }),
    "utf8",
  ).toString("base64url")
}

export function decodeScope(value) {
  if (typeof value !== "string" || value.length === 0 || value.length > 8192)
    fail("scope_invalid", "scope header is missing or oversized")
  let parsed
  try {
    parsed = JSON.parse(Buffer.from(value, "base64url").toString("utf8"))
  } catch {
    fail("scope_invalid", "scope header is not valid JSON")
  }
  if (!isRecord(parsed)) fail("scope_invalid", "scope header must be an object")
  assertOnlyKeys(parsed, ["scope_id", "instance_id", "location", "epoch"], "scope header")
  return normalizeScope({
    scope_id: parsed.scope_id,
    instance_id: parsed.instance_id,
    location: parsed.location,
    epoch: parsed.epoch,
  })
}

/**
 * Opaque native connection reference. It is stable for the same scope and
 * native connection ID and changes when either changes. The native ID never
 * leaves this process; the ref is the only value published to Core/WebView.
 */
export function connectionRef(scope, nativeID) {
  const id = required(nativeID, "connection.id", 256)
  return createHash("sha256")
    .update(
      JSON.stringify([
        "modelrouter-managed-connection-ref-v1",
        scope.scopeID,
        scope.instanceID,
        scope.location,
        scope.epoch,
        id,
      ]),
    )
    .digest("base64url")
}

export function isConnectionRef(value) {
  return typeof value === "string" && OPAQUE.test(value)
}

/**
 * One safe catalog entry. `methodID` is only known after an explicit
 * identification; without it the method/status stay unknown and no execution
 * may be authorized for this entry.
 */
export function catalogEntry(input) {
  const ref = required(input.connectionRef, "catalog.connection_ref", 256)
  if (!OPAQUE.test(ref)) fail("catalog_invalid", "catalog connection_ref is invalid")
  const label = printable(input.label, "catalog.label", 128)
  const method = input.methodID === undefined ? "unknown" : input.methodID
  if (method !== "unknown" && !isMethod(method)) fail("catalog_invalid", "catalog method is unknown")
  const status = input.status ?? "unknown"
  if (!["unknown", "available", "needs_auth", "unavailable"].includes(status))
    fail("catalog_invalid", "catalog status is unknown")
  const models =
    method === "unknown"
      ? []
      : (input.models ?? methodModels(method)).map((model) => ({
          id: required(model.id, "catalog.model.id", 64),
          ...(model.label === undefined ? {} : { label: printable(model.label, "catalog.model.label", 128) }),
          capabilities: [...(model.capabilities ?? ["tools", "text"])],
        }))
  return Object.freeze({
    connection_ref: ref,
    label,
    method,
    status,
    models: Object.freeze(models.map((model) => Object.freeze({ ...model, capabilities: Object.freeze([...model.capabilities]) }))),
  })
}

/** Validate a safe catalog array returned by Core. */
export function validateCatalog(value) {
  if (!Array.isArray(value) || value.length > 64) fail("catalog_invalid", "catalog must be an array of at most 64 entries")
  const seen = new Set()
  const out = []
  for (const entry of value) {
    if (!isRecord(entry)) fail("catalog_invalid", "catalog entry must be an object")
    assertOnlyKeys(entry, ["connection_ref", "label", "method", "status", "models"], "catalog entry")
    const normalized = catalogEntry({
      connectionRef: entry.connection_ref,
      label: entry.label,
      methodID: entry.method,
      status: entry.status,
      models: entry.models,
    })
    if (seen.has(normalized.connection_ref)) fail("catalog_invalid", "catalog connection_ref is duplicated")
    seen.add(normalized.connection_ref)
    out.push(normalized)
  }
  return Object.freeze(out)
}

/** The three fixed methods are the only executable subscription methods. */
export function executableMethod(value) {
  return isMethod(value) ? value : undefined
}

export { METHODS }

function required(value, where, max) {
  if (typeof value !== "string" || value.length === 0 || value.length > max)
    fail("scope_invalid", `${where} must be a non-empty string of at most ${max} characters`)
  return value
}

function printable(value, where, max) {
  if (typeof value !== "string" || value.length === 0 || value.length > max || /[\x00-\x1f\x7f]/.test(value))
    fail("scope_invalid", `${where} must be printable text of at most ${max} characters`)
  return value
}

function assertOnlyKeys(value, allowed, where) {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) fail("scope_invalid", `${where} has unsupported field ${key}`)
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(code, message) {
  throw new ScopeError(code, message)
}

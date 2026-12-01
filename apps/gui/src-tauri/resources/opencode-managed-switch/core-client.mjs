/**
 * Narrow client for the scoped-capability managed plugin namespace.
 *
 * Every request authenticates with exactly one `Authorization: Bearer
 * <scoped capability>`. It never uses the Core control bearer, never puts the
 * capability or scope ID in a URL, and never logs a request/response body.
 * Responses are parsed strictly; unknown fields fail closed.
 */

import {
  CORE_PLUGIN_CATALOG_PATH,
  CORE_PLUGIN_CLAIMS_PATH,
  CORE_PLUGIN_PERMITS_PATH,
  CORE_PLUGIN_RELEASE_PATH,
  CORE_PLUGIN_STATE_PATH,
} from "./constants.mjs"

const ENDPOINT = /^[a-z][a-z0-9_-]{0,31}$/
const PROVIDER = /^[a-z0-9][a-z0-9._-]{0,63}$/
const MODEL = /^[a-z0-9][a-z0-9._-]{0,63}$/
const CONFIG_REV = /^[0-9a-f]{64}$/
const DECIMAL = /^(0|[1-9][0-9]{0,18})$/
const OPAQUE = /^[A-Za-z0-9._~-]{1,256}$/
const BINDING = /^[A-Za-z0-9_-]{1,64}$/
const REQUEST = /^[A-Za-z0-9._~-]{1,128}$/
const RELEASE = new Set(["completed", "cancelled", "failed", "expired"])
const MAX_BODY = 1024 * 1024

export class CoreError extends Error {
  constructor(status, code, message = "") {
    super(message || `managed core ${status} ${code}`)
    this.name = "CoreError"
    this.status = status
    this.code = code
  }
}

export class CoreClient {
  constructor(options) {
    if (typeof options?.coreURL !== "string" || !options.coreURL.startsWith("http://127.0.0.1:"))
      throw new CoreError(0, "core_url_invalid")
    if (typeof options.capability !== "string" || options.capability.length < 32)
      throw new CoreError(0, "capability_invalid")
    this.coreURL = options.coreURL.replace(/\/+$/, "")
    this.capability = options.capability
    this.fetch = options.fetch ?? globalThis.fetch
    this.now = options.now ?? Date.now
  }

  async state(signal) {
    const body = await this.request("GET", CORE_PLUGIN_STATE_PATH, undefined, signal)
    return decodeState(body)
  }

  async publishCatalog(input, signal) {
    const scope = input.scope
    const body = await this.request(
      "POST",
      CORE_PLUGIN_CATALOG_PATH,
      {
        epoch: scope.epoch,
        catalog_revision: input.catalogRevision,
        catalog: input.catalog,
      },
      signal,
    )
    if (!isRecord(body) || typeof body.catalog_revision !== "string" || !DECIMAL.test(body.catalog_revision))
      throw new CoreError(200, "catalog_response_invalid")
    return body.catalog_revision
  }

  async claim(input, signal) {
    const body = await this.request(
      "POST",
      CORE_PLUGIN_CLAIMS_PATH,
      {
        selection_revision: input.selectionRevision,
        session: input.session,
        affinity: input.affinity,
        human_root: input.humanRoot,
      },
      signal,
    )
    return decodeClaim(body)
  }

  /**
   * Request one send permit for exactly this binding/request pair. The
   * subscription branch returns only a metadata lease; the API branch returns
   * one single-use receipt. Nothing is cached here.
   */
  async permit(input, signal) {
    const body = await this.request(
      "POST",
      CORE_PLUGIN_PERMITS_PATH,
      { binding_id: input.bindingID, request_id: input.requestID },
      signal,
    )
    return decodePermit(body, input)
  }

  async release(input, signal) {
    if (!BINDING.test(input.bindingID) || !RELEASE.has(input.reason))
      throw new CoreError(0, "release_invalid")
    const body = await this.request(
      "POST",
      CORE_PLUGIN_RELEASE_PATH,
      { binding_id: input.bindingID, reason: input.reason },
      signal,
    )
    if (!isRecord(body) || body.released !== true) throw new CoreError(200, "release_response_invalid")
    return true
  }

  async request(method, path, payload, signal) {
    const headers = {
      authorization: `Bearer ${this.capability}`,
      accept: "application/json",
    }
    const init = {
      method,
      headers,
      redirect: "error",
      proxy: undefined,
      signal,
    }
    if (payload !== undefined) {
      headers["content-type"] = "application/json"
      init.body = JSON.stringify(payload)
    }
    let response
    try {
      response = await this.fetch(`${this.coreURL}${path}`, init)
    } catch {
      if (signal?.aborted) throw new CoreError(0, "core_cancelled")
      throw new CoreError(0, "core_unavailable")
    }
    let text
    try {
      text = await readBounded(response)
    } catch (error) {
      if (signal?.aborted) throw new CoreError(0, "core_cancelled")
      if (error instanceof CoreError) throw error
      throw new CoreError(response.status, "core_response_unavailable")
    }
    if (!response.ok) throw decodeError(response.status, text)
    if (text.length === 0) throw new CoreError(response.status, "core_response_empty")
    try {
      return JSON.parse(text)
    } catch {
      throw new CoreError(response.status, "core_response_invalid")
    }
  }
}

export function decodeState(value) {
  if (!isRecord(value)) throw new CoreError(200, "state_invalid")
  assertOnlyKeys(
    value,
    [
      "scope_id",
      "instance_id",
      "location",
      "epoch",
      "selection_revision",
      "catalog_revision",
      "catalog",
      "pending",
      "current",
      "status",
      "capabilities",
    ],
    "state",
  )
  if (typeof value.scope_id !== "string" || !/^[0-9a-f]{32}$/.test(value.scope_id))
    throw new CoreError(200, "state_invalid")
  if (typeof value.instance_id !== "string" || value.instance_id.length === 0 || value.instance_id.length > 256)
    throw new CoreError(200, "state_invalid")
  if (typeof value.location !== "string" || value.location.length === 0 || value.location.length > 4096)
    throw new CoreError(200, "state_invalid")
  if (typeof value.epoch !== "string" || !DECIMAL.test(value.epoch)) throw new CoreError(200, "state_invalid")
  if (typeof value.selection_revision !== "string" || !DECIMAL.test(value.selection_revision))
    throw new CoreError(200, "state_invalid")
  const catalogRevision =
    value.catalog_revision === undefined ? "0" : decimal(value.catalog_revision, "catalog_revision")
  if (!Array.isArray(value.catalog) || value.catalog.length > 64) throw new CoreError(200, "state_invalid")
  const catalog = value.catalog.map((entry) => decodeCatalogEntry(entry))
  const pending = value.pending === null || value.pending === undefined ? undefined : decodePending(value.pending)
  if (value.current !== null && value.current !== undefined && !isRecord(value.current))
    throw new CoreError(200, "state_invalid")
  if (value.status !== "active") throw new CoreError(410, "scope_not_active")
  if (!isRecord(value.capabilities) || value.capabilities.allocation_supported !== false || value.capabilities.automatic_retry !== false)
    throw new CoreError(200, "state_invalid")
  return Object.freeze({
    scopeID: value.scope_id,
    instanceID: value.instance_id,
    location: value.location,
    epoch: value.epoch,
    selectionRevision: value.selection_revision,
    catalogRevision,
    catalog: Object.freeze(catalog),
    pending,
    current: value.current ?? null,
    status: value.status,
  })
}

export function decodeClaim(value) {
  if (!isRecord(value)) throw new CoreError(200, "claim_response_invalid")
  assertOnlyKeys(value, ["kind", "binding_id", "selection_revision", "target", "expires_at"], "claim")
  if (value.kind !== "api_receipt" && value.kind !== "subscription_lease")
    throw new CoreError(200, "claim_response_invalid")
  if (!BINDING.test(value.binding_id)) throw new CoreError(200, "claim_response_invalid")
  const selectionRevision = decimal(value.selection_revision, "selection_revision")
  const target = decodeTarget(value.target)
  if (value.kind === "api_receipt" && target.kind !== "api") throw new CoreError(200, "claim_response_invalid")
  if (value.kind === "subscription_lease" && target.kind !== "subscription")
    throw new CoreError(200, "claim_response_invalid")
  return Object.freeze({
    kind: value.kind,
    bindingID: value.binding_id,
    selectionRevision,
    target,
    expiresAt: timestamp(value.expires_at),
  })
}

/**
 * Strict permit union. Both branches must echo the exact binding and request
 * IDs. The subscription branch accepts only the permission window; the API
 * branch accepts only one receipt and the complete data endpoint.
 */
export function decodePermit(value, input) {
  if (!isRecord(value)) throw new CoreError(200, "permit_response_invalid")
  if (value.kind !== "api_receipt" && value.kind !== "subscription_lease")
    throw new CoreError(200, "permit_response_invalid")
  if (value.binding_id !== input.bindingID || value.request_id !== input.requestID)
    throw new CoreError(200, "permit_response_invalid")
  if (value.kind === "api_receipt") {
    assertOnlyKeys(value, ["kind", "binding_id", "request_id", "receipt", "data_endpoint", "expires_at"], "permit")
    if (!OPAQUE.test(value.receipt) || value.receipt.length > 1024)
      throw new CoreError(200, "permit_response_invalid")
    if (typeof value.data_endpoint !== "string" || value.data_endpoint.length === 0 || value.data_endpoint.length > 2048)
      throw new CoreError(200, "permit_response_invalid")
    return Object.freeze({
      kind: value.kind,
      bindingID: value.binding_id,
      requestID: value.request_id,
      receipt: value.receipt,
      dataEndpoint: value.data_endpoint,
      expiresAt: timestamp(value.expires_at),
    })
  }
  assertOnlyKeys(value, ["kind", "binding_id", "request_id", "permission_valid_until"], "permit")
  return Object.freeze({
    kind: value.kind,
    bindingID: value.binding_id,
    requestID: value.request_id,
    permissionValidUntil: timestamp(value.permission_valid_until),
  })
}

export function decodeTarget(value) {
  if (!isRecord(value)) throw new CoreError(200, "target_invalid")
  if (value.kind === "api") {
    assertOnlyKeys(value, ["kind", "endpoint", "provider", "model", "config_revision"], "target")
    if (!ENDPOINT.test(value.endpoint) || !PROVIDER.test(value.provider) || !MODEL.test(value.model))
      throw new CoreError(200, "target_invalid")
    if (typeof value.config_revision !== "string" || !CONFIG_REV.test(value.config_revision))
      throw new CoreError(200, "target_invalid")
    return Object.freeze({
      kind: "api",
      endpoint: value.endpoint,
      provider: value.provider,
      model: value.model,
      configRevision: value.config_revision,
    })
  }
  if (value.kind === "subscription") {
    assertOnlyKeys(value, ["kind", "connection_ref", "model"], "target")
    if (!OPAQUE.test(value.connection_ref) || !MODEL.test(value.model))
      throw new CoreError(200, "target_invalid")
    return Object.freeze({ kind: "subscription", connectionRef: value.connection_ref, model: value.model })
  }
  throw new CoreError(200, "target_invalid")
}

export function sameTarget(a, b) {
  if (a?.kind !== b?.kind) return false
  if (a.kind === "api")
    return (
      a.endpoint === b.endpoint &&
      a.provider === b.provider &&
      a.model === b.model &&
      a.configRevision === b.configRevision
    )
  return a.connectionRef === b.connectionRef && a.model === b.model
}

function decodePending(value) {
  if (!isRecord(value)) throw new CoreError(200, "state_invalid")
  assertOnlyKeys(value, ["selection_revision", "target", "set_at"], "pending")
  return Object.freeze({
    selectionRevision: decimal(value.selection_revision, "selection_revision"),
    target: decodeTarget(value.target),
    setAt: timestamp(value.set_at),
  })
}

function decodeCatalogEntry(value) {
  if (!isRecord(value)) throw new CoreError(200, "state_invalid")
  assertOnlyKeys(value, ["connection_ref", "label", "method", "status", "models"], "catalog entry")
  if (typeof value.connection_ref !== "string" || !OPAQUE.test(value.connection_ref))
    throw new CoreError(200, "state_invalid")
  if (typeof value.label !== "string" || value.label.length === 0 || value.label.length > 128)
    throw new CoreError(200, "state_invalid")
  if (!["chatgpt-token-sharing", "chatgpt-browser", "chatgpt-headless", "unknown"].includes(value.method))
    throw new CoreError(200, "state_invalid")
  if (!["unknown", "available", "needs_auth", "unavailable"].includes(value.status))
    throw new CoreError(200, "state_invalid")
  if (!Array.isArray(value.models) || value.models.length > 64) throw new CoreError(200, "state_invalid")
  return Object.freeze({
    connection_ref: value.connection_ref,
    label: value.label,
    method: value.method,
    status: value.status,
    models: Object.freeze(
      value.models.map((model) => {
        if (!isRecord(model) || typeof model.id !== "string" || !MODEL.test(model.id))
          throw new CoreError(200, "state_invalid")
        if (!Array.isArray(model.capabilities) || model.capabilities.some((item) => typeof item !== "string"))
          throw new CoreError(200, "state_invalid")
        return Object.freeze({
          id: model.id,
          ...(model.label === undefined ? {} : { label: String(model.label) }),
          capabilities: Object.freeze([...model.capabilities]),
        })
      }),
    ),
  })
}

function decodeError(status, text) {
  try {
    const value = JSON.parse(text)
    if (isRecord(value) && isRecord(value.error) && typeof value.error.code === "string")
      return new CoreError(status, value.error.code, typeof value.error.message === "string" ? value.error.message : "")
  } catch {}
  return new CoreError(status, "core_error")
}

async function readBounded(response) {
  const declared = Number(response.headers.get("content-length") ?? "0")
  if (Number.isFinite(declared) && declared > MAX_BODY) throw new CoreError(response.status, "core_response_too_large")
  const text = await response.text()
  if (text.length > MAX_BODY) throw new CoreError(response.status, "core_response_too_large")
  return text
}

function decimal(value, where) {
  if (typeof value !== "string" || !DECIMAL.test(value)) throw new CoreError(200, `${where}_invalid`)
  return value
}

function timestamp(value) {
  if (typeof value !== "string" || value.length !== 20 || !value.endsWith("Z") || !Number.isFinite(Date.parse(value)))
    throw new CoreError(200, "timestamp_invalid")
  return value
}

function assertOnlyKeys(value, allowed, where) {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) throw new CoreError(200, `${where}_invalid`)
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

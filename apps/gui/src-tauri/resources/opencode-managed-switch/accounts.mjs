/**
 * The two account actions shared by the public `ctx.rpc.register` surface and
 * the future private native RPC.
 *
 * `listAccounts` never resolves or refreshes a credential: it reports the safe
 * Core catalog plus native OAuth connections whose method is still unknown.
 * `identifyAccounts` resolves only the explicitly selected opaque refs, then
 * publishes a safe catalog with a Core epoch/catalog-revision CAS. No token,
 * account ID, client ID, scope or raw metadata crosses this boundary.
 */

import { isMethod, methodModels } from "./profiles.mjs"
import { catalogEntry, connectionRef, isConnectionRef, normalizeScopeLike, validateCatalog } from "./scope.mjs"
import { CATALOG_CONFLICT_RETRIES } from "./constants.mjs"

export class AccountError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "AccountError"
    this.code = code
  }
}

export class AccountActions {
  constructor(options) {
    this.scope = normalizeScopeLike(options.scope)
    this.core = options.core
    this.integration = options.integration
    this.turns = options.turns
    this.trace = options.trace ?? (() => {})
    this.now = options.now ?? Date.now
    this.refreshConnections = options.refreshConnections ?? true
    this.connections = new Map()
    this.globalCatalog = []
  }

  setGlobalCatalog(catalog) {
    this.globalCatalog = Array.isArray(catalog) ? catalog : []
  }

  async listAccounts() {
    const state = await this.core.state()
    const native = await this.nativeConnections()
    const byRef = new Map(state.catalog.map((entry) => [entry.connection_ref, entry]))
    const catalog = []
    const seen = new Set()
    for (const entry of state.catalog) {
      catalog.push(entry)
      seen.add(entry.connection_ref)
    }
    for (const entry of this.globalCatalog) {
      if (seen.has(entry.connection_ref)) continue
      catalog.push(entry)
      seen.add(entry.connection_ref)
    }
    for (const [ref, connection] of native) {
      if (seen.has(ref)) continue
      catalog.push(
        catalogEntry({
          connectionRef: ref,
          label: safeLabel(connection.label),
          methodID: "unknown",
          status: "unknown",
          models: [],
        }),
      )
      seen.add(ref)
    }
    this.turns?.setConnections(native)
    this.turns?.setCatalog(catalog.slice(0, 64))
    return Object.freeze({ catalog: Object.freeze(catalog.slice(0, 64)) })
  }

  async identifyAccounts(input) {
    const refs = validateRefs(input?.connection_refs)
    const state = await this.core.state()
    const native = await this.nativeConnections()
    const known = new Map(state.catalog.map((entry) => [entry.connection_ref, entry]))
    const global = new Map(this.globalCatalog.map((entry) => [entry.connection_ref, entry]))
    for (const ref of refs) {
      if (!native.has(ref)) throw new AccountError("connection_ref_invalid", "selected connection reference is unavailable")
    }

    const identified = []
    for (const ref of refs) {
      const connection = native.get(ref)
      let resolved
      try {
        resolved = await this.integration.connection.resolve({
          type: "credential",
          id: connection.id,
          label: connection.label,
          method: "oauth",
        })
      } catch {
        throw new AccountError("credential_unavailable", "selected credential could not be resolved")
      }
      if (!resolved) {
        identified.push(
          catalogEntry({
            connectionRef: ref,
            label: safeLabel(connection.label),
            methodID: "unknown",
            status: "needs_auth",
            models: [],
          }),
        )
        continue
      }
      if (typeof resolved !== "object" || resolved.type !== "oauth" || !isMethod(resolved.methodID))
        throw new AccountError("credential_method_unknown", "selected credential has no supported method identity")
      if (!Number.isSafeInteger(resolved.expires) || resolved.expires <= this.now()) {
        identified.push(
          catalogEntry({
            connectionRef: ref,
            label: safeLabel(connection.label),
            methodID: resolved.methodID,
            status: "needs_auth",
            models: [],
          }),
        )
        continue
      }
      identified.push(
        catalogEntry({
          connectionRef: ref,
          label: safeLabel(connection.label),
          methodID: resolved.methodID,
          status: "available",
          models: methodModels(resolved.methodID),
        }),
      )
    }

    const merged = new Map()
    for (const [ref, entry] of global) if (native.has(ref) && !refs.includes(ref)) merged.set(ref, entry)
    for (const [ref, entry] of known)
      if (native.has(ref) && !refs.includes(ref) && !merged.has(ref)) merged.set(ref, entry)
    for (const entry of identified) merged.set(entry.connection_ref, entry)
    const catalog = [...merged.values()].sort((a, b) => a.connection_ref.localeCompare(b.connection_ref))

    let revision = state.catalogRevision
    let last
    for (let attempt = 0; attempt <= CATALOG_CONFLICT_RETRIES; attempt++) {
      try {
        revision = await this.core.publishCatalog({
          scope: this.scope,
          catalogRevision: revision,
          catalog: validateCatalog(catalog),
        })
        last = undefined
        break
      } catch (error) {
        last = error
        if (error?.code !== "catalog_conflict") throw error
        const latest = await this.core.state()
        revision = latest.catalogRevision
      }
    }
    if (last) throw new AccountError("catalog_conflict", "safe catalog kept changing")

    const cache = validateCatalog(catalog)
    this.setGlobalCatalog(cache)
    this.turns?.setConnections(native)
    this.turns?.setCatalog(cache)
    for (const entry of identified)
      this.trace("accounts.identify", {
        connectionRef: entry.connection_ref,
        method: entry.method,
        status: entry.status,
      })
    return Object.freeze({ catalog: Object.freeze(identified) })
  }

  async nativeConnections() {
    if (!this.refreshConnections && this.connections.size > 0) return this.connections
    let info
    try {
      const raw = await this.integration.get({ integrationID: "openai" })
      info = unwrap(raw)
    } catch {
      // The integration service can still be starting while the paired file
      // plugin loads. The bridge/provider must still register; an explicit
      // list/identify retries later. A turn without a connection fails closed.
      this.trace("accounts.integration.unavailable")
      return new Map()
    }
    const connections = Array.isArray(info?.connections) ? info.connections : []
    const map = new Map()
    for (const connection of connections) {
      if (map.size >= 64) break
      if (!connection || connection.type !== "credential" || connection.method !== "oauth") continue
      if (typeof connection.id !== "string" || connection.id.length === 0 || connection.id.length > 256) continue
      if (typeof connection.label !== "string" || connection.label.length === 0 || connection.label.length > 128) continue
      map.set(connectionRef(this.scope, connection.id), {
        type: "credential",
        id: connection.id,
        label: connection.label,
        method: "oauth",
      })
    }
    this.connections = map
    return map
  }
}

function validateRefs(value) {
  if (!Array.isArray(value) || value.length === 0 || value.length > 64)
    throw new AccountError("connection_ref_invalid", "connection_refs must be a non-empty array of at most 64")
  const seen = new Set()
  for (const ref of value) {
    if (!isConnectionRef(ref))
      throw new AccountError("connection_ref_invalid", "connection_refs must contain opaque references")
    if (seen.has(ref)) throw new AccountError("connection_ref_invalid", "connection_refs must not contain duplicates")
    seen.add(ref)
  }
  return value
}

function unwrap(value) {
  if (Array.isArray(value)) return value[0]
  if (value && typeof value === "object" && "data" in value) return value.data
  return value
}

function safeLabel(value) {
  if (typeof value === "string" && value.length > 0 && value.length <= 128 && !/[\x00-\x1f\x7f]/.test(value))
    return value
  return "OpenAI account"
}

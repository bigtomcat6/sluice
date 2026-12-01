/**
 * Native private HTTP RPC for the two account actions.
 *
 * Fixed contract (C final):
 *   POST http://127.0.0.1:<port>/v1/modelrouter-managed/rpc
 *   content-type: application/json
 *   x-modelrouter-managed-version: 1
 *   x-modelrouter-managed-nonce: 22-char base64url (16 random bytes)
 *   x-modelrouter-managed-mac: 43-char base64url
 *
 * Canonical bytes are `u32_be(utf8_len) || utf8_bytes` per field. Request
 * fields: contract, "request", "POST", rpc path, "application/json", scope_id,
 * instance_id, location, pairing_epoch, bridge_epoch, decimal port, nonce,
 * action, lowercase body SHA-256 hex. Response uses "response" and appends the
 * decimal HTTP status. The MAC is HMAC-SHA256 over the base64url-decoded
 * rpc_key. The key is never a bearer, never logged and never leaves the private
 * rendezvous.
 *
 * The HTTP actions call the same `accounts.listAccounts` /
 * `accounts.identifyAccounts` functions as the public `ctx.rpc.register`
 * surface. `listAccounts` performs zero credential resolution; identify only
 * resolves the selected opaque refs. Only the safe catalog crosses.
 */

import { createHash, createHmac, timingSafeEqual } from "node:crypto"
import { BRIDGE_RPC_PATH } from "./constants.mjs"

export const RPC_CONTRACT = "modelrouter-managed-rpc-v1"
export const RPC_PATH = BRIDGE_RPC_PATH
export const RPC_VERSION_HEADER = "x-modelrouter-managed-version"
export const RPC_NONCE_HEADER = "x-modelrouter-managed-nonce"
export const RPC_MAC_HEADER = "x-modelrouter-managed-mac"
const MAX_BODY = 64 * 1024
const NONCE_TTL_MS = 5 * 60 * 1000
const NONCE_MAX = 4096
const OPAQUE = /^[A-Za-z0-9._~-]{1,256}$/

export class RPCServer {
  constructor(options) {
    this.scope = options.scope
    this.bridgeEpoch = options.bridgeEpoch
    this.port = options.port
    this.rpcKey = options.rpcKey
    if (typeof this.rpcKey !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(this.rpcKey))
      throw new Error("native RPC key is invalid")
    this.accounts = options.accounts
    this.trace = options.trace ?? (() => {})
    this.now = options.now ?? Date.now
    this.nonces = new Map()
  }

  async handle(request) {
    let url
    try {
      url = new URL(request.url)
    } catch {
      return plain(400)
    }
    if (request.method !== "POST" || url.pathname !== RPC_PATH || url.search || url.hash) return plain(404)
    if (url.hostname !== "127.0.0.1" || Number(url.port) !== Number(this.port)) return plain(400)
    const contentType = request.headers.get("content-type")?.toLowerCase() ?? ""
    if (!contentType.startsWith("application/json")) return plain(415)
    const version = request.headers.get(RPC_VERSION_HEADER)
    const nonce = request.headers.get(RPC_NONCE_HEADER)
    const mac = request.headers.get(RPC_MAC_HEADER)
    if (version !== "1" || typeof nonce !== "string" || !/^[A-Za-z0-9_-]{22}$/.test(nonce))
      return plain(400)
    if (typeof mac !== "string" || !/^[A-Za-z0-9_-]{43}$/.test(mac)) return plain(401)
    const raw = await readBounded(request)
    if (raw === undefined) return plain(413)
    let parsed
    try {
      parsed = parseNativeRequest(raw)
    } catch {
      return plain(400)
    }
    const bodyHash = sha256Hex(raw)
    const canonical = canonicalFields(
      requestFields({
        scope: this.scope,
        bridgeEpoch: this.bridgeEpoch,
        port: this.port,
        nonce,
        action: parsed.action,
        bodyHash,
      }),
    )
    const expected = rpcMac(this.rpcKey, canonical)
    if (!timingSafe(mac, expected)) return plain(401)
    if (!this.acceptNonce(nonce)) return this.error(409, parsed.action, nonce, "nonce_reused")
    try {
      if (parsed.action === "listAccounts") {
        const result = await this.accounts.listAccounts()
        return this.ok(parsed.action, nonce, result.catalog)
      }
      const result = await this.accounts.identifyAccounts(parsed.payload)
      return this.ok(parsed.action, nonce, result.catalog)
    } catch (error) {
      const code =
        typeof error?.code === "string" && /^[a-z0-9_]{1,64}$/.test(error.code) ? error.code : "rpc_failed"
      this.trace("native.rpc.error", { action: parsed.action, code })
      return this.error(502, parsed.action, nonce, code)
    }
  }

  acceptNonce(nonce) {
    const now = this.now()
    for (const [key, expires] of this.nonces) {
      if (expires <= now) this.nonces.delete(key)
    }
    if (this.nonces.has(nonce)) return false
    if (this.nonces.size >= NONCE_MAX) this.nonces.delete(this.nonces.keys().next().value)
    this.nonces.set(nonce, now + NONCE_TTL_MS)
    return true
  }

  ok(action, nonce, catalog) {
    const body = JSON.stringify({ version: 1, action, catalog })
    return this.signed(200, action, nonce, body)
  }

  error(status, action, nonce, code) {
    const body = JSON.stringify({ error: { code } })
    return this.signed(status, action, nonce, body)
  }

  signed(status, action, nonce, body) {
    const raw = Buffer.from(body, "utf8")
    const canonical = canonicalFields(
      responseFields({
        scope: this.scope,
        bridgeEpoch: this.bridgeEpoch,
        port: this.port,
        nonce,
        action,
        bodyHash: sha256Hex(raw),
        status,
      }),
    )
    const mac = rpcMac(this.rpcKey, canonical)
    this.trace("native.rpc.response", { action, status })
    return new Response(body, {
      status,
      headers: {
        "content-type": "application/json",
        [RPC_MAC_HEADER]: mac,
      },
    })
  }
}

export function parseNativeRequest(raw) {
  const text = typeof raw === "string" ? raw : Buffer.from(raw).toString("utf8")
  if (hasDuplicateKeys(text)) throw new Error("duplicate key")
  const value = JSON.parse(text)
  if (!isRecord(value)) throw new Error("body must be an object")
  assertOnlyKeys(value, ["version", "action", "payload"], "body")
  if (value.version !== 1) throw new Error("version")
  if (value.action !== "listAccounts" && value.action !== "identifyAccounts") throw new Error("action")
  if (!isRecord(value.payload)) throw new Error("payload")
  if (value.action === "listAccounts") {
    assertOnlyKeys(value.payload, [], "payload")
    return { action: value.action, payload: {} }
  }
  assertOnlyKeys(value.payload, ["connection_refs"], "payload")
  const refs = value.payload.connection_refs
  if (!Array.isArray(refs) || refs.length === 0 || refs.length > 64) throw new Error("connection_refs")
  const seen = new Set()
  for (const ref of refs) {
    if (typeof ref !== "string" || !OPAQUE.test(ref) || seen.has(ref)) throw new Error("connection_ref")
    seen.add(ref)
  }
  return { action: value.action, payload: { connection_refs: [...refs] } }
}

export function requestFields(input) {
  return [
    RPC_CONTRACT,
    "request",
    "POST",
    RPC_PATH,
    "application/json",
    input.scope.scopeID,
    input.scope.instanceID,
    input.scope.location,
    input.scope.epoch,
    input.bridgeEpoch,
    String(input.port),
    input.nonce,
    input.action,
    input.bodyHash,
  ]
}

export function responseFields(input) {
  return [
    RPC_CONTRACT,
    "response",
    "POST",
    RPC_PATH,
    "application/json",
    input.scope.scopeID,
    input.scope.instanceID,
    input.scope.location,
    input.scope.epoch,
    input.bridgeEpoch,
    String(input.port),
    input.nonce,
    input.action,
    input.bodyHash,
    String(input.status),
  ]
}

export function canonicalFields(fields) {
  const parts = []
  for (const field of fields) {
    const value = Buffer.from(field, "utf8")
    const length = Buffer.alloc(4)
    length.writeUInt32BE(value.length, 0)
    parts.push(length, value)
  }
  return Buffer.concat(parts)
}

export function rpcMac(key, canonical) {
  return createHmac("sha256", Buffer.from(key, "base64url")).update(canonical).digest("base64url")
}

export function sha256Hex(value) {
  return createHash("sha256").update(value).digest("hex")
}

function plain(status) {
  return new Response("", { status })
}

async function readBounded(request) {
  const declared = Number(request.headers.get("content-length") ?? "0")
  if (Number.isFinite(declared) && declared > MAX_BODY) return undefined
  if (!request.body) return Buffer.alloc(0)
  const reader = request.body.getReader()
  const chunks = []
  let bytes = 0
  while (true) {
    const { done, value } = await reader.read()
    if (done) break
    bytes += value.byteLength
    if (bytes > MAX_BODY) {
      await reader.cancel().catch(() => {})
      return undefined
    }
    chunks.push(Buffer.from(value))
  }
  return Buffer.concat(chunks)
}

function timingSafe(expected, actual) {
  try {
    const left = Buffer.from(expected)
    const right = Buffer.from(actual)
    return left.length === right.length && timingSafeEqual(left, right)
  } catch {
    return false
  }
}

/**
 * Reject duplicate object keys without a dependency. This is deliberately a
 * small JSON tokenizer: it only tracks object key positions and strings.
 */
function hasDuplicateKeys(text) {
  const stack = []
  let index = 0
  while (index < text.length) {
    const char = text[index]
    if (char === '"') {
      const start = index
      index++
      while (index < text.length) {
        if (text[index] === "\\") {
          index += 2
          continue
        }
        if (text[index] === '"') {
          index++
          break
        }
        index++
      }
      const token = text.slice(start, index)
      let next = index
      while (next < text.length && /\s/.test(text[next])) next++
      if (text[next] === ":") {
        const top = stack[stack.length - 1]
        if (!top || top.type !== "object") continue
        if (top.keys.has(token)) return true
        top.keys.add(token)
      }
      continue
    }
    if (char === "{") stack.push({ type: "object", keys: new Set() })
    else if (char === "[") stack.push({ type: "array" })
    else if (char === "}" || char === "]") stack.pop()
    index++
  }
  return false
}

function assertOnlyKeys(value, allowed, where) {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) throw new Error(`${where}.${key}`)
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

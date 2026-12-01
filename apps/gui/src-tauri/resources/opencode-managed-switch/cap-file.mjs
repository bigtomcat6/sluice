/**
 * The native-private capability file written by the trusted pairing step.
 *
 * Exact format (aligned with the native managed entry):
 *   version, scope_id, instance_id, location, epoch, core_url, capability,
 *   expires_at
 *
 * The capability is a scoped Core bearer, never the control bearer. It is only
 * read from a regular 0600 file owned by this user and never copied into
 * provider settings, the WebView, a URL, a log or an error.
 */

import { lstatSync, readFileSync } from "node:fs"
import { normalizeScope } from "./scope.mjs"

export const CAPABILITY_VERSION = 1

export class CapabilityError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "CapabilityError"
    this.code = code
  }
}

export function readCapabilityFileSync(path, expectedScope) {
  const info = lstatSync(path)
  if (info.isSymbolicLink() || !info.isFile()) fail("capability_unavailable", "capability file is not a regular file")
  if (info.uid !== process.getuid?.()) fail("capability_unavailable", "capability file owner is not this user")
  if ((info.mode & 0o777) !== 0o600) fail("capability_unavailable", "capability file must be mode 0600")
  if (info.size === 0 || info.size > 16 * 1024) fail("capability_unavailable", "capability file size is invalid")
  return decodeCapability(readFileSync(path, "utf8"), expectedScope)
}

export function decodeCapability(raw, expectedScope) {
  let value
  try {
    value = JSON.parse(raw)
  } catch {
    fail("capability_unavailable", "capability file is not valid JSON")
  }
  if (!isRecord(value)) fail("capability_unavailable", "capability file must be an object")
  const keys = Object.keys(value).sort()
  const allowed = [
    "capability",
    "core_url",
    "epoch",
    "expires_at",
    "instance_id",
    "location",
    "scope_id",
    "version",
  ]
  if (keys.length !== allowed.length || keys.some((key, index) => key !== allowed[index]))
    fail("capability_unavailable", "capability file has an invalid shape")
  if (value.version !== CAPABILITY_VERSION) fail("capability_unavailable", "capability version is unsupported")
  const scope = normalizeScope({
    scope_id: value.scope_id,
    instance_id: value.instance_id,
    location: value.location,
    epoch: value.epoch,
  })
  if (expectedScope !== undefined && !sameScope(scope, expectedScope))
    fail("capability_unavailable", "capability scope does not match the runtime settings")
  const coreURL = loopbackCoreURL(value.core_url)
  const capability = capabilityToken(value.capability)
  const expiresAt = rfc3339(value.expires_at)
  if (expiresAt <= Date.now()) fail("capability_unavailable", "capability has expired")
  return Object.freeze({ scope, coreURL, capability, expiresAt })
}

export function loopbackCoreURL(value) {
  if (typeof value !== "string" || value.length > 256) fail("capability_unavailable", "core_url is invalid")
  let url
  try {
    url = new URL(value)
  } catch {
    fail("capability_unavailable", "core_url is not a URL")
  }
  if (url.protocol !== "http:" || url.hostname !== "127.0.0.1" || url.pathname !== "/" || url.search || url.hash)
    fail("capability_unavailable", "core_url must be loopback HTTP with no path, query or fragment")
  const port = Number(url.port)
  if (!Number.isInteger(port) || port < 1024 || port > 65535)
    fail("capability_unavailable", "core_url port is invalid")
  return `http://127.0.0.1:${port}`
}

export function capabilityToken(value) {
  if (typeof value !== "string" || value.length < 32 || value.length > 128 || !/^[A-Za-z0-9_-]+$/.test(value))
    fail("capability_unavailable", "capability token is invalid")
  return value
}

function sameScope(a, b) {
  return (
    a.scopeID === b.scopeID &&
    a.instanceID === b.instanceID &&
    a.location === b.location &&
    a.epoch === b.epoch
  )
}

function rfc3339(value) {
  if (typeof value !== "string" || value.length !== 20 || !value.endsWith("Z"))
    fail("capability_unavailable", "expires_at must be RFC3339 UTC")
  const parsed = Date.parse(value)
  if (!Number.isFinite(parsed)) fail("capability_unavailable", "expires_at must be RFC3339 UTC")
  return parsed
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(code, message) {
  throw new CapabilityError(code, message)
}

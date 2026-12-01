/**
 * Private bridge rendezvous.
 *
 * The native process creates the 0700 pairing root and approves the scope,
 * instance, canonical location and decimal pairing epoch. The plugin writes one
 * atomic 0600 `rendezvous.json` there with the listener port, a random bridge
 * epoch, its PID/start identity, an expiry and an independent RPC key. The
 * native side verifies file owner/mode/no-symlink and that the PID/start
 * identity owns the listening port. Missing or changed files invalidate the
 * bridge.
 *
 * The RPC key is not a bearer token and never leaves this private file. This
 * module does not implement the private RPC MAC contract; that is a separate
 * handoff.
 */

import { closeSync, constants, fstatSync, fsyncSync, lstatSync, mkdirSync, openSync, readFileSync, readSync, realpathSync, renameSync, unlinkSync, writeSync } from "node:fs"
import { join } from "node:path"
import { createRequire } from "node:module"
import { randomBytes } from "node:crypto"
import { normalizeScope, sameScope } from "./scope.mjs"

export const RENDEZVOUS_VERSION = 1
export const RENDEZVOUS_FILE = "rendezvous.json"
const REFUSAL_ATTR = Buffer.from("local.modelrouter.managed.setup-refusal\0")
const REFUSAL_CODE = Buffer.from("opencode_version_unsupported")
export const RENDEZVOUS_TTL_MS = 24 * 60 * 60 * 1000
const MAX_RENDEZVOUS = 8 * 1024
const BASE64URL_43 = /^[A-Za-z0-9_-]{43}$/
const require = createRequire(import.meta.url)

export class RendezvousError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "RendezvousError"
    this.code = code
  }
}

export function newBridgeEpoch() {
  return randomBytes(32).toString("base64url")
}

export function newRPCKey() {
  return randomBytes(32).toString("base64url")
}

/** Store the static last-attempt marker on the Native binding inode, never at a configured filename. */
export function recordHostRefusalSync(root, scope, refused) {
  if (process.platform !== "darwin") return
  if (typeof root !== "string" || !root.startsWith("/") || root.length > 4096 ||
      !root.endsWith(`/opencode-managed/scopes/${scope.scopeID}`) || realpathSync.native(root) !== root) return
  const binding = Buffer.from(JSON.stringify({
    version: 1,
    scope_id: scope.scopeID,
    instance_id: scope.instanceID,
    location: scope.location,
    epoch: scope.epoch,
  }))
  const { dlopen, FFIType: { i32, ptr: pointer, u64, u32 }, ptr } = requireBunFFI()
  const lib = dlopen("libSystem.B.dylib", {
    openat: { args: [i32, pointer, i32], returns: i32 },
    acl_get_fd: { args: [i32], returns: pointer },
    acl_get_entry: { args: [pointer, i32, pointer], returns: i32 },
    acl_free: { args: [pointer], returns: i32 },
    fsetxattr: { args: [i32, pointer, pointer, u64, u32, i32], returns: i32 },
    fremovexattr: { args: [i32, pointer, i32], returns: i32 },
  })
  const api = lib.symbols
  const flags = constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK
  const openChild = (fd, name, flags) => api.openat(fd, ptr(Buffer.from(`${name}\0`)), flags)
  const noACL = (fd) => {
    const acl = api.acl_get_fd(fd)
    if (!acl) return true
    try {
      return api.acl_get_entry(acl, 0, ptr(new BigUint64Array(1))) === 1 // no entries
    } finally {
      api.acl_free(acl)
    }
  }
  let dir = -1
  let file = -1
  try {
    // realpath rejects aliases; the descriptor walk separately prevents symlink swaps.
    dir = openSync("/", flags | constants.O_DIRECTORY)
    for (const name of root.slice(1).split("/")) {
      const next = openChild(dir, name, flags | constants.O_DIRECTORY)
      if (next < 0) return
      closeSync(dir)
      dir = next
    }
    const rootInfo = fstatSync(dir)
    const uid = process.getuid?.()
    if (!rootInfo.isDirectory() || rootInfo.uid !== uid || (rootInfo.mode & 0o7777) !== 0o700 || !noACL(dir)) return
    file = openChild(dir, "binding.json", flags)
    if (file < 0) return
    const info = fstatSync(file)
    if (!info.isFile() || info.nlink !== 1 || info.uid !== uid || (info.mode & 0o7777) !== 0o600 ||
        info.size !== binding.length || !noACL(file)) return
    // Native writes this exact compact shape; reject duplicate, missing and extra keys.
    const raw = Buffer.alloc(binding.length + 1)
    if (readSync(file, raw, 0, raw.length, 0) !== binding.length || !raw.subarray(0, binding.length).equals(binding)) return
    if (refused) api.fsetxattr(file, ptr(REFUSAL_ATTR), ptr(REFUSAL_CODE), REFUSAL_CODE.length, 0, 0)
    else api.fremovexattr(file, ptr(REFUSAL_ATTR), 0)
  } finally {
    if (file >= 0) closeSync(file)
    if (dir >= 0) closeSync(dir)
    lib.close()
  }
}

export function writeRendezvousSync(pairingRoot, input) {
  const root = privateRoot(pairingRoot, true)
  const scope = internalScope(input.scope)
  const start = input.processStart ?? processStartIdentity()
  const now = input.now ?? Date.now()
  const value = {
    version: RENDEZVOUS_VERSION,
    scope_id: scope.scopeID,
    instance_id: scope.instanceID,
    location: scope.location,
    pairing_epoch: scope.epoch,
    bridge_epoch: input.bridgeEpoch,
    pid: process.pid,
    process_start_sec: start.sec,
    process_start_usec: start.usec,
    expires_at: new Date(now + (input.ttlMs ?? RENDEZVOUS_TTL_MS)).toISOString(),
    port: input.port,
    rpc_key: input.rpcKey,
  }
  validateRendezvous(value, scope, now)
  const raw = `${JSON.stringify(value, null, 2)}\n`
  const temp = join(root, `.${RENDEZVOUS_FILE}.${process.pid}.${randomBytes(6).toString("hex")}.tmp`)
  let fd
  try {
    fd = openSync(temp, "wx", 0o600)
    writeSync(fd, raw)
    fsyncSync(fd)
    closeSync(fd)
    fd = undefined
    renameSync(temp, join(root, RENDEZVOUS_FILE))
    fsyncDirectory(root)
  } catch {
    if (fd !== undefined) closeSync(fd)
    try {
      unlinkSync(temp)
    } catch {}
    throw new RendezvousError("rendezvous_write_failed", "rendezvous could not be written")
  }
  return Object.freeze({ ...value, path: join(root, RENDEZVOUS_FILE) })
}

export function readRendezvousSync(pairingRoot, expectedScope, options = {}) {
  const root = privateRoot(pairingRoot, false)
  const path = join(root, RENDEZVOUS_FILE)
  let info
  try {
    info = lstatSync(path)
  } catch {
    fail("rendezvous_unavailable", "rendezvous is unavailable")
  }
  if (info.isSymbolicLink() || !info.isFile())
    fail("rendezvous_unavailable", "rendezvous is not a regular file")
  if (info.uid !== process.getuid?.()) fail("rendezvous_unavailable", "rendezvous owner is not this user")
  if ((info.mode & 0o777) !== 0o600) fail("rendezvous_unavailable", "rendezvous must be mode 0600")
  if (info.size === 0 || info.size > MAX_RENDEZVOUS) fail("rendezvous_unavailable", "rendezvous size is invalid")
  let value
  try {
    value = JSON.parse(readFileSync(path, "utf8"))
  } catch {
    fail("rendezvous_unavailable", "rendezvous is not valid JSON")
  }
  const scope = normalizeScope({
    scope_id: value?.scope_id,
    instance_id: value?.instance_id,
    location: value?.location,
    epoch: value?.pairing_epoch,
  })
  if (!sameScope(scope, expectedScope)) fail("rendezvous_unavailable", "rendezvous scope does not match")
  validateRendezvous(value, scope, options.now ?? Date.now())
  return Object.freeze({
    version: value.version,
    scope,
    bridgeEpoch: value.bridge_epoch,
    pid: value.pid,
    processStartSec: value.process_start_sec,
    processStartUsec: value.process_start_usec,
    expiresAt: value.expires_at,
    port: value.port,
    rpcKey: value.rpc_key,
  })
}

export function removeRendezvousSync(pairingRoot, bridgeEpoch) {
  let root
  try {
    root = privateRoot(pairingRoot, false)
    const path = join(root, RENDEZVOUS_FILE)
    const info = lstatSync(path)
    if (info.isSymbolicLink() || !info.isFile()) return false
    const value = JSON.parse(readFileSync(path, "utf8"))
    if (value?.bridge_epoch !== bridgeEpoch) return false
    unlinkSync(path)
    fsyncDirectory(root)
    return true
  } catch {
    return false
  }
}

export function processStartIdentity() {
  const ffi = bunProcessStartIdentity()
  if (ffi) return ffi
  // Never fabricate microsecond precision. Without the real libproc identity
  // the rendezvous must not be written; Native will report identify disabled.
  fail("process_identity_unavailable", "exact process start identity is unavailable")
}

function bunProcessStartIdentity() {
  try {
    // Bun exposes FFI; Node has no libproc binding. The exact native start
    // identity is required by the trusted rendezvous check.
    const { dlopen, FFIType, ptr } = requireBunFFI()
    const lib = dlopen("libSystem.B.dylib", {
      proc_pidinfo: {
        args: [FFIType.i32, FFIType.i32, FFIType.u64, FFIType.ptr, FFIType.i32],
        returns: FFIType.i32,
      },
    })
    const buffer = new Uint8Array(136)
    const read = lib.symbols.proc_pidinfo(process.pid, 3, 0, ptr(buffer), buffer.length)
    if (read !== buffer.length) return undefined
    const view = new DataView(buffer.buffer)
    const sec = Number(view.getBigUint64(120, true))
    const usec = Number(view.getBigUint64(128, true))
    if (!Number.isSafeInteger(sec) || sec <= 0 || usec >= 1_000_000) return undefined
    return { sec, usec }
  } catch {
    return undefined
  }
}

function requireBunFFI() {
  // Bun exposes FFI as a module. Node throws; no production fallback exists.
  return require("bun:ffi")
}

function validateRendezvous(value, scope, now) {
  if (!isRecord(value)) fail("rendezvous_unavailable", "rendezvous must be an object")
  const keys = Object.keys(value).sort()
  const allowed = [
    "bridge_epoch",
    "expires_at",
    "instance_id",
    "location",
    "pairing_epoch",
    "pid",
    "port",
    "process_start_sec",
    "process_start_usec",
    "rpc_key",
    "scope_id",
    "version",
  ]
  if (keys.length !== allowed.length || keys.some((key, index) => key !== allowed[index]))
    fail("rendezvous_unavailable", "rendezvous has an invalid shape")
  if (value.version !== RENDEZVOUS_VERSION) fail("rendezvous_unavailable", "rendezvous version is unsupported")
  if (!BASE64URL_43.test(value.bridge_epoch)) fail("rendezvous_unavailable", "bridge epoch is invalid")
  if (!BASE64URL_43.test(value.rpc_key)) fail("rendezvous_unavailable", "RPC key is invalid")
  if (!Number.isSafeInteger(value.pid) || value.pid <= 0) fail("rendezvous_unavailable", "PID is invalid")
  if (!Number.isSafeInteger(value.process_start_sec) || value.process_start_sec <= 0)
    fail("rendezvous_unavailable", "process start seconds are invalid")
  if (!Number.isSafeInteger(value.process_start_usec) || value.process_start_usec < 0 || value.process_start_usec >= 1_000_000)
    fail("rendezvous_unavailable", "process start microseconds are invalid")
  if (!Number.isSafeInteger(value.port) || value.port < 1024 || value.port > 65535)
    fail("rendezvous_unavailable", "port is invalid")
  const expires = Date.parse(value.expires_at)
  if (!Number.isFinite(expires) || expires <= now) fail("rendezvous_unavailable", "rendezvous has expired")
  if (value.scope_id !== scope.scopeID || value.instance_id !== scope.instanceID || value.location !== scope.location)
    fail("rendezvous_unavailable", "rendezvous identity does not match")
  if (value.pairing_epoch !== scope.epoch) fail("rendezvous_unavailable", "pairing epoch does not match")
}

function internalScope(value) {
  if (!isRecord(value)) fail("scope_invalid", "scope must be an object")
  const keys = Object.keys(value)
  if (keys.length !== 4 || !["scopeID", "instanceID", "location", "epoch"].every((key) => keys.includes(key)))
    fail("scope_invalid", "scope has an invalid shape")
  const scope = {
    scopeID: value.scopeID,
    instanceID: value.instanceID,
    location: value.location,
    epoch: value.epoch,
  }
  if (typeof scope.scopeID !== "string" || !/^[0-9a-f]{32}$/.test(scope.scopeID))
    fail("scope_invalid", "scope.scopeID must be 32 lowercase hex characters")
  if (typeof scope.instanceID !== "string" || scope.instanceID.length === 0 || scope.instanceID.length > 256)
    fail("scope_invalid", "instanceID is invalid")
  if (typeof scope.location !== "string" || !scope.location.startsWith("/") || scope.location.length > 4096)
    fail("scope_invalid", "location is invalid")
  if (typeof scope.epoch !== "string" || !/^(0|[1-9][0-9]{0,18})$/.test(scope.epoch))
    fail("scope_invalid", "epoch is invalid")
  return Object.freeze(scope)
}

function privateRoot(path, create) {
  if (typeof path !== "string" || !path.startsWith("/") || path.length > 4096)
    fail("pairing_root_invalid", "pairing root must be an absolute path")
  let info
  try {
    info = lstatSync(path)
  } catch {
    if (!create) fail("pairing_root_invalid", "pairing root is unavailable")
    mkdirSync(path, { recursive: true, mode: 0o700 })
    info = lstatSync(path)
  }
  if (info.isSymbolicLink() || !info.isDirectory()) fail("pairing_root_invalid", "pairing root is not a directory")
  if (info.uid !== process.getuid?.()) fail("pairing_root_invalid", "pairing root owner is not this user")
  if ((info.mode & 0o777) !== 0o700) fail("pairing_root_invalid", "pairing root must be mode 0700")
  return path
}

function fsyncDirectory(path) {
  try {
    const fd = openSync(path, "r")
    try {
      fsyncSync(fd)
    } finally {
      closeSync(fd)
    }
  } catch {}
}

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function fail(code, message) {
  throw new RendezvousError(code, message)
}

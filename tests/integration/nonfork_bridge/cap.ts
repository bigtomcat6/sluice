import { chmod, readFile, writeFile } from "node:fs/promises"
import { readFileSync, statSync } from "node:fs"
import { randomBytes, timingSafeEqual } from "node:crypto"
import type { ScopeKey } from "./contract"

export type BridgeCapability = Readonly<{
  version: 1
  scope: ScopeKey
  /** Synthetic bridge-only bearer. It never crosses the bridge. */
  capability: string
}>

export function newCapability(): string {
  return randomBytes(32).toString("base64url")
}

export function sameScope(a: ScopeKey, b: ScopeKey): boolean {
  return (
    a.instance === b.instance &&
    a.location === b.location &&
    a.workspaceID === b.workspaceID &&
    a.epoch === b.epoch
  )
}

export function encodeScope(scope: ScopeKey): string {
  return Buffer.from(JSON.stringify(scope), "utf8").toString("base64url")
}

export function decodeScope(value: string | null): ScopeKey {
  if (!value) throw new Error("scope header is missing")
  let parsed: unknown
  try {
    parsed = JSON.parse(Buffer.from(value, "base64url").toString("utf8"))
  } catch {
    throw new Error("scope header is not valid JSON")
  }
  if (typeof parsed !== "object" || parsed === null || Array.isArray(parsed)) throw new Error("scope must be an object")
  const keys = Object.keys(parsed)
  if (keys.length !== 4) throw new Error("scope must contain exactly four fields")
  for (const key of keys)
    if (!["instance", "location", "workspaceID", "epoch"].includes(key)) throw new Error(`scope has unknown field ${key}`)
  const record = parsed as Record<string, unknown>
  for (const key of ["instance", "location", "workspaceID", "epoch"])
    if (typeof record[key] !== "string" || record[key] === "") throw new Error(`scope.${key} must be a non-empty string`)
  return {
    instance: record.instance as string,
    location: record.location as string,
    workspaceID: record.workspaceID as string,
    epoch: record.epoch as string,
  }
}

export async function writeCapability(path: string, input: BridgeCapability): Promise<void> {
  await writeFile(path, `${JSON.stringify(input, null, 2)}\n`, { mode: 0o600 })
  await chmod(path, 0o600)
}

export async function readCapability(path: string, expected: ScopeKey): Promise<BridgeCapability> {
  let raw: string
  try {
    raw = await readFile(path, "utf8")
  } catch {
    throw new Error("bridge capability file is unavailable")
  }
  return decodeCapability(raw, expected)
}

export function readCapabilitySync(path: string, expected: ScopeKey): BridgeCapability {
  let mode: number
  try {
    mode = statSync(path).mode & 0o777
  } catch {
    throw new Error("bridge capability file is unavailable")
  }
  if ((mode & 0o077) !== 0) throw new Error("bridge capability file is not private")
  let raw: string
  try {
    raw = readFileSync(path, "utf8")
  } catch {
    throw new Error("bridge capability file is unavailable")
  }
  return decodeCapability(raw, expected)
}

function decodeCapability(raw: string, expected: ScopeKey): BridgeCapability {
  let value: unknown
  try {
    value = JSON.parse(raw)
  } catch {
    throw new Error("bridge capability file is not JSON")
  }
  if (typeof value !== "object" || value === null || Array.isArray(value)) throw new Error("bridge capability is invalid")
  const record = value as Record<string, unknown>
  const keys = Object.keys(record).sort()
  if (keys.length !== 3 || keys[0] !== "capability" || keys[1] !== "scope" || keys[2] !== "version")
    throw new Error("bridge capability has an invalid shape")
  if (record.version !== 1) throw new Error("bridge capability version is unsupported")
  if (typeof record.capability !== "string" || record.capability.length < 32)
    throw new Error("bridge capability is invalid")
  const scope = record.scope
  if (typeof scope !== "object" || scope === null || Array.isArray(scope)) throw new Error("bridge scope is invalid")
  const keysScope = Object.keys(scope)
  if (keysScope.length !== 4) throw new Error("bridge scope has an invalid shape")
  for (const key of keysScope)
    if (!["instance", "location", "workspaceID", "epoch"].includes(key)) throw new Error("bridge scope has an unknown field")
  const typed = scope as Record<string, unknown>
  for (const key of ["instance", "location", "workspaceID", "epoch"])
    if (typeof typed[key] !== "string" || typed[key] === "") throw new Error(`bridge scope.${key} is invalid`)
  const decoded: ScopeKey = {
    instance: typed.instance as string,
    location: typed.location as string,
    workspaceID: typed.workspaceID as string,
    epoch: typed.epoch as string,
  }
  if (!sameScope(decoded, expected)) throw new Error("bridge capability scope does not match the runtime settings")
  return { version: 1, scope: decoded, capability: record.capability }
}

export function capabilityMatches(actual: string | null, expected: string): boolean {
  if (!actual) return false
  const left = Buffer.from(actual)
  const right = Buffer.from(expected)
  return left.length === right.length && timingSafeEqual(left, right)
}

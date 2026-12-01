import { open, readFile, rename, unlink, writeFile } from "node:fs/promises"
import { dirname, join } from "node:path"
import { randomBytes } from "node:crypto"
import type { Pending, Target } from "./contract"

export class RevisionConflict extends Error {
  constructor(readonly expected: number, readonly actual: number) {
    super(`selection revision conflict: expected ${expected}, actual ${actual}`)
  }
}

const sleep = (ms: number) => new Promise((resolve) => setTimeout(resolve, ms))

/**
 * A deliberately small selection authority for the prototype. It stores only
 * non-secret target metadata in one file, writes through a private temporary
 * file plus rename, and serializes compare-and-set through an O_EXCL lock.
 * It is not a Core schema and makes no claim about GUI-to-Core selection.
 */
export class PendingSource {
  readonly path: string

  constructor(path: string) {
    this.path = path
  }

  async read(): Promise<Pending> {
    let raw: string
    try {
      raw = await readFile(this.path, "utf8")
    } catch (error) {
      throw new Error(`pending selection is unavailable: ${error instanceof Error ? error.message : "read failed"}`)
    }
    return decodePending(raw)
  }

  async writeInitial(target: Target): Promise<Pending> {
    return this.compareAndSet(null, target)
  }

  async compareAndSet(expected: number | null, target: Target): Promise<Pending> {
    assertTarget(target)
    const release = await this.lock()
    try {
      const current = await this.readExisting()
      const actual = current?.revision ?? null
      if (actual !== expected) throw new RevisionConflict(expected ?? -1, actual ?? -1)
      const pending: Pending = { revision: (expected ?? -1) + 1, target: structuredClone(target) }
      await this.writeAtomic(pending)
      return pending
    } finally {
      await release()
    }
  }

  async mutate(expected: number, update: (target: Target) => Target): Promise<Pending> {
    const current = await this.read()
    if (current.revision !== expected) throw new RevisionConflict(expected, current.revision)
    return this.compareAndSet(expected, update(current.target))
  }

  private async readExisting(): Promise<Pending | undefined> {
    try {
      return decodePending(await readFile(this.path, "utf8"))
    } catch (error) {
      if (isMissing(error)) return undefined
      throw error
    }
  }

  private async writeAtomic(pending: Pending): Promise<void> {
    const temp = join(dirname(this.path), `.pending-${process.pid}-${randomBytes(6).toString("hex")}.tmp`)
    await writeFile(temp, `${JSON.stringify(pending, null, 2)}\n`, { mode: 0o600 })
    await rename(temp, this.path)
  }

  private async lock(): Promise<() => Promise<void>> {
    const lockPath = `${this.path}.lock`
    for (let attempt = 0; attempt < 500; attempt++) {
      try {
        const handle = await open(lockPath, "wx", 0o600)
        return async () => {
          await handle.close()
          await unlink(lockPath).catch(() => {})
        }
      } catch (error) {
        if (!isExists(error)) throw error
        await sleep(2)
      }
    }
    throw new Error("pending selection lock is unavailable")
  }
}

export function decodePending(raw: string): Pending {
  let value: unknown
  try {
    value = JSON.parse(raw)
  } catch {
    throw new Error("pending selection is not JSON")
  }
  if (!isRecord(value)) throw new Error("pending selection must be an object")
  for (const key of Object.keys(value)) if (key !== "revision" && key !== "target") fail(`unknown pending field ${key}`)
  if (!Number.isSafeInteger(value.revision) || (value.revision as number) < 0)
    fail("pending revision must be a non-negative integer")
  assertTarget(value.target)
  return { revision: value.revision as number, target: structuredClone(value.target) }
}

export function assertTarget(value: unknown): asserts value is Target {
  if (!isRecord(value)) fail("target must be an object")
  if (value.kind === "api") {
    assertOnlyKeys(value, ["kind", "endpoint", "provider", "model", "configRevision"])
    required(value.endpoint, "target.endpoint")
    required(value.provider, "target.provider")
    required(value.model, "target.model")
    required(value.configRevision, "target.configRevision")
    assertNonSecret(value)
    return
  }
  if (value.kind === "subscription") {
    assertOnlyKeys(value, ["kind", "integrationID", "connection", "methodID", "model", "metadata"])
    if (value.integrationID !== "openai") fail("subscription target integrationID must be openai")
    required(value.methodID, "target.methodID")
    required(value.model, "target.model")
    const connection = value.connection
    if (!isRecord(connection)) fail("target.connection must be an object")
    assertOnlyKeys(connection, ["type", "id", "label", "method", "status"])
    if (connection.type !== "credential") fail("target.connection must be a credential connection")
    required(connection.id, "target.connection.id")
    required(connection.label, "target.connection.label")
    if (connection.method !== "oauth") fail("target.connection.method must be oauth")
    if (!isRecord(value.metadata)) fail("target.metadata must be an object")
    assertNonSecret(value)
    return
  }
  fail("target.kind must be api or subscription")
}

function assertNonSecret(value: unknown, path = "target"): void {
  if (Array.isArray(value)) {
    value.forEach((item, index) => assertNonSecret(item, `${path}[${index}]`))
    return
  }
  if (!isRecord(value)) return
  for (const [key, item] of Object.entries(value)) {
    if (/token|secret|authorization|refresh|access|bearer/i.test(key))
      fail(`${path}.${key} is secret material and is not allowed in the pending authority`)
    assertNonSecret(item, `${path}.${key}`)
  }
}

function assertOnlyKeys(value: Record<string, unknown>, allowed: readonly string[]): void {
  for (const key of Object.keys(value)) if (!allowed.includes(key)) fail(`unknown target field ${key}`)
}

function required(value: unknown, where: string): string {
  if (typeof value !== "string" || value.length === 0) fail(`${where} must be a non-empty string`)
  return value
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

function isMissing(error: unknown): boolean {
  return isNodeError(error) && error.code === "ENOENT"
}

function isExists(error: unknown): boolean {
  return isNodeError(error) && error.code === "EEXIST"
}

function isNodeError(error: unknown): error is NodeJS.ErrnoException {
  return error instanceof Error && "code" in error
}

function fail(message: string): never {
  throw new Error(`nonfork-bridge selection: ${message}`)
}

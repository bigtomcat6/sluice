/**
 * Private provenance ledger.
 *
 * One 0600 file per record under a 0700 directory. Writes are atomic
 * (temporary file + fsync + rename), symlinks are rejected, and reads are
 * bounded. The ledger never contains a token, account/client/scope value or
 * raw provider metadata; records are the `provenance.mjs` plain shape only.
 *
 * A record is scoped by session affinity and host epoch. Reloading the plugin
 * creates a new bridge epoch, so old records are not returned for the new host
 * epoch. Their native state is simply rebuilt as plaintext for the new root;
 * a missing or stale proof never blocks the root. Current-root send proofs are
 * enforced separately by the observer and still fail closed.
 */

import {
  closeSync,
  fsyncSync,
  lstatSync,
  mkdirSync,
  openSync,
  readdirSync,
  readFileSync,
  renameSync,
  unlinkSync,
  writeSync,
} from "node:fs"
import { join } from "node:path"
import { createHash, randomBytes } from "node:crypto"
import {
  MAX_PROVENANCE_BYTES,
  readProvenanceRecord,
  serializeProvenanceRecord,
} from "./provenance.mjs"
import { LEDGER_MAX_BYTES, LEDGER_MAX_RECORDS } from "./constants.mjs"

export class LedgerError extends Error {
  constructor(code, message) {
    super(message)
    this.name = "LedgerError"
    this.code = code
  }
}

export class ProvenanceLedger {
  constructor(pairingRoot, options = {}) {
    if (typeof pairingRoot !== "string" || !pairingRoot.startsWith("/"))
      fail("ledger_invalid", "pairing root must be an absolute path")
    this.root = join(pairingRoot, "ledger")
    this.now = options.now ?? Date.now
  }

  write(record) {
    const value = readProvenanceRecord(record)
    const raw = `${JSON.stringify(serializeProvenanceRecord(value))}\n`
    if (Buffer.byteLength(raw) > MAX_PROVENANCE_BYTES) fail("ledger_invalid", "provenance record is too large")
    const dir = this.privateDirectory(true)
    const name = `${recordName(value)}.json`
    const path = join(dir, name)
    atomicWrite(dir, path, raw)
    return path
  }

  /**
   * Read matching records. The strict default fails closed on the first
   * damaged entry. `skipInvalidRecords` isolates a single bad/unreadable
   * record so that it cannot erase every other valid record for the same
   * affinity/epoch; the private root, enumeration and total-size boundaries
   * still fail closed. A skipped record is never deleted or rewritten.
   */
  read(input, options = {}) {
    if (typeof input?.sessionAffinity !== "string" || typeof input?.hostEpoch !== "string")
      fail("ledger_invalid", "ledger read requires session affinity and host epoch")
    if (typeof options !== "object" || options === null || Array.isArray(options))
      fail("ledger_invalid", "ledger read options must be an object")
    for (const key of Object.keys(options))
      if (key !== "skipInvalidRecords")
        fail("ledger_invalid", `ledger read option ${JSON.stringify(key)} is not supported`)
    const isolate = options.skipInvalidRecords === true
    const dir = this.privateDirectory(false)
    if (!dir) return Object.freeze([])
    const names = readdirSync(dir).filter((name) => name.endsWith(".json")).sort()
    if (names.length > LEDGER_MAX_RECORDS) fail("ledger_invalid", "provenance ledger has too many records")
    let total = 0
    const records = []
    for (const name of names) {
      const entry = readEntry(dir, name, isolate)
      total += entry.size
      if (total > LEDGER_MAX_BYTES) fail("ledger_invalid", "provenance ledger is too large")
      if (entry.value === undefined) continue
      const value = entry.value
      if (value.sessionAffinity !== input.sessionAffinity) continue
      if (value.hostEpoch !== input.hostEpoch) continue
      records.push(value)
    }
    return Object.freeze(records)
  }

  privateDirectory(create) {
    try {
      const info = lstatSync(this.root)
      if (info.isSymbolicLink() || !info.isDirectory()) fail("ledger_invalid", "ledger path is not a directory")
      if (info.uid !== process.getuid?.()) fail("ledger_invalid", "ledger owner is not this user")
      if ((info.mode & 0o777) !== 0o700) fail("ledger_invalid", "ledger must be mode 0700")
      return this.root
    } catch (error) {
      if (error instanceof LedgerError) throw error
      if (!create) return undefined
    }
    try {
      mkdirSync(this.root, { recursive: true, mode: 0o700 })
      const info = lstatSync(this.root)
      if (info.isSymbolicLink() || !info.isDirectory()) fail("ledger_invalid", "ledger path is not a directory")
      if (info.uid !== process.getuid?.()) fail("ledger_invalid", "ledger owner is not this user")
      if ((info.mode & 0o777) !== 0o700) fail("ledger_invalid", "ledger must be mode 0700")
      return this.root
    } catch (error) {
      if (error instanceof LedgerError) throw error
      fail("ledger_invalid", "ledger directory is unavailable")
    }
  }
}

/**
 * Read one private ledger entry. A single file that is not a regular 0600
 * file owned by this user, has an invalid size/digest/schema or cannot be
 * read only loses its own record when `isolate` is set. Other records remain
 * available. The caller still enforces the aggregate size bound.
 */
function readEntry(dir, name, isolate) {
  const path = join(dir, name)
  try {
    const info = lstatSync(path)
    if (info.isSymbolicLink() || !info.isFile()) fail("ledger_invalid", "ledger entry is not a regular file")
    if (info.uid !== process.getuid?.()) fail("ledger_invalid", "ledger entry owner is not this user")
    if ((info.mode & 0o777) !== 0o600) fail("ledger_invalid", "ledger entry must be mode 0600")
    if (info.size === 0 || info.size > MAX_PROVENANCE_BYTES) fail("ledger_invalid", "ledger entry size is invalid")
    return { size: info.size, value: readProvenanceRecord(readFileSync(path, "utf8")) }
  } catch (error) {
    if (isolate) {
      // The entry is not readable/valid; it cannot authorize anything. Its
      // bytes still count toward the aggregate bound when its size is known.
      let size = 0
      try {
        size = lstatSync(path).size
      } catch {}
      return { size, value: undefined }
    }
    if (error instanceof LedgerError) throw error
    fail("ledger_invalid", "ledger entry is invalid")
  }
}

function recordName(record) {
  return createHash("sha256")
    .update(
      JSON.stringify([
        "modelrouter-managed-provenance-v1",
        record.sessionAffinity,
        record.hostEpoch,
        [...record.messageIDs],
        record.messageCount,
        record.digest,
      ]),
    )
    .digest("hex")
}

function atomicWrite(dir, path, raw) {
  const temp = join(dir, `.provenance-${process.pid}-${randomBytes(6).toString("hex")}.tmp`)
  let fd
  try {
    fd = openSync(temp, "wx", 0o600)
    writeSync(fd, raw)
    fsyncSync(fd)
    closeSync(fd)
    fd = undefined
    renameSync(temp, path)
    fsyncDirectory(dir)
  } catch {
    if (fd !== undefined) closeSync(fd)
    try {
      unlinkSync(temp)
    } catch {}
    fail("ledger_write_failed", "provenance record could not be written")
  }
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

function fail(code, message) {
  throw new LedgerError(code, message)
}

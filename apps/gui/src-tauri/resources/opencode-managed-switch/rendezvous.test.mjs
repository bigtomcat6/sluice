import assert from "node:assert/strict"
import { test } from "node:test"
import { chmodSync, mkdtempSync, readFileSync, statSync, symlinkSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"
import {
  newBridgeEpoch,
  newRPCKey,
  processStartIdentity,
  readRendezvousSync,
  removeRendezvousSync,
  writeRendezvousSync,
} from "./rendezvous.mjs"
import { decodeCapability, readCapabilityFileSync } from "./cap-file.mjs"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}

function root() {
  const dir = mkdtempSync(join(tmpdir(), "managed-rendezvous-"))
  chmodSync(dir, 0o700)
  return dir
}

function write(dir, overrides = {}) {
  return writeRendezvousSync(dir, {
    scope: SCOPE,
    bridgeEpoch: newBridgeEpoch(),
    port: 19000,
    rpcKey: newRPCKey(),
    processStart: { sec: 12345, usec: 678 },
    now: Date.now(),
    ...overrides,
  })
}

test("rendezvous is atomic 0600 with the exact native shape", () => {
  const dir = root()
  const value = write(dir)
  const path = join(dir, "rendezvous.json")
  assert.equal(statSync(path).mode & 0o777, 0o600)
  const parsed = JSON.parse(readFileSync(path, "utf8"))
  assert.deepEqual(Object.keys(parsed).sort(), [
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
  ])
  const read = readRendezvousSync(dir, SCOPE)
  assert.equal(read.bridgeEpoch, value.bridge_epoch)
  assert.equal(read.port, 19000)
  assert.equal(read.processStartSec, 12345)
  assert.equal(read.processStartUsec, 678)
})

test("rendezvous rejects wrong scope, expiry, symlinks and modes", () => {
  const dir = root()
  write(dir)
  assert.throws(() => readRendezvousSync(dir, { ...SCOPE, epoch: "8" }), /scope does not match/)
  const path = join(dir, "rendezvous.json")
  chmodSync(path, 0o644)
  assert.throws(() => readRendezvousSync(dir, SCOPE), /mode 0600/)
  chmodSync(path, 0o600)

  const expired = root()
  write(expired, { now: Date.now() - 60_000, ttlMs: 1 })
  assert.throws(() => readRendezvousSync(expired, SCOPE), /expired/)

  const linked = root()
  const real = join(linked, "real.json")
  writeFileSync(real, "{}", { mode: 0o600 })
  symlinkSync(real, join(linked, "rendezvous.json"))
  assert.throws(() => readRendezvousSync(linked, SCOPE), /not a regular file/)
})

test("cleanup removes only this bridge epoch", () => {
  const dir = root()
  const value = write(dir)
  assert.equal(removeRendezvousSync(dir, "other-epoch"), false)
  assert.equal(removeRendezvousSync(dir, value.bridge_epoch), true)
  assert.throws(() => readRendezvousSync(dir, SCOPE), /unavailable/)
})

test("capability file is private and exact; core URL must be loopback", () => {
  const dir = root()
  const path = join(dir, "capability.json")
  const raw = JSON.stringify({
    version: 1,
    scope_id: SCOPE.scopeID,
    instance_id: SCOPE.instanceID,
    location: SCOPE.location,
    epoch: SCOPE.epoch,
    core_url: "http://127.0.0.1:18080",
    capability: "A".repeat(43),
    expires_at: "2099-01-01T00:00:00Z",
  })
  writeFileSync(path, raw, { mode: 0o600 })
  const cap = readCapabilityFileSync(path, SCOPE)
  assert.equal(cap.coreURL, "http://127.0.0.1:18080")
  assert.equal(cap.capability, "A".repeat(43))

  chmodSync(path, 0o644)
  assert.throws(() => readCapabilityFileSync(path, SCOPE), /mode 0600/)
  chmodSync(path, 0o600)
  assert.throws(
    () => decodeCapability(raw.replace("http://127.0.0.1:18080", "http://10.0.0.1:18080"), SCOPE),
    /loopback/,
  )
  assert.throws(() => decodeCapability(raw.replace("18080", "80"), SCOPE), /port is invalid/)
})

test("process start identity is exact in Bun and unavailable in Node", () => {
  if (typeof Bun !== "undefined") {
    const id = processStartIdentity()
    assert.equal(Number.isSafeInteger(id.sec), true)
    assert.equal(id.sec > 0, true)
    assert.equal(Number.isSafeInteger(id.usec), true)
    assert.equal(id.usec >= 0 && id.usec < 1_000_000, true)
    const approx = Math.floor(Date.now() / 1000 - process.uptime())
    assert.equal(Math.abs(id.sec - approx) <= 2, true)
  } else {
    assert.throws(() => processStartIdentity(), (error) => error.code === "process_identity_unavailable")
  }
})

import assert from "node:assert/strict"
import { test } from "node:test"
import { chmodSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs"
import { join } from "node:path"
import { tmpdir } from "node:os"
import { createManagedProviderModel, managedProviderSettings } from "./provider-entry.mjs"
import { setupManaged } from "./plugin-core.mjs"
import {
  admitManagedHost,
  clearManagedHostAdmissions,
  hasManagedHostAdmission,
  releaseManagedHostAdmission,
} from "./registry.mjs"
import { writeRendezvousSync } from "./rendezvous.mjs"

const SCOPE = {
  scopeID: "0123456789abcdef0123456789abcdef",
  instanceID: "opencode-instance",
  location: "/tmp/managed-project",
  epoch: "7",
}
const CAP = "A".repeat(43)
const BRIDGE = "B".repeat(43)
const RPC = "C".repeat(43)
const PORT = 19555
const ADMISSION_CODE = "managed_host_admission_missing"
const VERSION_CODE = "opencode_version_unsupported"

function host() {
  return {
    Effect: { suspend: (fn) => fn() },
    Auth: { none: "none" },
    Endpoint: { path: (path, input) => ({ path, baseURL: input.baseURL }) },
    OpenAIResponses: { protocol: "responses", PATH: "/responses", httpTransport: "http" },
    Route: {
      make: (input) => ({
        ...input,
        model: ({ id }) => ({ id }),
        body: { from: (request) => ({ lowered: request }) },
      }),
    },
    LanguageModel: { update: (model, update) => ({ ...model, ...update }) },
  }
}

function fixture() {
  const root = mkdtempSync(join(realpathSync.native(tmpdir()), "managed-provider-entry-"))
  chmodSync(root, 0o700)
  const capabilityFile = join(root, "capability.json")
  writeFileSync(
    capabilityFile,
    JSON.stringify({
      version: 1,
      scope_id: SCOPE.scopeID,
      instance_id: SCOPE.instanceID,
      location: SCOPE.location,
      epoch: SCOPE.epoch,
      core_url: `http://127.0.0.1:${PORT}`,
      capability: CAP,
      expires_at: "2099-01-01T00:00:00Z",
    }),
    { mode: 0o600 },
  )
  chmodSync(capabilityFile, 0o600)
  writeRendezvousSync(root, {
    scope: SCOPE,
    bridgeEpoch: BRIDGE,
    port: PORT,
    rpcKey: RPC,
    processStart: { sec: 12345, usec: 678 },
  })
  return { root, capabilityFile }
}

function raw(root, capabilityFile, scope = SCOPE) {
  return {
    capabilityFile,
    pairingRoot: root,
    scope: {
      scope_id: scope.scopeID,
      instance_id: scope.instanceID,
      location: scope.location,
      epoch: scope.epoch,
    },
  }
}

function admission(root, capabilityFile, scope = SCOPE) {
  return { scope, capabilityFile, pairingRoot: root, bridgeEpoch: BRIDGE, port: PORT }
}

function pluginOptions(root, capabilityFile, scope = SCOPE) {
  return {
    pairing_root: root,
    capability_file: capabilityFile,
    scope_id: scope.scopeID,
    instance_id: scope.instanceID,
    location: scope.location,
    epoch: scope.epoch,
  }
}

test("the independent factory rejects without a live admission before touching capability or rendezvous", () => {
  clearManagedHostAdmissions()
  const missingRoot = join(realpathSync.native(tmpdir()), "managed-provider-entry-missing")
  const missingCapability = join(missingRoot, "capability.json")
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(missingRoot, missingCapability)),
    (error) => error.code === ADMISSION_CODE && error.message.includes("2.4.2"),
  )
})

test("admission is exact to scope and private paths and constructs the route only for the exact setup", () => {
  clearManagedHostAdmissions()
  const { root, capabilityFile } = fixture()
  const token = admitManagedHost(admission(root, capabilityFile))

  const value = createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile))
  assert.equal(value.route.provider, "modelrouter-managed")
  assert.equal(value.route.endpoint.baseURL, `http://127.0.0.1:${PORT}/v1`)

  for (const [candidateRoot, candidateCapability, candidateScope] of [
    [root, capabilityFile, { ...SCOPE, epoch: "8" }],
    [root, capabilityFile, { ...SCOPE, instanceID: "other-instance" }],
    [root, capabilityFile, { ...SCOPE, location: "/tmp/other-project" }],
    [root, capabilityFile, { ...SCOPE, scopeID: "a".repeat(32) }],
    [join(root, "other-root"), capabilityFile, SCOPE],
    [`${root}/`, capabilityFile, SCOPE],
    [root, join(root, "other-capability.json"), SCOPE],
  ]) {
    assert.throws(
      () => createManagedProviderModel(host(), "modelresponses", raw(candidateRoot, candidateCapability, candidateScope)),
      (error) => error.code === ADMISSION_CODE,
      `${candidateRoot} ${candidateCapability} ${JSON.stringify(candidateScope)}`,
    )
  }

  releaseManagedHostAdmission(token)
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile)), false)
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)),
    (error) => error.code === ADMISSION_CODE,
  )

  const otherScope = { ...SCOPE, scopeID: "b".repeat(32) }
  const other = admitManagedHost(admission(root, capabilityFile, otherScope))
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile, otherScope)), true)
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)),
    (error) => error.code === ADMISSION_CODE,
  )
  releaseManagedHostAdmission(other)
})

test("an admission cannot borrow a rendezvous from another generation, listener or process", () => {
  const { root, capabilityFile } = fixture()
  const token = admitManagedHost(admission(root, capabilityFile))
  const path = join(root, "rendezvous.json")
  try {
    const published = JSON.parse(readFileSync(path, "utf8"))
    for (const mismatch of [{ bridge_epoch: "D".repeat(43) }, { port: PORT + 1 }, { pid: process.pid + 1 }]) {
      writeFileSync(path, JSON.stringify({ ...published, ...mismatch }))
      assert.throws(() => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)), { code: ADMISSION_CODE })
    }
  } finally {
    releaseManagedHostAdmission(token)
    rmSync(root, { recursive: true, force: true })
  }
})

test("an older overlapping setup disposal cannot revoke the newer exact-key admission", () => {
  clearManagedHostAdmissions()
  const { root, capabilityFile } = fixture()
  const first = admitManagedHost(admission(root, capabilityFile))
  const second = admitManagedHost(admission(root, capabilityFile))

  releaseManagedHostAdmission(first)
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile)), true)
  createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile))

  releaseManagedHostAdmission(second)
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile)), false)
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)),
    (error) => error.code === ADMISSION_CODE,
  )
})

test("malformed or missing settings fail before an admission can be used", () => {
  clearManagedHostAdmissions()
  assert.throws(() => managedProviderSettings(null), /settings are unavailable/)
  assert.throws(() => managedProviderSettings([]), /settings are unavailable/)
  assert.throws(
    () => managedProviderSettings({ pairingRoot: "/tmp/x", scope: {} }),
    /capability path is unavailable/,
  )
  assert.throws(
    () => managedProviderSettings({ capabilityFile: "/tmp/x", scope: {} }),
    /pairing root is unavailable/,
  )
  assert.throws(
    () => managedProviderSettings(raw("/tmp/x", "/tmp/y", { ...SCOPE, epoch: "08" })),
    /epoch must be a canonical decimal string/,
  )
})

test("a version-refused or later-failed plugin setup never admits the independent factory", async () => {
  clearManagedHostAdmissions()
  const { root, capabilityFile } = fixture()

  await assert.rejects(
    () =>
      setupManaged(
        { app: { name: "opencode", version: "2.4.1", channel: "test" }, options: pluginOptions(root, capabilityFile) },
        {},
      ),
    (error) => error.code === VERSION_CODE,
  )
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile)), false)
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)),
    (error) => error.code === ADMISSION_CODE,
  )

  const wrongScope = { ...SCOPE, epoch: "8" }
  await assert.rejects(
    () =>
      setupManaged(
        { app: { name: "opencode", version: "2.4.2", channel: "test" }, options: pluginOptions(root, capabilityFile, wrongScope) },
        {},
      ),
    /scope does not match/,
  )
  assert.equal(hasManagedHostAdmission(admission(root, capabilityFile)), false)
  assert.throws(
    () => createManagedProviderModel(host(), "modelresponses", raw(root, capabilityFile)),
    (error) => error.code === ADMISSION_CODE,
  )
})

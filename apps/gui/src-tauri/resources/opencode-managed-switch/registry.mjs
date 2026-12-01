/**
 * In-process registries shared by the plugin/runtime and the managed provider
 * package.
 *
 * The provider options carry only an opaque handle and bridge epoch. The
 * binding registry is keyed by that handle and holds the frozen
 * target/credential snapshot, session affinity, host epoch and private ledger.
 * This is not a caller-supplied trusted claim: a missing handle fails closed,
 * and the bridge independently validates the same binding before sending.
 *
 * The host-admission registry is separate and narrower: it records that this
 * exact same process completed the pin's version gate in the plugin for the
 * exact scope and private paths, and published the matching bridge generation.
 * It is memory-only and owned by a plugin setup lifetime. A file-loaded
 * provider without that live setup must not read the private capability or
 * rendezvous. Native configuration, a persisted file, or another scope's
 * setup cannot create an admission.
 */

import { TESTED_OPENCODE_VERSION } from "./constants.mjs"

const KEY = Symbol.for("modelrouter.managed.bindingRegistry.v1")
const ADMISSION_KEY = Symbol.for("modelrouter.managed.hostAdmission.v1")

export function bindings() {
  const global = globalThis
  if (!global[KEY]) global[KEY] = new Map()
  return global[KEY]
}

export function registerBinding(binding) {
  bindings().set(binding.handle, binding)
  return binding
}

export function getBinding(handle) {
  if (typeof handle !== "string" || handle.length < 24 || handle.length > 128) return undefined
  return bindings().get(handle)
}

export function unregisterBinding(handle) {
  bindings().delete(handle)
}

export function clearBindings() {
  bindings().clear()
}

/**
 * The provider's independent entry has no access to `ctx.app.version` or the
 * plugin setup result. This error is static on purpose: it never includes a
 * host-supplied version, path, scope or capability.
 */
export class HostAdmissionError extends Error {
  constructor() {
    super(`managed provider requires a live OpenCode ${TESTED_OPENCODE_VERSION} plugin admission for this exact scope`)
    this.name = "HostAdmissionError"
    this.code = "managed_host_admission_missing"
  }
}

function admissions() {
  const global = globalThis
  if (!global[ADMISSION_KEY]) global[ADMISSION_KEY] = new Map()
  return global[ADMISSION_KEY]
}

/**
 * Exact scope/options identity. Every value is part of the key: a setup for
 * another scope, instance, location, epoch, capability file or pairing root
 * cannot satisfy this provider's lookup.
 */
function admissionKey(input) {
  const values = [
    input?.scope?.scopeID,
    input?.scope?.instanceID,
    input?.scope?.location,
    input?.scope?.epoch,
    input?.capabilityFile,
    input?.pairingRoot,
  ]
  if (values.some((value) => typeof value !== "string")) throw new HostAdmissionError()
  return JSON.stringify(values)
}

/**
 * Called only after the plugin completed its exact-version gate and all setup
 * steps. Returns the token that cleanup must release. Re-admitting the same
 * exact key replaces the previous token, so a late disposal of an older
 * overlapping setup cannot revoke the newer live proof.
 */
export function admitManagedHost(input) {
  const key = admissionKey(input)
  const token = Object.freeze({ key, bridgeEpoch: input.bridgeEpoch, port: input.port })
  admissions().set(key, token)
  return token
}

export function hasManagedHostAdmission(input) {
  return admissions().has(admissionKey(input))
}

export function requireManagedHostAdmission(input) {
  const token = admissions().get(admissionKey(input))
  if (!token) throw new HostAdmissionError()
  return token
}

/** Remove only this setup's proof; another exact-key setup or token is untouched. */
export function releaseManagedHostAdmission(token) {
  if (token && admissions().get(token.key) === token) admissions().delete(token.key)
}

/** Test-only isolation; production cleanup releases only its own token. */
export function clearManagedHostAdmissions() {
  admissions().clear()
}

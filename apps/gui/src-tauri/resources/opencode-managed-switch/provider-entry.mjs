/**
 * Host-independent entry validation for the file-loaded managed provider.
 *
 * The pinned 2.4.2 host loads a provider package lazily when a model is
 * resolved (`packages/core/src/model-resolver.ts`), and session prompt/runner
 * paths await `Plugin.awaitActivation` first (`session/runner/llm.ts`,
 * `session/prompt.ts`). A static `providers.modelrouter-managed` entry remains
 * configured even if the separate plugin setup failed. Therefore this entry
 * cannot trust its own configuration or a persisted file: it first requires a
 * same-process admission recorded by a fully successful plugin setup for the
 * exact scope and private paths. Only then may it read the Native capability
 * and confirm the rendezvous matches that process and bridge generation.
 *
 * The admission is memory-only, cannot be created by Native configuration, and
 * is removed by plugin cleanup; a failed setup never admits. Without a live
 * admission, the provider fails closed before touching a private file.
 */

import { readCapabilityFileSync } from "./cap-file.mjs"
import { readRendezvousSync } from "./rendezvous.mjs"
import { createManagedModel } from "./provider-core.mjs"
import { HostAdmissionError, requireManagedHostAdmission } from "./registry.mjs"
import { normalizeScope } from "./scope.mjs"

function isRecord(value) {
  return typeof value === "object" && value !== null && !Array.isArray(value)
}

/**
 * Validate only the public model settings needed to identify the exact plugin
 * setup. This runs before any filesystem access.
 */
export function managedProviderSettings(raw) {
  if (!isRecord(raw)) throw new Error("managed provider settings are unavailable")
  if (typeof raw.capabilityFile !== "string" || raw.capabilityFile.length === 0)
    throw new Error("managed provider capability path is unavailable")
  if (typeof raw.pairingRoot !== "string" || raw.pairingRoot.length === 0)
    throw new Error("managed provider pairing root is unavailable")
  const scope = normalizeScope({
    scope_id: raw.scope?.scope_id,
    instance_id: raw.scope?.instance_id,
    location: raw.scope?.location,
    epoch: raw.scope?.epoch,
  })
  return {
    scope,
    capabilityFile: raw.capabilityFile,
    pairingRoot: raw.pairingRoot,
  }
}

export function createManagedProviderModel(host, modelID, raw) {
  const settings = managedProviderSettings(raw)
  const admission = requireManagedHostAdmission(settings)
  const capability = readCapabilityFileSync(settings.capabilityFile, settings.scope)
  const rendezvous = readRendezvousSync(settings.pairingRoot, capability.scope)
  if (rendezvous.pid !== process.pid || rendezvous.bridgeEpoch !== admission.bridgeEpoch || rendezvous.port !== admission.port)
    throw new HostAdmissionError()
  return createManagedModel(host, modelID, {
    baseURL: `http://127.0.0.1:${rendezvous.port}/v1`,
    scope: {
      scope_id: capability.scope.scopeID,
      instance_id: capability.scope.instanceID,
      location: capability.scope.location,
      epoch: capability.scope.epoch,
    },
    capability: capability.capability,
    include: [],
  })
}

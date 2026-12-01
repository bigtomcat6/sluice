import type { ScopeKey } from "./contract"
import { BINDING_HEADER, BRIDGE_AUTH_HEADER, SCOPE_HEADER } from "./constants"
import type { BridgeCapability } from "./cap"
import { encodeScope } from "./cap"

/** The per-request value the context hook writes into GenerationOptions. */
export type ManagedBinding = Readonly<{ handle: string; epoch: string }>

export function managedBindingFromOptions(options: unknown): ManagedBinding | undefined {
  if (typeof options !== "object" || options === null) return undefined
  const value = (options as Record<string, unknown>).managedBinding
  if (typeof value !== "object" || value === null || Array.isArray(value)) return undefined
  const record = value as Record<string, unknown>
  if (typeof record.handle !== "string" || !/^[A-Za-z0-9_-]{24,128}$/.test(record.handle)) return undefined
  if (typeof record.epoch !== "string" || !/^[A-Za-z0-9_-]{8,128}$/.test(record.epoch)) return undefined
  return { handle: record.handle, epoch: record.epoch }
}

/**
 * The only place the bridge-only bearer, scope and binding enter a request.
 * These headers are added by the managed provider's route and are never
 * copied into the payload or the profile upstream request.
 */
export function bridgeHeaders(input: {
  capability: BridgeCapability
  scope: ScopeKey
  options: unknown
}): Record<string, string> {
  const headers: Record<string, string> = {
    [BRIDGE_AUTH_HEADER]: input.capability.capability,
    [SCOPE_HEADER]: encodeScope(input.scope),
  }
  const binding = managedBindingFromOptions(input.options)
  if (binding) headers[BINDING_HEADER] = binding.handle
  return headers
}

export function validateBindingOption(value: unknown): ManagedBinding {
  const binding = managedBindingFromOptions({ managedBinding: value })
  if (!binding) throw new Error("managed binding option is missing or invalid")
  return binding
}
